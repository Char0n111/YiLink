package cncp_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/cupzz/cncp-server/internal/cncp"
	"github.com/cupzz/cncp-server/internal/store"
)

// ===========================================================================
// 测速：外部测速机上报 → 节点速率榜 → 下发给客户端
// ===========================================================================
// 这套东西的失败方式全是"看得出来但不知道为什么"：
//   · 令牌配错  → 测速机一直在 401，而站长以为是那台电脑没网
//   · 榜过期没清 → 客户端照着一个三天前的排序选点
//   · 名字对不上 → 榜是空的，看不出是匹配问题
// 所以下面每一条都盯着一种具体的失败方式。

const testSpeedToken = "SpeedTestToken123456"

func speedtestEnv(t *testing.T) *testEnv {
	t.Helper()

	env := setupEnv(t)

	for key, value := range map[string]string{
		"speedtest_enabled":        "1",
		"speedtest_token":          testSpeedToken,
		"speedtest_schedule":       "20:00 晚高峰\n09:00 空闲",
		"speedtest_rank_ttl_hours": "12",
	} {
		if err := env.data.SetSetting(key, value, "public"); err != nil {
			t.Fatalf("写入设置 %s 失败：%v", key, err)
		}
	}

	return env
}

func reportSpeedtest(t *testing.T, env *testEnv, token, slot string, samples []map[string]any) (int, map[string]any) {
	t.Helper()

	return env.callWithToken(t, http.MethodPost, "/api/v1/speedtest/report", map[string]any{
		"slot":       slot,
		"agent":      "home-pc",
		"startedAt":  time.Now().Add(-2 * time.Minute).Unix(),
		"finishedAt": time.Now().Unix(),
		"samples":    samples,
	}, token)
}

func sample(name string, avgBps int64) map[string]any {
	return map[string]any{
		"name":       name,
		"avgBps":     avgBps,
		"maxBps":     avgBps * 2,
		"bytes":      avgBps / 8 * 5,
		"durationMs": 5000,
		"latencyMs":  120,
	}
}

// TestSpeedtestReportBuildsRank 是最主要的用例：报上去 → 榜出来。
func TestSpeedtestReportBuildsRank(t *testing.T) {
	env := speedtestEnv(t)

	status, response := reportSpeedtest(t, env, testSpeedToken, "晚高峰", []map[string]any{
		sample("香港 01", 900_000_000),        // 最快
		sample("日本高速02BGP|CTCU", 1_300_000), // 晚高峰塌了
		sample("新加坡 03", 450_000_000),
	})

	if status != http.StatusOK {
		t.Fatalf("上报应当成功，实际 %d：%v", status, response)
	}

	data, _ := response["data"].(map[string]any)
	if accepted, _ := data["accepted"].(float64); int(accepted) != 3 {
		t.Errorf("应当收下 3 条样本，实际 %v", data["accepted"])
	}

	// 榜：按速度从快到慢
	rank := fetchSpeedRank(t, env)

	if !rank.Available {
		t.Fatal("上报之后榜应当可用")
	}
	if rank.Slot != "晚高峰" {
		t.Errorf("榜的档位应当是晚高峰，实际 %q", rank.Slot)
	}
	if len(rank.Nodes) != 3 {
		t.Fatalf("榜里应当有 3 个节点，实际 %d：%v", len(rank.Nodes), rank.Nodes)
	}
	if rank.Nodes[0] != "香港 01" {
		t.Errorf("最快的应当是香港 01，实际 %q（榜单 %v）", rank.Nodes[0], rank.Nodes)
	}
	if rank.Nodes[2] != "日本高速02BGP|CTCU" {
		t.Errorf("最慢的应当是那条晚高峰塌掉的节点，实际 %q", rank.Nodes[2])
	}
}

