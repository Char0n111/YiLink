package store_test

import (
	"testing"
	"time"

	"github.com/cupzz/cncp-server/internal/store"
)

// ===========================================================================
// 账号用量（客户端上报）
// ===========================================================================
// 这是**唯一**能拆到每个账号的流量来源：上游只报整条线路的累计，
// 服务端无论怎么算都拆不出来（见 schema.sql 里那两段的说明）。
//
// 因此这一组用例的重点不是"加法对不对"，而是**计数器会倒退**这件事：
// 客户端重启、内核重启、换账号 —— 每一种都必须按"新基线"处理，
// 否则用户会凭空看到一堆自己没用的流量。

const trafficMB = 1024 * 1024

// TestClientTrafficAccumulates：第一次报只记基线，之后按差值累加。
func TestClientTrafficAccumulates(t *testing.T) {
	data := openStatsStore(t)
	day := time.Now().Format("2006-01-02")

	// 第一次：客户端内核已经跑了 500MB（在我们的上报功能开始之前就跑了）
	added, err := data.RecordClientTraffic("dev-1", "u@example.com", 500*trafficMB, day, 1)
	if err != nil {
		t.Fatalf("记录失败：%v", err)
	}
	if added != 0 {
		t.Errorf("第一次上报应当只记基线（0），实际记了 %d", added)
	}

	// 第二次：涨到 700MB → 这一段时间用了 200MB
	added, err = data.RecordClientTraffic("dev-1", "u@example.com", 700*trafficMB, day, 2)
	if err != nil {
		t.Fatalf("记录失败：%v", err)
	}
	if added != 200*trafficMB {
		t.Errorf("增量应当是 200MB，实际 %d", added)
	}

	// 第三次：涨到 750MB → +50MB
	if _, err := data.RecordClientTraffic("dev-1", "u@example.com", 750*trafficMB, day, 3); err != nil {
		t.Fatalf("记录失败：%v", err)
	}

	total, err := data.AccountTrafficFor("u@example.com", day)
	if err != nil {
		t.Fatalf("读取失败：%v", err)
	}
	if total != 250*trafficMB {
		t.Errorf("当天合计应当是 250MB，实际 %d", total)
	}
}

// TestClientTrafficIgnoresReset：计数器倒退（客户端/内核重启）按新基线处理。
//
// 记为负数或把重启后的累计值当成新用量都会让数字变得很离谱 ——
// 前者让总量倒退，后者会凭空多记几百兆。
func TestClientTrafficIgnoresReset(t *testing.T) {
	data := openStatsStore(t)
	day := time.Now().Format("2006-01-02")

	if _, err := data.RecordClientTraffic("dev-1", "u@example.com", 900*trafficMB, day, 1); err != nil {
		t.Fatalf("记录失败：%v", err)
	}
	if _, err := data.RecordClientTraffic("dev-1", "u@example.com", 950*trafficMB, day, 2); err != nil {
		t.Fatalf("记录失败：%v", err)
	}

	// 内核重启：计数器回到 10MB
	added, err := data.RecordClientTraffic("dev-1", "u@example.com", 10*trafficMB, day, 3)
	if err != nil {
		t.Fatalf("记录失败：%v", err)
	}
	if added != 0 {
		t.Errorf("计数器倒退应当记 0（新基线），实际 %d", added)
	}

	// 重启之后继续累计：10 → 40MB
	added, err = data.RecordClientTraffic("dev-1", "u@example.com", 40*trafficMB, day, 4)
	if err != nil {
		t.Fatalf("记录失败：%v", err)
	}
	if added != 30*trafficMB {
		t.Errorf("重启之后的增量应当是 30MB，实际 %d", added)
	}

	total, _ := data.AccountTrafficFor("u@example.com", day)
	if total != 80*trafficMB {
		t.Errorf("总计应当是 50 + 30 = 80MB，实际 %d", total)
	}
}

