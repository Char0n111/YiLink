package clashcfg_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/cupzz/cncp-server/internal/clashcfg"
)

// ===========================================================================
// 这是整个重写里最重要的一条测试
// ===========================================================================
// 它把 Go 实现与**现有 PHP 实现**放在同一份输入上跑，然后比对结果。
//
// 为什么不手写期望值：手写等于"我读代码理解了行为，再把我的理解写成断言"。
// 一旦理解错了，测试会忠实地把错误固化下来，而且是绿色的 —— 比没有测试更糟。
//
// 期望值由 `clash-sub-panel/tests/gen_rewrite_expected.php` 用**真实的
// ProxyFilter.php** 跑出来（见 testdata/expected.json）。测的因此是
// "Go 与 PHP 行为一致"这个真正重要的事实：用户手上的客户端连的是新服务端，
// 只要两侧行为一致，切换就不会被察觉。
//
// 比对是**语义级**的，不是逐字符：
//   - PHP 逐行改文本，Go 用 yaml.v3 重新序列化，格式（缩进/引号风格）必然不同
//   - 逐字符比对会永远失败，而且失败原因与"行为对不对"无关
//   - 所以两边都解析成结构再比：节点名列表、节点→服务器映射、
//     分组（名字/类型/成员）、规则列表

type phpExpected struct {
	Note           string `json:"note"`
	RemovedProxies int    `json:"removedProxies"`
	Rewritten      string `json:"rewritten"`
	Options        struct {
		Excluded      []string          `json:"excluded"`
		GroupRenames  map[string]string `json:"groupRenames"`
		DeletedGroups []string          `json:"deletedGroups"`
		NodeName      struct {
			Prefix       string            `json:"prefix"`
			Suffix       string            `json:"suffix"`
			Rules        map[string]string `json:"rules"`
			Servers      map[string]string `json:"servers"`
			RewriteHosts bool              `json:"rewrite_hosts"`
		} `json:"nodeName"`
	} `json:"options"`
}

// parsedConfig 是从 YAML 里抽出来的、用于比对的结构。
type parsedConfig struct {
	ProxyNames []string
	ProxyField map[string]map[string]string // 节点名 → {字段: 值}
	Groups     []groupShape
	Rules      []string
}

type groupShape struct {
	Name    string
	Type    string
	Members []string
}

func testdataPath(t *testing.T, name string) string {
	t.Helper()

	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("无法定位测试文件")
	}

	return filepath.Join(filepath.Dir(file), "testdata", name)
}

func loadExpected(t *testing.T) *phpExpected {
	t.Helper()

	raw, err := os.ReadFile(testdataPath(t, "expected.json"))
	if err != nil {
		t.Fatalf("读取 expected.json 失败：%v\n（用 php clash-sub-panel/tests/gen_rewrite_expected.php 生成）", err)
	}

	var expected phpExpected
	if err := json.Unmarshal(raw, &expected); err != nil {
		t.Fatalf("解析 expected.json 失败：%v", err)
	}

	return &expected
}

// parseConfig 把一份 Clash YAML 抽成可比较的结构。
func parseConfig(t *testing.T, body string) parsedConfig {
	t.Helper()

	var document yaml.Node
	if err := yaml.Unmarshal([]byte(body), &document); err != nil {
		t.Fatalf("解析 YAML 失败：%v", err)
	}
	if document.Kind != yaml.DocumentNode || len(document.Content) == 0 {
		t.Fatal("YAML 解析结果为空")
	}

	root := document.Content[0]
	result := parsedConfig{ProxyField: map[string]map[string]string{}}

	// ------------------------------------------------------------ proxies
	if proxies := mapValue(root, "proxies"); proxies != nil && proxies.Kind == yaml.SequenceNode {
		for _, item := range proxies.Content {
			if item.Kind != yaml.MappingNode {
				continue
			}
			name := scalarValue(mapValue(item, "name"))
			result.ProxyNames = append(result.ProxyNames, name)

			fields := map[string]string{}
			for index := 0; index+1 < len(item.Content); index += 2 {
				fields[item.Content[index].Value] = scalarValue(item.Content[index+1])
			}
			result.ProxyField[name] = fields
		}
	}

	// ------------------------------------------------------- proxy-groups
	if groups := mapValue(root, "proxy-groups"); groups != nil && groups.Kind == yaml.SequenceNode {
		for _, item := range groups.Content {
			if item.Kind != yaml.MappingNode {
				continue
			}
			group := groupShape{
				Name: scalarValue(mapValue(item, "name")),
				Type: scalarValue(mapValue(item, "type")),
			}

			if members := mapValue(item, "proxies"); members != nil && members.Kind == yaml.SequenceNode {
				for _, member := range members.Content {
					group.Members = append(group.Members, scalarValue(member))
				}
			}
			result.Groups = append(result.Groups, group)
		}
	}

	// -------------------------------------------------------------- rules
	if rules := mapValue(root, "rules"); rules != nil && rules.Kind == yaml.SequenceNode {
		for _, rule := range rules.Content {
			result.Rules = append(result.Rules, scalarValue(rule))
		}
	}

	return result
}