// TestSpeedtestPlanIsServerScheduled：时间表由服务端下发。
func TestSpeedtestPlanIsServerScheduled(t *testing.T) {
	env := speedtestEnv(t)

	status, response := env.callWithToken(t, http.MethodGet, "/api/v1/speedtest/plan", nil, testSpeedToken)
	if status != http.StatusOK {
		t.Fatalf("取计划应当成功，实际 %d：%v", status, response)
	}

	data, _ := response["data"].(map[string]any)

	if enabled, _ := data["enabled"].(bool); !enabled {
		t.Fatal("计划里 enabled 应当为 true")
	}

	slots, _ := data["slots"].([]any)
	if len(slots) != 2 {
		t.Fatalf("默认时间表应当有两班（晚高峰/空闲），实际 %d", len(slots))
	}

	first, _ := slots[0].(map[string]any)
	if first["label"] != "空闲" && first["label"] != "晚高峰" {
		t.Errorf("班次应当带上名字，实际 %v", first["label"])
	}
	if _, ok := first["nextAt"].(float64); !ok {
		t.Error("每一班都要给出下一次该跑的时间（测速机只认这个）")
	}

	// 改时间表 → 立刻生效（不用登那台电脑改 cron）
	if err := env.data.SetSetting("speedtest_schedule", "03:30 凌晨", "public"); err != nil {
		t.Fatalf("写入时间表失败：%v", err)
	}

	_, response = env.callWithToken(t, http.MethodGet, "/api/v1/speedtest/plan", nil, testSpeedToken)
	data, _ = response["data"].(map[string]any)
	slots, _ = data["slots"].([]any)

	if len(slots) != 1 {
		t.Fatalf("改完之后应当只剩一班，实际 %d", len(slots))
	}

	only, _ := slots[0].(map[string]any)
	if only["label"] != "凌晨" {
		t.Errorf("班次名应当跟着改，实际 %v", only["label"])
	}
}

// TestSpeedtestTokenIsRequired：令牌错/没配 → 拒绝。
func TestSpeedtestTokenIsRequired(t *testing.T) {
	env := speedtestEnv(t)

	t.Run("错令牌被拒", func(t *testing.T) {
		status, _ := env.callWithToken(t, http.MethodGet, "/api/v1/speedtest/plan", nil, "wrong-token")
		if status != http.StatusUnauthorized {
			t.Errorf("错令牌应当 401，实际 %d", status)
		}
	})

	t.Run("没配令牌时接口关闭", func(t *testing.T) {
		// 这一条防的是"留空 = 不校验"那种实现：那等于给任何知道地址的人
		// 一个往榜单里灌假数据的入口，而客户端会照着那个排序选点。
		if err := env.data.SetSetting("speedtest_token", "", "public"); err != nil {
			t.Fatalf("清空令牌失败：%v", err)
		}

		status, _ := env.callWithToken(t, http.MethodGet, "/api/v1/speedtest/plan", nil, "")
		if status != http.StatusUnauthorized {
			t.Errorf("没配令牌时应当 401，实际 %d", status)
		}
	})

	t.Run("关闭开关后上报被拒", func(t *testing.T) {
		// ⚠️ 这一条用**自己的 env**：上面那条把令牌清空了，共用一个 env 的话
		// 这里会先撞到 401（令牌不对），根本走不到"开关关掉"这个判断上。
		fresh := speedtestEnv(t)

		if err := fresh.data.SetSetting("speedtest_enabled", "0", "public"); err != nil {
			t.Fatalf("关闭开关失败：%v", err)
		}

		status, _ := reportSpeedtest(t, fresh, testSpeedToken, "晚高峰", []map[string]any{sample("香港 01", 1)})
		if status != http.StatusForbidden {
			t.Errorf("关掉之后上报应当 403，实际 %d", status)
		}
	})
}

