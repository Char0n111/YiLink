package clashcfg

import (
	"errors"
	"fmt"
	"strings"

	"gopkg.in/yaml.v3"
)

// 客户端可选的两档模式。
//
// 注意这里**没有 `global` 这个 YAML 取值**：客户端协议强制配置里的
// `mode` 永远是 `rule`（防止用户改配置绕过客户端），"全局"是靠在下发前
// 往 rules 最前面插一条 `MATCH` 实现的。见 ApplyGlobalMode 的说明。
const (
	ModeRule   = "rule"
	ModeGlobal = "global"
)

// SupportedModes 是允许客户端传的模式取值。
var SupportedModes = []string{ModeRule, ModeGlobal}

// MaxNodeNameLength 是节点名长度上限。
//
// 名字来自上游，超长的名字会被塞进 YAML 与客户端界面。设上限是为了让
// "上游返回了一个畸形名字"表现为一个明确的拒绝，而不是一份奇怪的配置。
const MaxNodeNameLength = 120

// infoNodePassword 是注入的信息节点的占位口令。
//
// 信息节点指向 127.0.0.1:65535，**永远不会真的被连接** ——
// 它只是给客户端界面显示"剩余流量 / 套餐到期"两行字。
// 用一个固定的 UUID 形式占位，是为了让它在配置里一眼能认出来。
const infoNodePassword = "00000000-0000-0000-0000-000000000000"

// infoGroupName 是承载信息节点的分组名。
const infoGroupName = "订阅信息"

var (
	// ErrInvalidSelection 是**所有**"客户端参数有问题"的哨兵错误。
	//
	// 分层的意义：上层（HTTP 处理器）要能区分两类失败 ——
	//   - 参数问题 → 400 invalid_request，客户端该提示用户重选
	//   - 服务端问题 → 500，用户重试没有意义，该上报
	//
	// 这两类混在一起是最常见的可观测性事故：参数错误被报成 500，
	// 于是"用户传了个错节点名"看起来像"服务器挂了"。
	ErrInvalidSelection = errors.New("选择参数不合法")

	// ErrNodeNotFound 表示客户端选的节点不在本次配置里。
	ErrNodeNotFound = errors.New("所选节点不存在")
	// ErrUnsupportedMode 表示模式取值不被支持。
	ErrUnsupportedMode = errors.New("不支持的模式")
)

// IsSelectionInputError 判断错误是不是"客户端参数问题"（对应 HTTP 400）。
//
// 上层必须用它来决定状态码，而不是看错误字符串 ——
// 错误文案会随版本变化，靠字符串匹配的状态码判断迟早会失效。
func IsSelectionInputError(err error) bool {
	return errors.Is(err, ErrInvalidSelection)
}

// ProxyNames 取出配置里所有节点名（按原顺序）。
//
// 这个列表会被回给客户端渲染节点下拉框，同时充当**选择的白名单**：
// 客户端传回来的节点名必须在这个列表里，否则拒绝。
//
// 白名单不只是数据校验。节点名最终会被写进 YAML，如果直接信任客户端传来的
// 字符串，一个含换行的名字就能往配置里插入任意内容（比如给自己加一个
// `mixed-port` 或 `external-controller`）。见 AssertNodeName 的分层防御。
func ProxyNames(body string) ([]string, error) {
	root, err := parseMapping(body)
	if err != nil {
		return nil, err
	}

	proxies := mappingValue(root, "proxies")
	if proxies == nil || proxies.Kind != yaml.SequenceNode {
		return nil, nil
	}

	names := make([]string, 0, len(proxies.Content))
	for _, item := range proxies.Content {
		if item.Kind != yaml.MappingNode {
			continue
		}
		name := scalarOf(mappingValue(item, "name"))
		if name != "" {
			names = append(names, name)
		}
	}

	return names, nil
}

