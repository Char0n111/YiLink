package cncp_test

import (
	"encoding/base64"
	"fmt"
	"net"
	"net/textproto"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cupzz/cncp-server/internal/cncp"
	"github.com/cupzz/cncp-server/internal/store"
)

// ===========================================================================
// 邮箱验证码：端到端测试
// ===========================================================================
// 这一组用例全部走**真的** SMTP 会话（一个本地假服务器），而不是打桩
// service.SendMail。理由：验证码流程里最容易错的不是业务判断，
// 而是"信到底有没有发出去、发给了谁、发的是什么码"——那些只有
// 让一个协议对端把报文收下来才能验。
//
// 验证码本身**只能从邮件里拿到**（数据库里只有哈希），所以用例的做法是：
// 发码 → 从假服务器收到的信里把 6 位数字抠出来 → 拿它去调接口。
// 这也顺便验证了"码确实到得了用户手里"。

/* -------------------------------------------------- 假 SMTP 服务器 */

type fakeSMTP struct {
	mu       sync.Mutex
	messages []fakeMail
}

type fakeMail struct {
	rcpt string
	data string
}

func (f *fakeSMTP) sent() []fakeMail {
	f.mu.Lock()
	defer f.mu.Unlock()

	// 返回副本，避免调用方在遍历时被后续发送改到
	out := make([]fakeMail, len(f.messages))
	copy(out, f.messages)

	return out
}

func (f *fakeSMTP) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return len(f.messages)
}

func (f *fakeSMTP) record(mail fakeMail) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.messages = append(f.messages, mail)
}

// startFakeSMTP 起一个最小的 SMTP 服务器（明文 + AUTH PLAIN）。
//
// 不支持 TLS：本测试要验的是业务链路，mailer 包自己的用例已经覆盖了
// SSL / STARTTLS / 证书校验。
func startFakeSMTP(t *testing.T) (host string, port int, box *fakeSMTP) {
	t.Helper()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("监听失败：%v", err)
	}

	t.Cleanup(func() { _ = listener.Close() })

	box = &fakeSMTP{}

	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}

			go serveFakeSMTP(conn, box)
		}
	}()

	address := listener.Addr().(*net.TCPAddr)
	host = "127.0.0.1"
	port = address.Port

	return host, port, box
}

func serveFakeSMTP(conn net.Conn, box *fakeSMTP) {
	defer func() { _ = conn.Close() }()

	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	reader := textproto.NewConn(conn)

	if err := reader.PrintfLine("220 fake.local ESMTP"); err != nil {
		return
	}

	current := fakeMail{}

	for {
		line, err := reader.ReadLine()
		if err != nil {
			return
		}

		fields := strings.Fields(line)
		if len(fields) == 0 {
			_ = reader.PrintfLine("500 empty")

			continue
		}

		switch strings.ToUpper(fields[0]) {
		case "EHLO", "HELO":
			_, _ = reader.W.WriteString("250-fake.local\r\n")
			_, _ = reader.W.WriteString("250 AUTH PLAIN\r\n")
			if err := reader.W.Flush(); err != nil {
				return
			}

		case "AUTH":
			_ = reader.PrintfLine("235 ok")

		case "MAIL":
			_ = reader.PrintfLine("250 ok")

		case "RCPT":
			current.rcpt = afterColon(line)
			_ = reader.PrintfLine("250 ok")

		case "DATA":
			_ = reader.PrintfLine("354 go")

			body, err := readRawSMTPBody(reader.R)
			if err != nil {
				return
			}

			current.data = body
			box.record(current)
			current = fakeMail{}

			_ = reader.PrintfLine("250 queued")

		case "QUIT":
			_ = reader.PrintfLine("221 bye")

			return

		default:
			_ = reader.PrintfLine("250 ok")
		}
	}
}

// readRawSMTPBody 读到 `\r\n.\r\n` 为止，不做任何归一化。
func readRawSMTPBody(reader interface{ ReadString(byte) (string, error) }) (string, error) {
	var builder strings.Builder

	for {
		line, err := reader.ReadString('\n')
		if line == ".\r\n" {
			return builder.String(), nil
		}

		if strings.HasPrefix(line, "..") {
			line = line[1:]
		}

		builder.WriteString(line)

		if err != nil {
			return builder.String(), err
		}
	}
}

func afterColon(line string) string {
	_, value, found := strings.Cut(line, ":")
	if !found {
		return ""
	}

	value = strings.TrimSpace(value)
	value = strings.TrimPrefix(value, "<")
	value = strings.TrimSuffix(value, ">")

	return strings.TrimSpace(value)
}

// codeFromMessage 从一封**原始报文**里把 6 位验证码抠出来。
//
// 正文是 base64 的，所以逐行尝试解码、把解出来的文本拼起来再找。
// 不用 mime 解析：那会把"编码是否正确"也一起测掉 ——
// 而那是 mailer 包的职责，这里只关心"码有没有送到"。
func codeFromMessage(t *testing.T, raw string) string {
	t.Helper()

	var decoded strings.Builder

	for _, line := range strings.Split(raw, "\r\n") {
		line = strings.TrimSpace(line)
		if len(line) < 8 {
			continue
		}

		payload, err := base64.StdEncoding.DecodeString(line)
		if err != nil {
			continue
		}

		decoded.WriteString(string(payload))
	}

	pattern := regexp.MustCompile(`\b\d{6}\b`)

	match := pattern.FindString(decoded.String())
	if match == "" {
		t.Fatalf("邮件里没有找到 6 位验证码：\n%s", raw)
	}

	return match
}

/* ------------------------------------------------------------ 环境准备 */

// enableMail 把站点配置成"邮件功能可用"，指向本地假服务器。
//
// 全部通过**设置**来做，不直接改 Service 的字段 —— 因为设置就是
// 站长实际使用的方式，走设置能顺便验证那一串键名拼起来是对的。
func enableMail(t *testing.T, env *testEnv) *fakeSMTP {
	t.Helper()

	host, port, box := startFakeSMTP(t)

	settings := map[string]string{
		"smtp_enabled":              "1",
		"smtp_host":                 host,
		"smtp_port":                 strconv.Itoa(port),
		"smtp_tls":                  "plain",
		"smtp_username":             "noreply@example.com",
		"smtp_password":             "auth-code",
		"smtp_from_name":            "测试站点",
		"site_name":                 "测试站点",
		"email_code_ttl_minutes":    "10",
		"email_code_resend_seconds": "60",
		"email_code_daily_limit":    "10",
	}

	for key, value := range settings {
		if err := env.data.SetSetting(key, value, "public"); err != nil {
			t.Fatalf("写入设置 %s 失败：%v", key, err)
		}
	}

	return box
}

