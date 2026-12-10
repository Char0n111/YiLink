package store_test

import (
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/cupzz/cncp-server/internal/store"
)

// ===========================================================================
// 后台「数据统计」的数据层
// ===========================================================================
// 这一层最容易错的是**每日增量的算法**：上游只给"账号累计用量"，
// 而"今天用了多少"要靠跨天相减推出来。错了不会报错，只会让趋势图
// 永远偏高或偏低 —— 而站长是拿它判断"这批用户值不值"的。

func openStatsStore(t *testing.T) *store.Store {
	t.Helper()

	data, err := store.Open(filepath.Join(t.TempDir(), "cncp.db"))
	if err != nil {
		t.Fatalf("打开数据库失败：%v", err)
	}
	t.Cleanup(func() { data.Close() })

	return data
}

// seedUsageAccount 建一个账号。
//
// ⚠️ QQ 必须**每个账号都不同**：accounts.qq 上有 UNIQUE 索引，
// 用固定值的话第二个账号就插不进去了（第一版就是这么失败的）。
func seedUsageAccount(t *testing.T, data *store.Store, accountID string) {
	t.Helper()

	sum := 0
	for _, r := range accountID {
		sum += int(r)
	}

	if err := data.UpsertAccount(store.Account{
		AccountID: accountID, Email: accountID,
		QQ:           "3000" + strconv.Itoa(1000+sum%9000),
		Status:       "active",
		PasswordHash: "x", CreatedAt: time.Now().Unix(),
	}); err != nil {
		t.Fatalf("写入账号失败：%v", err)
	}
}

// grantTraffic 给账号加一条套餐（用来让"账号累计用量"有东西可读）。
func grantTraffic(t *testing.T, data *store.Store, accountID, grantID string, usedBytes int64) {
	t.Helper()

	if err := data.InsertAccountPlan(store.AccountPlan{
		AccountID: accountID, GrantID: grantID, Title: "测试套餐",
		ServiceStatus: "normal", ExpiresAt: time.Now().Add(24 * time.Hour).Unix(),
		DeviceLimit: 1, TrafficLimitBytes: 100 * 1024 * 1024 * 1024,
		LastUsedBytes: usedBytes,
	}); err != nil {
		t.Fatalf("写入套餐失败：%v", err)
	}
}

// TestDailyUsageDeltaIsComputedAcrossDays 是这一组的主用例。
//
// 场景：昨天用了 1GB（账号累计 1GB），今天又用了 0.5GB（累计 1.5GB）。
// 那么今天的**增量**应当是 0.5GB，而不是 1.5GB（那是累计值）。
func TestDailyUsageDeltaIsComputedAcrossDays(t *testing.T) {
	data := openStatsStore(t)
	seedUsageAccount(t, data, "u@example.com")

	const gb = 1024 * 1024 * 1024

	// ---- 昨天：累计 1GB ----
	yesterday := time.Now().AddDate(0, 0, -1).Format("2006-01-02")
	if err := data.RecordDailyUsage("u@example.com", 1*gb, yesterday, 1); err != nil {
		t.Fatalf("写入昨天的快照失败：%v", err)
	}

	// ---- 今天：累计 1.5GB ----
	today := time.Now().Format("2006-01-02")
	if err := data.RecordDailyUsage("u@example.com", 3*gb/2, today, 2); err != nil {
		t.Fatalf("写入今天的快照失败：%v", err)
	}

	series, err := data.TrafficSeries(3, time.Now())
	if err != nil {
		t.Fatalf("读趋势失败：%v", err)
	}

	if len(series) != 3 {
		t.Fatalf("应当返回 3 天的序列，实际 %d", len(series))
	}

	// 昨天是"第一行"，没有更早的数据可比 → 增量记 **0**。
	//
	// ⚠️ 这里以前是"记成累计值本身（1GB）"，也就是"把账号的历史累计当成
	// 那一天的流量"。线上实测的后果：趋势图第一根柱子 962GB、
	// 账号表「7 天用量」显示 887GB —— 而那是线路几个月攒下来的总量。
	// 不知道就该记 0（页面也写着"从此功能上线当天开始积累，历史补不回来"）。
	if got := series[1].Bytes; got != 0 {
		t.Errorf("首次观测没有基准时增量应当是 0，实际 %d", got)
	}

	// 今天是累计 1.5GB − 昨天 1GB = 0.5GB
	if got := series[2].Bytes; got != gb/2 {
		t.Errorf("今天的增量应当是 %d，实际 %d", gb/2, got)
	}
}

