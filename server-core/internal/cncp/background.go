package cncp

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// ===========================================================================
// 背景图代理：面板自己去取图，再发给客户端
// ===========================================================================
//
// ===========================================================================
// 为什么必须这么做（2026-09-25 实测踩到）
// ===========================================================================
// 站长报「背景图有时候加载不出来」，图只有 1MB。查下来根因不在客户端：
//
//	2026-09-25 实测线上那个地址（Gitee 的**带签名直链**）：
//	    curl -A "ClashClient-Background" → HTTP 403
//
// 也就是说它不是"有时候"失败，而是**一直失败**；用户偶尔还能看到背景图，
// 是因为他手机上还留着以前下载成功的缓存副本（缓存一被清掉就再也不出现了）。
//
// 这类第三方直链的问题不是个例，而是常态：
//
//	· 带签名的直链**会过期**（Gitee / OSS / 各类图床都有）
//	· 图床普遍有**防盗链**（按 UA / Referer / 境外 IP 拒绝）
//	· 国内图床对**境外 IP** 常常直接拒绝，而客户端连上节点之后就是从境外请求的
//
// 所以背景图**不能**让客户端直连第三方：改由面板抓一次、缓存住、
// 再用面板自己的域名发出去（客户端本来就在访问这个域名，一定通）。
// 顺带解决两件事：客户端不再需要绕过 VPN、也不再花用户的代理流量。
//
// ===========================================================================
// 缓存策略：宁可发旧图，也不要没有图
// ===========================================================================
// 背景图是纯装饰。图床挂了的时候，发一张**上次成功抓到的旧图**远好过
// 让用户对着一片纯色 —— 所以取图失败时会退回缓存副本（哪怕已经过期），
// 只在"从没成功抓到过"时才真的失败（客户端退回纯色背景）。
//
// ⚠️ 缓存**同时落盘**（见 remoteBackgroundPath）：只放内存的话，
// 面板一重启（比如我每次部署）缓存就没了 —— 而那一刻图床恰好不通，
// 用户就会突然看到纯色背景。落盘之后重启也不怕。
type backgroundCache struct {
	mutex   sync.Mutex
	entries map[string]*backgroundEntry
}

// backgroundEntry 是**一个地址**的缓存条目。
//
// ===========================================================================
// 为什么要按地址分条（2026-10："随机背景"上线后改成 map）
// ===========================================================================
// 以前只有一张图，一个 struct 就够了。现在站长可以配一组图、客户端每次
// 随机取其中一张 —— 如果内存缓存还是"单槽"，客户端交替请求不同索引时
// 每次都会把上一张挤掉、又去撞一次上游，等于把图床当靶子打。
// 按地址分条之后，每张图各自有自己的一份缓存与失败退避。
type backgroundEntry struct {
	data        []byte
	contentType string
	fetchedAt   time.Time
	// failedAt 是最近一次抓取失败的时刻。
	//
	// 为什么要记它：抓取失败时我们不会清掉缓存，于是**每一个**客户端请求都会
	// 再试一次上游 —— 图床挂掉的时候那等于拿面板去撞人家的限流。
	// 记下失败时刻，[backgroundRetryDelay] 之内不再重试，直接发缓存副本。
	failedAt time.Time
}

// backgroundTTL 是缓存多久之后**尝试**重取一次。
//
// 失败时不会清掉缓存（内存与磁盘都留着），见 BackgroundImage。
const backgroundTTL = 6 * time.Hour

// backgroundRetryDelay 是抓取失败之后多久才再试一次上游。
//
// 5 分钟：既不会让图床挂了的时候被我们反复捶，也能在它恢复后很快接上。
const backgroundRetryDelay = 5 * time.Minute

// backgroundMaxBytes 是单张图的上限，与客户端的 BackgroundImage.MAX_BYTES 一致。
const backgroundMaxBytes = 8 << 20

// backgroundFetchTimeout 是面板取图自己的超时。
const backgroundFetchTimeout = 20 * time.Second

// backgroundSource 是"一张可下发的背景图"。
//
// 索引（0 起）就是客户端 `/bg?i=N` 里的 N。
type backgroundSource struct {
	// originalURL 是站长填的第三方地址；本地图为空。
	originalURL string
	// local 为真表示这一条是**站长上传到面板**的那张图。
	local bool
	// version 是客户端缓存键（本地图 = 内容指纹，第三方 = 地址哈希）。
	version string
}