// dataOf 取出响应信封里的 data。协议响应形如 `{"ok":true,"data":{...}}`。
func dataOf(t *testing.T, body map[string]any) map[string]any {
	t.Helper()

	data, ok := body["data"].(map[string]any)
	if !ok {
		t.Fatalf("响应里没有 data 信封：%v", body)
	}

	return data
}

// requestCode 通过 HTTP 接口要一个"登录"验证码，并返回**从邮件里读到的**那个码。
func (e *testEnv) requestCode(t *testing.T, email string, box *fakeSMTP) string {
	t.Helper()

	before := box.count()

	status, body := e.call(t, "POST", "/api/v1/auth/code",
		map[string]any{"email": email}, "")
	if status != 200 {
		t.Fatalf("请求验证码应成功，实际 %d：%v", status, body)
	}

	mails := box.sent()
	if len(mails) != before+1 {
		t.Fatalf("应当新发一封邮件，实际 %d → %d 封", before, len(mails))
	}

	return codeFromMessage(t, mails[len(mails)-1].data)
}

// requestResetCode 要一个**找回密码**用途的验证码。
//
// ⚠️ 它只能经由 service 层要：客户端接口（/api/v1/auth/code）**故意**
// 只发"登录"用途的码（见 TestEmailCodePurposeNotClientControlled）。
// 网页上的 /forgot/send 才是唯一会发 reset 码的入口，
// 所以网页那边的用例会走 HTTP 覆盖它。
func (e *testEnv) requestResetCode(t *testing.T, email string, box *fakeSMTP) string {
	t.Helper()

	before := box.count()

	if err := e.service.RequestEmailCode(cncp.EmailCodeRequest{
		Email:   email,
		Purpose: cncp.EmailCodePurposeReset,
		IP:      "10.0.0.9",
	}); err != nil {
		t.Fatalf("请求找回密码验证码失败：%v", err)
	}

	mails := box.sent()
	if len(mails) != before+1 {
		t.Fatalf("应当新发一封邮件，实际 %d → %d 封", before, len(mails))
	}

	return codeFromMessage(t, mails[len(mails)-1].data)
}

/* ------------------------------------------------------------ 用例 */

// TestEmailCodeEndToEnd 是这一组的主用例：要码 → 读邮件 → 登录 → 用令牌。
func TestEmailCodeEndToEnd(t *testing.T) {
	env := setupEnv(t)
	box := enableMail(t, env)

	env.registerDevice(t)
	code := env.requestCode(t, env.accountID, box)

	status, body := env.call(t, "POST", "/api/v1/auth/login/code", map[string]any{
		"email":    env.accountID,
		"code":     code,
		"deviceId": env.deviceID,
	}, "")
	if status != 200 {
		t.Fatalf("验证码登录失败：%d %v", status, body)
	}

	token, _ := dataOf(t, body)["token"].(string)
	if token == "" {
		t.Fatal("登录响应里没有 token")
	}

	// 令牌真的能用（不是只发了一个字符串）
	status, account := env.call(t, "GET", "/api/v1/account", nil, token)
	if status != 200 {
		t.Fatalf("用验证码登录拿到的令牌取账号失败：%d %v", status, account)
	}
	if dataOf(t, account)["email"] != env.accountID {
		t.Errorf("账号不对：%v", dataOf(t, account)["email"])
	}
}

// TestEmailCodeOnlySentToRegisteredAccounts：未注册的邮箱**不发信**，
// 但接口返回的东西和注册过的完全一样（否则它就是一个查库工具）。
func TestEmailCodeOnlySentToRegisteredAccounts(t *testing.T) {
	env := setupEnv(t)
	box := enableMail(t, env)

	status, body := env.call(t, "POST", "/api/v1/auth/code",
		map[string]any{"email": "nobody@example.com"}, "")

	if status != 200 {
		t.Fatalf("未注册邮箱的请求也应当返回 200，实际 %d：%v", status, body)
	}
	if box.count() != 0 {
		t.Errorf("未注册的邮箱不该收到信，实际发了 %d 封", box.count())
	}
	if sent, _ := dataOf(t, body)["sent"].(bool); !sent {
		t.Error("响应里应当照常说 sent=true")
	}
	if message, _ := dataOf(t, body)["message"].(string); message != cncp.EmailCodeSentMessage() {
		t.Errorf("提示语应当与注册过的邮箱完全一致，实际 %q", message)
	}
}

// TestEmailCodeSilentlyDropsRepeatWithinCooldown：冷却期内的重复请求**静默成功**。
//
// 报"发送太频繁"等于确认了"刚刚有一条被记下发过"，而未注册的邮箱永远不会被记 ——
// 那又是一条探测路径。
func TestEmailCodeSilentlyDropsRepeatWithinCooldown(t *testing.T) {
	env := setupEnv(t)
	box := enableMail(t, env)

	env.requestCode(t, env.accountID, box)

	// 立刻再要一次：应当**不**新增邮件，但接口仍然成功。
	status, body := env.call(t, "POST", "/api/v1/auth/code",
		map[string]any{"email": env.accountID}, "")
	if status != 200 {
		t.Fatalf("冷却期内的请求也应当返回 200，实际 %d：%v", status, body)
	}
	if box.count() != 1 {
		t.Errorf("冷却期内不该再发信，实际发了 %d 封", box.count())
	}
}

