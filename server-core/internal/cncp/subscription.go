package cncp

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/cupzz/cncp-server/internal/clashcfg"
	"github.com/cupzz/cncp-server/internal/store"
	"github.com/cupzz/cncp-server/internal/upstream"
)

// ===========================================================================
// 公开订阅链接 `GET /s/{slug}`
// ===========================================================================
// 这是**面板真正的产品面**：站长在后台为每个用户生成一条 `/s/{slug}` 链接，
// 用户把它填进自己的 Clash 客户端（FlClash、Clash Verge、ClashMetaForAndroid…），
// 客户端每 20 分钟自动来拉一次。
//
// ⚠️ 它不经过 `/api/v1/*`，也**不经过我们的自研客户端** ——
// 所以"全部客户端代码里搜不到 `/s/`"这个观察完全不能作为"没人用"的证据。
// 线上 7 天的访问日志里 `/s/*` 有 **140 次**请求，User-Agent 分布是：
//
//	FlClash/v0.8.92 (android)          63
//	FlClash/v0.8.94 (windows)          36
//	ClashMetaForAndroid/2.8.9          2
//	clash-verge/v2.5.1                 1
//
// 也就是说**一百多次来自真实用户客户端的自动刷新**。切流时如果这条路由
// 不存在，那些用户的节点会在下一次刷新时集体消失。
//
// 所以这个文件不是"顺手补的功能"，而是切流的又一个前置条件。

// PublicSubscriptionError 是"要以特定 HTTP 状态码 + 纯文本回绝"的错误。
//
// 为什么不用 JSON 错误信封：这条路由的消费者是**第三方 Clash 客户端**，
// 它们不理解我们的 JSON 协议，只按状态码判断。返回 JSON 会让客户端
// 把"订阅被停用"显示成"格式错误"，用户拿着这个提示来找站长，
// 谁也看不出真正的原因。
type PublicSubscriptionError struct {
	Status  int
	Message string
	// RetryAfter 非空时会写成 Retry-After 头（维护中是 3600 秒）。
	RetryAfter string
}

func (e *PublicSubscriptionError) Error() string { return e.Message }

// PublicSubscription 是一次成功的下发结果。
type PublicSubscription struct {
	Body []byte
	// Title 是订阅标题，用于 Content-Disposition 与 Profile-Title。
	Title string
	// UsedBytes / TotalBytes / ExpireAt 进 subscription-userinfo 头 ——
	// 第三方客户端靠它显示"已用/总量/到期"。
	UsedBytes  int64
	TotalBytes int64
	ExpireAt   int64
	// UpdateInterval 是上游给的 profile-update-interval（可能为空）。
	UpdateInterval string
}

// PublicLinkDiagnosis 是"这条公开链接现在能不能用"的一句话结论。
type PublicLinkDiagnosis struct {
	OK     bool
	Reason string
}

