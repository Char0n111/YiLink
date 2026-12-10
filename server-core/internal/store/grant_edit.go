package store

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// ===========================================================================
// 修改一条**已经分配出去**的套餐
// ===========================================================================
// 为什么单独一个文件：这段逻辑属于"站长手工纠正"，与"按模板分配"
// （grant.go）是两件事。混在一起会让 grant.go 从 119 行膨胀到三百行，
// 而分配那条路径是所有分发入口共用的（后台、命令行、注册送礼），
// 越少改动越安全。
//
// 语义约定：**零值 = 不改这一项**，所以可改项全用指针。
// 这跟 grant.go 的 GrantOptions 是同一套规矩，站长学一次就够。

// AccountPlanEdit 是一次修改请求。
//
// 每一项都是"要不要动这一列"，nil 表示保持库里现有的值。
type AccountPlanEdit struct {
	Title             *string
	ServiceStatus     *string
	ExpiresAt         *int64
	TrafficLimitBytes *int64
	DeviceLimit       *int
	// RewriteProfileID 换筛选模板。**注意这里没法"清空成不限制"**：
	// 指向 rewrite_profiles 的外键，清空要用 ClearRewriteProfile（见下）。
	RewriteProfileID    *int64
	ClearRewriteProfile bool
	// NodeFilterID 换「节点筛选模板」（按上游分别筛）。语义同 RewriteProfileID：
	// 清空要用 ClearNodeFilter，因为指向 node_filters 的外键不接受 0。
	NodeFilterID    *int64
	ClearNodeFilter bool
	// TrafficResetAt 下一次清空已用流量的时刻，0 = 不重置。
	TrafficResetAt *int64
	// 重置规则三件套。单独改 TrafficResetAt 只是改"下一次"，
	// 归零之后没有规则就算不出再下一次，所以模板与单条套餐都要能存规则。
	ResetMode         *string
	ResetDay          *int
	ResetIntervalDays *int
}

// UpdateAccountPlan 按 grant_id 修改一条未撤销的套餐，返回修改后的整条记录。
//
// 为什么要返回整条：写完之后调用方要把"最终生效的值"回显给站长
// （尤其是"设备上限现在是几"这种容易被模板覆盖的项）。
// 让它自己再查一次就会多一次可能读到别的时刻的查询。
func (s *Store) UpdateAccountPlan(accountID, grantID string, edit AccountPlanEdit) (AccountPlan, error) {
	if accountID == "" || grantID == "" {
		return AccountPlan{}, errors.New("缺少账号或套餐标识")
	}

	sets := make([]string, 0, 8)
	args := make([]any, 0, 9)

	add := func(column string, value any) {
		sets = append(sets, column+" = ?")
		args = append(args, value)
	}

	if edit.Title != nil {
		add("title", *edit.Title)
	}

	if edit.ServiceStatus != nil {
		add("service_status", *edit.ServiceStatus)
	}

	if edit.ExpiresAt != nil {
		add("expires_at", *edit.ExpiresAt)
	}

	if edit.TrafficLimitBytes != nil {
		add("traffic_limit_bytes", *edit.TrafficLimitBytes)
	}

	if edit.DeviceLimit != nil {
		add("device_limit", *edit.DeviceLimit)
	}

	if edit.ClearRewriteProfile {
		// NULL 表示"不套用任何筛选模板"
		add("rewrite_profile_id", nil)
	} else if edit.RewriteProfileID != nil {
		add("rewrite_profile_id", *edit.RewriteProfileID)
	}

	if edit.ClearNodeFilter {
		add("node_filter_id", nil)
	} else if edit.NodeFilterID != nil {
		add("node_filter_id", *edit.NodeFilterID)
	}

	if edit.TrafficResetAt != nil {
		add("traffic_reset_at", *edit.TrafficResetAt)
	}

	if edit.ResetMode != nil {
		mode := *edit.ResetMode
		if mode == "" {
			mode = ResetModeNone
		}
		// 空串会撞 reset_mode 的 CHECK 约束，归一化后再写。
		add("reset_mode", mode)
	}

	if edit.ResetDay != nil {
		add("reset_day", *edit.ResetDay)
	}

	if edit.ResetIntervalDays != nil {
		add("reset_interval_days", *edit.ResetIntervalDays)
	}

	if len(sets) == 0 {
		// 一个字段都没指定：当成"读一次"。不写 updated_at，
		// 否则审计日志会显示"改过"，而实际上什么都没改。
		plan, err := s.AccountPlanByGrant(accountID, grantID)
		if err != nil {
			return AccountPlan{}, err
		}

		return *plan, nil
	}

	add("updated_at", time.Now().Unix())
	args = append(args, accountID, grantID)

	query := "UPDATE account_plans SET " + strings.Join(sets, ", ") +
		" WHERE account_id = ? AND grant_id = ? AND revoked_at IS NULL"

	result, err := s.db.Exec(query, args...)
	if err != nil {
		return AccountPlan{}, fmt.Errorf("store: 修改套餐失败：%w", err)
	}

	affected, err := result.RowsAffected()
	if err != nil {
		return AccountPlan{}, fmt.Errorf("store: 修改套餐失败：%w", err)
	}

	if affected == 0 {
		return AccountPlan{}, ErrNotFound
	}

	plan, err := s.AccountPlanByGrant(accountID, grantID)
	if err != nil {
		return AccountPlan{}, err
	}

	return *plan, nil
}

