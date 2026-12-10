package store

import (
	"database/sql"
	"fmt"
	"time"
)

// ===========================================================================
// 套餐模板改动 → 同步到已分配用户
// ===========================================================================
// ⚠️ 这与 account_plans 当初"快照、不跟随模板"的设计是**相反的**。
//
// 那个设计的理由是"站长改模板不该让已分配用户半夜掉线"。
// 站长明确要求改成跟随，所以这条路径存在 —— 但它必须是**显式调用**的，
// 而且要把影响范围如实报出来（改了几份、提前了多少天、禁了几台设备），
// 不能是一次保存之后用户那边悄无声息地变了。
//
// 三件事各自的算法：
//
//	流量/设备上限  直接改成模板值。已用超过新上限时不需要额外处理 ——
//	               "剩余 = 上限 - 已用" 自然变成 0 或负数，界面会显示超量。
//	到期时间       按**差值平移**：new = old + (新天数 - 旧天数) * 86400。
//	               不按"分配时间 + 新天数"重算，那会让已经用掉大半的套餐
//	               立刻过期 —— 而站长的意图通常只是"以后发少几天"。
//	设备上限调小    禁用它**最新的**那几台（保留最早绑定的）。
//	               用户最可能正在用的是新设备，但"激活时间最晚"是可解释、
//	               可预测的规则；按"最后在线时间"踢会把偶尔才开一次的老设备
//	               留下来，反而更让人困惑。

// GrantSyncResult 是一次同步的影响范围。
type GrantSyncResult struct {
	// Grants 改了几份套餐。
	Grants int
	// ExpiryShifted 其中到期时间真的变了的（天数为 0 或者无到期时间的不算）。
	ExpiryShifted int
	// DevicesDisabled 因为设备上限调小而禁用的设备台数。
	DevicesDisabled int
	// Accounts 受影响的账号（去重，仅用于展示与日志）。
	Accounts []string
}

// Summary 给界面用的一句话概括。
func (r GrantSyncResult) Summary() string {
	if r.Grants == 0 {
		return "没有已分配的套餐需要同步"
	}

	text := fmt.Sprintf("已同步 %d 份套餐", r.Grants)
	if r.ExpiryShifted > 0 {
		text += fmt.Sprintf("，%d 份的到期时间被平移", r.ExpiryShifted)
	}
	if r.DevicesDisabled > 0 {
		text += fmt.Sprintf("，禁用了 %d 台超出上限的设备", r.DevicesDisabled)
	}

	return text
}

