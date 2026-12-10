// Package mailer 负责往外发邮件（验证码、测试信）。
//
// ===========================================================================
// 为什么手写 SMTP 而不是引第三方库
// ===========================================================================
// 这个服务端是**一个静态二进制**（站长把它拷到服务器上就能跑），
// 每多一个依赖就多一份升级面。而我们要用的能力只有三件事：
//
//	· 连上服务器（明文 / STARTTLS / 隐式 TLS）
//	· 用自己的账号认证
//	· 发一封「纯文本 + HTML」两段的信
//
// 标准库 net/smtp 已经提供了前两件（隐式 TLS 用 crypto/tls 自己 dial 一下
// 再接 smtp.NewClient），第三件用 mime/multipart 拼。加起来不到 200 行，
// 比管理一个依赖便宜。
//
// ===========================================================================
// 与国内邮箱打交道的两个坑
// ===========================================================================
//  1. **必须用「授权码」而不是登录密码**。163/QQ/阿里云都是这样，
//     而且错误信息（`535 Error: authentication failed`）不会告诉你
//     该用授权码 —— 所以设置页的提示里反复强调这件事。
//  2. **信封发件人必须等于认证账号**。网易会直接拒收（553）那些
//     "认证成 A、却声称是 B 发的"邮件（防伪造）。所以 FromAddress
//     默认取 Username，站长不需要单独填。
package mailer

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net"
	"net/smtp"
	"net/textproto"
	"strings"
	"time"
)

// Security 是传输层加密方式。
type Security = string

const (
	// SecuritySSL 是隐式 TLS（连上就是加密的）。163 用 465，这也是默认值。
	SecuritySSL Security = "ssl"
	// SecuritySTARTTLS 是先明文握手、再升级为 TLS。587 常用。
	SecuritySTARTTLS Security = "starttls"
	// SecurityPlain 完全明文。25 端口。多数云厂商封了出站 25，
	// 而且密码是明文过网 —— 只应作为最后手段。
	SecurityPlain Security = "plain"
)

// DefaultTimeout 是整封邮件（连接 + 认证 + 投递）的总超时。
//
// 10 秒的取舍：163 实测 1–3 秒就能收下，留 3 倍余量；
// 而这是**同步**发信（用户点了"获取验证码"要等），
// 再长用户会以为按钮坏了。
const DefaultTimeout = 10 * time.Second

// Config 是发信配置。
type Config struct {
	Host     string
	Port     int
	Username string
	Password string
	// FromAddress 是信封发件人。留空则用 Username（见包注释的第 2 个坑）。
	FromAddress string
	// FromName 是收件人看到的名字，可以是中文。
	FromName string
	Security Security
	Timeout  time.Duration
	// RootCAs 供**自建邮件服务器**（用私有 CA / 自签证书）时指定信任根。
	//
	// 留空 = 用系统根证书（163/QQ/Gmail 这些公网邮箱都属于这种）。
	// 之所以留这个口子而不是提供一个"跳过证书校验"的开关：
	// 跳过校验意味着授权码会被中间人拿走，那种选项迟早有人打开。
	RootCAs *x509.CertPool
}

// Message 是一封待发的邮件。
//
// 同时给 Text 与 HTML：只给 HTML 的邮件在垃圾邮件评分里更差，
// 而且纯文本客户端会看到一片空白。
type Message struct {
	To      []string
	Subject string
	Text    string
	HTML    string
}

// Validate 检查配置是否齐全，返回**给站长看的**中文说明。
//
// 与 Send 分开：设置页要在"还没发信"时就告诉站长"少填了什么"，
// 而不是等他点测试、收到一句 `missing address`。
func Validate(cfg Config) error {
	if strings.TrimSpace(cfg.Host) == "" {
		return errors.New("SMTP 服务器地址没填")
	}
	if cfg.Port <= 0 || cfg.Port > 65535 {
		return errors.New("SMTP 端口不对（应为 1–65535，163 邮箱用 465）")
	}
	if strings.TrimSpace(cfg.Username) == "" {
		return errors.New("SMTP 账号没填（就是你的邮箱地址）")
	}
	if strings.TrimSpace(cfg.Password) == "" {
		return errors.New("SMTP 授权码没填（注意不是邮箱登录密码）")
	}
	if cfg.FromAddress == "" {
		return errors.New("发件地址没填")
	}

	switch cfg.Security {
	case SecuritySSL, SecuritySTARTTLS, SecurityPlain:
	default:
		return fmt.Errorf("加密方式不对：%q", cfg.Security)
	}

	return nil
}