func mapValue(node *yaml.Node, key string) *yaml.Node {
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

func scalarValue(node *yaml.Node) string {
	if node == nil {
		return ""
	}

	return node.Value
}

// TestRewriteMatchesPHP 是核心断言：Go 的改写结果必须与 PHP 语义一致。
func TestRewriteMatchesPHP(t *testing.T) {
	expected := loadExpected(t)

	fixture, err := os.ReadFile(testdataPath(t, "fixture.yaml"))
	if err != nil {
		t.Fatalf("读取 fixture.yaml 失败：%v", err)
	}

	options := clashcfg.RewriteOptions{
		ExcludedProxies: expected.Options.Excluded,
		GroupRenames:    expected.Options.GroupRenames,
		DeletedGroups:   expected.Options.DeletedGroups,
		NodeNamePrefix:  expected.Options.NodeName.Prefix,
		NodeNameSuffix:  expected.Options.NodeName.Suffix,
		NodeNameRules:   expected.Options.NodeName.Rules,
		ServerRewrites:  expected.Options.NodeName.Servers,
		RewriteHosts:    expected.Options.NodeName.RewriteHosts,
	}

	actualBody, actualResult, err := clashcfg.ApplyRewrite(string(fixture), options)
	if err != nil {
		t.Fatalf("Go 改写失败：%v", err)
	}

	want := parseConfig(t, expected.Rewritten)
	got := parseConfig(t, actualBody)

	t.Run("移除的节点数一致", func(t *testing.T) {
		if actualResult.RemovedProxies != expected.RemovedProxies {
			t.Errorf("移除节点数：PHP %d，Go %d", expected.RemovedProxies, actualResult.RemovedProxies)
		}
	})

	t.Run("保留下来的节点名与顺序一致", func(t *testing.T) {
		// 顺序也要一致：客户端按顺序渲染节点下拉框，
		// 顺序变了用户会以为节点被换过。
		if !reflect.DeepEqual(want.ProxyNames, got.ProxyNames) {
			t.Errorf("节点名列表不一致\n  PHP: %q\n  Go : %q", want.ProxyNames, got.ProxyNames)
		}
	})

	t.Run("每个节点的服务器地址一致", func(t *testing.T) {
		for _, name := range want.ProxyNames {
			wantFields, ok := want.ProxyField[name]
			if !ok {
				continue
			}
			gotFields, ok := got.ProxyField[name]
			if !ok {
				t.Errorf("Go 结果里缺少节点 %q", name)

				continue
			}

			// 逐个字段比，才能报出"是哪个字段错了"而不是笼统"节点不同"
			for _, field := range []string{"server", "servername", "sni", "host", "port", "type"} {
				wantValue, wantHas := wantFields[field]
				gotValue, gotHas := gotFields[field]
				if wantHas != gotHas {
					t.Errorf("节点 %q 的字段 %q 存在性不一致：PHP=%v Go=%v", name, field, wantHas, gotHas)

					continue
				}
				if wantValue != gotValue {
					t.Errorf("节点 %q 的 %s 不一致：PHP=%q Go=%q", name, field, wantValue, gotValue)
				}
			}
		}
	})

	t.Run("分组的名字、类型、成员一致", func(t *testing.T) {
		if len(want.Groups) != len(got.Groups) {
			t.Fatalf("分组数量不一致：PHP %d 个，Go %d 个\n  PHP: %v\n  Go : %v",
				len(want.Groups), len(got.Groups), groupNames(want.Groups), groupNames(got.Groups))
		}

		for index := range want.Groups {
			wantGroup := want.Groups[index]
			gotGroup := got.Groups[index]

			if wantGroup.Name != gotGroup.Name {
				t.Errorf("第 %d 个分组名不一致：PHP=%q Go=%q", index, wantGroup.Name, gotGroup.Name)
			}
			if wantGroup.Type != gotGroup.Type {
				t.Errorf("分组 %q 的类型不一致：PHP=%q Go=%q", wantGroup.Name, wantGroup.Type, gotGroup.Type)
			}
			// 成员列表必须**连顺序都一致**：mihomo 用第一个可用成员做默认选择，
			// 顺序变了会改变默认走哪个节点。
			if !reflect.DeepEqual(wantGroup.Members, gotGroup.Members) {
				t.Errorf("分组 %q 的成员不一致\n  PHP: %q\n  Go : %q",
					wantGroup.Name, wantGroup.Members, gotGroup.Members)
			}
		}
	})

	t.Run("规则列表一致（含分组改名后的策略名）", func(t *testing.T) {
		if !reflect.DeepEqual(want.Rules, got.Rules) {
			t.Errorf("规则不一致\n  PHP: %q\n  Go : %q", want.Rules, got.Rules)
		}
	})
}

// TestRewriteIsDeterministic 确认同一份输入多次运行结果完全相同。
//
// 为什么值得单独测：Go 的 map 遍历顺序是**随机**的，而改名规则、分组改名、
// 地址替换都是 map。任何一处直接遍历 map，同一份配置就会产生不同的输出 ——
// 后果是 configHash 每次都变，**客户端每次启动都重新拉一次配置**，
// 而且这种问题在单次测试里完全看不出来（第一次跑总是"对的"）。
func TestRewriteIsDeterministic(t *testing.T) {
	expected := loadExpected(t)

	fixture, err := os.ReadFile(testdataPath(t, "fixture.yaml"))
	if err != nil {
		t.Fatalf("读取 fixture.yaml 失败：%v", err)
	}

	options := clashcfg.RewriteOptions{
		ExcludedProxies: expected.Options.Excluded,
		GroupRenames:    expected.Options.GroupRenames,
		DeletedGroups:   expected.Options.DeletedGroups,
		NodeNamePrefix:  expected.Options.NodeName.Prefix,
		NodeNameSuffix:  expected.Options.NodeName.Suffix,
		NodeNameRules:   expected.Options.NodeName.Rules,
		ServerRewrites:  expected.Options.NodeName.Servers,
		RewriteHosts:    expected.Options.NodeName.RewriteHosts,
	}

	first, _, err := clashcfg.ApplyRewrite(string(fixture), options)
	if err != nil {
		t.Fatalf("第一次改写失败：%v", err)
	}

	// 跑多次：map 顺序随机化需要多次尝试才容易暴露
	for attempt := 2; attempt <= 12; attempt++ {
		next, _, err := clashcfg.ApplyRewrite(string(fixture), options)
		if err != nil {
			t.Fatalf("第 %d 次改写失败：%v", attempt, err)
		}
		if next != first {
			t.Fatalf("第 %d 次的结果与第一次不同 —— 存在 map 顺序依赖，会让 configHash 不稳定",
				attempt)
		}
	}
}

// TestRewriteEmptyOptionsReturnsInput 确认无改写时**原样返回**。
//
// 这条保护的是 configHash 的稳定性：没有任何改写规则时若还走一遍
// 解析-序列化，格式会被规范化，于是 hash 变化、客户端平白重新拉一次配置。
// ===========================================================================
// 删掉一个分组，必须同时摘掉别的分组里对它的引用
// ===========================================================================
// 线上真出过一次，整条链路是：
//  1. 改写档案里配了「删除分组：故障转移」；
//  2. 上游配置里还有别的分组（例如「良心云」）把「故障转移」列在自己的
//     proxies 里；
//  3. 只删定义、不删引用 → mihomo 直接 fatal：
//     Parse config error: proxy group[1]: 良心云: '故障转移' not found
//  4. 这句话只在**内核的 stderr** 里，而客户端出于"不让配置片段进日志"
//     的考虑丢弃了内核输出 —— 用户只看到"代理内核启动失败"，
//     既没法自救，站长也查不出原因。
//
// 所以这条测试钉住的是"输出里不能有任何悬空引用"。
func TestDeletedGroupReferencesAreRemoved(t *testing.T) {
	body := `
proxies:
  - {name: "香港 01", type: ss, server: hk1.example.com, port: 443, cipher: aes-256-gcm, password: p}
  - {name: "日本 01", type: ss, server: jp1.example.com, port: 443, cipher: aes-256-gcm, password: p}
proxy-groups:
  - {name: "故障转移", type: fallback, proxies: ["香港 01", "日本 01"]}
  - {name: "良心云", type: select, proxies: ["故障转移", "香港 01", DIRECT]}
  - {name: "节点选择", type: select, proxies: ["良心云", "故障转移", DIRECT]}
rules:
  - "MATCH,故障转移"
  - "GEOIP,CN,DIRECT"
`

	rewritten, result, err := clashcfg.ApplyRewrite(body, clashcfg.RewriteOptions{
		DeletedGroups: []string{"故障转移"},
	})
	if err != nil {
		t.Fatalf("改写失败：%v", err)
	}
	if result.RemovedGroups != 1 {
		t.Errorf("应当删掉 1 个分组，实际 %d", result.RemovedGroups)
	}

	parsed := parseConfig(t, rewritten)

	// 1) 定义没了
	for _, group := range parsed.Groups {
		if group.Name == "故障转移" {
			t.Error("被删除的分组不该还留在配置里")
		}
	}

	// 2) 引用也没了 —— 这是真正让内核起不来的那一步
	for _, group := range parsed.Groups {
		for _, member := range group.Members {
			if member == "故障转移" {
				t.Errorf("分组 %q 里还留着对已删除分组的引用 %q —— "+
					"mihomo 会 fatal 退出，客户端只会显示「代理内核启动失败」",
					group.Name, member)
			}
		}
	}

	// 3) 规则里指向它的那条被删掉了（否则同样起不来）
	for _, rule := range parsed.Rules {
		if strings.Contains(rule, "故障转移") {
			t.Errorf("规则里还指向已删除的分组：%q", rule)
		}
	}

	// 4) 没被牵连的分组保持原样
	var selectGroup *groupShape
	for i := range parsed.Groups {
		if parsed.Groups[i].Name == "节点选择" {
			selectGroup = &parsed.Groups[i]
		}
	}
	if selectGroup == nil {
		t.Fatal("「节点选择」分组不该被删掉")
	}
	if len(selectGroup.Members) != 2 {
		t.Errorf("「节点选择」应当只剩 2 个成员，实际 %v", selectGroup.Members)
	}
}

// TestRewrittenConfigHasNoDanglingReferences 是对上面那个 bug 的通用防线。
//
// 不管是删分组、改分组名，还是删节点，最终产物都必须能通过"引用完整性"检查 ——
// 这正是 ApplyRewrite 内部的最后一道闸在拦的东西。
func TestRewrittenConfigHasNoDanglingReferences(t *testing.T) {
	body := `
proxies:
  - {name: "香港 01", type: ss, server: hk1.example.com, port: 443, cipher: aes-256-gcm, password: p}
  - {name: "流量 剩 10G", type: ss, server: info.example.com, port: 443, cipher: aes-256-gcm, password: p}
proxy-groups:
  - {name: "故障转移", type: fallback, proxies: ["香港 01"]}
  - {name: "良心云", type: select, proxies: ["故障转移", "香港 01", "流量 剩 10G", DIRECT]}
rules:
  - "MATCH,良心云"
`

	cases := []struct {
		name    string
		options clashcfg.RewriteOptions
	}{
		{"删分组", clashcfg.RewriteOptions{DeletedGroups: []string{"故障转移"}}},
		{"删节点", clashcfg.RewriteOptions{ExcludedProxies: []string{"流量*"}}},
		{"删分组+删节点", clashcfg.RewriteOptions{
			DeletedGroups:   []string{"故障转移"},
			ExcludedProxies: []string{"流量*"},
		}},
		{"分组改名", clashcfg.RewriteOptions{
			GroupRenames: map[string]string{"故障转移": "备用组"},
		}},
		{"改名+删节点", clashcfg.RewriteOptions{
			GroupRenames:    map[string]string{"故障转移": "备用组"},
			ExcludedProxies: []string{"流量*"},
		}},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			rewritten, _, err := clashcfg.ApplyRewrite(body, testCase.options)
			if err != nil {
				t.Fatalf("改写失败：%v", err)
			}

			parsed := parseConfig(t, rewritten)

			known := map[string]bool{"DIRECT": true, "REJECT": true}
			for _, name := range parsed.ProxyNames {
				known[name] = true
			}
			for _, group := range parsed.Groups {
				known[group.Name] = true
			}

			for _, group := range parsed.Groups {
				for _, member := range group.Members {
					if !known[member] {
						t.Errorf("分组 %q 引用了不存在的名字 %q —— mihomo 会拒绝启动",
							group.Name, member)
					}
				}
			}
		})
	}
}

