// Package upstream 负责从上游机场拉取订阅内容。
//
// ===========================================================================
// 这个包存在的最大理由是**防 SSRF**，不是"发个 HTTP 请求"
// ===========================================================================
// 上游地址是站长填进后台的。听起来可信，但：
//   - 站长可能被钓鱼，填进一个指向内网的地址
//   - 面板的"测试上游连通性"功能如果只做基础校验，就是一个现成的内网探测器
//   - 这台机器上有 MySQL、Redis、宝塔面板，`http://127.0.0.1:8888/` 之类的
//     请求一旦被发出去，响应内容会被当成"订阅"存下来并可能回显给用户
//
// 所以：**只允许 http/https，且必须解析到公网地址**。
//
// ===========================================================================
// 与现有 PHP 实现的一处**有意加强**
// ===========================================================================
// PHP 的做法是：解析域名 → 逐个判断 IP → 然后交给 curl 去连。
// 这中间有一个 TOCTOU 窗口：域名可以第一次解析返回公网 IP（通过检查），
// 第二次解析返回 127.0.0.1（实际被连接）—— 也就是 DNS rebinding。
//
// Go 这边把校验放进 `DialContext`：**连哪个 IP 就校验哪个 IP**，
// 不存在"检查的地址"与"连接的地址"不一致的可能。这是严格更强的保证，
// 而且实现起来比 PHP 更短，因为 netip 已经把私网/回环/链路本地都判好了。
package upstream

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	// MaxResponseBytes 是订阅内容的大小上限（5 MB）。
	//
	// 上游返回一个几十 GB 的响应就能把面板的内存打满 ——
	// 而"上游"是外部输入，不能假设它有分寸。
	MaxResponseBytes = 5 * 1024 * 1024

	// UsageByteLimit 是读取流量信息头时的读取上限。
	// `subscription-userinfo` 在响应头里，不需要读正文，读一点点就够。
	UsageByteLimit = 16 * 1024

	// requestTimeout 是单次上游请求的总超时。
	requestTimeout = 30 * time.Second

	// maxRedirects 是允许的最大跳转次数。
	maxRedirects = 5
)

var (
	// ErrBlockedAddress 表示目标地址不是公网地址。
	ErrBlockedAddress = errors.New("上游地址指向了非公网地址")
	// ErrBadScheme 表示协议不是 http/https。
	ErrBadScheme = errors.New("上游地址只支持 http 和 https")
	// ErrTooLarge 表示响应体超过上限。
	ErrTooLarge = errors.New("上游响应过大")
)

// extraBlockedV4 是"不是私有地址、但同样不该被访问"的网段。
//
// netip 的 IsPrivate 只覆盖 RFC 1918（10/8、172.16/12、192.168/16）。
// 下面这些不在其中，却都能被用来探测内网或把面板当成跳板：
var extraBlockedV4 = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),       // "本网络"
	netip.MustParsePrefix("100.64.0.0/10"),   // 运营商级 NAT（云厂商内网常用）
	netip.MustParsePrefix("192.0.0.0/24"),    // IETF 协议分配
	netip.MustParsePrefix("192.0.2.0/24"),    // 文档
	netip.MustParsePrefix("198.18.0.0/15"),   // 基准测试
	netip.MustParsePrefix("198.51.100.0/24"), // 文档
	netip.MustParsePrefix("203.0.113.0/24"),  // 文档
	netip.MustParsePrefix("224.0.0.0/4"),     // 多播
	netip.MustParsePrefix("240.0.0.0/4"),     // 保留
}

// Client 是带 SSRF 防护的上游客户端。
type Client struct {
	http *http.Client
	// allowPrivate 仅供测试使用（上游桩跑在 127.0.0.1 上）。
	// 生产环境必须为 false —— 由配置决定，且启动时会打日志说明。
	allowPrivate bool
}

// Options 是构造参数。
type Options struct {
	// AllowPrivateAddresses 允许连接私网地址。**只应该由测试开启。**
	AllowPrivateAddresses bool
}

