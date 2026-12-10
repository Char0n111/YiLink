package cncp_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cupzz/cncp-server/internal/cncp"
	"github.com/cupzz/cncp-server/internal/upstream"
)

// ===========================================================================
// 客户端背景图（meta.background）
// ===========================================================================
// 这一组设置只有两个键，但每一个"填错"的方式都是**静默**的：
//
//	· 地址协议不对（file:// data: 之类）→ 客户端会去读本地文件/内联数据
//	· 地址里混进空格/换行        → 请求失败，日志里只看到一行 URL
//	· 遮罩强度填成 0.9 或 -1     → 界面要么全被遮住、要么花得看不清字
//
// 所以这里逐个把"错值"喂进去，断言服务端**收敛**到安全值，而不是原样下发。

// baseURLForTest 要与测试环境构造 Handler 时传的 baseURL 一致。
const baseURLForTest = "https://panel.example.com"

func TestMetaBackgroundSettings(t *testing.T) {
	read := func(t *testing.T, settings map[string]string) map[string]any {
		t.Helper()

		env := setupEnv(t)
		for key, value := range settings {
			if err := env.data.SetSetting(key, value, "public"); err != nil {
				t.Fatalf("写入设置 %s 失败：%v", key, err)
			}
		}

		status, response := env.call(t, http.MethodGet, "/api/v1/meta", nil, "")
		if status != http.StatusOK {
			t.Fatalf("meta 应返回 200，实际 %d", status)
		}

		data, _ := response["data"].(map[string]any)
		background, ok := data["background"].(map[string]any)
		if !ok {
			t.Fatalf("meta 里必须有 background 对象，实际 %v", data["background"])
		}

		return background
	}

	t.Run("没配时是空地址 + 默认遮罩", func(t *testing.T) {
		background := read(t, nil)

		if got, _ := background["url"].(string); got != "" {
			t.Errorf("没配背景图时 url 应为空串（客户端用纯色背景），实际 %q", got)
		}
		if got, _ := background["dim"].(float64); got != 0.35 {
			t.Errorf("没配时 dim 应为 0.35，实际 %v", background["dim"])
		}
		if got, _ := background["version"].(string); got != "" {
			t.Errorf("没有图时不该有版本号，实际 %q", got)
		}
	})

	t.Run("配了就下发地址与版本号", func(t *testing.T) {
		background := read(t, map[string]string{
			"client_background_url": "https://img.example.com/bg.jpg",
		})

		// ⚠️ 2026-09-25 起下发给客户端的**不是**站长填的那个地址，而是面板自己的
		// /bg（面板取图 + 缓存 + 转发，见 background.go）。第三方直链（Gitee 带签名的
		// 那种）实测一直 403，客户端直连基本必然失败。
		if got, _ := background["url"].(string); got != baseURLForTest+"/bg" {
			t.Errorf("url 应为面板自己的 /bg，实际 %q", got)
		}

		// 版本号是给客户端做缓存判断的：地址不变 = 版本不变（否则每次启动都重下）
		version, _ := background["version"].(string)
		if version == "" {
			t.Error("配了地址就必须有版本号，否则客户端无法判断缓存该不该更新")
		}

		again := read(t, map[string]string{
			"client_background_url": "https://img.example.com/bg.jpg",
		})
		if got, _ := again["version"].(string); got != version {
			t.Errorf("同一个地址的版本号必须稳定，实际 %q vs %q", got, version)
		}
	})

	t.Run("换了地址就换版本号", func(t *testing.T) {
		// 站长换图的常见做法是"文件名后面加 ?v=2"：地址变了，缓存必须失效。
		first := read(t, map[string]string{
			"client_background_url": "https://img.example.com/bg.jpg?v=1",
		})
		second := read(t, map[string]string{
			"client_background_url": "https://img.example.com/bg.jpg?v=2",
		})

		if first["version"] == second["version"] {
			t.Error("地址变了，版本号必须跟着变 —— 否则客户端一直用缓存里的旧图")
		}
	})

	t.Run("不支持的协议一律当作没配", func(t *testing.T) {
		// 这三种都能"读到点东西"：本地文件、内联数据、安卓的 asset。
		// 站长填的时候并不知道这些协议意味着什么，所以直接忽略最安全。
		for _, bad := range []string{
			"file:///etc/passwd",
			"data:image/png;base64,AAAA",
			"content://media/external/images/1",
		} {
			background := read(t, map[string]string{"client_background_url": bad})

			if got, _ := background["url"].(string); got != "" {
				t.Errorf("%q 不该被下发（实际 %q）", bad, got)
			}
		}
	})

	t.Run("两头空白会被去掉，中间的当没配", func(t *testing.T) {
		// ===================================================================
		// 两种情况要分开对待（第一版这条用例写错了，是测试反过来教会我）
		// ===================================================================
		//   两头空白：粘贴地址时几乎必带，**去掉就好** —— 拒绝它等于让站长
		//             对着一个看不出问题的输入框反复重试。
		//   中间空白：地址真的坏了（请求会失败），只能当没配 ——
		//             发下去客户端会静默拿不到图，站长却以为自己填对了。
		background := read(t, map[string]string{
			"client_background_url": "  https://img.example.com/bg.jpg  ",
		})
		if got, _ := background["url"].(string); got != baseURLForTest+"/bg" {
			t.Errorf("两头空白应当被去掉后照常下发（下发的是面板自己的 /bg），实际 %q", got)
		}

		// ⚠️ 2026-10 起换行不再算"坏地址"：它是**多张图的分隔符**
		//（见 splitBackgroundURLs），所以这里只留"中间有空格/制表符"这一种坏值。
		for _, bad := range []string{
			"https://img.example.com/bg .jpg",
			"https://img.example.com/bg\t.jpg",
		} {
			background := read(t, map[string]string{"client_background_url": bad})

			if got, _ := background["url"].(string); got != "" {
				t.Errorf("中间含空白的地址不该被下发（实际 %q）", got)
			}
		}
	})

	t.Run("多行 = 一组图，下发 items 供客户端随机选", func(t *testing.T) {
		background := read(t, map[string]string{
			"client_background_url": "https://img.example.com/a.jpg\n" +
				"https://img.example.com/b.jpg\r\n" +
				"  https://img.example.com/c.jpg  \n" +
				"file:///etc/passwd\n", // 坏值只丢它自己一条
		})

		// 顶层 url/version 仍然是第一张（老客户端读这两个字段）
		if got, _ := background["url"].(string); got != baseURLForTest+"/bg?i=0" {
			t.Errorf("多张时顶层 url 应为第 0 张，实际 %q", got)
		}

		items, _ := background["items"].([]any)
		if len(items) != 3 {
			t.Fatalf("应当有 3 张合法图（坏的那条被丢掉），实际 %d：%v", len(items), items)
		}

		// 每张的地址带自己的索引，版本号各不相同（缓存要分开）
		seen := map[string]bool{}
		for index, raw := range items {
			item, _ := raw.(map[string]any)

			wantURL := fmt.Sprintf("%s/bg?i=%d", baseURLForTest, index)
			if got, _ := item["url"].(string); got != wantURL {
				t.Errorf("第 %d 张 url 应为 %q，实际 %q", index, wantURL, got)
			}

			version, _ := item["version"].(string)
			if version == "" {
				t.Errorf("第 %d 张缺少版本号", index)
			}
			if seen[version] {
				t.Errorf("第 %d 张的版本号与前面重复（两张图会共用缓存）", index)
			}
			seen[version] = true
		}
	})

	t.Run("只有一张时不出现 items（与老行为逐字节一致）", func(t *testing.T) {
		background := read(t, map[string]string{
			"client_background_url": "https://img.example.com/only.jpg",
		})

		if got, _ := background["url"].(string); got != baseURLForTest+"/bg" {
			t.Errorf("单张时地址不该带 ?i=，实际 %q", got)
		}
		if _, exists := background["items"]; exists {
			t.Error("只有一张图时不该下发 items（它就是 url/version 的重复）")
		}
	})

	t.Run("遮罩强度会被夹到 0~0.85", func(t *testing.T) {
		cases := map[string]float64{
			"0.5":  0.5,  // 正常值原样下发
			"0":    0,    // 0 = 完全不加遮罩
			"1":    0.85, // 超过上限：夹住（填 1 会让背景图完全看不见）
			"9":    0.85,
			"-1":   0, // 负数同样夹住
			"abc":  0.35,
			"":     0.35,
			"0.85": 0.85,
		}

		for raw, want := range cases {
			background := read(t, map[string]string{"client_background_dim": raw})

			if got, _ := background["dim"].(float64); got != want {
				t.Errorf("dim=%q 应得到 %v，实际 %v", raw, want, got)
			}
		}
	})

	t.Run("版本号不泄露地址", func(t *testing.T) {
		// 背景图地址里可能带着 token（对象存储的签名直链就是这样）。
		// meta 是**公开接口**，任何人都能拉。
		secret := "https://img.example.com/bg.jpg?token=SUPERSECRET"
		background := read(t, map[string]string{"client_background_url": secret})

		version, _ := background["version"].(string)
		if strings.Contains(version, "SUPERSECRET") {
			t.Errorf("版本号里不该出现地址内容：%q", version)
		}
		if len(version) > 32 {
			t.Errorf("版本号应当是一个短哈希，实际 %d 字符：%q", len(version), version)
		}
	})
}