// TestClientTrafficResetsOnAccountSwitch：同一台设备换账号 → 计数器不算到新账号头上。
//
// 换账号时内核的累计值是"上一个账号用掉的"，直接相减会把别人的流量记到新账号。
func TestClientTrafficResetsOnAccountSwitch(t *testing.T) {
	data := openStatsStore(t)
	day := time.Now().Format("2006-01-02")

	if _, err := data.RecordClientTraffic("dev-1", "a@example.com", 100*trafficMB, day, 1); err != nil {
		t.Fatalf("记录失败：%v", err)
	}
	if _, err := data.RecordClientTraffic("dev-1", "a@example.com", 300*trafficMB, day, 2); err != nil {
		t.Fatalf("记录失败：%v", err)
	}

	// 换账号：同一条设备、同一个内核累计值
	added, err := data.RecordClientTraffic("dev-1", "b@example.com", 350*trafficMB, day, 3)
	if err != nil {
		t.Fatalf("记录失败：%v", err)
	}
	if added != 0 {
		t.Errorf("换账号之后应当重设基线（0），实际 %d", added)
	}

	// 新账号自己的增量
	if _, err := data.RecordClientTraffic("dev-1", "b@example.com", 380*trafficMB, day, 4); err != nil {
		t.Fatalf("记录失败：%v", err)
	}

	aTotal, _ := data.AccountTrafficFor("a@example.com", day)
	bTotal, _ := data.AccountTrafficFor("b@example.com", day)

	if aTotal != 200*trafficMB {
		t.Errorf("a 应当是 200MB，实际 %d", aTotal)
	}
	if bTotal != 30*trafficMB {
		t.Errorf("b 应当是 30MB（换账号那一刻的 350MB 不算它的），实际 %d", bTotal)
	}
}

// TestAccountTrafficTotalsRanges：区间查询（今天 / 昨天 / 近 7 天 / 全部）。
//
// 后台那个「今天 / 昨天 / 近 7 天 / 近 30 天 / 全部」的切换就靠它。
func TestAccountTrafficTotalsRanges(t *testing.T) {
	data := openStatsStore(t)

	now := time.Now()
	today := now.Format("2006-01-02")
	yesterday := now.AddDate(0, 0, -1).Format("2006-01-02")
	weekAgo := now.AddDate(0, 0, -6).Format("2006-01-02")
	old := now.AddDate(0, 0, -40).Format("2006-01-02")

	seedClientTraffic(t, data, "u@example.com", today, 100*trafficMB)
	seedClientTraffic(t, data, "u@example.com", yesterday, 50*trafficMB)
	seedClientTraffic(t, data, "u@example.com", weekAgo, 7*trafficMB)
	// 40 天前那条：只在"全部"里出现
	seedClientTraffic(t, data, "u@example.com", old, 3*trafficMB)

	cases := []struct {
		name     string
		from, to string
		want     int64
	}{
		{"今天", today, today, 100 * trafficMB},
		{"昨天", yesterday, yesterday, 50 * trafficMB},
		{"近 7 天", weekAgo, today, 157 * trafficMB},
		{"全部", "", today, 160 * trafficMB},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			totals, err := data.AccountTrafficTotals(testCase.from, testCase.to)
			if err != nil {
				t.Fatalf("查询失败：%v", err)
			}

			if len(totals) != 1 {
				t.Fatalf("应当只有一个账号，实际 %d", len(totals))
			}

			if totals[0].UsedBytes != testCase.want {
				t.Errorf("%s 应当是 %d，实际 %d", testCase.name, testCase.want, totals[0].UsedBytes)
			}
		})
	}
}

// TestAccountTrafficDays：账号详情页的按天明细只返回**有上报的天**。
//
// "没有上报的那天"不是"用了 0" —— 页面不该给它编一根 0 高的柱子。
func TestAccountTrafficDays(t *testing.T) {
	data := openStatsStore(t)

	now := time.Now()
	today := now.Format("2006-01-02")
	yesterday := now.AddDate(0, 0, -1).Format("2006-01-02")
	// 前天：故意不写（模拟"那天客户端没连过"）
	twoDaysAgo := now.AddDate(0, 0, -2).Format("2006-01-02")

	seedClientTraffic(t, data, "u@example.com", yesterday, 10*trafficMB)
	seedClientTraffic(t, data, "u@example.com", today, 20*trafficMB)

	days, err := data.AccountTrafficDays("u@example.com", twoDaysAgo, today)
	if err != nil {
		t.Fatalf("查询失败：%v", err)
	}

	if len(days) != 2 {
		t.Fatalf("应当只有 2 天有数据，实际 %d", len(days))
	}
	if days[0].Day != yesterday || days[1].Day != today {
		t.Errorf("应当按天升序且只含有数据的天，实际 %v", days)
	}
}

// seedClientTraffic 往某一天写一笔用量。
//
// 只用**生产接口**（RecordClientTraffic）凑出来：它接受 day 参数，
// 所以"先报一个基线 0、再报 bytes"就能在任意一天记下 bytes ——
// 不需要为了测试给 store 加一个只有测试会用的后门方法。
func seedClientTraffic(t *testing.T, data *store.Store, accountID, day string, bytes int64) {
	t.Helper()

	deviceID := "seed-" + accountID + "-" + day

	if _, err := data.RecordClientTraffic(deviceID, accountID, 0, day, 1); err != nil {
		t.Fatalf("写入历史用量失败：%v", err)
	}

	if _, err := data.RecordClientTraffic(deviceID, accountID, bytes, day, 2); err != nil {
		t.Fatalf("写入历史用量失败：%v", err)
	}
}
