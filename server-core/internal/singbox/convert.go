// Package singbox 把 Clash/mihomo 配置转成 sing-box 配置。
//
// ===========================================================================
// 为什么需要转换，而不是让安卓端直接用 Clash 配置
// ===========================================================================
// 安卓端的内核是 sing-box（通过 libbox 以库方式嵌入 VpnService），
// 它**不认 Clash 的配置格式**：出站类型名、字段名、路由规则写法全都不一样。
// Windows 端用 mihomo，所以能直接吃 Clash 配置。
//
// ===========================================================================
// 这个转换器最怕的不是"转错"，而是"转出一份能通过 check 但起不来的配置"
// ===========================================================================
// sing-box 有一批约束**只在真正启动服务时校验**，`sing-box check` 查不出来：
//
//   - `dns.servers[].detour` 必须指向**真实存在的出站 tag**
//     → 写错了报 `start dns/https[dns-proxy]: outbound detour not found: 节点选择`
//   - urltest 的 `idle_timeout` 必须 >= `interval`
//     → 写错了报 `interval must be less or equal than idle_timeout`
//   - 组或规则引用的 tag 必须存在
//     → 写错了报 `dependency[X] not found for outbound[Y]`
//
// 这三条全部是"照着上游配置写就会踩"的：上游的组名叫什么都有可能、
// `interval` 经常是 86400（而 sing-box 的 idle_timeout 默认只有 30 分钟）。
//
// 所以本包里的每一处"不能硬编码"都注明了它是哪次真机失败换来的。
package singbox

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/cupzz/cncp-server/internal/clashcfg"
)

// 转换时用到的常量。
const (
	// tunInTag 是唯一入站的 tag。规则里的 sniff/resolve 动作要引用它。
	tunInTag = "tun-in"

	// defaultUTLSFingerprint 是 REALITY 节点缺 client-fingerprint 时的兜底值。
	defaultUTLSFingerprint = "chrome"

	// defaultURLTestURL 是 urltest 组的默认测速地址。
	defaultURLTestURL = "http://www.gstatic.com/generate_204"

	// defaultURLTestInterval 是 urltest 组的默认测速间隔（秒）。
	defaultURLTestInterval = 300

	// autoSelectorTag 是上游没给任何可用分组时自动创建的 selector 的名字。
	autoSelectorTag = "节点选择"

	// dnsCnTag 既是国内 DNS 的 tag，也是 route.default_domain_resolver 的目标。
	//
	// ⚠️ 不能让 default_domain_resolver 指向 fakeip：fakeip 不是真正的解析器，
	// 用它去解析节点服务器的域名会拿到一个合成地址，节点直接连不上。
	dnsCnTag = "dns-cn"
)

// infoNodeMarkers 是信息伪节点名字里的特征串。
//
// 面板会把"剩余流量 / 套餐到期"做成**节点名**下发（客户端界面靠它显示信息）。
// 它们在 sing-box 里没有对应物，转换时必须跳过 —— 但**组里的引用也要一起清掉**，
// 否则报 `dependency[剩余流量：189.95 GB] not found for outbound[订阅信息]`。
var infoNodeMarkers = []string{
	"剩余流量：", "已用流量：", "套餐到期：", "流量信息：", "距离下次重置剩余：",
}

// unsupportedRuleTypes 是 sing-box 没有对应概念的 Clash 规则类型。
//
// 这些规则会被丢弃，由 route.final 兜底。丢弃会记进 warnings ——
// 静默丢弃规则意味着"某个网站不走代理了"，而用户根本不会想到是服务端换了实现。
var unsupportedRuleTypes = map[string]bool{
	"GEOIP": true, "GEOSITE": true, "SRC-GEOIP": true,
	"SRC-GEOSITE": true, "GEOSITE-URL": true,
}

// Result 是转换结果。
type Result struct {
	// Config 是 sing-box 配置的 JSON 文本。
	Config string
	// NodeCount 是**真实节点**数（不含信息伪节点）。
	NodeCount int
	// Warnings 记录被丢弃或调整过的内容，由调用方记日志。
	//
	// 注意它**不进配置**：sing-box 用严格模式解析，遇到未知顶层字段直接
	// `json: unknown field "..."` 拒绝启动。加一个 `_warnings` 字段
	// 会让整份配置在生产环境彻底不可用。
	Warnings []string
}