// ===========================================================================
// 面板自己转发背景图（`GET /bg`）
// ===========================================================================
// 为什么这组用例值得写：站长报「背景图有时候加载不出来」，而实测线上那个
// Gitee 带签名直链**返回 403**（签名过期 + 防盗链）——
// 也就是说"客户端直连第三方图床"这条路本身就是错的。
// 面板转发之后，客户端只跟面板域名打交道（它本来就在访问这个域名）。

func TestBackgroundProxyServesConfiguredImage(t *testing.T) {
	// 一个"图床"桩：返回一张最小的 PNG
	image := []byte("\x89PNG\r\n\x1a\n" + "fake-png-body")

	bed := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		// 图床常见的坏毛病：Content-Type 给 octet-stream。
		// 面板必须按文件头自己认类型，否则客户端拿到的类型是错的。
		writer.Header().Set("Content-Type", "application/octet-stream")
		_, _ = writer.Write(image)
	}))
	defer bed.Close()

	env := setupEnv(t)

	if err := env.data.SetSetting("client_background_url", bed.URL+"/bg.png", "public"); err != nil {
		t.Fatalf("写设置失败：%v", err)
	}

	status, body, header := env.getRaw(t, "/bg")
	if status != http.StatusOK {
		t.Fatalf("面板应当把图转发出来，实际 %d", status)
	}

	if body != string(image) {
		t.Errorf("转发的字节应当与图床一致，实际 %d 字节", len(body))
	}

	// Content-Type 必须按**文件头**认（图床给的是 octet-stream）
	if got := header.Get("Content-Type"); got != "image/png" {
		t.Errorf("Content-Type 应当按文件头认成 image/png，实际 %q", got)
	}

	// meta 里下发的地址必须指向面板自己（否则客户端又直连图床去了）
	_, response := env.call(t, http.MethodGet, "/api/v1/meta", nil, "")
	data, _ := response["data"].(map[string]any)
	background, _ := data["background"].(map[string]any)
	url, _ := background["url"].(string)

	if !strings.HasSuffix(url, "/bg") {
		t.Errorf("meta 里的地址应当指向面板的 /bg，实际 %q", url)
	}
}

