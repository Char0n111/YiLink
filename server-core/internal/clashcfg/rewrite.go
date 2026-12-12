// Package clashcfg 处理 Clash/mihomo 订阅配置的改写与生成。
//
// ===========================================================================
// 与现有 PHP 实现的关系
// ===========================================================================
// 现有 `ProxyFilter.php` 有 1236 行，其中大半是在**手写 YAML 解析** ——
// 因为面板不允许引入 Composer 依赖。它按行扫描、自己处理引号、自己找括号配对，
// 于是代码里充满了 `splitTopLevel` / `findMatchingBrace` / `encodeYamlScalar`
// 这类函数，而且每个都要处理单引号、双引号、行内数组、行内对象四种形态。
//
// Go 这边用 `gopkg.in/yaml.v3` 的节点树（`yaml.Node`）：
//   - 保留键顺序（Node 是有序树，不像 map[string]any 会打乱）
//   - 保留注释（HeadComment / LineComment / FootComment）
//   - 保留标量风格（单引号、双引号、裸值）
//   - 不需要自己处理任何转义与括号配对
//
// 这不只是"少写代码"。手写解析器的每一处特例都是一个潜在的静默错误：
// 现有实现就踩过「单引号里的 ” 没有还原成 '」导致带撇号的节点名匹配不上规则。
// 用成熟的库能从根上消除这一整类问题。
//
// 代价：**格式会被规范化**（缩进、空行）。这不影响 mihomo（它按 YAML 语义解析），
// 但会让 configHash 变化，客户端因此重新拉一次配置。可接受。
package clashcfg