// AssertNodeName 校验并规范化客户端传来的节点名。
//
// 三层防御，顺序有意如此（先做便宜的格式检查，再做需要列表的包含检查）：
//
//  1. **长度**：超长名字会让 YAML 与客户端界面出问题。
//  2. **控制字符**：这一层是安全关键。没有它，名字里带 `\n` 就能往配置里插行 ——
//     而 YAML 是有结构的，插一行 `external-controller: 0.0.0.0:9090` 就能
//     让用户拿到一个自己能改的代理内核控制口。
//  3. **白名单**：必须是我们这次实际下发的节点之一。
//
// 空字符串是合法的，表示"没有选择"，用自动/默认。
func AssertNodeName(node string, allowed []string) (string, error) {
	node = strings.TrimSpace(node)
	if node == "" {
		return "", nil
	}

	// 用 rune 计数：中文节点名按字节算会被误判为超长。
	if len([]rune(node)) > MaxNodeNameLength {
		return "", fmt.Errorf("%w：节点名称过长（上限 %d 个字符）", ErrInvalidSelection, MaxNodeNameLength)
	}

	for _, r := range node {
		// 控制字符（含 \n \r \t 与 DEL）
		if r < 0x20 || r == 0x7F {
			return "", fmt.Errorf("%w：节点名称包含非法字符", ErrInvalidSelection)
		}
	}

	for _, candidate := range allowed {
		if candidate == node {
			return node, nil
		}
	}

	return "", fmt.Errorf("%w：%w，请刷新节点列表后重试", ErrInvalidSelection, ErrNodeNotFound)
}

// AssertMode 校验并规范化模式参数。空值默认成 rule。
func AssertMode(mode string) (string, error) {
	mode = strings.ToLower(strings.TrimSpace(mode))
	if mode == "" {
		return ModeRule, nil
	}

	for _, candidate := range SupportedModes {
		if candidate == mode {
			return mode, nil
		}
	}

	return "", fmt.Errorf("%w：%w：%s（支持：%s）",
		ErrInvalidSelection, ErrUnsupportedMode, mode, strings.Join(SupportedModes, "、"))
}

// SelectionOutcome 是一次选择请求的处理结果。
type SelectionOutcome struct {
	Body string
	// Node / Mode 是**实际生效**的值，要回给客户端让它校准界面。
	// 客户端传了 nodes/mode 但服务端做了归一化（比如 mode 空串→rule）时，
	// 客户端需要知道真实生效的是什么。
	Node string
	Mode string
}

// ApplyClientSelection 处理一次客户端的选择请求。
//
// ===========================================================================
// 这个方法刻意逐句镜像现有 ClientApi::config() 里那一段，包括三处细节
// ===========================================================================
//
//  1. **校验在校验层，不在 apply 层**。现有实现的 assertNodeName / assertMode
//     由 ClientApi 调用，`ConfigSelector::apply()` 自己完全不校验 ——
//     用差分测试验证过：直接给 apply 传非法模式、白名单外的节点名、
//     含换行的节点名，它全都照单全收。所以两层必须分开，
//     合并会让 Go 拒绝 PHP 接受的输入，行为就不一致了。
//
//  2. **两者都为空时完全不碰配置**。现有实现是
//     `if ($requestedNode !== ” || $requestedMode !== ”)` 才进改写分支。
//     这不是优化 —— 只要走一遍解析-序列化，格式就会被规范化、
//     configHash 就会变，于是**每次启动都让客户端重拉一次配置**。
//     老客户端不带这两个参数，这条路径必须是"原样返回"。
//
//  3. **错误要用调用方能映射成 invalid_request(400)**。现有实现捕获
//     InvalidArgumentException 后返回 400。Go 侧靠 ErrNodeNotFound /
//     ErrUnsupportedMode 这两个哨兵错误区分"参数问题"（400）
//     与"配置本身坏了"（500）。
func ApplyClientSelection(body, requestedNode, requestedMode string) (SelectionOutcome, error) {
	if strings.TrimSpace(requestedNode) == "" && strings.TrimSpace(requestedMode) == "" {
		return SelectionOutcome{Body: body}, nil
	}

	names, err := ProxyNames(body)
	if err != nil {
		return SelectionOutcome{}, err
	}

	appliedNode, err := AssertNodeName(requestedNode, names)
	if err != nil {
		return SelectionOutcome{}, err
	}

	appliedMode, err := AssertMode(requestedMode)
	if err != nil {
		return SelectionOutcome{}, err
	}

	updated, err := applyVerifiedSelection(body, appliedNode, appliedMode)
	if err != nil {
		return SelectionOutcome{}, err
	}

	return SelectionOutcome{Body: updated, Node: appliedNode, Mode: appliedMode}, nil
}

