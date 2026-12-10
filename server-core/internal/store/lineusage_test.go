package store_test

import (
	"testing"
	"time"

	"github.com/cupzz/cncp-server/internal/store"
)

// ===========================================================================
// 线路级用量：**这才是准确的**那个
// ===========================================================================
// ===========================================================================
// 被这条用例钉住的那个 bug（线上真实发生过）
// ===========================================================================
// 上游的 `subscription-userinfo` 只报"整条线路"的累计用量，而一条线路通常被
// 多个账号共用。第一版统计页把**账号级**的日增量相加来画趋势图 —— 但每个账号的
// 日增量都≈整条线路当天的增长，于是：
//
//	当天有 5 个账号取过配置 → 图上的流量是真实值的 5 倍
//
// 这个错误不会报错、也不会看起来离谱（数字总是"像那么回事"），
// 只是把带宽成本算成了 N 倍。所以必须有用例守着。

const lineGB = 1024 * 1024 * 1024

// TestLineTrafficIsTheRealGrowth 是核心用例：线路级日增量就是线路累计的日差。
func TestLineTrafficIsTheRealGrowth(t *testing.T) {
	data := openStatsStore(t)

	yesterday := time.Now().AddDate(0, 0, -1).Format("2006-01-02")
	today := time.Now().Format("2006-01-02")

	// 昨天线路累计 100GB，今天 150GB
	if err := data.RecordUpstreamDaily(3, 100*lineGB, 1024*lineGB, yesterday, 1); err != nil {
		t.Fatalf("写入昨天失败：%v", err)
	}
	if err := data.RecordUpstreamDaily(3, 150*lineGB, 1024*lineGB, today, 2); err != nil {
		t.Fatalf("写入今天失败：%v", err)
	}

	series, err := data.LineTrafficSeries(2, time.Now())
	if err != nil {
		t.Fatalf("读线路趋势失败：%v", err)
	}

	if len(series) != 2 {
		t.Fatalf("应当返回 2 天，实际 %d", len(series))
	}

	// 今天 = 150 − 100 = 50GB
	if got := series[1].Bytes; got != 50*lineGB {
		t.Errorf("今天的线路用量应当是 %d，实际 %d", 50*lineGB, got)
	}
}

// TestLineTrafficIsNotMultipliedByAccounts 把"旧算法的错"写成断言。
//
// 造三个人共用一条线路、当天都取了配置的场景，然后验证：
//
//	· 线路级图（新）→ 一条线路的真实增长
//	· 账号级相加（旧）→ 被放大的假数字
//
// 两边都断言，是为了让读代码的人一眼看到"为什么不能用账号级"。
func TestLineTrafficIsNotMultipliedByAccounts(t *testing.T) {
	data := openStatsStore(t)

	for _, id := range []string{"a@example.com", "b@example.com", "c@example.com"} {
		seedUsageAccount(t, data, id)
	}

	// 一条线路服务这三个账号
	for index, id := range []string{"a@example.com", "b@example.com", "c@example.com"} {
		grantTraffic(t, data, id, "g_shared"+string(rune('a'+index)), 200*lineGB)
	}

	today := time.Now().Format("2006-01-02")
	yesterday := time.Now().AddDate(0, 0, -1).Format("2006-01-02")

	// 昨天先各记一条基准（累计 0）：**第一次观测没有基准时增量记 0**，
	// 不先垫一条的话，今天算出来的增量会是 0 而不是 100GB。
	for _, id := range []string{"a@example.com", "b@example.com", "c@example.com"} {
		if err := data.RecordDailyUsage(id, 0, yesterday, 1); err != nil {
			t.Fatalf("写入昨天快照失败：%v", err)
		}
	}

	if err := data.RecordUpstreamDaily(3, 0, 1024*lineGB, yesterday, 1); err != nil {
		t.Fatalf("写入昨天线路快照失败：%v", err)
	}

	// 三个账号的"账号级累计"都跟着同一条线路走：都是 100GB
	for _, id := range []string{"a@example.com", "b@example.com", "c@example.com"} {
		if err := data.RecordDailyUsage(id, 100*lineGB, today, 1); err != nil {
			t.Fatalf("写入账号快照失败：%v", err)
		}
	}

	// 线路级的真实数字：当天线路累计 100GB
	if err := data.RecordUpstreamDaily(3, 100*lineGB, 1024*lineGB, today, 1); err != nil {
		t.Fatalf("写入线路快照失败：%v", err)
	}

	lineSeries, err := data.LineTrafficSeries(1, time.Now())
	if err != nil {
		t.Fatalf("读线路趋势失败：%v", err)
	}

	accountSeries, err := data.TrafficSeries(1, time.Now())
	if err != nil {
		t.Fatalf("读账号趋势失败：%v", err)
	}

	// 线路级：就是 100GB
	if lineSeries[0].Bytes != 100*lineGB {
		t.Errorf("线路级应当是 100GB，实际 %d", lineSeries[0].Bytes)
	}

	// 账号级相加：300GB —— 整整 3 倍。这就是页面不能再用它画图的理由。
	if accountSeries[0].Bytes != 300*lineGB {
		t.Errorf("账号级相加应当是 300GB（被放大 3 倍的那个数），实际 %d", accountSeries[0].Bytes)
	}
	if accountSeries[0].Bytes <= lineSeries[0].Bytes {
		t.Error("这条用例的意义就是展示账号级会被放大；如果两者相等，说明造的场景不对")
	}
}