// TestSameDayObservationsAccumulate：同一天观测多次，增量要**累加**而不是覆盖。
//
// 用户反复取配置（每次连接都会取一次）时，这一条决定了数字对不对：
// 覆盖的话，一天里最后那次观测的差值就是全部，"今天用了多少"会漏掉前面几次。
func TestSameDayObservationsAccumulate(t *testing.T) {
	data := openStatsStore(t)
	seedUsageAccount(t, data, "u@example.com")

	const mb = 1024 * 1024
	today := time.Now().Format("2006-01-02")

	yesterday := time.Now().AddDate(0, 0, -1).Format("2006-01-02")
	if err := data.RecordDailyUsage("u@example.com", 100*mb, yesterday, 1); err != nil {
		t.Fatalf("写入昨天失败：%v", err)
	}

	// 今天三次观测：110 → 130 → 150（累计）
	for _, used := range []int64{110 * mb, 130 * mb, 150 * mb} {
		if err := data.RecordDailyUsage("u@example.com", used, today, 2); err != nil {
			t.Fatalf("写入今天失败：%v", err)
		}
	}

	series, err := data.TrafficSeries(2, time.Now())
	if err != nil {
		t.Fatalf("读趋势失败：%v", err)
	}

	// 今天增量 = 150 − 100 = 50MB（多段累加的结果与一次算出来的一样）
	if got := series[1].Bytes; got != 50*mb {
		t.Errorf("今天的增量应当是 %d，实际 %d", 50*mb, got)
	}
}

// TestUsageResetDoesNotProduceNegativeDelta：撤销/重发套餐让累计值变小 → 增量记 0。
//
// 记负数的话趋势图会出现朝下的柱子，而用户并没有"还流量"。
func TestUsageResetDoesNotProduceNegativeDelta(t *testing.T) {
	data := openStatsStore(t)
	seedUsageAccount(t, data, "u@example.com")

	const gb = 1024 * 1024 * 1024

	yesterday := time.Now().AddDate(0, 0, -1).Format("2006-01-02")
	if err := data.RecordDailyUsage("u@example.com", 5*gb, yesterday, 1); err != nil {
		t.Fatalf("写入昨天失败：%v", err)
	}

	// 今天累计变成 1GB（套餐被重发，计数器归零后重新计）
	today := time.Now().Format("2006-01-02")
	if err := data.RecordDailyUsage("u@example.com", 1*gb, today, 2); err != nil {
		t.Fatalf("写入今天失败：%v", err)
	}

	series, err := data.TrafficSeries(2, time.Now())
	if err != nil {
		t.Fatalf("读趋势失败：%v", err)
	}

	if got := series[1].Bytes; got != 0 {
		t.Errorf("累计值变小那天应当记 0，实际 %d", got)
	}
}