func TestBackgroundProxyReturns404WhenNothingConfigured(t *testing.T) {
	env := setupEnv(t)

	// 没配图 → 404（不是 500）：客户端会安静地退回纯色背景，
	// 而 500 会让它把这件事当成服务端故障写进错误日志。
	status, _, _ := env.getRaw(t, "/bg")
	if status != http.StatusNotFound {
		t.Errorf("没配背景图时应当 404，实际 %d", status)
	}
}

// ===========================================================================
// 一组图（随机背景）：`GET /bg?i=N` 各发各的
// ===========================================================================
// 前端拿到 meta.background.items 里的 url（/bg?i=0、/bg?i=1 …）之后逐张下载。
// 这一条盯的是：不同的 i 必须拿到**不同的那张图**，而且各自的缓存/ETag 独立。
func TestBackgroundProxyServesEachImageInPool(t *testing.T) {
	png := func(body string) []byte { return []byte("\x89PNG\r\n\x1a\n" + body) }

	images := map[string][]byte{
		"/a.png": png("first-image"),
		"/b.png": png("second-image"),
	}

	bed := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		body, ok := images[request.URL.Path]
		if !ok {
			writer.WriteHeader(http.StatusNotFound)

			return
		}

		_, _ = writer.Write(body)
	}))
	defer bed.Close()

	env := setupEnv(t)

	// 两张图，一行一个
	if err := env.data.SetSetting(
		"client_background_url", bed.URL+"/a.png\n"+bed.URL+"/b.png", "public",
	); err != nil {
		t.Fatalf("写设置失败：%v", err)
	}

	etags := map[string]bool{}

	for index, want := range []string{"first-image", "second-image"} {
		status, body, header := env.getRaw(t, fmt.Sprintf("/bg?i=%d", index))
		if status != http.StatusOK {
			t.Fatalf("第 %d 张应当 200，实际 %d", index, status)
		}

		if !strings.Contains(body, want) {
			t.Errorf("第 %d 张的内容应当是 %q，实际 %q", index, want, body)
		}

		etag := header.Get("ETag")
		if etag == "" {
			t.Errorf("第 %d 张缺少 ETag", index)
		}
		if etags[etag] {
			t.Errorf("第 %d 张的 ETag 与前面重复（两张图会共用缓存）", index)
		}
		etags[etag] = true
	}

	// 越界 → 404（客户端安静退回纯色），而不是 500
	if status, _, _ := env.getRaw(t, "/bg?i=9"); status != http.StatusNotFound {
		t.Errorf("越界的索引应当 404，实际 %d", status)
	}
	if status, _, _ := env.getRaw(t, "/bg?i=abc"); status != http.StatusNotFound {
		t.Errorf("非数字索引应当 404，实际 %d", status)
	}
}