// TestSpeedtestRankExpires：榜过期之后不再下发。
//
// 这条是"测速机挂了"的保护：宁可让客户端退回按延迟选点，
// 也不要让它照着一个三天前的排序选点。
func TestSpeedtestRankExpires(t *testing.T) {
	env := speedtestEnv(t)

	// 用**过去的完成时间**上报一轮（上报里本来就有这个字段，
	// 测速机跑了几分钟才报上来时它也是过去的）
	past := time.Now().Add(-5 * time.Hour).Unix()

	status, response := env.callWithToken(t, http.MethodPost, "/api/v1/speedtest/report", map[string]any{
		"slot":       "空闲",
		"agent":      "home-pc",
		"startedAt":  past - 120,
		"finishedAt": past,
		"samples":    []map[string]any{sample("香港 01", 100_000_000)},
	}, testSpeedToken)

	if status != http.StatusOK {
		t.Fatalf("上报应当成功，实际 %d：%v", status, response)
	}

	// 保鲜期 12 小时：5 小时前的榜还新鲜
	if rank := fetchSpeedRank(t, env); !rank.Available {
		t.Fatal("5 小时前的榜在 12 小时保鲜期内，应当可用")
	}

	// 把保鲜期调成 1 小时 → 同一轮结果立刻算过期
	if err := env.data.SetSetting("speedtest_rank_ttl_hours", "1", "public"); err != nil {
		t.Fatalf("写入保鲜期失败：%v", err)
	}

	if rank := fetchSpeedRank(t, env); rank.Available {
		t.Error("过期的榜不该下发（客户端应当退回按延迟选点）")
	}
}

// TestSpeedtestIgnoresZeroSpeedNodes：0 速率的节点不进榜。
func TestSpeedtestIgnoresZeroSpeedNodes(t *testing.T) {
	env := speedtestEnv(t)

	reportSpeedtest(t, env, testSpeedToken, "空闲", []map[string]any{
		sample("香港 01", 100_000_000),
		sample("日本高速08BGP|CTCU", 0), // 测速失败（图里那种 0bps）
	})

	rank := fetchSpeedRank(t, env)

	for _, name := range rank.Nodes {
		if name == "日本高速08BGP|CTCU" {
			t.Error("速度为 0 的节点不该进榜：'排最后'和'没有数据'对自动选择是两种含义")
		}
	}
}

// TestSpeedtestNameNormalization：名字只差空格/大小写时仍然能对上。
func TestSpeedtestNameNormalization(t *testing.T) {
	// 归一化是匹配的第二道防线：测速机读上游订阅、客户端读面板改写后的名字，
	// 中间只差空格与大小写时，按原样匹配会**全部匹配不上**，而表现是"榜是空的"。
	if got := store.NormalizeNodeName("日本高速02BGP | CTCU"); got != "日本高速02bgp|ctcu" {
		t.Errorf("归一化结果不对：%q", got)
	}
	if store.NormalizeNodeName("日本高速02BGP|CTCU") != store.NormalizeNodeName(" 日本高速02bgp|ctcu ") {
		t.Error("只差空格与大小写的名字必须归一化成同一个键")
	}
}

// TestSpeedtestForceRunFromPanel：后台点「立即测一轮」→ 测速机下次来问就看到 due。
//
// 这条盯的是一种**很贵的**失败：标志设了但测速机看不到（或看到了不 due），
// 站长在后台点了一下，然后等一个永远不来的成绩。
//
// 另一半同样重要：**跑完必须把标志清掉**。不清的话测速机每一轮来问都是
// due=true，于是每 5 分钟跑一轮、每轮几十 GB 流量 —— 这是真实发生过的
// 那种"我点了一次，它跑了一整晚"。
func TestSpeedtestForceRunFromPanel(t *testing.T) {
	env := speedtestEnv(t)

	// 帮我把"计划里有没有手动班次"拎出来（时间表本身的 due 是随手表走的，
	// 不能拿"有没有 due 的班次"来判断，那样用例会按时辰随机红）
	manualSlot := func() map[string]any {
		t.Helper()

		_, response := env.callWithToken(t, http.MethodGet, "/api/v1/speedtest/plan", nil, testSpeedToken)

		data, _ := response["data"].(map[string]any)
		slots, _ := data["slots"].([]any)

		for _, raw := range slots {
			slot, _ := raw.(map[string]any)

			if slot["label"] == "手动" {
				return slot
			}
		}

		return nil
	}

	if slot := manualSlot(); slot != nil {
		t.Fatalf("没人点过的时候不该有手动班次：%v", slot)
	}

	// 站长在后台点了一下
	if err := env.data.SetSetting(cncp.SpeedtestForceRunKey, "手动", "secret"); err != nil {
		t.Fatalf("写入立即测速标志失败：%v", err)
	}

	slot := manualSlot()
	if slot == nil {
		t.Fatal("设了标志之后，计划里必须多出一班「手动」")
	}

	if due, _ := slot["due"].(bool); !due {
		t.Error("手动班次必须是 due=true，否则测速机不会跑")
	}

	// 测速机跑完上报（用的是同一套接口，这就是真实路径）
	if status, response := reportSpeedtest(t, env, testSpeedToken, "手动",
		[]map[string]any{sample("香港 01", 900_000_000)}); status != http.StatusOK {
		t.Fatalf("上报应当成功，实际 %d：%v", status, response)
	}

	if leftover := env.data.Setting(cncp.SpeedtestForceRunKey, ""); leftover != "" {
		t.Errorf("上报之后标志必须被清掉（否则会每 5 分钟跑一轮），实际还剩 %q", leftover)
	}

	if slot := manualSlot(); slot != nil {
		t.Errorf("标志清了之后不该再有手动班次：%v", slot)
	}
}

