package store_test

import (
	"testing"
	"time"
)

// ===========================================================================
// 公开连接统计（app_stats）
// ===========================================================================
// 这块数据驱动客户端首页底部的「今日连接 / 总连接」。最容易错、也最容易被
// 忽略的是**跨天**：today_connections 只在有人取配置（RecordConnection）时
// 才会被清零，而公开接口在没人连的时候也会被读到 —— 于是过了零点之后，
// 只要还没有新连接，所有人看到的都是**昨天**的今日连接。

// TestPublicStatsTodayResetsAcrossMidnight：跨天且尚无新连接时，今日连接必须是 0。
func TestPublicStatsTodayResetsAcrossMidnight(t *testing.T) {
	data := openStatsStore(t)

	now := time.Now()
	yesterday := now.AddDate(0, 0, -1)

	// 昨天连了 3 次：today_date 会停在昨天。
	for i := 0; i < 3; i++ {
		if err := data.RecordConnection(yesterday); err != nil {
			t.Fatalf("记录昨天的连接失败：%v", err)
		}
	}

	stats, err := data.GetPublicStats(now)
	if err != nil {
		t.Fatalf("读公开统计失败：%v", err)
	}

	if stats.TodayConnections != 0 {
		t.Errorf("跨天后今日连接应当是 0，实际 %d（显示了昨天的计数）", stats.TodayConnections)
	}
	if stats.TotalConnections != 3 {
		t.Errorf("总连接应当是 3，实际 %d", stats.TotalConnections)
	}
}

// TestPublicStatsCountsSameDay：同一天内的连接要正常累计，且总连接不清零。
func TestPublicStatsCountsSameDay(t *testing.T) {
	data := openStatsStore(t)

	now := time.Now()
	for i := 0; i < 2; i++ {
		if err := data.RecordConnection(now); err != nil {
			t.Fatalf("记录连接失败：%v", err)
		}
	}

	stats, err := data.GetPublicStats(now)
	if err != nil {
		t.Fatalf("读公开统计失败：%v", err)
	}

	if stats.TodayConnections != 2 {
		t.Errorf("今日连接应当是 2，实际 %d", stats.TodayConnections)
	}
	if stats.TotalConnections != 2 {
		t.Errorf("总连接应当是 2，实际 %d", stats.TotalConnections)
	}
}

// TestPublicStatsEmptyIsZero：从没连过时返回全 0，而不是报错。
func TestPublicStatsEmptyIsZero(t *testing.T) {
	data := openStatsStore(t)

	stats, err := data.GetPublicStats(time.Now())
	if err != nil {
		t.Fatalf("读公开统计失败：%v", err)
	}
	if stats.TodayConnections != 0 || stats.TotalConnections != 0 {
		t.Errorf("空库应当是 0/0，实际 %d/%d", stats.TodayConnections, stats.TotalConnections)
	}
}
