package mailer

import (
	"bufio"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"io"
	"math/big"
	"mime"
	"mime/multipart"
	"net"
	"net/textproto"
	"strings"
	"sync"
	"testing"
	"time"
)

// ===========================================================================
// 用一个真的 SMTP 服务器来测发信
// ===========================================================================
// 这一层最容易出的错（换行符不合法、信封发件人和认证账号不一致、
// 分隔行少了前置空行）**全都不会让 Go 报错** —— 它们只会让对面
// 把信判成畸形。所以只测"函数返回 nil"是没有意义的：
// 必须让一个真的协议对端把报文收下来，再检查它收到的字节。

// captured 记录假服务器收到的东西。
type captured struct {
	mu       sync.Mutex
	mailFrom string
	rcpts    []string
	data     string
	authUser string
	authPass string
}

func (c *captured) recordMailFrom(value string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.mailFrom = value
}

func (c *captured) recordRcpt(value string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.rcpts = append(c.rcpts, value)
}

func (c *captured) recordData(value string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.data = value
}

func (c *captured) recordAuth(user, pass string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.authUser, c.authPass = user, pass
}

func (c *captured) message() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.data
}

// startFakeSMTP 起一个只会说 SMTP 的假服务器。
//
// tlsConfig 为 nil 时**不**广告 STARTTLS，用来验证"服务器不支持 STARTTLS
// 时必须报错、而不是静默退回明文"。
func startFakeSMTP(t *testing.T, tlsConfig *tls.Config) (string, *captured) {
	t.Helper()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("监听失败：%v", err)
	}

	box := &captured{}

	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}

			go serveFakeSMTP(conn, box, tlsConfig)
		}
	}()

	t.Cleanup(func() { _ = listener.Close() })

	return listener.Addr().String(), box
}

func serveFakeSMTP(conn net.Conn, box *captured, tlsConfig *tls.Config) {
	defer func() { _ = conn.Close() }()

	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	reader := textproto.NewConn(conn)

	if err := reader.PrintfLine("220 fake.local ESMTP ready"); err != nil {
		return
	}

	for {
		line, err := reader.ReadLine()
		if err != nil {
			return
		}

		verb := strings.ToUpper(strings.Fields(line)[0])

		switch verb {
		case "EHLO", "HELO":
			// 多行响应：除最后一行外都要带 `-`。
			_, _ = reader.W.WriteString("250-fake.local\r\n")
			if tlsConfig != nil {
				_, _ = reader.W.WriteString("250-STARTTLS\r\n")
			}
			_, _ = reader.W.WriteString("250 AUTH PLAIN\r\n")
			if err := reader.W.Flush(); err != nil {
				return
			}

		case "STARTTLS":
			if tlsConfig == nil {
				_ = reader.PrintfLine("502 not implemented")

				continue
			}

			_ = reader.PrintfLine("220 ready to start TLS")

			secure := tls.Server(conn, tlsConfig)
			if err := secure.Handshake(); err != nil {
				return
			}
			conn = secure
			reader = textproto.NewConn(secure)

		case "AUTH":
			fields := strings.Fields(line)
			if len(fields) < 3 {
				_ = reader.PrintfLine("535 malformed")

				continue
			}

			raw, err := base64.StdEncoding.DecodeString(fields[2])
			if err != nil {
				_ = reader.PrintfLine("535 bad base64")

				continue
			}

			// PLAIN 的三段是 \x00user\x00pass
			pieces := strings.Split(string(raw), "\x00")
			if len(pieces) == 3 {
				box.recordAuth(pieces[1], pieces[2])
			}

			_ = reader.PrintfLine("235 authenticated")

		case "MAIL":
			box.recordMailFrom(afterColon(line))
			_ = reader.PrintfLine("250 ok")

		case "RCPT":
			box.recordRcpt(afterColon(line))
			_ = reader.PrintfLine("250 ok")

		case "DATA":
			_ = reader.PrintfLine("354 end with <CRLF>.<CRLF>")

			body, err := readRawMessage(reader.R)
			if err != nil {
				return
			}

			box.recordData(body)
			_ = reader.PrintfLine("250 queued")

		case "QUIT":
			_ = reader.PrintfLine("221 bye")

			return

		default:
			_ = reader.PrintfLine("250 ok")
		}
	}
}