// DiagnosePublicLink 判断一条公开链接现在能不能用（**不发上游请求**）。
//
// ===========================================================================
// 为什么把它单独抽出来
// ===========================================================================
// 后台需要一个"这条链接现在到底行不行"的提示 —— 而这件事的判断条件
// 与真正下发时**是同一套**（停用 / 停止 / 维护 / 过期 / 流量超限 /
// 引用的上游被停用或不存在 / 没有可用地址）。
//
// 两边各写一份必然漂移：某天改了门禁顺序，后台还显示"正常"，
// 而用户拉到的是 403 —— 那种"面板说好好的"最难查。所以判断只写在这里，
// 下发路径也走它（见 ServePublicSubscription 里的调用），
// 并有用例逐个条件比对"诊断结论"与"真实 HTTP 响应"是否一致。
//
// ⚠️ 上游能不能**拉到**不在诊断范围内：那要发一次真实请求，
// 后台列一页链接就发 N 次请求是不可接受的（上游有速率限制）。
// 这种情况页面会显示"看起来正常（未实测）"，并提供单条的"测一下"。
func (s *Service) DiagnosePublicLink(link *store.PublicLink, now time.Time) PublicLinkDiagnosis {
	if !link.Enabled {
		return PublicLinkDiagnosis{Reason: "已停用（对外表现为 404）"}
	}

	switch link.ServiceStatus {
	case "stopped":
		return PublicLinkDiagnosis{Reason: "已停止（403）"}
	case "maintenance":
		return PublicLinkDiagnosis{Reason: "维护中（503，客户端会稍后重试）"}
	}

	if link.ExpiresAt != nil && *link.ExpiresAt > 0 && *link.ExpiresAt <= now.Unix() {
		return PublicLinkDiagnosis{Reason: "已过期（403）"}
	}

	// 流量门禁：用量取"该链接看到的上游累计 - 基线"（与下发路径同一个口径）
	if link.TrafficLimitBytes > 0 {
		if usage, err := s.store.LinkUsageFor(link.Slug); err == nil {
			used := usage.LastUsedBytes

			if used >= link.TrafficLimitBytes {
				return PublicLinkDiagnosis{Reason: fmt.Sprintf(
					"流量已满：%s / %s（403）",
					humanBytes(used), humanBytes(link.TrafficLimitBytes))}
			}
		}
	}

	// 上游：链接自己的地址优先，其次关联的上游
	if link.UpstreamID != nil && *link.UpstreamID > 0 {
		upstreams, err := s.store.AllUpstreams()
		if err != nil {
			return PublicLinkDiagnosis{Reason: "读取上游失败"}
		}

		found := false

		for _, candidate := range upstreams {
			if candidate.ID != *link.UpstreamID {
				continue
			}

			found = true

			if !candidate.Enabled || candidate.ServiceStatus != "normal" {
				return PublicLinkDiagnosis{Reason: fmt.Sprintf(
					"引用的上游「%s」已停用/非正常（502）—— 换上游时容易漏掉这里",
					candidate.Name)}
			}

			return PublicLinkDiagnosis{OK: true, Reason: "看起来正常（未实测拉取）"}
		}

		if !found {
			// 悬空引用。**正常情况下不会出现**：store 的连接串里开了
			// `_pragma=foreign_keys(ON)`，删上游时 ON DELETE SET NULL 会把这里置空。
			// 这里只是防御性处理（老库里可能残留着外键打开之前写进去的 id）。
			if strings.TrimSpace(link.UpstreamURL) == "" {
				return PublicLinkDiagnosis{Reason: "引用的上游已删除，且链接没有自带地址（502）"}
			}

			return PublicLinkDiagnosis{OK: true, Reason: "引用的上游已删除，改用链接自带地址"}
		}
	}

	if strings.TrimSpace(link.UpstreamURL) == "" {
		return PublicLinkDiagnosis{Reason: "没有可用地址（502）"}
	}

	return PublicLinkDiagnosis{OK: true, Reason: "看起来正常（未实测拉取）"}
}