import (
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

// RewriteOptions 是节点改写参数。字段与 `rewrite_profiles` 表一一对应。
type RewriteOptions struct {
	// ExcludedProxies 是**排除**名单（黑名单）：命中任一模式的节点被移除。
	//
	// 命名容易误解，特意写清楚：它是"不要哪些节点"，不是"只要哪些"。
	// 现有 PHP 里叫 `patterns` 并交给 `matches()` 判断，
	// 语义是节点命中即删除（见 ProxyFilter::flushProxyItem）。
	ExcludedProxies []string

	// GroupRenames 是分组重命名：原名 → 新名。
	GroupRenames map[string]string

	// DeletedGroups 是要删除的分组名（同样支持通配符）。
	DeletedGroups []string

	NodeNamePrefix string
	NodeNameSuffix string

	// NodeNameRules 是节点改名规则：旧文本 → 新文本。
	// 键含 `*`/`?` 时按通配符匹配并**替换匹配到的片段**；否则做字面替换。
	NodeNameRules map[string]string

	// ServerRewrites 是服务器地址替换：旧主机 → 新主机。
	// 精确匹配（忽略大小写），或含通配符时整段匹配。
	ServerRewrites map[string]string

	// RewriteHosts 为真时，除了 `server` 还改写 `servername` / `sni` / `host`。
	//
	// 这三个字段是 CDN 回源的依据。把上游机场的域名换成自己的域名后，
	// 除非该域名同样由你自己控制的 CDN 提供服务，否则客户端会连不上。
	// 所以它默认关闭，由站长显式开启。
	RewriteHosts bool
}

// RewriteResult 是改写统计，用于日志与排查。
type RewriteResult struct {
	RemovedProxies int
	RemovedGroups  int
	// NodeRenames 记录改名前后的对应关系，便于回答"用户看到的这个名字原来是哪个"。
	NodeRenames map[string]string
}

// hostFields 是 RewriteHosts 生效时要一起改写的字段。
var hostFields = []string{"servername", "server", "sni", "host"}

// IsEmpty 判断这组选项是否会改变任何东西。
//
// 用途：全为空时可以**直接返回原文**，不必经过解析-序列化。
// 这不只是省时间 —— 不经改写就没有格式变化，configHash 不变，
// 客户端也就不会平白重新拉一次配置。
func (o RewriteOptions) IsEmpty() bool {
	return len(o.ExcludedProxies) == 0 &&
		len(o.GroupRenames) == 0 &&
		len(o.DeletedGroups) == 0 &&
		o.NodeNamePrefix == "" &&
		o.NodeNameSuffix == "" &&
		len(o.NodeNameRules) == 0 &&
		len(o.ServerRewrites) == 0
}

// ApplyRewrite 对一份 Clash 配置做过滤、改名与地址替换。
//
// 处理顺序与现有 PHP 一致，**顺序本身是行为的一部分**：
//  1. 过滤 proxies（先删，后面的改名与分组维护都基于留下来的节点）
//  2. 节点改名 + 服务器地址替换
//  3. 分组重命名 → 删除分组 → 修正分组里的成员列表
//  4. 处理 rules：删除指向已删分组的规则、把指向已改名分组的策略名换掉
func ApplyRewrite(body string, options RewriteOptions) (string, RewriteResult, error) {
	result := RewriteResult{NodeRenames: map[string]string{}}

	normalized := normalizeRewriteOptions(options)
	if normalized.IsEmpty() {
		return body, result, nil
	}

	var document yaml.Node
	if err := yaml.Unmarshal([]byte(body), &document); err != nil {
		return "", result, fmt.Errorf("clashcfg: 上游配置不是合法 YAML：%w", err)
	}

	if document.Kind != yaml.DocumentNode || len(document.Content) == 0 {
		return "", result, errors.New("clashcfg: 上游配置为空或结构异常")
	}
	root := document.Content[0]
	if root.Kind != yaml.MappingNode {
		return "", result, errors.New("clashcfg: 上游配置的顶层不是映射（key: value 结构）")
	}

	// ---------------------------------------------------------------- proxies
	proxiesNode := mappingValue(root, "proxies")
	if len(normalized.ExcludedProxies) > 0 ||
		normalized.NodeNamePrefix != "" ||
		normalized.NodeNameSuffix != "" ||
		len(normalized.NodeNameRules) > 0 ||
		len(normalized.ServerRewrites) > 0 {

		if proxiesNode == nil || proxiesNode.Kind != yaml.SequenceNode {
			return "", result, errors.New(
				"clashcfg: 上游订阅不包含可过滤的 proxies 节点列表",
			)
		}

		rewriter := &nodeRewriter{
			options:     normalized,
			usedNames:   map[string]bool{},
			renameByOld: result.NodeRenames,
		}

		kept := make([]*yaml.Node, 0, len(proxiesNode.Content))
		for _, item := range proxiesNode.Content {
			if item.Kind != yaml.MappingNode {
				// 结构不对的条目原样保留：宁可让 mihomo 报错，
				// 也不要静默丢掉一个用户可能正在用的节点。
				kept = append(kept, item)

				continue
			}

			name := scalarOf(mappingValue(item, "name"))
			if matchesAny(name, normalized.ExcludedProxies) {
				result.RemovedProxies++

				continue
			}

			rewriter.rewriteNode(item, name)
			kept = append(kept, item)
		}
		proxiesNode.Content = kept
	}

	// ------------------------------------------------------------ proxy-groups
	groupsNode := mappingValue(root, "proxy-groups")
	if len(normalized.GroupRenames) > 0 || len(normalized.DeletedGroups) > 0 {
		if groupsNode == nil || groupsNode.Kind != yaml.SequenceNode {
			return "", result, errors.New(
				"clashcfg: 上游订阅不包含可处理的 proxy-groups 列表",
			)
		}
	}

	if groupsNode != nil && groupsNode.Kind == yaml.SequenceNode {
		// 分组里的成员引用的是**原始节点名**。要正确地把被删节点摘掉、
		// 并把改名后的名字换进去，必须先知道"原始名 → 是否被删除"。
		// 这里用与改写完全相同的判定函数重算一遍，保证两者不会漂移。
		deletedProxies := collectDeletedProxyNames(body, normalized)

		kept := make([]*yaml.Node, 0, len(groupsNode.Content))
		for _, group := range groupsNode.Content {
			if group.Kind != yaml.MappingNode {
				kept = append(kept, group)

				continue
			}

			name := scalarOf(mappingValue(group, "name"))
			if matchesAny(name, normalized.DeletedGroups) {
				result.RemovedGroups++

				continue
			}

			if newName, ok := normalized.GroupRenames[name]; ok && newName != "" {
				setMappingValue(group, "name", newName)
			}

			kept = append(kept, group)
		}
		groupsNode.Content = kept

		// 成员列表修正：丢掉已删除的节点与分组，并把改名后的名字换进去。
		for _, group := range groupsNode.Content {
			if group.Kind != yaml.MappingNode {
				continue
			}

			members := mappingValue(group, "proxies")
			if members == nil || members.Kind != yaml.SequenceNode {
				// 没有成员列表的分组（DIALER 型）不该被当成错误。
				// 硬给它补一个空列表反而会改变 mihomo 的行为。
				continue
			}

			fixed := make([]*yaml.Node, 0, len(members.Content))
			for _, member := range members.Content {
				memberName := scalarOf(member)

				if deletedProxies[memberName] {
					continue
				}

				// 指向**被删除的分组**的成员同样要摘掉。
				//
				// ⚠️ 这一条曾经漏了，代价是整个客户端起不来：
				// 删掉「故障转移」这个分组之后，别的分组的 proxies 里
				// 还留着这个名字，mihomo 直接 fatal 退出：
				//
				//   Parse config error: proxy group[1]: 良心云: '故障转移' not found
				//
				// 而这句话只出现在内核的 stderr 里，客户端出于
				// "不让配置片段进日志"的考虑把它丢掉了 ——
				// 用户看到的只有一句"代理内核启动失败"，谁也查不出原因。
				if matchesAny(memberName, normalized.DeletedGroups) {
					continue
				}

				if newName, ok := normalized.GroupRenames[memberName]; ok && newName != "" {
					memberName = newName
				}
				if renamed, ok := result.NodeRenames[memberName]; ok {
					memberName = renamed
				}

				member.Value = memberName
				member.Tag = "!!str"
				member.Style = 0
				fixed = append(fixed, member)
			}
			members.Content = fixed
		}
	}

	// ------------------------------------------------------------------ rules
	//
	// 规则里的策略名**同时**要处理两件事：
	//   - 指向被删除的分组 → 删掉这条规则（留着会让 mihomo 报
	//     "proxy group not found" 并拒绝启动）
	//   - 指向被改名的分组 → 把策略名换成新名字
	//
	// 第二件事极易漏掉，漏了的症状很隐蔽：配置能加载、节点能连，
	// 但那条分流规则悄悄失效。用户发现"某个网站不走代理了"时
	// 根本不会想到是改名没同步。
	if len(normalized.DeletedGroups) > 0 || len(normalized.GroupRenames) > 0 {
		rulesNode := mappingValue(root, "rules")
		if rulesNode != nil && rulesNode.Kind == yaml.SequenceNode {
			kept := make([]*yaml.Node, 0, len(rulesNode.Content))
			for _, rule := range rulesNode.Content {
				text := scalarOf(rule)
				target := ruleTarget(text)

				if target != "" && matchesAny(target, normalized.DeletedGroups) {
					continue
				}

				if target != "" {
					if newName, ok := normalized.GroupRenames[target]; ok && newName != "" {
						rule.Value = replaceRuleTarget(text, target, newName)
						rule.Tag = "!!str"
						rule.Style = 0
					}
				}

				kept = append(kept, rule)
			}
			rulesNode.Content = kept
		}
	}

	encoded, err := encodeDocument(&document)
	if err != nil {
		return "", result, err
	}

	// ===========================================================================
	// 最后一道闸：绝不发出一份"起不来"的配置
	// ===========================================================================
	// 上面任何一步漏掉一处引用，mihomo 都会**拒绝启动**，而它给出的原因只
	// 出现在内核 stderr 里 —— 客户端按设计丢掉了那些输出，用户能看到的
	// 只有"代理内核启动失败"。这种故障用户无法自救、站长也查不出原因。
	//
	// 所以这里做一次引用校验：所有分组里引用的名字必须真的存在
	// （要么是节点，要么是分组）。校验不过就**放弃改写，返回上游原文**。
	//
	// 为什么是"放弃改写"而不是"报错"：
	//   - 报错 → 用户拿不到任何配置，完全不能用；
	//   - 放弃改写 → 用户拿到的是上游原版，能连上，只是多了几个
	//     本来想藏起来的节点（比如流量/到期提示节点）。
	// 两害相权，后者对用户友好得多，而站长这边留一条日志就够定位了。
	if missing := findMissingGroupReferences(&document); len(missing) > 0 {
		slog.Warn("rewritten config has dangling references; abandoning rewrite and returning upstream content",
			"missing", strings.Join(missing, ", "))

		return body, RewriteResult{NodeRenames: map[string]string{}}, nil
	}

	// 规则里指向已删除分组的，同样会让内核起不来
	// （`rules[7] [GEOIP,CN,X,no-resolve] error: proxy [X] not found`）。
	// 单列一项是因为这里的判定方式不同：规则的目标名要靠 ruleTarget 解析，
	// 而它要处理 no-resolve 这类尾部修饰符。
	if leftovers := findRuleTargetsDeletedGroups(&document, normalized.DeletedGroups); len(leftovers) > 0 {
		slog.Warn("rewritten rules still point to deleted groups; abandoning rewrite and returning upstream content",
			"targets", strings.Join(leftovers, ", "))

		return body, RewriteResult{NodeRenames: map[string]string{}}, nil
	}

	return encoded, result, nil
}

// findRuleTargetsDeletedGroups 找出仍指向**已被删掉的分组**的规则目标。
func findRuleTargetsDeletedGroups(document *yaml.Node, deletedGroups []string) []string {
	if len(deletedGroups) == 0 || document == nil || len(document.Content) == 0 {
		return nil
	}

	root := document.Content[0]
	if root == nil || root.Kind != yaml.MappingNode {
		return nil
	}

	rules := mappingValue(root, "rules")
	if rules == nil || rules.Kind != yaml.SequenceNode {
		return nil
	}

	leftovers := []string{}
	seen := map[string]bool{}

	for _, rule := range rules.Content {
		target := ruleTarget(scalarOf(rule))
		if target == "" || !matchesAny(target, deletedGroups) || seen[target] {
			continue
		}

		seen[target] = true
		leftovers = append(leftovers, target)
	}

	return leftovers
}

// findMissingGroupReferences 找出分组里引用了但**不存在**的名字。
//
// 返回去重后的名字列表（最多返回若干个，避免日志爆炸）。
func findMissingGroupReferences(document *yaml.Node) []string {
	if document == nil || len(document.Content) == 0 {
		return nil
	}

	root := document.Content[0]
	if root == nil || root.Kind != yaml.MappingNode {
		return nil
	}

	// 先收集"存在的东西"：所有节点名 + 所有分组名。
	known := map[string]bool{}
	for _, section := range []string{"proxies", "proxy-groups"} {
		node := mappingValue(root, section)
		if node == nil || node.Kind != yaml.SequenceNode {
			continue
		}

		for _, item := range node.Content {
			if item.Kind != yaml.MappingNode {
				continue
			}
			if name := scalarOf(mappingValue(item, "name")); name != "" {
				known[name] = true
			}
		}
	}

	// 内置策略名不是"配置里定义的东西"，但引用它们是合法的。
	for _, builtin := range []string{"DIRECT", "REJECT", "REJECT-DROP", "PASS", "COMPATIBLE", "GLOBAL"} {
		known[builtin] = true
	}

	groups := mappingValue(root, "proxy-groups")
	if groups == nil || groups.Kind != yaml.SequenceNode {
		return nil
	}

	missing := []string{}
	seen := map[string]bool{}

	for _, group := range groups.Content {
		if group.Kind != yaml.MappingNode {
			continue
		}

		members := mappingValue(group, "proxies")
		if members == nil || members.Kind != yaml.SequenceNode {
			continue
		}

		for _, member := range members.Content {
			name := scalarOf(member)
			if name == "" || known[name] || seen[name] {
				continue
			}

			seen[name] = true
			missing = append(missing, name)

			if len(missing) >= 5 {
				return missing
			}
		}
	}

	return missing
}

// nodeRewriter 处理单个节点的改名与地址替换。
type nodeRewriter struct {
	options     RewriteOptions
	usedNames   map[string]bool
	renameByOld map[string]string
}

func (r *nodeRewriter) rewriteNode(node *yaml.Node, oldName string) {
	newName := r.transformName(oldName)
	if newName != oldName {
		setMappingValue(node, "name", newName)
		r.renameByOld[oldName] = newName
	}

	if len(r.options.ServerRewrites) == 0 {
		return
	}

	fields := []string{"server"}
	if r.options.RewriteHosts {
		fields = hostFields
	}

	for _, field := range fields {
		holder := mappingValue(node, field)
		if holder == nil || holder.Kind != yaml.ScalarNode {
			continue
		}
		holder.Value = transformServer(holder.Value, r.options.ServerRewrites)
	}
}

// transformName 应用改名规则、前后缀，并保证结果唯一。
//
// 唯一性是必须的：mihomo 用节点名做引用，重名会让分组指向不确定的节点。
// 现有实现用 `名字 (2)`、`名字 (3)` 递增解决，这里保持一致 ——
// 换了后缀规则会让用户的规则订阅匹配不上。
func (r *nodeRewriter) transformName(name string) string {
	transformed := name

	// map 的遍历顺序在 Go 里是随机的，而改名规则**有先后依赖**
	// （先替换 A 再替换 B 与反过来结果可能不同）。
	// 所以按 key 排序，保证同一份配置每次得到同样的结果 ——
	// 否则同一份输入会产生不同的 configHash，客户端会莫名反复重拉配置。
	for _, oldText := range sortedKeys(r.options.NodeNameRules) {
		newText := r.options.NodeNameRules[oldText]
		transformed = replaceNodeName(transformed, oldText, newText)
	}

	transformed = r.options.NodeNamePrefix + transformed + r.options.NodeNameSuffix
	if transformed == "" {
		transformed = "未命名节点"
	}

	unique := transformed
	for suffix := 2; r.usedNames[unique]; suffix++ {
		unique = fmt.Sprintf("%s (%d)", transformed, suffix)
	}
	r.usedNames[unique] = true

	return unique
}

// replaceNodeName 实现单条改名规则。
//
// ⚠️ 这里的通配符是**不加锚点**的，与 matchesAny / transformServer 相反。
// PHP 的实现是：
//
//	preg_replace_callback('/' . $regex . '/iu', ...)      ← 改名：无锚点，片段替换
//	preg_match('/^' . $regex . '$/iu', $name)             ← 排除/地址：整串锚定
//
// 差别是行为性的，不是风格问题：
//   - 改名规则 `[*]` 要能命中 `香港 02 [倍率 2.0]` 中间的 `[倍率 2.0]`
//   - 若锚定，整串必须完全等于 `[...]` 才匹配，这条规则就永远不会生效
//
// 第一版 Go 实现两处都用了锚定版本，差分测试立刻报出
// 「PHP 把节点名改成了 `香港 02 `，Go 原样没动」。这类差异手写断言几乎不可能发现。
func replaceNodeName(name, oldText, newText string) string {
	if !strings.ContainsAny(oldText, "*?") {
		return strings.ReplaceAll(name, oldText, newText)
	}

	pattern, err := globToRegex(oldText, false)
	if err != nil {
		return name
	}

	return pattern.ReplaceAllString(name, newText)
}

// transformServer 实现服务器地址替换。
// 与节点改名不同，这里是**整串**匹配：`*` 能匹配整个主机名。
func transformServer(server string, rewrites map[string]string) string {
	result := server
	for _, oldHost := range sortedKeys(rewrites) {
		newHost := rewrites[oldHost]

		if strings.ContainsAny(oldHost, "*?") {
			pattern, err := globToRegex(oldHost, true)
			if err != nil {
				continue
			}
			if pattern.MatchString(result) {
				result = newHost
			}

			continue
		}

		if strings.EqualFold(oldHost, result) {
			result = newHost
		}
	}

	return result
}

// matchesAny 判断名字是否命中任一模式。
//
// 两种匹配方式，**都是针对整串的**：
//   - 含 `*` / `?` → 通配符，整串锚定，忽略大小写
//   - 否则         → 子串包含，忽略大小写
//
// 「不带通配符时按子串」是有意的便利设计：站长写 `过期` 就能排掉所有
// 名字里含"过期"的节点，不必写成 `*过期*`。
func matchesAny(name string, patterns []string) bool {
	for _, raw := range patterns {
		pattern := strings.TrimSpace(raw)
		if pattern == "" {
			continue
		}

		if strings.ContainsAny(pattern, "*?") {
			compiled, err := globToRegex(pattern, true)
			if err != nil {
				continue
			}
			if compiled.MatchString(name) {
				return true
			}

			continue
		}

		if strings.Contains(strings.ToLower(name), strings.ToLower(pattern)) {
			return true
		}
	}

	return false
}

// globToRegex 把 `*` / `?` 通配符转成正则，忽略大小写。
//
// anchored 决定是否加 `^...$`：
//   - true  → 整串匹配。用于**排除名单**与**地址替换**（PHP 都用了锚点）
//   - false → 片段匹配。用于**节点改名**（PHP 的 preg_replace 没有锚点）
//
// 这个参数不是可有可无的选项，而是两侧行为差异的精确表达。
// 调用方必须按语义选对，选错的症状是"规则静默不生效"。
//
// 必须先把整个模式 regexp.QuoteMeta 再替换回 `.*` / `.`，
// 否则模式里的 `.` `+` `(` 等会被当成正则元字符 ——
// 站长写 `hk1.example.com` 时那个点会变成"任意字符"，
// 于是 `hk1xexample.com` 也会被匹配上。
func globToRegex(pattern string, anchored bool) (*regexp.Regexp, error) {
	quoted := regexp.QuoteMeta(pattern)
	quoted = strings.ReplaceAll(quoted, `\*`, `.*`)
	quoted = strings.ReplaceAll(quoted, `\?`, `.`)

	expression := "(?is)" + quoted
	if anchored {
		expression = "(?is)^" + quoted + "$"
	}

	return regexp.Compile(expression)
}

// collectDeletedProxyNames 找出所有会被排除的节点名（用原始名字）。
func collectDeletedProxyNames(body string, options RewriteOptions) map[string]bool {
	deleted := map[string]bool{}
	if len(options.ExcludedProxies) == 0 {
		return deleted
	}

	var document yaml.Node
	if err := yaml.Unmarshal([]byte(body), &document); err != nil {
		return deleted
	}
	if document.Kind != yaml.DocumentNode || len(document.Content) == 0 {
		return deleted
	}

	proxies := mappingValue(document.Content[0], "proxies")
	if proxies == nil || proxies.Kind != yaml.SequenceNode {
		return deleted
	}

	for _, item := range proxies.Content {
		if item.Kind != yaml.MappingNode {
			continue
		}
		name := scalarOf(mappingValue(item, "name"))
		if matchesAny(name, options.ExcludedProxies) {
			deleted[name] = true
		}
	}

	return deleted
}

// replaceRuleTarget 把规则末尾的策略名换成新名字，保留前面的匹配条件原样。
//
// 不做整串重建（比如 `条件 + "," + 新名`）是因为规则可能有多种形态：
//
//	DOMAIN-SUFFIX,example.com,PROXY
//	RULE-SET,foo,PROXY,no-resolve      ← 后面还跟着附加参数
//	MATCH,PROXY
//
// 而且匹配条件里可能自带逗号（写在引号里）。所以只把**末尾那一段**换掉，
// 前面一切照旧 —— 这样任何形态都不会被改坏。
func replaceRuleTarget(rule, oldTarget, newTarget string) string {
	parts := splitTopLevel(rule, ',')
	if len(parts) < 2 {
		return rule
	}

	// 定位策略名那一段。判法与 ruleTarget **必须完全一致** ——
	// 早先这里要求"策略名必须在末尾（后面最多跟空白）"，于是
	// `GEOIP,CN,良心云,no-resolve` 这种带修饰符的规则改不到名，
	// 而 ruleTarget 那边又按"末尾是 no-resolve"匹配不上，
	// 两处一错，规则就悄悄指向了一个不存在的分组。
	index := len(parts) - 1
	for index > 1 && strings.EqualFold(strings.TrimSpace(parts[index]), "no-resolve") {
		index--
	}

	if strings.TrimSpace(parts[index]) != oldTarget {
		return rule
	}

	// 只替换那一段的内容，保留原有的空格风格
	parts[index] = strings.Replace(parts[index], oldTarget, newTarget, 1)

	return strings.Join(parts, ",")
}

// ruleTarget 取出规则的策略名。
//
// Clash 规则的多种写法都要支持：
//
//	DOMAIN-SUFFIX,example.com,PROXY
//	MATCH,PROXY
//	RULE-SET,foo,PROXY,no-resolve
//
// ⚠️ **不能简单取最后一段**：`no-resolve` 是修饰符，会跟在策略名后面。
// 早先的实现取最后一段，于是 `RULE-SET,x,故障转移,no-resolve` 这种规则在
// "删分组/改分组名"时匹配不上 —— 被删的分组还留在规则里，
// mihomo 直接拒绝启动：
//
//	rules[7] [GEOIP,CN,故障转移,no-resolve] error: proxy [故障转移] not found
//
// 与"分组成员漏摘引用"是同一类错误（悬空引用），症状也一样：
// 用户只看到"代理内核启动失败"。
func ruleTarget(rule string) string {
	parts := splitTopLevel(rule, ',')
	if len(parts) < 2 {
		return ""
	}

	// 从尾部剥掉修饰符。只认 no-resolve —— 它是 Clash 里唯一会跟在
	// 策略名后面的标记；多剥会让形如 `MATCH,no-resolve`（分组名恰好叫这个）
	// 的怪配置被误判。
	for len(parts) > 2 {
		if strings.EqualFold(strings.TrimSpace(parts[len(parts)-1]), "no-resolve") {
			parts = parts[:len(parts)-1]

			continue
		}

		break
	}

	return strings.TrimSpace(parts[len(parts)-1])
}

// splitTopLevel 按分隔符切分，跳过引号内与括号内的分隔符。
//
// 需要它是因为规则里可能出现带逗号的引号串（如 RULE-SET 的名字），
// 直接 strings.Split 会切错。
func splitTopLevel(text string, delimiter byte) []string {
	var parts []string
	var buffer strings.Builder
	depth := 0
	var quote byte

	for index := 0; index < len(text); index++ {
		character := text[index]

		if quote != 0 {
			buffer.WriteByte(character)
			if character == '\\' && quote == '"' && index+1 < len(text) {
				index++
				buffer.WriteByte(text[index])

				continue
			}
			if character == quote {
				quote = 0
			}

			continue
		}

		switch character {
		case '"', '\'':
			quote = character
		case '[', '{', '(':
			depth++
		case ']', '}', ')':
			depth--
		}

		if character == delimiter && depth == 0 {
			parts = append(parts, buffer.String())
			buffer.Reset()

			continue
		}

		buffer.WriteByte(character)
	}

	parts = append(parts, buffer.String())

	return parts
}

/* ------------------------------------------------------------------ YAML 辅助 */

// mappingValue 在一个映射节点里按键取值，取不到返回 nil。
func mappingValue(node *yaml.Node, key string) *yaml.Node {
	if node == nil || node.Kind != yaml.MappingNode {
		return nil
	}

	for index := 0; index+1 < len(node.Content); index += 2 {
		if node.Content[index].Value == key {
			return node.Content[index+1]
		}
	}

	return nil
}

// setMappingValue 设置映射里的一个键；键不存在时追加。
//
// 追加而不是丢弃是有意的：`name` 字段理论上一定存在，但上游配置格式各异，
// 万一缺失，用"加一个"比"静默什么都不做"更符合预期。
func setMappingValue(node *yaml.Node, key, value string) {
	if node == nil || node.Kind != yaml.MappingNode {
		return
	}

	for index := 0; index+1 < len(node.Content); index += 2 {
		if node.Content[index].Value == key {
			holder := node.Content[index+1]
			holder.Value = value
			holder.Tag = "!!str"
			// 清掉显式风格：值改了但风格留着的话，
			// 可能序列化出一个类型不对的标量。
			holder.Style = 0

			return
		}
	}

	node.Content = append(node.Content,
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key},
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: value},
	)
}

