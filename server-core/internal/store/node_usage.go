package store

import (
	"fmt"
)

// RecordNodeUsage 给节点的一次"被选中"计数（按天累计）。
//
// 写入点：取配置流程里，客户端指定了具体节点且校验通过之后。
// 客户端发空节点名（内核 url-test 自动选择）时无法归因，不计数。
func (s *Store) RecordNodeUsage(nodeName string, day string, at int64) error {
	if nodeName == "" {
		return nil
	}

	if _, err := s.db.Exec(
		`INSERT INTO node_usage (day, node_name, uses, last_used_at)
		 VALUES (?, ?, 1, ?)
		 ON CONFLICT(day, node_name) DO UPDATE SET
		   uses = uses + 1,
		   last_used_at = excluded.last_used_at`,
		day, nodeName, at); err != nil {
		return fmt.Errorf("store: 记录节点使用失败：%w", err)
	}

	return nil
}

// NodeUsageStat 是节点使用排行的一行。
type NodeUsageStat struct {
	NodeName   string
	Uses       int64
	LastUsedAt int64
}

// TopNodeUsage 返回 [sinceDay, ...] 里使用次数最多的前 limit 个节点（合计各天）。
func (s *Store) TopNodeUsage(sinceDay string, limit int) ([]NodeUsageStat, error) {
	if limit <= 0 {
		limit = 10
	}

	rows, err := s.db.Query(
		`SELECT node_name, SUM(uses), MAX(last_used_at)
		 FROM node_usage WHERE day >= ?
		 GROUP BY node_name ORDER BY SUM(uses) DESC LIMIT ?`,
		sinceDay, limit)
	if err != nil {
		return nil, fmt.Errorf("store: 读取节点使用排行失败：%w", err)
	}

	defer rows.Close()

	stats := make([]NodeUsageStat, 0, limit)

	for rows.Next() {
		var stat NodeUsageStat

		if err := rows.Scan(&stat.NodeName, &stat.Uses, &stat.LastUsedAt); err != nil {
			return nil, fmt.Errorf("store: 读取节点使用排行失败：%w", err)
		}

		stats = append(stats, stat)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: 读取节点使用排行失败：%w", err)
	}

	return stats, nil
}