func TestBackgroundProxyKeepsServingCachedImageAfterUpstreamBreaks(t *testing.T) {
	image := []byte("\x89PNG\r\n\x1a\n" + "first-copy")

	broken := &atomic.Bool{}
	bed := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if broken.Load() {
			writer.WriteHeader(http.StatusForbidden)

			return
		}

		_, _ = writer.Write(image)
	}))
	defer bed.Close()

	env := setupEnv(t)

	if err := env.data.SetSetting("client_background_url", bed.URL+"/bg.png", "public"); err != nil {
		t.Fatalf("写设置失败：%v", err)
	}

	if status, _, _ := env.getRaw(t, "/bg"); status != http.StatusOK {
		t.Fatalf("第一次取图应当成功，实际 %d", status)
	}

	// 图床挂了（签名过期就是 403）
	broken.Store(true)

	// 缓存还在有效期内 → 直接吃缓存
	if status, body, _ := env.getRaw(t, "/bg"); status != http.StatusOK || body != string(image) {
		t.Errorf("图床挂了之后应当继续发缓存副本（装饰性的东西宁可旧也不要没有），实际 %d", status)
	}
}

// ===========================================================================
// 调试版白名单由服务端下发（`meta.debugLoginAllowlist`）
// ===========================================================================
// 原来那份名单是**编译进调试包里的**，换一个调试账号就得重新编译、重新装包 ——
// 而调试包恰恰是"现下现用"的东西。改成服务端下发之后，后台改一个设置就生效。

func TestMetaCarriesDebugLoginAllowlist(t *testing.T) {
	env := setupEnv(t)

	// 没配 → 字段省略（客户端据此用编译时那份兜底）
	_, response := env.call(t, http.MethodGet, "/api/v1/meta", nil, "")
	data, _ := response["data"].(map[string]any)

	if _, present := data["debugLoginAllowlist"]; present {
		if got, _ := data["debugLoginAllowlist"].(string); got != "" {
			t.Errorf("没配时不该下发白名单，实际 %q", got)
		}
	}

	// 配了 → 原样下发（含多个账号与分隔符）
	if err := env.data.SetSetting("debug_login_allowlist",
		" 3547572381@qq.com, someone@example.com ", "public"); err != nil {
		t.Fatalf("写设置失败：%v", err)
	}

	_, response = env.call(t, http.MethodGet, "/api/v1/meta", nil, "")
	data, _ = response["data"].(map[string]any)

	got, _ := data["debugLoginAllowlist"].(string)
	if got != "3547572381@qq.com, someone@example.com" {
		t.Errorf("应当原样下发（只去两头空白），实际 %q", got)
	}
}

// ===========================================================================
// 抓到的图要**落盘**：面板重启之后还得有图
// ===========================================================================
// 站长的图放在第三方（现在是 GitHub raw + 代理），面板抓一次、缓存住。
// 只放内存的话，面板一重启（每次部署都会重启）缓存就没了 ——
// 而那一刻图床恰好不通，用户就会突然看到纯色背景，且没有任何报错。
// 背景图是"一打开就要看到"的东西，所以这份缓存必须活过重启。