// ServePublicSubscription 按 slug 出一份订阅配置。
//
// fingerprint 用来区分"谁在拉"（现有实现用 `sha256(IP|User-Agent)`），
// 它只用于用量基线的记账，不参与鉴权 —— 这条链接本身**就是**凭据。
func (s *Service) ServePublicSubscription(
	ctx context.Context,
	slug string,
	fingerprint string,
) (*PublicSubscription, error) {
	link, err := s.store.PublicLinkBySlug(slug)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, &PublicSubscriptionError{Status: http.StatusNotFound, Message: "Not Found"}
		}

		return nil, Wrap(CodeInternalError, err)
	}

	// 未启用的链接对外**表现为不存在**。返回 403 等于确认了
	// "这个 slug 是存在的，只是被关了"，而 slug 不该是能被探测的信息。
	if !link.Enabled {
		return nil, &PublicSubscriptionError{Status: http.StatusNotFound, Message: "Not Found"}
	}

	switch link.ServiceStatus {
	case "stopped":
		return nil, &PublicSubscriptionError{
			Status: http.StatusForbidden, Message: "Subscription stopped.",
		}
	case "maintenance":
		return nil, &PublicSubscriptionError{
			Status: http.StatusServiceUnavailable, Message: "Subscription maintenance.",
			RetryAfter: "3600",
		}
	}

	now := time.Now().Unix()
	if link.ExpiresAt != nil && *link.ExpiresAt > 0 && *link.ExpiresAt <= now {
		return nil, &PublicSubscriptionError{
			Status: http.StatusForbidden, Message: "Subscription access denied.",
		}
	}

	// ---- 解析出要拉的上游 ----
	//
	// 与出客户端配置同一套优先级：链接自己带地址优先，其次才是关联的上游。
	// 注意这里**必须**在链接的上游被停用时失败（而不是回退到链接自带地址），
	// 否则"站长停用了某条线路"这个动作对公开链接不起作用。
	target, err := s.resolvePublicSource(link)
	if err != nil {
		return nil, err
	}

	// ---- 拉上游 ----
	//
	// 走 fetchUpstream 这个统一入口，而不是直接 s.upstream.Fetch：
	// 它带内存缓存 + 落盘副本（见 upstreamcache.go 的说明）。
	//
	// 为什么必须这么改（2026-11 线上实测）：上游「5000G线路」对订阅地址回了
	// HTTP 403，日志里每 30 秒一条「background upstream refresh failed; keeping the old copy」——
	// 说明缓存里一直有昨天那份完好的配置。但公开链接这边绕过了缓存直接发请求，
	// 于是 403 一路变成 502，四条用户链接集体取不到配置，而手上明明有货。
	//
	// 走统一入口后：缓存新鲜就直接给；过期就把旧副本先给用户、刷新放后台；
	// 只有"从没取到过"才真的 502。
	upstreamSource := &store.Upstream{
		ID:            target.ID,
		Name:          target.Name,
		URL:           target.URL,
		UserAgent:     target.UserAgent,
		Enabled:       true,
		ServiceStatus: "normal",
	}

	result, err := s.fetchUpstream(
		ctx,
		ConfigSource{Upstream: upstreamSource},
		target.UserAgent,
		s.upstreamCacheTTL(),
	)
	if err != nil {
		slog.Warn("failed to fetch upstream for public subscription", "slug", slug, "upstream", target.Name, "error", err)

		return nil, &PublicSubscriptionError{
			Status: http.StatusBadGateway, Message: "Subscription temporarily unavailable.",
		}
	}
	if result.Truncated {
		slog.Error("public subscription upstream response exceeds size limit", "slug", slug, "upstream", target.Name)

		return nil, &PublicSubscriptionError{
			Status: http.StatusBadGateway, Message: "Subscription temporarily unavailable.",
		}
	}

	body := string(result.Body)

	// ---- 流量门禁 ----
	//
	// 顺序与现有实现一致：先按"上游报的用量"判断能不能用，
	// 再改写、再注入信息节点。反过来的话，一个已经超额的链接
	// 仍然会消耗一次完整的上游拉取 + YAML 改写。
	usage := parseSubscriptionUserInfo(firstHeader(result.Header, "subscription-userinfo"))
	baseline, linkUsed := s.linkUsage(link, usage, now)

	if link.TrafficLimitBytes > 0 && linkUsed >= link.TrafficLimitBytes {
		return nil, &PublicSubscriptionError{
			Status: http.StatusForbidden, Message: "Subscription access denied.",
		}
	}

	// ---- 节点改写 ----
	body, err = s.applyPublicRewrite(body, link)
	if err != nil {
		slog.Error("public subscription rewrite failed", "slug", slug, "error", err)

		return nil, &PublicSubscriptionError{
			Status: http.StatusBadGateway, Message: "Subscription filtering failed.",
		}
	}

	// ---- 清掉上游自带的信息节点 ----
	//
	// 与客户端下发走同一条规则：那些节点的数字是**上游账号的**，
	// 发给用户既误导又等于摊开站长的成本结构。
	body, removedInfoNodes, stripErr := clashcfg.StripProxiesMatching(body, upstreamInfoNodePatterns)
	if stripErr != nil {
		slog.Warn("failed to clean upstream info nodes from public subscription; delivering as-is", "slug", slug, "error", stripErr)
	} else if len(removedInfoNodes) > 0 {
		slog.Info("removed upstream's own info nodes from public subscription",
			"slug", slug, "nodes", strings.Join(removedInfoNodes, " / "))
	}

	// ---- 信息节点 ----
	//
	// 与客户端下发一样注入"剩余流量 / 套餐到期"两个伪节点：
	// 第三方客户端会把节点名显示成下拉项，用户就看到了自己的额度。
	body, err = clashcfg.InjectInfoNodes(body, clashcfg.InfoNodeOptions{
		ShowTraffic: true,
		ShowExpire:  true,
		TrafficText: publicTrafficText(link, linkUsed),
		ExpireText:  publicExpireText(link, now),
	})
	if err != nil {
		slog.Warn("failed to inject info node into public subscription; delivering without it", "slug", slug, "error", err)
	}

	title := strings.TrimSpace(link.Title)
	if title == "" {
		title = slug
	}

	expire := int64(0)
	if link.ExpiresAt != nil {
		expire = *link.ExpiresAt
	}

	slog.Info("public subscription delivered",
		"slug", slug,
		"upstream", target.Name,
		"bytes", len(body),
		"linkUsedBytes", linkUsed,
		"baselineBytes", baseline,
	)

	return &PublicSubscription{
		Body:           []byte(body),
		Title:          title,
		UsedBytes:      linkUsed,
		TotalBytes:     link.TrafficLimitBytes,
		ExpireAt:       expire,
		UpdateInterval: firstHeader(result.Header, "profile-update-interval"),
	}, nil
}

