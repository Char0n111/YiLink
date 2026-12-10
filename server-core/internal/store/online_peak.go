package store

import (
	"fmt"
	"time"
)

// ===========================================================================
// 每日峰值在线人数
// ===========================================================================
// 为什么要单独一张表：`app_stats` 里存的都是**累计量**（总注册、总流量），
// 而"峰值"不是累计量 —— 它要求每分钟看一眼当前在线数、留下最大值。
// 把它塞进累计量表会遇到两个问题：
//
//  1. 没有"今天的峰值是多少"这个中间状态，只能事后从原始采样里算，
//     而原始采样我们并不保存（每分钟一条，一年就是 52 万行）。
//  2. 跨天要清零。累计量表里出现"每天要清零的列"是最容易出错的设计，
//     一旦清理任务漏跑一次，第二天显示的就是两天的和。
//
// 所以单独一张按天一条的小表：一天一行，一年 365 行，顺手就能画折线。

// OnlinePeakPoint 是折线图上的一个点。
type OnlinePeakPoint struct {
	Day     string // 日期，形如 2026-11-01（与 usage_daily 的 day 同一格式）
	Peak    int    // 当天见过的最大在线设备数
	Samples int    // 当天一共采样了多少次 —— 用来判断这个峰值可不可信
	At      int64  // 最后一次采样时刻
}

// RecordOnlinePeak 记录一次在线人数观测。
//
// 只升不降：`peak` 取 MAX(现有值, current)，所以重复调用、乱序调用都安全
// （不会因为某次读到 0 就把当天峰值抹掉 —— 那种抖动在重启、网络闪断时很常见）。
func (s *Store) RecordOnlinePeak(day string, current int, at int64) error {
	if day == "" {
		return fmt.Errorf("store: 记录在线峰值缺少日期")
	}

	if current < 0 {
		current = 0
	}

	if at == 0 {
		at = time.Now().Unix()
	}

	_, err := s.db.Exec(
		`INSERT INTO online_peak_daily (day, peak, samples, recorded_at)
		 VALUES (?, ?, 1, ?)
		 ON CONFLICT(day) DO UPDATE SET
		   peak = MAX(online_peak_daily.peak, excluded.peak),
		   samples = online_peak_daily.samples + 1,
		   recorded_at = excluded.recorded_at`,
		day, current, at)
	if err != nil {
		return fmt.Errorf("store: 记录在线峰值失败：%w", err)
	}

	return nil
}

// OnlinePeaks 返回 sinceDay（含）之后的每日峰值，按日期升序。
//
// sinceDay 用当天的日期字符串即可；传空串表示不限（图表只看最近一段，
// 调用方按需截取，不要在这里做"取最近 N 天"—— 那会让分页/改时间范围
// 变成两处都要改）。
func (s *Store) OnlinePeaks(sinceDay string) ([]OnlinePeakPoint, error) {
	var (
		rows interface {
			Next() bool
			Scan(dest ...any) error
			Err() error
			Close() error
		}
		err error
	)

	if sinceDay == "" {
		rows, err = s.db.Query(
			`SELECT day, peak, samples, recorded_at FROM online_peak_daily
			 ORDER BY day ASC`)
	} else {
		rows, err = s.db.Query(
			`SELECT day, peak, samples, recorded_at FROM online_peak_daily
			 WHERE day >= ? ORDER BY day ASC`, sinceDay)
	}

	if err != nil {
		return nil, fmt.Errorf("store: 读取在线峰值失败：%w", err)
	}
	defer rows.Close()

	points := make([]OnlinePeakPoint, 0, 64)

	for rows.Next() {
		var p OnlinePeakPoint

		if err := rows.Scan(&p.Day, &p.Peak, &p.Samples, &p.At); err != nil {
			return nil, fmt.Errorf("store: 读取在线峰值失败：%w", err)
		}

		points = append(points, p)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: 读取在线峰值失败：%w", err)
	}

	return points, nil
}

// PeakOf 从一堆点里取指定日期的峰值（没采到样返回 0）。
//
// adminpanel 的统计页只需要"今天的峰值"这一个数，让它在 Go 里
// 遍历一遍比再写一条 SQL 便宜，也避免两个地方对"今天"的理解不一致。
func PeakOf(points []OnlinePeakPoint, day string) int {
	for _, p := range points {
		if p.Day == day {
			return p.Peak
		}
	}

	return 0
}
