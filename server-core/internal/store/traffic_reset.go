package store

import (
	"database/sql"
	"errors"
	"fmt"
)

/*
账号用量口径（2026-11 线上事故后重做）
=====================================

历史问题
--------
`account_plans.last_used_bytes` 以前由 `cncp.recordUsage` 写入，算法是

	own = 上游 subscription-userinfo 的 upload+download − 该 grant 首次观测时的基线

上游报的是**整条线路所有用户共享**的累计值（本站一条线路服务 500+ 账号）。
基线只在首次观测时固定一次，之后别人的流量继续增长，全被算到这条 grant 头上。

线上实测后果（2026-11-07 生产库）：
  · 免费套餐（traffic_limit_bytes = 0，本来"不限"）名下 grant 的
    last_used_bytes 是 1.5 ~ 2.1 TB —— 那是整条线路的用量，不是这个人的；
  · 只要该账号还挂着一份**有额度**的套餐，2 TB 立刻撞穿 200 GB 上限，
    用户明明只用了 8 MB，客户端却提示流量耗尽。

现在的口径
----------
个人用量**只认客户端上报**：客户端内核自己维护一个累计计数器，心跳里带上来
（见 cncp.HeartbeatInput.UsedBytes），服务端用两次上报的差值算增量
（RecordClientTraffic），再累加到该账号当前生效的那条套餐上（AddGrantUsage）。

老客户端不上报 → 这条链没有数据 → last_used_bytes 保持 0 → 不限额。
这是刻意的降级：宁可让老客户端多用，也不能拿别人的流量把用户封掉。

上游 cumulative 仍然有用，但只用于"线路级"统计（upstream_daily），
**不再**参与任何个人额度判定。
*/

// HasAccountTraffic 判断这个账号有没有客户端上报的用量记录。
//
// 后台用它区分两种 0：
//   - 从来没上报过（客户端不支持 / 一直没连过）
//   - 上报过但这两天真没用流量
//
// 两者在界面上都是 0，但只有后者能说"这个账号没用量"。
func (s *Store) HasAccountTraffic(accountID string) (bool, error) {
	if accountID == "" {
		return false, nil
	}

	var exists int
	err := s.db.QueryRow(
		`SELECT 1 FROM account_traffic_daily WHERE account_id = ? LIMIT 1`,
		accountID,
	).Scan(&exists)

	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("store: 查询账号用量记录失败：%w", err)
	}

	return true, nil
}

// AddGrantUsage 把一次客户端上报的增量累加到"这个账号当前生效的套餐"上。
//
// ===========================================================================
// 为什么只记最新的一条
// ===========================================================================
// 一个账号可能同时挂着多条未撤销套餐（例如免费套餐 + 付费套餐）。客户端的
// 计数器是**整个内核**的，分不出这段流量属于哪一条 —— 按条各加一次会得到
// "两条都用满了"，而实际上只有一条在承载流量。
//
// 取 id 最大（最近分配）的那条：用户新买的套餐排在最后，实际在用的也是它。
// 旧套餐的 last_used_bytes 停在它自己的历史值上，不会被这次增量污染。
func (s *Store) AddGrantUsage(accountID string, delta, now int64) error {
	if accountID == "" || delta <= 0 {
		return nil
	}

	result, err := s.db.Exec(
		`UPDATE account_plans
		    SET last_used_bytes = last_used_bytes + ?, last_observed_at = ?, updated_at = ?
		  WHERE id = (
		        SELECT id FROM account_plans
		         WHERE account_id = ? AND (revoked_at IS NULL OR revoked_at = 0)
		         ORDER BY id DESC LIMIT 1
		  )`,
		delta, now, now, accountID,
	)
	if err != nil {
		return fmt.Errorf("store: 累加套餐用量失败：%w", err)
	}

	// 影响 0 行不是错误：账号此刻没有任何生效套餐（还没买 / 全撤销了）。
	// 这时流量只留在 account_traffic_daily 里，等有了套餐再自然开始计。
	if _, err := result.RowsAffected(); err != nil {
		return fmt.Errorf("store: 读取套餐用量影响行数失败：%w", err)
	}

	return nil
}