// TestLineTrafficSameDayAccumulates：同一天多次观测要累加。
func TestLineTrafficSameDayAccumulates(t *testing.T) {
	data := openStatsStore(t)
	today := time.Now().Format("2006-01-02")

	// 100 → 130 → 150（同一天三次观测）
	for _, used := range []int64{100, 130, 150} {
		if err := data.RecordUpstreamDaily(3, used*lineGB, 1024*lineGB, today, 1); err != nil {
			t.Fatalf("写入失败：%v", err)
		}
	}

	series, err := data.LineTrafficSeries(1, time.Now())
	if err != nil {
		t.Fatalf("读趋势失败：%v", err)
	}

	// 同一天的三次观测：首次没有基准 → 0；之后 +30、+20 → 共 50GB
	//
	// ⚠️ 第一次观测**不能**记成"累计值本身"（那会记成 100GB）：线上实测的后果是
	// 趋势图第一根柱子 962GB，而那只是线路的历史累计。
	if got := series[0].Bytes; got != 50*lineGB {
		t.Errorf("同一天累加之后应当是 50GB（首次观测无基准记 0），实际 %d", got)
	}
}

// TestLineUsageOverviewReadsUpstreamDaily：线路卡片要读到**线路级**的数字。
//
// ===========================================================================
// 被这条用例钉住的 bug（线上实测到过）
// ===========================================================================
// 第一版从 `link_usage` 里找 slug 形如 `grant:<线路id>` 的行 —— 那种行不存在：
// `grant:` 后面跟的是**套餐的 grantID**，CAST 成整数全是 0、join 不上任何线路。
// 表现：后台「线路用量」和账号表的已用一律显示 `0 B / 不限`。
func TestLineUsageOverviewReadsUpstreamDaily(t *testing.T) {
	data := openStatsStore(t)

	seedUpstream(t, data, 9, "线路九")

	// 线路级快照（cncp.recordLineUsage 写的那种）
	if err := data.RecordUpstreamDaily(9, 812*lineGB, 1024*lineGB, "2026-09-21", 1); err != nil {
		t.Fatalf("写入线路快照失败：%v", err)
	}

	lines, err := data.LineUsageOverview()
	if err != nil {
		t.Fatalf("读线路用量失败：%v", err)
	}

	for _, line := range lines {
		if line.UpstreamID != 9 {
			continue
		}

		if line.Name != "线路九" {
			t.Errorf("线路名字应当是「线路九」，实际 %q", line.Name)
		}
		if line.UsedBytes != 812*lineGB {
			t.Errorf("已用应当是 812GB，实际 %d", line.UsedBytes)
		}
		if line.TotalBytes != 1024*lineGB {
			t.Errorf("上限应当是 1024GB，实际 %d", line.TotalBytes)
		}
		if line.ObservedAt == 0 {
			t.Error("应当带上观测时间 —— 页面靠它判断'有没有数据'")
		}

		return
	}

	t.Fatal("没找到线路 9")
}

// TestSharedUpstreamIsDetected：共用线路必须能被识别出来。
//
// 这是"账号的已用能不能显示"的唯一判据。
func TestSharedUpstreamIsDetected(t *testing.T) {
	data := openStatsStore(t)

	seedUsageAccount(t, data, "one@example.com")
	seedUsageAccount(t, data, "two@example.com")

	seedUpstream(t, data, 1, "线路一")
	seedUpstream(t, data, 2, "线路二")

	// 账号 one 独占线路 1，账号 two 独占线路 2 → 都不算共用
	grantTrafficOnUpstream(t, data, "one@example.com", "g_one00001", 1)
	grantTrafficOnUpstream(t, data, "two@example.com", "g_two00001", 2)

	shared, err := data.SharedUpstreamIDs()
	if err != nil {
		t.Fatalf("统计共用线路失败：%v", err)
	}
	if shared[1] || shared[2] {
		t.Errorf("独占线路不该被判成共用：%v", shared)
	}

	// 再加一个账号，也挂在线路 2 上 → 线路 2 变成共用
	seedUsageAccount(t, data, "three@example.com")
	grantTrafficOnUpstream(t, data, "three@example.com", "g_three0001", 2)

	shared, err = data.SharedUpstreamIDs()
	if err != nil {
		t.Fatalf("统计共用线路失败：%v", err)
	}
	if shared[1] {
		t.Error("线路 1 仍然只有 one 在用，不该判成共用")
	}
	if !shared[2] {
		t.Error("线路 2 现在被 two 和 three 共用，必须判成共用")
	}
}

