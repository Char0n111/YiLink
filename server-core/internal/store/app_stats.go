package store

import (
	"fmt"
	"time"
)

// RecordConnection 每次取配置（即一次"连接"）时调用：总计数 +1、当日计数 +1。
//
// 跨天自动重置当日计数（today_date 不匹配时归零再 +1）。
func (s *Store) RecordConnection(now time.Time) error {
	day := now.Format("2006-01-02")

	// 先跨天重置
	if _, err := s.db.Exec(
		`UPDATE app_stats SET today_connections = 0 WHERE id = 1 AND today_date != ?`,
		day); err != nil {
		return fmt.Errorf("store: 重置日连接计数失败：%w", err)
	}

	// 用 INSERT ... ON CONFLICT：不管行存不存在都能正确计数。
	_, err := s.db.Exec(
		`INSERT INTO app_stats (id, total_connections, today_connections, today_date)
		 VALUES (1, 1, 1, ?)
		 ON CONFLICT(id) DO UPDATE SET
		   total_connections = total_connections + 1,
		   today_connections = CASE WHEN today_date = excluded.today_date
		                            THEN today_connections + 1 ELSE 1 END,
		   today_date = excluded.today_date`,
		day)
	if err != nil {
		return fmt.Errorf("store: failed to record the connection count：%w", err)
	}

	return nil
}

// OnlineDeviceCount 返回最近 thresholdSeconds 秒内有心跳的设备数。
func (s *Store) OnlineDeviceCount(thresholdSeconds int64) (int, error) {
	cutoff := time.Now().Unix() - thresholdSeconds

	var count int
	err := s.db.QueryRow(
		`SELECT COUNT(DISTINCT device_id) FROM connection_cursor WHERE last_at >= ?`,
		cutoff).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("store: 统计在线设备数失败：%w", err)
	}

	return count, nil
}

// PublicStats 是公开的连接统计（不需要登录）。
type PublicStats struct {
	OnlineUsers      int `json:"onlineUsers"`
	TodayConnections int `json:"todayConnections"`
	TotalConnections int `json:"totalConnections"`
}

// GetPublicStats 读取公开统计（在线用户 + 今日连接 + 总连接）。
func (s *Store) GetPublicStats(now time.Time) (PublicStats, error) {
	var stats PublicStats

	// 在线用户：最近 5 分钟有心跳的设备数
	online, err := s.OnlineDeviceCount(5 * 60)
	if err != nil {
		return stats, err
	}
	stats.OnlineUsers = online

	// ===========================================================================
	// 连接计数：今日那一个**必须**先跨天归零
	// ===========================================================================
	// today_connections 只在 RecordConnection（用户真的取一次配置）时才被重置。
	// 而"今日连接"是**公开接口**（客户端登录前就在显示，见 /api/v1/stats），
	// 于是最尴尬的一幕是：过了零点、第一个用户还没连上之前，所有打开 App 的人
	// 都会看到**昨天**的今日连接数 —— 数字比实际大，而且越晚打开看着越离谱。
	//
	// 所以读取时也认一次日期：库里那份 today_date 与今天不一致就按 0 显示。
	// 真正的清零交给 RecordConnection（它带 day 原子地归零再 +1），这里只读不写，
	// 免得两个入口同时 UPDATE 把计数写乱。
	day := now.Format("2006-01-02")

	var storedDay string
	err = s.db.QueryRow(
		`SELECT today_connections, total_connections, today_date FROM app_stats WHERE id = 1`,
	).Scan(&stats.TodayConnections, &stats.TotalConnections, &storedDay)
	if err != nil {
		// 表不存在或还没有任何一行 → 返回零值（功能刚上线、或从没连过）。
		return PublicStats{OnlineUsers: online}, nil
	}

	// 库里记的是别的日期 = 那是昨天的计数，今天还没有人连过。
	if storedDay != day {
		stats.TodayConnections = 0
	}

	return stats, nil
}