// Convert 把 Clash 配置转成 sing-box 配置。
func Convert(body string) (*Result, error) {
	yaml, err := clashcfg.ParseToValue(body)
	if err != nil {
		return nil, err
	}

	proxies := listOf(yaml["proxies"])
	if len(proxies) == 0 {
		return nil, errors.New("配置里没有可用节点。")
	}

	converter := &converter{}
	outbounds, nodeTags, err := converter.convertNodes(proxies)
	if err != nil {
		return nil, err
	}
	if len(nodeTags) == 0 {
		return nil, errors.New("过滤掉信息节点后没有剩余可用节点。")
	}

	groups := converter.buildGroups(yaml, nodeTags)
	groupTags := make([]string, 0, len(groups))
	for _, group := range groups {
		groupTags = append(groupTags, clashcfg.AsString(group["tag"]))
	}

	route := converter.buildRoute(yaml, groupTags, nodeTags)
	dns := buildDNS(groups, nodeTags)

	// direct / block 必须**显式定义**。
	// sing-box 不像 mihomo 那样内置这两个出站：规则里写了 `outbound: "direct"`
	// 而 outbounds 里没有对应 tag，内核启动即失败。
	allOutbounds := []any{
		map[string]any{"type": "direct", "tag": "direct"},
		map[string]any{"type": "block", "tag": "block"},
	}
	for _, outbound := range outbounds {
		allOutbounds = append(allOutbounds, outbound)
	}
	for _, group := range groups {
		allOutbounds = append(allOutbounds, group)
	}

	config := map[string]any{
		// 日志级别必须是 sing-box 认识的取值。
		//
		// ⚠️ 不要写 "silent" 或 "none" —— 那是 mihomo 的取值，
		// sing-box 只接受 trace/debug/info/warn/error/fatal/panic，
		// 写错直接 `unknown log level` 启动失败（实测被 sing-box check 抓到）。
		//
		// 压到 error 是刻意的：日志可能包含节点地址，不该落到用户设备上。
		"log": map[string]any{"level": "error", "timestamp": false},
		"dns": dns,
		"inbounds": []any{
			map[string]any{
				"type": "tun",
				"tag":  tunInTag,
				// 这几个值必须与安卓端 VpnService.Builder 里设置的一致，
				// 不一致会让内核按错误的网关/DNS 处理流量。
				"address":      []any{"172.19.0.1/30"},
				"mtu":          1500,
				"auto_route":   false, // 路由由 VpnService 设置（Android 的规矩）
				"strict_route": false,
				"stack":        "gvisor",
				// ⚠️ 这里**不写** sniff / sniff_override_destination。
				// 那些 inbound 字段在 sing-box 1.11.0 弃用、1.13.0 已移除，
				// 写了会 `legacy inbound fields ... removed` 启动失败。
				// 现在由 route.rules 里的 sniff / resolve 动作表达。
			},
		},
		"outbounds": allOutbounds,
		"route":     route,
	}

	encoded, err := json.MarshalIndent(config, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("生成 sing-box 配置失败：%w", err)
	}

	return &Result{
		Config:    string(encoded),
		NodeCount: len(nodeTags),
		Warnings:  converter.warnings,
	}, nil
}

// converter 保存转换过程中的警告。
type converter struct {
	warnings []string
}

func (c *converter) warn(format string, args ...any) {
	c.warnings = append(c.warnings, fmt.Sprintf(format, args...))
}

/* ------------------------------------------------------------------ 节点转换 */

func (c *converter) convertNodes(proxies []any) ([]any, []string, error) {
	outbounds := make([]any, 0, len(proxies))
	tags := make([]string, 0, len(proxies))
	seen := map[string]bool{}

	for index, raw := range proxies {
		proxy := clashcfg.AsMap(raw)
		if proxy == nil {
			return nil, nil, fmt.Errorf("第 %d 个节点不是映射结构。", index+1)
		}

		name := clashcfg.AsString(proxy["name"])
		if name == "" {
			return nil, nil, fmt.Errorf("第 %d 个节点缺少 name 字段。", index+1)
		}

		if isInfoNode(proxy) {
			continue
		}

		// Clash 允许重名，sing-box 的 outbound tag 必须唯一。
		// 这里**明确报错而不是自动改名**：自动改名会让用户在下拉框里
		// 看到两个几乎一样的名字，而规则里引用的是哪一个完全看不出来。
		if seen[name] {
			return nil, nil, fmt.Errorf("节点名重复：「%s」，sing-box 要求 tag 唯一。", name)
		}

		outbound, err := c.convertProxy(proxy)
		if err != nil {
			return nil, nil, err
		}
		outbound["tag"] = name

		outbounds = append(outbounds, outbound)
		tags = append(tags, name)
		seen[name] = true
	}

	return outbounds, tags, nil
}

func (c *converter) convertProxy(proxy map[string]any) (map[string]any, error) {
	nodeType := strings.ToLower(clashcfg.AsString(proxy["type"]))

	switch nodeType {
	case "vless":
		return c.convertVless(proxy)
	case "vmess":
		return c.convertVmess(proxy)
	case "trojan":
		return c.convertTrojan(proxy)
	case "ss", "shadowsocks":
		return c.convertShadowsocks(proxy)
	case "hysteria2", "hy2":
		return c.convertHysteria2(proxy)
	default:
		display := nodeType
		if display == "" {
			display = "(空)"
		}

		return nil, fmt.Errorf(
			"不支持的节点协议「%s」（节点：%s）。sing-box 转换器尚未覆盖该协议，"+
				"请在套餐的排除规则里去掉这类节点。",
			display, clashcfg.AsString(proxy["name"]))
	}
}

func (c *converter) convertVless(proxy map[string]any) (map[string]any, error) {
	outbound := map[string]any{
		"type":        "vless",
		"server":      nil,
		"server_port": nil,
		"uuid":        nil,
	}

	if err := fillRequired(outbound, proxy, "server", "server_port", "uuid"); err != nil {
		return nil, err
	}
	outbound["server_port"] = portOf(proxy)

	network := strings.ToLower(clashcfg.AsString(proxy["network"]))
	switch network {
	case "", "tcp":
		// 默认就是 tcp，不写出字段
	case "ws":
		outbound["transport"] = buildWebSocketTransport(proxy)
	case "grpc":
		serviceName := clashcfg.AsString(clashcfg.AsMap(proxy["ws-opts"])["path"])
		if serviceName == "" {
			serviceName = clashcfg.AsString(proxy["grpc-service-name"])
		}
		outbound["transport"] = map[string]any{
			"type":         "grpc",
			"service_name": serviceName,
		}
	default:
		return nil, fmt.Errorf("VLESS 的 network「%s」尚未支持（节点：%s）。",
			network, clashcfg.AsString(proxy["name"]))
	}

	if flow := clashcfg.AsString(proxy["flow"]); flow != "" {
		outbound["flow"] = flow
	}

	if tls := buildTLS(proxy); tls != nil {
		outbound["tls"] = tls
	}

	return outbound, nil
}

