package upstream

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
)

// TestBlockedAddresses 是 SSRF 防护的核心测试。
//
// 这些地址**必须**被拒绝。它们不是"理论上的攻击面" ——
// 面板跑在一台同时提供 MySQL、Redis 与宝塔面板的机器上，
// 任何一个被当成上游地址填进去，都会让面板变成内网探测器。
func TestBlockedAddresses(t *testing.T) {
	client := New(Options{})

	blocked := []string{
		// ---- 回环 ----
		"127.0.0.1", "127.0.0.2", "127.1.2.3",
		"::1",
		// ---- RFC 1918 私网 ----
		"10.0.0.1", "10.255.255.254",
		"172.16.0.1", "172.31.255.254",
		"192.168.0.1", "192.168.255.254",
		// ---- 链路本地（云元数据服务就在这一段）----
		"169.254.169.254", // AWS/GCP/阿里云元数据
		"fe80::1",
		// ---- 运营商级 NAT（云厂商内网大量使用）----
		"100.64.0.1", "100.127.255.254",
		// ---- "本网络" ----
		"0.0.0.0", "0.1.2.3",
		// ---- 文档与基准网段 ----
		"192.0.2.1", "198.51.100.1", "203.0.113.1", "198.18.0.1",
		// ---- 多播与保留 ----
		"224.0.0.1", "239.255.255.250", "240.0.0.1", "255.255.255.255",
		// ---- IPv6 的私有 / 特殊段 ----
		"fc00::1", "fd12:3456::1", "ff02::1",
		"2001:db8::1", // 文档
		"64:ff9b::1",  // NAT64 —— 能穿到 IPv4 内网
		"2002::1",     // 6to4
		// ---- IPv4 映射地址（最容易漏的一类）----
		"::ffff:127.0.0.1", "::ffff:10.0.0.1", "::ffff:192.168.1.1",
	}

	for _, address := range blocked {
		t.Run(address, func(t *testing.T) {
			// 直接检查地址判定，不发真实请求
			if err := client.assertPublicAddress(mustParse(t, address)); err == nil {
				t.Errorf("地址 %s 本应被拒绝，但通过了", address)
			}
		})
	}
}

// TestAllowedPublicAddresses 确认防护没有"误伤"正常地址。
//
// 只测拒绝不测放行是不完整的：一个永远拒绝的实现在上面的测试里满分，
// 却让面板完全不能用。真实的上游地址必须能过。
func TestAllowedPublicAddresses(t *testing.T) {
	client := New(Options{})

	allowed := []string{
		"1.1.1.1", "8.8.8.8", "104.16.0.1",
		"223.5.5.5", "114.114.114.114",
		"2606:4700::1", "2400:3200::1",
	}

	for _, address := range allowed {
		t.Run(address, func(t *testing.T) {
			if err := client.assertPublicAddress(mustParse(t, address)); err != nil {
				t.Errorf("公网地址 %s 本应被允许，却被拒绝：%v", address, err)
			}
		})
	}
}

// TestBadSchemeRejected 确认只允许 http/https。
//
// `file://` 能读本地文件、`gopher://` 能构造任意 TCP 载荷 ——
// 这两个在 SSRF 里都是经典的升级路径。
func TestBadSchemeRejected(t *testing.T) {
	client := New(Options{})

	for _, raw := range []string{
		"file:///etc/passwd",
		"gopher://127.0.0.1:6379/_INFO",
		"ftp://example.com/x",
		"dict://127.0.0.1:11211/stat",
		"//example.com/sub", // 缺协议
		"example.com/sub",   // 缺协议
	} {
		t.Run(raw, func(t *testing.T) {
			if _, err := client.validateURL(raw); err == nil {
				t.Errorf("地址 %s 本应被拒绝（协议不合法）", raw)
			}
		})
	}
}

// TestRedirectToPrivateAddressIsBlocked 确认跳转不会绕过防护。
//
// 这是 SSRF 里最常见的一条绕过路径：上游返回 302 指向 127.0.0.1。
// 如果客户端自动跟随跳转而不重新校验，前面所有检查都白做。
func TestRedirectToPrivateAddressIsBlocked(t *testing.T) {
	// 一个会跳转到内网地址的"上游"
	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://127.0.0.1:8888/panel", http.StatusFound)
	}))
	defer redirector.Close()

	// 注意：这里刻意用 allowPrivate=true —— 目的是让**第一次**请求能到达
	// 我们的测试服务器（它本身就跑在 127.0.0.1 上）。这样测的才是
	// "跳转目标被拦截"，而不是"第一个地址就被拦截"。
	client := New(Options{AllowPrivateAddresses: true})

	_, err := client.Fetch(context.Background(), redirector.URL+"/sub", "test")
	if err == nil {
		t.Fatal("跳转到内网地址本应被拒绝")
	}

	// 关掉 allowPrivate 后，连第一个请求都不该发出去
	strict := New(Options{})
	if _, err := strict.Fetch(context.Background(), redirector.URL+"/sub", "test"); err == nil {
		t.Fatal("指向回环地址的上游本应被拒绝")
	}
}