// SyncGrantsToTemplate 把模板的新参数同步到所有用它的账号。
//
// oldDays 是**改动前**的天数（调用方在保存前读到的那份）。
// 到期时间按 (newDays - oldDays) 平移，所以这个值必须传对 ——
// 传成和 newDays 一样就等于不平移。
func (s *Store) SyncGrantsToTemplate(
	planID int64, oldDays, newDays int, trafficBytes int64, deviceLimit int,
) (GrantSyncResult, error) {
	var result GrantSyncResult

	if planID <= 0 {
		return result, fmt.Errorf("store: 套餐 id 非法：%d", planID)
	}

	rows, err := s.db.Query(
		`SELECT grant_id, account_id, expires_at
		   FROM account_plans
		  WHERE plan_id = ? AND revoked_at IS NULL`, planID,
	)
	if err != nil {
		return result, fmt.Errorf("store: 查询已分配套餐失败：%w", err)
	}

	type target struct {
		grantID   string
		accountID string
		expiresAt int64
	}

	var targets []target
	seen := map[string]bool{}

	for rows.Next() {
		var item target
		if err := rows.Scan(&item.grantID, &item.accountID, &item.expiresAt); err != nil {
			rows.Close()

			return result, fmt.Errorf("store: 读取已分配套餐失败：%w", err)
		}

		targets = append(targets, item)

		if !seen[item.accountID] {
			seen[item.accountID] = true
			result.Accounts = append(result.Accounts, item.accountID)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()

		return result, fmt.Errorf("store: 读取已分配套餐失败：%w", err)
	}
	rows.Close()

	if len(targets) == 0 {
		return result, nil
	}

	// 模板的流量重置规则也一起同步。
	//
	// 直接在这里读模板，而不是让调用方再传三个参数：
	// SyncGrantsToTemplate 的签名被十几条测试盯着，加参数会把
	// "到期平移 / 设备禁用"那些无关行为一起搅动；而这里要的
	// 就是"模板现在是什么"，让调用方再传一遍反而可能与库里的值不一致。
	var (
		resetMode         string
		resetDay          int
		resetIntervalDays int
		nodeFilterID      sql.NullInt64
	)
	if err := s.db.QueryRow(
		`SELECT reset_mode, reset_day, reset_interval_days, node_filter_id FROM plans WHERE id = ?`, planID,
	).Scan(&resetMode, &resetDay, &resetIntervalDays, &nodeFilterID); err != nil {
		return result, fmt.Errorf("store: 读取套餐重置规则失败：%w", err)
	}

	// 节点筛选模板（node_filter_id）也必须一起同步。
	//
	// account_plans 里存的是"分配那一刻的模板快照"。如果同步时不动它，
	// 站长在套餐上换一份筛选模板后，老用户的快照还指着旧模板（或压根是
	// NULL），结果就是：套餐页写着「按 5000G 线路只保留香港」，老用户
	// 客户端里却还是原来的全套节点 —— 看起来就是"套了模板没生效"。
	//
	// 模板里没设筛选（NULL 或 0）时写 NULL，让 grant 跟随套餐自身的名单。
	var filterArg any
	if nodeFilterID.Valid && nodeFilterID.Int64 > 0 {
		filterArg = nodeFilterID.Int64
	}

	now := time.Now().Unix()
	shift := int64(newDays-oldDays) * 86400

	// traffic_reset_at 必须按**新规则**重算。
	// 只改 reset_mode 而不动这个绝对时刻的话，用户会按旧规则算出来的
	// 那个时刻再被归零一次 —— 站长改成"每月 1 号"，用户却在 17 号被清。
	resetAt := NextResetAt(resetMode, resetDay, resetIntervalDays, now)

	// 整批放在一个事务里：改到一半失败会让一部分账号已经用新额度、
	// 另一部分还是旧的，而"哪些改了"没有任何记录可查。
	tx, err := s.db.Begin()
	if err != nil {
		return result, fmt.Errorf("store: 开启事务失败：%w", err)
	}
	defer func() { _ = tx.Rollback() }()

	for _, item := range targets {
		expiresAt := item.expiresAt
		shifted := false

		// expires_at == 0 表示"不设到期时间"。平移它会把 0 变成负数，
		// 而负时间戳在客户端上显示成 1969 年 —— 比不改还糟。
		if expiresAt > 0 && shift != 0 {
			expiresAt += shift
			if expiresAt < now {
				// 平移之后已经过期了（站长把天数调小很多）。
				// 允许它过期，但**不让它变成负数**：负数在客户端上显示成
				// 1970 年，用户会以为是系统坏了。
				expiresAt = now
			}

			shifted = true
		}

		if _, err := tx.Exec(
			`UPDATE account_plans
			    SET traffic_limit_bytes = ?, device_limit = ?, expires_at = ?,
			        reset_mode = ?, reset_day = ?, reset_interval_days = ?,
			        traffic_reset_at = ?, node_filter_id = ?, updated_at = ?
			  WHERE grant_id = ?`,
			trafficBytes, deviceLimit, expiresAt,
			resetMode, resetDay, resetIntervalDays, resetAt,
			filterArg, now, item.grantID,
		); err != nil {
			return result, fmt.Errorf("store: 同步套餐 %s 失败：%w", item.grantID, err)
		}

		result.Grants++
		if shifted {
			result.ExpiryShifted++
		}
	}

	// 设备上限调小：**不在这里踢人**。
	//
	// 这里原来会把超出新上限的设备直接置为 blocked。后果是：模板里把
	// 「最多连接设备」从 0（不限）填成 1 的那一刻，保存动作就把该套餐下
	// 3 个账号的 12 台设备全禁掉，用户客户端立刻报「设备数量已达上限」，
	// 而站长根本不知道保存一个数字会有这种连锁反应。
	//
	// 现在改成"新上限只对新设备生效"：
	//
	//	新上限写进每份已分配套餐（上面的 UPDATE）
	//	用户下次激活第 N+1 台设备时，cncp 侧按 ActiveDeviceCount >= 上限 拒绝
	//	已经激活的设备保持可用，不会被静默踢下线
	//
	// 想改完上限后立刻清理超限设备，用后台「设备管理」里的显式动作
	// （store.DisableExcessDevices），由人看着台数点，而不是保存套餐的副作用。
	//
	// DevicesDisabled 因此恒为 0；字段保留，因为审计日志与界面还在读它。
	_ = deviceLimit

	if err := tx.Commit(); err != nil {
		return result, fmt.Errorf("store: 提交事务失败：%w", err)
	}

	return result, nil
}

// disableExcessDevicesTx 在一个已有事务里禁用超出的设备。
//
// 返回禁用的台数。"按激活时间最晚优先" —— 保留最早绑定的那些。
func disableExcessDevicesTx(tx *sql.Tx, accountID string, limit int) (int, error) {
	var active int
	if err := tx.QueryRow(
		`SELECT COUNT(*) FROM devices WHERE account_id = ? AND status = 'active'`,
		accountID,
	).Scan(&active); err != nil {
		return 0, fmt.Errorf("store: 统计设备失败：%w", err)
	}

	if active <= limit {
		return 0, nil
	}

	// 保留最老的 limit 台，其余置为 blocked。
	//
	// ⚠️ ORDER BY 必须是 **ASC**（最老的排前面），配合 OFFSET limit
	// 跳过"要保留的那几台"，剩下的（最新的）才会被更新。
	//
	// 这里第一版写成了 DESC，于是 OFFSET 跳过的是**最新的**几台、
	// 禁用掉的反而是最老的几台 —— 正好和"保留最早绑定的"相反。
	// 方向错了不会报任何错，只会悄悄地踢掉用户真正在用的那台。
	// 是 plan_sync_test.go 里那条断言把剩下的设备 ID 打出来才发现的。
	//
	// activated_at 可能是 NULL（pending 设备不计入 active，但保险起见
	// 兜一个 created_at），所以排序用 COALESCE。
	result, err := tx.Exec(
		`UPDATE devices SET status = 'blocked'
		  WHERE device_id IN (
		        SELECT device_id FROM devices
		         WHERE account_id = ? AND status = 'active'
		         ORDER BY COALESCE(activated_at, created_at) ASC
		         LIMIT -1 OFFSET ?
		  )`, accountID, limit,
	)
	if err != nil {
		return 0, fmt.Errorf("store: 禁用超出上限的设备失败：%w", err)
	}

	affected, err := result.RowsAffected()
	if err != nil {
		return 0, err
	}

	return int(affected), nil
}

// DisableExcessDevices 单独调用版本（分配套餐、改设备上限时用）。
func (s *Store) DisableExcessDevices(accountID string, limit int) (int, error) {
	if limit <= 0 {
		return 0, nil
	}

	tx, err := s.db.Begin()
	if err != nil {
		return 0, fmt.Errorf("store: 开启事务失败：%w", err)
	}
	defer func() { _ = tx.Rollback() }()

	disabled, err := disableExcessDevicesTx(tx, accountID, limit)
	if err != nil {
		return 0, err
	}

	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("store: 提交事务失败：%w", err)
	}

	return disabled, nil
}
