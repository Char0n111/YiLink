package clashcfg_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/cupzz/cncp-server/internal/clashcfg"
)

// ===========================================================================
// 节点选择 / 模式切换的差分测试
// ===========================================================================
// 与 rewrite_test.go 同样的思路：期望值由**现有 PHP 实现**产出
// （见 clash-sub-panel/tests/gen_selection_expected.php），Go 必须与之行为一致。
//
// 基准刻意镜像了 `ClientApi::config()` 的流程，而不是直接调
// `ConfigSelector::apply()`。这个区别很关键 —— 第一版基准直接调 apply()，
// 结果 8 个场景"全部接受"，包括非法模式、白名单外的节点名、含换行的节点名。
// 因为 **apply() 自己不校验**，校验在 ClientApi 那一层。
// 以 apply() 为准会把"校验"整层测丢，而这层恰恰是安全关键。

type selectionExpected struct {
	ProxyNames []string `json:"proxyNames"`
	Cases      []struct {
		Label       string  `json:"label"`
		Node        string  `json:"node"`
		Mode        string  `json:"mode"`
		AppliedNode string  `json:"appliedNode"`
		AppliedMode string  `json:"appliedMode"`
		Result      *string `json:"result"`
		Error       *string `json:"error"`
	} `json:"cases"`
}

func loadSelectionExpected(t *testing.T) *selectionExpected {
	t.Helper()

	raw, err := os.ReadFile(testdataPath(t, "selection_expected.json"))
	if err != nil {
		t.Fatalf("读取 selection_expected.json 失败：%v\n"+
			"（用 php clash-sub-panel/tests/gen_selection_expected.php 生成）", err)
	}

	var expected selectionExpected
	if err := json.Unmarshal(raw, &expected); err != nil {
		t.Fatalf("解析 selection_expected.json 失败：%v", err)
	}

	return &expected
}

// knownDivergences 记录**已知且有意**与 PHP 不同的场景。
//
// ===========================================================================
// 为什么不复制这两个 bug
// ===========================================================================
// 重写的目标是"保留功能"，不是"保留缺陷"。这两条都是现有实现的真实 bug，
// 复制它们等于把已经坏掉的东西继续交付给用户。但分歧**必须显式写下来**，
// 否则测试红了以后没人知道是"新引入的问题"还是"已知的有意差异" ——
// 那种情况下最可能发生的事是有人把断言改成迁就 PHP，把 bug 又搬回来。
//
// 每条都注明：PHP 的行为、Go 的行为、以及为什么 Go 是对的。
var knownDivergences = map[string]string{
	"select-node-partial": "PHP 的行内数组正则 `\\[([^\\]]*)\\]` 会在节点名里的 " +
		"`]` 处提前结束匹配（如 `香港 02 [倍率 2.0]`）。于是**行内写法**的分组里，" +
		"排在那个 `]` 之后的节点永远选不上 —— 节点选择在这个组上静默失效。" +
		"块式写法的分组不受影响，所以症状是「有的组能选、有的组不能」，极难排查。" +
		"Go 走 YAML 节点树，没有这个问题。",

	"global-with-node": "同上一条：本次选择指向的节点在行内分组里排在 `]` 之后，" +
		"PHP 没能把它提到首位。",

	"global-no-node": "PHP 的 firstUsableTarget 用 `(.+?)\\s*[,}]\\s*$` 匹配分组名，" +
		"要求同一行末尾有 `,` 或 `}` —— 这只在**行内写法** `- { name: X, ... }` 下成立。" +
		"块式写法 `- name: \"节点选择\"` 行尾是引号，永远匹配不上，" +
		"于是退回第一个**节点名**。文档说该返回「第一个含节点的组」。" +
		"后果：全局模式的 MATCH 指向一个具体节点而不是分组，" +
		"绕过了分组上的 url-test / 故障转移。Go 按文档语义返回分组名。",
}