// TestTruncatedFlagIsSet 确认超大响应会被标记而不是静默截断。
//
// 截断的订阅 YAML 是**半份配置**：交给 YAML 解析会得到
// "合法但不完整"的结果 —— 用户莫名其妙少一批节点，而没有任何错误。
// 所以必须显式标记，让调用方判为失败。
func TestTruncatedFlagIsSet(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/yaml")
		// 写超过 MaxResponseBytes 的内容
		chunk := strings.Repeat("a", 64*1024)
		for written := 0; written <= MaxResponseBytes; written += len(chunk) {
			if _, err := w.Write([]byte(chunk)); err != nil {
				return
			}
		}
	}))
	defer server.Close()

	client := New(Options{AllowPrivateAddresses: true})
	result, err := client.Fetch(context.Background(), server.URL+"/big", "test")
	if err != nil {
		t.Fatalf("拉取失败：%v", err)
	}

	if !result.Truncated {
		t.Error("超过大小上限的响应应被标记为 Truncated")
	}
	if int64(len(result.Body)) != MaxResponseBytes {
		t.Errorf("截断后的长度应为 %d，实际 %d", MaxResponseBytes, len(result.Body))
	}
}

// TestHTTPStatusError 确认非 200 会带上状态码。
//
// 上层要能区分"上游 404（地址配错了）"与"连不上（网络问题）"——
// 两者的处理方式完全不同，而只报一句"拉取失败"会让站长无从下手。
func TestHTTPStatusError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "not found", http.StatusNotFound)
	}))
	defer server.Close()

	client := New(Options{AllowPrivateAddresses: true})
	_, err := client.Fetch(context.Background(), server.URL+"/missing", "test")
	if err == nil {
		t.Fatal("404 应返回错误")
	}

	var statusErr *HTTPStatusError
	if !errors.As(err, &statusErr) {
		t.Fatalf("错误应带上状态码，实际：%v", err)
	}
	if statusErr.StatusCode != http.StatusNotFound {
		t.Errorf("状态码应为 404，实际 %d", statusErr.StatusCode)
	}
}

// TestParseUserInfo 覆盖各种真实的上游头格式。
func TestParseUserInfo(t *testing.T) {
	cases := []struct {
		name   string
		header string
		want   map[string]int64
	}{
		{
			name:   "标准格式",
			header: "upload=100; download=200; total=1000; expire=1790000000",
			want:   map[string]int64{"upload": 100, "download": 200, "total": 1000, "expire": 1790000000},
		},
		{
			name:   "带空格",
			header: "upload=100;download=200; total=1000 ; expire=1790000000",
			want:   map[string]int64{"upload": 100, "download": 200, "total": 1000, "expire": 1790000000},
		},
		{
			name:   "值带引号",
			header: `upload="100"; download="200"; total="1000"`,
			want:   map[string]int64{"upload": 100, "download": 200, "total": 1000},
		},
		{
			name:   "科学计数法",
			header: "total=1.073741824E+11; upload=0; download=0",
			want:   map[string]int64{"total": 107374182400, "upload": 0, "download": 0},
		},
		{
			name:   "毫秒时间戳",
			header: "total=1000; expire=1790000000000",
			want:   map[string]int64{"total": 1000, "expire": 1790000000},
		},
		{
			name:   "expire_at 别名",
			header: "total=1000; expire_at=1790000000",
			want:   map[string]int64{"total": 1000, "expire": 1790000000},
		},
		{
			name:   "字段缺失",
			header: "total=1000",
			want:   map[string]int64{"total": 1000},
		},
		{
			name:   "空头",
			header: "",
			want:   map[string]int64{},
		},
		{
			name:   "全是垃圾",
			header: "garbage;;;=;foo=bar",
			want:   map[string]int64{},
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			got := ParseUserInfo(testCase.header)
			if len(got) != len(testCase.want) {
				t.Fatalf("字段数不一致\n  want: %v\n  got : %v", testCase.want, got)
			}
			for key, want := range testCase.want {
				if got[key] != want {
					t.Errorf("%s：want %d，got %d", key, want, got[key])
				}
			}
		})
	}
}

// TestProxyEnvironmentIsIgnored 确认不使用环境变量里的代理。
//
// 走代理会让实际的连接目标脱离我们的校验范围：请求发给代理，
// 由代理去连那个内网地址 —— 本地怎么校验都没用。
func TestProxyEnvironmentIsIgnored(t *testing.T) {
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:9999")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:9999")

	client := New(Options{})

	transport, ok := client.http.Transport.(*http.Transport)
	if !ok {
		t.Fatal("Transport 类型不是 *http.Transport")
	}
	if transport.Proxy != nil {
		t.Error("不应配置代理函数 —— 否则请求会绕过地址校验")
	}
}

func mustParse(t *testing.T, value string) netip.Addr {
	t.Helper()

	parsed, err := netip.ParseAddr(value)
	if err != nil {
		t.Fatalf("解析地址 %q 失败：%v", value, err)
	}

	return parsed
}