// applyVerifiedSelection 把**已经校验过**的节点与模式应用到配置上。
//
// 顺序**必须**是「先重排节点，再插 MATCH 规则」，理由见 applyGlobalMode。
func applyVerifiedSelection(body, node, mode string) (string, error) {
	// 没有任何实际改动时**原样返回**，不要经过解析-序列化。
	//
	// 现有 PHP 的实现天然就是这样：apply() 里两个分支都不成立时直接返回
	// 原始 $body。Go 这边如果顺手 encode 一遍，格式会被规范化（引号、缩进、
	// 空行都可能变），configHash 随之变化 —— 表现是**用户什么都没改，
	// 客户端却重新拉了一次配置**。差分测试把这一点测出来了。
	//
	// 注意判断条件是"会不会真的改"而不是"参数是否为空"：
	// mode=rule 且 node 为空时确实什么都没改；mode=global 时必须改。
	if node == "" && mode != ModeGlobal {
		return body, nil
	}

	root, err := parseMapping(body)
	if err != nil {
		return "", err
	}

	if node != "" {
		preferNode(root, node)
	}

	if mode == ModeGlobal {
		applyGlobalMode(root, node)
	}

	return encodeDocument(&yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{root}})
}

// preferNode 把所选节点提到**每个含它的组**的首位。
//
// 为什么是"提到首位"而不是改 `default`：
// Clash 的 `default` 是**客户端行为** —— Clash Verge 之类的客户端会用自己的
// 持久化选择覆盖它，面板写了也不生效。而组内**顺序**是配置的一部分：
// selector 在没有外部选择时取第一个成员，urltest 也把第一个当初始候选。
// 所以调顺序对"首次启动用哪个节点"是可靠的。
//
// 只动顺序、不改成员集合 —— 用户选错也不会把节点弄丢。
//
// ===========================================================================
// 现有 PHP 实现这里有 130 行，因为它要同时处理块式与流式两种写法
// ===========================================================================
// 上游面板生成的组是**流式写法**，整行是一个 map：
//
//   - { name: 自动选择, type: url-test, proxies: ['A', 'B', 'C'] }
//
// PHP 按行扫描，于是必须分「行内含内联数组」与「成员各占一行的块式」两条路径，
// 而且第一版只处理了块式，功能完全静默失效（测试里表现为"节点没被提到首位"）。
//
// 走 yaml.Node 就只有一条路径：不管成员是流式还是块式，
// 在节点树里都只是一个 SequenceNode。
func preferNode(root *yaml.Node, node string) {
	groups := mappingValue(root, "proxy-groups")
	if groups == nil || groups.Kind != yaml.SequenceNode {
		return
	}

	for _, group := range groups.Content {
		if group.Kind != yaml.MappingNode {
			continue
		}

		members := mappingValue(group, "proxies")
		if members == nil || members.Kind != yaml.SequenceNode {
			continue
		}

		index := -1
		for position, member := range members.Content {
			if scalarOf(member) == node {
				index = position

				break
			}
		}
		// 这个组里没有所选节点：原样不动。
		// 不能"顺手加进去" —— 那会改变组的语义（比如把一条直连节点
		// 塞进"流媒体"组），而且用户没要求。
		if index <= 0 {
			continue
		}

		moved := members.Content[index]
		members.Content = append(members.Content[:index], members.Content[index+1:]...)
		members.Content = append([]*yaml.Node{moved}, members.Content...)
	}
}

