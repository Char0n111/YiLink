package store

import (
	"testing"
	"time"
)

// baseTick 取一个固定时刻，避免测试跨月/跨年跑出不同结果。
func baseTick() int64 {
	return time.Date(2026, 3, 10, 15, 40, 0, 0, time.Local).Unix()
}

// TestNextResetAfterKeepsPhase 是「包月会员」的核心保证：
//
// 归零之后的下一次必须从**上一次归零时刻**往后推，而不是从 now 起算。
// 如果从 now 起算，服务停机一次、机器晚跑几分钟，账单日就会一路往后漂。
func TestNextResetAfterKeepsPhase(t *testing.T) {
	base := baseTick()
	const thirtyDays = int64(30 * 24 * 3600)

	cases := []struct {
		name string
		now  int64
		want int64
	}{
		{"刚归零一秒后", base + 1, base + thirtyDays},
		{"周期边界前一刻", base + thirtyDays - 1, base + thirtyDays},
		{"正好到边界", base + thirtyDays, base + 2*thirtyDays},
		{"停机 95 天（跳过 3 轮）", base + 95*24*3600, base + 4*thirtyDays},
		{"停机 400 天", base + 400*24*3600, base + 14*thirtyDays},
	}

	for _, c := range cases {
		got := NextResetAfter(ResetModeInterval, 0, 30, base, c.now)
		if got != c.want {
			t.Fatalf("%s: NextResetAfter = %d (%s)，期望 %d (%s)",
				c.name, got, time.Unix(got, 0).Format("2006-01-02 15:04"),
				c.want, time.Unix(c.want, 0).Format("2006-01-02 15:04"))
		}
	}
}

// TestNextResetAfterDailyAlignsMidnight 每天模式必须对齐到 00:00，
// 而不是"每隔 24 小时"。
func TestNextResetAfterDailyAlignsMidnight(t *testing.T) {
	base := time.Date(2026, 3, 10, 0, 0, 0, 0, time.Local).Unix()

	got := NextResetAfter(ResetModeDaily, 0, 0, base, base+3600)
	want := time.Date(2026, 3, 11, 0, 0, 0, 0, time.Local).Unix()
	if got != want {
		t.Fatalf("daily = %s，期望 %s",
			time.Unix(got, 0).Format("2006-01-02 15:04"),
			time.Unix(want, 0).Format("2006-01-02 15:04"))
	}

	// 停机 5 天：一次跳到明天 00:00，不是逐天补 5 次。
	got = NextResetAfter(ResetModeDaily, 0, 0, base, base+5*24*3600+60)
	want = time.Date(2026, 3, 16, 0, 0, 0, 0, time.Local).Unix()
	if got != want {
		t.Fatalf("daily 停机 5 天 = %s，期望 %s",
			time.Unix(got, 0).Format("2006-01-02 15:04"),
			time.Unix(want, 0).Format("2006-01-02 15:04"))
	}
}

// TestNextResetAfterMonthly 每月模式从上次时刻按月推进，day 固定在 15 号。
func TestNextResetAfterMonthly(t *testing.T) {
	from := time.Date(2026, 3, 15, 0, 0, 0, 0, time.Local).Unix()

	got := NextResetAfter(ResetModeMonthly, 15, 0, from, from+3600)
	want := time.Date(2026, 4, 15, 0, 0, 0, 0, time.Local).Unix()
	if got != want {
		t.Fatalf("monthly = %s，期望 %s",
			time.Unix(got, 0).Format("2006-01-02 15:04"),
			time.Unix(want, 0).Format("2006-01-02 15:04"))
	}

	// 停机 3 个月：直接推到未来的 15 号，相位不变。
	got = NextResetAfter(ResetModeMonthly, 15, 0, from, from+100*24*3600)
	want = time.Date(2026, 7, 15, 0, 0, 0, 0, time.Local).Unix()
	if got != want {
		t.Fatalf("monthly 停机后 = %s，期望 %s",
			time.Unix(got, 0).Format("2006-01-02 15:04"),
			time.Unix(want, 0).Format("2006-01-02 15:04"))
	}
}

// TestNextResetAfterFallsBack 没有历史时刻（老数据 traffic_reset_at=0）时
// 退回首次计算；none 永远返回 0。
func TestNextResetAfterFallsBack(t *testing.T) {
	base := baseTick()

	if got := NextResetAfter(ResetModeInterval, 0, 30, 0, base); got != NextResetAt(ResetModeInterval, 0, 30, base) {
		t.Fatalf("from=0 应退回 NextResetAt，得到 %d", got)
	}
	if got := NextResetAfter(ResetModeNone, 0, 0, base, base+3600); got != 0 {
		t.Fatalf("none 应返回 0，得到 %d", got)
	}
	if got := NextResetAfter(ResetModeInterval, 0, 0, base, base+3600); got != 0 {
		t.Fatalf("interval 天数为 0 应返回 0，得到 %d", got)
	}
}

// TestNextResetAtIntervalFromGrant 分配套餐时首次计算从当刻起算 N 天 ——
// 「买了 30 天会员，30 天后清一次流量」。
func TestNextResetAtIntervalFromGrant(t *testing.T) {
	base := baseTick()
	got := NextResetAt(ResetModeInterval, 0, 30, base)
	want := base + 30*24*3600
	if got != want {
		t.Fatalf("首次 = %d，期望 %d", got, want)
	}
}