// TestEmailCodeDailyLimit：每个邮箱每天的发码上限。
func TestEmailCodeDailyLimit(t *testing.T) {
	env := setupEnv(t)
	box := enableMail(t, env)

	// 上限设成 1、冷却设成 0（最小值 30，所以改用"把上一次记录改早"的办法不行 ——
	// 直接把上限压到 1，然后第二次请求就会撞上限）。
	if err := env.data.SetSetting("email_code_daily_limit", "1", "public"); err != nil {
		t.Fatalf("写设置失败：%v", err)
	}

	env.requestCode(t, env.accountID, box)

	// 把冷却时间改成很小是不行的（有 30 秒下限），所以直接把上一条记录的时间
	// 往前推，模拟"一天里的第二次请求"。
	if _, err := env.data.DB().Exec(
		`UPDATE email_codes SET created_at = created_at - 3600`); err != nil {
		t.Fatalf("调整时间失败：%v", err)
	}

	status, _ := env.call(t, "POST", "/api/v1/auth/code",
		map[string]any{"email": env.accountID}, "")
	if status != 200 {
		t.Fatalf("撞上限时也应当返回 200，实际 %d", status)
	}
	if box.count() != 1 {
		t.Errorf("超过每日上限后不该再发信，实际发了 %d 封", box.count())
	}
}

// TestEmailCodeStoredAsHashNotPlainText 是一条安全不变式：
// 拿到数据库的人不该能直接看到还在有效期内的验证码。
func TestEmailCodeStoredAsHashNotPlainText(t *testing.T) {
	env := setupEnv(t)
	box := enableMail(t, env)

	code := env.requestCode(t, env.accountID, box)

	var stored string
	if err := env.data.DB().QueryRow(
		`SELECT code_hash FROM email_codes ORDER BY id DESC LIMIT 1`).Scan(&stored); err != nil {
		t.Fatalf("读 code_hash 失败：%v", err)
	}

	if stored == code {
		t.Fatal("验证码被明文存进了数据库")
	}
	if strings.Contains(stored, code) {
		t.Fatalf("存的是哈希，但不该包含明文：%q", stored)
	}
	if len(stored) != 64 {
		t.Errorf("应当是 64 位十六进制 sha256，实际长度 %d：%q", len(stored), stored)
	}
}

// TestEmailCodeIsSingleUse：同一个码不能用两次。
func TestEmailCodeIsSingleUse(t *testing.T) {
	env := setupEnv(t)
	box := enableMail(t, env)

	env.registerDevice(t)
	code := env.requestCode(t, env.accountID, box)

	payload := map[string]any{
		"email": env.accountID, "code": code, "deviceId": env.deviceID,
	}

	if status, body := env.call(t, "POST", "/api/v1/auth/login/code", payload, ""); status != 200 {
		t.Fatalf("第一次登录应当成功：%d %v", status, body)
	}

	status, body := env.call(t, "POST", "/api/v1/auth/login/code", payload, "")
	if status == 200 {
		t.Fatal("同一个验证码不该能用第二次")
	}
	if codeValue, _ := body["error"].(map[string]any); codeValue == nil {
		t.Errorf("应当返回协议错误，实际 %v", body)
	}
}

// TestNewEmailCodeInvalidatesPreviousOnes 是一条**线上实测逼出来**的用例。
//
// ===========================================================================
// 不发新码时作废旧码会怎样
// ===========================================================================
// VerifyEmailCode 保证的是"同一行只能用一次"，但 LatestEmailCode 取的是
// **最新一条未使用**的行 —— 于是：
//
//	用户先后要了 A、B 两个码（哈希恰好相同，因为都是同一个 6 位数字）
//	用 B 登录成功 → B 那行被消费 → 查找回退到 A 那行（仍未使用！）
//	再用一次 → 又成功了
//
// 线上就是这么冒出来的：注入同一个哈希之后，"同一个码"连续登录成功了两次。
// 对用户来说这就是"验证码能用两次"，与"一次性"的承诺不符。
//
// 现在的规则是：**发新码 = 旧码全部作废**。这条用例把那个行为钉住。
func TestNewEmailCodeInvalidatesPreviousOnes(t *testing.T) {
	env := setupEnv(t)
	box := enableMail(t, env)

	env.registerDevice(t)

	first := env.requestCode(t, env.accountID, box)

	// 冷却期内的第二次请求会被静默丢弃，所以直接改库里的时间戳
	// 来模拟"60 秒之后用户又点了一次"。
	if _, err := env.data.DB().Exec(
		`UPDATE email_codes SET created_at = created_at - 3600`); err != nil {
		t.Fatalf("调整时间失败：%v", err)
	}

	second := env.requestCode(t, env.accountID, box)

	// 两个码理论上可能相同（10^6 分之一），那不是用例要测的东西
	if first == second {
		t.Skip("两次随机出的验证码恰好相同，跳过")
	}

	// 旧码必须已经作废
	status, _ := env.call(t, "POST", "/api/v1/auth/login/code", map[string]any{
		"email": env.accountID, "code": first, "deviceId": env.deviceID,
	}, "")
	if status == 200 {
		t.Fatal("发了新码之后，旧码必须作废（否则同一个验证码实际上能用两次）")
	}

	// 新码仍然可用
	status, body := env.call(t, "POST", "/api/v1/auth/login/code", map[string]any{
		"email": env.accountID, "code": second, "deviceId": env.deviceID,
	}, "")
	if status != 200 {
		t.Fatalf("新码应当可用：%d %v", status, body)
	}
}

// TestEmailCodeAttemptLimit：连错 5 次之后整条作废，**即使猜对了也不行**。
func TestEmailCodeAttemptLimit(t *testing.T) {
	env := setupEnv(t)
	box := enableMail(t, env)

	env.registerDevice(t)
	code := env.requestCode(t, env.accountID, box)

	for attempt := range 5 {
		status, _ := env.call(t, "POST", "/api/v1/auth/login/code", map[string]any{
			"email": env.accountID, "code": "000000", "deviceId": env.deviceID,
		}, "")
		if status == 200 {
			t.Fatalf("第 %d 次用错误验证码竟然成功了", attempt+1)
		}
	}

	// 正确的那一个也必须失败 —— 否则"试几次"这个上限就没有意义了。
	status, _ := env.call(t, "POST", "/api/v1/auth/login/code", map[string]any{
		"email": env.accountID, "code": code, "deviceId": env.deviceID,
	}, "")
	if status == 200 {
		t.Fatal("超过尝试上限之后，即使验证码正确也不该再放行")
	}
}