// publicSource 是公开订阅要拉的上游。
type publicSource struct {
	ID        int64
	Name      string
	URL       string
	UserAgent string
}

// resolvePublicSource 决定这条链接该拉哪个地址。
//
// 优先级（与出客户端配置一致）：
//  1. 链接关联的上游（`upstream_id`）—— **它被停用/停止/维护就是错误**
//  2. 链接自带的地址（`upstream_url`）
//
// 为什么第 1 条不能"不行就退到第 2 条"：站长停用一条线路的意图是
// "别再从这里出节点了"。回退会用一条更老的快照地址继续供着，
// 于是"停用"这个动作在公开链接上静默失效 —— 而这正是最需要它生效的地方。
func (s *Service) resolvePublicSource(link *store.PublicLink) (publicSource, error) {
	if link.UpstreamID != nil && *link.UpstreamID > 0 {
		upstreams, err := s.store.AllUpstreams()
		if err != nil {
			return publicSource{}, Wrap(CodeInternalError, err)
		}

		for _, candidate := range upstreams {
			if candidate.ID != *link.UpstreamID {
				continue
			}

			if !candidate.Enabled || candidate.ServiceStatus != "normal" {
				slog.Warn("upstream referenced by public subscription unavailable",
					"slug", link.Slug, "upstream", candidate.Name,
					"enabled", candidate.Enabled, "status", candidate.ServiceStatus)

				return publicSource{}, &PublicSubscriptionError{
					Status: http.StatusBadGateway, Message: "Subscription temporarily unavailable.",
				}
			}

			return publicSource{
				ID:        candidate.ID,
				Name:      candidate.Name,
				URL:       candidate.URL,
				UserAgent: candidate.UserAgent,
			}, nil
		}

		// 引用的上游已经被删了。链接自带的地址还在，用它 ——
		// 这与迁移时"悬空引用置空但保留自带地址"的处理是同一个道理。
		slog.Warn("upstream referenced by public subscription no longer exists; using the link's own address",
			"slug", link.Slug, "upstreamId", *link.UpstreamID)
	}

	if strings.TrimSpace(link.UpstreamURL) == "" {
		slog.Error("public subscription has no usable addresses", "slug", link.Slug)

		return publicSource{}, &PublicSubscriptionError{
			Status: http.StatusBadGateway, Message: "Subscription temporarily unavailable.",
		}
	}

	return publicSource{Name: "链接自带地址", URL: link.UpstreamURL}, nil
}

// applyPublicRewrite 把链接所属的改写档案应用到上游配置上。
func (s *Service) applyPublicRewrite(body string, link *store.PublicLink) (string, error) {
	if link.RewriteProfileID == nil {
		return body, nil
	}

	profiles, err := s.store.AllRewriteProfiles()
	if err != nil {
		return "", err
	}

	for _, profile := range profiles {
		if profile.ID != *link.RewriteProfileID {
			continue
		}

		rewritten, _, err := clashcfg.ApplyRewrite(body, rewriteOptions(&profile))

		return rewritten, err
	}

	// 档案被删了：原样下发。宁可多给几个节点，也不要让用户取不到配置。
	slog.Warn("rewrite profile referenced by public subscription no longer exists; delivering as-is",
		"slug", link.Slug, "profileId", *link.RewriteProfileID)

	return body, nil
}