// applyGlobalMode 让所有流量都走代理。
//
// ===========================================================================
// 为什么是插一条 MATCH 规则，而不是把 `mode` 改成 `global`
// ===========================================================================
//  1. 客户端协议**强制**配置里的 `mode` 永远是 `rule`（防止用户改配置
//     绕过客户端的控制）。所以 `mode: global` 写到配置里也会被覆盖掉，没用。
//  2. 插规则是**可逆**的：用户切回规则模式时，原规则一条没动，
//     行为与切换前完全一致。
//  3. 不能清空 rules：面板下发的前置动作规则（`sniff` / `resolve` 之类）
//     清掉之后，TUN 模式下按域名的规则会失效。
//
// 目标取用户选的节点；没选就退到「第一个含节点的组」。
func applyGlobalMode(root *yaml.Node, node string) {
	target := node
	if target == "" {
		target = firstUsableTarget(root)
	}
	if target == "" {
		// 配置里没有任何可用目标。**不改写**，让原规则继续生效 ——
		// 插一条指向不存在 tag 的规则会让内核直接启动失败，
		// 那比"全局模式没生效"严重得多。
		return
	}

	ruleNode := &yaml.Node{
		Kind:  yaml.ScalarNode,
		Tag:   "!!str",
		Value: "MATCH," + target,
	}

	rules := mappingValue(root, "rules")
	if rules == nil {
		// 压根没有 rules 段：补一个。
		// 注意 mihomo 对 rules 缺失是容忍的（默认直连），所以这不是错误路径。
		root.Content = append(root.Content,
			&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "rules"},
			&yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq", Content: []*yaml.Node{ruleNode}},
		)

		return
	}

	if rules.Kind != yaml.SequenceNode {
		return
	}

	// 插到**最前面**：MATCH 是兜底规则，排在后面就永远不会被命中。
	rules.Content = append([]*yaml.Node{ruleNode}, rules.Content...)
}

// firstUsableTarget 返回「第一个含节点的组」的名字；没有组就退到第一个节点名。
//
// 为什么不直接用第一个组的名字：如果第一个组是空的（成员列表为空），
// 拿它当 MATCH 目标会让内核启动失败。所以要找**真的有成员**的组。
func firstUsableTarget(root *yaml.Node) string {
	if groups := mappingValue(root, "proxy-groups"); groups != nil && groups.Kind == yaml.SequenceNode {
		for _, group := range groups.Content {
			if group.Kind != yaml.MappingNode {
				continue
			}
			members := mappingValue(group, "proxies")
			if members != nil && members.Kind == yaml.SequenceNode && len(members.Content) > 0 {
				if name := scalarOf(mappingValue(group, "name")); name != "" {
					return name
				}
			}
		}
	}

	// 没有可用分组：退到第一个节点名。
	// 直接 MATCH 到具体节点是合法的，内核能接受。
	if proxies := mappingValue(root, "proxies"); proxies != nil && proxies.Kind == yaml.SequenceNode {
		for _, item := range proxies.Content {
			if item.Kind != yaml.MappingNode {
				continue
			}
			if name := scalarOf(mappingValue(item, "name")); name != "" {
				return name
			}
		}
	}

	return ""
}

/* ------------------------------------------------------------ 信息节点注入 */

// InfoNodeOptions 是注入"剩余流量 / 套餐到期"两个信息节点所需的文案。
type InfoNodeOptions struct {
	// ShowTraffic / ShowExpire 分别控制两个节点是否注入。
	ShowTraffic bool
	ShowExpire  bool
	// TrafficText 形如 "剩余流量：100.00 GB"。
	TrafficText string
	// ExpireText 形如 "套餐到期：2026-10-18"。
	ExpireText string
}

// InjectInfoNodes 在 proxies 与 proxy-groups 的最前面插入信息节点。
//
// ---------------------------------------------------------------------------
// 为什么要往配置里塞两个假节点
// ---------------------------------------------------------------------------
// 客户端界面上**不能显示节点信息**（那是整个方案的保密前提），但用户又需要
// 看到"还剩多少流量、什么时候到期"。于是把这两条信息做成**节点名**下发 ——
// 客户端把节点名渲染成下拉框选项，用户就看到信息了，而他看到的只是一行字，
// 不是任何可用的连接信息。
//
// 这也是为什么节点名里能出现中文冒号与数字：它根本不是节点，是个显示位。
//
// 假节点指向 127.0.0.1:65535，永远不会被真的连接。用 ss 类型是因为
// 它需要的字段最少（cipher + password 给个占位即可），能让内核顺利加载。
func InjectInfoNodes(body string, options InfoNodeOptions) (string, error) {
	if !options.ShowTraffic && !options.ShowExpire {
		return body, nil
	}

	root, err := parseMapping(body)
	if err != nil {
		return "", err
	}

	names := make([]string, 0, 2)
	if options.ShowTraffic && strings.TrimSpace(options.TrafficText) != "" {
		names = append(names, options.TrafficText)
	}
	if options.ShowExpire && strings.TrimSpace(options.ExpireText) != "" {
		names = append(names, options.ExpireText)
	}
	if len(names) == 0 {
		return body, nil
	}

	// ------------------------------------------------------------ proxies
	entries := make([]*yaml.Node, 0, len(names))
	for _, name := range names {
		entries = append(entries, infoProxyNode(name))
	}

	proxies := mappingValue(root, "proxies")
	if proxies == nil || proxies.Kind != yaml.SequenceNode {
		// 没有 proxies 段的配置（纯 proxy-provider）没法注入。
		// 静默跳过而不是报错：信息节点是锦上添花，不该让整个配置下发失败。
		return body, nil
	}
	proxies.Content = append(entries, proxies.Content...)

	// ------------------------------------------------------- proxy-groups
	groupName := uniqueInfoGroupName(root)
	group := infoGroupNode(groupName, names)

	groups := mappingValue(root, "proxy-groups")
	if groups == nil {
		root.Content = append(root.Content,
			&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "proxy-groups"},
			&yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq", Content: []*yaml.Node{group}},
		)
	} else if groups.Kind == yaml.SequenceNode {
		groups.Content = append([]*yaml.Node{group}, groups.Content...)
	}

	return encodeDocument(&yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{root}})
}

