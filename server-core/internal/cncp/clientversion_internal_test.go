package cncp

import "testing"

// ===========================================================================
// 从 User-Agent 取客户端版本（「在线用户」页的兜底来源）
// ===========================================================================
// 为什么需要它：Windows 1.3.31 及更早的客户端注册时不发 appVersion，
// 服务端只能从 UA 里拿版本。少了这层兜底，那些用户连上来之后
// 后台版本列永远显示「未知」—— 而他们是最不该被要求升级的人。
func TestClientVersionFromUA(t *testing.T) {
	cases := []struct {
		name      string
		userAgent string
		want      string
	}{
		{"Windows 客户端", "ClashClient/1.3.31", "1.3.31"},
		{"Windows 带尾巴", "ClashClient/1.3.31 (Windows 10)", "1.3.31"},
		{"安卓客户端", "ClashClient-Android/1.3.30", "1.3.30"},
		{"安卓带分号", "ClashClient-Android/1.3.30; Android 14", "1.3.30"},
		{"浏览器", "Mozilla/5.0 (Windows NT 10.0; Win64; x64)", ""},
		{"curl", "curl/8.4.0", ""},
		{"空", "", ""},
		{"只有前缀没有版本", "ClashClient/", ""},
	}

	for _, testCase := range cases {
		if got := clientVersionFromUA(testCase.userAgent); got != testCase.want {
			t.Errorf("%s：%q 应解析出 %q，实际 %q",
				testCase.name, testCase.userAgent, testCase.want, got)
		}
	}
}

// 安卓的 marker 里不含 `ClashClient/`，所以两个 marker 的先后顺序不会
// 把安卓版本误判成 Windows 的；这里显式钉住，避免以后调整顺序时踩到。
func TestClientVersionFromUAPrefersPlatformMarker(t *testing.T) {
	if got := clientVersionFromUA("ClashClient-Android/2.0.1 ClashClient/1.0.0"); got != "2.0.1" {
		t.Fatalf("应当优先取安卓客户端版本 2.0.1，实际 %q", got)
	}
}

func TestFirstNonEmpty(t *testing.T) {
	if got := firstNonEmpty("", "  ", "1.3.31"); got != "1.3.31" {
		t.Fatalf("应当返回 1.3.31，实际 %q", got)
	}

	if got := firstNonEmpty("", ""); got != "" {
		t.Fatalf("全空应返回空串，实际 %q", got)
	}

	if got := firstNonEmpty(" 1.2.3 "); got != "1.2.3" {
		t.Fatalf("应当去掉首尾空白，实际 %q", got)
	}
}