// TestRuleWithNoResolveModifier 钉住策略名解析要跳过尾部修饰符。
//
// `RULE-SET,...,PROXY,no-resolve` 是合法写法。如果解析时取了最后一段，
// 拿到的就是 "no-resolve" —— 于是"删分组"匹配不上，被删的分组留在规则里，
// mihomo 拒绝启动（rules[N] error: proxy [X] not found）。
func TestRuleWithNoResolveModifier(t *testing.T) {
	body := `
proxies:
  - {name: "香港 01", type: ss, server: hk1.example.com, port: 443, cipher: aes-256-gcm, password: p}
proxy-groups:
  - {name: "故障转移", type: fallback, proxies: ["香港 01"]}
  - {name: "良心云", type: select, proxies: ["故障转移", "香港 01", DIRECT]}
rules:
  - "GEOIP,CN,故障转移,no-resolve"
  - "DOMAIN-SUFFIX,example.com,故障转移"
  - "MATCH,良心云"
`

	rewritten, _, err := clashcfg.ApplyRewrite(body, clashcfg.RewriteOptions{
		DeletedGroups: []string{"故障转移"},
	})
	if err != nil {
		t.Fatalf("改写失败：%v", err)
	}

	parsed := parseConfig(t, rewritten)

	if len(parsed.Rules) != 1 {
		t.Fatalf("两条指向已删除分组的规则都该被删掉，只剩 MATCH，实际 %v", parsed.Rules)
	}
	if parsed.Rules[0] != "MATCH,良心云" {
		t.Errorf("剩下的规则应当是 MATCH,良心云，实际 %q", parsed.Rules[0])
	}

	for _, rule := range parsed.Rules {
		if strings.Contains(rule, "故障转移") {
			t.Errorf("规则仍指向已删除的分组：%q", rule)
		}
	}
}