// backgroundSources 返回当前生效的背景图清单（顺序即索引）。
//
// ===========================================================================
// 本地图优先，且**独占**整个清单
// ===========================================================================
// 站长一旦上传了图，就只发这一张 —— 上传这个动作本身就是"我不想再依赖图床"
// 的表达（见 SaveLocalBackground 的注释）。此时即便 `client_background_url`
// 里还留着一堆地址，也不该再被拿来随机。
//
// 第三方地址池：`client_background_url` 里**一行一个**（也认逗号/分号），
// 客户端选「随机」时每次从里面挑一张。
func (s *Service) backgroundSources() []backgroundSource {
	if image, err := readLocalBackground(s.localBackgroundPath()); err == nil {
		return []backgroundSource{{local: true, version: image.version}}
	} else if !errors.Is(err, errNoLocalBackground) {
		slog.Warn("failed to read the locally uploaded background image", "error", err)
	}

	urls := splitBackgroundURLs(s.setting("client_background_url", ""))

	sources := make([]backgroundSource, 0, len(urls))
	for _, url := range urls {
		sources = append(sources, backgroundSource{originalURL: url, version: backgroundVersion(url)})
	}

	return sources
}

// splitBackgroundURLs 把设置里的多行文本切成一组合法地址。
//
// 校验规则与单张时完全一致（只认 http/https、不含空白）—— 一个填错的地址
// 只让它自己这一条被丢掉，而不是把整组图都作废。
// 换行、逗号、分号都当分隔符：站长从表格/文档里粘一串地址时这三种最常见。
func splitBackgroundURLs(raw string) []string {
	fields := strings.FieldsFunc(raw, func(r rune) bool {
		return r == '\n' || r == '\r' || r == ',' || r == ';'
	})

	urls := make([]string, 0, len(fields))

	for _, field := range fields {
		url := strings.TrimSpace(field)
		if url == "" {
			continue
		}

		if !strings.HasPrefix(url, "http://") && !strings.HasPrefix(url, "https://") {
			slog.Warn("background image protocol unsupported; ignored", "url", url)

			continue
		}

		// 换行/空格进 URL 会变成请求错误，而且日志里看不出来
		if strings.ContainsAny(url, " \t") {
			slog.Warn("background image URL contains whitespace; ignored", "url", url)

			continue
		}

		urls = append(urls, url)
	}

	return urls
}

// BackgroundVersionAt 返回第 index 张图的版本号（客户端缓存键 / ETag）。
//
// 越界返回空串 —— 没有版本号时客户端会带上空查询串，服务端按"取不到"处理。
func (s *Service) BackgroundVersionAt(index int) string {
	sources := s.backgroundSources()
	if index < 0 || index >= len(sources) {
		return ""
	}

	return sources[index].version
}

// BackgroundAt 返回第 index 张图的字节与 Content-Type。
//
// 本地图（`sources[index].local`）直接读盘；第三方地址走"抓一次、缓存住"。
// 索引越界 → 报错（handler 会转成 404，客户端安静退回纯色背景）。
func (s *Service) BackgroundAt(now time.Time, index int) ([]byte, string, error) {
	sources := s.backgroundSources()
	if index < 0 || index >= len(sources) {
		return nil, "", errors.New("背景图索引越界")
	}

	source := sources[index]

	// ---- 站长上传的图：直接读，不走网络 ----
	if source.local {
		image, err := readLocalBackground(s.localBackgroundPath())
		if err != nil {
			if !errors.Is(err, errNoLocalBackground) {
				slog.Warn("failed to read the locally uploaded background image", "error", err)
			}

			return nil, "", err
		}

		return image.data, image.contentType, nil
	}

	return s.remoteBackgroundAt(now, source.originalURL)
}

