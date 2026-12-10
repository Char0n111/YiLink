package cncp_test

import (
	"net/http"
	"testing"
)

// ===========================================================================
// 「日志落盘」授权要跟着账号数据下发到客户端
// ===========================================================================
// 站长 2026-09 的要求：「把 debug 的日志落盘移植到正式版客户端，
// 但必须在服务端面板里设置已授权的账号才能日志落盘」。
//
// 服务端这一侧的完整链路是：
//
//	后台勾选（accounts.log_enabled）
//	  → /api/v1/account 与 /api/v1/auth/login 里的 logPersist
//	  → 客户端据此开始/停止写文件
//
// 这条用例守的是**中间那一段**：面板里开了、但接口没下发（或者字段名写错了），
// 客户端就永远不开日志 —— 而站长在后台看到的是"已允许"，
// 会以为日志正在写、然后奇怪"为什么用户发来的包里没有文件"。
//
// 字段是**纯增量**的：老客户端忽略它，不影响任何既有行为。
func TestAccountCarriesLogPersistFlag(t *testing.T) {
	env := setupEnv(t)
	token := env.registerAndLogin(t)

	readLogPersist := func(t *testing.T) bool {
		t.Helper()

		status, response := env.call(t, http.MethodGet, "/api/v1/account", nil, token)
		if status != http.StatusOK {
			t.Fatalf("/account 应 200，实际 %d：%v", status, response)
		}

		data, _ := response["data"].(map[string]any)

		value, exists := data["logPersist"]
		if !exists {
			t.Fatal("响应里必须有 logPersist 字段（缺了客户端只能保持原状，永远开不起来）")
		}

		flag, ok := value.(bool)
		if !ok {
			t.Fatalf("logPersist 必须是布尔，实际 %T = %v", value, value)
		}

		return flag
	}

	// ---- 1) 默认：不许落盘 ----
	if readLogPersist(t) {
		t.Error("默认必须是 false —— 没被授权的账号不该在用户手机上留日志")
	}

	// ---- 2) 站长在后台开了 → 接口立刻跟着变 ----
	if err := env.data.SetAccountLogEnabled(env.accountID, true); err != nil {
		t.Fatalf("开启授权失败：%v", err)
	}

	if !readLogPersist(t) {
		t.Error("后台开了之后 /account 必须下发 true，否则客户端不会开始记录")
	}

	// ---- 3) 关掉也要跟着变（日志是"临时开一下"的东西，必须能停） ----
	if err := env.data.SetAccountLogEnabled(env.accountID, false); err != nil {
		t.Fatalf("关闭授权失败：%v", err)
	}

	if readLogPersist(t) {
		t.Error("后台关掉之后 /account 必须下发 false，否则日志会一直收集下去")
	}
}

// TestClientLogUploadRequiresAuthorization 是「面板里看用户日志」的安全边界。
//
// 上传的是**用户设备上的诊断信息**，所以只有被面板授权的账号能传。
// 这条用例守的是"未授权一律拒绝" —— 一旦漏了，任何登录用户都能往站长的
// 面板里塞东西，站长既分不清真假，也失去了"我授权了谁"的意义。
func TestClientLogUploadRequiresAuthorization(t *testing.T) {
	env := setupEnv(t)
	token := env.registerAndLogin(t)

	// ---- 1) 没授权：拒绝，且一个字节都不收 ----
	status, response := env.call(t, http.MethodPost, "/api/v1/log", map[string]any{
		"platform":      "android",
		"clientVersion": "1.3.16",
		"content":       "未授权也想传日志",
	}, token)
	if status != http.StatusForbidden {
		t.Fatalf("未授权的账号上传日志应当 403，实际 %d：%v", status, response)
	}

	logs, err := env.data.ClientLogsByAccount(env.accountID)
	if err != nil {
		t.Fatalf("读取客户端日志失败：%v", err)
	}
	if len(logs) != 0 {
		t.Fatalf("被拒绝的上传不该留下任何记录，实际 %d 条", len(logs))
	}

	// ---- 2) 授权之后：收下，并且能按设备取回正文 ----
	if err := env.data.SetAccountLogEnabled(env.accountID, true); err != nil {
		t.Fatalf("授权失败：%v", err)
	}

	content := "09-26 14:00:00 [会话] 机型=OnePlus\n09-26 14:00:01 [连接] 已连接"
	status, response = env.call(t, http.MethodPost, "/api/v1/log", map[string]any{
		"platform":      "android",
		"clientVersion": "1.3.16",
		"content":       content,
	}, token)
	if status != http.StatusOK {
		t.Fatalf("授权后上传应当 200，实际 %d：%v", status, response)
	}

	item, err := env.data.ClientLog(env.accountID, env.deviceID)
	if err != nil {
		t.Fatalf("取回日志失败：%v", err)
	}
	if item.Content != content {
		t.Errorf("存下来的正文应当与上传一致，实际 %q", item.Content)
	}
	if item.Platform != "android" || item.ClientVersion != "1.3.16" {
		t.Errorf("平台/版本没记对：%q / %q", item.Platform, item.ClientVersion)
	}
}

