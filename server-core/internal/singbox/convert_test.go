package singbox_test

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cupzz/cncp-server/internal/singbox"
)

// ===========================================================================
// 这是 sing-box 转换器唯一有意义的验收方式：喂给**真实内核**
// ===========================================================================
// 结构断言（"outbounds 里有 3 个元素"）只能证明我造的 JSON 长成我以为的样子，
// 证明不了它能被 sing-box 接受。而这个转换器最容易出的问题恰恰是
// **"能通过 check 但起不来"**：
//
//   - `dns.servers[].detour` 指向不存在的出站
//     → `start dns/https[dns-proxy]: outbound detour not found: 节点选择`
//   - urltest 的 `idle_timeout` < `interval`
//     → `interval must be less or equal than idle_timeout`
//   - 组或规则引用了不存在的 tag
//     → `dependency[X] not found for outbound[Y]`
//
// 这三条 `sing-box check` **全都查不出来** —— 引用完整性只在启动服务时校验。
// 所以必须真的 `run` 一次。
//
// 二进制由环境变量 SINGBOX_BIN 指定；没设置就跳过（而不是失败），
// 因为 CI 环境不一定有。但本地开发时必须跑 —— 跳过会打印提示。

// fixture 是一份刻意构造的 Clash 配置，覆盖转换器要处理的每种节点与规则。
//
// 每一项都对应一个真实踩过的坑（见 convert.go 里的注释）：
//   - REALITY 节点不带 client-fingerprint → 必须补 uTLS，否则启动失败
//   - url-test 的 interval=86400 → idle_timeout 必须跟着放大
//   - 组名不叫「节点选择」 → DNS detour 不能硬编码
//   - 含 `no-resolve` 修饰符的规则 → 目标不能取最后一项
//   - 信息伪节点 → 必须跳过，且组里的引用要一起清掉
//   - GEOIP 规则 → sing-box 无对应物，必须丢弃
//   - 组引用信息伪节点 → 该组会被丢弃，引用它的组也要跟着丢
const fixture = `proxies:
  - {name: "香港 01", type: ss, server: hk1.example.com, port: 443, cipher: aes-256-gcm, password: p1}
  - {name: "香港 02", type: vmess, server: hk2.example.com, port: 443, uuid: 11111111-2222-3333-4444-555555555555, alterId: 0, cipher: auto, tls: true, servername: hk2.example.com, network: ws, ws-opts: {path: /ws, headers: {Host: hk2.example.com}}}
  - {name: "美国 01", type: trojan, server: us1.example.com, port: 8443, password: p2, sni: us1.example.com, skip-cert-verify: true}
  - {name: "日本 01", type: vless, server: jp1.example.com, port: 443, uuid: 22222222-3333-4444-5555-666666666666, tls: true, servername: jp1.example.com, reality-opts: {public-key: hSDwCYkwp1R0i33ctD73Wg2/Og0mOBr066SpjqqbTmo=, short-id: ab12}}
  - {name: "新加坡 01", type: hysteria2, server: sg1.example.com, port: 443, password: p3, obfs: salamander, obfs-password: op, up: 100, down: 500, skip-cert-verify: true}
  - {name: "剩余流量：100.00 GB", type: ss, server: 127.0.0.1, port: 65535, cipher: aes-128-gcm, password: x, udp: true}
  - {name: "套餐到期：2026-10-18", type: ss, server: 127.0.0.1, port: 65535, cipher: aes-128-gcm, password: x, udp: true}
proxy-groups:
  - name: "cupzz Cloud"
    type: select
    proxies: ["香港 01", "香港 02", "美国 01", "日本 01", "新加坡 01"]
  - name: "自动选择"
    type: url-test
    url: http://www.gstatic.com/generate_204
    interval: 86400
    proxies: ["香港 01", "香港 02", "美国 01", "日本 01", "新加坡 01"]
  - name: "订阅信息"
    type: select
    proxies: ["剩余流量：100.00 GB", "套餐到期：2026-10-18"]
  - name: "引用被丢弃的组"
    type: select
    proxies: ["订阅信息", "香港 01"]
rules:
  - DOMAIN-SUFFIX,netflix.com,cupzz Cloud
  - DOMAIN-KEYWORD,google,自动选择
  - IP-CIDR,10.0.0.0/8,DIRECT,no-resolve
  - SRC-IP-CIDR,192.168.0.0/16,DIRECT
  - DST-PORT,443,cupzz Cloud
  - GEOIP,CN,DIRECT
  - GEOSITE,openai,cupzz Cloud
  - PROCESS-NAME,com.example.app,cupzz Cloud
  - MATCH,cupzz Cloud
`

