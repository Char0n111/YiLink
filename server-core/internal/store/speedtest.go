package store

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// ===========================================================================
// 测速结果（外部测速机上报）
// ===========================================================================
// 设计见 schema.sql 里「测速」那一节。这里只做存取：
// 一次测速 = 一个 run + 每个节点一条 sample；榜单不单独存。

// SpeedtestRun 是一次测速。
type SpeedtestRun struct {
	ID         int64
	Slot       string
	Agent      string
	StartedAt  int64
	FinishedAt int64
	NodeCount  int
	Note       string
}

// SpeedtestSample 是一轮测速里某个节点的结果。
type SpeedtestSample struct {
	Name       string
	NameKey    string
	Endpoint   string
	AvgBps     int64
	MaxBps     int64
	Bytes      int64
	DurationMS int64
	LatencyMS  int64
}

// CreateSpeedtestRun 开始一轮测速，返回 run id。
func (s *Store) CreateSpeedtestRun(run SpeedtestRun) (int64, error) {
	result, err := s.db.Exec(
		`INSERT INTO speedtest_runs (slot, agent, started_at, finished_at, node_count, note)
		 VALUES (?, ?, ?, ?, ?, ?)`,
		run.Slot, run.Agent, run.StartedAt, run.FinishedAt, run.NodeCount, run.Note,
	)
	if err != nil {
		return 0, fmt.Errorf("store: 创建测速轮次失败：%w", err)
	}

	id, err := result.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("store: 创建测速轮次失败：%w", err)
	}

	return id, nil
}

// FinishSpeedtestRun 收尾一轮测速（写结束时间与节点数）。
func (s *Store) FinishSpeedtestRun(runID int64, finishedAt int64, nodeCount int) error {
	if _, err := s.db.Exec(
		`UPDATE speedtest_runs SET finished_at = ?, node_count = ? WHERE id = ?`,
		finishedAt, nodeCount, runID,
	); err != nil {
		return fmt.Errorf("store: 收尾测速轮次失败：%w", err)
	}

	return nil
}