// remoteBackgroundAt 是"抓第三方地址 + 缓存"的那条路（按地址分条缓存）。
func (s *Service) remoteBackgroundAt(now time.Time, url string) ([]byte, string, error) {
	cache := &s.background
	cache.mutex.Lock()
	defer cache.mutex.Unlock()

	if cache.entries == nil {
		cache.entries = map[string]*backgroundEntry{}
	}

	entry := cache.entries[url]
	if entry == nil {
		entry = &backgroundEntry{}
		cache.entries[url] = entry
	}

	// ---- 1) 内存里那份还新鲜 → 直接用 ----
	if len(entry.data) > 0 && now.Sub(entry.fetchedAt) < backgroundTTL {
		return entry.data, entry.contentType, nil
	}

	// ---- 2) 刚失败过 → 这一轮别再撞上游（发缓存副本，没有就报错）----
	if !entry.failedAt.IsZero() && now.Sub(entry.failedAt) < backgroundRetryDelay {
		return s.cachedBackgroundLocked(entry, url, "上一步刚失败，稍后再试")
	}

	// ---- 3) 真去抓一次 ----
	data, contentType, err := fetchBackground(url)
	if err != nil {
		entry.failedAt = now

		return s.cachedBackgroundLocked(entry, url, err.Error())
	}

	entry.data = data
	entry.contentType = contentType
	entry.fetchedAt = now
	entry.failedAt = time.Time{}

	// 落盘：面板重启之后还在（见 remoteBackgroundPath 的说明）
	if writeErr := writeBackgroundFile(s.remoteBackgroundPath(url), data); writeErr != nil {
		slog.Warn("failed to persist background image cache (delivery unaffected)", "url", url, "error", writeErr)
	}

	slog.Info("background image cached", "url", url, "bytes", len(data), "type", contentType)

	return data, contentType, nil
}

// cachedBackgroundLocked 在上游取不到图时，尽量拿一份旧的出来。
//
// 顺序：内存 → 磁盘（上一次成功抓到的）→ 真没有才报错。
// 磁盘那一份是"面板重启后仍然有图"的关键：内存缓存随进程消失，
// 而背景图恰恰是那种"用户一打开就要看到"的东西。
//
// ⚠️ **调用方必须已经持有 cache.mutex**（函数名里的 Locked 就是这个意思）。
func (s *Service) cachedBackgroundLocked(
	entry *backgroundEntry,
	url string,
	reason string,
) ([]byte, string, error) {
	if len(entry.data) > 0 {
		slog.Warn("background image fetch failed; using the in-memory copy", "url", url, "reason", reason)

		return entry.data, entry.contentType, nil
	}

	if data, contentType, err := readImageFile(s.remoteBackgroundPath(url)); err == nil {
		// 装进内存，但**不更新 fetchedAt**：这样下次请求还会去试上游，
		// 一旦图床恢复就自动换成新的。
		entry.data = data
		entry.contentType = contentType

		slog.Warn("background image fetch failed; using the disk copy", "url", url, "reason", reason)

		return data, contentType, nil
	}

	slog.Warn("background image fetch failed and no copy is available", "url", url, "reason", reason)

	return nil, "", errors.New("背景图暂时取不到：" + reason)
}

/* --------------------------------------------------- 站长上传到面板的背景图 */

// ===========================================================================
// 为什么要有"上传"这条路（2026-09-25 第二次踩到）
// ===========================================================================
// 上一版把"客户端直连图床"改成"面板转发 + 缓存"，但**图床那一端还是不可靠**：
//
//	· Gitee 的带签名直链 → 签名过期，403；
//	· 换成不带签名的 raw 直链 → `Route error: ["Access denied", 4]`（仓库是私有的）。
//
// 只要图在别人家，站长随时可能因为"对方的一个策略"而失去它，而他能做的
// 只有换一个地址 —— 换来的下一个地址同样会过期。
//
// 所以给一条**不依赖任何第三方**的路：图传进面板、和数据库放在同一个目录、
// 由 /bg 发出去。上传之后即使 `client_background_url` 是坏的也不影响显示。

// localBackgroundName 是上传图在数据目录里的文件名。
//
// 固定文件名（不带哈希）：它只有一份，"换图"就是覆盖它。
// 版本号按**内容**算（见 readLocalBackground），所以覆盖之后客户端会自动重下。
const localBackgroundName = "background.img"

// errNoLocalBackground 表示"站长还没上传过"（正常状态，不是错误）。
var errNoLocalBackground = errors.New("站长还没有上传背景图")