// TestSelectionMatchesPHP 逐场景比对 Go 与 PHP 的行为。
func TestSelectionMatchesPHP(t *testing.T) {
	expected := loadSelectionExpected(t)

	fixture, err := os.ReadFile(testdataPath(t, "fixture.yaml"))
	if err != nil {
		t.Fatalf("读取 fixture.yaml 失败：%v", err)
	}
	body := string(fixture)

	if len(expected.Cases) == 0 {
		t.Fatal("基准里没有任何场景")
	}

	t.Run("节点名列表与 PHP 一致", func(t *testing.T) {
		names, err := clashcfg.ProxyNames(body)
		if err != nil {
			t.Fatalf("取节点名失败：%v", err)
		}
		if !reflect.DeepEqual(expected.ProxyNames, names) {
			t.Errorf("节点名列表不一致\n  PHP: %q\n  Go : %q", expected.ProxyNames, names)
		}
	})

	for _, testCase := range expected.Cases {
		testCase := testCase

		t.Run(testCase.Label, func(t *testing.T) {
			outcome, err := clashcfg.ApplyClientSelection(body, testCase.Node, testCase.Mode)

			// ---------------------------------------------- 已知的、有意的分歧
			if reason, known := knownDivergences[testCase.Label]; known {
				t.Logf("已知分歧（Go 有意不同于 PHP）：%s", reason)

				if err != nil {
					t.Fatalf("即便是已知分歧场景，Go 也不该报错：%v", err)
				}
				// 分歧场景只断言"Go 确实按正确语义做了事"，
				// 不去比 PHP 的结果 —— 那份结果正是要修掉的东西。
				verifyCorrectBehaviour(t, testCase.Label, outcome)

				return
			}

			// ------------------------------------------------------ 拒绝场景
			if testCase.Error != nil {
				if err == nil {
					t.Fatalf("PHP 拒绝了但 Go 接受了（PHP 报：%s）", *testCase.Error)
				}

				// 错误文案不要求逐字一致（客户端只按错误码分支），
				// 但必须能被上层识别成"参数问题"→ HTTP 400，
				// 而不是"服务端故障"→ 500。
				if !clashcfg.IsSelectionInputError(err) {
					t.Errorf("拒绝原因应被识别为参数错误（400），实际：%v", err)
				}

				return
			}

			// ------------------------------------------------------ 接受场景
			if err != nil {
				t.Fatalf("PHP 接受了但 Go 拒绝了：%v", err)
			}

			if outcome.Node != testCase.AppliedNode {
				t.Errorf("生效节点不一致：PHP=%q Go=%q", testCase.AppliedNode, outcome.Node)
			}
			if outcome.Mode != testCase.AppliedMode {
				t.Errorf("生效模式不一致：PHP=%q Go=%q", testCase.AppliedMode, outcome.Mode)
			}

			if testCase.Result == nil {
				t.Fatal("基准里既没有 error 也没有 result")
			}

			// 完全没改动时必须是**逐字节相同**，不能只是"语义相同"。
			// 格式一变 configHash 就变，客户端会平白重拉配置。
			if testCase.AppliedNode == "" && testCase.AppliedMode != clashcfg.ModeGlobal {
				if outcome.Body != *testCase.Result {
					t.Error("无实际改动时应原样返回配置（逐字节），实际内容被重新序列化了")
				}

				return
			}

			// 有改动时比语义：PHP 逐行改文本、Go 走节点树，
			// 格式（引号风格、缩进）必然不同，逐字符比会永远失败。
			want := parseConfig(t, *testCase.Result)
			got := parseConfig(t, outcome.Body)

			if !reflect.DeepEqual(want.ProxyNames, got.ProxyNames) {
				t.Errorf("节点名列表不一致\n  PHP: %q\n  Go : %q", want.ProxyNames, got.ProxyNames)
			}
			if !reflect.DeepEqual(want.Rules, got.Rules) {
				t.Errorf("规则列表不一致\n  PHP: %q\n  Go : %q", want.Rules, got.Rules)
			}

			if len(want.Groups) != len(got.Groups) {
				t.Fatalf("分组数量不一致：PHP %d，Go %d", len(want.Groups), len(got.Groups))
			}
			for index := range want.Groups {
				// 组内**顺序**是这条测试的重点：把所选节点提到首位
				// 就是靠顺序实现的（Clash 的 `default` 会被客户端忽略）。
				if !reflect.DeepEqual(want.Groups[index].Members, got.Groups[index].Members) {
					t.Errorf("分组 %q 的成员顺序不一致\n  PHP: %q\n  Go : %q",
						want.Groups[index].Name, want.Groups[index].Members, got.Groups[index].Members)
				}
			}
		})
	}
}