func (c *converter) convertVmess(proxy map[string]any) (map[string]any, error) {
	alterID := clashcfg.AsInt(proxy["alterId"], 0)
	if alterID == 0 {
		alterID = clashcfg.AsInt(proxy["alter-id"], 0)
	}

	outbound := map[string]any{
		"type":        "vmess",
		"server":      nil,
		"server_port": nil,
		"uuid":        nil,
		"alter_id":    alterID,
	}

	if err := fillRequired(outbound, proxy, "server", "server_port", "uuid"); err != nil {
		return nil, err
	}
	outbound["server_port"] = portOf(proxy)

	// Clash 的 cipher 名与 sing-box 的 security 名有重叠但不完全一致。
	// 不认识的取值一律回落到 auto —— 报错会让整个订阅不可用，
	// 而 auto 在绝大多数情况下就是对的（上游写了个没见过的 cipher 多半是笔误）。
	cipher := strings.ToLower(clashcfg.AsString(proxy["cipher"]))
	switch cipher {
	case "none", "zero", "aes-128-gcm", "chacha20-poly1305":
		outbound["security"] = cipher
	default:
		outbound["security"] = "auto"
	}

	if strings.ToLower(clashcfg.AsString(proxy["network"])) == "ws" {
		outbound["transport"] = buildWebSocketTransport(proxy)
	}

	if tls := buildTLS(proxy); tls != nil {
		outbound["tls"] = tls
	}

	return outbound, nil
}

func (c *converter) convertTrojan(proxy map[string]any) (map[string]any, error) {
	outbound := map[string]any{
		"type":        "trojan",
		"server":      nil,
		"server_port": nil,
		"password":    nil,
	}

	if err := fillRequired(outbound, proxy, "server", "server_port", "password"); err != nil {
		return nil, err
	}
	outbound["server_port"] = portOf(proxy)

	if strings.ToLower(clashcfg.AsString(proxy["network"])) == "ws" {
		outbound["transport"] = buildWebSocketTransport(proxy)
	}

	// Trojan **本身就跑在 TLS 上**，sing-box 里 tls 块是必需的 ——
	// 即使上游没写 `tls: true`。
	tls := buildTLS(proxy)
	if tls == nil {
		tls = map[string]any{}
	}
	sni := clashcfg.AsString(proxy["sni"])
	if sni == "" {
		sni = clashcfg.AsString(proxy["servername"])
	}
	if sni != "" {
		if _, exists := tls["server_name"]; !exists {
			tls["server_name"] = sni
		}
	}
	tls["enabled"] = true
	outbound["tls"] = tls

	return outbound, nil
}

func (c *converter) convertShadowsocks(proxy map[string]any) (map[string]any, error) {
	outbound := map[string]any{
		"type":        "shadowsocks",
		"server":      nil,
		"server_port": nil,
		"method":      nil,
		"password":    nil,
	}

	// Clash 叫 cipher，sing-box 叫 method
	if err := fillRequired(outbound, proxy, "server", "server_port", "password"); err != nil {
		return nil, err
	}
	method := clashcfg.AsString(proxy["cipher"])
	if method == "" {
		return nil, fmt.Errorf("节点「%s」缺少 cipher。", clashcfg.AsString(proxy["name"]))
	}
	outbound["method"] = method
	outbound["server_port"] = portOf(proxy)

	return outbound, nil
}

func (c *converter) convertHysteria2(proxy map[string]any) (map[string]any, error) {
	outbound := map[string]any{
		"type":        "hysteria2",
		"server":      nil,
		"server_port": nil,
		"password":    nil,
	}

	if err := fillRequired(outbound, proxy, "server", "server_port", "password"); err != nil {
		return nil, err
	}
	outbound["server_port"] = portOf(proxy)

	if obfs := clashcfg.AsString(proxy["obfs"]); obfs != "" {
		outbound["obfs"] = map[string]any{
			"type":     obfs,
			"password": clashcfg.AsString(proxy["obfs-password"]),
		}
	}

	// 带宽提示。0 表示不限制 —— sing-box 里省略键就表示不限，
	// 写成 0 反而可能被当成"限速 0"。
	up := clashcfg.AsInt(proxy["up"], 0)
	if up == 0 {
		up = clashcfg.AsInt(proxy["up-mbps"], 0)
	}
	down := clashcfg.AsInt(proxy["down"], 0)
	if down == 0 {
		down = clashcfg.AsInt(proxy["down-mbps"], 0)
	}
	if up > 0 {
		outbound["up_mbps"] = up
	}
	if down > 0 {
		outbound["down_mbps"] = down
	}

	tls := buildTLS(proxy)
	if tls == nil {
		tls = map[string]any{}
	}
	tls["enabled"] = true
	outbound["tls"] = tls

	return outbound, nil
}

// fillRequired 把必填字段从 Clash 原名搬到 sing-box 名，缺失时报错。
//
// 参数是「目标键 = 源键」的列表；这里两者同名，只有 server_port 例外
// （Clash 叫 port），所以单独处理。
func fillRequired(outbound map[string]any, proxy map[string]any, keys ...string) error {
	name := clashcfg.AsString(proxy["name"])

	for _, key := range keys {
		source := key
		if key == "server_port" {
			source = "port"
		}

		value := clashcfg.AsString(proxy[source])
		if value == "" {
			return fmt.Errorf("节点「%s」缺少必填字段 %s。", name, source)
		}
		outbound[key] = value
	}

	return nil
}

// portOf 取端口并保证是整数。
//
// 必须是整数：sing-box 的 server_port 是整数类型，
// 传 `"443"`（字符串）会解析失败。
func portOf(proxy map[string]any) int {
	return clashcfg.AsInt(proxy["port"], 0)
}

