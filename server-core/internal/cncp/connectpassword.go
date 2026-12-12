package cncp

import (
	"crypto/sha256"
	"crypto/subtle"
	"log/slog"
	"strings"
	"time"
)

// ===========================================================================
// 连接密码（站长可选的一道闸门）
// ===========================================================================
// 打开后：客户端在用户点「连接」时弹一个输入框，填对了才继续取配置。
//
// 为什么密码**不下发**给客户端、只由服务端校验：
// meta 是公开接口（不需要登录），把密码放进 meta 等于贴在公告栏上。
// 所以 meta 只发"要不要密码"和"去哪儿拿密码"这两件事，
// 真值留在服务端，客户端每次连之前 POST 一次来核。
//
// ⚠️ 这是一道**软闸门**，不是安全边界：能改客户端的人可以直接跳过它。
// 它的用途是"让随手分享出去的账号/配置多一层门槛"，不是防破解。
// 真要拦人，靠的是账号本身（登录、设备数、流量额度）。
//
// 为什么校验也要限速：不加限速的话，这个接口就变成一个**在线爆破**入口
// （猜中与否的响应不同）。按设备计数，与登录失败限速同一套表。
const (
	// connectPasswordFailLimit 是窗口内允许的失败次数。
	// 比登录宽松一点：密码是共享给一群人的，有人敲错很正常。
	connectPasswordFailLimit = 10
	// connectPasswordFailWindow 是失败计数的滑动窗口。
	connectPasswordFailWindow = 15 * time.Minute
)

// connectPasswordSetting 读连接密码开关（默认关）。
func (s *Service) connectPasswordSetting() (enabled bool, password string, hint string) {
	enabled = s.settingBool("connect_password_enabled", false)
	password = strings.TrimSpace(s.setting("connect_password", ""))
	hint = strings.TrimSpace(s.setting("connect_password_hint", ""))

	return enabled, password, hint
}

// ConnectPasswordActive 判断连接密码功能当前是否**真的**生效。
//
// 光开开关不算数：密码为空时视为没开 —— 否则站长只勾了开关、忘了填密码，
// 结果就是"所有用户都连不上、而输入框提示还没写"。
func (s *Service) ConnectPasswordActive() bool {
	enabled, password, _ := s.connectPasswordSetting()

	return enabled && password != ""
}

// MetaConnectPassword 组装下发块。**不含密码本身**（见文件顶部的说明）。
func (s *Service) MetaConnectPassword() MetaConnectPassword {
	enabled, password, hint := s.connectPasswordSetting()

	return MetaConnectPassword{
		Enabled: enabled && password != "",
		Hint:    hint,
	}
}

// VerifyConnectPassword 校验客户端提交的连接密码。
//
// 未开启（或密码为空）时**一律放行**：这样客户端可以在不确定的情况下
// 也无脑调一次，老客户端、关了开关的服务端都不会被它挡住。
func (s *Service) VerifyConnectPassword(session *Session, submitted string, now time.Time) error {
	if !s.ConnectPasswordActive() {
		return nil
	}

	// 限速键用设备号：与"谁在猜"绑定，而不是"哪台服务器在转发"。
	key := "connect-password:" + session.Device.DeviceID
	since := now.Add(-connectPasswordFailWindow).Unix()

	count, err := s.store.CountRateEvents("connect_password", key, since)
	if err != nil {
		// 限速查询失败**放行**：让限速表的故障变成"暂时不限速"，
		// 而不是"所有人都连不上"（与登录限速同一个取舍）。
		slog.Warn("connect-password rate-limit lookup failed; allowing this request", "error", err)
	} else if count >= connectPasswordFailLimit {
		return FailWith(CodeRateLimited, "Too many incorrect passwords. Please try again later.")
	}

	_, password, _ := s.connectPasswordSetting()
	submitted = strings.TrimSpace(submitted)

	// ⚠️ 恒定时间比较：普通 == 会在第一个不同的字符上提前返回，
	// 泄露"猜对了几个前缀"。两个长度不同的串用 ConstantTimeCompare
	// 也要先垫成同长，这里用 SHA-256 之后的定长摘要比较更省事。
	if !constantTimeEqual(password, submitted) {
		s.recordConnectPasswordFailure(key, now)

		return Fail(CodeConnectPasswordInvalid)
	}

	return nil
}

func (s *Service) recordConnectPasswordFailure(key string, now time.Time) {
	if err := s.store.RecordRateEvent("connect_password", key, now.Unix()); err != nil {
		slog.Warn("failed to record connect-password failures", "error", err)
	}
}

// constantTimeEqual 比较两个字符串是否相等，且耗时与内容无关。
//
// 先各自 SHA-256 成 32 字节再比：这样长度不同也不会让 ConstantTimeCompare
// 提前返回（它遇到长度不等会立即返回 0）。
func constantTimeEqual(a, b string) bool {
	ah := sha256.Sum256([]byte(a))
	bh := sha256.Sum256([]byte(b))

	return subtle.ConstantTimeCompare(ah[:], bh[:]) == 1
}