func findSingbox(t *testing.T) string {
	t.Helper()

	if configured := os.Getenv("SINGBOX_BIN"); configured != "" {
		if _, err := os.Stat(configured); err != nil {
			t.Fatalf("SINGBOX_BIN 指向的文件不存在：%s", configured)
		}

		return configured
	}

	// 本机已知位置（开发机上装着用于验证的 sing-box）
	candidates := []string{
		filepath.Join(os.TempDir(), "singbox-verify", "sing-box-1.14.1-windows-amd64", "sing-box.exe"),
	}
	for _, candidate := range candidates {
		if _, err := os.Stat(candidate); err == nil {
			return candidate
		}
	}

	t.Skip("未找到 sing-box 二进制；设置 SINGBOX_BIN 环境变量后重跑（**本地开发必须跑**）")

	return ""
}

func writeConfig(t *testing.T, content string) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatalf("写入配置失败：%v", err)
	}

	return path
}

// TestGenerateAndValidateWithRealKernel 是核心测试。
func TestGenerateAndValidateWithRealKernel(t *testing.T) {
	binary := findSingbox(t)

	result, err := singbox.Convert(fixture)
	if err != nil {
		t.Fatalf("转换失败：%v", err)
	}

	// ---- 生成的必须是合法 JSON ----
	var parsed map[string]any
	if err := json.Unmarshal([]byte(result.Config), &parsed); err != nil {
		t.Fatalf("生成的配置不是合法 JSON：%v", err)
	}

	configPath := writeConfig(t, result.Config)

	// ---- 第一步：sing-box check ----
	//
	// 这一步能抓到：未知字段（严格模式）、类型错误（端口写成字符串）、
	// 日志级别取值不对、以及各种 JSON 结构问题。
	check := exec.Command(binary, "check", "-c", configPath)
	checkOutput, err := check.CombinedOutput()
	if err != nil {
		t.Fatalf("sing-box check 失败（配置结构有问题）：%v\n%s", err, checkOutput)
	}

	// ---- 第二步：sing-box run ----
	//
	// 这一步才抓得到**引用完整性**与 idle_timeout 这类
	// 只有启动服务时才校验的约束。
	//
	// TUN 入站在 Windows 上需要管理员权限，所以进程很可能因为
	// "无法创建 TUN" 而退出 —— 那是预期的，不是配置的问题。
	// 判断标准是：输出里**不能出现**下面这些校验类错误。
	run := exec.Command(binary, "run", "-c", configPath)
	runOutput, _ := runOnce(run, 4*time.Second)
	output := string(runOutput)

	// 这几个是"配置本身不合法"的标志，出现任何一个都算失败
	fatalPatterns := []struct {
		fragment string
		explain  string
	}{
		{"outbound detour not found", "DNS 的 detour 指向了不存在的出站"},
		{"interval must be less or equal than idle_timeout", "urltest 的 idle_timeout 小于 interval"},
		{"not found for outbound", "组或规则引用了不存在的 tag"},
		{"unknown field", "配置里出现了 sing-box 不认识的字段"},
		{"unknown log level", "日志级别取值不是 sing-box 支持的"},
		{"legacy inbound fields", "用了已移除的 inbound 字段（如 sniff）"},
		{"unknown outbound", "规则引用了不存在的出站"},
		{"cannot unmarshal", "字段类型不对"},
		{"invalid JSON", "配置不是合法 JSON"},
		{"missing route.default_domain_resolver", "缺少 route.default_domain_resolver"},
		{"netip.ParsePrefix", "DNS 服务器的 IP 段写法有问题"},
		{"uTLS is required by reality", "REALITY 节点没有启用 uTLS"},
	}

	for _, pattern := range fatalPatterns {
		if strings.Contains(output, pattern.fragment) {
			t.Errorf("sing-box run 报出配置问题（%s）：\n  匹配片段: %s\n  完整输出:\n%s",
				pattern.explain, pattern.fragment, output)
		}
	}

	// 记录实际输出，便于人工核对（TUN 失败是预期内的）
	t.Logf("sing-box run 输出（TUN 失败属预期）：\n%s", output)
}