func buildWebSocketTransport(proxy map[string]any) map[string]any {
	opts := clashcfg.AsMap(proxy["ws-opts"])
	if opts == nil {
		opts = clashcfg.AsMap(proxy["ws_opts"])
	}

	path := clashcfg.AsString(opts["path"])
	if path == "" {
		path = "/"
	}

	transport := map[string]any{
		"type": "ws",
		"path": path,
	}

	// sing-box 只认 Host 一项，其余 header 忽略（Clash 也基本只写 Host）。
	if headers := clashcfg.AsMap(opts["headers"]); len(headers) > 0 {
		normalized := map[string]any{}
		for key, value := range headers {
			normalized[key] = clashcfg.AsString(value)
		}
		transport["headers"] = normalized
	}

	return transport
}

// buildTLS 构造 sing-box 的 tls 块。没有 TLS 时返回 nil。
//
// ===========================================================================
// REALITY **必须**配 uTLS，否则内核直接启动失败
// ===========================================================================
// 真机 + 本地 `sing-box run` 实测出来的：
//
//	FATAL create service: initialize outbound[3]: uTLS is required by reality client
//
// 上游配置里的 REALITY 节点**不一定**带 `client-fingerprint`，
// 所以不能指望它 —— 只要检测到 reality-opts 就强制启用 uTLS，
// 缺 fingerprint 时给一个默认值。
//
// 另外 Clash 与 sing-box 的 uTLS 字段形态不同：
//
//	Clash:    client-fingerprint: safari          ← 一个字符串
//	sing-box: utls: {enabled: true, fingerprint: "safari"}   ← 要包一层
//
// 只搬字符串不包这一层，内核认不出来。
func buildTLS(proxy map[string]any) map[string]any {
	reality := clashcfg.AsMap(proxy["reality-opts"])
	if reality == nil {
		reality = clashcfg.AsMap(proxy["reality_opts"])
	}
	publicKey := clashcfg.AsString(reality["public-key"])
	hasReality := publicKey != ""

	// trojan / hysteria2 走自己的分支补 enabled，这里只管显式 tls: true。
	// 但 REALITY 例外：有 reality-opts 就必须处理，哪怕没写 tls: true。
	if !clashcfg.AsBool(proxy["tls"]) && !hasReality {
		return nil
	}

	tls := map[string]any{"enabled": true}

	sni := clashcfg.AsString(proxy["servername"])
	if sni == "" {
		sni = clashcfg.AsString(proxy["sni"])
	}
	if sni != "" {
		tls["server_name"] = sni
	}

	if clashcfg.AsBool(proxy["skip-cert-verify"]) {
		tls["insecure"] = true
	}

	fingerprint := clashcfg.AsString(proxy["client-fingerprint"])

	if hasReality {
		// REALITY 强制要 uTLS：没给 fingerprint 也要补一个
		if fingerprint == "" {
			fingerprint = defaultUTLSFingerprint
		}
		tls["utls"] = map[string]any{"enabled": true, "fingerprint": fingerprint}

		// ⚠️ public_key **必须**转成 base64url 无填充。
		//
		// Clash 配置里上游写的常常是标准 base64（含 `+` `/` `=`），
		// 而 sing-box 只接受 base64url 无填充 —— 直接把字符串搬过去，
		// 内核报的是：
		//
		//	initialize outbound[5]: decode public_key: illegal base64 data at input byte 23
		//
		// 这个错误**指向一个字节偏移**，而那个位置看起来跟编码方式毫无关系，
		// 极难从报错反推原因。PHP 版就是直接搬字符串，于是含标准 base64
		// 密钥的订阅在 sing-box 1.14 下整份配置都起不来。
		//
		// 这条是拿真实内核逐个编码形态试出来的（见提交说明）。
		normalizedKey, err := normalizeRealityKey(publicKey)
		if err != nil {
			// 密钥无法解码说明它不是任何一种 base64 —— 这个节点救不回来。
			// 返回 nil 让调用方跳过该节点，比生成一份起不来的配置好。
			return nil
		}

		realityBlock := map[string]any{"enabled": true, "public_key": normalizedKey}
		if shortID := clashcfg.AsString(reality["short-id"]); shortID != "" {
			realityBlock["short_id"] = shortID
		}
		tls["reality"] = realityBlock
	} else if fingerprint != "" {
		tls["utls"] = map[string]any{"enabled": true, "fingerprint": fingerprint}
	}

	return tls
}

// normalizeRealityKey 把 REALITY 公钥统一成 sing-box 要的 base64url 无填充。
//
// 接受四种输入形态（上游写法五花八门）：
//
//	标准 base64 带填充   hSDw...Tmo=
//	标准 base64 无填充   hSDw...Tmo
//	base64url 带填充     hSDw...Tmo=
//	base64url 无填充     hSDw...Tmo   ← sing-box 要的就是这个
//
// 做法是"先解码再按目标格式重编码"，而不是做字符串替换 ——
// 字符串替换要处理 `+`/`-`、`/`/`_` 与填充三种差异，还得判断原串到底是哪种，
// 而解码+重编码只有一条路径，且能顺带验证密钥本身是否合法。
func normalizeRealityKey(raw string) (string, error) {
	key := strings.TrimSpace(raw)
	if key == "" {
		return "", errors.New("REALITY 公钥为空")
	}

	// base64url 无填充是目标形态，先试它
	decoded, err := base64.RawURLEncoding.DecodeString(key)
	if err != nil {
		// 再试各种带填充 / 标准字母表的形态
		decoded, err = base64.URLEncoding.DecodeString(key)
		if err != nil {
			decoded, err = base64.RawStdEncoding.DecodeString(key)
			if err != nil {
				decoded, err = base64.StdEncoding.DecodeString(key)
				if err != nil {
					return "", fmt.Errorf("REALITY 公钥不是合法的 base64：%w", err)
				}
			}
		}
	}

	// X25519 公钥固定 32 字节。长度不对说明这个字段填错了内容 ——
	// 早失败比让内核在启动时报一个含糊的错好。
	if len(decoded) != 32 {
		return "", fmt.Errorf("REALITY 公钥应为 32 字节，实际 %d 字节", len(decoded))
	}

	return base64.RawURLEncoding.EncodeToString(decoded), nil
}