// TestAccountUsageOverviewFlagsSharedUpstream：明细行上要带上这个标记，
// 否则页面无从判断该不该显示那个数字。
func TestAccountUsageOverviewFlagsSharedUpstream(t *testing.T) {
	data := openStatsStore(t)

	seedUsageAccount(t, data, "shared-a@example.com")
	seedUsageAccount(t, data, "shared-b@example.com")

	seedUpstream(t, data, 3, "共用线路")

	grantTrafficOnUpstream(t, data, "shared-a@example.com", "g_sa0000001", 3)
	grantTrafficOnUpstream(t, data, "shared-b@example.com", "g_sb0000001", 3)

	shared, err := data.SharedUpstreamIDs()
	if err != nil {
		t.Fatalf("统计共用线路失败：%v", err)
	}

	overview, err := data.AccountUsageOverview(time.Now())
	if err != nil {
		t.Fatalf("读账号用量失败：%v", err)
	}

	for _, item := range overview {
		if item.AccountID == "" {
			continue
		}

		want := item.UpstreamID > 0 && shared[item.UpstreamID]
		if item.SharedUpstream != want {
			t.Errorf("%s：SharedUpstream=%v，期望 %v（上游=%d）",
				item.AccountID, item.SharedUpstream, want, item.UpstreamID)
		}
		if item.UpstreamID != 3 {
			t.Errorf("%s：上游 id 应当是 3，实际 %d", item.AccountID, item.UpstreamID)
		}
	}
}

// TestLineUsageOverviewCountsAccounts：线路卡片要能显示"几个账号在共用"。
func TestLineUsageOverviewCountsAccounts(t *testing.T) {
	data := openStatsStore(t)

	if err := data.UpsertUpstream(store.Upstream{
		ID: 7, Name: "测试线路", URL: "https://up.example.com/sub", Enabled: true,
		ServiceStatus: "normal",
	}); err != nil {
		t.Fatalf("写入上游失败：%v", err)
	}

	seedUsageAccount(t, data, "line-a@example.com")
	seedUsageAccount(t, data, "line-b@example.com")
	grantTrafficOnUpstream(t, data, "line-a@example.com", "g_la0000001", 7)
	grantTrafficOnUpstream(t, data, "line-b@example.com", "g_lb0000001", 7)

	lines, err := data.LineUsageOverview()
	if err != nil {
		t.Fatalf("读线路用量失败：%v", err)
	}

	found := false
	for _, line := range lines {
		if line.UpstreamID != 7 {
			continue
		}

		found = true
		if line.Accounts != 2 {
			t.Errorf("线路 7 应当有 2 个账号在共用，实际 %d", line.Accounts)
		}
	}

	if !found {
		t.Error("没找到线路 7")
	}
}

// grantTrafficOnUpstream 给账号加一条挂指定线路的套餐。
//
// ⚠️ account_plans.upstream_id 有外键，所以调用方必须**先建好那条线路**
// （见 seedUpstream）—— 否则插套餐会 FOREIGN KEY constraint failed。
func grantTrafficOnUpstream(t *testing.T, data *store.Store, accountID, grantID string, upstreamID int64) {
	t.Helper()

	id := upstreamID
	if err := data.InsertAccountPlan(store.AccountPlan{
		AccountID: accountID, GrantID: grantID, Title: "测试套餐",
		ServiceStatus: "normal", ExpiresAt: time.Now().Add(24 * time.Hour).Unix(),
		DeviceLimit: 1, TrafficLimitBytes: 200 * lineGB,
		UpstreamID: &id,
	}); err != nil {
		t.Fatalf("写入套餐失败：%v", err)
	}
}

// seedUpstream 建一条上游线路（套餐要挂上去，外键才过得去）。
func seedUpstream(t *testing.T, data *store.Store, id int64, name string) {
	t.Helper()

	if err := data.UpsertUpstream(store.Upstream{
		ID: id, Name: name, URL: "https://up.example.com/sub", Enabled: true,
		ServiceStatus: "normal",
	}); err != nil {
		t.Fatalf("写入上游 %d 失败：%v", id, err)
	}
}