// readRawMessage 把 DATA 阶段的字节**原样**读下来。
//
// ===========================================================================
// 为什么不能用 textproto 的 ReadDotBytes
// ===========================================================================
// 那个辅助函数会顺手做两件事：去掉 dot-stuffing 的额外点，
// 以及把 CRLF 归一成 LF。而本文件要断言的恰恰是
// **"线路上到底是不是 CRLF"** —— 用会把 CRLF 吃掉的方法去测它，
// 等于永远得到"通过"（第一版就是这样，测试绿着而报文其实是坏的）。
//
// 所以这里自己读到 `\r\n.\r\n` 为止，一个字节都不改。
func readRawMessage(reader *bufio.Reader) (string, error) {
	var builder strings.Builder

	for {
		line, err := reader.ReadString('\n')
		if err != nil && line == "" {
			return builder.String(), err
		}

		if line == ".\r\n" {
			// 终止行本身不属于正文。
			return builder.String(), nil
		}

		// dot-stuffing：以点开头的行在线路上多一个点，读回来要去掉。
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
	// `MAIL FROM:<a@b>` → `a@b`。两端的尖括号都要去，
	// 只去一个是第一版留下的 bug（断言里会看到 `"<a@b"`）。
	value = strings.TrimPrefix(value, "<")
	value = strings.TrimSuffix(value, ">")

	return strings.TrimSpace(value)
}

func testConfig(address string, security Security) Config {
	host, port, _ := net.SplitHostPort(address)

	var number int
	for _, digit := range port {
		number = number*10 + int(digit-'0')
	}

	return Config{
		Host:        host,
		Port:        number,
		Username:    "sender@example.com",
		Password:    "auth-code",
		FromAddress: "sender@example.com",
		FromName:    "测试站点",
		Security:    security,
		Timeout:     5 * time.Second,
	}
}

func sampleMessage() Message {
	return Message{
		To:      []string{"user@example.com"},
		Subject: "【测试站点】登录验证码：123456",
		Text:    "你的验证码是 123456",
		HTML:    "<p>你的验证码是 <b>123456</b></p>",
	}
}

// TestSendToFakeServer 走完一整轮 SMTP 会话（明文）。
func TestSendToFakeServer(t *testing.T) {
	address, box := startFakeSMTP(t, nil)

	if err := Send(testConfig(address, SecurityPlain), sampleMessage()); err != nil {
		t.Fatalf("发信失败：%v", err)
	}

	if box.mailFrom != "sender@example.com" {
		t.Errorf("信封发件人应为 sender@example.com，实际 %q", box.mailFrom)
	}
	if len(box.rcpts) != 1 || box.rcpts[0] != "user@example.com" {
		t.Errorf("收件人不对：%v", box.rcpts)
	}
	if box.authUser != "sender@example.com" || box.authPass != "auth-code" {
		t.Errorf("认证凭据不对：%q / %q", box.authUser, box.authPass)
	}
}

// TestSentMessageIsWellFormed 检查假服务器收到的**原始字节**。
//
// 这是本文件里最重要的一条：下面每一个断言都对应一个"Go 不报错、
// 但对面会判畸形"的坑。
func TestSentMessageIsWellFormed(t *testing.T) {
	address, box := startFakeSMTP(t, nil)

	if err := Send(testConfig(address, SecurityPlain), sampleMessage()); err != nil {
		t.Fatalf("发信失败：%v", err)
	}

	raw := box.message()
	if raw == "" {
		t.Fatal("假服务器没有收到任何正文")
	}

	// ---- 1. 不能有裸 \n（SMTP 的行尾必须是 CRLF）----
	for index := 0; index < len(raw); index++ {
		if raw[index] == '\n' && (index == 0 || raw[index-1] != '\r') {
			t.Fatalf("第 %d 字节出现裸 \\n：%q", index, excerpt(raw, index))
		}
	}

	// ---- 2. 头部与第一个分隔行之间要有空行 ----
	headerEnd := strings.Index(raw, "\r\n\r\n")
	if headerEnd < 0 {
		t.Fatal("头部与正文之间没有空行 —— 收件方会把第一个分隔行当成头部")
	}

	// ---- 3. 主题要能按 RFC 2047 还原成中文 ----
	subjectHeader := headerValue(raw, "Subject")
	decoded, err := new(mime.WordDecoder).DecodeHeader(subjectHeader)
	if err != nil {
		t.Fatalf("主题解码失败：%v", err)
	}
	if decoded != "【测试站点】登录验证码：123456" {
		t.Errorf("主题解码后不对：%q", decoded)
	}

	// ---- 4. 显示名也要能还原 ----
	fromHeader := headerValue(raw, "From")
	if !strings.Contains(fromHeader, "sender@example.com") {
		t.Errorf("From 头里没有发件地址：%q", fromHeader)
	}

	// ---- 5. 两段正文（纯文本 + HTML）都要在，且能被解析出来 ----
	body := raw[headerEnd+4:]

	mediaType, params, err := mime.ParseMediaType(headerValue(raw, "Content-Type"))
	if err != nil {
		t.Fatalf("Content-Type 解析失败：%v", err)
	}
	if mediaType != "multipart/alternative" {
		t.Fatalf("Content-Type 应为 multipart/alternative，实际 %q", mediaType)
	}

	parser := multipart.NewReader(strings.NewReader(body), params["boundary"])

	parts := map[string]string{}
	for {
		part, err := parser.NextPart()
		if err != nil {
			break
		}

		payload, err := readAllPart(part)
		if err != nil {
			t.Fatalf("读取分段失败：%v", err)
		}

		parts[part.Header.Get("Content-Type")] = payload
	}

	if got := parts["text/plain; charset=UTF-8"]; got != "你的验证码是 123456" {
		t.Errorf("纯文本段不对：%q（分段有 %v）", got, keysOf(parts))
	}
	if got := parts["text/html; charset=UTF-8"]; got != "<p>你的验证码是 <b>123456</b></p>" {
		t.Errorf("HTML 段不对：%q", got)
	}
}

// TestSendStartTLS 覆盖 STARTTLS 路径（587 那种）。
func TestSendStartTLS(t *testing.T) {
	certificate, roots := selfSignedCert(t)
	address, box := startFakeSMTP(t, &tls.Config{Certificates: []tls.Certificate{certificate}})

	cfg := testConfig(address, SecuritySTARTTLS)
	cfg.Host = "127.0.0.1"
	// 自签证书必须显式信任，否则 tls 会以"证书签发者未知"拒绝 ——
	// 那正是我们想要的默认行为（不允许跳过校验），所以这里给出信任根。
	cfg.RootCAs = roots

	if err := Send(cfg, sampleMessage()); err != nil {
		t.Fatalf("STARTTLS 发信失败：%v", err)
	}

	if box.message() == "" {
		t.Error("STARTTLS 之后没有收到正文")
	}
}

// TestTLSVerificationIsNotSkipped 是本功能的第二条安全不变式：
// 证书校验**不能**被跳过。用一张不受信任的证书时，发信必须失败。
func TestTLSVerificationIsNotSkipped(t *testing.T) {
	certificate, _ := selfSignedCert(t)
	address, box := startFakeSMTP(t, &tls.Config{Certificates: []tls.Certificate{certificate}})

	cfg := testConfig(address, SecuritySTARTTLS)
	cfg.Host = "127.0.0.1"

	err := Send(cfg, sampleMessage())
	if err == nil {
		t.Fatal("证书不受信任时应当报错，而不是照发")
	}
	if !strings.Contains(err.Error(), "certificate") {
		t.Errorf("错误信息应当提到证书，实际：%v", err)
	}
	if box.message() != "" {
		t.Error("证书校验失败之后仍然发出了正文（授权码已经泄露给中间人）")
	}
}

// TestStartTLSRefusedWhenUnsupported 是本功能的一条**安全不变式**：
// 服务器不支持 STARTTLS 时必须报错，绝不能静默退回明文 ——
// 否则站长以为自己开了加密，而授权码正明文过网。
func TestStartTLSRefusedWhenUnsupported(t *testing.T) {
	address, box := startFakeSMTP(t, nil)

	cfg := testConfig(address, SecuritySTARTTLS)
	cfg.Host = "127.0.0.1"

	err := Send(cfg, sampleMessage())
	if err == nil {
		t.Fatal("服务器不支持 STARTTLS 时应当报错")
	}
	if !strings.Contains(err.Error(), "STARTTLS") {
		t.Errorf("错误信息里应当提到 STARTTLS，实际：%v", err)
	}
	if box.message() != "" {
		t.Error("被拒绝之后仍然发出了正文")
	}
}

// TestValidateReportsWhatIsMissing 设置页要靠这些文案告诉站长少填了什么。
func TestValidateReportsWhatIsMissing(t *testing.T) {
	base := Config{
		Host: "smtp.163.com", Port: 465, Username: "a@163.com",
		Password: "code", FromAddress: "a@163.com", Security: SecuritySSL,
	}

	if err := Validate(base); err != nil {
		t.Fatalf("完整配置不该报错：%v", err)
	}

	cases := map[string]func(Config) Config{
		"没填服务器": func(c Config) Config { c.Host = ""; return c },
		"端口越界":  func(c Config) Config { c.Port = 0; return c },
		"没填账号":  func(c Config) Config { c.Username = ""; return c },
		"没填授权码": func(c Config) Config { c.Password = "  "; return c },
		"加密方式错": func(c Config) Config { c.Security = "tls"; return c },
	}

	for name, mutate := range cases {
		if err := Validate(mutate(base)); err == nil {
			t.Errorf("%s：应当报错", name)
		}
	}
}

// TestSendRejectsEmptyRecipients：没有收件人时不该连服务器都不连。
func TestSendRejectsEmptyRecipients(t *testing.T) {
	err := Send(Config{
		Host: "127.0.0.1", Port: 1, Username: "a@b.c", Password: "x",
		FromAddress: "a@b.c", Security: SecurityPlain,
	}, Message{Subject: "x", Text: "y"})

	if err == nil {
		t.Fatal("空收件人应当报错")
	}
}

// TestConnectionFailureMentionsAddress 排障要靠地址。
func TestConnectionFailureMentionsAddress(t *testing.T) {
	// 关掉的端口：先听再关，保证这个端口上确实没人。
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("监听失败：%v", err)
	}

	address := listener.Addr().String()
	_ = listener.Close()

	cfg := testConfig(address, SecuritySSL)
	cfg.Timeout = time.Second

	err = Send(cfg, sampleMessage())
	if err == nil {
		t.Fatal("连不上时应当报错")
	}
	if !strings.Contains(err.Error(), cfg.Host) {
		t.Errorf("错误信息里应当包含服务器地址，实际：%v", err)
	}
}