func isInfoNode(proxy map[string]any) bool {
	if strings.ToLower(clashcfg.AsString(proxy["type"])) == "information" {
		return true
	}

	return IsInfoNodeName(clashcfg.AsString(proxy["name"]))
}

// IsInfoNodeName 判断一个节点名是不是信息伪节点。
//
// 导出它是给**上层**用的：sing-box 转换会丢掉信息节点，所以下发给安卓端的
// 节点列表也必须是过滤后的 —— 否则用户在下拉框里选到
// "剩余流量：100 GB"，客户端把这个名字当节点名传回来，
// 服务端在选择校验时会因为"节点不在本次配置里"而拒绝，
// 用户只看到一句"所选节点不存在"，完全猜不到原因。
func IsInfoNodeName(name string) bool {
	for _, marker := range infoNodeMarkers {
		if strings.Contains(name, marker) {
			return true
		}
	}

	return false
}

/* ------------------------------------------------------------------ 出站组 */

// buildGroups 把 Clash 的 proxy-groups 转成 sing-box 的出站组。
//
// 核心难点是**引用完整性**：某组的成员可能引用了不存在的 tag
// （信息伪节点、或另一个被丢弃的组），而 sing-box 遇到不存在的引用
// 会启动失败。所以这里迭代剔除直到稳定 —— 丢弃一个组可能让另一个组
// 变成空的，空组又会被丢弃，如此往复。
func (c *converter) buildGroups(yaml map[string]any, nodeTags []string) []map[string]any {
	rawGroups := listOf(yaml["proxy-groups"])
	if len(rawGroups) == 0 {
		rawGroups = listOf(yaml["proxy_groups"])
	}

	valid := map[string]bool{}
	for _, tag := range nodeTags {
		valid[tag] = true
	}

	// 第一遍：确定每个组的类型与成员
	type candidate struct {
		name     string
		singType string
		members  []string
		raw      map[string]any
	}

	var candidates []candidate
	for _, raw := range rawGroups {
		group := clashcfg.AsMap(raw)
		if group == nil {
			continue
		}

		name := clashcfg.AsString(group["name"])
		if name == "" {
			continue
		}

		groupType := strings.ToLower(clashcfg.AsString(group["type"]))
		if groupType == "" {
			groupType = "select"
		}

		singType := ""
		switch groupType {
		case "select", "selector":
			singType = "selector"
		case "url-test", "url_test":
			singType = "urltest"
		case "fallback":
			// sing-box 没有 fallback 组，用 selector 近似
			singType = "selector"
		case "load-balance":
			singType = "selector"
		default:
			c.warn("代理组「%s」的类型 %s 不支持，已跳过。", name, groupType)

			continue
		}

		candidates = append(candidates, candidate{
			name:     name,
			singType: singType,
			members:  clashcfg.AsStringList(group["proxies"]),
			raw:      group,
		})
	}

	// 第二遍：迭代剔除引用不全的组，直到稳定。
	// 丢弃一个有成员的组永远是错的（用户会少一个可选分组），
	// 所以只在"一个有效成员都不剩"时才丢。
	for changed := true; changed; {
		changed = false
		for _, item := range candidates {
			if valid[item.name] {
				continue
			}
			for _, member := range item.members {
				if valid[member] {
					valid[item.name] = true
					changed = true

					break
				}
			}
		}
	}

	// 第三遍：产出组，成员只保留有效的
	groups := []map[string]any{}
	for _, item := range candidates {
		if !valid[item.name] {
			continue
		}

		members := make([]any, 0, len(item.members))
		for _, member := range item.members {
			if valid[member] && member != item.name {
				members = append(members, member)
			}
		}

		if len(members) < len(item.members) {
			c.warn("代理组「%s」里有 %d 个成员在 sing-box 中不存在（信息伪节点或已丢弃的组），已剔除。",
				item.name, len(item.members)-len(members))
		}
		if len(members) == 0 {
			continue
		}

		outbound := map[string]any{
			"type":      item.singType,
			"tag":       item.name,
			"outbounds": members,
		}

		// ⚠️ `default` **只有 selector 有**，urltest 没有这个字段。
		//
		// 给 urltest 也加上会直接启动失败（`sing-box check` 就能抓到）：
		//   FATAL decode config: outbounds[8].default: json: unknown field "default"
		// 这条是拿真实内核 check 出来的 —— 结构断言完全看不出来，
		// 因为 JSON 长得"很合理"，只是 sing-box 的 schema 里没有它。
		if item.singType == "selector" {
			outbound["default"] = members[0]
		}

		if item.singType == "urltest" {
			url := clashcfg.AsString(item.raw["url"])
			if url == "" {
				url = defaultURLTestURL
			}
			outbound["url"] = url

			interval := durationToSeconds(clashcfg.AsString(item.raw["interval"]))
			if interval <= 0 {
				interval = defaultURLTestInterval
			}
			outbound["interval"] = fmt.Sprintf("%ds", interval)

			// ⚠️ idle_timeout **必须** >= interval，否则启动失败：
			//   start outbound/urltest[自动选择]: interval must be less or equal than idle_timeout
			//
			// sing-box 的 idle_timeout 默认 30 分钟，而上游配置里的 interval
			// 经常是 86400（24 小时）—— 实测这个真实订阅就是 86400。
			// 直接照搬必然超限。注意 `sing-box check` **查不出**这条约束，
			// 只有真正启动服务时才校验。
			idle := durationToSeconds(clashcfg.AsString(item.raw["idle_timeout"]))
			if idle < interval {
				idle = interval
			}
			outbound["idle_timeout"] = fmt.Sprintf("%ds", idle)
		}

		groups = append(groups, outbound)
	}

	if len(groups) == 0 {
		// 上游没给组（或全被丢弃）→ 造一个 select，成员是全部节点。
		// 这比"没有组"好：规则里的 MATCH 需要一个目标，
		// 而 DNS 的 detour 也需要一个可用的出站。
		members := make([]any, 0, len(nodeTags))
		for _, tag := range nodeTags {
			members = append(members, tag)
		}

		groups = append(groups, map[string]any{
			"type":      "selector",
			"tag":       autoSelectorTag,
			"outbounds": members,
			"default":   members[0],
		})
		c.warn("上游没有可用的 proxy-groups，已自动创建一个 selector 组。")
	}

	return groups
}