// verifyCorrectBehaviour 对已知分歧场景断言 Go 的**正确**语义。
//
// 只断言"做对了什么"，不比对 PHP —— 这样即使将来有人重新生成基准，
// 这条断言依然成立，也就不会把 bug 搬回来。
func verifyCorrectBehaviour(t *testing.T, label string, outcome clashcfg.SelectionOutcome) {
	t.Helper()

	config := parseConfig(t, outcome.Body)

	switch label {
	case "select-node-partial":
		// 所选节点必须在**每个**含它的分组里排到首位，
		// 行内写法与块式写法一视同仁。
		selected := "美国 01 (流媒体)"
		checked := 0
		for _, group := range config.Groups {
			contains := false
			for _, member := range group.Members {
				if member == selected {
					contains = true

					break
				}
			}
			if !contains {
				continue
			}
			checked++
			if len(group.Members) == 0 || group.Members[0] != selected {
				t.Errorf("分组 %q 里所选节点应排首位，实际成员：%q", group.Name, group.Members)
			}
		}
		if checked < 2 {
			t.Errorf("所选节点本应出现在至少 2 个分组里（行内 + 块式各一），实际只出现在 %d 个", checked)
		}

	case "global-with-node":
		selected := "日本 01's 节点"
		if len(config.Rules) == 0 || config.Rules[0] != "MATCH,"+selected {
			t.Errorf("全局模式的 MATCH 应指向所选节点 %q，实际规则：%q", selected, config.Rules)
		}
		for _, group := range config.Groups {
			if len(group.Members) > 0 && group.Members[0] == selected {
				return
			}
		}
		t.Errorf("所选节点未被提到任何分组的首位")

	case "global-no-node":
		// 按文档语义：MATCH 应指向**第一个含节点的分组**，而不是第一个节点。
		if len(config.Rules) == 0 {
			t.Fatal("全局模式应插入 MATCH 规则")
		}
		target := strings.TrimPrefix(config.Rules[0], "MATCH,")
		if target == "" || config.Rules[0] == "MATCH," {
			t.Fatalf("MATCH 规则的目标为空：%q", config.Rules[0])
		}
		if target != "节点选择" {
			t.Errorf("MATCH 应指向第一个含节点的分组「节点选择」，实际指向 %q", target)
		}
	}
}

// TestSelectedNodeGoesFirst 直接把"提到首位"这条语义钉死。
//
// 差分测试已经覆盖了它，但那条测试依赖基准文件；这条用内联配置自证，
// 基准文件万一被误改，这里还会独立地失败。
func TestSelectedNodeGoesFirst(t *testing.T) {
	body := `proxies:
  - {name: A, type: ss, server: a.com, port: 443}
  - {name: B, type: ss, server: b.com, port: 443}
  - {name: C, type: ss, server: c.com, port: 443}
proxy-groups:
  - name: G1
    type: select
    proxies: [A, B, C]
  - name: G2
    type: select
    proxies: [C, A]
  - name: G3
    type: select
    proxies: [B, C]
rules:
  - MATCH,G1
`

	outcome, err := clashcfg.ApplyClientSelection(body, "C", "rule")
	if err != nil {
		t.Fatalf("选择节点失败：%v", err)
	}

	config := parseConfig(t, outcome.Body)

	wantMembers := map[string][]string{
		"G1": {"C", "A", "B"}, // C 被提到首位，其余保持相对顺序
		"G2": {"C", "A"},      // C 本来就在首位，不变
		"G3": {"C", "B"},      // C 被提到首位
	}

	for _, group := range config.Groups {
		want, ok := wantMembers[group.Name]
		if !ok {
			continue
		}
		if !reflect.DeepEqual(want, group.Members) {
			t.Errorf("分组 %s 成员应为 %q，实际 %q", group.Name, want, group.Members)
		}
	}

	// 成员集合不能被改变：用户选错也不该把节点弄丢
	for _, group := range config.Groups {
		if len(group.Members) != len(wantMembers[group.Name]) {
			t.Errorf("分组 %s 的成员数量变了：%q", group.Name, group.Members)
		}
	}
}