// TestRegistrationSeriesFillsEmptyDays：没有注册的日期要补 0。
//
// 缺了日期会让柱子被挤在一起，"那天没人注册"和"那天没数据"就分不清了。
func TestRegistrationSeriesFillsEmptyDays(t *testing.T) {
	data := openStatsStore(t)

	now := time.Now()

	// 今天注册一个
	if err := data.UpsertAccount(store.Account{
		AccountID: "today@example.com", Email: "today@example.com", QQ: "1",
		PasswordHash: "x", Status: "active", CreatedAt: now.Unix(),
	}); err != nil {
		t.Fatalf("写入账号失败：%v", err)
	}

	// 三天前注册一个
	if err := data.UpsertAccount(store.Account{
		AccountID: "old@example.com", Email: "old@example.com", QQ: "2",
		PasswordHash: "x", Status: "active",
		CreatedAt: now.AddDate(0, 0, -3).Unix(),
	}); err != nil {
		t.Fatalf("写入账号失败：%v", err)
	}

	series, err := data.RegistrationSeries(5, now)
	if err != nil {
		t.Fatalf("读注册趋势失败：%v", err)
	}

	if len(series) != 5 {
		t.Fatalf("应当返回 5 天，实际 %d", len(series))
	}

	// 最后一天是今天
	if got := series[4].Count; got != 1 {
		t.Errorf("今天应当有 1 个注册，实际 %d", got)
	}

	// 倒数第 4 天是三天前
	if got := series[1].Count; got != 1 {
		t.Errorf("三天前应当有 1 个注册，实际 %d", got)
	}

	// 中间那几天是 0（而不是缺行）
	for _, index := range []int{2, 3} {
		if series[index].Count != 0 {
			t.Errorf("第 %d 天应当补 0，实际 %d", index, series[index].Count)
		}
		if series[index].Day == "" {
			t.Errorf("第 %d 天的日期不该为空", index)
		}
	}

	// 日期必须连续递增（图表按这个顺序画柱子）
	for index := 1; index < len(series); index++ {
		if series[index].Day <= series[index-1].Day {
			t.Fatalf("日期没有递增：%v", series)
		}
	}
}

// TestAccountUsageOverviewAggregates：账号明细的聚合。
func TestAccountUsageOverviewAggregates(t *testing.T) {
	data := openStatsStore(t)

	const gb = 1024 * 1024 * 1024

	seedUsageAccount(t, data, "heavy@example.com")
	seedUsageAccount(t, data, "light@example.com")

	grantTraffic(t, data, "heavy@example.com", "g_heavy1", 30*gb)

	// 两条套餐：一条限量、一条不限量 → 整个账号应当显示"不限量"（-1）
	grantTraffic(t, data, "light@example.com", "g_light1", 1*gb)
	if err := data.InsertAccountPlan(store.AccountPlan{
		AccountID: "light@example.com", GrantID: "g_light2", Title: "不限量",
		ServiceStatus: "normal", ExpiresAt: time.Now().Add(24 * time.Hour).Unix(),
		DeviceLimit: 1, TrafficLimitBytes: 0, LastUsedBytes: 2 * gb,
	}); err != nil {
		t.Fatalf("写入不限量套餐失败：%v", err)
	}

	// 今天两家的用量。
	//
	// ⚠️ 先写一条"昨天"的基准行：**第一次观测没有基准时增量记 0**
	// （见 RecordDailyUsage 里那段说明 —— 否则第一天的增量会等于账号的历史累计）。
	// 于是昨天 0 → 今天 5G，增量才是 5G。
	yesterday := time.Now().AddDate(0, 0, -1).Format("2006-01-02")

	for _, id := range []string{"heavy@example.com", "light@example.com"} {
		if err := data.RecordDailyUsage(id, 0, yesterday, 1); err != nil {
			t.Fatalf("写入基准用量失败：%v", err)
		}
	}

	today := time.Now().Format("2006-01-02")
	if err := data.RecordDailyUsage("heavy@example.com", 5*gb, today, 1); err != nil {
		t.Fatalf("写入用量失败：%v", err)
	}
	if err := data.RecordDailyUsage("light@example.com", 2*gb, today, 1); err != nil {
		t.Fatalf("写入用量失败：%v", err)
	}

	overview, err := data.AccountUsageOverview(time.Now())
	if err != nil {
		t.Fatalf("读账号用量失败：%v", err)
	}

	byID := map[string]store.AccountUsage{}
	for _, item := range overview {
		byID[item.AccountID] = item
	}

	heavy, ok := byID["heavy@example.com"]
	if !ok {
		t.Fatal("缺少 heavy 账号")
	}
	if heavy.GrantBytes != 30*gb {
		t.Errorf("heavy 已用应当是 %d，实际 %d", 30*gb, heavy.GrantBytes)
	}
	if heavy.LimitBytes != 100*gb {
		t.Errorf("heavy 额度应当是 %d，实际 %d", 100*gb, heavy.LimitBytes)
	}
	if heavy.RemainingBytes != 70*gb {
		t.Errorf("heavy 剩余应当是 %d，实际 %d", 70*gb, heavy.RemainingBytes)
	}
	if heavy.Traffic30d != 5*gb {
		t.Errorf("heavy 近 30 天用量应当是 %d，实际 %d", 5*gb, heavy.Traffic30d)
	}

	light, ok := byID["light@example.com"]
	if !ok {
		t.Fatal("缺少 light 账号")
	}
	if light.LimitBytes != 0 {
		t.Errorf("有一条不限量套餐时额度应当是 0（不限），实际 %d", light.LimitBytes)
	}
	if light.RemainingBytes != -1 {
		t.Errorf("不限量时剩余应当用 -1 表示，实际 %d", light.RemainingBytes)
	}

	// 排序：按已用流量倒序 —— 站长打开页面就是想看谁用得最多
	if overview[0].AccountID != "heavy@example.com" {
		t.Errorf("应当按已用流量倒序，第一行是 %s", overview[0].AccountID)
	}
}