// TestRuleRenamedGroupWithNoResolveModifier 验证改名也会同步到带修饰符的规则。
func TestRuleRenamedGroupWithNoResolveModifier(t *testing.T) {
	body := `
proxies:
  - {name: "香港 01", type: ss, server: hk1.example.com, port: 443, cipher: aes-256-gcm, password: p}
proxy-groups:
  - {name: "良心云", type: select, proxies: ["香港 01", DIRECT]}
rules:
  - "GEOIP,CN,良心云,no-resolve"
`

	rewritten, _, err := clashcfg.ApplyRewrite(body, clashcfg.RewriteOptions{
		GroupRenames: map[string]string{"良心云": "cupzz Cloud"},
	})
	if err != nil {
		t.Fatalf("改写失败：%v", err)
	}

	parsed := parseConfig(t, rewritten)
	if len(parsed.Rules) != 1 {
		t.Fatalf("规则数量不该变，实际 %v", parsed.Rules)
	}
	if parsed.Rules[0] != "GEOIP,CN,cupzz Cloud,no-resolve" {
		t.Errorf("规则里的分组名应当已被改名且保留修饰符，实际 %q", parsed.Rules[0])
	}
}

func TestRewriteEmptyOptionsReturnsInput(t *testing.T) {
	fixture, err := os.ReadFile(testdataPath(t, "fixture.yaml"))
	if err != nil {
		t.Fatalf("读取 fixture.yaml 失败：%v", err)
	}

	body := string(fixture)

	result, outcome, err := clashcfg.ApplyRewrite(body, clashcfg.RewriteOptions{})
	if err != nil {
		t.Fatalf("空选项不应失败：%v", err)
	}
	if result != body {
		t.Error("空选项时配置应原样返回，实际内容被改动了")
	}
	if outcome.RemovedProxies != 0 {
		t.Errorf("空选项不该移除节点，实际移除 %d 个", outcome.RemovedProxies)
	}
}