// TestGlobalModeInsertsMatchRule 钉住全局模式的实现方式。
//
// 全局模式**不是**把 `mode` 改成 `global`，而是往 rules 最前面插一条 MATCH。
// 原因：客户端协议强制配置里的 mode 永远是 rule（防止用户改配置绕过客户端），
// 所以 mode: global 会被覆盖掉；插规则则既可逆、又能与前置动作规则共存。
func TestGlobalModeInsertsMatchRule(t *testing.T) {
	body := `proxies:
  - {name: A, type: ss, server: a.com, port: 443}
  - {name: B, type: ss, server: b.com, port: 443}
proxy-groups:
  - name: G1
    type: select
    proxies: [A, B]
rules:
  - DOMAIN-SUFFIX,example.com,G1
  - MATCH,DIRECT
`

	outcome, err := clashcfg.ApplyClientSelection(body, "", "global")
	if err != nil {
		t.Fatalf("切换全局模式失败：%v", err)
	}

	config := parseConfig(t, outcome.Body)

	// 不选节点时，MATCH 应指向第一个**有成员的**组
	if len(config.Rules) == 0 || config.Rules[0] != "MATCH,G1" {
		t.Errorf("全局模式应在规则最前面插入 MATCH,G1，实际规则：%q", config.Rules)
	}
	// 原规则必须一条不动：这样切回规则模式时行为完全一致
	if len(config.Rules) != 3 {
		t.Errorf("原规则不该被删除，应有 3 条，实际 %d 条：%q", len(config.Rules), config.Rules)
	}
	if config.Rules[2] != "MATCH,DIRECT" {
		t.Errorf("原有规则被改动了：%q", config.Rules)
	}

	// 选了节点时，MATCH 指向该节点
	withNode, err := clashcfg.ApplyClientSelection(body, "B", "global")
	if err != nil {
		t.Fatalf("全局模式 + 选节点失败：%v", err)
	}
	nodeConfig := parseConfig(t, withNode.Body)
	if len(nodeConfig.Rules) == 0 || nodeConfig.Rules[0] != "MATCH,B" {
		t.Errorf("选了节点时 MATCH 应指向该节点，实际 %q", nodeConfig.Rules)
	}
}

// TestControlCharNodeNameRejected 钉住安全关键的一条：含控制字符的节点名必须被拒。
//
// 节点名最终会被写进 YAML。若直接信任客户端传来的字符串，
// 一个含 `\n` 的名字就能往配置里插行 —— 比如给自己加一个
// `external-controller`，从而拿到一个能改代理内核的控制口。
func TestControlCharNodeNameRejected(t *testing.T) {
	body := `proxies:
  - {name: A, type: ss, server: a.com, port: 443}
proxy-groups:
  - {name: G1, type: select, proxies: [A]}
`

	for _, evil := range []string{
		"A\ninjected: true",
		"A\r\ninjected: true",
		"A\x00B",
		"A\x7fB",
		"name:\n  external-controller: 0.0.0.0:9090",
	} {
		if _, err := clashcfg.ApplyClientSelection(body, evil, "rule"); err == nil {
			t.Errorf("含控制字符的节点名 %q 本应被拒绝", evil)
		}
	}
}

// TestNoParamsLeavesBodyUntouched 钉住 configHash 稳定性。
//
// 老客户端不带 node/mode 参数。这条路径必须**逐字节原样返回** ——
// 一旦经过解析-序列化，格式规范化会让 configHash 变化，
// 于是所有老客户端每次启动都重新拉一次配置。
func TestNoParamsLeavesBodyUntouched(t *testing.T) {
	fixture, err := os.ReadFile(testdataPath(t, "fixture.yaml"))
	if err != nil {
		t.Fatalf("读取 fixture.yaml 失败：%v", err)
	}
	body := string(fixture)

	for _, pair := range [][2]string{
		{"", ""},
		{"  ", "  "},
	} {
		outcome, err := clashcfg.ApplyClientSelection(body, pair[0], pair[1])
		if err != nil {
			t.Fatalf("空参数不该失败：%v", err)
		}
		if outcome.Body != body {
			t.Error("空参数时应逐字节原样返回配置，实际内容被改动了")
		}
	}
}

