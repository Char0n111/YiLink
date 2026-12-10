package store_test

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/cupzz/cncp-server/internal/store"
)

// ===========================================================================
// 「在线用户」页的数据源
// ===========================================================================
// 这里钉住的 bug：OnlineUsers 的 SQL 有三个占位符（今日时长、近 7 天流量、
// 心跳截止线），实参曾经错位 —— 拿"日期字符串"去和"Unix 时间戳"比较。
// SQLite 里数值永远小于文本，心跳条件恒为假，页面永远显示 0 个在线。
// 纯看代码很难看出来（三处都是合法的 "?"），必须用真实数据钉住。
func TestOnlineUsersReturnsRecentHeartbeats(t *testing.T) {
	handle, err := store.Open(filepath.Join(t.TempDir(), "cncp.db"))
	if err != nil {
		t.Fatalf("打开数据库失败：%v", err)
	}
	t.Cleanup(func() { handle.Close() })

	now := time.Now()
	today := now.Format("2006-01-02")
	cutoff := now.Unix() - 5*60 // 在线阈值：5 分钟

	if err := handle.UpsertAccount(store.Account{
		AccountID: "u@example.com", Email: "u@example.com", QQ: "12345",
		PasswordHash: "x", Status: "active",
	}); err != nil {
		t.Fatalf("写入账号失败：%v", err)
	}

	if err := handle.UpsertDevice(store.Device{
		DeviceID: "d_online", AccountID: "u@example.com",
		Name: "测试手机", Platform: "android", Status: "active",
		CreatedAt: now.Unix(), LastSeenAt: now.Unix(),
	}); err != nil {
		t.Fatalf("写入设备失败：%v", err)
	}

	// 一台刚心跳过的设备（在线）和一台 10 分钟前心跳的（不在阈值内）。
	if err := handle.TouchConnectionCursor("d_online", "u@example.com", now.Unix()-30); err != nil {
		t.Fatalf("写心跳游标失败：%v", err)
	}
	if err := handle.TouchConnectionCursor("d_stale", "u@example.com", now.Unix()-10*60); err != nil {
		t.Fatalf("写心跳游标失败：%v", err)
	}

	// 客户端上报过代理流量（今日在线时长那一列不受它影响，这里顺带写一笔，
	// 确保用量表的写入不会影响在线查询的结果集大小）。
	if err := handle.RecordDailyUsage("u@example.com", 1024*1024, today, now.Unix()); err != nil {
		t.Fatalf("写每日用量失败：%v", err)
	}

	users, err := handle.OnlineUsers(cutoff, today)
	if err != nil {
		t.Fatalf("读取在线用户失败：%v", err)
	}

	if len(users) != 1 {
		t.Fatalf("应当恰好 1 台设备在线（阈值内的那台），实际 %d 台", len(users))
	}

	got := users[0]
	if got.DeviceID != "d_online" {
		t.Errorf("在线设备应为 d_online，实际 %q", got.DeviceID)
	}
	if got.QQ != "12345" {
		t.Errorf("应当带出账号的 QQ，实际 %q", got.QQ)
	}
	// 在线页不再展示流量（账号级流量只在「数据统计」页按时间段看），
	// 所以这里只钉住结果集与身份字段。
}
