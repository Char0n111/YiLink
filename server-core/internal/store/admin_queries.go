package store

import (
	"database/sql"
	"errors"
	"strconv"
	"strings"
	"time"
)

// 本文件放管理端需要的查询。它们与面向客户端的查询分开，
// 因为关注点不同：管理端要"看到全貌"（所有账号、所有设备），
// 而客户端只关心自己那一条。

// AccountListFilter 是账号列表的筛选与排序参数。
//
// 为什么单独一个结构：后台账号列表支持按状态筛选、按关键字搜索、按列排序后，
// 参数多了起来 —— 散着传很容易把顺序传反，而且每个参数都必须过白名单，
// 收进结构里正好集中做这件事。
type AccountListFilter struct {
	// Status 为空 = 全部；只认 active / pending / disabled，其他值一律当"全部"。
	Status string
	// Search 对 account_id / email / qq 做**包含**匹配。空串 = 不过滤。
	Search string
	// Sort 只认 listAccountsSortColumns 里的键；其他值回退 created_at。
	Sort string
	// Asc 为 false 时按该列倒序（默认：最新的在前）。
	Asc bool
}

// listAccountsSortColumns 是排序键的**白名单**：ORDER BY 里拼接的列名只能出自这里。
// 任何用户输入直接进 SQL 都是注入漏洞，所以先过这张表。
var listAccountsSortColumns = map[string]string{
	"created_at":    "created_at",
	"last_login_at": "last_login_at",
	"account_id":    "account_id",
}

const listAccountsColumns = `account_id, email, qq, name, password_hash, status, registered_ip,
		        review_note, reviewed_at, log_enabled, log_request_at, created_at, updated_at, last_login_at`

// ValidAccountSortKey 报告 key 是否是账号列表支持的排序键。
// adminpanel 用它校验查询串里的 ?sort=，白名单只有这一份（在 store 层）。
func ValidAccountSortKey(key string) bool {
	_, ok := listAccountsSortColumns[key]

	return ok
}

// ListAccountsFiltered 返回按条件筛选与排序后的账号。
//
// 为什么在 SQL 里筛而不是"全查出来在 Go 里筛"：账号表是后台最大的表，列表页
// 还要对每行补查套餐/设备数（N+1）。先把行数筛下来，N+1 的 N 才是真实需要的。
func (s *Store) ListAccountsFiltered(f AccountListFilter) ([]Account, error) {
	column, ok := listAccountsSortColumns[f.Sort]
	if !ok {
		column = "created_at"
	}
	direction := "DESC"
	if f.Asc {
		direction = "ASC"
	}

	query := `SELECT ` + listAccountsColumns + ` FROM accounts WHERE 1=1`
	var args []any

	switch f.Status {
	case "active", "pending", "disabled":
		query += ` AND status = ?`
		args = append(args, f.Status)
	}

	if search := strings.TrimSpace(f.Search); search != "" {
		// LIKE 的通配符必须转义：站长搜 "100%" 时不能变成"以 100 开头"。
		escaped := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(search)
		pattern := "%" + escaped + "%"
		query += ` AND (account_id LIKE ? ESCAPE '\' OR email LIKE ? ESCAPE '\' OR qq LIKE ? ESCAPE '\')`
		args = append(args, pattern, pattern, pattern)
	}

	query += ` ORDER BY ` + column + ` ` + direction + `, account_id ASC`

	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	return scanAccounts(rows)
}

// scanAccounts 是 ListAccountsFiltered 共用的行扫描。
func scanAccounts(rows *sql.Rows) ([]Account, error) {
	var accounts []Account
	for rows.Next() {
		var account Account
		var qq sql.NullString
		var reviewedAt, lastLoginAt sql.NullInt64

		if err := rows.Scan(
			&account.AccountID, &account.Email, &qq, &account.Name, &account.PasswordHash,
			&account.Status, &account.RegisteredIP, &account.ReviewNote,
			&reviewedAt, &account.LogEnabled, &account.LogRequestAt, &account.CreatedAt, &account.UpdatedAt, &lastLoginAt,
		); err != nil {
			return nil, err
		}

		account.QQ = qq.String
		if reviewedAt.Valid {
			account.ReviewedAt = &reviewedAt.Int64
		}
		if lastLoginAt.Valid {
			account.LastLoginAt = &lastLoginAt.Int64
		}

		accounts = append(accounts, account)
	}

	return accounts, rows.Err()
}

