package store_test

import (
	"testing"
)

// 这一组测的是 2026-11 口径事故之后新增的三个东西：
//
//	AddGrantUsage          客户端上报的增量记到"当前生效的那条套餐"
//	ResetAllTraffic        后台一键清零
//	FindInflatedGrantUsage 找出历史上被上游共享累计污染的数据
//
// 背景见 internal/store/traffic_reset.go 的文件头。

const testMB = 1024 * 1024

// TestAddGrantUsageGoesToLatestGrant 确认增量只落在最新那条未撤销套餐上。
//
// 账号同时挂着两条时，客户端计数器是整个内核的，分不出流量属于哪一条。
// 按条各加一次会让"两条都满"，而实际只有一条在承载流量 —— 所以只记最新。
func TestAddGrantUsageGoesToLatestGrant(t *testing.T) {
	data := openStatsStore(t)
	seedUsageAccount(t, data, "u@example.com")

	grantTraffic(t, data, "u@example.com", "g_old", 0)
	grantTraffic(t, data, "u@example.com", "g_new", 0)

	if err := data.AddGrantUsage("u@example.com", 5*testMB, 100); err != nil {
		t.Fatalf("累加用量失败：%v", err)
	}

	oldGrant, err := data.AccountPlanByGrant("u@example.com", "g_old")
	if err != nil {
		t.Fatalf("读取旧套餐失败：%v", err)
	}

	if oldGrant.LastUsedBytes != 0 {
		t.Errorf("旧套餐不该被计流量，得到 %d", oldGrant.LastUsedBytes)
	}

	newGrant, err := data.AccountPlanByGrant("u@example.com", "g_new")
	if err != nil {
		t.Fatalf("读取新套餐失败：%v", err)
	}

	if newGrant.LastUsedBytes != 5*testMB {
		t.Errorf("新套餐应有 %d，得到 %d", 5*testMB, newGrant.LastUsedBytes)
	}

	// 第二次上报继续累加，不是覆盖。
	if err := data.AddGrantUsage("u@example.com", 3*testMB, 200); err != nil {
		t.Fatalf("再次累加失败：%v", err)
	}

	newGrant, err = data.AccountPlanByGrant("u@example.com", "g_new")
	if err != nil {
		t.Fatalf("读取新套餐失败：%v", err)
	}

	if newGrant.LastUsedBytes != 8*testMB {
		t.Errorf("累加后应有 %d，得到 %d", 8*testMB, newGrant.LastUsedBytes)
	}
}

// TestAddGrantUsageIgnoresNonPositiveDelta 确认 0 与负数不会写库。
//
// 负数来自"客户端计数器倒退"（内核重启），RecordClientTraffic 已经把它
// 归成 0 了新基线；这里再兜一层，免得别的调用方传进来把用量减掉。
func TestAddGrantUsageIgnoresNonPositiveDelta(t *testing.T) {
	data := openStatsStore(t)
	seedUsageAccount(t, data, "u@example.com")
	grantTraffic(t, data, "u@example.com", "g_one", 7*testMB)

	if err := data.AddGrantUsage("u@example.com", 0, 100); err != nil {
		t.Fatalf("delta=0 不该报错：%v", err)
	}

	if err := data.AddGrantUsage("u@example.com", -5*testMB, 100); err != nil {
		t.Fatalf("delta<0 不该报错：%v", err)
	}

	grant, err := data.AccountPlanByGrant("u@example.com", "g_one")
	if err != nil {
		t.Fatalf("读取套餐失败：%v", err)
	}

	if grant.LastUsedBytes != 7*testMB {
		t.Errorf("用量不该变，得到 %d", grant.LastUsedBytes)
	}
}

// TestResetAllTrafficClearsEveryGrant 确认一键清零把所有人的用量归零，
// 并且**不改**下次自动重置时刻（重置用量 ≠ 改重置周期）。
func TestResetAllTrafficClearsEveryGrant(t *testing.T) {
	data := openStatsStore(t)
	seedUsageAccount(t, data, "a@example.com")
	seedUsageAccount(t, data, "b@example.com")

	grantTraffic(t, data, "a@example.com", "g_a", 9*testMB)
	grantTraffic(t, data, "b@example.com", "g_b", 4*testMB)

	// 给 a 的那条设一个下次归零时刻，验证它不被抹掉。
	const nextReset = int64(1893456000) // 2030-01-01

	if _, err := data.ResetAccountTraffic("a@example.com", nextReset, 500); err != nil {
		t.Fatalf("设置下次归零失败：%v", err)
	}

	// 上一句已经把 a 的用量清零了，重新加点回去，再测全局一键。
	if err := data.AddGrantUsage("a@example.com", 6*testMB, 600); err != nil {
		t.Fatalf("重新累加失败：%v", err)
	}

	affected, err := data.ResetAllTraffic(0, 700)
	if err != nil {
		t.Fatalf("一键重置失败：%v", err)
	}

	if affected != 2 {
		t.Errorf("应当清 2 条，实际 %d", affected)
	}

	for _, pair := range [][2]string{{"a@example.com", "g_a"}, {"b@example.com", "g_b"}} {
		grant, err := data.AccountPlanByGrant(pair[0], pair[1])
		if err != nil {
			t.Fatalf("读取 %s 的套餐失败：%v", pair[0], err)
		}

		if grant.LastUsedBytes != 0 {
			t.Errorf("%s 的用量应归零，得到 %d", pair[0], grant.LastUsedBytes)
		}
	}

	grantA, err := data.AccountPlanByGrant("a@example.com", "g_a")
	if err != nil {
		t.Fatalf("读取 a 的套餐失败：%v", err)
	}

	if grantA.TrafficResetAt != nextReset {
		t.Errorf("下次归零时刻不该被改，期望 %d，得到 %d", nextReset, grantA.TrafficResetAt)
	}
}

// TestFindInflatedGrantUsageFlagsSharedLineValues 确认污染判定：
// 已用量超过该账号客户端上报总量的，就是被共享线路累计污染过的数据。
func TestFindInflatedGrantUsageFlagsSharedLineValues(t *testing.T) {
	data := openStatsStore(t)
	seedUsageAccount(t, data, "u@example.com")

	// 账号真实上报：第一次 8 MB 只建基线（不记），第二次 16 MB 记 8 MB 增量。
	if _, err := data.RecordClientTraffic("dev-1", "u@example.com", 8*testMB, "2026-11-07", 100); err != nil {
		t.Fatalf("写入客户端用量失败：%v", err)
	}

	if _, err := data.RecordClientTraffic("dev-1", "u@example.com", 16*testMB, "2026-11-07", 200); err != nil {
		t.Fatalf("写入客户端用量失败：%v", err)
	}

	// 套餐上的已用量被历史数据污染成 2TB。
	grantTraffic(t, data, "u@example.com", "g_bad", 2*1024*1024*testMB)

	items, err := data.FindInflatedGrantUsage(10)
	if err != nil {
		t.Fatalf("查询异常用量失败：%v", err)
	}

	if len(items) != 1 {
		t.Fatalf("应当找出 1 条，实际 %d", len(items))
	}

	if items[0].GrantID != "g_bad" {
		t.Errorf("找出的 grant 不对：%s", items[0].GrantID)
	}

	// 首次上报只建基线，所以累计进来的是第二次的增量 8 MB。
	if items[0].ReportedBytes != 8*testMB {
		t.Errorf("上报总量应为 %d，得到 %d", 8*testMB, items[0].ReportedBytes)
	}
}
