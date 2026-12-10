package cncp_test

import (
	"net/http"
	"strings"
	"testing"
)

// ===========================================================================
// 连接密码（meta.connectPassword + POST /connect-password/verify）
// ===========================================================================
// 两件必须钉住的事：
//  1. **密码本身永远不出现 meta 里** —— meta 是公开接口，发出去等于公开。
//  2. 开关打开但密码为空 = 不生效，否则站长只勾了开关会把所有人挡在门外。

func TestMetaConnectPasswordDisabledByDefault(t *testing.T) {
	env := setupEnv(t)

	status, response := env.call(t, http.MethodGet, "/api/v1/meta", nil, "")
	if status != http.StatusOK {
		t.Fatalf("meta 应返回 200，实际 %d", status)
	}

	data, _ := response["data"].(map[string]any)
	block, ok := data["connectPassword"].(map[string]any)
	if !ok {
		t.Fatal("meta 里必须有 connectPassword 这个键（客户端按字段名读）")
	}

	if enabled, _ := block["enabled"].(bool); enabled {
		t.Error("默认不该要求连接密码")
	}
}

func TestMetaConnectPasswordSendsFlagButNotSecret(t *testing.T) {
	env := setupEnv(t)

	for key, value := range map[string]string{
		"connect_password_enabled": "1",
		"connect_password":         "s3cret-pass",
		"connect_password_hint":    "请加入官方群 123456 获取连接密码",
	} {
		if err := env.data.SetSetting(key, value, "public"); err != nil {
			t.Fatalf("写入设置 %s 失败：%v", key, err)
		}
	}

	status, raw, _ := env.callRaw(t, http.MethodGet, "/api/v1/meta", "")
	if status != http.StatusOK {
		t.Fatalf("meta 应返回 200，实际 %d", status)
	}

	// ⚠️ 这一条是本功能的**安全底线**：meta 无需登录，密码绝不能出现。
	if strings.Contains(raw, "s3cret-pass") {
		t.Fatal("meta 的响应里出现了连接密码明文 —— 它是公开接口，等于把密码贴在公告栏上")
	}

	_, response := env.call(t, http.MethodGet, "/api/v1/meta", nil, "")
	data, _ := response["data"].(map[string]any)
	block, _ := data["connectPassword"].(map[string]any)

	if enabled, _ := block["enabled"].(bool); !enabled {
		t.Error("填了密码又开了开关，enabled 应当为真")
	}
	if hint, _ := block["hint"].(string); hint != "请加入官方群 123456 获取连接密码" {
		t.Errorf("hint 应当原样下发，实际 %q", hint)
	}
}

// 开关打开、但密码留空 → 视为**没开**。
//
// 反例的后果很严重：站长勾了开关忘了填密码，而输入框又没提示去哪拿密码，
// 结果是"所有用户都连不上、还不知道为什么"。宁可静默退化成"不拦"。
func TestMetaConnectPasswordEnabledWithoutPasswordIsOff(t *testing.T) {
	env := setupEnv(t)

	if err := env.data.SetSetting("connect_password_enabled", "1", "public"); err != nil {
		t.Fatalf("写设置失败：%v", err)
	}

	_, response := env.call(t, http.MethodGet, "/api/v1/meta", nil, "")
	data, _ := response["data"].(map[string]any)
	block, _ := data["connectPassword"].(map[string]any)

	if enabled, _ := block["enabled"].(bool); enabled {
		t.Error("开关打开但没填密码时不该生效（否则把所有人挡在门外）")
	}
}

// 未开启时校验接口**恒成功**：这样客户端可以无脑调一次。
func TestVerifyConnectPasswordPassesWhenDisabled(t *testing.T) {
	env := setupEnv(t)
	token := env.registerAndLogin(t)

	status, response := env.call(t, http.MethodPost,
		"/api/v1/connect-password/verify", map[string]any{"password": "随便填"}, token)
	if status != http.StatusOK {
		t.Fatalf("未开启时应当放行，实际 %d：%v", status, response)
	}
}

// 开启后：对 → 通过；错 → connect_password_invalid（而不是 unauthorized）。
func TestVerifyConnectPasswordChecksValue(t *testing.T) {
	env := setupEnv(t)
	token := env.registerAndLogin(t)

	for key, value := range map[string]string{
		"connect_password_enabled": "1",
		"connect_password":         "let-me-in",
	} {
		if err := env.data.SetSetting(key, value, "public"); err != nil {
			t.Fatalf("写设置失败：%v", err)
		}
	}

	// 正确（首尾空格会被去掉）
	status, response := env.call(t, http.MethodPost,
		"/api/v1/connect-password/verify", map[string]any{"password": " let-me-in "}, token)
	if status != http.StatusOK {
		t.Fatalf("正确密码应当通过，实际 %d：%v", status, response)
	}

	// 错误
	status, response = env.call(t, http.MethodPost,
		"/api/v1/connect-password/verify", map[string]any{"password": "nope"}, token)
	if status != http.StatusForbidden {
		t.Fatalf("错误密码应当 403，实际 %d：%v", status, response)
	}

	errObj, _ := response["error"].(map[string]any)
	if code, _ := errObj["code"].(string); code != "connect_password_invalid" {
		t.Errorf("错误码应当是 connect_password_invalid（客户端据此把用户留在弹窗上），实际 %q", code)
	}

	// 空密码同样算错
	status, _ = env.call(t, http.MethodPost,
		"/api/v1/connect-password/verify", map[string]any{"password": ""}, token)
	if status == http.StatusOK {
		t.Error("空密码不该通过（没输入密码就应当退出）")
	}
}

// 密码错太多次会被限速，挡住在线爆破。
func TestVerifyConnectPasswordRateLimited(t *testing.T) {
	env := setupEnv(t)
	token := env.registerAndLogin(t)

	for key, value := range map[string]string{
		"connect_password_enabled": "1",
		"connect_password":         "let-me-in",
	} {
		if err := env.data.SetSetting(key, value, "public"); err != nil {
			t.Fatalf("写设置失败：%v", err)
		}
	}

	lastCode := ""
	for i := 0; i < 15; i++ {
		_, response := env.call(t, http.MethodPost,
			"/api/v1/connect-password/verify", map[string]any{"password": "wrong"}, token)
		errObj, _ := response["error"].(map[string]any)
		lastCode, _ = errObj["code"].(string)
	}

	if lastCode != "rate_limited" {
		t.Errorf("连续猜错应当被限速（rate_limited），实际最后一个是 %q", lastCode)
	}
}