// SetAccountStatus 修改账号状态（active / disabled）。
func (s *Store) SetAccountStatus(accountID, status string) error {
	result, err := s.db.Exec(
		`UPDATE accounts SET status = ?, updated_at = ? WHERE account_id = ?`,
		status, time.Now().Unix(), accountID)
	if err != nil {
		return err
	}

	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return ErrNotFound
	}

	return nil
}

// SetAccountLogEnabled 开/关某个账号的"允许客户端把诊断日志落盘"。
//
// 只动这一列（以及 updated_at）：这是站长对自己授权的表达，
// 不该顺带改账号状态或其它字段。
func (s *Store) SetAccountLogEnabled(accountID string, enabled bool) error {
	value := 0
	if enabled {
		value = 1
	}

	result, err := s.db.Exec(
		`UPDATE accounts SET log_enabled = ?, updated_at = ? WHERE account_id = ?`,
		value, time.Now().Unix(), accountID)
	if err != nil {
		return err
	}

	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return ErrNotFound
	}

	return nil
}

// UpdateAccountPassword 重设口令哈希。
func (s *Store) UpdateAccountPassword(accountID, passwordHash string) error {
	result, err := s.db.Exec(
		`UPDATE accounts SET password_hash = ?, updated_at = ? WHERE account_id = ?`,
		passwordHash, time.Now().Unix(), accountID)
	if err != nil {
		return err
	}

	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return ErrNotFound
	}

	return nil
}