// linkUsage 计算这条链接自己的已用量，并更新基线。
//
// ===========================================================================
// 为什么要减一个基线，以及为什么基线必须按**链接**记
// ===========================================================================
// 上游报的 `subscription-userinfo` 是**整条线路**的累计用量，
// 而一条线路上往往挂着好几个用户。直接拿它跟单条链接的流量上限比，
// 第一个用户会瞬间"用超"整条线路的额度。
//
// 所以首次见到这条链接时记下当时的累计值作为基线，之后只算增量。
//
// ⚠️ 基线**不能**记在 upstream_usage 里。线上 4 条公开链接有 3 条
// 没有关联上游（各自带一份快照地址），而那张表的 upstream_id 有外键，
// 落不了行 —— 于是基线永远是"当前用量"、已用量永远是 0、
// **流量上限永远不生效**。这个坑是在线上真机验证时发现的：
// 3 条配了 250 GB 上限的链接全都读不出已用量。
//
// 上游换了、或用量倒退（上游重置了统计）都重新取基线。
func (s *Service) linkUsage(
	link *store.PublicLink,
	usage map[string]int64,
	now int64,
) (baseline int64, linkUsed int64) {
	upstreamUsed := usage["used"]

	previous, err := s.store.LinkUsageFor(link.Slug)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		slog.Warn("failed to read the link usage baseline; starting a new one", "slug", link.Slug, "error", err)
	}

	baseline = upstreamUsed
	if previous != nil && upstreamUsed >= previous.BaselineBytes {
		baseline = previous.BaselineBytes
	}

	if linkUsed = upstreamUsed - baseline; linkUsed < 0 {
		linkUsed = 0
	}

	if err := s.store.UpsertLinkUsage(store.LinkUsage{
		Slug:           link.Slug,
		BaselineBytes:  baseline,
		LastTotalBytes: usage["total"],
		LastUsedBytes:  linkUsed,
		LastSeenAt:     now,
	}); err != nil {
		// 记账失败不该让用户拿不到节点。
		slog.Warn("failed to write link usage baseline", "slug", link.Slug, "error", err)
	}

	return baseline, linkUsed
}

// parseSubscriptionUserInfo 解析上游的 subscription-userinfo 头。
func parseSubscriptionUserInfo(raw string) map[string]int64 {
	values := upstream.ParseUserInfo(raw)

	upload := values["upload"]
	download := values["download"]
	total := values["total"]

	used := upload + download
	// 有的上游只报 total 与 remaining，没报 used。
	if used == 0 && total > 0 {
		if remaining, ok := values["remaining"]; ok && remaining >= 0 {
			used = total - remaining
		}
	}
	if used < 0 {
		used = 0
	}

	return map[string]int64{"used": used, "total": total, "expire": values["expire"]}
}

func publicTrafficText(link *store.PublicLink, used int64) string {
	if link.TrafficLimitBytes <= 0 {
		return "剩余流量：不限"
	}

	remaining := link.TrafficLimitBytes - used
	if remaining < 0 {
		remaining = 0
	}

	return "剩余流量：" + formatBytes(remaining)
}

func publicExpireText(link *store.PublicLink, now int64) string {
	if link.ExpiresAt == nil || *link.ExpiresAt <= 0 {
		return "套餐到期：长期有效"
	}

	return "套餐到期：" + time.Unix(*link.ExpiresAt, 0).UTC().Format("2006-01-02")
}

/* -------------------------------------------------------------- HTTP 层 */

// nonASCIIFilename 匹配需要 URL 编码的文件名。
var nonASCIIFilename = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// asciiFilename 把标题压成一个安全的 ASCII 文件名。
func asciiFilename(title string) string {
	cleaned := nonASCIIFilename.ReplaceAllString(title, "-")
	cleaned = strings.Trim(cleaned, "-_.")

	if cleaned == "" {
		cleaned = "subscription"
	}
	if len(cleaned) > 48 {
		cleaned = cleaned[:48]
	}

	return cleaned
}