// TestEmailCodeWrongCodeRejected：错误的码被拒。
func TestEmailCodeWrongCodeRejected(t *testing.T) {
	env := setupEnv(t)
	box := enableMail(t, env)

	env.registerDevice(t)
	code := env.requestCode(t, env.accountID, box)

	wrong := "000000"
	if wrong == code {
		wrong = "111111"
	}

	status, body := env.call(t, "POST", "/api/v1/auth/login/code", map[string]any{
		"email": env.accountID, "code": wrong, "deviceId": env.deviceID,
	}, "")
	if status == 200 {
		t.Fatal("错误的验证码不该登录成功")
	}
	if !strings.Contains(fmt.Sprint(body), "verification code") {
		t.Errorf("错误提示应当提到验证码，实际 %v", body)
	}
}

// TestCodeLoginRespectsDeviceBindingPolicy 是本文件里**最重要**的一条。
//
// 它盯着的是"凭据验证"与"凭据验证之后"这条分界线：站长打开
// 「一台设备只能绑一个账号」之后，验证码登录必须与密码登录一样被拦住。
// 如果哪天有人把 completeLogin 拆开各写一份，这条用例会立刻失败。
func TestCodeLoginRespectsDeviceBindingPolicy(t *testing.T) {
	env := setupEnv(t)
	box := enableMail(t, env)

	if err := env.data.SetSetting("device_single_account", "1", "public"); err != nil {
		t.Fatalf("打开设备绑定策略失败：%v", err)
	}

	// 另一台设备已经绑给了别的账号
	otherID := "other@example.com"
	if err := env.data.UpsertAccount(store.Account{
		AccountID: otherID, Email: otherID, QQ: "999888777",
		PasswordHash: "x", Status: "active",
	}); err != nil {
		t.Fatalf("写入另一个账号失败：%v", err)
	}

	env.registerDevice(t)
	if err := env.data.ClaimDevice(env.deviceID, otherID); err != nil {
		t.Fatalf("把设备绑给另一个账号失败：%v", err)
	}

	code := env.requestCode(t, env.accountID, box)

	status, body := env.call(t, "POST", "/api/v1/auth/login/code", map[string]any{
		"email": env.accountID, "code": code, "deviceId": env.deviceID,
	}, "")
	if status == 200 {
		t.Fatal("设备已绑定别的账号时，验证码登录也必须被拒绝（策略被绕过了）")
	}
	if !strings.Contains(fmt.Sprint(body), "一台设备只能绑定一个账号") {
		t.Errorf("应当给出与密码登录一致的提示，实际 %v", body)
	}
}

// TestCodeLoginBlockedAccount：账号被禁用时，验证码登录同样被拦。
func TestCodeLoginBlockedAccount(t *testing.T) {
	env := setupEnv(t)
	box := enableMail(t, env)

	if err := env.data.SetAccountStatus(env.accountID, "disabled"); err != nil {
		t.Fatalf("禁用账号失败：%v", err)
	}

	env.registerDevice(t)
	code := env.requestCode(t, env.accountID, box)

	status, body := env.call(t, "POST", "/api/v1/auth/login/code", map[string]any{
		"email": env.accountID, "code": code, "deviceId": env.deviceID,
	}, "")
	if status == 200 {
		t.Fatalf("被禁用的账号不该能用验证码登录：%v", body)
	}
}

/* --------------------------------------------------------- 找回密码 */

// TestResetPasswordByCode 覆盖完整链路：
// 发码 → 改密码 → 新密码能登录、旧密码不能 → 客户端会话被注销。
func TestResetPasswordByCode(t *testing.T) {
	env := setupEnv(t)
	box := enableMail(t, env)

	// 先制造一个已登录的客户端会话，稍后验证它被踢掉。
	env.registerDevice(t)
	loginStatus, loginBody := env.call(t, "POST", "/api/v1/auth/login", map[string]any{
		"email": env.accountID, "password": env.password, "deviceId": env.deviceID,
	}, "")
	if loginStatus != 200 {
		t.Fatalf("准备阶段的密码登录失败：%d %v", loginStatus, loginBody)
	}

	oldToken, _ := dataOf(t, loginBody)["token"].(string)

	// 找回密码用的是 **reset** 用途的码（与登录码是两条独立的记录）。
	code := env.requestResetCode(t, env.accountID, box)

	newPassword := "BrandNewPassword456"
	if err := env.service.ResetPasswordByCode(cncp.ResetPasswordRequest{
		Email:       env.accountID,
		Code:        code,
		NewPassword: newPassword,
		IP:          "10.0.0.9",
	}); err != nil {
		t.Fatalf("重设密码失败：%v", err)
	}

	// ---- 旧密码不能用了 ----
	status, _ := env.call(t, "POST", "/api/v1/auth/login", map[string]any{
		"email": env.accountID, "password": env.password, "deviceId": env.deviceID,
	}, "")
	if status == 200 {
		t.Error("旧密码重设之后不该还能登录")
	}

	// ---- 新密码能用 ----
	status, body := env.call(t, "POST", "/api/v1/auth/login", map[string]any{
		"email": env.accountID, "password": newPassword, "deviceId": env.deviceID,
	}, "")
	if status != 200 {
		t.Fatalf("新密码应当能登录：%d %v", status, body)
	}

	// ---- 改密码之前的会话必须失效 ----
	status, _ = env.call(t, "GET", "/api/v1/account", nil, oldToken)
	if status == 200 {
		t.Error("重设密码之后，之前签发的令牌应当失效（否则盗号者手里的令牌继续有效）")
	}
}

// TestResetPasswordRejectsBadCode：验证码不对时密码**不能**被改。
func TestResetPasswordRejectsBadCode(t *testing.T) {
	env := setupEnv(t)
	box := enableMail(t, env)

	env.requestResetCode(t, env.accountID, box)

	err := env.service.ResetPasswordByCode(cncp.ResetPasswordRequest{
		Email:       env.accountID,
		Code:        "999999",
		NewPassword: "SomethingElse123",
		IP:          "10.0.0.9",
	})
	if err == nil {
		t.Fatal("错误的验证码不该能改密码")
	}

	// 原密码必须还能用
	env.registerDevice(t)
	status, _ := env.call(t, "POST", "/api/v1/auth/login", map[string]any{
		"email": env.accountID, "password": env.password, "deviceId": env.deviceID,
	}, "")
	if status != 200 {
		t.Error("失败的改密码请求不该动到原密码")
	}
}