// ListPlans 返回全部套餐模板。
//
// ⚠️ 这是**后台**用的列表：不过滤是否上架（站长要看见全部模板、
// 包括没上架的），也不按 sort_order 排（后台按 id 排更好找）。
// 客户端要的那一份是 ListStorefrontPlans。
func (s *Store) ListPlans() ([]Plan, error) {
	rows, err := s.db.Query(
		`SELECT id, name, title, service_status, duration_days, device_limit,
		        traffic_limit_bytes, price_cents, listed, sort_order,
		        rewrite_profile_id, node_filter_id, reset_mode, reset_day, reset_interval_days,
		                    allowed_nodes, blocked_nodes,
		        api_quota_mode, api_quota_period, api_quota_limit, api_enabled,
		        created_at, updated_at
		 FROM plans ORDER BY id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var plans []Plan
	for rows.Next() {
		var plan Plan
		var profileID sql.NullInt64
		var filterID sql.NullInt64
		var apiEnabled int
		var listed int

		// api_quota_limit 单独读成文本：老库里这一列出现过把 period
		// （"month"/"total"）串进来的记录，直接扫进 int64 会整页 500。
		var quotaLimit sql.NullString

		if err := rows.Scan(
			&plan.ID, &plan.Name, &plan.Title, &plan.ServiceStatus, &plan.DurationDays,
			&plan.DeviceLimit, &plan.TrafficLimitBytes,
			&plan.PriceCents, &listed, &plan.SortOrder, &profileID, &filterID,
			&plan.ResetMode, &plan.ResetDay, &plan.ResetIntervalDays,
			&plan.AllowedNodes, &plan.BlockedNodes,
			&plan.APIQuotaMode, &plan.APIQuotaPeriod, &quotaLimit, &apiEnabled,
			&plan.CreatedAt, &plan.UpdatedAt,
		); err != nil {
			return nil, err
		}

		// SQLite 里没有 bool：0/1 存的是整数，读回来要翻译成 bool，
		// 否则模板里 `{{if .Listed}}` 永远为假。
		plan.Listed = listed != 0
		plan.APIEnabled = apiEnabled != 0
		plan.APIQuotaLimit = parseQuotaLimitValue(quotaLimit)

		if profileID.Valid {
			plan.RewriteProfileID = &profileID.Int64
		}
		if filterID.Valid {
			plan.NodeFilterID = &filterID.Int64
		}
		plans = append(plans, plan)
	}

	return plans, rows.Err()
}

// ListStorefrontPlans 返回**客户端可见**的套餐目录（`GET /api/v1/plans` 的数据源）。
//
// ===========================================================================
// 为什么单独一个方法，而不是调用方自己从 ListPlans 里筛
// ===========================================================================
// 筛选条件（listed = 1）与排序（sort_order, id）是**契约**的一部分
// （docs/套餐页-服务端套餐目录.md），写在这里就只有一处会错。
// 让每个调用方各写一遍 WHERE，迟早在某一处漏掉 listed 过滤 ——
// 那意味着后台里"没勾上架"的模板出现在用户面前，而那是站长**明确不想卖**的东西。
//
// 排序用 `sort_order, id`：sort_order 相同的（大多数老模板都是 0）按 id
// 升序，顺序稳定 —— 不会因为某次 VACUUM 或查询计划变化而跳来跳去。
func (s *Store) ListStorefrontPlans() ([]Plan, error) {
	rows, err := s.db.Query(
		`SELECT id, name, title, service_status, duration_days, device_limit,
		        traffic_limit_bytes, price_cents, listed, sort_order,
		        rewrite_profile_id, node_filter_id, reset_mode, reset_day, reset_interval_days,
		                    allowed_nodes, blocked_nodes,
		        api_quota_mode, api_quota_period, api_quota_limit, api_enabled,
		        created_at, updated_at
		 FROM plans
		 WHERE listed = 1
		 ORDER BY sort_order ASC, id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	// 注意这里用 make 而不是 var：`nil` 切片序列化成 JSON 是 `null`，
	// 而契约要求"没有上架套餐时返回 plans: []"（不是 null、更不是 404）。
	plans := make([]Plan, 0, 8)

	for rows.Next() {
		var plan Plan
		var profileID sql.NullInt64
		var filterID sql.NullInt64
		var apiEnabled int
		var listed int

		// api_quota_limit 单独读成文本：老库里这一列出现过把 period
		// （"month"/"total"）串进来的记录，直接扫进 int64 会整页 500。
		var quotaLimit sql.NullString

		if err := rows.Scan(
			&plan.ID, &plan.Name, &plan.Title, &plan.ServiceStatus, &plan.DurationDays,
			&plan.DeviceLimit, &plan.TrafficLimitBytes,
			&plan.PriceCents, &listed, &plan.SortOrder, &profileID, &filterID,
			&plan.ResetMode, &plan.ResetDay, &plan.ResetIntervalDays,
			&plan.AllowedNodes, &plan.BlockedNodes,
			&plan.APIQuotaMode, &plan.APIQuotaPeriod, &quotaLimit, &apiEnabled,
			&plan.CreatedAt, &plan.UpdatedAt,
		); err != nil {
			return nil, err
		}

		plan.Listed = listed != 0
		plan.APIEnabled = apiEnabled != 0
		plan.APIQuotaLimit = parseQuotaLimitValue(quotaLimit)

		if profileID.Valid {
			plan.RewriteProfileID = &profileID.Int64
		}
		if filterID.Valid {
			plan.NodeFilterID = &filterID.Int64
		}
		plans = append(plans, plan)
	}

	return plans, rows.Err()
}

// PlanByName 按机器名查找套餐模板。
func (s *Store) PlanByName(name string) (*Plan, error) {
	plans, err := s.ListPlans()
	if err != nil {
		return nil, err
	}

	for index := range plans {
		if plans[index].Name == name {
			return &plans[index], nil
		}
	}

	// 也允许用数字 id
	for index := range plans {
		if strconv.FormatInt(plans[index].ID, 10) == strings.TrimSpace(name) {
			return &plans[index], nil
		}
	}

	return nil, ErrNotFound
}

// RevokeAccountPlan 撤销一条已分配套餐。
//
// 用"标记 revokedAt"而不是删除：保留记录才能回答"这个用户之前有过什么"。
// 现有实现也是这个语义（revokedAt），迁移时保持一致。
func (s *Store) RevokeAccountPlan(accountID, grantID string) error {
	result, err := s.db.Exec(
		`UPDATE account_plans SET revoked_at = ?, updated_at = ?
		 WHERE account_id = ? AND grant_id = ? AND revoked_at IS NULL`,
		time.Now().Unix(), time.Now().Unix(), accountID, grantID)
	if err != nil {
		return err
	}

	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return ErrNotFound
	}

	return nil
}