func TestBackgroundCacheSurvivesRestart(t *testing.T) {
	image := []byte("\x89PNG\r\n\x1a\n" + "persisted-image")

	broken := &atomic.Bool{}
	bed := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if broken.Load() {
			writer.WriteHeader(http.StatusForbidden)

			return
		}

		_, _ = writer.Write(image)
	}))
	defer bed.Close()

	env := setupEnv(t)

	if err := env.data.SetSetting("client_background_url", bed.URL+"/bg.png", "public"); err != nil {
		t.Fatalf("写设置失败：%v", err)
	}

	// 第一次：面板抓到并落盘
	if status, _, _ := env.getRaw(t, "/bg"); status != http.StatusOK {
		t.Fatalf("第一次取图应当成功，实际 %d", status)
	}

	// 图床挂了
	broken.Store(true)

	// 模拟"面板重启"：新建一个服务实例（内存缓存是空的），共用同一个数据目录。
	// ⚠️ 这就是这条用例的关键 —— 只测"同一个实例第二次请求"是测不出重启问题的。
	fresh := cncp.NewService(env.data, upstream.New(upstream.Options{AllowPrivateAddresses: true}), true)

	data, contentType, err := fresh.BackgroundAt(time.Now(), 0)
	if err != nil {
		t.Fatalf("重启之后应当还能从磁盘上取到图，实际报错：%v", err)
	}

	if string(data) != string(image) {
		t.Errorf("重启后拿到的图不对：%q", string(data))
	}

	if contentType != "image/png" {
		t.Errorf("Content-Type 应当从文件头认出来，实际 %q", contentType)
	}
}

func TestBackgroundCacheIgnoresAnotherURLsImage(t *testing.T) {
	first := []byte("\x89PNG\r\n\x1a\n" + "first-image")
	second := []byte("\x89PNG\r\n\x1a\n" + "second-image")

	// secondBroken 模拟"新地址取不到"（换了个坏的图床）。
	secondBroken := &atomic.Bool{}
	bed := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if !strings.Contains(request.URL.Path, "second") {
			_, _ = writer.Write(first)

			return
		}

		if secondBroken.Load() {
			writer.WriteHeader(http.StatusForbidden)

			return
		}

		_, _ = writer.Write(second)
	}))
	defer bed.Close()

	env := setupEnv(t)

	if err := env.data.SetSetting("client_background_url", bed.URL+"/first.png", "public"); err != nil {
		t.Fatalf("写设置失败：%v", err)
	}

	if _, _, err := env.service.BackgroundAt(time.Now(), 0); err != nil {
		t.Fatalf("第一次取图失败：%v", err)
	}

	// 站长换了地址
	if err := env.data.SetSetting("client_background_url", bed.URL+"/second.png", "public"); err != nil {
		t.Fatalf("写设置失败：%v", err)
	}

	// 新地址能取到时，必须发新图（而不是上一张）
	data, _, err := env.service.BackgroundAt(time.Now(), 0)
	if err != nil {
		t.Fatalf("换地址后取图失败：%v", err)
	}

	if string(data) != string(second) {
		t.Errorf("换了地址之后应当取新地址的图，实际拿到的是旧的：%q", string(data))
	}
}

// TestBackgroundCacheDoesNotFallBackToAnotherURLsImage 是本组最要紧的一条：
// **换了地址、而新地址取不到时，绝不能把上一个地址的图当成新的发出去。**
//
// 那种错误的症状是"站长明明换了图，用户看到的还是旧图"，而且完全没有报错 ——
// 比"没有背景图"糟得多（后者一眼就知道是缺图）。
// 实现上靠的是缓存文件名带**地址的哈希**（见 remoteBackgroundPath）。
func TestBackgroundCacheDoesNotFallBackToAnotherURLsImage(t *testing.T) {
	first := []byte("\x89PNG\r\n\x1a\n" + "first-image")

	bed := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if strings.Contains(request.URL.Path, "first") {
			_, _ = writer.Write(first)

			return
		}

		writer.WriteHeader(http.StatusForbidden)
	}))
	defer bed.Close()

	env := setupEnv(t)

	if err := env.data.SetSetting("client_background_url", bed.URL+"/first.png", "public"); err != nil {
		t.Fatalf("写设置失败：%v", err)
	}

	if _, _, err := env.service.BackgroundAt(time.Now(), 0); err != nil {
		t.Fatalf("第一次取图失败：%v", err)
	}

	// 换到一个取不到的新地址
	if err := env.data.SetSetting("client_background_url", bed.URL+"/second.png", "public"); err != nil {
		t.Fatalf("写设置失败：%v", err)
	}

	data, _, err := env.service.BackgroundAt(time.Now(), 0)

	if err == nil {
		t.Fatalf("新地址取不到时应当报错（宁可没图，也不要把旧图当成新的发出去），实际拿到了 %q", string(data))
	}

	if strings.Contains(string(data), "first-image") {
		t.Error("绝对不能让上一个地址的图漏给用户")
	}
}