func scalarOf(node *yaml.Node) string {
	if node == nil {
		return ""
	}

	return node.Value
}

// encodeDocument 序列化回 YAML。
//
// 不直接改原始文本而是重新序列化，是为了让"改写"这件事只有一处实现 ——
// 现有 PHP 逐行改文本，于是要同时维护"行内数组"和"块数组"两条路径，
// 两条都各自有 bug。走节点树就只有一条路径。
func encodeDocument(document *yaml.Node) (string, error) {
	var builder strings.Builder

	encoder := yaml.NewEncoder(&builder)
	// 缩进 2 空格：mihomo 官方示例与绝大多数机场订阅都是 2 空格。
	// 用 4 会让输出看起来与用户预期不同（虽然功能一样）。
	encoder.SetIndent(2)

	if err := encoder.Encode(document.Content[0]); err != nil {
		return "", fmt.Errorf("clashcfg: 无法序列化改写后的配置：%w", err)
	}
	if err := encoder.Close(); err != nil {
		return "", fmt.Errorf("clashcfg: 无法完成序列化：%w", err)
	}

	return builder.String(), nil
}

func sortedKeys[V any](source map[string]V) []string {
	keys := make([]string, 0, len(source))
	for key := range source {
		keys = append(keys, key)
	}
	// 用简单的插入排序：规则数量是个位数，而这样可以避免为一个小函数
	// 引入 sort 包并写三行比较器。
	for i := 1; i < len(keys); i++ {
		for j := i; j > 0 && keys[j] < keys[j-1]; j-- {
			keys[j], keys[j-1] = keys[j-1], keys[j]
		}
	}

	return keys
}