// deviceSortColumns 是设备列表排序键的**白名单**（与账号列表同一套规矩：
// ORDER BY 拼接的列名只能出自这里，防注入）。
var deviceSortColumns = map[string]string{
	"last_seen_at": "last_seen_at",
	"created_at":   "created_at",
	"device_id":    "device_id",
	"account_id":   "account_id",
	"status":       "status",
}

// ValidDeviceSortKey 报告 key 是否是设备列表支持的排序键。
func ValidDeviceSortKey(key string) bool {
	_, ok := deviceSortColumns[key]

	return ok
}

// AllDevices 返回全部设备，按最近出现时间倒序。
//
// accountID 为空时返回所有账号的设备（站长排查"这台设备是谁的"时用）。
func (s *Store) AllDevices(accountID string) ([]Device, error) {
	return s.AllDevicesFiltered(accountID, "", "", false)
}

// AllDevicesFiltered 返回设备列表，可按账号、状态筛选与排序。
//
// status 为空 = 全部；只认 active / pending / blocked，其他值一律当"全部"。
// sort 只认 deviceSortColumns 里的键，其他值回退 last_seen_at（最新的在前）。
// 与账号列表同样的原因（列表页是长列表），筛选放在 SQL 里做。
func (s *Store) AllDevicesFiltered(accountID, status, sort string, asc bool) ([]Device, error) {
	column, ok := deviceSortColumns[sort]
	if !ok {
		column = "last_seen_at"
	}
	direction := "DESC"
	if asc {
		direction = "ASC"
	}

	query := `SELECT device_id, account_id, key_id, public_key, name, platform, status,
	                 created_at, last_seen_at, last_seen_ip, activated_at
	          FROM devices WHERE 1=1`
	args := []any{}

	if accountID != "" {
		query += ` AND account_id = ?`
		args = append(args, accountID)
	}

	switch status {
	case "active", "pending", "blocked":
		query += ` AND status = ?`
		args = append(args, status)
	}

	query += ` ORDER BY ` + column + ` ` + direction + `, device_id ASC`

	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var devices []Device
	for rows.Next() {
		var device Device
		var nullableAccount sql.NullString
		var activatedAt sql.NullInt64

		if err := rows.Scan(
			&device.DeviceID, &nullableAccount, &device.KeyID, &device.PublicKey,
			&device.Name, &device.Platform, &device.Status, &device.CreatedAt,
			&device.LastSeenAt, &device.LastSeenIP, &activatedAt,
		); err != nil {
			return nil, err
		}

		device.AccountID = nullableAccount.String
		if activatedAt.Valid {
			device.ActivatedAt = &activatedAt.Int64
		}
		devices = append(devices, device)
	}

	return devices, rows.Err()
}