// New 构造一个客户端。
func New(options Options) *Client {
	client := &Client{allowPrivate: options.AllowPrivateAddresses}

	dialer := &net.Dialer{
		Timeout:   10 * time.Second,
		KeepAlive: 30 * time.Second,
	}

	transport := &http.Transport{
		// 校验放在拨号阶段：连哪个 IP 就校验哪个 IP。
		// 这样即使 DNS 在"检查"与"连接"之间换了答案，也拦得住。
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(address)
			if err != nil {
				return nil, fmt.Errorf("上游地址格式不正确：%w", err)
			}

			// 先把域名解析成具体 IP，逐个校验后再连。
			addresses, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
			if err != nil {
				return nil, fmt.Errorf("无法解析上游域名：%w", err)
			}
			if len(addresses) == 0 {
				return nil, errors.New("上游域名没有解析到任何地址")
			}

			for _, candidate := range addresses {
				if err := client.assertPublicAddress(candidate); err != nil {
					return nil, err
				}
			}

			// 全部地址都通过了才连。用第一个即可 —— 都校验过。
			return dialer.DialContext(ctx, network, net.JoinHostPort(addresses[0].String(), port))
		},
		// 不使用环境里的代理设置：代理会让实际的连接目标脱离我们的校验范围
		// （请求发往代理，由代理去连内网）。这是 SSRF 防护里常见的疏漏。
		Proxy: nil,
		// 重定向由我们手动处理，每一步都要重新校验目标地址
		// （默认的自动跟随会绕过校验）。
		DisableKeepAlives: false,
	}

	client.http = &http.Client{
		Transport: transport,
		Timeout:   requestTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			// 返回 ErrUseLastResponse 会让 client.Do 不跟随跳转、
			// 把 3xx 响应原样返回，由调用方决定是否手动跟随。
			return http.ErrUseLastResponse
		},
	}

	return client
}

// Result 是一次上游拉取的结果。
type Result struct {
	Body []byte
	// Header 是响应头，用于解析 subscription-userinfo。
	Header http.Header
	// FinalURL 是跟随跳转后实际请求的地址。
	FinalURL string
	// Truncated 表示响应被大小上限截断了。
	//
	// 这个标记必须留着：截断的订阅 YAML 是**半份配置**，
	// 交给 YAML 解析会得到"合法但不完整"的结果 —— 用户会莫名其妙少一批节点，
	// 而没有任何错误。调用方看到 Truncated 应当直接判为失败。
	Truncated bool
}

// Fetch 拉取订阅内容。
func (c *Client) Fetch(ctx context.Context, rawURL, userAgent string) (*Result, error) {
	return c.request(ctx, rawURL, userAgent, MaxResponseBytes)
}

// FetchUsage 只读响应头，用于取流量信息。
//
// 上游把 `subscription-userinfo` 放在响应头里，正文可能有几十 MB ——
// 为了几个数字把整份订阅拉下来是浪费，而且会拖慢每次取配置。
func (c *Client) FetchUsage(ctx context.Context, rawURL, userAgent string) (*Result, error) {
	return c.request(ctx, rawURL, userAgent, UsageByteLimit)
}

