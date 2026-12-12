package cncp

import (
	"fmt"
	"html"
	"log/slog"
	"strconv"
	"strings"

	"github.com/cupzz/cncp-server/internal/mailer"
)

// ===========================================================================
// 邮件相关：读设置、发验证码
// ===========================================================================
// 设置项本身在管理后台的「站点设置 → 邮件与验证码」里，键名都带 smtp_ / email_code_
// 前缀。这里集中做四件事：
//   1. 把散在 settings 表里的字符串拼成一个 mailer.Config
//   2. 把"能不能用"变成一个布尔（客户端据此决定要不要显示验证码登录入口）
//   3. 渲染验证码邮件的正文
//   4. 发出去，并且**把真实错误原样往上抛**（站长要靠它排障）

// 邮件设置的默认值与边界。
const (
	DefaultSMTPPort = 465

	// 验证码有效期。10 分钟是行业惯例：足够用户去收信、又不至于让一封
	// 被转发的邮件长期有效。
	DefaultEmailCodeTTLMinutes = 10
	MaxEmailCodeTTLMinutes     = 60

	// 同一邮箱两次发码的最小间隔。60 秒挡住了"连点十次刷爆配额"，
	// 又不至于让用户觉得"重发按钮坏了"。
	DefaultEmailCodeResendSeconds = 60
	MinEmailCodeResendSeconds     = 30

	// 同一邮箱每天最多发几条（登录与找回各算各的）。
	// 正常用户一天用不到 5 条，所以 10 条基本只会拦住刷子。
	DefaultEmailCodeDailyLimit = 10
	MaxEmailCodeDailyLimit     = 50

	// 同一 IP 每小时最多请求几条。这一条挡的是"拿一堆邮箱轮着刷"——
	// 按邮箱限速对那种攻击完全无效。
	EmailCodeHourlyIPLimit = 20

	// 一个验证码最多被试几次。6 位码在有效期内试 5 次命中概率是 5e-6。
	emailCodeMaxAttempts = 5

	// 验证码位数。改它要同时改邮件模板里的说法与客户端输入框。
	emailCodeLength = 6
)

// MailSwitchOn 只回答一个更弱的问题：**站长有没有把邮件总开关打开**。
//
// ===========================================================================
// 为什么需要区分"开关关着"与"开关开着但配置不全"
// ===========================================================================
// 这两种情况看起来都是"邮件不可用"，但站长的**意图完全不同**：
//
//	开关关着           → "我不想用邮件相关功能"（比如把功能整体下架、暂缓上线）
//	开关开着但配置不全 → "我想用，但哪里填错了"
//
// 注册那条"要求验证码但邮件不可用就拒绝注册"的守卫，只该对第二种生效。
// 否则会踩一个很难查的坑：站长把邮件总开关一关（本意是"先不要这个功能"），
// **注册入口会连带全部失效**，而报错说的是"邮件服务当前不可用"，
// 他不会想到"关掉一个功能"会导致"另一个功能也不能用"。
//
// 这个坑是实测踩到的：把邮箱验证码功能整体下架（关掉总开关）时，
// 注册立刻全部被拒 —— 因为 registration_require_email_code 还留着 1。
func (s *Service) MailSwitchOn() bool {
	return s.settingBool("smtp_enabled", false)
}

// MailConfigured 表示"邮件功能开着，而且配置是完整的"。
//
// 导出给管理后台用：设置页保存之后要能立刻告诉站长"配置齐了没有"，
// 而它对"齐了"的定义必须与客户端隐藏/显示验证码入口用的是同一个。
//
// ===========================================================================
// 为什么配置不完整时也要算"没开"
// ===========================================================================
// 只判断开关的话，站长把 smtp_enabled 打开、却把端口填错，
// 会出现最糟的组合：**客户端照样显示验证码登录入口**，用户点进去
// 等一分钟收不到信，然后来问站长 —— 而站长在后台看到的是"开关是开的"。
//
// 让"没配好"等于"没开"，入口就不会出现；站长在设置页点一次
// 「发送测试邮件」就能看到具体是哪里不对（那才是他该看的地方）。
func (s *Service) MailConfigured() bool {
	if !s.MailSwitchOn() {
		return false
	}

	_, err := s.mailConfig()

	return err == nil
}

// mailConfig 把设置拼成发信配置。
//
// 任何一项缺失都返回错误，错误文案直接来自 mailer.Validate —— 它会说
// "SMTP 账号没填"这种站长能立刻照做的话。
func (s *Service) mailConfig() (mailer.Config, error) {
	host := strings.TrimSpace(s.setting("smtp_host", ""))
	username := strings.TrimSpace(s.setting("smtp_username", ""))
	password := s.setting("smtp_password", "")

	// 发件人显示名：站长没单独填就跟站点名走。
	fromName := strings.TrimSpace(s.setting("smtp_from_name", ""))
	if fromName == "" {
		fromName = s.siteName()
	}

	security := strings.TrimSpace(s.setting("smtp_tls", ""))
	if security == "" {
		security = mailer.SecuritySSL
	}

	config := mailer.Config{
		Host:        host,
		Port:        s.settingInt("smtp_port", DefaultSMTPPort, 1, 65535),
		Username:    username,
		Password:    password,
		FromAddress: username,
		FromName:    fromName,
		Security:    security,
	}

	if err := mailer.Validate(config); err != nil {
		return config, err
	}

	return config, nil
}