// localBackground 是读出来的本地图（含用来做缓存键的指纹）。
type localBackground struct {
	data        []byte
	contentType string
	// version 是内容指纹（sha256 前 8 字节的十六进制）。
	//
	// 它同时是 meta.background.version 与 /bg 的 ETag：换了图 → 指纹变 →
	// 客户端重新下载。按内容算而不是按修改时间：覆盖成同一张图时修改时间会变
	// （客户端白下一次），而内容没变就不该重下。
	version string
}

// localBackgroundPath 返回上传图在磁盘上的位置。
func (s *Service) localBackgroundPath() string {
	return filepath.Join(s.store.Dir(), localBackgroundName)
}

// remoteBackgroundPath 返回"从第三方地址抓到的那张图"在磁盘上的缓存路径。
//
// 文件名里带**地址的哈希**：站长换了地址就自然换一个文件，
// 旧的不会被误用（也就不需要"清理"这种容易写错的逻辑）。
func (s *Service) remoteBackgroundPath(url string) string {
	return filepath.Join(s.store.Dir(), "background.remote-"+backgroundVersion(url)+".img")
}

// readImageFile 读一个已经落盘的图片文件（并认一下它是不是图片）。
func readImageFile(path string) ([]byte, string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, "", err
	}

	if len(raw) == 0 {
		return nil, "", errors.New("缓存文件是空的")
	}

	contentType := sniffImageType(raw)
	if contentType == "" {
		return nil, "", errors.New("缓存文件不是图片")
	}

	return raw, contentType, nil
}

// writeBackgroundFile 原子地写一个图片文件（先写临时文件再改名）。
//
// 直接往目标写的话，写到一半失败会留下**半张图**：它"看起来存在"，
// 于是 /bg 一直 200 但内容坏的，客户端解码失败后一片纯色，谁也不知道为什么。
func writeBackgroundFile(path string, data []byte) error {
	tmp := path + ".tmp"

	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}

	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)

		return err
	}

	return nil
}

// readLocalBackground 读本地上传的图；没上传过时返回 errNoLocalBackground。
//
// 每次调用都真的读盘并算指纹：文件最大 8MB，而 /bg 与 meta 都不是高频接口
// （客户端启动时各拿一次）。为省这点开销加一层内存缓存，换来的是
// "换了图不生效"这类难查的问题，不划算。
func readLocalBackground(path string) (localBackground, error) {
	raw, err := os.ReadFile(path)

	if errors.Is(err, os.ErrNotExist) {
		return localBackground{}, errNoLocalBackground
	}

	if err != nil {
		return localBackground{}, fmt.Errorf("读取背景图文件失败：%w", err)
	}

	if len(raw) == 0 {
		return localBackground{}, errors.New("背景图文件是空的")
	}

	contentType := sniffImageType(raw)
	if contentType == "" {
		return localBackground{}, errors.New("背景图文件不是图片（认不出文件头）")
	}

	sum := sha256.Sum256(raw)

	return localBackground{
		data:        raw,
		contentType: contentType,
		version:     hex.EncodeToString(sum[:8]),
	}, nil
}

// SaveLocalBackground 把站长上传的字节存成面板自己的背景图。
//
// 校验三件事：不是空的、不超过上限、**确实是图片**（按文件头认，
// 不信浏览器给的 Content-Type）。任何一个不过都直接拒绝 ——
// 存进去再让客户端解码失败，是那种"看不到任何报错"的坏结果。
func (s *Service) SaveLocalBackground(data []byte) error {
	if len(data) == 0 {
		return errors.New("上传的文件是空的")
	}

	if len(data) > backgroundMaxBytes {
		return fmt.Errorf("图片超过 %d MB 上限", backgroundMaxBytes>>20)
	}

	if sniffImageType(data) == "" {
		return errors.New("这不是图片（只支持 jpg / png / gif / webp / bmp）")
	}

	path := s.localBackgroundPath()

	// 先写临时文件再改名：直接往目标文件写的话，写到一半失败（磁盘满 / 进程被杀）
	// 会留下半张图 —— 而它"看起来存在"，于是 /bg 每次 200 但内容是坏的，
	// 客户端解码失败只剩纯色，谁也不知道为什么。
	tmp := path + ".tmp"

	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return fmt.Errorf("保存背景图失败：%w", err)
	}

	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)

		return fmt.Errorf("保存背景图失败：%w", err)
	}

	// 顺手清掉第三方那份缓存：否则下次抓取失败时可能把旧图又发出去
	s.background.mutex.Lock()
	s.background.entries = map[string]*backgroundEntry{}
	s.background.mutex.Unlock()

	slog.Info("background image updated (owner upload)", "bytes", len(data), "type", sniffImageType(data))

	return nil
}