func (c *Client) request(ctx context.Context, rawURL, userAgent string, limit int64) (*Result, error) {
	current := strings.TrimSpace(rawURL)
	if current == "" {
		return nil, errors.New("上游地址为空")
	}

	if userAgent == "" {
		userAgent = "clash-verge/v1.0.0"
	}

	for hop := 0; hop <= maxRedirects; hop++ {
		parsed, err := c.validateURL(current)
		if err != nil {
			return nil, err
		}

		request, err := http.NewRequestWithContext(ctx, http.MethodGet, parsed.String(), nil)
		if err != nil {
			return nil, fmt.Errorf("无法构造上游请求：%w", err)
		}
		request.Header.Set("User-Agent", userAgent)
		request.Header.Set("Accept", "*/*")

		response, err := c.http.Do(request)
		if err != nil {
			return nil, fmt.Errorf("无法连接上游：%w", err)
		}

		// 跳转要手动跟：每一步都重新走一遍地址校验。
		// 上游完全可以返回一个 302 指向 127.0.0.1 —— 自动跟随就等于把
		// "只允许公网"这条规则作废了。
		if response.StatusCode >= 300 && response.StatusCode < 400 {
			location := response.Header.Get("Location")
			response.Body.Close()

			if location == "" {
				return nil, fmt.Errorf("上游返回了 %d 但没有 Location 头", response.StatusCode)
			}

			next, err := resolveRedirect(parsed, location)
			if err != nil {
				return nil, err
			}
			current = next

			continue
		}

		if response.StatusCode != http.StatusOK {
			response.Body.Close()

			return nil, &HTTPStatusError{StatusCode: response.StatusCode}
		}

		// 多读一个字节：读满 limit+1 就说明被截断了。
		body, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
		response.Body.Close()
		if err != nil {
			return nil, fmt.Errorf("读取上游响应失败：%w", err)
		}

		result := &Result{
			Header:   response.Header,
			FinalURL: current,
		}

		if int64(len(body)) > limit {
			result.Body = body[:limit]
			result.Truncated = true

			return result, nil
		}

		result.Body = body

		return result, nil
	}

	return nil, fmt.Errorf("上游跳转次数超过 %d 次", maxRedirects)
}

// HTTPStatusError 带上游返回的状态码，便于上层区分"上游 404"与"连不上"。
type HTTPStatusError struct {
	StatusCode int
}

func (e *HTTPStatusError) Error() string {
	return fmt.Sprintf("上游返回了 HTTP %d", e.StatusCode)
}

func (c *Client) validateURL(raw string) (*url.URL, error) {
	parsed, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("上游地址不是合法 URL：%w", err)
	}

	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "http" && scheme != "https" {
		return nil, fmt.Errorf("%w（当前：%s）", ErrBadScheme, scheme)
	}

	host := parsed.Hostname()
	if host == "" {
		return nil, errors.New("上游地址缺少主机名")
	}

	// 主机名直接是 IP 时提前拦掉。
	// 域名的情况交给 DialContext —— 那里能拿到**实际要连的** IP。
	if address, err := netip.ParseAddr(host); err == nil {
		if err := c.assertPublicAddress(address); err != nil {
			return nil, err
		}
	}

	return parsed, nil
}

// assertPublicAddress 判断一个地址是否允许连接。
func (c *Client) assertPublicAddress(address netip.Addr) error {
	if c.allowPrivate {
		return nil
	}

	// IPv4 映射地址（::ffff:127.0.0.1）要还原成 IPv4 再判断，
	// 否则 Is4() 为假，会走到 IPv6 的分支而漏掉私有段。
	address = address.Unmap()

	if !address.IsValid() {
		return fmt.Errorf("%w：地址无效", ErrBlockedAddress)
	}

	if isBlocked(address) {
		return fmt.Errorf("%w（%s）", ErrBlockedAddress, address)
	}

	return nil
}

// isBlocked 集中判断一个地址是否属于"不该被访问"的范围。
//
// 分成三层，因为来源不同、更新时机也不同：
//  1. netip 内置的判断（回环、私网、链路本地、多播、未指定）
//  2. IPv6 里 netip 没覆盖的：唯一本地 fc00::/7、文档 2001:db8::/32、NAT64
//  3. IPv4 里 netip 没覆盖的：见 extraBlockedV4
//
// 分三层写而不是一个大函数，是为了让"漏了哪一类"这件事在 review 时看得见。
func isBlocked(address netip.Addr) bool {
	// ---- 第 1 层：标准库已经判好的 ----
	if address.IsLoopback() || address.IsPrivate() || address.IsUnspecified() ||
		address.IsLinkLocalUnicast() || address.IsLinkLocalMulticast() ||
		address.IsInterfaceLocalMulticast() || address.IsMulticast() {
		return true
	}

	// ---- 第 2 层：IPv6 的补充 ----
	if address.Is6() {
		for _, prefix := range blockedV6 {
			if prefix.Contains(address) {
				return true
			}
		}

		return false
	}

	// ---- 第 3 层：IPv4 的补充 ----
	for _, prefix := range extraBlockedV4 {
		if prefix.Contains(address) {
			return true
		}
	}

	return false
}