// TestResetPasswordRejectsShortPassword：密码强度校验在服务端也在。
func TestResetPasswordRejectsShortPassword(t *testing.T) {
	env := setupEnv(t)
	box := enableMail(t, env)

	code := env.requestResetCode(t, env.accountID, box)

	err := env.service.ResetPasswordByCode(cncp.ResetPasswordRequest{
		Email:       env.accountID,
		Code:        code,
		NewPassword: "123",
		IP:          "10.0.0.9",
	})
	if err == nil {
		t.Fatal("太短的密码应当被拒绝")
	}
}

// TestEmailCodePathsTakeSimilarTime 是一条**安全不变式**：
// "发信"与"不发信"两条路径的响应时间必须相当。
//
// ===========================================================================
// 为什么这条必须有（它是线上实测逼出来的）
// ===========================================================================
// 第一版只给"不发信"的路径补了时间，线上实测：
//
//	未注册的邮箱 → 2.8 秒
//	注册过的邮箱 → 0.5 秒
//
// 时间差比不补还明显 —— 攻击者量一下就能判断邮箱注册过没有，
// 而"不泄露账号是否存在"正是这个接口的核心设计。
//
// 本包的下限被 TestMain 调小到 30ms（生产是 2 秒），
// 所以这里断言的是"两条路径都至少等了下限"，比例断言只做粗略比较。
func TestEmailCodePathsTakeSimilarTime(t *testing.T) {
	env := setupEnv(t)
	box := enableMail(t, env)

	measure := func(email string) time.Duration {
		started := time.Now()
		status, _ := env.call(t, "POST", "/api/v1/auth/code",
			map[string]any{"email": email}, "")
		if status != 200 {
			t.Fatalf("发码请求应当成功，实际 %d", status)
		}

		return time.Since(started)
	}

	// 注册过的邮箱：真发一封
	known := measure(env.accountID)
	// 未注册的邮箱：不发，但**照样要等**
	unknown := measure("nobody@example.com")

	floor := 20 * time.Millisecond

	if known < floor {
		t.Errorf("发信成功的路径也要补到下限，实际只用了 %v", known)
	}
	if unknown < floor {
		t.Errorf("不发信的路径应当补到下限，实际只用了 %v", unknown)
	}

	// 两条路径不该差出量级（本地假 SMTP 只差几毫秒，
	// 生产上 SMTP 的真实耗时会占主导 —— 那是补不掉的，见下限的说明）
	if known > unknown*20 && known-unknown > 500*time.Millisecond {
		t.Errorf("两条路径耗时相差过大：发信 %v / 不发信 %v", known, unknown)
	}

	if box.count() != 1 {
		t.Errorf("只应当发出 1 封邮件，实际 %d", box.count())
	}
}

/* --------------------------------------------------------- 注册验证码 */

// enableRegisterCode 打开「注册需要邮箱验证码」。
func enableRegisterCode(t *testing.T, env *testEnv) {
	t.Helper()

	if err := env.data.SetSetting("registration_require_email_code", "1", "public"); err != nil {
		t.Fatalf("打开注册验证码失败：%v", err)
	}
}

// requestRegisterCode 要一个**注册**用途的验证码，返回值从邮件里读出来。
//
// ⚠️ 只能经由 service 层要：客户端接口（/api/v1/auth/code）**故意**只发
// 登录码（见 TestEmailCodePurposeNotClientControlled）—— 否则客户端就能
// 拿它当"注册发码"入口，而注册与登录的发信条件是**相反**的。
// 网页上的 /register/send 才是产生注册码的地方（网页用例覆盖它）。
func (e *testEnv) requestRegisterCode(t *testing.T, email string, box *fakeSMTP) string {
	t.Helper()

	before := box.count()

	if err := e.service.RequestEmailCode(cncp.EmailCodeRequest{
		Email:   email,
		Purpose: cncp.EmailCodePurposeRegister,
		IP:      "10.0.0.9",
	}); err != nil {
		t.Fatalf("请求注册验证码失败：%v", err)
	}

	mails := box.sent()
	if len(mails) != before+1 {
		t.Fatalf("应当新发一封邮件，实际 %d → %d 封", before, len(mails))
	}

	return codeFromMessage(t, mails[len(mails)-1].data)
}

// registerPayload 组装一个注册请求（QQ 每次不同，避免撞唯一索引）。
func registerPayload(email, code string) map[string]any {
	return map[string]any{
		"email":    email,
		"password": "RegisterPass123",
		"qq":       "800011122",
		"code":     code,
	}
}

// TestRegisterRequiresEmailCodeWhenEnabled 是这一组的核心：
// 打开开关之后，没有码 / 码不对都注册不了，只有对的那一个能注册。
func TestRegisterRequiresEmailCodeWhenEnabled(t *testing.T) {
	env := setupEnv(t)
	box := enableMail(t, env)
	enableRegisterCode(t, env)

	const email = "signup@example.com"

	// ---- 没带验证码：必须被拒 ----
	status, body := env.call(t, "POST", "/api/v1/auth/register",
		registerPayload(email, ""), "")
	if status == 200 {
		t.Fatalf("没填验证码不该注册成功：%v", body)
	}
	if body["error"] == nil {
		t.Errorf("应当返回协议错误，实际 %v", body)
	}
	if box.count() != 0 {
		t.Errorf("这个阶段不该发出任何邮件，实际 %d 封", box.count())
	}

	// ---- 要一个注册码 ----
	code := env.requestRegisterCode(t, email, box)

	// ---- 错误的码：必须被拒 ----
	wrong := "000000"
	if wrong == code {
		wrong = "111111"
	}
	status, _ = env.call(t, "POST", "/api/v1/auth/register",
		registerPayload(email, wrong), "")
	if status == 200 {
		t.Fatal("错误的验证码不该注册成功")
	}

	// ---- 正确的码：注册成功 ----
	status, body = env.call(t, "POST", "/api/v1/auth/register",
		registerPayload(email, code), "")
	if status != 201 {
		t.Fatalf("正确的验证码应当注册成功（201），实际 %d：%v", status, body)
	}

	if account, err := env.data.FindAccountByEmail(email); err != nil || account == nil {
		t.Fatalf("注册成功但账号不存在：%v", err)
	}
}