// ===========================================================================
// 清掉上游自带的信息节点
// ===========================================================================
// 上游订阅商会塞几条"假节点"当公告用，名字里带着**上游账号的**数字：
//
//	剩余流量：931.61 GB
//	距离下次重置剩余：8 天
//	套餐到期：2026-09-27
//
// 这些数字不是我们用户的（那是站长批发的额度、跟上游的结算日），
// 原样下发既误导用户，也等于把站长的成本结构摊开给所有人看。
// 而本站自己会注入两条用真实套餐数据算出来的信息节点，上游那几条永远多余。
func TestStripUpstreamInfoNodes(t *testing.T) {
	body := `proxies:
  - {name: "剩余流量：931.61 GB", type: vless, server: up.example.com, port: 443}
  - {name: "距离下次重置剩余：8 天", type: vless, server: up.example.com, port: 443}
  - {name: "套餐到期：2026-09-27", type: vless, server: up.example.com, port: 443}
  - {name: "香港 01", type: ss, server: hk1.example.com, port: 443}
  - {name: "日本 01", type: ss, server: jp1.example.com, port: 443}
proxy-groups:
  - {name: 良心云, type: select, proxies: ["剩余流量：931.61 GB", "距离下次重置剩余：8 天", "套餐到期：2026-09-27", "香港 01", "日本 01"]}
  - {name: 自动选择, type: url-test, proxies: ["距离下次重置剩余：8 天", "香港 01"]}
rules:
  - "MATCH,良心云"
`

	stripped, removed, err := clashcfg.StripProxiesMatching(
		body, []string{"流量", "重置", "到期"})
	if err != nil {
		t.Fatalf("清理失败：%v", err)
	}

	if len(removed) != 3 {
		t.Errorf("应当删掉 3 个上游信息节点，实际 %d：%v", len(removed), removed)
	}

	config := parseConfig(t, stripped)

	wantProxies := []string{"香港 01", "日本 01"}
	if !reflect.DeepEqual(wantProxies, config.ProxyNames) {
		t.Errorf("真实节点不该被误删\n  want: %q\n  got : %q", wantProxies, config.ProxyNames)
	}

	// 分组里的成员引用必须一起摘掉，否则 mihomo 会因为
	// "proxy group[0]: 良心云: '剩余流量：…' not found" 拒绝启动
	for _, group := range config.Groups {
		for _, member := range group.Members {
			for _, pattern := range []string{"流量", "重置", "到期"} {
				if strings.Contains(member, pattern) {
					t.Errorf("分组 %q 里还留着上游信息节点 %q", group.Name, member)
				}
			}
		}
	}

	if len(config.Groups) == 0 || len(config.Groups[0].Members) != 2 {
		t.Errorf("「良心云」应当只剩 2 个真实节点，实际 %v", groupNames(config.Groups))
	}
}

// TestStripUpstreamInfoNodesToleratesMissingProxies 验证"没有 proxies 段"时不报错。
//
// 纯 proxy-provider 的配置没有 proxies 段。这是**顺手清理**，
// 不该因为没东西可清就让整份配置下发失败（站长显式配的排除项才需要报错）。
func TestStripUpstreamInfoNodesToleratesMissingProxies(t *testing.T) {
	body := `proxy-providers:
  some-provider:
    type: http
    url: https://example.com/sub
proxy-groups:
  - {name: G1, type: select, use: [some-provider]}
`

	stripped, removed, err := clashcfg.StripProxiesMatching(body, []string{"流量"})
	if err != nil {
		t.Fatalf("没有 proxies 段时不该报错：%v", err)
	}
	if len(removed) != 0 {
		t.Errorf("没有可清理的节点，实际删了 %v", removed)
	}
	if stripped != body {
		t.Error("没有 proxies 段时应当原样返回，不做任何编码变化")
	}
}