var blockedV6 = []netip.Prefix{
	netip.MustParsePrefix("fc00::/7"),       // 唯一本地地址（netip 的 IsPrivate 只判 fe80）
	netip.MustParsePrefix("2001:db8::/32"),  // 文档
	netip.MustParsePrefix("64:ff9b::/96"),   // NAT64（能用来穿到 IPv4 内网）
	netip.MustParsePrefix("64:ff9b:1::/48"), // 本地 NAT64
	netip.MustParsePrefix("2001::/32"),      // Teredo（隧道，可伪造来源）
	netip.MustParsePrefix("2002::/16"),      // 6to4
	netip.MustParsePrefix("100::/64"),       // 丢弃前缀
}

// resolveRedirect 把 Location 解析成绝对地址。
func resolveRedirect(base *url.URL, location string) (string, error) {
	location = strings.TrimSpace(location)
	if location == "" {
		return "", errors.New("上游返回了空的 Location")
	}

	parsed, err := url.Parse(location)
	if err != nil {
		return "", fmt.Errorf("上游返回了非法的跳转地址：%w", err)
	}

	return base.ResolveReference(parsed).String(), nil
}

// ParseUserInfo 解析上游的 `subscription-userinfo` 响应头。
//
// 格式形如：
//
//	upload=1234; download=5678; total=107374182400; expire=1790000000
//
// 解析要点（都是实测踩过的）：
//   - 字段顺序不固定，缺失字段是常态
//   - 有的机场用 `expire`，有的用 `expire_at`；值的单位可能是秒也可能是毫秒
//   - 值可能带引号
//   - 数字可能是浮点（`total=1.073741824E+11`）
//
// 返回的 map 里只包含成功解析出的字段。**不要**把解析失败当错误 ——
// 拿不到流量信息应当降级成"待统计"，而不是让用户取不到配置。
func ParseUserInfo(header string) map[string]int64 {
	result := map[string]int64{}

	for _, part := range strings.Split(header, ";") {
		key, value, found := strings.Cut(part, "=")
		if !found {
			continue
		}

		key = strings.ToLower(strings.TrimSpace(key))
		value = strings.Trim(strings.TrimSpace(value), `"'`)

		switch key {
		case "upload", "download", "total", "expire", "expire_at", "expireat":
		default:
			continue
		}

		// 浮点写法：`1.073741824E+11`
		if number, err := strconv.ParseFloat(value, 64); err == nil {
			result[key] = int64(number)

			continue
		}
	}

	// 统一 expire 的键名：**只保留规范键**，把别名删掉。
	//
	// 保留别名会让返回的 map 键集不确定（同一份语义可能是 expire 或 expire_at），
	// 调用方就得写 `if v, ok := m["expire"]; !ok { v = m["expire_at"] }` 这种代码，
	// 而漏写一处就是一个静默的"到期时间没读到"。
	// 规范化的代价只是丢掉一个冗余键，收益是键集可预测。
	if _, ok := result["expire"]; !ok {
		for _, alias := range []string{"expire_at", "expireat"} {
			if value, ok := result[alias]; ok {
				result["expire"] = value

				break
			}
		}
	}
	delete(result, "expire_at")
	delete(result, "expireat")

	// 毫秒时间戳转成秒。13 位的值一定是毫秒 ——
	// 10 位秒级时间戳要到公元 2286 年才会变成 13 位。
	if expire, ok := result["expire"]; ok && expire > 1e11 {
		result["expire"] = expire / 1000
	}

	return result
}