// AllRewriteProfiles 返回全部改写档案。
func (s *Store) AllRewriteProfiles() ([]RewriteProfile, error) {
	rows, err := s.db.Query(
		`SELECT id, name, note, node_sources, group_renames, deleted_groups,
		        excluded_proxies, node_name_rules, node_name_prefix, node_name_suffix,
		        server_rewrites, rewrite_sni, show_traffic_node, show_expire_node,
		        user_agent, created_at, updated_at
		 FROM rewrite_profiles ORDER BY id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var profiles []RewriteProfile
	for rows.Next() {
		var profile RewriteProfile
		if err := rows.Scan(
			&profile.ID, &profile.Name, &profile.Note, &profile.NodeSources,
			&profile.GroupRenames, &profile.DeletedGroups, &profile.ExcludedProxies,
			&profile.NodeNameRules, &profile.NodeNamePrefix, &profile.NodeNameSuffix,
			&profile.ServerRewrites, &profile.RewriteSNI, &profile.ShowTrafficNode,
			&profile.ShowExpireNode, &profile.UserAgent, &profile.CreatedAt, &profile.UpdatedAt,
		); err != nil {
			return nil, err
		}
		profiles = append(profiles, profile)
	}

	return profiles, rows.Err()
}

// UpstreamReferences 统计有多少地方在引用某个上游。
//
// 删除上游前必须先看这个数字：`account_plans.upstream_id` 与
// `public_links.upstream_id` 都是 `ON DELETE SET NULL`，所以删掉上游
// **不会**报错，而是把引用悄悄置空。那些套餐/链接随后会退回到自己的
// `upstream_url_enc` 快照地址 —— 能用，但从此不再跟随上游配置。
//
// 不先告诉站长这一点，他删完只会看到"某些用户还在用旧地址"，
// 而完全想不到是自己刚才那一下造成的。
func (s *Store) UpstreamReferences(id int64) (grants int, links int, err error) {
	if err := s.db.QueryRow(
		`SELECT COUNT(*) FROM account_plans WHERE upstream_id = ?`, id).Scan(&grants); err != nil {
		return 0, 0, err
	}

	if err := s.db.QueryRow(
		`SELECT COUNT(*) FROM public_links WHERE upstream_id = ?`, id).Scan(&links); err != nil {
		return 0, 0, err
	}

	return grants, links, nil
}

// DeletePublicLink 删除一条公开订阅链接。
//
// 调用方**还要自己清 `link_usage`**（见 DeleteLinkUsage）——
// 用量表按 slug 记，没有外键能自动带走它。忘了清的话，
// 下一次有人用同一个 slug 建链接，会莫名其妙继承上一个人的已用流量。
func (s *Store) DeletePublicLink(id int64) error {
	result, err := s.db.Exec(`DELETE FROM public_links WHERE id = ?`, id)
	if err != nil {
		return err
	}

	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return ErrNotFound
	}

	return nil
}

// DeleteLinkUsage 删除一条链接的用量统计。
//
// 删不存在的记录不算错（与现有实现的 `unset()` 行为一致）。
func (s *Store) DeleteLinkUsage(slug string) error {
	_, err := s.db.Exec(`DELETE FROM link_usage WHERE slug = ?`, slug)

	return err
}

// DeleteUpstream 删除一个上游。
//
// 引用会被数据库置空（见 UpstreamReferences 的说明）。用量基线
// （`upstream_usage`）由外键 CASCADE 一并删除 —— 那条数据只对
// "和这个上游的累计值比对"有意义，上游没了它就失去含义。
func (s *Store) DeleteUpstream(id int64) error {
	result, err := s.db.Exec(`DELETE FROM upstreams WHERE id = ?`, id)
	if err != nil {
		return err
	}

	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return ErrNotFound
	}

	return nil
}

// UpdateUpstreamEnabled 启用/停用上游。
func (s *Store) UpdateUpstreamEnabled(id int64, enabled bool) error {
	result, err := s.db.Exec(
		`UPDATE upstreams SET enabled = ?, updated_at = ? WHERE id = ?`,
		boolToInt(enabled), time.Now().Unix(), id)
	if err != nil {
		return err
	}

	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return ErrNotFound
	}

	return nil
}

// AllPublicLinks 返回全部公开订阅链接。
//
// 用 publicLinkColumns 而不是自己列一遍字段：之前这里少了
// access_password_hash / setup_token_* / rewrite_profile_id，
// 于是管理后台看不出"这条链接有没有设密、有没有待用的设密链接"。
func (s *Store) AllPublicLinks() ([]PublicLink, error) {
	rows, err := s.db.Query(
		`SELECT ` + publicLinkColumns + ` FROM public_links ORDER BY id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var links []PublicLink
	for rows.Next() {
		link, err := s.scanPublicLink(rows)
		if err != nil {
			return nil, err
		}

		links = append(links, *link)
	}

	return links, rows.Err()
}

// AllSettings 返回全部设置。
func (s *Store) AllSettings() (map[string]string, error) {
	rows, err := s.db.Query(`SELECT key, value FROM settings ORDER BY key ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	settings := map[string]string{}
	for rows.Next() {
		var key, value string
		if err := rows.Scan(&key, &value); err != nil {
			return nil, err
		}
		settings[key] = value
	}

	return settings, rows.Err()
}

// SecretSettingKeys 是**不该明文打印到终端**的设置键。
//
// 命令行输出会被复制粘贴到聊天窗口、工单、截图里。密钥一旦这样流出去，
// 就等于把加密数据一起交出去了。所以列出设置时对这些键做遮蔽。
func SecretSettingKeys() map[string]bool {
	return map[string]bool{
		"app_key":                    true,
		"legacy_app_key_fingerprint": true,
		"admin_password_hash":        true,
		"api_key":                    true,
		// api_token_hash 是遗留管理接口 `/api/*` 的凭据。
		//
		// 必须遮蔽：那条接口会**明文返回全部上游地址**（含订阅 token），
		// 所以这个哈希泄露 = 全部线路的凭据泄露。
		// 命令行的输出经常被粘进聊天窗口或截图，不该在那里出现。
		"api_token_hash": true,
		"smtp_password":  true,
	}
}

// ClientReportSummary 是一个账号的上报汇总（列表页用）。
type ClientReportSummary struct {
	AccountID string
	// Count 是保留窗口内该账号的上报条数。
	Count int
	// LastAt 是最近一次上报的时间。
	LastAt int64
	// LastStage / LastPlatform 是最近那一条的摘要，便于一眼看出问题类型。
	LastStage    string
	LastPlatform string
}

// ClientReportSummaries 按账号汇总上报。
//
// ===========================================================================
// 为什么先按账号分组，而不是直接铺一张全站日志表
// ===========================================================================
// 上报是**排障**用的：站长的动作永远是"某个用户说用不了 → 看他上传了什么"。
// 一上来就铺全部日志，找那个用户的过程本身就是翻页找名字，
// 而日志正文很长，几屏之后就完全没法看了。
//
// 按账号聚合之后，列表页是"谁在报错、报了几次、最近一次什么时候"，
// 点进去才是那个人的日志。
func (s *Store) ClientReportSummaries() ([]ClientReportSummary, error) {
	rows, err := s.db.Query(
		`SELECT COALESCE(NULLIF(account_id, ''), '(未登录)') AS who,
		        COUNT(*) AS n,
		        MAX(created_at) AS last_at
		 FROM client_reports
		 GROUP BY who
		 ORDER BY last_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var summaries []ClientReportSummary
	for rows.Next() {
		var item ClientReportSummary
		if err := rows.Scan(&item.AccountID, &item.Count, &item.LastAt); err != nil {
			return nil, err
		}
		summaries = append(summaries, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// ⚠️ 上面那个 rows 必须**先关掉**再发下面的查询。
	//
	// 连接池被设成了 MaxOpenConns(1)（SQLite 单写者），
	// 在 rows 还开着的时候再发一个查询会**永久死锁** ——
	// 这个坑在 FirstEnabledUpstream 上踩过一次，现象是命令挂住不动。
	for index := range summaries {
		var stage, platform string

		err := s.db.QueryRow(
			`SELECT stage, platform FROM client_reports
			 WHERE COALESCE(NULLIF(account_id, ''), '(未登录)') = ?
			 ORDER BY created_at DESC, id DESC LIMIT 1`,
			summaries[index].AccountID,
		).Scan(&stage, &platform)
		if err != nil {
			// 汇总能拿到、明细读不到（并发删了）不该让整页失败。
			continue
		}

		summaries[index].LastStage = stage
		summaries[index].LastPlatform = platform
	}

	return summaries, nil
}

// ClientReportsForAccount 返回某个账号的上报明细。
func (s *Store) ClientReportsForAccount(accountID string, limit int) ([]ClientReport, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}

	// "(未登录)" 是一个**显示用**的占位符，落库时 account_id 是空串。
	// 这里要把它换回去，否则点了"未登录"那一行会查出空列表。
	key := accountID
	if key == "(未登录)" {
		key = ""
	}

	rows, err := s.db.Query(
		`SELECT id, account_id, device_id, platform, client_version, stage, message, ip, created_at
		 FROM client_reports
		 WHERE account_id = ?
		 ORDER BY created_at DESC, id DESC LIMIT ?`,
		key, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var reports []ClientReport
	for rows.Next() {
		var report ClientReport
		if err := rows.Scan(
			&report.ID, &report.AccountID, &report.DeviceID, &report.Platform,
			&report.ClientVersion, &report.Stage, &report.Message, &report.IP,
			&report.CreatedAt,
		); err != nil {
			return nil, err
		}
		reports = append(reports, report)
	}

	return reports, rows.Err()
}

// RecentClientReports 返回最近的客户端错误上报。
func (s *Store) RecentClientReports(limit int) ([]ClientReport, error) {
	if limit <= 0 || limit > 500 {
		limit = 50
	}

	rows, err := s.db.Query(
		`SELECT account_id, device_id, platform, client_version, stage, message, ip, created_at
		 FROM client_reports ORDER BY created_at DESC, id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var reports []ClientReport
	for rows.Next() {
		var report ClientReport
		if err := rows.Scan(
			&report.AccountID, &report.DeviceID, &report.Platform, &report.ClientVersion,
			&report.Stage, &report.Message, &report.IP, &report.CreatedAt,
		); err != nil {
			return nil, err
		}
		reports = append(reports, report)
	}

	return reports, rows.Err()
}

// CountAccountPlans 统计账号当前有效的套餐数。
func (s *Store) CountAccountPlans(accountID string) (int, error) {
	var count int
	err := s.db.QueryRow(
		`SELECT COUNT(*) FROM account_plans WHERE account_id = ? AND revoked_at IS NULL`,
		accountID).Scan(&count)

	return count, err
}

// PlanCountsByAccount 一次查出所有账号的有效套餐数。
//
// 账号列表页要对每一行显示套餐数：逐账号调 CountAccountPlans 是 2N 条
// 查询（配合设备数），列表一长就慢。这两个批量版把 N 次往返压成 1 次。
func (s *Store) PlanCountsByAccount() (map[string]int, error) {
	rows, err := s.db.Query(
		`SELECT account_id, COUNT(*) FROM account_plans WHERE revoked_at IS NULL GROUP BY account_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	counts := map[string]int{}
	for rows.Next() {
		var accountID string
		var count int
		if err := rows.Scan(&accountID, &count); err != nil {
			return nil, err
		}
		counts[accountID] = count
	}

	return counts, rows.Err()
}

// ActiveDeviceCountsByAccount 一次查出所有账号的已激活设备数（见 PlanCountsByAccount）。
func (s *Store) ActiveDeviceCountsByAccount() (map[string]int, error) {
	rows, err := s.db.Query(
		`SELECT account_id, COUNT(*) FROM devices WHERE status = 'active' GROUP BY account_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	counts := map[string]int{}
	for rows.Next() {
		var accountID string
		var count int
		if err := rows.Scan(&accountID, &count); err != nil {
			return nil, err
		}
		counts[accountID] = count
	}

	return counts, rows.Err()
}

// findAccountAny 按 account_id 或 email 查找（管理端用，两者都要认）。
func (s *Store) FindAccountAny(identifier string) (*Account, error) {
	value := strings.TrimSpace(identifier)
	if value == "" {
		return nil, ErrNotFound
	}

	if account, err := s.FindAccount(value); err == nil {
		return account, nil
	} else if !errors.Is(err, ErrNotFound) {
		return nil, err
	}

	return s.FindAccountByEmail(value)
}

// parseQuotaLimitValue 把 plans.api_quota_limit 的原始文本解析成次数额度。
//
// 这一列在早期版本里出现过串位（把 api_quota_period 的 "month"/"total"
// 写进了 limit），于是库同一条列里既有整数也有字符串。直接 Scan 到 int64
// 会报 `converting driver.Value type string to a int64`，而报错发生在
// 遍历第一行时 —— 结果是**整个后台套餐页 500**，且看不出跟数据有关。
//
// 解析不出来的脏值按 0（不限次数）处理：额度是加法权限，读错成 0 只会
// 少给一点，不会多给。
func parseQuotaLimitValue(raw sql.NullString) int64 {
	if !raw.Valid {
		return 0
	}

	text := strings.TrimSpace(raw.String)
	if text == "" {
		return 0
	}

	value, err := strconv.ParseInt(text, 10, 64)
	if err != nil || value < 0 {
		return 0
	}

	return value
}