// durationToSeconds 把 Clash 的时长写法转成秒数。
//
// Clash 的 `interval` 是**秒数**（数字或带引号的字符串），
// 所以 "300" → 300，而不是 300 毫秒或 300 分钟。
// 也容忍已经带单位的写法（300s / 5m / 1h）。
func durationToSeconds(value string) int {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return 0
	}

	// 纯数字 = 秒
	digitsOnly := true
	for _, r := range trimmed {
		if r < '0' || r > '9' {
			digitsOnly = false

			break
		}
	}
	if digitsOnly {
		return clashcfg.AsInt(trimmed, 0)
	}

	// 带单位
	unit := trimmed[len(trimmed)-1:]
	number := clashcfg.AsInt(trimmed[:len(trimmed)-1], 0)
	switch strings.ToLower(unit) {
	case "s":
		return number
	case "m":
		return number * 60
	case "h":
		return number * 3600
	case "d":
		return number * 86400
	default:
		return 0
	}
}

/* -------------------------------------------------------------------- 路由 */

func (c *converter) buildRoute(yaml map[string]any, groupTags, nodeTags []string) map[string]any {
	rawRules := listOf(yaml["rules"])
	rules := []any{}
	dropped := map[string]int{}

	for _, raw := range rawRules {
		rule := strings.TrimSpace(clashcfg.AsString(raw))
		if rule == "" {
			continue
		}

		parts := splitAndTrim(rule, ',')
		ruleType := strings.ToUpper(parts[0])
		if len(parts) == 0 {
			ruleType = ""
		}

		// MATCH / FINAL **不是被丢弃**，而是由 route.final 表达 —— 它的语义
		// 完整保留了。把它算进"丢弃"会让警告里出现
		// 「规则类型 MATCH 共 1 条无法映射」这种误导信息：
		// 看到的人会以为兜底规则丢了，而实际上那正是 final 在做的事。
		// 警告一旦出现假警报，真警报就没人看了。
		if ruleType == "MATCH" || ruleType == "FINAL" {
			continue
		}

		if unsupportedRuleTypes[ruleType] {
			dropped[ruleType]++

			continue
		}

		converted := convertRule(parts, groupTags, nodeTags)
		if converted == nil {
			key := ruleType
			if key == "" {
				key = "(空)"
			}
			dropped[key]++

			continue
		}

		rules = append(rules, converted)
	}

	// 丢弃的规则要记进警告：静默丢弃意味着"某个网站不走代理了"，
	// 而用户不会想到是服务端换了实现。
	keys := make([]string, 0, len(dropped))
	for key := range dropped {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		c.warn("规则类型 %s 共 %d 条无法映射到 sing-box，已丢弃（由 final 兜底）。", key, dropped[key])
	}

	final := resolveFinal(rawRules, groupTags, nodeTags)

	// sniff / resolve 必须作为**路由动作**放在规则最前面。
	//
	// ⚠️ 不能写成 inbound 的字段（`"sniff": true`）—— 那种写法在
	// sing-box 1.11.0 弃用、1.13.0 已移除，写了内核直接报
	// `legacy inbound fields ... removed` 启动失败。
	//
	// 为什么必须 sniff：TUN 收到的是 IP 包，要让 domain_suffix 这类
	// 按域名的规则命中，就得让内核从 TLS SNI / HTTP Host 里把域名嗅出来。
	// 关掉它所有域名规则静默失效 —— 配置看着完全正常，极难排查。
	head := []any{
		map[string]any{"inbound": tunInTag, "action": "resolve", "strategy": "prefer_ipv4"},
		map[string]any{"inbound": tunInTag, "action": "sniff", "timeout": "1s"},
	}

	return map[string]any{
		"rules":                 append(head, rules...),
		"final":                 final,
		"auto_detect_interface": true,
		// 解析出站服务器域名用的解析器。
		//
		// ⚠️ sing-box 1.12.0 起这是**必需**的：缺了会报
		// `missing route.default_domain_resolver ... is deprecated`
		// 并拒绝对外继续（1.14.0 起彻底不可用）。
		"default_domain_resolver": map[string]any{"server": dnsCnTag},
	}
}