// TestSpeedtestRankRespectsDeviceCeiling：跑满带宽的节点按延迟排，跑不满的按速度排。
//
// ===========================================================================
// 为什么要有这个上限（站长 2026-09-25：我的电脑最高只有 350 左右）
// ===========================================================================
// 榜是站长那台测速机测的，它能跑到 390 不代表用户的设备也能。
// 用户的线只到 350，那 390 和 353 对他是**完全一样**的（都跑满），
// 这时候还挑"数字最大的那个"，等于白白放弃了在同样跑满的前提下
// 挑一个延迟更低、更跟手的节点的机会。
func TestSpeedtestRankRespectsDeviceCeiling(t *testing.T) {
	env := speedtestEnv(t)

	status, response := reportSpeedtest(t, env, testSpeedToken, "空闲", []map[string]any{
		sampleWithLatency("榜首但迟钝", 390_000_000, 300),
		sampleWithLatency("同样跑满但跟手", 353_000_000, 100),
		sampleWithLatency("中等速度", 200_000_000, 50),
		sampleWithLatency("慢但延迟最低", 120_000_000, 20),
	})
	if status != http.StatusOK {
		t.Fatalf("上报应当成功，实际 %d：%v", status, response)
	}

	// 先关掉上限：退回"纯按速度"，与 2.28.1 及以前完全一致
	if err := env.data.SetSetting("speedrank_saturate_mbps", "0", "public"); err != nil {
		t.Fatalf("写入设置失败：%v", err)
	}

	if got := fetchSpeedRank(t, env).Nodes; !equalStrings(got,
		[]string{"榜首但迟钝", "同样跑满但跟手", "中等速度", "慢但延迟最低"}) {
		t.Errorf("关掉上限时应当纯按速度排，实际 %v", got)
	}

	// 打开上限 350：前两个跑满 → 按延迟（跟手的那个在前）；后面按速度
	if err := env.data.SetSetting("speedrank_saturate_mbps", "350", "public"); err != nil {
		t.Fatalf("写入设置失败：%v", err)
	}

	rank := fetchSpeedRank(t, env)

	if rank.CeilingMbps != 350 {
		t.Errorf("meta 里应当带上上限 350，实际 %d", rank.CeilingMbps)
	}

	if !equalStrings(rank.Nodes, []string{"同样跑满但跟手", "榜首但迟钝", "中等速度", "慢但延迟最低"}) {
		t.Errorf("跑满的那批应当按延迟排，实际 %v", rank.Nodes)
	}

	// 速度也要下发：上限是**每台设备自己的**，客户端得能自己判断谁算跑满
	if rank.NodesMbps["同样跑满但跟手"] != 353 {
		t.Errorf("meta 里应当带上每个节点的实测 Mbps，实际 %v", rank.NodesMbps)
	}

	// 边界：都跑不满 → 纯按速度（不能因为"没人跑满"就退化成乱序）
	if err := env.data.SetSetting("speedrank_saturate_mbps", "9000", "public"); err != nil {
		t.Fatalf("写入设置失败：%v", err)
	}

	if got := fetchSpeedRank(t, env).Nodes; !equalStrings(got,
		[]string{"榜首但迟钝", "同样跑满但跟手", "中等速度", "慢但延迟最低"}) {
		t.Errorf("没有节点跑满上限时应当按速度排，实际 %v", got)
	}
}