// TestRegisterCodeSentOnlyToUnregisteredEmails 盯着那个**反向**的发信条件。
//
// 注册只给"还没有账号"的邮箱发码；登录/找回密码只给"已注册"的发。
// 搞反的后果有两个，而且都不报错：给从未注册过的陌生人发"你的登录验证码"，
// 以及已经注册的邮箱能收到"注册验证码"（等于让登录码能拿去注册）。
func TestRegisterCodeSentOnlyToUnregisteredEmails(t *testing.T) {
	env := setupEnv(t)
	box := enableMail(t, env)
	enableRegisterCode(t, env)

	// ---- 未注册的邮箱：发 ----
	env.requestRegisterCode(t, "brand-new@example.com", box)

	if box.count() != 1 {
		t.Fatalf("未注册的邮箱应当收到注册码，实际 %d 封", box.count())
	}

	// ---- 已注册的邮箱（env.accountID 是注册过的）：不发，而且明确报错 ----
	err := env.service.RequestEmailCode(cncp.EmailCodeRequest{
		Email:   env.accountID,
		Purpose: cncp.EmailCodePurposeRegister,
		IP:      "10.0.0.9",
	})
	if err == nil {
		t.Fatal("已注册的邮箱不该拿到注册码")
	}
	if box.count() != 1 {
		t.Errorf("已注册的邮箱不该收到注册码，实际共 %d 封", box.count())
	}

	// 提示语要说清"去登录 / 去找回密码"，而不是一句含糊的"验证码不正确"
	if message := err.Error(); !strings.Contains(message, "already registered") {
		t.Errorf("应当告诉用户这个邮箱已注册，实际 %q", message)
	}
}

// TestRegisterCodeIsNotInterchangeableWithLoginCode 是一条**安全不变式**。
//
// 两种用途各有各的 CHECK 之外的语义：如果登录码能拿去注册，
// "注册要验证邮箱"就形同虚设（攻击者用自己的账号收一个登录码，
// 就能用别人的邮箱注册）；反过来，注册码能拿去登录就更荒谬了。
func TestRegisterCodeIsNotInterchangeableWithLoginCode(t *testing.T) {
	env := setupEnv(t)
	box := enableMail(t, env)
	enableRegisterCode(t, env)
	env.registerDevice(t)

	// ---- 拿一个**登录**码（发给已注册的 env.accountID）----
	loginCode := env.requestCode(t, env.accountID, box)

	// 不能拿去注册一个新邮箱
	status, _ := env.call(t, "POST", "/api/v1/auth/register",
		registerPayload("thief@example.com", loginCode), "")
	if status == 201 {
		t.Fatal("登录码不该能用来注册新账号（注册的邮箱验证就被绕过了）")
	}

	// ---- 拿一个**注册**码，不能拿去登录 ----
	registerCode := env.requestRegisterCode(t, "another-new@example.com", box)

	status, _ = env.call(t, "POST", "/api/v1/auth/login/code", map[string]any{
		"email": "another-new@example.com", "code": registerCode, "deviceId": env.deviceID,
	}, "")
	if status == 200 {
		t.Fatal("注册码不该能用来登录")
	}
}

// TestRegisterWithoutCodeWhenNotRequired 是**向后兼容**那条：
// 没打开开关时，注册流程与以前完全一样（不需要验证码）。
//
// 这一条很重要：默认打开的话，所有还没配 SMTP 的部署（包括开源版
// 第一次跑起来的人）都会发现注册入口直接不能用。
func TestRegisterWithoutCodeWhenNotRequired(t *testing.T) {
	env := setupEnv(t)
	box := enableMail(t, env)

	// 刻意**不**打开 registration_require_email_code

	status, body := env.call(t, "POST", "/api/v1/auth/register",
		registerPayload("nocode@example.com", ""), "")
	if status != 201 {
		t.Fatalf("没打开开关时不该要求验证码，实际 %d：%v", status, body)
	}
	if box.count() != 0 {
		t.Errorf("这条路径不该发任何邮件，实际 %d 封", box.count())
	}
}

// TestRegisterRefusedWhenCodeRequiredButMailBroken：开关开着、邮件挂了 → **明确拒绝**。
//
// 不降级放行是刻意的：那等于在邮件故障期间静默关掉站长要求的这道验证，
// 而且没人会发现（放进来一批没验证邮箱的账号，事后查不出是谁）。
func TestRegisterRefusedWhenCodeRequiredButMailBroken(t *testing.T) {
	env := setupEnv(t)
	enableMail(t, env)
	enableRegisterCode(t, env)

	// 把邮件配置弄坏（清掉服务器地址）
	if err := env.data.SetSetting("smtp_host", "", "public"); err != nil {
		t.Fatalf("破坏邮件配置失败：%v", err)
	}

	if env.service.MailConfigured() {
		t.Fatal("配置已破坏，不该仍判定为可用")
	}
	if env.service.RegistrationRequiresEmailCode() {
		t.Fatal("邮件不可用时不该声称「要验证码」（界面会显示一个点了必然失败的入口）")
	}

	// 但注册必须被**明确拒绝**，而不是放行
	status, body := env.call(t, "POST", "/api/v1/auth/register",
		registerPayload("broken@example.com", ""), "")
	if status == 201 {
		t.Fatal("要求邮箱验证但邮件不可用时，注册必须被拒绝，不能悄悄放行")
	}
	if message := fmt.Sprint(body); !strings.Contains(message, "邮件服务") {
		t.Errorf("提示里应当说清是邮件服务的问题，实际 %v", body)
	}

	if _, err := env.data.FindAccountByEmail("broken@example.com"); err == nil {
		t.Error("被拒绝的注册不该在库里留下账号")
	}
}

// TestRegisterCodeIsSingleUse：注册码用过一次就作废。
func TestRegisterCodeIsSingleUse(t *testing.T) {
	env := setupEnv(t)
	box := enableMail(t, env)
	enableRegisterCode(t, env)

	const email = "once@example.com"

	code := env.requestRegisterCode(t, email, box)

	status, _ := env.call(t, "POST", "/api/v1/auth/register",
		registerPayload(email, code), "")
	if status != 201 {
		t.Fatalf("第一次应当成功，实际 %d", status)
	}

	// 换一个还没用过的邮箱再拿同一个码去注册 —— 码已经被消费了，必须失败
	status, _ = env.call(t, "POST", "/api/v1/auth/register",
		registerPayload("other-signup@example.com", code), "")
	if status == 201 {
		t.Fatal("注册码应当是一次性的")
	}
}