// ClearLocalBackground 删掉站长上传的图（之后回到"抓第三方地址"那条路）。
func (s *Service) ClearLocalBackground() error {
	path := s.localBackgroundPath()

	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("删除背景图失败：%w", err)
	}

	slog.Info("background image deleted (the owner-uploaded one)")

	return nil
}

// LocalBackgroundInfo 给后台用：有没有上传过、多大、指纹。
func (s *Service) LocalBackgroundInfo() (exists bool, size int, version string) {
	image, err := readLocalBackground(s.localBackgroundPath())
	if err != nil {
		return false, 0, ""
	}

	return true, len(image.data), image.version
}

// fetchBackground 抓一次图（带大小上限与类型校验）。
func fetchBackground(url string) ([]byte, string, error) {
	client := &http.Client{Timeout: backgroundFetchTimeout}

	request, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return nil, "", fmt.Errorf("背景图地址无法解析：%w", err)
	}

	// 带上 UA：不少图床对"没有 UA 的请求"直接拒绝，而 Go 默认就有一个
	// `Go-http-client/1.1` —— 那个 UA 恰恰是最容易被防盗链拦下的。
	request.Header.Set("User-Agent", "Cncp-Panel/1.0 (background image proxy)")

	response, err := client.Do(request)
	if err != nil {
		return nil, "", fmt.Errorf("抓取背景图失败：%w", err)
	}
	defer response.Body.Close()

	if response.StatusCode < 200 || response.StatusCode > 299 {
		// 403 一般就是"直链签名过期"或"防盗链"——把状态码原样记下来，
		// 排障时一眼就能分清是图床拒绝还是地址写错了。
		return nil, "", fmt.Errorf("背景图返回 HTTP %d", response.StatusCode)
	}

	// 多读 1 字节：用来判断"是不是超过了上限"
	limited := io.LimitReader(response.Body, backgroundMaxBytes+1)

	body, err := io.ReadAll(limited)
	if err != nil {
		return nil, "", fmt.Errorf("读取背景图失败：%w", err)
	}

	if len(body) > backgroundMaxBytes {
		return nil, "", fmt.Errorf("背景图超过 %d 字节上限", backgroundMaxBytes)
	}

	if len(body) == 0 {
		return nil, "", errors.New("背景图是空的")
	}

	contentType := detectImageType(body, response.Header.Get("Content-Type"))
	if contentType == "" {
		return nil, "", errors.New("这个地址返回的不是图片")
	}

	return body, contentType, nil
}

// detectImageType 决定回给客户端的 Content-Type。
//
// 优先**按文件头判断**，而不是信响应头：图床返回的 Content-Type 经常是
// `application/octet-stream`（Gitee 的 raw 就是这样），照抄的话客户端
// 拿到的类型是错的。只有认不出文件头时才退回响应头。
func detectImageType(body []byte, headerType string) string {
	headerType = strings.ToLower(strings.TrimSpace(strings.Split(headerType, ";")[0]))

	if detected := sniffImageType(body); detected != "" {
		return detected
	}

	if strings.HasPrefix(headerType, "image/") {
		return headerType
	}

	return ""
}

// sniffImageType 按 magic bytes 认图片格式（只认常见的四种）。
func sniffImageType(body []byte) string {
	switch {
	case len(body) >= 3 && body[0] == 0xFF && body[1] == 0xD8 && body[2] == 0xFF:
		return "image/jpeg"
	case len(body) >= 8 && string(body[:8]) == "\x89PNG\r\n\x1a\n":
		return "image/png"
	case len(body) >= 6 && (string(body[:6]) == "GIF87a" || string(body[:6]) == "GIF89a"):
		return "image/gif"
	case len(body) >= 12 && string(body[:4]) == "RIFF" && string(body[8:12]) == "WEBP":
		return "image/webp"
	case len(body) >= 2 && body[0] == 'B' && body[1] == 'M':
		return "image/bmp"
	}

	return ""
}