// TestAccountCarriesLogUploadRequest 覆盖"请求上传"这条链路的一半：
// 站长点了请求 → /account 必须告诉客户端"请现在传"。
//
// 另一半（客户端传上来之后标记要清零）在 store 的
// TestSaveClientLogClearsRequest 里 —— 两半都对，站长才真的拿得到日志。
func TestAccountCarriesLogUploadRequest(t *testing.T) {
	env := setupEnv(t)
	token := env.registerAndLogin(t)

	if err := env.data.SetAccountLogEnabled(env.accountID, true); err != nil {
		t.Fatalf("授权失败：%v", err)
	}

	readFlag := func(t *testing.T) bool {
		t.Helper()

		status, response := env.call(t, http.MethodGet, "/api/v1/account", nil, token)
		if status != http.StatusOK {
			t.Fatalf("/account 应 200，实际 %d：%v", status, response)
		}

		data, _ := response["data"].(map[string]any)

		value, exists := data["logUploadRequested"]
		if !exists {
			t.Fatal("响应里必须有 logUploadRequested（缺了客户端不知道该不该传日志）")
		}

		flag, ok := value.(bool)
		if !ok {
			t.Fatalf("logUploadRequested 必须是布尔，实际 %T = %v", value, value)
		}

		return flag
	}

	if readFlag(t) {
		t.Error("没人点过「请求上传」时不该要求客户端传日志")
	}

	if err := env.data.SetAccountLogRequest(env.accountID, 1700000000); err != nil {
		t.Fatalf("记请求失败：%v", err)
	}

	if !readFlag(t) {
		t.Error("站长点过「请求上传」之后，/account 必须让客户端传日志")
	}

	// 传上来之后标记清零 → 不再要求（否则客户端会一直重复上传）
	if status, response := env.call(t, http.MethodPost, "/api/v1/log", map[string]any{
		"platform": "android", "clientVersion": "1.3.16", "content": "日志正文",
	}, token); status != http.StatusOK {
		t.Fatalf("上传应当 200，实际 %d：%v", status, response)
	}

	if readFlag(t) {
		t.Error("收到日志之后不该继续要求上传（客户端会一直重复传同一份）")
	}
}

// TestLoginCarriesLogPersistFlag 覆盖登录响应那一份。

// 为什么登录响应也要带：用户是**登录之后**才可能去写日志的，
// 而 /account 轮询最快也要等一次刷新（15 秒）。带上它，
// "登录成功当场就能开始记录" —— 用户遇到问题时往往就是登录后那几秒。
func TestLoginCarriesLogPersistFlag(t *testing.T) {
	env := setupEnv(t)
	env.registerDevice(t)

	if err := env.data.SetAccountLogEnabled(env.accountID, true); err != nil {
		t.Fatalf("开启授权失败：%v", err)
	}

	status, response := env.call(t, http.MethodPost, "/api/v1/auth/login", map[string]any{
		"email":    env.accountID,
		"password": env.password,
		"deviceId": env.deviceID,
	}, "")
	if status != http.StatusOK {
		t.Fatalf("登录应返回 200，实际 %d：%v", status, response)
	}

	data, _ := response["data"].(map[string]any)
	account, _ := data["account"].(map[string]any)
	if account == nil {
		t.Fatal("登录响应里没有 account 对象")
	}

	flag, exists := account["logPersist"]
	if !exists {
		t.Fatal("登录响应里必须有 account.logPersist")
	}
	if on, ok := flag.(bool); !ok || !on {
		t.Errorf("已授权的账号登录后应当拿到 logPersist=true，实际 %v", flag)
	}
}