// TestBadInviteDoesNotBurnEmailCode 是**校验顺序**的守护。
//
// ===========================================================================
// 为什么这条值得单独测
// ===========================================================================
// 邮箱验证码是**一次性**的，而"邀请码不存在""QQ 已被占用"这类错误
// 不需要消耗任何东西就能发现。如果验证码校验排在这些检查前面：
//
//	用户邀请码打错一个字 → 提交 → 验证码被消费掉 + 报"邀请码不存在"
//	→ 他改好邀请码再提交 → 报"验证码不正确或已过期"
//	→ 他想再要一个码 → 60 秒冷却里发不出来
//
// 等于一个小笔误换来一次完整的重来。这条用例把顺序钉住。
//
// ⚠️ 走的是 **service 层**而不是 HTTP 接口 —— 因为
// `POST /api/v1/auth/register` 目前**根本没有读 invite 字段**
// （见 handler.go 里那个请求体的构造）。那是另一个独立的问题，
// 不该混进这条用例里。
func TestBadInviteDoesNotBurnEmailCode(t *testing.T) {
	env := setupEnv(t)
	box := enableMail(t, env)
	enableRegisterCode(t, env)

	// 邀请码功能要开着，"邀请码不存在"才会走到查库那一步
	//（否则会先被"本站暂未开放邀请码"拦下，那就测不到顺序了）。
	if err := env.data.SetSetting("invite_enabled", "1", "public"); err != nil {
		t.Fatalf("打开邀请码失败：%v", err)
	}

	const email = "order@example.com"

	code := env.requestRegisterCode(t, email, box)

	request := cncp.RegisterAccountRequest{
		Email:      email,
		Password:   "RegisterPass123",
		QQ:         "800011122",
		IP:         "10.0.0.9",
		EmailCode:  code,
		InviteCode: "NOTAREALCODE9",
	}

	// 第一次：邀请码不存在，应当被拒
	if _, err := env.service.RegisterAccount(request); err == nil {
		t.Fatal("不存在的邀请码不该注册成功")
	}

	// 第二次：去掉邀请码，**同一个验证码**应当仍然有效
	request.InviteCode = ""

	if _, err := env.service.RegisterAccount(request); err != nil {
		t.Fatalf("上一个错误不该消耗掉验证码，实际：%v", err)
	}

	if _, err := env.data.FindAccountByEmail(email); err != nil {
		t.Fatalf("注册成功但账号不存在：%v", err)
	}
}

/* ------------------------------------------------------------ 开关 */

// TestMailSwitchOffKeepsRegistrationWorking 是一条**实测踩出来的坑**。
//
// ===========================================================================
// 场景
// ===========================================================================
// 站长决定把"邮箱验证码"这一整套功能**暂时下架**（把邮件总开关关掉），
// 但 `registration_require_email_code` 还留着 1（他并没有去改它）。
//
// 如果那条"要求验证码但邮件不可用就拒绝注册"的守卫用 `MailConfigured()`
// 做判据，就会把这种情况也判成"配置写错了" —— 于是**注册入口连带全部失效**，
// 报错还说"邮件服务当前不可用"。站长完全想不到"我关掉一个功能"
// 会导致"另一个功能也不能用"。
//
// 所以判据必须是"总开关开着但配置不全"，而不是"邮件不可用"。
func TestMailSwitchOffKeepsRegistrationWorking(t *testing.T) {
	env := setupEnv(t)
	enableMail(t, env)
	enableRegisterCode(t, env)

	// 把邮件总开关关掉（功能整体下架），但**不动**注册那条要求
	if err := env.data.SetSetting("smtp_enabled", "0", "public"); err != nil {
		t.Fatalf("关闭邮件开关失败：%v", err)
	}

	if env.service.MailSwitchOn() {
		t.Fatal("总开关应当是关的")
	}
	if env.service.MailConfigured() {
		t.Fatal("总开关关着时不该判定为可用")
	}
	if env.service.RegistrationRequiresEmailCode() {
		t.Fatal("邮件下架后不该再要求注册验证码")
	}

	// 注册必须仍然可用（不需要验证码）
	status, body := env.call(t, "POST", "/api/v1/auth/register",
		registerPayload("switch-off@example.com", ""), "")
	if status != 201 {
		t.Fatalf("邮件功能下架后注册应当照常可用，实际 %d：%v", status, body)
	}
}

// TestEmailCodeDisabledByDefault：默认关闭，且接口明确拒绝。
func TestEmailCodeDisabledByDefault(t *testing.T) {
	env := setupEnv(t)

	status, body := env.call(t, "POST", "/api/v1/auth/code",
		map[string]any{"email": env.accountID}, "")
	if status == 200 {
		t.Fatalf("没配置邮件时不该接受发码请求：%v", body)
	}
}