// normalizeRewriteOptions 清理输入：去空白、丢掉空项、去重。
//
// 与现有 PHP 的 `ProxyFilter::apply()` 开头那段一一对应。
// 不做这一步的话，站长在后台表单里留下的空行会变成"匹配空串"的规则，
// 而空串是任何字符串的子串 —— 于是**所有节点都被删除**。
func normalizeRewriteOptions(options RewriteOptions) RewriteOptions {
	cleaned := RewriteOptions{
		GroupRenames:   map[string]string{},
		NodeNameRules:  map[string]string{},
		ServerRewrites: map[string]string{},
		RewriteHosts:   options.RewriteHosts,
	}

	for _, pattern := range options.ExcludedProxies {
		if trimmed := strings.TrimSpace(pattern); trimmed != "" {
			cleaned.ExcludedProxies = append(cleaned.ExcludedProxies, trimmed)
		}
	}

	seen := map[string]bool{}
	for _, name := range options.DeletedGroups {
		trimmed := strings.TrimSpace(name)
		if trimmed == "" || seen[trimmed] {
			continue
		}
		seen[trimmed] = true
		cleaned.DeletedGroups = append(cleaned.DeletedGroups, trimmed)
	}

	cleaned.NodeNamePrefix = strings.TrimSpace(options.NodeNamePrefix)
	cleaned.NodeNameSuffix = strings.TrimSpace(options.NodeNameSuffix)

	for oldName, newName := range options.GroupRenames {
		oldTrimmed := strings.TrimSpace(oldName)
		newTrimmed := strings.TrimSpace(newName)
		// 改成同名不算改名，留着只会让成员列表修正多做一次无用功
		if oldTrimmed != "" && newTrimmed != "" && oldTrimmed != newTrimmed {
			cleaned.GroupRenames[oldTrimmed] = newTrimmed
		}
	}

	for oldText, newText := range options.NodeNameRules {
		if oldText != "" {
			cleaned.NodeNameRules[oldText] = newText
		}
	}

	for oldHost, newHost := range options.ServerRewrites {
		oldTrimmed := strings.TrimSpace(oldHost)
		newTrimmed := strings.TrimSpace(newHost)
		if oldTrimmed != "" && newTrimmed != "" {
			cleaned.ServerRewrites[oldTrimmed] = newTrimmed
		}
	}

	return cleaned
}
