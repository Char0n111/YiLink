package store

import (
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// ===========================================================================
// 后台「数据统计」用的查询
// ===========================================================================
// 这一层只做**取数与聚合**，不做任何展示决策（画什么图、画几天由后台页面定）。
//
// ===========================================================================
// 日期一律用「服务器本地日期」字符串
// ===========================================================================
// `usage_daily.day` / `connection_daily.day` 存 'YYYY-MM-DD'，账号注册数用
// SQLite 的 `date(created_at,'unixepoch','localtime')` —— 两处**必须用同一个
// 时区**，否则"某天注册了 3 个"和"某天用了 2GB"会对不上一天。
//
// 用本地日期而不是 UTC：站长看的是"今天有多少人注册"，而他的"今天"
// 是本地时间。UTC 会让晚上 8 点之后的注册算到第二天（对国内站点来说是次日 8 点）。

// DayCount 是"某一天有多少"。
type DayCount struct {
	Day   string
	Count int
}

// DayBytes 是"某一天用了多少流量"。
type DayBytes struct {
	Day   string
	Bytes int64
}

// DaySeconds 是"某一天在线多少秒"。
type DaySeconds struct {
	Day     string
	Seconds int64
}

// RegistrationSeries 返回最近 days 天（含今天）的每日注册数。
//
// 没有注册的日期**也要返回 0**：图表上"那天没人注册"和"那天没数据"
// 是两件事，缺了日期会让柱子被挤在一起、看起来像是连续的。
func (s *Store) RegistrationSeries(days int, now time.Time) ([]DayCount, error) {
	if days <= 0 {
		return nil, nil
	}

	// 先在 Go 里把日期序列排好，再让数据库补计数。
	//
	// 为什么不用 SQL 生成日期序列：那需要递归 CTE（SQLite 支持），
	// 但读起来比这十行难得多，而且"补齐空缺"这件事在 Go 里一目了然。
	series := make([]DayCount, 0, days)
	index := map[string]int{}

	for offset := days - 1; offset >= 0; offset-- {
		day := now.AddDate(0, 0, -offset).Format("2006-01-02")
		index[day] = len(series)
		series = append(series, DayCount{Day: day})
	}

	oldest := series[0].Day

	rows, err := s.db.Query(
		`SELECT date(created_at, 'unixepoch', 'localtime') AS day, COUNT(*)
		 FROM accounts
		 WHERE date(created_at, 'unixepoch', 'localtime') >= ?
		 GROUP BY day`,
		oldest,
	)
	if err != nil {
		return nil, fmt.Errorf("store: 统计每日注册失败：%w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var day string
		var count int

		if err := rows.Scan(&day, &count); err != nil {
			return nil, err
		}

		if position, ok := index[day]; ok {
			series[position].Count = count
		}
	}

	return series, rows.Err()
}

// TrafficSeries 返回最近 days 天（含今天）的每日流量（所有账号合计）。
//
// 数据来自 usage_daily 的 delta_bytes，也就是**从本功能上线之后**才开始积累的。
// 上线之前的历史用量补不回来（上游只给累计值，没有历史），页面必须把这件事写出来。
func (s *Store) TrafficSeries(days int, now time.Time) ([]DayBytes, error) {
	if days <= 0 {
		return nil, nil
	}

	series := make([]DayBytes, 0, days)
	index := map[string]int{}

	for offset := days - 1; offset >= 0; offset-- {
		day := now.AddDate(0, 0, -offset).Format("2006-01-02")
		index[day] = len(series)
		series = append(series, DayBytes{Day: day})
	}

	rows, err := s.db.Query(
		`SELECT day, COALESCE(SUM(delta_bytes), 0)
		 FROM usage_daily
		 WHERE day >= ?
		 GROUP BY day`,
		series[0].Day,
	)
	if err != nil {
		return nil, fmt.Errorf("store: 统计每日流量失败：%w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var day string
		var total int64

		if err := rows.Scan(&day, &total); err != nil {
			return nil, err
		}

		if position, ok := index[day]; ok {
			series[position].Bytes = total
		}
	}

	return series, rows.Err()
}

// ConnectionSeries 返回最近 days 天的每日在线时长（所有账号合计）。
//
// ⚠️ 这一步依赖客户端的**在线时长埋点**，而埋点要等客户端发版之后才有数据。
// 在那之前这里恒为 0 —— 页面必须把"还没有数据"和"在线时长为 0"区分开，
// 否则站长会以为没人用过。
func (s *Store) ConnectionSeries(days int, now time.Time) ([]DaySeconds, error) {
	if days <= 0 {
		return nil, nil
	}

	series := make([]DaySeconds, 0, days)
	index := map[string]int{}

	for offset := days - 1; offset >= 0; offset-- {
		day := now.AddDate(0, 0, -offset).Format("2006-01-02")
		index[day] = len(series)
		series = append(series, DaySeconds{Day: day})
	}

	rows, err := s.db.Query(
		`SELECT day, COALESCE(SUM(seconds), 0)
		 FROM connection_daily
		 WHERE day >= ?
		 GROUP BY day`,
		series[0].Day,
	)
	if err != nil {
		return nil, fmt.Errorf("store: 统计在线时长失败：%w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var day string
		var total int64

		if err := rows.Scan(&day, &total); err != nil {
			return nil, err
		}

		if position, ok := index[day]; ok {
			series[position].Seconds = total
		}
	}

	return series, rows.Err()
}

// AccountUsage 是「每个账号用了多少 / 还剩多少时间」的一行。
type AccountUsage struct {
	AccountID string
	// Email 是注册邮箱；历史账号可能为空串。
	//
	// 统计页要按邮箱搜索，所以这里必须带上 —— 只查 QQ 的话，
	// 用邮箱注册、没填 QQ 的账号在统计页上完全搜不到。
	Email     string
	QQ        string
	Status    string
	CreatedAt int64

	// Plans 是套餐条数；GrantBytes 是这些套餐的**累计已用**（含邀请奖励不算，
	// 那是"额度"不是"用量"）。
	Plans      int
	GrantBytes int64
	// LimitBytes 是这些套餐的额度之和；0 表示都"不限量"。
	LimitBytes int64
	// RemainingBytes 是额度减去已用；LimitBytes 为 0 时是 -1（表示不限）。
	RemainingBytes int64

	// ExpiresAt 是最晚的一条到期时间（0 = 无到期）。
	ExpiresAt int64
	// Devices 是已激活设备数。
	Devices int
	// LastActiveAt 是该账号最近一次"有关联的动静"的近似值。
	LastActiveAt int64

	// UpstreamID 是该账号套餐指向的线路（0 = 没记 / 历史数据）。
	UpstreamID int64
	// SharedUpstream 为真时，上面那个 GrantBytes **不代表这个账号的用量** ——
	// 它所在的线路被多个账号共用，上游报的是整条线路的累计。
	//
	// 页面必须在它上面打标而不是照样显示：那正是"已用数值不对"的原因。
	SharedUpstream bool

	// Traffic30d 是最近 30 天观测到的用量（来自 usage_daily）。
	//
	// ⚠️ 受 SharedUpstream 影响：共用线路上的账号级日增量≈整条线路的日增长。
	//
	// ⚠️ 曾经的 Traffic7d 已删除：7 天窗口在共用线路上算出来的是"整条线路的
	// 增长"，混着同线路其他账号的流量，页面上只能标成「观测」—— 而站长要的是
	// 属于某个账号的数字（那是客户端上报的，见 usage_daily 的 delta 口径）。
	Traffic30d int64
	// OnlineSeconds30d 是最近 30 天的在线时长（埋点上线前恒为 0）。
	OnlineSeconds30d int64
}

// AccountUsageOverview 返回每个账号的用量与时间概览。
//
// ===========================================================================
// 为什么用一条 SQL 而不是"遍历账号逐个查"
// ===========================================================================
// 逐个查是 N+1：账号上百时页面上要发几百次查询，而每次都要扫 account_plans。
// 这里用几个聚合子查询一次算完 —— 数据量小，可读性也没变差。
func (s *Store) AccountUsageOverview(now time.Time) ([]AccountUsage, error) {
	thirtyDaysAgo := now.AddDate(0, 0, -29).Format("2006-01-02")

	rows, err := s.db.Query(
		`SELECT a.account_id,
		        COALESCE(a.email, ''),
		        COALESCE(a.qq, ''),
		        a.status,
		        a.created_at,
		        COALESCE(p.plans, 0),
		        COALESCE(p.used_bytes, 0),
		        COALESCE(p.limit_bytes, 0),
		        COALESCE(p.expires_at, 0),
		        COALESCE(p.upstream_id, 0),
		        COALESCE(d.devices, 0),
		        COALESCE(t30.bytes, 0),
		        COALESCE(c30.seconds, 0)
		 FROM accounts a
		 -- 套餐聚合：**不含已撤销的**（revoked_at 非空）——
		 -- 撤销的套餐不该再算进"他还剩多少额度"
		 LEFT JOIN (
		     SELECT account_id,
		            COUNT(*) AS plans,
		            SUM(last_used_bytes) AS used_bytes,
		            SUM(traffic_limit_bytes) AS limit_bytes,
		            -- 只要有一条不限量（0），额度之和就不能代表"上限"，
		            -- 所以这里用 MIN(0) 的思路：全为 0 时结果是 0，混合时也用 0。
		            -- 判断交给 Go（见下面的 LimitBytes 处理）。
		            -- 线路 id：一个账号理论上可以有多条套餐挂不同线路，
		            -- 取最大的那条只用于"是否共用"的判断（下面会再确认）。
		            MAX(upstream_id) AS upstream_id,
		            MAX(expires_at) AS expires_at
		     FROM account_plans
		     WHERE revoked_at IS NULL
		     GROUP BY account_id
		 ) p ON p.account_id = a.account_id
		 LEFT JOIN (
		     SELECT account_id, COUNT(*) AS devices
		     FROM devices
		     WHERE status = 'active'
		     GROUP BY account_id
		 ) d ON d.account_id = a.account_id
		 LEFT JOIN (
		     SELECT account_id, SUM(delta_bytes) AS bytes
		     FROM usage_daily WHERE day >= ?
		     GROUP BY account_id
		 ) t30 ON t30.account_id = a.account_id
		 LEFT JOIN (
		     SELECT account_id, SUM(seconds) AS seconds
		     FROM connection_daily WHERE day >= ?
		     GROUP BY account_id
		 ) c30 ON c30.account_id = a.account_id
		 ORDER BY COALESCE(p.used_bytes, 0) DESC, a.created_at DESC`,
		thirtyDaysAgo, thirtyDaysAgo,
	)
	if err != nil {
		return nil, fmt.Errorf("store: 统计账号用量失败：%w", err)
	}
	defer rows.Close()

	overview := []AccountUsage{}

	for rows.Next() {
		var item AccountUsage

		if err := rows.Scan(
			&item.AccountID, &item.Email, &item.QQ, &item.Status, &item.CreatedAt,
			&item.Plans, &item.GrantBytes, &item.LimitBytes, &item.ExpiresAt,
			&item.UpstreamID, &item.Devices,
			&item.Traffic30d, &item.OnlineSeconds30d,
		); err != nil {
			return nil, err
		}

		overview = append(overview, item)
	}

	if err := rows.Err(); err != nil {
		return nil, err
	}

	// ⚠️ 先把游标关掉，再做后续查询。
	//
	// ===========================================================================
	// 为什么这里必须显式 Close（这里踩过一个会**卡死**的坑）
	// ===========================================================================
	// 第一版把"这个账号是不是不限量"的查询放在了上面那个 rows 循环**里面** ——
	// 也就是一边遍历游标、一边再发一条查询。SQLite 那条连接池只有一条连接，
	// 于是新的查询永远等不到空闲连接，**整个测试包挂死 5 分钟**。
	//
	// 这类 bug 不报错、只卡住，症状看起来像"数据库坏了"。记住一条规则：
	// **遍历 rows 期间不要对同一个 *Store 再发查询**；要么先把数据取出来，
	// 要么像这里一样放到循环之后。
	if err := rows.Close(); err != nil {
		return nil, err
	}

	// 不限量的账号集合：一条查询取完，避免每行再查一次（N+1，而且会死锁）。
	unlimited, err := s.unlimitedAccounts()
	if err != nil {
		return nil, err
	}

	// 共用的线路：同样一条查询取完。
	//
	// ⚠️ 放在 store 里而不是让调用方自己算：这个标记决定"账号的已用能不能显示"，
	// 漏掉它的表现是页面上**又出现了那个错误数字**（把整条线路的用量挂在
	// 某个账号名下）。第一版就是放在后台处理器里算的 —— 而 store 的用例
	// 立刻发现"直接调用这个函数拿不到标记"，说明它属于数据本身。
	shared, err := s.SharedUpstreamIDs()
	if err != nil {
		return nil, err
	}

	for index := range overview {
		item := &overview[index]

		// 额度为 0 = 不限量。混合情况（一条不限 + 一条限量）也按不限处理：
		// 用户实际上确实不受总量限制，报一个假的"剩余"只会误导站长。
		if unlimited[item.AccountID] {
			item.LimitBytes = 0
		}

		if item.LimitBytes > 0 {
			item.RemainingBytes = item.LimitBytes - item.GrantBytes
			if item.RemainingBytes < 0 {
				item.RemainingBytes = 0
			}
		} else {
			item.RemainingBytes = -1
		}

		if item.UpstreamID > 0 && shared[item.UpstreamID] {
			item.SharedUpstream = true
		}
	}

	// 最近活跃时间是"近似值"，需要的表与上面的聚合不同，单独补一轮。
	// 放在这里而不是塞进上面那条 SQL：那样会让它变成一个五表 JOIN + 三个
	// 相关子查询，出错时几乎没法读。
	lastActive, err := s.lastActiveByAccount()
	if err != nil {
		return nil, err
	}

	for index := range overview {
		overview[index].LastActiveAt = lastActive[overview[index].AccountID]
	}

	return overview, nil
}

// unlimitedAccounts 返回"至少有一条不限量套餐"的账号集合。
//
// 一次性查完而不是每行查一次：理由见调用点上那段关于死锁的说明。
func (s *Store) unlimitedAccounts() (map[string]bool, error) {
	rows, err := s.db.Query(
		`SELECT DISTINCT account_id FROM account_plans
		 WHERE revoked_at IS NULL AND traffic_limit_bytes = 0`,
	)
	if err != nil {
		return nil, fmt.Errorf("store: 统计不限量账号失败：%w", err)
	}
	defer rows.Close()

	result := map[string]bool{}

	for rows.Next() {
		var accountID string

		if err := rows.Scan(&accountID); err != nil {
			return nil, err
		}

		result[accountID] = true
	}

	return result, rows.Err()
}

// lastActiveByAccount 返回每个账号最近的"活跃"时间戳。
//
// 取三者最大值：
//
//	· 客户端会话最近使用（last_used_at）—— 最贴近"用户在用客户端"
//	· 设备最近出现（last_seen_at）
//	· 最近一次用量观测（usage_daily.recorded_at）
//
// 三个都不是"在线时长"，只是"最近有动静"。真正的在线时长靠
// connection_daily（客户端埋点），页面上两者要分开说。
func (s *Store) lastActiveByAccount() (map[string]int64, error) {
	result := map[string]int64{}

	rows, err := s.db.Query(
		`SELECT account_id, MAX(last_seen) FROM (
		     SELECT account_id, MAX(last_used_at) AS last_seen FROM client_sessions GROUP BY account_id
		     UNION ALL
		     SELECT account_id, MAX(last_seen_at) AS last_seen FROM devices
		       WHERE account_id IS NOT NULL AND account_id <> '' GROUP BY account_id
		     UNION ALL
		     SELECT account_id, MAX(recorded_at) AS last_seen FROM usage_daily GROUP BY account_id
		 )
		 GROUP BY account_id`,
	)
	if err != nil {
		return nil, fmt.Errorf("store: 统计最近活跃失败：%w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var accountID sql.NullString
		var lastSeen sql.NullInt64

		if err := rows.Scan(&accountID, &lastSeen); err != nil {
			return nil, err
		}

		if accountID.Valid && lastSeen.Valid {
			result[accountID.String] = lastSeen.Int64
		}
	}

	return result, rows.Err()
}

// AccountUsedBytes 返回一个账号当前**累计**已用的流量（不含已撤销的套餐）。
//
// 给"每日快照"用：快照记的是账号级累计值，而 last_used_bytes 是**按套餐**存的。
func (s *Store) AccountUsedBytes(accountID string) (int64, error) {
	var used sql.NullInt64

	err := s.db.QueryRow(
		`SELECT SUM(last_used_bytes) FROM account_plans
		 WHERE account_id = ? AND revoked_at IS NULL`,
		accountID,
	).Scan(&used)
	if err != nil {
		return 0, fmt.Errorf("store: failed to read the account's cumulative usage：%w", err)
	}

	return used.Int64, nil
}

// RecordDailyUsage 记一次每日用量快照。
//
// ===========================================================================
// 为什么要"读出上一天再算增量"，而不是直接累加差值
// ===========================================================================
// 传进来的是账号的**累计**用量（上游只报累计）。当天的增量 =
// 当前累计 − 上一天结束时的累计。所以要先知道上一天的值。
//
// 同一天内多次观测（用户反复取配置）时把增量**累加**上去：
//
//	第一次：prev=昨天的值，delta = 当前 − 昨天
//	第二次：delta += 当前 − 今天上次的值
//
// 两天合计正好等于"今天新增"，不会重复也不会漏。
//
// 累计值**变小**（撤销/重发套餐）时增量记 0，不记负数 ——
// 负增量会让趋势图出现往下的柱子，而那是数据模型造成的，不是用户"还了流量"。
func (s *Store) RecordDailyUsage(accountID string, usedBytes int64, day string, now int64) error {
	if accountID == "" {
		return nil
	}

	var previousUsed int64
	err := s.db.QueryRow(
		`SELECT used_bytes FROM usage_daily
		 WHERE account_id = ? AND day = ?`,
		accountID, day,
	).Scan(&previousUsed)

	switch {
	case err == nil:
		// 今天已经有行了：累加增量。
		add := usedBytes - previousUsed
		if add < 0 {
			add = 0
		}

		_, err = s.db.Exec(
			`UPDATE usage_daily
			 SET used_bytes = ?, delta_bytes = delta_bytes + ?, recorded_at = ?
			 WHERE account_id = ? AND day = ?`,
			usedBytes, add, now, accountID, day,
		)

		return err

	case errors.Is(err, sql.ErrNoRows):
		// 今天第一行：与"最近一个有数据的那天"比。
		var lastUsed sql.NullInt64

		if err := s.db.QueryRow(
			`SELECT used_bytes FROM usage_daily
			 WHERE account_id = ? AND day < ?
			 ORDER BY day DESC LIMIT 1`,
			accountID, day,
		).Scan(&lastUsed); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("store: 读取上一天用量失败：%w", err)
		}

		// ===========================================================================
		// 没有上一天的数据时，增量记 0 —— 而不是"从 0 涨到现在的累计值"
		// ===========================================================================
		// `lastUsed` 在"这是第一次观测这个账号"时是 NULL，Int64 是 0。
		// 直接相减的话，第一天的增量就等于**账号的历史累计**：
		// 线上实测表现为"每天流量"图上第一根柱子 962 GB、
		// 账号表里"7 天用量"显示 887 GB —— 而那是这条线路几个月攒下来的总量，
		// 不是那一天的流量。站长看到的就是"数字不对"。
		//
		// 记 0 的语义是诚实的："我们没有更早的基准，所以不知道那天用了多少"，
		// 页面底部也写着"每日用量从本功能上线当天开始积累，历史补不回来"。
		delta := int64(0)

		if lastUsed.Valid {
			delta = usedBytes - lastUsed.Int64
			if delta < 0 {
				delta = 0
			}
		}

		if _, err := s.db.Exec(
			`INSERT INTO usage_daily (day, account_id, used_bytes, delta_bytes, recorded_at)
			 VALUES (?, ?, ?, ?, ?)
			 ON CONFLICT(day, account_id) DO UPDATE SET
			     used_bytes = excluded.used_bytes,
			     delta_bytes = excluded.delta_bytes,
			     recorded_at = excluded.recorded_at`,
			day, accountID, usedBytes, delta, now,
		); err != nil {
			return fmt.Errorf("store: 写入每日用量失败：%w", err)
		}

		return nil

	default:
		return fmt.Errorf("store: 读取当日用量失败：%w", err)
	}
}

// AddConnectionSeconds 把一段在线时长累加到"今天"。
//
// deviceID 参与主键：同一个账号多台设备同时在线时，时长要分别累加
// （合并成一行的话，"两台设备各 1 小时"会变成"1 小时"，而站长看到的是
//
//	"这个账号今天在线 1 小时"——那就少算了一半）。
func (s *Store) AddConnectionSeconds(accountID, deviceID, day string, seconds int64, now int64) error {
	if accountID == "" || seconds <= 0 {
		return nil
	}

	_, err := s.db.Exec(
		`INSERT INTO connection_daily (day, account_id, device_id, seconds, updated_at)
		 VALUES (?, ?, ?, ?, ?)
		 ON CONFLICT(day, account_id, device_id) DO UPDATE SET
		     seconds = seconds + excluded.seconds,
		     updated_at = excluded.updated_at`,
		day, accountID, deviceID, seconds, now,
	)
	if err != nil {
		return fmt.Errorf("store: 累加在线时长失败：%w", err)
	}

	return nil
}

// ConnectionCursorFor 读一台设备上一次心跳的时刻（没有记录时 found 为 false）。
//
// 调用方要拿它算"这次心跳与上次之间过了多久"，所以"没有记录"和"记录是 0"
// 必须能区分开 —— 用 found 而不是返回 0 表示。
func (s *Store) ConnectionCursorFor(deviceID string) (int64, bool, error) {
	var lastAt int64

	err := s.db.QueryRow(
		`SELECT last_at FROM connection_cursor WHERE device_id = ?`, deviceID,
	).Scan(&lastAt)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("store: 读取心跳游标失败：%w", err)
	}

	return lastAt, true, nil
}

// TouchConnectionCursor 记下"这台设备刚刚心跳过"。
func (s *Store) TouchConnectionCursor(deviceID, accountID string, at int64) error {
	if deviceID == "" {
		return nil
	}

	_, err := s.db.Exec(
		`INSERT INTO connection_cursor (device_id, account_id, last_at) VALUES (?, ?, ?)
		 ON CONFLICT(device_id) DO UPDATE SET
		     account_id = excluded.account_id,
		     last_at = excluded.last_at`,
		deviceID, accountID, at,
	)
	if err != nil {
		return fmt.Errorf("store: 更新心跳游标失败：%w", err)
	}

	return nil
}

// RecordUpstreamDaily 记一次**线路级**每日用量快照。
//
// ===========================================================================
// 为什么这个才是准的
// ===========================================================================
// 上游的 `subscription-userinfo` 报的就是整条线路的累计用量，所以
// "线路今天用了多少" = 今天的线路累计 − 上一天的线路累计 —— 直接可得、不打折。
//
// 而账号级用量在上游侧**不存在**（一条线路被多个账号共用）。
// 详见 schema.sql 里 upstream_daily 的说明。
//
// 累计值变小（上游重置统计）时增量记 0，不记负数。
func (s *Store) RecordUpstreamDaily(upstreamID int64, usedBytes, totalBytes int64, day string, now int64) error {
	if upstreamID <= 0 {
		return nil
	}

	var previousUsed int64
	err := s.db.QueryRow(
		`SELECT used_bytes FROM upstream_daily WHERE upstream_id = ? AND day = ?`,
		upstreamID, day,
	).Scan(&previousUsed)

	switch {
	case err == nil:
		add := usedBytes - previousUsed
		if add < 0 {
			add = 0
		}

		_, err = s.db.Exec(
			`UPDATE upstream_daily
			 SET used_bytes = ?, total_bytes = ?, delta_bytes = delta_bytes + ?, recorded_at = ?
			 WHERE upstream_id = ? AND day = ?`,
			usedBytes, totalBytes, add, now, upstreamID, day,
		)

		return err

	case errors.Is(err, sql.ErrNoRows):
		var lastUsed sql.NullInt64

		if err := s.db.QueryRow(
			`SELECT used_bytes FROM upstream_daily
			 WHERE upstream_id = ? AND day < ?
			 ORDER BY day DESC LIMIT 1`,
			upstreamID, day,
		).Scan(&lastUsed); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("store: 读取上一天线路用量失败：%w", err)
		}

		// 与 usage_daily 同一条规则：没有上一天的基准时增量记 0，
		// 而不是把"线路的历史累计"当成"这一天的流量"（见那边的长注释）。
		delta := int64(0)

		if lastUsed.Valid {
			delta = usedBytes - lastUsed.Int64
			if delta < 0 {
				delta = 0
			}
		}

		if _, err := s.db.Exec(
			`INSERT INTO upstream_daily (day, upstream_id, used_bytes, total_bytes, delta_bytes, recorded_at)
			 VALUES (?, ?, ?, ?, ?, ?)
			 ON CONFLICT(day, upstream_id) DO UPDATE SET
			     used_bytes = excluded.used_bytes,
			     total_bytes = excluded.total_bytes,
			     delta_bytes = excluded.delta_bytes,
			     recorded_at = excluded.recorded_at`,
			day, upstreamID, usedBytes, totalBytes, delta, now,
		); err != nil {
			return fmt.Errorf("store: 写入线路每日用量失败：%w", err)
		}

		return nil

	default:
		return fmt.Errorf("store: 读取当日线路用量失败：%w", err)
	}
}

// LineUsage 是一条线路当前的用量概览。
type LineUsage struct {
	UpstreamID int64
	// Name 是站长为这条线路起的名字（后台「线路」里填的）。
	//
	// 有名字就用名字：后台统计页以前只会印「线路 #3」，而站长认的是「线路一」。
	Name       string
	UsedBytes  int64
	TotalBytes int64
	// Accounts 是有多少账号在共用这条线路。
	//
	// 它是"账号级用量能不能显示"的判据：等于 1 时说明这条线路是该账号独占的，
	// 那个账号的用量数字是准的；大于 1 时**谁也不能用**（只能看线路总量）。
	Accounts   int
	ObservedAt int64
}

// LineUsageOverview 返回每条线路的当前用量与共用它的账号数。
//
// ===========================================================================
// 数据来源：upstream_daily（**不是** link_usage 的 grant: 行）
// ===========================================================================
// 第一版这里读的是 `link_usage` 里 slug 形如 `grant:<线路id>` 的行 ——
// 那一种行**根本不存在**：`grant:` 后面跟的是**套餐的 grantID**
// （见 cncp.usageKeyForGrant），不是线路 id。
// 于是 CAST(substr(slug,7) AS INTEGER) 全部算成 0、join 不上任何线路，
// 后台「线路用量」卡片与账号表的已用都显示成 `0 B / 不限`（线上实测到了）。
//
// 线路级的准确数字在 `upstream_daily`（cncp.recordLineUsage 写的）：
// used_bytes 就是上游报的整条线路累计。新库/刚上线还没有每日快照时，
// 退回到 `upstream_usage`（按设备记的上游观测）。
func (s *Store) LineUsageOverview() ([]LineUsage, error) {
	rows, err := s.db.Query(
		`SELECT u.id,
		        COALESCE(u.name, ''),
		        COALESCE(daily.total_bytes, live.total_bytes, 0),
		        COALESCE(daily.used_bytes, live.used_bytes, 0),
		        COALESCE(daily.observed_at, live.observed_at, 0),
		        COALESCE(ac.n, 0)
		 FROM upstreams u
		 LEFT JOIN (
		     -- 每条线路最近一天的快照
		     SELECT upstream_id,
		            MAX(used_bytes)  AS used_bytes,
		            MAX(total_bytes) AS total_bytes,
		            MAX(recorded_at) AS observed_at
		     FROM upstream_daily
		     WHERE day = (
		         SELECT MAX(day) FROM upstream_daily AS inner_d
		         WHERE inner_d.upstream_id = upstream_daily.upstream_id
		     )
		     GROUP BY upstream_id
		 ) daily ON daily.upstream_id = u.id
		 LEFT JOIN (
		     -- 还没有每日快照时的退路：按设备观测到的上游用量
		     SELECT upstream_id,
		            MAX(last_used_bytes)  AS used_bytes,
		            MAX(last_total_bytes) AS total_bytes,
		            MAX(last_seen_at)     AS observed_at
		     FROM upstream_usage
		     GROUP BY upstream_id
		 ) live ON live.upstream_id = u.id
		 LEFT JOIN (
		     SELECT upstream_id, COUNT(DISTINCT account_id) AS n
		     FROM account_plans
		     WHERE revoked_at IS NULL AND upstream_id IS NOT NULL
		     GROUP BY upstream_id
		 ) ac ON ac.upstream_id = u.id
		 GROUP BY u.id
		 ORDER BY u.id`,
	)
	if err != nil {
		return nil, fmt.Errorf("store: 统计线路用量失败：%w", err)
	}
	defer rows.Close()

	result := []LineUsage{}

	for rows.Next() {
		var item LineUsage

		if err := rows.Scan(
			&item.UpstreamID, &item.Name, &item.TotalBytes, &item.UsedBytes, &item.ObservedAt, &item.Accounts,
		); err != nil {
			return nil, err
		}
		result = append(result, item)
	}

	return result, rows.Err()
}

// SharedUpstreamIDs 返回"被多个账号共用"的线路 id 集合。
//
// 用它来决定账号表里的"已用"能不能显示：共用线路上的数字是**整条线路**的，
// 挂到某个账号名下就是错的。
func (s *Store) SharedUpstreamIDs() (map[int64]bool, error) {
	rows, err := s.db.Query(
		`SELECT upstream_id
		 FROM account_plans
		 WHERE revoked_at IS NULL AND upstream_id IS NOT NULL
		 GROUP BY upstream_id
		 HAVING COUNT(DISTINCT account_id) > 1`,
	)
	if err != nil {
		return nil, fmt.Errorf("store: 统计共用线路失败：%w", err)
	}
	defer rows.Close()

	shared := map[int64]bool{}

	for rows.Next() {
		var id int64

		if err := rows.Scan(&id); err != nil {
			return nil, err
		}

		shared[id] = true
	}

	return shared, rows.Err()
}

// LineTrafficSeries 返回最近 days 天的**线路级**每日流量（所有线路合计）。
//
// 这是趋势图该用的数据：它直接来自上游的累计值，不会因为"几个账号同时在线"
// 而被重复计算（账号级那套会 —— 每个账号的日增量都≈整条线路的日增长）。
func (s *Store) LineTrafficSeries(days int, now time.Time) ([]DayBytes, error) {
	if days <= 0 {
		return nil, nil
	}

	series := make([]DayBytes, 0, days)
	index := map[string]int{}

	for offset := days - 1; offset >= 0; offset-- {
		day := now.AddDate(0, 0, -offset).Format("2006-01-02")
		index[day] = len(series)
		series = append(series, DayBytes{Day: day})
	}

	rows, err := s.db.Query(
		`SELECT day, COALESCE(SUM(delta_bytes), 0)
		 FROM upstream_daily
		 WHERE day >= ?
		 GROUP BY day`,
		series[0].Day,
	)
	if err != nil {
		return nil, fmt.Errorf("store: 统计线路每日流量失败：%w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var day string
		var total int64

		if err := rows.Scan(&day, &total); err != nil {
			return nil, err
		}

		if position, ok := index[day]; ok {
			series[position].Bytes = total
		}
	}

	return series, rows.Err()
}

// ConnectionSecondsFor 返回一个账号某一天的在线秒数（没有记录时返回 0）。
func (s *Store) ConnectionSecondsFor(accountID, day string) (int64, error) {
	var total sql.NullInt64

	err := s.db.QueryRow(
		`SELECT SUM(seconds) FROM connection_daily WHERE account_id = ? AND day = ?`,
		accountID, day,
	).Scan(&total)
	if err != nil {
		return 0, fmt.Errorf("store: 读取当日在线时长失败：%w", err)
	}

	return total.Int64, nil
}

// DeleteOldDailyStats 清理过期的统计行，避免这几张表无限增长。
//
// 与 email_codes 不同的是：这里**没有限速之类的副作用**，
// 纯粹是历史数据，所以保留期可以大方一点（默认 400 天，够看一整年）。
//
// 心跳游标也在这里清：它按设备一行、量很小，但设备删掉之后那行就永远
// 留着没人动 —— 一起按时间清掉最省事（400 天没心跳的设备也不需要它的游标了）。
func (s *Store) DeleteOldDailyStats(beforeDay string) (int64, error) {
	var removed int64

	for _, table := range []string{"usage_daily", "connection_daily", "account_traffic_daily"} {
		result, err := s.db.Exec(
			fmt.Sprintf(`DELETE FROM %s WHERE day < ?`, table), beforeDay,
		)
		if err != nil {
			return removed, fmt.Errorf("store: 清理 %s 失败：%w", table, err)
		}

		count, err := result.RowsAffected()
		if err != nil {
			return removed, err
		}

		removed += count
	}

	// 游标按时间戳（不是日期字符串）比较，所以要把它换成当天的 0 点。
	cutoff, err := time.Parse("2006-01-02", beforeDay)
	if err != nil {
		return removed, fmt.Errorf("store: 清理时间格式不对：%w", err)
	}

	for _, table := range []string{"connection_cursor", "device_traffic_cursor"} {
		result, err := s.db.Exec(
			fmt.Sprintf(`DELETE FROM %s WHERE last_at < ?`, table), cutoff.Unix(),
		)
		if err != nil {
			return removed, fmt.Errorf("store: 清理 %s 失败：%w", table, err)
		}

		count, err := result.RowsAffected()
		if err != nil {
			return removed, err
		}

		removed += count
	}

	return removed, nil
}

/* ===========================================================================
   账号用量（客户端上报）
   ===========================================================================
   上游只报整条线路的累计，所以"某个账号用了多少"只能由客户端的内核数出来
   （见 schema.sql 里那两段的说明）。这一组函数负责：

     · RecordClientTraffic  收下客户端上报的**累计值**，换算成增量并落库
     · AccountTrafficTotals 按区间取每个账号的用量（后台表格用）
     · AccountTrafficSeries 按天取总量（趋势图用）
     · AccountTrafficAllTime 取一个账号的历史总量

   日期一律是**服务器本地日期**字符串，与 usage_daily / connection_daily
   一致 —— 三张表"某天"必须是同一天，否则页面上的数字对不上。
*/

// RecordClientTraffic 收下一次客户端上报的用量累计值。
//
// ===========================================================================
// 为什么传进来的是"累计值"而不是"这次用了多少"
// ===========================================================================
// 与在线时长同一个理由：让客户端自己算"我刚用了 12MB"依赖它的时钟与算术，
// 而**累计计数器是内核自己维护的**（从内核启动起单调递增），客户端只要
// 原样报出来就行。增量的计算放在服务端，减去上一次报的值 ——
// 于是"两次上报之间丢了几拍"也不会算错（差值正好覆盖整段）。
//
// ===========================================================================
// 三种"计数器倒退"都按"新基线"处理（不记负数）
// ===========================================================================
//  1. 客户端或内核重启 → 内核计数器从 0 开始
//  2. 同一台设备换了账号 → 那个累计值不属于新账号
//  3. 客户端时钟/内存异常 → 同上，宁可漏记也不凭空多记
//
// 返回值是这次实际计入的增量（0 表示"只是个新基线"），只用于日志与排障。
func (s *Store) RecordClientTraffic(
	deviceID, accountID string,
	totalBytes int64,
	day string,
	now int64,
) (int64, error) {
	if deviceID == "" || accountID == "" || totalBytes < 0 {
		return 0, nil
	}

	var (
		lastTotal int64
		lastOwner string
	)

	err := s.db.QueryRow(
		`SELECT last_total_bytes, account_id FROM device_traffic_cursor WHERE device_id = ?`,
		deviceID,
	).Scan(&lastTotal, &lastOwner)

	delta := int64(0)

	switch {
	case errors.Is(err, sql.ErrNoRows):
		// 第一次收到这台设备的上报：把当前累计值当作基线。
		//
		// ⚠️ 刻意**不**把 totalBytes 整段计入：那个数字是"内核从启动到现在"，
		// 我们并不知道它有多少是在本站之前发生的（比如客户端刚升级、
		// 或者这台设备以前用别的账号连过）。记 0 的意义与 usage_daily 里
		// "第一次观测没有基准"完全一样。
		if _, err := s.db.Exec(
			`INSERT INTO device_traffic_cursor (device_id, account_id, last_total_bytes, last_at)
			 VALUES (?, ?, ?, ?)
			 ON CONFLICT(device_id) DO UPDATE SET
			     account_id = excluded.account_id,
			     last_total_bytes = excluded.last_total_bytes,
			     last_at = excluded.last_at`,
			deviceID, accountID, totalBytes, now,
		); err != nil {
			return 0, fmt.Errorf("store: 写入设备流量游标失败：%w", err)
		}

		return 0, nil

	case err != nil:
		return 0, fmt.Errorf("store: 读取设备流量游标失败：%w", err)

	case lastOwner != accountID:
		// 换账号：计数器是内核的累计值，不能算到新账号头上。重设基线。
		delta = 0

	case totalBytes < lastTotal:
		// 计数器倒退 = 内核/客户端重启。重设基线。
		delta = 0

	default:
		delta = totalBytes - lastTotal
	}

	if _, err := s.db.Exec(
		`UPDATE device_traffic_cursor
		 SET account_id = ?, last_total_bytes = ?, last_at = ?
		 WHERE device_id = ?`,
		accountID, totalBytes, now, deviceID,
	); err != nil {
		return 0, fmt.Errorf("store: 更新设备流量游标失败：%w", err)
	}

	if delta <= 0 {
		return 0, nil
	}

	err = func() error {
		_, execErr := s.db.Exec(
			`INSERT INTO account_traffic_daily (day, account_id, used_bytes, updated_at)
			 VALUES (?, ?, ?, ?)
			 ON CONFLICT(day, account_id) DO UPDATE SET
			     used_bytes = used_bytes + excluded.used_bytes,
			     updated_at = excluded.updated_at`,
			day, accountID, delta, now,
		)

		return execErr
	}()

	return delta, err
}

// AccountTrafficTotal 是一个账号在一段区间内的用量（闭区间，按日期字符串比）。
type AccountTrafficTotal struct {
	AccountID string
	UsedBytes int64
	// LastReportedAt 是该账号最近一次上报的时刻（0 = 从来没上报过）。
	//
	// 页面靠它区分"这个账号没用人家的流量"和"这个账号的客户端还没上报功能"——
	// 两者都显示 0，但含义完全不同（后者要提示站长"等客户端升级"）。
	LastReportedAt int64
}

// AccountTrafficTotals 返回区间内每个账号的用量。
//
// fromDay / toDay 是 'YYYY-MM-DD'，两边都含。传空串表示不限制那一侧
// （"全部"就是两个都传空）。
func (s *Store) AccountTrafficTotals(fromDay, toDay string) ([]AccountTrafficTotal, error) {
	query := `SELECT account_id, SUM(used_bytes), MAX(updated_at)
	          FROM account_traffic_daily WHERE 1 = 1`
	args := []any{}

	if fromDay != "" {
		query += ` AND day >= ?`
		args = append(args, fromDay)
	}

	if toDay != "" {
		query += ` AND day <= ?`
		args = append(args, toDay)
	}

	query += ` GROUP BY account_id ORDER BY SUM(used_bytes) DESC`

	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("store: 统计账号用量失败：%w", err)
	}
	defer rows.Close()

	result := []AccountTrafficTotal{}

	for rows.Next() {
		var item AccountTrafficTotal

		if err := rows.Scan(&item.AccountID, &item.UsedBytes, &item.LastReportedAt); err != nil {
			return nil, err
		}

		result = append(result, item)
	}

	return result, rows.Err()
}

// AccountTrafficSeries 返回最近 days 天"所有账号合计"的用量（趋势图用）。
//
// ⚠️ 这里的合计**可能小于真实**：只有装了带上报功能的客户端的那部分账号
// 才会计入（见页面上的说明）。而线路用量是准的 —— 两个数字放在一起看时，
// 应当以线路那个为准。
func (s *Store) AccountTrafficSeries(days int, now time.Time) ([]DayBytes, error) {
	if days <= 0 {
		return nil, nil
	}

	series := make([]DayBytes, 0, days)
	index := map[string]int{}

	for offset := days - 1; offset >= 0; offset-- {
		day := now.AddDate(0, 0, -offset).Format("2006-01-02")
		index[day] = len(series)
		series = append(series, DayBytes{Day: day})
	}

	rows, err := s.db.Query(
		`SELECT day, COALESCE(SUM(used_bytes), 0)
		 FROM account_traffic_daily
		 WHERE day >= ?
		 GROUP BY day`,
		series[0].Day,
	)
	if err != nil {
		return nil, fmt.Errorf("store: 统计每日账号用量失败：%w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var day string
		var total int64

		if err := rows.Scan(&day, &total); err != nil {
			return nil, err
		}

		if position, ok := index[day]; ok {
			series[position].Bytes = total
		}
	}

	return series, rows.Err()
}

// AccountTrafficDays 返回一个账号在某段区间**按天**的上报用量。
//
// 只返回**有上报的天**（按天升序）：没有上报的那天不是"用了 0"，
// 而是"那天的客户端没连过/没上报"，页面不该给它编一根 0 高的柱子。
func (s *Store) AccountTrafficDays(accountID, fromDay, toDay string) ([]DayBytes, error) {
	if accountID == "" {
		return nil, nil
	}

	query := `SELECT day, used_bytes FROM account_traffic_daily WHERE account_id = ?`
	args := []any{accountID}

	if fromDay != "" {
		query += ` AND day >= ?`
		args = append(args, fromDay)
	}

	if toDay != "" {
		query += ` AND day <= ?`
		args = append(args, toDay)
	}

	query += ` ORDER BY day`

	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("store: 读取账号每日用量失败：%w", err)
	}
	defer rows.Close()

	result := []DayBytes{}

	for rows.Next() {
		var item DayBytes

		if err := rows.Scan(&item.Day, &item.Bytes); err != nil {
			return nil, err
		}

		result = append(result, item)
	}

	return result, rows.Err()
}

// DeviceTrafficCursor 是一台设备最近一次上报的用量累计值。
type DeviceTrafficCursor struct {
	DeviceID       string
	LastTotalBytes int64
	LastAt         int64
}

// DeviceTrafficCursorsFor 返回一个账号名下各设备最近一次上报的累计值。
//
// 用途只有一个：账号详情页在"这个账号这个月用了 300GB"下面列出
// "哪台设备报的" —— 多设备时站长要能看出是哪台在用。
// 这个值是**客户端口径的累计**（内核启动起），不是账号的用量，别拿它当数字展示。
func (s *Store) DeviceTrafficCursorsFor(accountID string) ([]DeviceTrafficCursor, error) {
	if accountID == "" {
		return nil, nil
	}

	rows, err := s.db.Query(
		`SELECT device_id, last_total_bytes, last_at
		 FROM device_traffic_cursor WHERE account_id = ?
		 ORDER BY last_at DESC`,
		accountID,
	)
	if err != nil {
		return nil, fmt.Errorf("store: 读取设备用量游标失败：%w", err)
	}
	defer rows.Close()

	result := []DeviceTrafficCursor{}

	for rows.Next() {
		var item DeviceTrafficCursor

		if err := rows.Scan(&item.DeviceID, &item.LastTotalBytes, &item.LastAt); err != nil {
			return nil, err
		}

		result = append(result, item)
	}

	return result, rows.Err()
}

// AccountTrafficTotalFor 返回一个账号**全部时间**的上报用量（客户端口径）。
//
// 给客户端「我的」页显示"已用流量"用：那是这个账号自己的数字，
// 而套餐里那个 usedBytes 在共用线路上是整条线路的（见 schema.sql 的说明）。
func (s *Store) AccountTrafficTotalFor(accountID string) (int64, error) {
	if accountID == "" {
		return 0, nil
	}

	var total sql.NullInt64

	err := s.db.QueryRow(
		`SELECT SUM(used_bytes) FROM account_traffic_daily WHERE account_id = ?`,
		accountID,
	).Scan(&total)
	if err != nil {
		return 0, fmt.Errorf("store: failed to read the account's cumulative usage：%w", err)
	}

	return total.Int64, nil
}

// AccountTrafficFor 返回一个账号某一天上报的用量（没有记录时返回 0）。
func (s *Store) AccountTrafficFor(accountID, day string) (int64, error) {
	var total sql.NullInt64

	err := s.db.QueryRow(
		`SELECT SUM(used_bytes) FROM account_traffic_daily WHERE account_id = ? AND day = ?`,
		accountID, day,
	).Scan(&total)
	if err != nil {
		return 0, fmt.Errorf("store: 读取当日账号用量失败：%w", err)
	}

	return total.Int64, nil
}

// TrafficReportedAt 返回最近一次收到客户端用量上报的时刻（0 = 从来没有）。
//
// 页面靠它说清楚"为什么这一列全是 0"：上报功能随客户端新版本一起发出去，
// 在那之前服务端**没有任何**账号级流量数据。
func (s *Store) TrafficReportedAt() (int64, error) {
	var last sql.NullInt64

	err := s.db.QueryRow(`SELECT MAX(last_at) FROM device_traffic_cursor`).Scan(&last)
	if err != nil {
		return 0, fmt.Errorf("store: 读取上报时刻失败：%w", err)
	}

	return last.Int64, nil
}