// TestConnectionSecondsAccumulatePerDevice：在线时长按"账号+设备+天"累加。
//
// 同一个账号两台设备同时在线时合并成一行的话，"两台各 1 小时"会变成 1 小时。
func TestConnectionSecondsAccumulatePerDevice(t *testing.T) {
	data := openStatsStore(t)
	today := time.Now().Format("2006-01-02")

	for _, device := range []string{"d_a", "d_b"} {
		for range 2 {
			if err := data.AddConnectionSeconds("u@example.com", device, today, 1800, 1); err != nil {
				t.Fatalf("累加失败：%v", err)
			}
		}
	}

	series, err := data.ConnectionSeries(1, time.Now())
	if err != nil {
		t.Fatalf("读在线时长失败：%v", err)
	}

	// 两台设备 × 2 段 × 1800 秒 = 7200 秒
	if got := series[0].Seconds; got != 7200 {
		t.Errorf("在线时长应当是 7200 秒，实际 %d", got)
	}
}

// TestDeleteOldDailyStats：清理旧统计（保留期内不能删）。
func TestDeleteOldDailyStats(t *testing.T) {
	data := openStatsStore(t)
	seedUsageAccount(t, data, "u@example.com")

	if err := data.RecordDailyUsage("u@example.com", 100, "2020-01-01", 1); err != nil {
		t.Fatalf("写入旧数据失败：%v", err)
	}
	if err := data.RecordDailyUsage("u@example.com", 200, time.Now().Format("2006-01-02"), 1); err != nil {
		t.Fatalf("写入新数据失败：%v", err)
	}

	cutoff := time.Now().AddDate(0, 0, -400).Format("2006-01-02")
	removed, err := data.DeleteOldDailyStats(cutoff)
	if err != nil {
		t.Fatalf("清理失败：%v", err)
	}
	if removed != 1 {
		t.Errorf("应当只删掉那条 2020 年的记录，实际删了 %d 条", removed)
	}

	series, err := data.TrafficSeries(1, time.Now())
	if err != nil {
		t.Fatalf("读趋势失败：%v", err)
	}
	if series[0].Bytes == 0 {
		t.Error("保留期内的数据不该被删掉")
	}
}