// sampleWithLatency 比 sample() 多一个延迟 —— 上限排序就是按它排的。
func sampleWithLatency(name string, avgBps int64, latencyMS int64) map[string]any {
	out := sample(name, avgBps)
	out["latencyMs"] = latencyMS

	return out
}

func equalStrings(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}

	for index := range left {
		if left[index] != right[index] {
			return false
		}
	}

	return true
}

// ------------------------------------------------------------------ 辅助

func (e *testEnv) callWithToken(t *testing.T, method, path string, payload any, token string) (int, map[string]any) {
	t.Helper()

	var body []byte

	if payload != nil {
		var err error

		body, err = json.Marshal(payload)
		if err != nil {
			t.Fatalf("序列化请求失败：%v", err)
		}
	}

	request, err := http.NewRequest(method, e.server.URL+path, strings.NewReader(string(body)))
	if err != nil {
		t.Fatalf("构造请求失败：%v", err)
	}

	if payload != nil {
		request.Header.Set("Content-Type", "application/json")
	}

	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}

	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatalf("请求失败：%v", err)
	}

	defer response.Body.Close()

	var decoded map[string]any

	_ = json.NewDecoder(response.Body).Decode(&decoded)

	return response.StatusCode, decoded
}

// fetchSpeedRank 从 meta 里取速率榜（客户端就是从这里拿的）。
func fetchSpeedRank(t *testing.T, env *testEnv) struct {
	Available   bool
	Slot        string
	Nodes       []string
	CeilingMbps int
	NodesMbps   map[string]int
} {
	t.Helper()

	_, response := env.call(t, http.MethodGet, "/api/v1/meta", nil, "")

	data, _ := response["data"].(map[string]any)
	rank, _ := data["speedRank"].(map[string]any)

	out := struct {
		Available   bool
		Slot        string
		Nodes       []string
		CeilingMbps int
		NodesMbps   map[string]int
	}{}

	out.Available, _ = rank["available"].(bool)
	out.Slot, _ = rank["slot"].(string)
	if value, ok := rank["ceilingMbps"].(float64); ok {
		out.CeilingMbps = int(value)
	}

	if nodes, ok := rank["nodes"].([]any); ok {
		for _, node := range nodes {
			if name, ok := node.(string); ok {
				out.Nodes = append(out.Nodes, name)
			}
		}
	}

	if speeds, ok := rank["nodesMbps"].(map[string]any); ok {
		out.NodesMbps = make(map[string]int, len(speeds))

		for name, raw := range speeds {
			if value, ok := raw.(float64); ok {
				out.NodesMbps[name] = int(value)
			}
		}
	}

	return out
}

// ===========================================================================
// 站长手工指定 / 排除（2026-09-25）
// ===========================================================================
// 站长原话：「怎样在不修改客户端节点的情况下让我来定自动选择的节点」。
//
// 客户端的行为只有一条 —— 照着服务端给的顺序，挑第一个自己也有的节点。
// 所以**榜里放什么**就是控制杆：服务端改一个设置，所有已安装的客户端立刻
// 跟着变，不用发新版（安卓端的升级要靠用户点"更新"，这一条当天就能生效）。