// ResetGrantTraffic 立刻把一条套餐的已用流量归零。
//
// 「归零」是**把 last_used_bytes 写 0**，而不是删除历史：
// 上游报的是"累计用了多少"，这里记的是"上次观察到的累计值"，
// 归零之后下一次观察会把整个累计值当成新增用量 —— 所以必须同时
// 让调用方把上游基线一起重置，否则用户一重置就白白多扣几十 GB。
// 这个顺序由上层（adminpanel / 定时任务）保证，见 ResetDueGrantTraffic 的注释。
func (s *Store) ResetGrantTraffic(accountID, grantID string, nextResetAt int64) error {
	if accountID == "" || grantID == "" {
		return errors.New("缺少账号或套餐标识")
	}

	now := time.Now().Unix()

	_, err := s.db.Exec(
		`UPDATE account_plans
		    SET last_used_bytes = 0, last_observed_at = 0, traffic_reset_at = ?, updated_at = ?
		  WHERE account_id = ? AND grant_id = ? AND revoked_at IS NULL`,
		nextResetAt, now, accountID, grantID)
	if err != nil {
		return fmt.Errorf("store: 重置套餐流量失败：%w", err)
	}

	return nil
}

// RebaseAccountUsage 把一个账号的用量基线搬到「当前观察到的累计值」。
//
// 重置流量之前必须先做这一步。原因：上游报的是「这条线路累计用了 100 GB」，
// 我们记的是「上次看到 100 GB」，已用 = 当前累计 − 基线。只把已用清零而不动
// 基线，下一次拉配置时那 100 GB 会被整段当成新增用量，用户刚重置就被扣满。
//
// 搬两处：
//   - upstream_usage：该账号的设备 × 该套餐用的上游
//   - link_usage：该账号名下的公开订阅链接
//
// upstreamID <= 0 时跳过前者 —— 那是「套餐自带地址」的老数据，没有上游行。
func (s *Store) RebaseAccountUsage(accountID string, upstreamID int64) error {
	if accountID == "" {
		return errors.New("缺少账号标识")
	}

	if upstreamID > 0 {
		if _, err := s.db.Exec(
			`UPDATE upstream_usage
			    SET baseline_bytes = last_total_bytes
			  WHERE upstream_id = ?
			    AND device_id IN (SELECT device_id FROM devices WHERE account_id = ?)`,
			upstreamID, accountID); err != nil {
			return fmt.Errorf("store: 搬移上游用量基线失败：%w", err)
		}
	}

	if _, err := s.db.Exec(
		`UPDATE link_usage
		    SET baseline_bytes = last_total_bytes
		  WHERE slug IN (SELECT slug FROM public_links WHERE owner_account_id = ?)`,
		accountID); err != nil {
		return fmt.Errorf("store: 搬移链接用量基线失败：%w", err)
	}

	return nil
}