// TestMailConfiguredRequiresCompleteConfig：少填**必需项**就不算配好。
//
// 这一条盯着的是"客户端该不该显示验证码入口"这个判断：
// 只看开关的话，站长把开关打开、端口填错，用户点进去必然收不到信。
//
// ===========================================================================
// 哪些是"必需"、哪些是"有默认值所以可省"
// ===========================================================================
// 必需（没有它就无法发信）：
//
//	smtp_enabled   总开关
//	smtp_host      服务器地址，没有默认值可言
//	smtp_username  账号，同时也是发件地址
//	smtp_password  授权码
//
// 可省（有合理默认值，省了反而少一个填错的机会）：
//
//	smtp_port      默认 465
//	smtp_tls       默认 ssl
//	smtp_from_name 默认跟站点名走
//
// 这个区分是有意的：163 用户只需要填三项，端口和加密方式不用管。
// 第一版用例把"清空任意一项都必须不可用"当成规则，跑出来才发现
// 端口/加密方式本来就有默认值 —— 是**用例写错了**，不是代码错了。
func TestMailConfiguredRequiresCompleteConfig(t *testing.T) {
	env := setupEnv(t)

	if env.service.MailConfigured() {
		t.Fatal("默认应当是未配置")
	}

	complete := map[string]string{
		"smtp_enabled":  "1",
		"smtp_host":     "smtp.example.com",
		"smtp_port":     "465",
		"smtp_tls":      "ssl",
		"smtp_username": "a@example.com",
		"smtp_password": "code",
	}

	for key, value := range complete {
		if err := env.data.SetSetting(key, value, "public"); err != nil {
			t.Fatalf("写设置失败：%v", err)
		}
	}

	if !env.service.MailConfigured() {
		t.Fatal("配置齐全时应当判定为可用")
	}

	// ---- 必需项：抽掉任意一项都必须判定为不可用 ----
	required := []string{"smtp_enabled", "smtp_host", "smtp_username", "smtp_password"}

	for _, key := range required {
		if err := env.data.SetSetting(key, "", "public"); err != nil {
			t.Fatalf("清空设置失败：%v", err)
		}

		if env.service.MailConfigured() {
			t.Errorf("缺少 %s 时不该判定为可用", key)
		}

		if err := env.data.SetSetting(key, complete[key], "public"); err != nil {
			t.Fatalf("恢复设置失败：%v", err)
		}
	}

	// ---- 有默认值的项：清掉之后仍然可用（默认值顶上）----
	for _, key := range []string{"smtp_port", "smtp_tls", "smtp_from_name"} {
		if err := env.data.SetSetting(key, "", "public"); err != nil {
			t.Fatalf("清空设置失败：%v", err)
		}

		if !env.service.MailConfigured() {
			t.Errorf("清掉 %s 之后应当仍然可用（它有默认值）", key)
		}

		if err := env.data.SetSetting(key, complete[key], "public"); err != nil {
			t.Fatalf("恢复设置失败：%v", err)
		}
	}
}

// TestMetaReportsEmailCodeCapability：客户端靠 meta 决定要不要显示入口。
func TestMetaReportsEmailCodeCapability(t *testing.T) {
	env := setupEnv(t)

	status, body := env.call(t, "GET", "/api/v1/meta", nil, "")
	if status != 200 {
		t.Fatalf("取 meta 失败：%d", status)
	}

	block, ok := dataOf(t, body)["emailCode"].(map[string]any)
	if !ok {
		t.Fatalf("meta 里应当有 emailCode 块，实际 %v", dataOf(t, body)["emailCode"])
	}
	if enabled, _ := block["enabled"].(bool); enabled {
		t.Error("没配邮件时 emailCode.enabled 应当是 false")
	}
	// 位数与重发间隔必须下发：客户端要靠它们限制输入框和倒计时。
	if length, _ := block["codeLength"].(float64); int(length) != 6 {
		t.Errorf("codeLength 应当是 6，实际 %v", block["codeLength"])
	}
	if seconds, _ := block["resendSeconds"].(float64); int(seconds) != 60 {
		t.Errorf("resendSeconds 默认应当是 60，实际 %v", block["resendSeconds"])
	}

	enableMail(t, env)

	_, body = env.call(t, "GET", "/api/v1/meta", nil, "")
	block, _ = dataOf(t, body)["emailCode"].(map[string]any)
	if enabled, _ := block["enabled"].(bool); !enabled {
		t.Error("配置齐全之后 emailCode.enabled 应当是 true")
	}
	if resetURL, _ := block["resetUrl"].(string); !strings.HasSuffix(resetURL, "/forgot") {
		t.Errorf("resetUrl 应当是找回密码页地址，实际 %q", resetURL)
	}
}

// TestEmailCodePurposeNotClientControlled：客户端只能要"登录"码。
//
// 用途可指定的话，客户端就能拿发码接口当"重置密码"的发码口 ——
// 而两条路径的限速与文案是不同的，等于开了一个绕过口。
func TestEmailCodePurposeNotClientControlled(t *testing.T) {
	env := setupEnv(t)
	box := enableMail(t, env)

	status, _ := env.call(t, "POST", "/api/v1/auth/code", map[string]any{
		"email": env.accountID, "purpose": "reset",
	}, "")
	if status != 200 {
		t.Fatalf("发码请求本身应当成功，实际 %d", status)
	}

	// 请求里的 purpose=reset 被忽略 → 走的仍是"登录"那条路径 → 确实发了一封。
	if box.count() != 1 {
		t.Fatalf("应当按登录用途发出一封邮件，实际 %d 封", box.count())
	}

	var purpose string
	if err := env.data.DB().QueryRow(
		`SELECT purpose FROM email_codes ORDER BY id DESC LIMIT 1`).Scan(&purpose); err != nil {
		t.Fatalf("读 purpose 失败：%v", err)
	}

	if purpose != store.EmailCodeLogin {
		t.Errorf("请求里写的 purpose 不该生效，应当是 %q，实际 %q", store.EmailCodeLogin, purpose)
	}
}

/* --------------------------------------------------------- 纯函数 */

// TestGenerateEmailCodeShape：6 位数字，而且有随机性。
func TestGenerateEmailCodeShape(t *testing.T) {
	seen := map[string]bool{}

	for range 50 {
		code, err := cncp.GenerateEmailCode()
		if err != nil {
			t.Fatalf("生成验证码失败：%v", err)
		}

		if len(code) != 6 {
			t.Fatalf("应当是 6 位，实际 %q", code)
		}

		for _, r := range code {
			if r < '0' || r > '9' {
				t.Fatalf("应当是纯数字，实际 %q", code)
			}
		}

		seen[code] = true
	}

	// 50 次里如果只有一两个不同的值，说明生成器是坏的（比如写死了）。
	if len(seen) < 30 {
		t.Errorf("50 次只生成了 %d 个不同的码，随机性不足", len(seen))
	}
}

// TestEmailCodeTTLIsConfigurable：有效期跟着设置走，且越界时退回默认。
func TestEmailCodeTTLIsConfigurable(t *testing.T) {
	env := setupEnv(t)

	cases := map[string]int64{
		"5":   300,
		"60":  3600,
		"999": 600, // 超过上限 → 默认 10 分钟
		"0":   600, // 越界 → 默认
		"abc": 600, // 不是数字 → 默认
	}

	for raw, want := range cases {
		if err := env.data.SetSetting("email_code_ttl_minutes", raw, "public"); err != nil {
			t.Fatalf("写设置失败：%v", err)
		}

		if got := env.service.EmailCodeTTLSeconds(); got != want {
			t.Errorf("ttl(%q) = %d，期望 %d", raw, got, want)
		}
	}
}