// AddSpeedtestSamples 批量写入一轮的样本。
//
// 放在**一个事务**里：一批样本只写进去一半的话，榜单会缺节点，
// 而"缺节点"和"那个节点很慢"在界面上看不出区别 —— 站长会照着缺了一半的
// 榜单去调整节点，那是错的。
func (s *Store) AddSpeedtestSamples(runID int64, samples []SpeedtestSample, now int64) error {
	if len(samples) == 0 {
		return nil
	}

	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("store: 写入测速样本的事务失败：%w", err)
	}

	defer func() { _ = tx.Rollback() }()

	statement, err := tx.Prepare(
		`INSERT INTO speedtest_samples
		 (run_id, name, name_key, endpoint, avg_bps, max_bps, bytes, duration_ms, latency_ms, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
	)
	if err != nil {
		return fmt.Errorf("store: 写入测速样本失败：%w", err)
	}

	defer statement.Close()

	for _, sample := range samples {
		if _, err := statement.Exec(
			runID, sample.Name, sample.NameKey, sample.Endpoint,
			sample.AvgBps, sample.MaxBps, sample.Bytes, sample.DurationMS,
			sample.LatencyMS, now,
		); err != nil {
			return fmt.Errorf("store: 写入测速样本失败：%w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: 提交测速样本失败：%w", err)
	}

	return nil
}

// LatestSpeedtestRun 返回最近**已完成**的一轮测速。
//
// 只认已完成的：正在跑的那一轮样本还不全，用它生成榜单会让客户端
// 在几秒内看到"节点少了一半"的榜，然后在下一轮又变回来。
func (s *Store) LatestSpeedtestRun() (*SpeedtestRun, error) {
	var run SpeedtestRun

	err := s.db.QueryRow(
		`SELECT id, slot, agent, started_at, finished_at, node_count, note
		 FROM speedtest_runs WHERE finished_at > 0 ORDER BY finished_at DESC LIMIT 1`,
	).Scan(&run.ID, &run.Slot, &run.Agent, &run.StartedAt, &run.FinishedAt, &run.NodeCount, &run.Note)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("store: 读取最近测速轮次失败：%w", err)
	}

	return &run, nil
}

// SpeedtestRunsPerSlotLatest 返回每个测速时段（slot）**最近一轮**已完成的测速，
// 只看 [cutoff, +∞) 里的轮次，按完成时间倒序。
//
// 为什么按 slot 分组而不是只取全局最近一轮：同一条节点在"晚高峰"与"空闲"
// 能差 5–7 倍（实测 142Mbps → 996Mbps）。只取最近一轮的话，一天两班的
// 计划会让上午空闲时段的成绩把晚高峰的成绩顶掉 —— 而自动选择恰恰要
// 在晚高峰避开那些"只有空闲才快"的节点。合并规则（取最坏情况）在
// cncp.MetaSpeedtestRank 里做。
func (s *Store) SpeedtestRunsPerSlotLatest(cutoff int64) ([]SpeedtestRun, error) {
	rows, err := s.db.Query(
		`SELECT id, slot, agent, started_at, finished_at, node_count, note
		 FROM speedtest_runs r
		 WHERE r.finished_at > 0 AND r.finished_at >= ?
		   AND r.id = (SELECT r2.id FROM speedtest_runs r2
		               WHERE r2.slot = r.slot AND r2.finished_at > 0
		               ORDER BY r2.finished_at DESC, r2.id DESC LIMIT 1)
		 ORDER BY r.finished_at DESC`,
		cutoff,
	)
	if err != nil {
		return nil, fmt.Errorf("store: 读取各时段最近测速轮次失败：%w", err)
	}

	defer rows.Close()

	runs := make([]SpeedtestRun, 0, 4)

	for rows.Next() {
		var run SpeedtestRun

		if err := rows.Scan(
			&run.ID, &run.Slot, &run.Agent, &run.StartedAt,
			&run.FinishedAt, &run.NodeCount, &run.Note,
		); err != nil {
			return nil, fmt.Errorf("store: 读取各时段最近测速轮次失败：%w", err)
		}

		runs = append(runs, run)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: 读取各时段最近测速轮次失败：%w", err)
	}

	return runs, nil
}

// SpeedtestRank 返回某一轮的样本，按平均速度从快到慢。
func (s *Store) SpeedtestRank(runID int64, limit int) ([]SpeedtestSample, error) {
	if limit <= 0 {
		limit = 300
	}

	rows, err := s.db.Query(
		`SELECT name, name_key, endpoint, avg_bps, max_bps, bytes, duration_ms, latency_ms
		 FROM speedtest_samples WHERE run_id = ? ORDER BY avg_bps DESC LIMIT ?`,
		runID, limit,
	)
	if err != nil {
		return nil, fmt.Errorf("store: 读取测速榜失败：%w", err)
	}

	defer rows.Close()

	// ⚠️ 先读干净再返回（单连接下不能边遍历边发查询）。
	samples := make([]SpeedtestSample, 0, 64)

	for rows.Next() {
		var sample SpeedtestSample

		if err := rows.Scan(
			&sample.Name, &sample.NameKey, &sample.Endpoint,
			&sample.AvgBps, &sample.MaxBps, &sample.Bytes,
			&sample.DurationMS, &sample.LatencyMS,
		); err != nil {
			return nil, fmt.Errorf("store: 读取测速榜失败：%w", err)
		}

		samples = append(samples, sample)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: 读取测速榜失败：%w", err)
	}

	return samples, nil
}

// PruneSpeedtestRuns 只保留最近 keep 轮，其余连同样本一起删掉。
//
// 一天两轮的话，一年就是七百多轮、几万行样本 —— 而只有**最近一轮**
// 会被用到（榜单就是它）。留着旧的没有任何用途，只会让备份变大。
func (s *Store) PruneSpeedtestRuns(keep int) error {
	if keep <= 0 {
		keep = 20
	}

	// 先删样本（外键是 ON DELETE CASCADE，但显式删一遍不依赖 PRAGMA）
	if _, err := s.db.Exec(
		`DELETE FROM speedtest_samples WHERE run_id NOT IN (
		     SELECT id FROM speedtest_runs ORDER BY COALESCE(finished_at, started_at) DESC LIMIT ?
		 )`, keep,
	); err != nil {
		return fmt.Errorf("store: 清理测速样本失败：%w", err)
	}

	if _, err := s.db.Exec(
		`DELETE FROM speedtest_runs WHERE id NOT IN (
		     SELECT id FROM speedtest_runs ORDER BY COALESCE(finished_at, started_at) DESC LIMIT ?
		 )`, keep,
	); err != nil {
		return fmt.Errorf("store: 清理测速轮次失败：%w", err)
	}

	return nil
}

// NormalizeNodeName 把节点名归一化成匹配用的键。
//
// ===========================================================================
// 为什么要归一化
// ===========================================================================
// 同一个节点在不同地方会被写成"日本高速02BGP|CTCU" / "日本高速02BGP | CTCU" /
// "日本高速02bgp|ctcu" —— 测速机读的是上游订阅，客户端读的是面板改写后的
// 名字，中间只差空格与大小写时，按原样匹配就会**全部匹配不上**，
// 而表现是"榜单空的"，站长完全看不出是匹配问题。
//
// 归一化只做两件安全的事（去空白 + 转小写）：再多做（比如去掉 emoji、
// 去掉括号内容）就有把两个不同节点合成一个的风险，那会导致榜单张冠李戴。
func NormalizeNodeName(name string) string {
	var builder strings.Builder

	for _, r := range name {
		switch {
		case r == ' ' || r == '\t' || r == '\n' || r == '\r':
			continue
		case r >= 'A' && r <= 'Z':
			builder.WriteRune(r + ('a' - 'A'))
		default:
			builder.WriteRune(r)
		}
	}

	return builder.String()
}