// DueTrafficResets 返回所有**已经到了重置时刻**的套餐。
//
// 单独查出来而不是一条 UPDATE 搞定，是因为每次重置都还要做一件事：
// 把上游用量基线（upstream_usage / link_usage 里该账号的记录）也搬一次，
// 否则下一次观察会把"上游累计 100 GB"当成"新增 100 GB"。
// 那是需要跨表协调的动作，交给调用方逐条处理。
func (s *Store) DueTrafficResets(now int64) ([]AccountPlan, error) {
	rows, err := s.db.Query(
		`SELECT id, account_id, grant_id, plan_id, title, plan_name, service_status,
		        expires_at, device_limit, traffic_limit_bytes, last_used_bytes,
		        traffic_reset_at, reset_mode, reset_day, reset_interval_days,
		        rewrite_profile_id, node_filter_id, upstream_id, upstream_url_enc,
		        revoked_at, created_at
		 FROM account_plans
		 WHERE revoked_at IS NULL AND traffic_reset_at > 0 AND traffic_reset_at <= ?
		 ORDER BY traffic_reset_at ASC`, now)
	if err != nil {
		return nil, fmt.Errorf("store: 查询待重置套餐失败：%w", err)
	}
	defer rows.Close()

	return s.scanAccountPlans(rows)
}

// NextMonthlyReset 把 now 顺延到"下个月的同一时刻"。
//
// 为什么要循环推进而不是只加一个月：进程可能停了很久（服务器重装、
// 站点下线几个月），一次只加一个月的话，重启后要连着重置十几次，
// 期间用户看到的流量忽高忽低。直接推到"未来最近的那个周期边界"最省事。
func NextMonthlyReset(at, now int64) int64 {
	if at <= 0 {
		return 0
	}

	next := time.Unix(at, 0)
	for !next.After(time.Unix(now, 0)) {
		next = next.AddDate(0, 1, 0)
	}

	return next.Unix()
}

// NextResetAfter 把「上一次归零的时刻」推进到未来最近的那个周期边界。
//
// 和 NextResetAt 的区别只有一个：**参照点**。
//
//	NextResetAt     从 now 起算 —— 站长刚把开关打开、给账号分配套餐时用这一次
//	NextResetAfter  从 from 起算 —— 归零之后算下一次，保住周期相位
//
// 为什么必须分两个：包月会员买的是「30 天一轮」。如果每次归零都从 now 起算，
// 那么服务停机两天、或者这台机器晚跑了几分钟，账单日就会一路往后漂，
// 半年后用户会发现自己的重置日从每月的 1 号变成了 20 号。
// 从 from 起累加则无论中间发生什么都没关系：跳过多少轮都不影响相位。
func NextResetAfter(mode string, day, intervalDays int, from, now int64) int64 {
	if now <= 0 {
		now = time.Now().Unix()
	}
	if from <= 0 {
		// 没有历史时刻（老数据 traffic_reset_at=0）就没有相位可言，退回首次计算。
		return NextResetAt(mode, day, intervalDays, now)
	}

	nowTime := time.Unix(now, 0)
	base := time.Unix(from, 0).In(time.Local)

	switch mode {
	case ResetModeDaily:
		next := time.Date(base.Year(), base.Month(), base.Day(), 0, 0, 0, 0, time.Local)
		for !next.After(base) {
			next = next.AddDate(0, 0, 1)
		}
		for !next.After(nowTime) {
			next = next.AddDate(0, 0, 1)
		}

		return next.Unix()

	case ResetModeMonthly:
		if day <= 0 {
			return 0
		}
		if day > 28 {
			day = 28
		}

		next := time.Date(base.Year(), base.Month(), day, 0, 0, 0, 0, time.Local)
		for !next.After(base) {
			next = next.AddDate(0, 1, 0)
		}
		for !next.After(nowTime) {
			next = next.AddDate(0, 1, 0)
		}

		return next.Unix()

	case ResetModeInterval:
		if intervalDays <= 0 {
			return 0
		}

		next := base.AddDate(0, 0, intervalDays)
		for !next.After(nowTime) {
			next = next.AddDate(0, 0, intervalDays)
		}

		return next.Unix()

	default:
		return 0
	}
}