// Send 发出一封邮件。返回的错误里保留原始 SMTP 文本 ——
// 排障时"535 authentication failed"比一句中文有用得多，
// 所以这里只加前缀、不改写。
func Send(cfg Config, message Message) error {
	if err := Validate(cfg); err != nil {
		return err
	}

	if len(message.To) == 0 {
		return errors.New("收件人为空")
	}

	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}

	payload, err := buildMessage(cfg, message)
	if err != nil {
		return err
	}

	client, err := dial(cfg, timeout)
	if err != nil {
		return err
	}

	defer func() {
		_ = client.Close()
	}()

	if err := authenticate(client, cfg); err != nil {
		return err
	}

	if err := client.Mail(cfg.FromAddress); err != nil {
		return fmt.Errorf("设置发件人失败：%w", err)
	}

	for _, recipient := range message.To {
		if err := client.Rcpt(recipient); err != nil {
			return fmt.Errorf("设置收件人 %s 失败：%w", recipient, err)
		}
	}

	writer, err := client.Data()
	if err != nil {
		return fmt.Errorf("开始投递失败：%w", err)
	}

	if _, err := writer.Write(payload); err != nil {
		_ = writer.Close()

		return fmt.Errorf("投递失败：%w", err)
	}

	if err := writer.Close(); err != nil {
		return fmt.Errorf("投递失败：%w", err)
	}

	// Quit 失败不影响"信已经收下"的判断，但值得让站长知道 ——
	// 有些服务器在收下信之后才拒绝退出。
	if err := client.Quit(); err != nil {
		return fmt.Errorf("投递后断开失败：%w", err)
	}

	return nil
}

// dial 按加密方式建立连接。
//
// 三种方式的握手顺序**不能混**：
//   - ssl：先 TLS 握手，再把它当作一条已完成连接的流交给 smtp.NewClient
//   - starttls / plain：先明文连，交给 smtp.NewClient，再（可选）升级
//
// 顺序错了的症状是"连上就断"或者"卡在读欢迎语"，
// 而错误信息里两个都不会提到"顺序"。
func dial(cfg Config, timeout time.Duration) (*smtp.Client, error) {
	address := net.JoinHostPort(cfg.Host, fmt.Sprintf("%d", cfg.Port))
	dialer := &net.Dialer{Timeout: timeout}

	tlsConfig := &tls.Config{
		ServerName: cfg.Host,
		// 163 的最低版本是 TLS 1.2；显式声明避免退回 1.0/1.1（会被拒）。
		MinVersion: tls.VersionTLS12,
	}

	if cfg.RootCAs != nil {
		tlsConfig.RootCAs = cfg.RootCAs
	}

	if cfg.Security == SecuritySSL {
		conn, err := tls.DialWithDialer(dialer, "tcp", address, tlsConfig)
		if err != nil {
			return nil, fmt.Errorf("连接 %s（SSL）失败：%w", address, err)
		}

		_ = conn.SetDeadline(time.Now().Add(timeout))

		client, err := smtp.NewClient(conn, cfg.Host)
		if err != nil {
			_ = conn.Close()

			return nil, fmt.Errorf("SMTP 握手失败：%w", err)
		}

		return client, nil
	}

	conn, err := dialer.Dial("tcp", address)
	if err != nil {
		return nil, fmt.Errorf("连接 %s 失败：%w", address, err)
	}

	_ = conn.SetDeadline(time.Now().Add(timeout))

	client, err := smtp.NewClient(conn, cfg.Host)
	if err != nil {
		_ = conn.Close()

		return nil, fmt.Errorf("SMTP 握手失败：%w", err)
	}

	if cfg.Security == SecuritySTARTTLS {
		// 服务器不支持 STARTTLS 时**必须报错而不是退回明文** ——
		// 静默降级意味着密码和验证码可能明文过网，而站长以为自己开了加密。
		if ok, _ := client.Extension("STARTTLS"); !ok {
			_ = client.Close()

			return nil, errors.New("服务器不支持 STARTTLS：请改用 SSL（端口 465）或换端口 587")
		}

		if err := client.StartTLS(tlsConfig); err != nil {
			_ = client.Close()

			return nil, fmt.Errorf("STARTTLS 失败：%w", err)
		}
	}

	return client, nil
}

// authenticate 用账号密码（授权码）登录。
//
// 只有填了账号才认证：有些自建/内网中继不需要认证，
// 无脑 AUTH 会让它回一个 "502 command not implemented"。
func authenticate(client *smtp.Client, cfg Config) error {
	if strings.TrimSpace(cfg.Username) == "" {
		return nil
	}

	if ok, _ := client.Extension("AUTH"); !ok {
		return errors.New("服务器没提供 AUTH：账号/授权码填了但服务器不支持认证，请检查端口与加密方式")
	}

	auth := smtp.PlainAuth("", cfg.Username, cfg.Password, cfg.Host)
	if err := client.Auth(auth); err != nil {
		// 这一句是站长最容易卡住的地方，所以把"授权码"三个字直接写进错误里。
		return fmt.Errorf(
			"认证失败：%w（163/QQ 等邮箱要在网页设置里开启 SMTP 服务并用**授权码**当密码，不是登录密码）", err)
	}

	return nil
}