// runOnce 跑一个命令，超时后杀掉，返回它的输出。
//
// 为什么要自己控制超时：`sing-box run` 在配置合法时会**一直跑下去**，
// 不设超时会让测试挂死。
//
// ⚠️ 不能先 Start() 再 CombinedOutput()：CombinedOutput 内部自己会 Start，
// 第二次调用会返回 "exec: already started"，于是 **output 永远是空的** ——
// 表现就是"校验失败了但看不到原因"。第一版就是这么写的，
// 排查时只能手工跑一遍才拿到真正的错误。正确做法是自己接 stdout/stderr。
func runOnce(command *exec.Cmd, timeout time.Duration) ([]byte, error) {
	var buffer bytes.Buffer
	command.Stdout = &buffer
	command.Stderr = &buffer

	if err := command.Start(); err != nil {
		return nil, err
	}

	done := make(chan error, 1)
	go func() { done <- command.Wait() }()

	select {
	case err := <-done:
		return buffer.Bytes(), err
	case <-time.After(timeout):
		if command.Process != nil {
			_ = command.Process.Kill()
		}
		<-done

		return buffer.Bytes(), nil
	}
}

/* ------------------------------------------------------------------ 结构断言 */

// TestConvertStructure 检查转换结果的语义，作为运行时校验的补充。
//
// 运行时校验能证明"配置合法"，但证明不了"内容对" ——
// 比如把节点全丢了，生成的配置依然合法。
func TestConvertStructure(t *testing.T) {
	result, err := singbox.Convert(fixture)
	if err != nil {
		t.Fatalf("转换失败：%v", err)
	}

	var config map[string]any
	if err := json.Unmarshal([]byte(result.Config), &config); err != nil {
		t.Fatalf("解析失败：%v", err)
	}

	t.Run("信息伪节点与引用它的组都不在配置里", func(t *testing.T) {
		raw := result.Config
		for _, forbidden := range []string{"剩余流量：", "套餐到期：", "订阅信息"} {
			if strings.Contains(raw, forbidden) {
				t.Errorf("配置里不该出现信息伪节点相关内容：%q", forbidden)
			}
		}
	})

	t.Run("真实节点全部保留", func(t *testing.T) {
		// 5 个真节点 + direct + block = 7
		outbounds := listOf(config["outbounds"])
		nodeCount := 0
		for _, raw := range outbounds {
			outbound := asMap(raw)
			switch asString(outbound["type"]) {
			case "direct", "block", "selector", "urltest":
			default:
				nodeCount++
			}
		}
		if nodeCount != 5 {
			t.Errorf("应有 5 个真实节点，实际 %d", nodeCount)
		}
		if result.NodeCount != 5 {
			t.Errorf("NodeCount 应为 5，实际 %d", result.NodeCount)
		}
	})

	t.Run("REALITY 节点被补上了 uTLS", func(t *testing.T) {
		for _, raw := range listOf(config["outbounds"]) {
			outbound := asMap(raw)
			if asString(outbound["tag"]) != "日本 01" {
				continue
			}

			tlsBlock := asMap(outbound["tls"])
			if asMap(tlsBlock["utls"]) == nil {
				t.Fatal("REALITY 节点缺少 utls —— 内核会报 uTLS is required by reality client")
			}
			if asString(asMap(tlsBlock["utls"])["fingerprint"]) == "" {
				t.Error("utls.fingerprint 为空")
			}
			if asMap(tlsBlock["reality"]) == nil {
				t.Error("缺少 reality 块")
			}

			return
		}
		t.Fatal("找不到日本 01 节点")
	})

	t.Run("urltest 的 idle_timeout 不小于 interval", func(t *testing.T) {
		for _, raw := range listOf(config["outbounds"]) {
			outbound := asMap(raw)
			if asString(outbound["type"]) != "urltest" {
				continue
			}

			interval := parseSeconds(asString(outbound["interval"]))
			idle := parseSeconds(asString(outbound["idle_timeout"]))

			if idle < interval {
				t.Errorf("idle_timeout(%ds) 小于 interval(%ds) —— 内核会启动失败", idle, interval)
			}
			// 上游写的是 86400，必须被照搬而不是压回默认的 1800
			if interval != 86400 {
				t.Errorf("interval 应保留上游的 86400，实际 %d", interval)
			}

			return
		}
		t.Fatal("找不到 urltest 组")
	})

	t.Run("DNS 的 detour 指向真实存在的出站", func(t *testing.T) {
		dnsServers := listOf(asMap(config["dns"])["servers"])

		known := map[string]bool{}
		for _, raw := range listOf(config["outbounds"]) {
			known[asString(asMap(raw)["tag"])] = true
		}

		for _, raw := range dnsServers {
			server := asMap(raw)
			detour := asString(server["detour"])
			if detour == "" {
				continue
			}
			if !known[detour] {
				t.Errorf("DNS 服务器 %s 的 detour %q 不存在 —— 内核会报 outbound detour not found",
					asString(server["tag"]), detour)
			}
		}
	})

	t.Run("组名不叫「节点选择」时也必须能挑到 detour", func(t *testing.T) {
		// 夹具里的组叫 cupzz Cloud / 自动选择，没有「节点选择」。
		// 这正是那个真实失败的场景。
		dnsProxy := map[string]any{}
		for _, raw := range listOf(asMap(config["dns"])["servers"]) {
			server := asMap(raw)
			if asString(server["tag"]) == "dns-proxy" {
				dnsProxy = server
			}
		}
		if asString(dnsProxy["detour"]) == "" {
			t.Error("dns-proxy 应该有 detour（从实际组里挑一个），实际没有")
		}
	})

	t.Run("no-resolve 修饰符没被当成出站名", func(t *testing.T) {
		raw := result.Config
		if strings.Contains(raw, `"outbound": "no-resolve"`) {
			t.Error("no-resolve 被当成了出站名 —— 内核会报找不到该 tag")
		}
		if strings.Contains(raw, `"outbound": "src"`) {
			t.Error("src 被当成了出站名")
		}
	})

	t.Run("DNS 与 route 都在，且 default_domain_resolver 指向真实解析器", func(t *testing.T) {
		route := asMap(config["route"])
		resolver := asMap(route["default_domain_resolver"])
		if asString(resolver["server"]) != "dns-cn" {
			t.Errorf("default_domain_resolver 应指向 dns-cn，实际 %v", resolver["server"])
		}

		// sniff / resolve 必须在规则最前面
		rules := listOf(route["rules"])
		if len(rules) < 2 {
			t.Fatal("route.rules 太短")
		}
		first := asMap(rules[0])
		second := asMap(rules[1])
		if asString(first["action"]) != "resolve" || asString(second["action"]) != "sniff" {
			t.Errorf("最前面两条规则应是 resolve 与 sniff，实际 %v / %v",
				first["action"], second["action"])
		}
	})

	t.Run("GEOIP / GEOSITE 被丢弃并记入警告", func(t *testing.T) {
		raw := result.Config
		if strings.Contains(raw, "geoip") || strings.Contains(raw, "geosite") {
			t.Error("配置里不该出现 geoip/geosite（sing-box 无对应概念）")
		}

		found := false
		for _, warning := range result.Warnings {
			if strings.Contains(warning, "GEOIP") || strings.Contains(warning, "GEOSITE") {
				found = true
			}
		}
		if !found {
			t.Errorf("丢弃 GEOIP/GEOSITE 必须记入警告，实际警告：%v", result.Warnings)
		}
	})

	t.Run("MATCH 由 route.final 表达", func(t *testing.T) {
		final := asString(asMap(config["route"])["final"])
		if final != "cupzz Cloud" {
			t.Errorf("final 应为 MATCH 指定的 cupzz Cloud，实际 %q", final)
		}

		// MATCH 不该作为规则出现
		for _, raw := range listOf(asMap(config["route"])["rules"]) {
			if strings.Contains(asString(asMap(raw)["outbound"]), "MATCH") {
				t.Error("MATCH 不该作为规则出现在 rules 里")
			}
		}
	})

	t.Run("配置里没有未知顶层字段", func(t *testing.T) {
		allowed := map[string]bool{
			"log": true, "dns": true, "inbounds": true,
			"outbounds": true, "route": true,
		}
		for key := range config {
			if !allowed[key] {
				t.Errorf("出现了没有的顶层字段 %q —— sing-box 用严格模式解析，会拒绝启动", key)
			}
		}
	})
}

func listOf(value any) []any {
	items, _ := value.([]any)

	return items
}

func asMap(value any) map[string]any {
	mapping, _ := value.(map[string]any)

	return mapping
}

func asString(value any) string {
	text, _ := value.(string)

	return text
}

func parseSeconds(value string) int {
	trimmed := strings.TrimSuffix(strings.TrimSpace(value), "s")
	result := 0
	for _, r := range trimmed {
		if r < '0' || r > '9' {
			return 0
		}
		result = result*10 + int(r-'0')
	}

	return result
}