// TestInfoNodeInjection 验证信息节点的注入形状。
func TestInfoNodeInjection(t *testing.T) {
	body := `proxies:
  - {name: A, type: ss, server: a.com, port: 443}
proxy-groups:
  - {name: G1, type: select, proxies: [A]}
`

	injected, err := clashcfg.InjectInfoNodes(body, clashcfg.InfoNodeOptions{
		ShowTraffic: true,
		ShowExpire:  true,
		TrafficText: "剩余流量：100.00 GB",
		ExpireText:  "套餐到期：2026-10-18",
	})
	if err != nil {
		t.Fatalf("注入信息节点失败：%v", err)
	}

	config := parseConfig(t, injected)

	wantNames := []string{"剩余流量：100.00 GB", "套餐到期：2026-10-18", "A"}
	if !reflect.DeepEqual(wantNames, config.ProxyNames) {
		t.Errorf("信息节点应插在最前面\n  want: %q\n  got : %q", wantNames, config.ProxyNames)
	}

	// 假节点必须能被内核加载：字段不全的节点会让整个配置启动失败
	info := config.ProxyField["剩余流量：100.00 GB"]
	for _, field := range []string{"type", "server", "port", "cipher", "password"} {
		if info[field] == "" {
			t.Errorf("信息节点缺少 %s 字段，内核会拒绝加载整份配置", field)
		}
	}
	if info["server"] != "127.0.0.1" || info["port"] != "65535" {
		t.Errorf("信息节点应指向 127.0.0.1:65535（永不真正连接），实际 %s:%s",
			info["server"], info["port"])
	}

	// 承载信息节点的分组必须排在最前面，否则用户在下拉框里看不到
	if len(config.Groups) == 0 || config.Groups[0].Name != "订阅信息" {
		t.Errorf("订阅信息分组应在最前面，实际分组：%v", groupNames(config.Groups))
	}
	if !reflect.DeepEqual(config.Groups[0].Members, []string{"剩余流量：100.00 GB", "套餐到期：2026-10-18"}) {
		t.Errorf("订阅信息分组的成员不对：%q", config.Groups[0].Members)
	}
}

// TestInfoNodeGroupNameCollision 验证与上游已有分组重名时会改名。
//
// 重名不只是"看着乱"：mihomo 用分组名做引用，
// 重名会让规则与其它组的成员列表指向不确定的那一个。
func TestInfoNodeGroupNameCollision(t *testing.T) {
	body := `proxies:
  - {name: A, type: ss, server: a.com, port: 443}
proxy-groups:
  - {name: 订阅信息, type: select, proxies: [A]}
`

	injected, err := clashcfg.InjectInfoNodes(body, clashcfg.InfoNodeOptions{
		ShowTraffic: true,
		TrafficText: "剩余流量：1 GB",
	})
	if err != nil {
		t.Fatalf("注入失败：%v", err)
	}

	config := parseConfig(t, injected)
	names := groupNames(config.Groups)

	seen := map[string]int{}
	for _, name := range names {
		seen[name]++
	}
	for name, count := range seen {
		if count > 1 {
			t.Errorf("分组名 %q 重复了 %d 次（mihomo 无法确定引用哪个）", name, count)
		}
	}
	if seen["订阅信息 2"] != 1 {
		t.Errorf("与上游重名时应改名为「订阅信息 2」，实际分组：%v", names)
	}
}

// TestInfoNodeInjectionCanBeDisabled 验证两个开关各自独立生效。
func TestInfoNodeInjectionCanBeDisabled(t *testing.T) {
	body := `proxies:
  - {name: A, type: ss, server: a.com, port: 443}
proxy-groups:
  - {name: G1, type: select, proxies: [A]}
`

	injected, err := clashcfg.InjectInfoNodes(body, clashcfg.InfoNodeOptions{
		ShowTraffic: false,
		ShowExpire:  false,
		TrafficText: "剩余流量：1 GB",
		ExpireText:  "套餐到期：2026-01-01",
	})
	if err != nil {
		t.Fatalf("注入失败：%v", err)
	}
	if injected != body {
		t.Error("两个开关都关掉时应原样返回配置")
	}

	onlyTraffic, err := clashcfg.InjectInfoNodes(body, clashcfg.InfoNodeOptions{
		ShowTraffic: true,
		ShowExpire:  false,
		TrafficText: "剩余流量：1 GB",
		ExpireText:  "套餐到期：2026-01-01",
	})
	if err != nil {
		t.Fatalf("注入失败：%v", err)
	}
	config := parseConfig(t, onlyTraffic)
	if len(config.ProxyNames) != 2 || config.ProxyNames[0] != "剩余流量：1 GB" {
		t.Errorf("只开流量节点时不该出现到期节点，实际：%q", config.ProxyNames)
	}
}

// TestFixturePathIsStable 是一个自检：确保测试用的夹具文件真的存在。
// 基准文件与夹具是成对的，少了任何一个都该立刻报错而不是静默跳过。
func TestTestdataIsPresent(t *testing.T) {
	for _, name := range []string{"fixture.yaml", "expected.json", "selection_expected.json"} {
		path := testdataPath(t, name)
		if _, err := os.Stat(path); err != nil {
			t.Errorf("缺少基准文件 %s：%v", filepath.Base(path), err)
		}
	}
}