// ResetAccountTraffic 把一个账号名下**所有未撤销套餐**的已用量清零。
//
// 与 ResetGrantTraffic 的分工：
//
//	ResetGrantTraffic   指定一条套餐（后台"编辑这一条"里的按钮）
//	ResetAccountTraffic 整个账号（"这个人的流量算错了，全部重来"）
//
// 不清 account_traffic_daily：那是历史统计，删了后台趋势图会出现空洞。
// 额度判定读的是 account_plans.last_used_bytes，与日表无关。
func (s *Store) ResetAccountTraffic(accountID string, nextResetAt int64, now int64) (int64, error) {
	if accountID == "" {
		return 0, errors.New("store: 账号不能为空")
	}

	result, err := s.db.Exec(
		`UPDATE account_plans
		    SET last_used_bytes = 0, last_observed_at = 0, traffic_reset_at = ?, updated_at = ?
		  WHERE account_id = ? AND (revoked_at IS NULL OR revoked_at = 0)`,
		nextResetAt, now, accountID,
	)
	if err != nil {
		return 0, fmt.Errorf("store: 重置账号流量失败：%w", err)
	}

	affected, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("store: 读取重置影响行数失败：%w", err)
	}

	return affected, nil
}

// ResetAllTraffic 是后台的「一键重置全部流量」。
//
// 只在两种情况下用：口径改错之后的一次性纠偏、或者站长确认统计整体不对。
// 它会清掉**所有**账号的已用量，属于不可撤销操作 —— 所以调用方必须先让
// 站长二次确认，并且事务内一次性完成（不能一半成功一半失败，否则额度
// 判定会出现一半放行一半拦截的错乱状态）。
//
// traffic_reset_at 传 0 = 不改动下次归零时刻（重置用量不等于改变重置周期）。
// 负值不用；需要按规则重算的调用方自己算好传进来。
func (s *Store) ResetAllTraffic(nextResetAt int64, now int64) (int64, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return 0, fmt.Errorf("store: 开启事务失败：%w", err)
	}
	defer func() { _ = tx.Rollback() }()

	query := `UPDATE account_plans
	             SET last_used_bytes = 0, last_observed_at = 0, updated_at = ?
	           WHERE last_used_bytes > 0`

	args := []any{now}

	if nextResetAt != 0 {
		query = `UPDATE account_plans
		            SET last_used_bytes = 0, last_observed_at = 0, traffic_reset_at = ?, updated_at = ?
		          WHERE last_used_bytes > 0`
		args = []any{nextResetAt, now}
	}

	result, err := tx.Exec(query, args...)
	if err != nil {
		return 0, fmt.Errorf("store: 重置全部流量失败：%w", err)
	}

	affected, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("store: 读取重置影响行数失败：%w", err)
	}

	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("store: 提交重置失败：%w", err)
	}

	return affected, nil
}

// GrantUsageCorruption 描述一条"用量看起来不像这个人用的"套餐。
//
// 判定标准只有一条：已用量超过了该账号在 account_traffic_daily 里的历史
// 总量。客户端上报是唯一可信来源，所以 last_used_bytes 不该比它大 ——
// 大出来的一定是历史上被上游共享累计污染过的那批数据。
type GrantUsageCorruption struct {
	AccountID     string
	GrantID       string
	PlanID        int64
	LastUsedBytes int64
	ReportedBytes int64
}

// FindInflatedGrantUsage 找出疑似被污染（用量 > 客户端上报总量）的套餐。
//
// 后台「一键重置」旁边会展示这个列表的前 N 条，让站长先看清影响面再动手。
func (s *Store) FindInflatedGrantUsage(limit int) ([]GrantUsageCorruption, error) {
	if limit <= 0 || limit > 2000 {
		limit = 200
	}

	rows, err := s.db.Query(
		`SELECT p.account_id, p.grant_id, COALESCE(p.plan_id, 0), p.last_used_bytes,
		        COALESCE((SELECT SUM(t.used_bytes) FROM account_traffic_daily t
		                   WHERE t.account_id = p.account_id), 0) AS reported
		   FROM account_plans p
		  WHERE (p.revoked_at IS NULL OR p.revoked_at = 0)
		    AND p.last_used_bytes > 0
		    AND p.last_used_bytes > COALESCE((SELECT SUM(t.used_bytes) FROM account_traffic_daily t
		                                       WHERE t.account_id = p.account_id), 0)
		  ORDER BY p.last_used_bytes DESC
		  LIMIT ?`,
		limit,
	)
	if err != nil {
		return nil, fmt.Errorf("store: 查询异常用量失败：%w", err)
	}
	defer rows.Close()

	var items []GrantUsageCorruption

	for rows.Next() {
		var item GrantUsageCorruption
		if err := rows.Scan(
			&item.AccountID, &item.GrantID, &item.PlanID,
			&item.LastUsedBytes, &item.ReportedBytes,
		); err != nil {
			return nil, fmt.Errorf("store: 读取异常用量失败：%w", err)
		}

		items = append(items, item)
	}

	return items, rows.Err()
}