// TestGlobDoesNotTreatDotsAsWildcards 钉住通配符转正则时先 QuoteMeta 的行为。
//
// 不先转义的话，站长写的 `hk1.example.com` 里的 `.` 会被当成"任意字符"，
// 于是 `hk1xexample.com` 也会命中 —— 表现为"莫名其妙把别的节点也改了"，
// 而且不会有任何报错。
func TestGlobDoesNotTreatDotsAsWildcards(t *testing.T) {
	body := `proxies:
  - name: exact
    type: ss
    server: hk1.example.com
    port: 443
  - name: decoy
    type: ss
    server: hk1xexample.com
    port: 443
  - name: wildcard
    type: ss
    server: a.example.com
    port: 443
`

	rewritten, _, err := clashcfg.ApplyRewrite(body, clashcfg.RewriteOptions{
		ServerRewrites: map[string]string{
			"hk1.example.com": "node1.mydomain.com",
		},
	})
	if err != nil {
		t.Fatalf("改写失败：%v", err)
	}

	config := parseConfig(t, rewritten)

	if got := config.ProxyField["exact"]["server"]; got != "node1.mydomain.com" {
		t.Errorf("精确匹配的地址应被改写，实际 %q", got)
	}
	// 这一条是关键：`.` 不能被当成通配符
	if got := config.ProxyField["decoy"]["server"]; got != "hk1xexample.com" {
		t.Errorf("`hk1.example.com` 不该匹配到 `hk1xexample.com`，实际被改成了 %q", got)
	}
	if got := config.ProxyField["wildcard"]["server"]; got != "a.example.com" {
		t.Errorf("不相关的地址不该被改动，实际 %q", got)
	}
}