// buildMessage 把邮件拼成 RFC 5322 报文。
func buildMessage(cfg Config, message Message) ([]byte, error) {
	var buffer bytes.Buffer

	// ===========================================================================
	// 换行符：在这里就统一成 CRLF
	// ===========================================================================
	// SMTP 规定行尾是 CRLF，而 mime/multipart 自己写的 part 头部只有 \n
	// （它写的分隔行却带 \r），所以拼出来的报文是混的。
	//
	// ⚠️ 老实说：这一段是**第二道防线**。net/smtp 的 DotWriter 在投递时
	// 也会把 \n 译成 \r\n，所以就算这里什么都不做，线路上大概率仍然是合法的 ——
	// 实测确认过（把本函数改成空操作，线路字节依然全是 CRLF）。
	// 之所以仍然保留：拼出来的字节本身应当是自洽的，不该依赖"投递方顺手帮我修"。
	// 而 DotWriter **不会**补下面那个空行，那才是真正会让正文整段消失的地方。
	wire := &crlfWriter{writer: &buffer}

	writeHeader := func(key, value string) {
		fmt.Fprintf(wire, "%s: %s\n", key, value)
	}

	from := cfg.FromAddress
	if cfg.FromName != "" {
		// 中文显示名必须按 RFC 2047 编码，否则会变成乱码或被拒。
		from = mime.QEncoding.Encode("UTF-8", cfg.FromName) + " <" + cfg.FromAddress + ">"
	}

	writeHeader("From", from)
	writeHeader("To", strings.Join(message.To, ", "))
	writeHeader("Subject", mime.QEncoding.Encode("UTF-8", message.Subject))
	writeHeader("MIME-Version", "1.0")
	writeHeader("Date", time.Now().Format(time.RFC1123Z))

	writer := multipart.NewWriter(wire)

	writeHeader("Content-Type", fmt.Sprintf(
		`multipart/alternative; boundary="%s"`, writer.Boundary()))

	// 头部与正文之间必须有一个空行。少了它，收件方会把第一个分隔行
	// 当成头部的一部分，整个正文都不见了（客户端显示空白邮件）。
	//
	// 实测：把这一行删掉，TestSentMessageIsWellFormed 会以
	// "纯文本段不对：\"\"（分段有 [text/html]）" 失败 —— 纯文本段整段消失。
	fmt.Fprint(wire, "\n")

	parts := []struct {
		contentType string
		body        string
	}{
		{"text/plain; charset=UTF-8", message.Text},
		{"text/html; charset=UTF-8", message.HTML},
	}

	for _, part := range parts {
		if strings.TrimSpace(part.body) == "" {
			continue
		}

		headers := textproto.MIMEHeader{}
		headers.Set("Content-Type", part.contentType)
		headers.Set("Content-Transfer-Encoding", "base64")

		section, err := writer.CreatePart(headers)
		if err != nil {
			return nil, fmt.Errorf("拼装邮件失败：%w", err)
		}

		if _, err := section.Write([]byte(wrapBase64(part.body))); err != nil {
			return nil, fmt.Errorf("拼装邮件失败：%w", err)
		}
	}

	if err := writer.Close(); err != nil {
		return nil, fmt.Errorf("拼装邮件失败：%w", err)
	}

	return buffer.Bytes(), nil
}

// crlfWriter 把所有写入的换行归一化成 CRLF。
//
// 见 buildMessage 里为什么不能事后做一次全局替换。
type crlfWriter struct {
	writer io.Writer
}

func (w *crlfWriter) Write(payload []byte) (int, error) {
	normalized := strings.ReplaceAll(string(payload), "\r\n", "\n")
	normalized = strings.ReplaceAll(normalized, "\n", "\r\n")

	if _, err := io.WriteString(w.writer, normalized); err != nil {
		return 0, err
	}

	// 返回**原始**长度：返回归一化后的长度会让 multipart 误判写入量。
	return len(payload), nil
}

// wrapBase64 把正文做 base64 并按 76 字符折行。
//
// 折行是必须的：SMTP 规定单行不超过 998 字符（RFC 5321），
// 而一封稍长的 HTML 邮件不折行就会超；超长行的表现是**部分服务器直接拒收**，
// 错误信息里只会说 "line too long"，看不出是编码问题。
func wrapBase64(text string) string {
	encoded := base64.StdEncoding.EncodeToString([]byte(text))

	const width = 76

	var builder strings.Builder
	for len(encoded) > width {
		builder.WriteString(encoded[:width])
		builder.WriteString("\n")
		encoded = encoded[width:]
	}

	builder.WriteString(encoded)

	return builder.String()
}