func TestSpeedRankPinAndExclude(t *testing.T) {
	env := speedtestEnv(t)

	status, response := reportSpeedtest(t, env, testSpeedToken, "空闲", []map[string]any{
		sampleWithLatency("🇯🇵日本专线01|BGP|流媒体", 390_000_000, 200),
		sampleWithLatency("🇯🇵日本专线02|BGP|流媒体", 350_000_000, 210),
		sampleWithLatency("🇭🇰香港高速01|BGP|CMCU", 240_000_000, 100),
		sampleWithLatency("🇺🇸美国高速02|CTCU|0.1x", 200_000_000, 300),
	})
	if status != http.StatusOK {
		t.Fatalf("上报应当成功，实际 %d：%v", status, response)
	}

	t.Run("不配时按测速自动排", func(t *testing.T) {
		rank := fetchSpeedRank(t, env)

		if len(rank.Nodes) != 4 {
			t.Fatalf("默认应当把四个节点都下发，实际 %v", rank.Nodes)
		}
	})

	t.Run("指定一个 = 强制用那个节点", func(t *testing.T) {
		// 挑一个**原本排最后**的：这样"只留它"与"只是提前"能区分开
		if err := env.data.SetSetting("speedrank_pin_nodes", "美国高速02", "public"); err != nil {
			t.Fatalf("写设置失败：%v", err)
		}

		rank := fetchSpeedRank(t, env)

		if !equalStrings(rank.Nodes, []string{"🇺🇸美国高速02|CTCU|0.1x"}) {
			t.Errorf("指定之后榜里应当只剩它，实际 %v", rank.Nodes)
		}
	})

	t.Run("写一部分也能命中（子串匹配）", func(t *testing.T) {
		if err := env.data.SetSetting("speedrank_pin_nodes", "日本专线", "public"); err != nil {
			t.Fatalf("写设置失败：%v", err)
		}

		rank := fetchSpeedRank(t, env)

		if !equalStrings(rank.Nodes, []string{
			"🇯🇵日本专线01|BGP|流媒体",
			"🇯🇵日本专线02|BGP|流媒体",
		}) {
			t.Errorf("子串匹配应当命中两条日本专线（按榜里的顺序），实际 %v", rank.Nodes)
		}
	})

	t.Run("顺序就是站长写的顺序", func(t *testing.T) {
		if err := env.data.SetSetting("speedrank_pin_nodes", "香港高速01\n日本专线02", "public"); err != nil {
			t.Fatalf("写设置失败：%v", err)
		}

		rank := fetchSpeedRank(t, env)

		if !equalStrings(rank.Nodes, []string{
			"🇭🇰香港高速01|BGP|CMCU",
			"🇯🇵日本专线02|BGP|流媒体",
		}) {
			t.Errorf("应当严格按站长写的顺序，实际 %v", rank.Nodes)
		}
	})

	t.Run("名字写错时忽略指定，而不是给一张空榜", func(t *testing.T) {
		// ⚠️ 这条最要紧：写错一个名字就把榜清空的话，客户端会退回
		// "前 10 个里延迟最低" —— 站长的设置不仅没生效，还把优选彻底关掉了，
		// 而且现象是"自动选择变傻了"，根本联想不到是一个错别字。
		if err := env.data.SetSetting("speedrank_pin_nodes", "这个节点不存在", "public"); err != nil {
			t.Fatalf("写设置失败：%v", err)
		}

		rank := fetchSpeedRank(t, env)

		if len(rank.Nodes) != 4 {
			t.Errorf("匹配不上时应当保持自动排序（4 个节点），实际 %v", rank.Nodes)
		}
	})

	t.Run("排除", func(t *testing.T) {
		if err := env.data.SetSetting("speedrank_pin_nodes", "", "public"); err != nil {
			t.Fatalf("清空指定失败：%v", err)
		}
		if err := env.data.SetSetting("speedrank_exclude_nodes", "美国高速02\n香港高速", "public"); err != nil {
			t.Fatalf("写设置失败：%v", err)
		}

		rank := fetchSpeedRank(t, env)

		for _, name := range rank.Nodes {
			if name == "🇺🇸美国高速02|CTCU|0.1x" || name == "🇭🇰香港高速01|BGP|CMCU" {
				t.Errorf("被排除的节点不该进榜，实际 %v", rank.Nodes)
			}
		}

		if len(rank.Nodes) != 2 {
			t.Errorf("四个里排除两个应当剩两个，实际 %v", rank.Nodes)
		}
	})

	t.Run("排除规则把全部排掉时忽略排除", func(t *testing.T) {
		if err := env.data.SetSetting("speedrank_exclude_nodes", "日本", "public"); err != nil {
			t.Fatalf("写设置失败：%v", err)
		}
		if err := env.data.SetSetting("speedrank_exclude_nodes", "专线\n高速", "public"); err != nil {
			t.Fatalf("写设置失败：%v", err)
		}

		rank := fetchSpeedRank(t, env)

		if len(rank.Nodes) == 0 {
			t.Error("全被排掉时应当忽略排除规则，而不是下发一张空榜")
		}
	})

	t.Run("指定与排除一起用", func(t *testing.T) {
		if err := env.data.SetSetting("speedrank_exclude_nodes", "美国", "public"); err != nil {
			t.Fatalf("写设置失败：%v", err)
		}
		if err := env.data.SetSetting("speedrank_pin_nodes", "日本专线", "public"); err != nil {
			t.Fatalf("写设置失败：%v", err)
		}

		rank := fetchSpeedRank(t, env)

		if !equalStrings(rank.Nodes, []string{
			"🇯🇵日本专线01|BGP|流媒体",
			"🇯🇵日本专线02|BGP|流媒体",
		}) {
			t.Errorf("排除先于指定生效，实际 %v", rank.Nodes)
		}
	})
}