// convertRule 把一条 Clash 规则转成 sing-box 规则。无法映射时返回 nil。
func convertRule(parts []string, groupTags, nodeTags []string) map[string]any {
	if len(parts) == 0 {
		return nil
	}

	ruleType := strings.ToUpper(parts[0])
	value := ""
	if len(parts) > 1 {
		value = parts[1]
	}

	// ⚠️ 目标（DIRECT / REJECT / 组名）**不一定是最后一项**。
	// Clash 允许在末尾追加修饰符，最常见的是 `no-resolve`：
	//
	//	IP-CIDR,10.0.0.0/8,DIRECT,no-resolve
	//	                          ^^^^^^ 修饰符，不是目标
	//
	// 取 parts[last] 当目标会把 no-resolve 当成出站名，
	// 生成 `outbound: "no-resolve"` —— sing-box 找不到该 tag 会启动失败。
	target := resolvePolicyTarget(parts)
	if target == "" {
		return nil
	}

	outbound, ok := resolveAction(target, groupTags, nodeTags)
	if !ok {
		return nil
	}

	var rule map[string]any

	switch ruleType {
	case "DOMAIN":
		rule = map[string]any{"domain": []any{value}}
	case "DOMAIN-SUFFIX":
		rule = map[string]any{"domain_suffix": []any{value}}
	case "DOMAIN-KEYWORD":
		rule = map[string]any{"domain_keyword": []any{value}}
	case "IP-CIDR", "IP-CIDR6":
		rule = map[string]any{"ip_cidr": []any{value}}
	case "SRC-IP-CIDR":
		rule = map[string]any{"source_ip_cidr": []any{value}}
	case "DST-PORT", "SRC-PORT":
		field := "port"
		if ruleType == "SRC-PORT" {
			field = "source_port"
		}

		// ⚠️ 端口字段的形状是**拿真实内核试出来的**，不是照着 PHP 抄的。
		//
		// PHP 版生成的是 `"port": ["443"]`（字符串数组），而 sing-box 1.14
		// 的 port 是 `[]uint16` —— 字符串会直接解析失败：
		//   route.rules[6].port: cannot unmarshal array into Go value of type uint16
		//
		// 逐个形态试过（见提交说明）：
		//   port: [443]            → OK    ← 单端口
		//   port: ["443"]          → 失败
		//   port_range: ["1000:2000"] → OK  ← 端口范围，**冒号**分隔
		//   port: ["1000:2000"]    → 失败（范围不能塞进 port）
		rangeRule, ok := portRule(value, field)
		if !ok {
			return nil
		}
		rule = rangeRule
	case "PROCESS-NAME":
		rule = map[string]any{"package_name": []any{value}}
	case "MATCH", "FINAL":
		// 由 route.final 表达，不作为规则出现
		return nil
	default:
		return nil
	}

	// Clash 的 no-resolve 在 sing-box 里**不需要转换**：
	// ip_cidr 默认就按目标 IP 匹配、不做 DNS 解析，语义已经一致。
	//
	// ⚠️ 不要把这类信息写成额外字段（比如 `_cncp_no_resolve`）——
	// sing-box 用严格模式解析，任何未知字段都会让整份配置拒绝启动：
	//   route.rules[2]._cncp_no_resolve: json: unknown field "_cncp_no_resolve"
	// 这条是真实配置在服务器上被 sing-box check 抓出来的。
	for key, item := range outbound {
		rule[key] = item
	}

	return rule
}

// resolvePolicyTarget 从规则元素里找出策略目标。
//
// 从后往前找第一个**不是已知修饰符**的元素，而不是简单取最后一个。
// 目前已知的修饰符只有 no-resolve 与 src，但按这个结构写，
// 以后加修饰符不用改逻辑。
func resolvePolicyTarget(parts []string) string {
	modifiers := map[string]bool{"no-resolve": true, "src": true}

	for index := len(parts) - 1; index >= 2; index-- {
		candidate := strings.TrimSpace(parts[index])
		if candidate == "" {
			continue
		}
		if modifiers[strings.ToLower(candidate)] {
			continue
		}

		return candidate
	}

	return ""
}

// resolveAction 把 Clash 的策略名转成 sing-box 的 outbound。
//
// DIRECT / REJECT 映射到内置出站，其余必须是**真实存在的 tag**。
// 引用不存在的 tag 会让内核启动失败，所以这里返回 ok=false 让调用方丢弃该规则 ——
// 丢掉一条规则的后果（那个网站直连）比整份配置起不来轻得多。
func resolveAction(target string, groupTags, nodeTags []string) (map[string]any, bool) {
	switch strings.ToUpper(target) {
	case "DIRECT":
		return map[string]any{"outbound": "direct"}, true
	case "REJECT", "REJECT-DROP":
		return map[string]any{"outbound": "block"}, true
	}

	for _, tag := range groupTags {
		if tag == target {
			return map[string]any{"outbound": target}, true
		}
	}
	for _, tag := range nodeTags {
		if tag == target {
			return map[string]any{"outbound": target}, true
		}
	}

	return nil, false
}

// portRule 把 Clash 的端口写法转成 sing-box 的规则字段。
//
// Clash 的端口有两种写法：
//
//	DST-PORT,443            ← 单个端口
//	DST-PORT,1000-2000      ← 端口范围
//
// 而 sing-box 把它们放在**两个不同的字段**里，且取值范围不同：
//
//	port:       []uint16   ← 只能是数字
//	port_range: []string   ← "起始:结束"，**冒号**分隔
//
// ⚠️ 用连字符写进 port_range 会被当成非法范围：
//
//	initialize router: parse rule[0]: port_range: bad port range: 1000-2000
//
// 这条是拿真实内核逐个形态试出来的。PHP 版把两种写法都塞进 `port` 并转成
// 字符串，在 sing-box 1.14 下**整个配置都会被拒绝**。
//
// 返回 false 表示这个值无法映射（比如写了个非数字的东西），
// 调用方应当丢弃该规则而不是生成一份起不来的配置。
func portRule(value, field string) (map[string]any, bool) {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return nil, false
	}

	// 单个端口
	if isAllDigits(trimmed) {
		number := clashcfg.AsInt(trimmed, 0)
		if number <= 0 || number > 65535 {
			return nil, false
		}

		return map[string]any{field: []any{number}}, true
	}

	// 端口范围：Clash 用 `a-b`，sing-box 用 `a:b`
	start, end, found := strings.Cut(trimmed, "-")
	if !found {
		return nil, false
	}
	start = strings.TrimSpace(start)
	end = strings.TrimSpace(end)
	if !isAllDigits(start) || !isAllDigits(end) {
		return nil, false
	}

	startNumber := clashcfg.AsInt(start, 0)
	endNumber := clashcfg.AsInt(end, 0)
	if startNumber <= 0 || endNumber > 65535 || startNumber > endNumber {
		return nil, false
	}

	// 范围字段名是 `port_range` / `source_port_range`
	rangeField := field + "_range"

	return map[string]any{rangeField: []any{start + ":" + end}}, true
}