/* ------------------------------------------------------------ 上游信息节点清理 */

// StripProxiesMatching 删掉名字命中任一子串的节点，并同步修正分组里的成员列表。
//
// ---------------------------------------------------------------------------
// 用途：把**上游自带的信息节点**清掉
// ---------------------------------------------------------------------------
// 上游订阅商会往配置里塞几条"假节点"，名字本身就是给用户看的公告：
//
//	剩余流量：931.61 GB
//	距离下次重置剩余：8 天
//	套餐到期：2026-09-27
//
// 那些数字是**上游账号的**（站长批发的额度、跟上游的结算日），不是我们用户的。
// 原样下发等于把站长的上游成本摊给所有用户看，而本站自己还会注入两条
// 用真实套餐数据算出来的信息节点，上游那几条永远是多余的。
//
// 与 `ApplyRewrite` 的 ExcludedProxies 分开，是因为**容错要求不同**：
// 这是"顺手清理"，配置里没有 proxies 段（纯 proxy-provider）时应当原样返回，
// 而站长显式配了排除项却没有 proxies 段时，报错才是有用的信号。
// MatchesAny 报告节点名是否命中任一模式（通配符或字面量）。
// 导出给后台"套餐节点勾选框"预填勾选状态用。
func MatchesAny(name string, patterns []string) bool {
	return matchesAny(name, patterns)
}

func StripProxiesMatching(body string, patterns []string) (string, []string, error) {
	return filterProxies(body, patterns, false)
}

// KeepProxiesMatching 只保留名字匹配 patterns 的节点（白名单），其余移除；
// 分组成员引用同步摘除。patterns 为空 = 原样返回（不做白名单）。
//
// 与 StripProxiesMatching（黑名单）共用一套过滤与分组修复逻辑 ——
// 两者的差别只在"命中留还是删"，分开实现迟早漂移。
// 套餐级节点黑白名单（1.3.26）就用这两个函数在 buildConfig 里先后执行：
// 先白名单（非空时），再黑名单。
func KeepProxiesMatching(body string, patterns []string) (string, []string, error) {
	if len(patterns) == 0 {
		return body, nil, nil
	}

	return filterProxies(body, patterns, true)
}