/* -------------------------------------------------------------------- 辅助 */

func headerValue(raw, key string) string {
	for _, line := range strings.Split(raw, "\r\n") {
		if line == "" {
			break
		}

		name, value, found := strings.Cut(line, ":")
		if found && strings.EqualFold(strings.TrimSpace(name), key) {
			return strings.TrimSpace(value)
		}
	}

	return ""
}

// readAllPart 读出一个分段并**解开 Content-Transfer-Encoding**。
//
// 不解码的话断言里看到的是 base64 乱码，而"乱码不等于原文"这件事
// 完全可能是编码正确导致的 —— 那样测试会以"内容不对"为名
// 掩盖真正的编码问题（第一版就是这样）。
func readAllPart(part *multipart.Part) (string, error) {
	payload, err := io.ReadAll(base64.NewDecoder(base64.StdEncoding, part))
	if err != nil {
		return "", err
	}

	return string(payload), nil
}

func keysOf(values map[string]string) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}

	return keys
}

func excerpt(raw string, index int) string {
	from := index - 20
	if from < 0 {
		from = 0
	}

	to := index + 20
	if to > len(raw) {
		to = len(raw)
	}

	return raw[from:to]
}

// selfSignedCert 生成一张自签证书给假的 TLS 服务器用，
// 同时返回一个"信任这张证书"的证书池（给客户端用）。
func selfSignedCert(t *testing.T) (tls.Certificate, *x509.CertPool) {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("生成密钥失败：%v", err)
	}

	template := x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}

	der, err := x509.CreateCertificate(rand.Reader, &template, &template, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("签发证书失败：%v", err)
	}

	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("解析证书失败：%v", err)
	}

	roots := x509.NewCertPool()
	roots.AddCert(leaf)

	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, roots
}