// SendMail 用当前设置发一封信。
//
// 导出给管理后台的「发送测试邮件」用：那条路径必须能拿到**真实错误**
// （`535 authentication failed` 之类），否则站长只能看到一个
// "测试失败"而不知道改哪里。
func (s *Service) SendMail(to, subject, text, htmlBody string) error {
	config, err := s.mailConfig()
	if err != nil {
		return err
	}

	return mailer.Send(config, mailer.Message{
		To:      []string{to},
		Subject: subject,
		Text:    text,
		HTML:    htmlBody,
	})
}

// siteName 返回站点名（带兜底）。
func (s *Service) siteName() string {
	name := strings.TrimSpace(s.setting("site_name", ""))
	if name == "" {
		return "Clash 节点分发"
	}

	return name
}

// EmailCodeTTLSeconds 是验证码有效期（秒）。
//
// 导出是为了让测试能直接验证"设置 → 边界夹取 → 实际有效期"这条链路，
// 而不必等到一个码真的过期（那要 10 分钟）。
func (s *Service) EmailCodeTTLSeconds() int64 {
	return int64(s.settingInt(
		"email_code_ttl_minutes", DefaultEmailCodeTTLMinutes, 1, MaxEmailCodeTTLMinutes,
	)) * 60
}

// EmailCodeResendSeconds 是同一邮箱两次发码的最小间隔（秒）。
//
// 它同时被 meta 下发给客户端（见 MetaEmailCode.ResendSeconds 的注释）。
func (s *Service) EmailCodeResendSeconds() int64 {
	return int64(s.settingInt(
		"email_code_resend_seconds", DefaultEmailCodeResendSeconds,
		MinEmailCodeResendSeconds, 3600,
	))
}

// emailCodeDailyLimit 是同一邮箱每天的发码上限。
func (s *Service) emailCodeDailyLimit() int {
	return s.settingInt("email_code_daily_limit", DefaultEmailCodeDailyLimit, 1, MaxEmailCodeDailyLimit)
}

// settingInt 读一个整数设置，越界或不是数字时退回默认值。
//
// 与 delayTestTimeoutMS 同一条原则：这些是运营参数，
// 填错了应当**退回默认**而不是让整个功能报 500。
func (s *Service) settingInt(key string, fallback, min, max int) int {
	raw := strings.TrimSpace(s.setting(key, ""))
	if raw == "" {
		return fallback
	}

	value, err := strconv.Atoi(raw)
	if err != nil || value < min || value > max {
		if err == nil {
			slog.Warn("mail settings out of allowed range; using defaults",
				"key", key, "value", value, "min", min, "max", max, "fallback", fallback)
		}

		return fallback
	}

	return value
}

// emailCodePurposeLabel 是邮件正文里对用途的说法。
//
// 收信人要靠这一行判断"这封信是不是我要的、是不是我本人操作的"。
// 说错的后果不只是困惑：一封写着「登录验证码」的信，实际是别人在
// 用 API 查这个账号，用户会以为自己的号被盗了。
func emailCodePurposeLabel(purpose string) string {
	if purpose == purposeReset {
		return "找回密码"
	}
	if purpose == purposeExtQuery {
		return "账号信息查询"
	}

	return "登录"
}

// renderEmailCode 生成验证码邮件的两个版本（纯文本 + HTML）。
//
// ===========================================================================
// 为什么要给纯文本版
// ===========================================================================
// 只发 HTML 的邮件会被多数反垃圾系统额外扣分，而且国内不少邮箱的
// 「纯文本模式」下会显示一片空白 —— 用户看到的就是"这个站发来的信是空的"。
//
// 正文统一用**站名 + 用途 + 验证码 + 有效期 + 不是你本人请忽略**这五段。
// 没有这句话的验证码邮件很容易被用户当成钓鱼邮件举报。
func (s *Service) renderEmailCode(purpose, code string, minutes int) (string, string) {
	site := s.siteName()
	label := emailCodePurposeLabel(purpose)

	text := fmt.Sprintf(`%s —— %s验证码

你的验证码是：%s

%d 分钟内有效，请勿转发给他人。
如果这不是你本人的操作，忽略本邮件即可，你的账号不会有任何变化。
`, site, label, code, minutes)

	// HTML 里所有站点名都过一遍转义：站名是站长填的，
	// 它会被塞进邮件正文，不转义的话站名里带个 <script> 就成立了。
	escaped := html.EscapeString(site)

	htmlBody := fmt.Sprintf(`<div style="font-family:-apple-system,'Segoe UI',Roboto,sans-serif;max-width:520px;margin:0 auto;padding:24px">
  <h2 style="margin:0 0 4px;font-size:18px;color:#111">%s</h2>
  <p style="margin:0 0 20px;color:#666;font-size:13px">%s验证码</p>
  <p style="margin:0 0 8px;color:#111;font-size:14px">你的验证码是：</p>
  <p style="margin:0 0 20px;font-size:32px;font-weight:700;letter-spacing:8px;color:#111">%s</p>
  <p style="margin:0 0 6px;color:#666;font-size:13px">%d 分钟内有效，请勿转发给他人。</p>
  <p style="margin:0;color:#999;font-size:12px">如果这不是你本人的操作，忽略本邮件即可，你的账号不会有任何变化。</p>
</div>`, escaped, html.EscapeString(label), code, minutes)

	return text, htmlBody
}

// emailCodeSubject 是验证码邮件的主题。
//
// 带上站名与用途：用户在收件箱里一眼就能判断"这是不是我要的那封信"，
// 而不是看到一排「验证码」不知所措。
func (s *Service) emailCodeSubject(purpose, code string) string {
	return fmt.Sprintf("【%s】%s验证码 %s", s.siteName(), emailCodePurposeLabel(purpose), code)
}