// scanSinglePlan 把 Conn.QueryRow 的结果读成一条套餐。
//
// 只给需要"改完立刻回读"的地方用；批量读取走 scanAccountPlans。
func (s *Store) scanSinglePlan(row *sql.Row) (AccountPlan, error) {
	var plan AccountPlan
	var planID, rewriteProfileID, upstreamID, revokedAt sql.NullInt64
	var upstreamURL string

	if err := row.Scan(
		&plan.ID, &plan.AccountID, &plan.GrantID, &planID, &plan.Title, &plan.PlanName,
		&plan.ServiceStatus, &plan.ExpiresAt, &plan.DeviceLimit, &plan.TrafficLimitBytes,
		&plan.LastUsedBytes, &plan.TrafficResetAt, &rewriteProfileID, &upstreamID, &upstreamURL,
		&revokedAt, &plan.CreatedAt,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return AccountPlan{}, ErrNotFound
		}

		return AccountPlan{}, err
	}

	if planID.Valid {
		plan.PlanID = int(planID.Int64)
		plan.FromPlanTemplate = true
	}
	if rewriteProfileID.Valid {
		plan.RewriteProfileID = &rewriteProfileID.Int64
	}
	if upstreamID.Valid {
		plan.UpstreamID = &upstreamID.Int64
	}
	if revokedAt.Valid {
		plan.RevokedAt = &revokedAt.Int64
	}
	if upstreamURL != "" {
		if plain, err := s.OpenField(upstreamURL); err == nil {
			plan.UpstreamURL = plain
		} else {
			plan.UpstreamURLError = err
		}
	}

	return plan, nil
}

/* ------------------------------------------------------- 流量重置规则 */

// 流量自动重置的四种模式（plans.reset_mode / account_plans.reset_mode）。
const (
	// ResetModeNone 不自动重置：一次买断的套餐就是这种。
	ResetModeNone = "none"
	// ResetModeDaily 每天 00:00 清空。
	ResetModeDaily = "daily"
	// ResetModeMonthly 每月第 ResetDay 天 00:00 清空。
	ResetModeMonthly = "monthly"
	// ResetModeInterval 每 ResetIntervalDays 天清空一次。
	ResetModeInterval = "interval"
)

// NextResetAt 按规则算出「下一次该归零的时刻」，0 表示不自动重置。
//
// 三种模式：
//
//	none      0
//	daily     今天之后的下一个 00:00
//	monthly   本月（已过则下月）的第 day 天 00:00
//	interval  now + intervalDays 天
//
// 为什么 daily 取「下一个 00:00」而不是 now+24h：站长选「每天」的意思是
// 每天零点归零，不是「从点保存那一刻起每 24 小时」。否则今天 15:40 保存，
// 以后天天 15:40 归零，用户看到的用量曲线会跟日期对不上，账单日也会漂。
//
// monthly 的 day 超出 28 时按 28 处理：29/30/31 在二月不存在，
// 让 time 自己去滚会把「每月 31 号」变成「三月 3 号」，比不支持更糟。
func NextResetAt(mode string, day, intervalDays int, now int64) int64 {
	if now <= 0 {
		now = time.Now().Unix()
	}

	current := time.Unix(now, 0).In(time.Local)

	switch mode {
	case ResetModeDaily:
		next := time.Date(current.Year(), current.Month(), current.Day(), 0, 0, 0, 0, time.Local)
		for !next.After(current) {
			next = next.AddDate(0, 0, 1)
		}

		return next.Unix()

	case ResetModeMonthly:
		if day <= 0 {
			return 0
		}
		if day > 28 {
			day = 28
		}

		year, month := current.Year(), current.Month()
		next := time.Date(year, month, day, 0, 0, 0, 0, time.Local)
		for !next.After(current) {
			month++
			if month > 12 {
				month = 1
				year++
			}
			next = time.Date(year, month, day, 0, 0, 0, 0, time.Local)
		}

		return next.Unix()

	case ResetModeInterval:
		if intervalDays <= 0 {
			return 0
		}

		return current.AddDate(0, 0, intervalDays).Unix()

	default:
		return 0
	}
}