// TestSpeedtestRankMergesSlotsWorstCase 是 1.3.21 自动选择修复的守护用例。
//
// 之前榜单只取"全局最近一轮"：一天两班的计划下，上午空闲时段的成绩会把
// 晚高峰的成绩顶掉 —— 而同一条节点两档能差 5–7 倍，"晚高峰避开慢节点"
// 的目标恰恰被打败。现在每个时段各取最近一轮，按节点取**最坏情况**。
func TestSpeedtestRankMergesSlotsWorstCase(t *testing.T) {
	env := speedtestEnv(t)

	// 第一轮：晚高峰。节点 A 塌了（100Mbps），节点 B 稳定（500Mbps）。
	if status, response := reportSpeedtest(t, env, testSpeedToken, "晚高峰", []map[string]any{
		sample("香港 01", 100_000_000),
		sample("香港 02", 500_000_000),
	}); status != http.StatusOK {
		t.Fatalf("晚高峰上报失败：%d：%v", status, response)
	}

	// 第二轮：空闲。节点 A 快得飞起（900Mbps），节点 B 不变。
	if status, response := reportSpeedtest(t, env, testSpeedToken, "空闲", []map[string]any{
		sample("香港 01", 900_000_000),
		sample("香港 02", 500_000_000),
	}); status != http.StatusOK {
		t.Fatalf("空闲上报失败：%d：%v", status, response)
	}

	rank := fetchSpeedRank(t, env)

	if !rank.Available {
		t.Fatal("两个时段都有数据，榜应当可用")
	}

	// 空闲轮在晚高峰之后上报，"全局最近一轮"的旧逻辑会只看空闲成绩，
	// 把 A 排在 B 前面。合并后按最坏情况：A=100Mbps < B=500Mbps。
	if rank.NodesMbps["香港 01"] != 100 {
		t.Errorf("香港 01 应当按两档中的最坏情况（100Mbps）计，实际 %d", rank.NodesMbps["香港 01"])
	}
	if rank.NodesMbps["香港 02"] != 500 {
		t.Errorf("香港 02 两档相同，应当是 500Mbps，实际 %d", rank.NodesMbps["香港 02"])
	}
	if len(rank.Nodes) != 2 || rank.Nodes[0] != "香港 02" || rank.Nodes[1] != "香港 01" {
		t.Errorf("排序应当按最坏情况从快到慢（B 在前），实际 %v", rank.Nodes)
	}
}