func isAllDigits(value string) bool {
	if value == "" {
		return false
	}
	for _, r := range value {
		if r < '0' || r > '9' {
			return false
		}
	}

	return true
}

// resolveFinal 决定 route.final —— 所有规则都没命中时走哪里。
//
// 优先级：规则里 MATCH 指定的目标 → 第一个组 → 第一个节点。
// 都不存在时给 "direct"：让流量直连总比给一个不存在的 tag 让内核起不来强。
func resolveFinal(rawRules []any, groupTags, nodeTags []string) string {
	for _, raw := range rawRules {
		rule := strings.TrimSpace(clashcfg.AsString(raw))
		if rule == "" {
			continue
		}

		parts := splitAndTrim(rule, ',')
		if len(parts) == 0 {
			continue
		}

		ruleType := strings.ToUpper(parts[0])
		if ruleType != "MATCH" && ruleType != "FINAL" {
			continue
		}

		target := resolvePolicyTarget(parts)
		if target == "" && len(parts) >= 2 {
			target = strings.TrimSpace(parts[1])
		}

		switch strings.ToUpper(target) {
		case "DIRECT":
			return "direct"
		case "REJECT", "REJECT-DROP":
			return "block"
		}

		if _, ok := resolveAction(target, groupTags, nodeTags); ok {
			return target
		}
	}

	if len(groupTags) > 0 {
		return groupTags[0]
	}
	if len(nodeTags) > 0 {
		return nodeTags[0]
	}

	return "direct"
}

/* --------------------------------------------------------------------- DNS */

func buildDNS(groups []map[string]any, nodeTags []string) map[string]any {
	dnsProxy := map[string]any{
		"type":   "https",
		"tag":    "dns-proxy",
		"server": "1.1.1.1",
		// ⚠️ detour **必须**指向本订阅真实存在的出站 tag。
		// 早期实现硬编码成 '节点选择'，遇到组名不同的订阅就启动失败：
		//   start dns/https[dns-proxy]: outbound detour not found: 节点选择
		// 所以这里从实际生成的组里挑一个，挑不到就**整个键省略**
		// （走默认出站），绝不编造一个 tag。
	}

	if detour := pickDNSDetour(groups, nodeTags); detour != "" {
		dnsProxy["detour"] = detour
	}

	return map[string]any{
		"servers": []any{
			// 国内 DNS。⚠️ 这里**不能**加 detour：给 DNS 指 direct 会被内核拒绝
			// （DNS 服务器本身要能直连才解析得了）。
			map[string]any{"type": "udp", "tag": dnsCnTag, "server": "223.5.5.5"},
			map[string]any{"type": "udp", "tag": "dns-alt", "server": "119.29.29.29"},
			// 境外域名走代理解析：detour 指向代理出站，不是 direct，
			// 所以不受上面那条限制。
			dnsProxy,
			// fakeip：TUN 场景下不开这个，按域名的规则会失效。
			//
			// 不写 inet6_range —— 传空字符串会让内核去解析空前缀并报
			// `netip.ParsePrefix(""): no '/'` 启动失败，必须整个键省略。
			map[string]any{
				"type":        "fakeip",
				"tag":         "dns-fakeip",
				"inet4_range": "198.18.0.0/15",
			},
		},
		"rules": []any{
			// A/AAAA 查询交给 fakeip，域名规则才能生效
			map[string]any{"query_type": []any{"A", "AAAA"}, "server": "dns-fakeip"},
			map[string]any{"domain_suffix": []any{".cn"}, "server": dnsCnTag},
		},
		"final":    "dns-proxy",
		"strategy": "prefer_ipv4",
	}
}

// pickDNSDetour 给 dns-proxy 选一个真实存在的 detour tag。
//
// ===========================================================================
// 为什么不能硬编码组名
// ===========================================================================
// 每个订阅的 proxy-groups 是站长自己写的，组名千差万别。真实案例：
// 用户订阅里的组叫 `cupzz Cloud`（selector）与 `自动选择`（urltest），
// 而代码里写死了 `节点选择`，于是真机启动直接失败：
//
//	start or reload service: start dns/https[dns-proxy]: outbound detour not found: 节点选择
//
// 这个错误 `sing-box check` **同样查不出来**（引用完整性只在启动服务时校验），
// 只有 `sing-box run` 或真机才能暴露。
//
// 优先级：selector 组 → urltest 组 → 其他组 → 任意节点 → 不给 detour。
// 选组而不是节点，是为了让 DNS 跟着用户当前选的节点走。
func pickDNSDetour(groups []map[string]any, nodeTags []string) string {
	for _, preferred := range []string{"selector", "urltest"} {
		for _, group := range groups {
			if clashcfg.AsString(group["type"]) == preferred {
				if tag := clashcfg.AsString(group["tag"]); tag != "" {
					return tag
				}
			}
		}
	}

	for _, group := range groups {
		if tag := clashcfg.AsString(group["tag"]); tag != "" {
			return tag
		}
	}

	if len(nodeTags) > 0 {
		return nodeTags[0]
	}

	return ""
}

/* -------------------------------------------------------------------- 辅助 */

func listOf(value any) []any {
	items, _ := value.([]any)

	return items
}

func splitAndTrim(text string, delimiter rune) []string {
	parts := strings.Split(text, string(delimiter))
	result := make([]string, 0, len(parts))
	for _, part := range parts {
		result = append(result, strings.TrimSpace(part))
	}

	return result
}