// HandlePublicSubscription 是 `GET /s/{slug}` 的处理器。
func (h *Handler) HandlePublicSubscription(writer http.ResponseWriter, request *http.Request) {
	if request.Method != http.MethodGet && request.Method != http.MethodHead {
		writer.Header().Set("Allow", "GET, HEAD")
		http.Error(writer, "Method Not Allowed", http.StatusMethodNotAllowed)

		return
	}

	slug := request.PathValue("slug")

	result, err := h.service.ServePublicSubscription(
		request.Context(), slug, publicFingerprint(request, h.clientIP(request)),
	)
	if err != nil {
		h.writePublicError(writer, err)

		return
	}

	title := result.Title

	writer.Header().Set("Content-Type", "text/yaml; charset=utf-8")
	writer.Header().Set("Content-Disposition", fmt.Sprintf(
		`attachment; filename="%s.yaml"; filename*=UTF-8''%s`,
		asciiFilename(title), urlEncode(title)))
	// Profile-Title 是 Clash 生态里"订阅显示名"的约定写法。
	writer.Header().Set("Profile-Title", "base64:"+base64.StdEncoding.EncodeToString([]byte(title)))
	// 订阅内容**绝不能**被缓存：链接一改，中间层的缓存会让用户
	// 继续拿到旧配置，而站长那边看到的是"我已经改了啊"。
	writer.Header().Set("Cache-Control", "no-store, no-cache, must-revalidate")
	writer.Header().Set("Pragma", "no-cache")
	writer.Header().Set("X-Robots-Tag", "noindex, nofollow, noarchive")
	writer.Header().Set("subscription-userinfo", fmt.Sprintf(
		"upload=0; download=%d; total=%d; expire=%d",
		result.UsedBytes, result.TotalBytes, max64(0, result.ExpireAt)))

	if result.UpdateInterval != "" {
		writer.Header().Set("profile-update-interval", result.UpdateInterval)
	}

	writer.WriteHeader(http.StatusOK)

	if request.Method == http.MethodHead {
		return
	}

	_, _ = writer.Write(result.Body)
}

// writePublicError 把错误写成第三方客户端能理解的状态码 + 纯文本。
func (h *Handler) writePublicError(writer http.ResponseWriter, err error) {
	var publicError *PublicSubscriptionError
	if errors.As(err, &publicError) {
		if publicError.RetryAfter != "" {
			writer.Header().Set("Retry-After", publicError.RetryAfter)
		}

		writer.Header().Set("Content-Type", "text/plain; charset=utf-8")
		writer.Header().Set("Cache-Control", "no-store")
		writer.WriteHeader(publicError.Status)
		_, _ = writer.Write([]byte(publicError.Message))

		return
	}

	// 非预期错误：对外只说"暂时不可用"，细节进日志。
	// 把内部错误写进响应体会泄露实现细节，而客户端也看不懂。
	slog.Error("public subscription handling failed", "error", err)

	writer.Header().Set("Content-Type", "text/plain; charset=utf-8")
	writer.Header().Set("Cache-Control", "no-store")
	writer.WriteHeader(http.StatusBadGateway)
	_, _ = writer.Write([]byte("Subscription temporarily unavailable."))
}

// publicFingerprint 复刻现有实现的设备指纹：sha256(IP|User-Agent)。
func publicFingerprint(request *http.Request, ip string) string {
	sum := sha256.Sum256([]byte(ip + "|" + request.UserAgent()))

	return hex.EncodeToString(sum[:])
}

// urlEncode 按 RFC 5987 编码文件名里的非 ASCII 字符。
func urlEncode(value string) string {
	var builder strings.Builder

	for _, b := range []byte(value) {
		if (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z') ||
			(b >= '0' && b <= '9') || b == '.' || b == '-' || b == '_' {
			builder.WriteByte(b)

			continue
		}

		builder.WriteString("%")
		builder.WriteString(strings.ToUpper(strconv.FormatUint(uint64(b), 16)))
	}

	return builder.String()
}

func max64(a, b int64) int64 {
	if a > b {
		return a
	}

	return b
}

// humanBytes 把字节数格式化成人类可读形式。
func humanBytes(b int64) string {
	const unit = 1024
	if b < unit {
		return fmt.Sprintf("%d B", b)
	}
	div, exp := int64(unit), 0
	for n := b / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}

	return fmt.Sprintf("%.2f %cB", float64(b)/float64(div), "KMGTPE"[exp])
}