// filterProxies 按 patterns 过滤 proxies 段并同步修复分组成员引用。
//
// keep = false（黑名单）：命中 patterns 的节点移除；
// keep = true（白名单）：**不命中** patterns 的节点移除。
// 返回被移除的节点名列表（便于日志说明"给这个套餐删了哪些节点"）。
func filterProxies(body string, patterns []string, keep bool) (string, []string, error) {
	if len(patterns) == 0 {
		return body, nil, nil
	}

	root, err := parseMapping(body)
	if err != nil {
		return "", nil, err
	}

	proxies := mappingValue(root, "proxies")
	if proxies == nil || proxies.Kind != yaml.SequenceNode {
		// 没有 proxies 段：没什么可清理的，原样返回。
		return body, nil, nil
	}

	removed := []string{}
	kept := make([]*yaml.Node, 0, len(proxies.Content))

	for _, item := range proxies.Content {
		if item.Kind != yaml.MappingNode {
			kept = append(kept, item)

			continue
		}

		name := scalarOf(mappingValue(item, "name"))
		matched := name != "" && matchesAny(name, patterns)

		if matched == keep {
			kept = append(kept, item)

			continue
		}

		removed = append(removed, name)
	}

	if len(removed) == 0 {
		return body, nil, nil
	}

	proxies.Content = kept

	// 分组里的成员引用要一起摘掉，否则 mihomo 会因为
	// "proxy group[0]: X: '剩余流量：…' not found" 拒绝启动。
	if groups := mappingValue(root, "proxy-groups"); groups != nil && groups.Kind == yaml.SequenceNode {
		for _, group := range groups.Content {
			if group.Kind != yaml.MappingNode {
				continue
			}

			members := mappingValue(group, "proxies")
			if members == nil || members.Kind != yaml.SequenceNode {
				continue
			}

			fixed := make([]*yaml.Node, 0, len(members.Content))
			for _, member := range members.Content {
				memberName := scalarOf(member)
				matched := memberName != "" && matchesAny(memberName, patterns)

				if matched == keep {
					fixed = append(fixed, member)
				}
			}
			members.Content = fixed
		}
	}

	encoded, err := encodeDocument(&yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{root}})
	if err != nil {
		return "", nil, err
	}

	return encoded, removed, nil
}

func infoProxyNode(name string) *yaml.Node {
	// 字段顺序与现有 PHP 一致：name, type, server, port, cipher, password, udp
	return &yaml.Node{
		Kind: yaml.MappingNode,
		Tag:  "!!map",
		Content: []*yaml.Node{
			strNode("name"), strNode(name),
			strNode("type"), strNode("ss"),
			strNode("server"), strNode("127.0.0.1"),
			strNode("port"), &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!int", Value: "65535"},
			strNode("cipher"), strNode("aes-128-gcm"),
			strNode("password"), strNode(infoNodePassword),
			strNode("udp"), &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!bool", Value: "true"},
		},
	}
}

func infoGroupNode(groupName string, members []string) *yaml.Node {
	memberNodes := make([]*yaml.Node, 0, len(members))
	for _, member := range members {
		memberNodes = append(memberNodes, strNode(member))
	}

	return &yaml.Node{
		Kind: yaml.MappingNode,
		Tag:  "!!map",
		Content: []*yaml.Node{
			strNode("name"), strNode(groupName),
			strNode("type"), strNode("select"),
			strNode("proxies"), {Kind: yaml.SequenceNode, Tag: "!!seq", Content: memberNodes},
		},
	}
}

// uniqueInfoGroupName 避免与上游已有的分组重名。
//
// 重名后果不只是"看着乱"：mihomo 用分组名做引用，重名会让
// 规则与其它组的成员列表指向不确定的那一个。
func uniqueInfoGroupName(root *yaml.Node) string {
	existing := map[string]bool{}

	if groups := mappingValue(root, "proxy-groups"); groups != nil && groups.Kind == yaml.SequenceNode {
		for _, group := range groups.Content {
			if group.Kind != yaml.MappingNode {
				continue
			}
			existing[scalarOf(mappingValue(group, "name"))] = true
		}
	}

	if !existing[infoGroupName] {
		return infoGroupName
	}

	for suffix := 2; ; suffix++ {
		candidate := fmt.Sprintf("%s %d", infoGroupName, suffix)
		if !existing[candidate] {
			return candidate
		}
	}
}

func strNode(value string) *yaml.Node {
	return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: value}
}

// parseMapping 解析 YAML 并返回顶层映射节点。
func parseMapping(body string) (*yaml.Node, error) {
	var document yaml.Node
	if err := yaml.Unmarshal([]byte(body), &document); err != nil {
		return nil, fmt.Errorf("clashcfg: 配置不是合法 YAML：%w", err)
	}
	if document.Kind != yaml.DocumentNode || len(document.Content) == 0 {
		return nil, errors.New("clashcfg: 配置为空或结构异常")
	}

	root := document.Content[0]
	if root.Kind != yaml.MappingNode {
		return nil, errors.New("clashcfg: 配置的顶层不是映射（key: value 结构）")
	}

	return root, nil
}