// TestExcludedPatternsSemantics 钉住排除名单的两种匹配方式。
func TestExcludedPatternsSemantics(t *testing.T) {
	body := `proxies:
  - {name: "香港 01", type: ss, server: a.com, port: 443}
  - {name: "香港 02", type: ss, server: b.com, port: 443}
  - {name: "剩余流量：100GB", type: ss, server: c.com, port: 443}
  - {name: "过期 剩余 3 天", type: ss, server: d.com, port: 443}
  - {name: "美国 01", type: ss, server: e.com, port: 443}
`

	// 前者是不带通配符的**子串**匹配，后者是通配符匹配
	rewritten, outcome, err := clashcfg.ApplyRewrite(body, clashcfg.RewriteOptions{
		ExcludedProxies: []string{"过期", "*流量*"},
	})
	if err != nil {
		t.Fatalf("改写失败：%v", err)
	}

	config := parseConfig(t, rewritten)

	want := []string{"香港 01", "香港 02", "美国 01"}
	if !reflect.DeepEqual(want, config.ProxyNames) {
		t.Errorf("排除结果不对\n  want: %q\n  got : %q", want, config.ProxyNames)
	}
	if outcome.RemovedProxies != 2 {
		t.Errorf("应移除 2 个节点，实际 %d", outcome.RemovedProxies)
	}
}

func groupNames(groups []groupShape) []string {
	names := make([]string, 0, len(groups))
	for _, group := range groups {
		names = append(names, group.Name)
	}
	sort.Strings(names)

	return names
}
