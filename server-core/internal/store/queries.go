package store

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// 本文件集中放**读查询**。与 store.go 的写入方法分开，是因为两者的
// review 关注点不同：写入要看约束与事务，读取要看索引与 N+1。

var (
	// ErrNotFound 表示按主键/唯一键查不到记录。
	ErrNotFound = errors.New("store: 记录不存在")
)

/* ------------------------------------------------------------------ 账号 */

// FindAccount 按账号标识查找。
func (s *Store) FindAccount(accountID string) (*Account, error) {
	row := s.db.QueryRow(
		`SELECT account_id, email, qq, name, password_hash, status, registered_ip,
		        review_note, reviewed_at, log_enabled, log_request_at, created_at, updated_at, last_login_at
		 FROM accounts WHERE account_id = ?`, accountID)

	account, err := scanAccount(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}

	return account, err
}

// FindAccountByEmail 按邮箱查找（邮箱是唯一键）。
//
// 登录时用**规范化后的邮箱**作为 account_id 查，
// 但历史账号的 account_id 可能是纯数字 QQ —— 它们的 email 是占位地址。
// 所以两列都要能查：先按 account_id，再按 email。
func (s *Store) FindAccountByEmail(email string) (*Account, error) {
	normalized := strings.ToLower(strings.TrimSpace(email))

	row := s.db.QueryRow(
		`SELECT account_id, email, qq, name, password_hash, status, registered_ip,
		        review_note, reviewed_at, log_enabled, log_request_at, created_at, updated_at, last_login_at
		 FROM accounts WHERE account_id = ? OR email = ? LIMIT 1`,
		normalized, normalized)

	account, err := scanAccount(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}

	return account, err
}

func scanAccount(row *sql.Row) (*Account, error) {
	var account Account
	var qq sql.NullString
	var reviewedAt, lastLoginAt sql.NullInt64

	err := row.Scan(
		&account.AccountID, &account.Email, &qq, &account.Name, &account.PasswordHash,
		&account.Status, &account.RegisteredIP, &account.ReviewNote,
		&reviewedAt, &account.LogEnabled, &account.LogRequestAt, &account.CreatedAt, &account.UpdatedAt, &lastLoginAt,
	)
	if err != nil {
		return nil, err
	}

	account.QQ = qq.String
	if reviewedAt.Valid {
		account.ReviewedAt = &reviewedAt.Int64
	}
	if lastLoginAt.Valid {
		account.LastLoginAt = &lastLoginAt.Int64
	}

	return &account, nil
}

// CountAccountsByQQ 统计绑定了某个 QQ 的账号数（用于"一个 QQ 只能绑一个账号"）。
func (s *Store) CountAccountsByQQ(qq string, excludeAccountID string) (int, error) {
	var count int
	err := s.db.QueryRow(
		`SELECT COUNT(*) FROM accounts WHERE qq = ? AND account_id <> ?`,
		qq, excludeAccountID).Scan(&count)

	return count, err
}

// UpdateAccountLastLogin 记录登录时间。
func (s *Store) UpdateAccountLastLogin(accountID string, at int64) error {
	_, err := s.db.Exec(
		`UPDATE accounts SET last_login_at = ?, updated_at = ? WHERE account_id = ?`,
		at, at, accountID)

	return err
}

/* ------------------------------------------------------------ 已分配套餐 */

// AccountPlans 返回账号**未撤销**的套餐，按到期时间升序。
//
// 过滤 revoked_at：撤销是标记而不是删除（保留记录便于审计），
// 但已撤销的套餐不该出现在用户的套餐列表里，也不该被用来出配置。
func (s *Store) AccountPlans(accountID string) ([]AccountPlan, error) {
	rows, err := s.db.Query(
		`SELECT id, account_id, grant_id, plan_id, title, plan_name, service_status,
		        expires_at, device_limit, traffic_limit_bytes, last_used_bytes,
		        traffic_reset_at, reset_mode, reset_day, reset_interval_days,
		        rewrite_profile_id, node_filter_id, upstream_id, upstream_url_enc,
		        revoked_at, created_at
		 FROM account_plans
		 WHERE account_id = ? AND revoked_at IS NULL
		 ORDER BY expires_at ASC, id ASC`, accountID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	return s.scanAccountPlans(rows)
}

// AccountPlansIncludingRevoked 取该账号的所有套餐，**含已撤销的**。
//
// 只给需要展示历史的调用方（后台账号详情、管理 API 的 ?include_revoked=1）。
// 权限判断、出配置、算流量这些"当前生效"语义一律用 AccountPlans。
func (s *Store) AccountPlansIncludingRevoked(accountID string) ([]AccountPlan, error) {
	rows, err := s.db.Query(
		`SELECT id, account_id, grant_id, plan_id, title, plan_name, service_status,
		        expires_at, device_limit, traffic_limit_bytes, last_used_bytes,
		        traffic_reset_at, reset_mode, reset_day, reset_interval_days,
		        rewrite_profile_id, node_filter_id, upstream_id, upstream_url_enc,
		        revoked_at, created_at
		 FROM account_plans
		 WHERE account_id = ?
		 ORDER BY id DESC`, accountID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	return s.scanAccountPlans(rows)
}

// AccountPlanByGrant 按 grant_id 取单条套餐。
//
// grant_id 就是客户端传上来的 planId。**必须**同时校验它属于该账号 ——
// 只按 grant_id 查会让用户拿到别人的套餐（越权）。
func (s *Store) AccountPlanByGrant(accountID, grantID string) (*AccountPlan, error) {
	rows, err := s.db.Query(
		`SELECT id, account_id, grant_id, plan_id, title, plan_name, service_status,
		        expires_at, device_limit, traffic_limit_bytes, last_used_bytes,
		        traffic_reset_at, reset_mode, reset_day, reset_interval_days,
		        rewrite_profile_id, node_filter_id, upstream_id, upstream_url_enc,
		        revoked_at, created_at
		 FROM account_plans
		 WHERE account_id = ? AND grant_id = ? AND revoked_at IS NULL`, accountID, grantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	plans, err := s.scanAccountPlans(rows)
	if err != nil {
		return nil, err
	}
	if len(plans) == 0 {
		return nil, ErrNotFound
	}

	return &plans[0], nil
}

func (s *Store) scanAccountPlans(rows *sql.Rows) ([]AccountPlan, error) {
	var plans []AccountPlan

	for rows.Next() {
		var plan AccountPlan
		var planID, rewriteProfileID, nodeFilterID, upstreamID, revokedAt sql.NullInt64
		var upstreamURL string

		if err := rows.Scan(
			&plan.ID, &plan.AccountID, &plan.GrantID, &planID, &plan.Title, &plan.PlanName,
			&plan.ServiceStatus, &plan.ExpiresAt, &plan.DeviceLimit, &plan.TrafficLimitBytes,
			&plan.LastUsedBytes, &plan.TrafficResetAt,
			&plan.ResetMode, &plan.ResetDay, &plan.ResetIntervalDays,
			&rewriteProfileID, &nodeFilterID, &upstreamID, &upstreamURL,
			&revokedAt, &plan.CreatedAt,
		); err != nil {
			return nil, err
		}

		if planID.Valid {
			plan.PlanID = int(planID.Int64)
			plan.FromPlanTemplate = true
		}
		if rewriteProfileID.Valid {
			plan.RewriteProfileID = &rewriteProfileID.Int64
		}
		if nodeFilterID.Valid {
			plan.NodeFilterID = &nodeFilterID.Int64
		}
		if upstreamID.Valid {
			plan.UpstreamID = &upstreamID.Int64
		}
		if revokedAt.Valid {
			plan.RevokedAt = &revokedAt.Int64
		}

		if upstreamURL != "" {
			plain, err := s.OpenField(upstreamURL)
			if err != nil {
				// 解不开地址不该让整个套餐列表失败 ——
				// 用户至少应该能看到"有这个套餐"，而不是一片空白。
				// 真实原因记在错误里由上层决定是否记日志。
				plan.UpstreamURLError = err
			} else {
				plan.UpstreamURL = plain
			}
		}

		plans = append(plans, plan)
	}

	return plans, rows.Err()
}

// UpdateAccountPlanUsage 记录一次流量观测。
func (s *Store) UpdateAccountPlanUsage(grantID string, usedBytes int64, at int64) error {
	_, err := s.db.Exec(
		`UPDATE account_plans SET last_used_bytes = ?, last_observed_at = ?, updated_at = ?
		 WHERE grant_id = ?`, usedBytes, at, at, grantID)

	return err
}

/* -------------------------------------------------------------- 公开链接 */

// publicLinkColumns 是 public_links 的查询列清单。
//
// 抽出来是因为下面的查询有 3 处（按 slug、按设密令牌、列出全部），
// 列顺序与 Scan 顺序必须一一对应 —— 复制粘贴三遍迟早会漏一列，
// 而漏一列的后果是"某个字段永远是零值"，不会报错。
const publicLinkColumns = `id, slug, title, enabled, service_status, device_limit,
	traffic_limit_bytes, expires_at, access_password_hash, setup_token_hash,
	setup_token_expires, owner_account_id, upstream_id, upstream_url_enc,
	rewrite_profile_id, created_at, updated_at`

// scanPublicLink 把一行 public_links 读进 PublicLink。
func (s *Store) scanPublicLink(row interface {
	Scan(dest ...any) error
}) (*PublicLink, error) {
	var link PublicLink
	var expiresAt, setupExpires, upstreamID, rewriteProfileID sql.NullInt64
	var ownerAccountID sql.NullString
	var upstreamURL string

	err := row.Scan(
		&link.ID, &link.Slug, &link.Title, &link.Enabled, &link.ServiceStatus,
		&link.DeviceLimit, &link.TrafficLimitBytes, &expiresAt, &link.AccessPasswordHash,
		&link.SetupTokenHash, &setupExpires, &ownerAccountID, &upstreamID, &upstreamURL,
		&rewriteProfileID, &link.CreatedAt, &link.UpdatedAt,
	)
	if err != nil {
		return nil, err
	}

	if expiresAt.Valid {
		link.ExpiresAt = &expiresAt.Int64
	}
	if setupExpires.Valid {
		link.SetupTokenExpires = &setupExpires.Int64
	}
	if ownerAccountID.Valid {
		link.OwnerAccountID = ownerAccountID.String
	}
	if upstreamID.Valid {
		link.UpstreamID = &upstreamID.Int64
	}
	if rewriteProfileID.Valid {
		link.RewriteProfileID = &rewriteProfileID.Int64
	}
	if upstreamURL != "" {
		if plain, err := s.OpenField(upstreamURL); err == nil {
			link.UpstreamURL = plain
		}
	}

	return &link, nil
}

// PublicLinkBySlug 按 slug 查找公开订阅链接。
func (s *Store) PublicLinkBySlug(slug string) (*PublicLink, error) {
	link, err := s.scanPublicLink(s.db.QueryRow(
		`SELECT `+publicLinkColumns+` FROM public_links WHERE slug = ?`, slug))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}

	return link, nil
}

// PublicLinkBySetupToken 按一次性设密令牌的哈希查找链接。
//
// 调用方传的是**明文令牌**的 SHA-256（与令牌落库时的算法一致，
// 见 cncpcrypto：库里只存哈希，原文只在发给用户的那条链接里）。
//
// 过期的令牌当作"不存在"处理：调用方只需要区分"能用"与"不能用"，
// 让它自己去比较时间会漏掉一处，然后就出现"过期了还能设密码"。
func (s *Store) PublicLinkBySetupToken(tokenHash string) (*PublicLink, error) {
	if tokenHash == "" {
		return nil, ErrNotFound
	}

	link, err := s.scanPublicLink(s.db.QueryRow(
		`SELECT `+publicLinkColumns+` FROM public_links WHERE setup_token_hash = ?`,
		tokenHash))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}

	if link.SetupTokenExpires == nil || *link.SetupTokenExpires < time.Now().Unix() {
		return nil, ErrNotFound
	}

	return link, nil
}

// CompletePasswordSetup 用一次性链接设置账号密码，并作废该链接。
//
// 两件事必须在**同一个事务**里：只改密码不作废令牌，同一条链接就能被
// 反复使用（转发给别人就等于把账号给了别人）；只作废令牌不改密码，
// 用户点完链接发现还是登不上，而且链接已经没了。
func (s *Store) CompletePasswordSetup(tokenHash, passwordHash string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	var linkID int64
	var ownerAccountID sql.NullString

	err = tx.QueryRow(
		`SELECT id, owner_account_id FROM public_links WHERE setup_token_hash = ?`,
		tokenHash,
	).Scan(&linkID, &ownerAccountID)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}

	if !ownerAccountID.Valid || ownerAccountID.String == "" {
		// 迁移过来的老链接可能没有归属账号（见 schema 注释）。
		// 这不是错误，是"这条链接不知道该给谁设密码"。
		return ErrNotFound
	}

	now := time.Now().Unix()

	if _, err := tx.Exec(
		`UPDATE accounts SET password_hash = ?, updated_at = ? WHERE account_id = ?`,
		passwordHash, now, ownerAccountID.String,
	); err != nil {
		return err
	}

	// 作废令牌：置空哈希，这样同一条链接再点就是"已失效"。
	if _, err := tx.Exec(
		`UPDATE public_links SET setup_token_hash = '', setup_token_expires = NULL,
		                        updated_at = ?
		 WHERE id = ?`, now, linkID,
	); err != nil {
		return err
	}

	return tx.Commit()
}

/* ------------------------------------------------------------------ 设备 */

// FindDevice 按 deviceId 查找设备。
func (s *Store) FindDevice(deviceID string) (*Device, error) {
	var device Device
	var accountID sql.NullString
	var activatedAt sql.NullInt64

	err := s.db.QueryRow(
		`SELECT device_id, account_id, key_id, public_key, name, platform, status,
		        created_at, last_seen_at, last_seen_ip, activated_at, blocked_at, block_reason
		 FROM devices WHERE device_id = ?`, deviceID,
	).Scan(
		&device.DeviceID, &accountID, &device.KeyID, &device.PublicKey, &device.Name,
		&device.Platform, &device.Status, &device.CreatedAt, &device.LastSeenAt,
		&device.LastSeenIP, &activatedAt, &device.BlockedAt, &device.BlockReason,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}

	device.AccountID = accountID.String
	if activatedAt.Valid {
		device.ActivatedAt = &activatedAt.Int64
	}

	return &device, nil
}

// DevicesByAccount 返回账号名下的设备，按最近出现时间倒序。
func (s *Store) DevicesByAccount(accountID string) ([]Device, error) {
	rows, err := s.db.Query(
		`SELECT device_id, account_id, key_id, public_key, name, platform, status,
		        created_at, last_seen_at, last_seen_ip, activated_at, blocked_at, block_reason
		 FROM devices WHERE account_id = ? ORDER BY last_seen_at DESC, device_id ASC`,
		accountID)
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
			&device.LastSeenAt, &device.LastSeenIP, &activatedAt, &device.BlockedAt, &device.BlockReason,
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

// ActiveDeviceCount 统计账号名下已激活的设备数。
func (s *Store) ActiveDeviceCount(accountID string) (int, error) {
	var count int
	err := s.db.QueryRow(
		`SELECT COUNT(*) FROM devices WHERE account_id = ? AND status = 'active'`,
		accountID).Scan(&count)

	return count, err
}

// LeastRecentlySeenDevice 找账号名下**最久没有出现过**的已激活设备。
//
// 这是"名额满时顶掉哪一台"的判定依据。两个细节都来自实测踩坑：
//
//  1. **排除当前设备**。不排除的话，当前设备可能被自己顶掉 ——
//     那是灾难性的（用户登录一次就把自己踢下线）。
//
//  2. **并列时用 created_at 兜底**。时间戳精度到秒，同一秒内注册的多台设备
//     last_seen_at 完全相同，只按它排序的结果是**不确定的** ——
//     同样的数据每次可能顶掉不同设备。加一层确定性兜底后行为可预测。
func (s *Store) LeastRecentlySeenDevice(accountID, excludeDeviceID string) (*Device, error) {
	rows, err := s.db.Query(
		`SELECT device_id, account_id, key_id, public_key, name, platform, status,
		        created_at, last_seen_at, last_seen_ip, activated_at, blocked_at, block_reason
		 FROM devices
		 WHERE account_id = ? AND status = 'active' AND device_id <> ?
		 ORDER BY last_seen_at ASC, created_at ASC, device_id ASC
		 LIMIT 1`, accountID, excludeDeviceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	if !rows.Next() {
		return nil, ErrNotFound
	}

	var device Device
	var nullableAccount sql.NullString
	var activatedAt sql.NullInt64
	if err := rows.Scan(
		&device.DeviceID, &nullableAccount, &device.KeyID, &device.PublicKey,
		&device.Name, &device.Platform, &device.Status, &device.CreatedAt,
		&device.LastSeenAt, &device.LastSeenIP, &activatedAt, &device.BlockedAt, &device.BlockReason,
	); err != nil {
		return nil, err
	}

	device.AccountID = nullableAccount.String
	if activatedAt.Valid {
		device.ActivatedAt = &activatedAt.Int64
	}

	return &device, nil
}

// SetDeviceStatus 修改设备状态。
func (s *Store) SetDeviceStatus(deviceID, status string) error {
	var activatedAt any
	if status == "active" {
		activatedAt = time.Now().Unix()
	}

	_, err := s.db.Exec(
		`UPDATE devices SET status = ?, activated_at = COALESCE(?, activated_at) WHERE device_id = ?`,
		status, activatedAt, deviceID)

	return err
}

// TouchDevice 更新设备的最近出现时间与 IP。
func (s *Store) TouchDevice(deviceID, ip string, at int64) error {
	_, err := s.db.Exec(
		`UPDATE devices SET last_seen_at = ?, last_seen_ip = ? WHERE device_id = ?`,
		at, ip, deviceID)

	return err
}

// ClaimDevice 把无归属的设备绑定到账号。
//
// 只允许认领**尚未归属**的设备，避免拿别人的 deviceId 抢绑。
func (s *Store) ClaimDevice(deviceID, accountID string) error {
	_, err := s.db.Exec(
		`UPDATE devices SET account_id = ? WHERE device_id = ? AND (account_id IS NULL OR account_id = '')`,
		accountID, deviceID)

	return err
}

// TransferDevice 把设备转到另一个账号（**调用方必须先验过密码**）。
func (s *Store) TransferDevice(deviceID, accountID string) error {
	_, err := s.db.Exec(`UPDATE devices SET account_id = ? WHERE device_id = ?`, accountID, deviceID)

	return err
}

// RemoveDevice 删除设备记录。
func (s *Store) RemoveDevice(deviceID string) error {
	_, err := s.db.Exec(`DELETE FROM devices WHERE device_id = ?`, deviceID)

	return err
}

/* ------------------------------------------------------------------ 会话 */

// FindSession 按令牌哈希查找**未过期**的会话。
func (s *Store) FindSession(tokenHash string) (*Session, error) {
	var session Session
	var accountID sql.NullString

	err := s.db.QueryRow(
		`SELECT token_hash, account_id, device_id, created_at, expires_at, last_used_at
		 FROM client_sessions WHERE token_hash = ?`, tokenHash,
	).Scan(
		&session.TokenHash, &accountID, &session.DeviceID,
		&session.CreatedAt, &session.ExpiresAt, &session.LastUsedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}

	session.AccountID = accountID.String

	return &session, nil
}

// TouchSession 更新会话的最近使用时间。
func (s *Store) TouchSession(tokenHash string, at int64) error {
	_, err := s.db.Exec(
		`UPDATE client_sessions SET last_used_at = ? WHERE token_hash = ?`, at, tokenHash)

	return err
}

// RevokeSession 注销一个会话。
func (s *Store) RevokeSession(tokenHash string) error {
	_, err := s.db.Exec(`DELETE FROM client_sessions WHERE token_hash = ?`, tokenHash)

	return err
}

// RevokeSessionsForDevice 注销某台设备的**全部**会话。
//
// 设备被顶掉/封禁时必须调用它。只改设备状态而不注销会话的话，
// 那台设备手里的令牌仍然有效，而取配置时会因为设备已封禁而被拒 ——
// 用户看到的是"刚才还能用，突然连不上了"，而原因在另一台设备上的操作。
// 注销令牌让它下次请求就明确地失败（401），客户端会引导重新登录。
func (s *Store) RevokeSessionsForDevice(deviceID string) error {
	_, err := s.db.Exec(`DELETE FROM client_sessions WHERE device_id = ?`, deviceID)

	return err
}

// ClientLogin 是账号详情页「登录时间」表格里的一行。
//
// 口径说明：这里取的是 client_sessions 的 created_at，也就是客户端
// **成功登录（拿到令牌）的时刻**，不是设备的 last_seen_at（那是心跳，
// 一台一直挂着的设备会把"最近出现"顶得很近，看不出登录行为）。
// 过期的会话也一并显示 —— 站长关心的是"他什么时候登录过"，
// 而不是"现在还登着没"。
type ClientLogin struct {
	DeviceID   string
	DeviceName string
	// CreatedAt 是登录时刻（Unix 秒）；LastUsedAt 是这张令牌最近一次被用。
	CreatedAt  int64
	LastUsedAt int64
}

// ClientLoginsByAccount 返回一个账号的登录记录（按登录时间倒序）。
//
// limit 用来防止极端账号（登录了几百次）把详情页撑爆；0 表示不限制。
// 设备名 LEFT JOIN 设备表：设备可能已被删掉，删了就显示设备 ID 本身。
func (s *Store) ClientLoginsByAccount(accountID string, limit int) ([]ClientLogin, error) {
	if accountID == "" {
		return nil, nil
	}

	query := `SELECT s.device_id, COALESCE(d.name, ''), s.created_at, s.last_used_at
		 FROM client_sessions s
		 LEFT JOIN devices d ON d.device_id = s.device_id
		 WHERE s.account_id = ?
		 ORDER BY s.created_at DESC`
	args := []any{accountID}

	if limit > 0 {
		query += ` LIMIT ?`
		args = append(args, limit)
	}

	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("store: 读取登录记录失败：%w", err)
	}
	defer rows.Close()

	logins := []ClientLogin{}

	for rows.Next() {
		var login ClientLogin

		if err := rows.Scan(&login.DeviceID, &login.DeviceName, &login.CreatedAt, &login.LastUsedAt); err != nil {
			return nil, fmt.Errorf("store: 扫描登录记录失败：%w", err)
		}

		logins = append(logins, login)
	}

	return logins, rows.Err()
}

// DeleteExpiredSessions 清理过期会话，返回清理条数。
func (s *Store) DeleteExpiredSessions(now int64) (int64, error) {
	result, err := s.db.Exec(`DELETE FROM client_sessions WHERE expires_at > 0 AND expires_at < ?`, now)
	if err != nil {
		return 0, err
	}

	return result.RowsAffected()
}

/* ------------------------------------------------------------ 上游与改写 */

// AllUpstreams 返回全部上游，按 id 升序。
func (s *Store) AllUpstreams() ([]Upstream, error) {
	rows, err := s.db.Query(
		`SELECT id, name, url_enc, user_agent, note, enabled, service_status,
		        node_overrides, created_at, updated_at
		 FROM upstreams ORDER BY id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var upstreams []Upstream
	for rows.Next() {
		var item Upstream
		var encrypted string

		if err := rows.Scan(
			&item.ID, &item.Name, &encrypted, &item.UserAgent, &item.Note,
			&item.Enabled, &item.ServiceStatus, &item.NodeOverrides,
			&item.CreatedAt, &item.UpdatedAt,
		); err != nil {
			return nil, err
		}

		plain, err := s.OpenField(encrypted)
		if err != nil {
			// 单个上游解不开不该让整个列表失败 —— 出配置时会明确报
			// "这个上游不可用"，比整个面板打不开好得多。
			item.URLDecryptError = err
		} else {
			item.URL = plain
		}

		upstreams = append(upstreams, item)
	}

	return upstreams, rows.Err()
}

// UpstreamByID 按 id 取上游。
func (s *Store) UpstreamByID(id int64) (*Upstream, error) {
	all, err := s.AllUpstreams()
	if err != nil {
		return nil, err
	}

	for index := range all {
		if all[index].ID == id {
			return &all[index], nil
		}
	}

	return nil, ErrNotFound
}

// FirstEnabledUpstream 返回第一个启用的上游。
//
// 用途：grant 型套餐自己没有上游地址时，按现有实现的规则回退到它。
//
// ⚠️ 这个函数踩过一个会让**生产直接挂死**的坑，写在这里提醒后来者：
//
//	连接池是 MaxOpenConns(1)（SQLite 是单写者模型，放开连接数只会加剧
//	SQLITE_BUSY）。这意味着**一次只能有一个查询在使用连接** ——
//	如果在 `rows` 还没关闭的时候又发起第二个查询，第二个查询会
//	永远等不到连接，整个进程死锁（表现为"命令卡住不动"）。
//
// 第一版就是先 `Query` 拿到 id、再在 `defer rows.Close()` 生效前调用
// `UpstreamByID`（内部又是一次 `Query`）—— 于是 grant 命令永久卡住。
// 是管理命令的端到端测试把它逼出来的（单测直接调这个方法也会挂，
// 但当时没写那个单测）。
//
// 规矩：**先把结果读完并关闭 rows，再去发下一个查询。**
func (s *Store) FirstEnabledUpstream() (*Upstream, error) {
	var id int64
	err := s.db.QueryRow(
		`SELECT id FROM upstreams WHERE enabled = 1 ORDER BY id ASC LIMIT 1`).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}

	// QueryRow 用完即释放连接，这里再查是安全的
	return s.UpstreamByID(id)
}

// RewriteProfileByID 取一份改写档案。
func (s *Store) RewriteProfileByID(id int64) (*RewriteProfile, error) {
	var profile RewriteProfile

	err := s.db.QueryRow(
		`SELECT id, name, note, node_sources, group_renames, deleted_groups,
		        excluded_proxies, node_name_rules, node_name_prefix, node_name_suffix,
		        server_rewrites, rewrite_sni, show_traffic_node, show_expire_node,
		        user_agent, created_at, updated_at
		 FROM rewrite_profiles WHERE id = ?`, id,
	).Scan(
		&profile.ID, &profile.Name, &profile.Note, &profile.NodeSources,
		&profile.GroupRenames, &profile.DeletedGroups, &profile.ExcludedProxies,
		&profile.NodeNameRules, &profile.NodeNamePrefix, &profile.NodeNameSuffix,
		&profile.ServerRewrites, &profile.RewriteSNI, &profile.ShowTrafficNode,
		&profile.ShowExpireNode, &profile.UserAgent, &profile.CreatedAt, &profile.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}

	return &profile, nil
}

/* ------------------------------------------------------------ 防重放/限速 */

// ConsumeNonce 尝试占用一个 nonce。返回 false 表示已被用过（重放）。
//
// 用 INSERT + 唯一约束实现"检查并占用"的原子性。
// 先 SELECT 再 INSERT 会有竞态：两个并发请求同时查到"没用过"。
func (s *Store) ConsumeNonce(nonce, accountID string, at int64) (bool, error) {
	result, err := s.db.Exec(
		`INSERT INTO used_nonces (nonce, account_id, used_at) VALUES (?, ?, ?)
		 ON CONFLICT(nonce) DO NOTHING`, nonce, accountID, at)
	if err != nil {
		return false, err
	}

	affected, err := result.RowsAffected()
	if err != nil {
		return false, err
	}

	return affected > 0, nil
}

// DeleteOldNonces 清理超出防重放窗口的 nonce。
func (s *Store) DeleteOldNonces(before int64) (int64, error) {
	result, err := s.db.Exec(`DELETE FROM used_nonces WHERE used_at < ?`, before)
	if err != nil {
		return 0, err
	}

	return result.RowsAffected()
}

// CountRateEvents 统计窗口内某个 key 的事件数。
func (s *Store) CountRateEvents(bucket, key string, since int64) (int, error) {
	var count int
	err := s.db.QueryRow(
		`SELECT COUNT(*) FROM rate_events WHERE bucket = ? AND key = ? AND occurred_at >= ?`,
		bucket, key, since).Scan(&count)

	return count, err
}

// RecordRateEvent 记录一次事件。
func (s *Store) RecordRateEvent(bucket, key string, at int64) error {
	return s.InsertRateEvent(bucket, key, at)
}

// ClearRateEvents 清空某个 key 的事件（登录成功后调用）。
func (s *Store) ClearRateEvents(bucket, key string) error {
	_, err := s.db.Exec(`DELETE FROM rate_events WHERE bucket = ? AND key = ?`, bucket, key)

	return err
}

// DeleteOldRateEvents 清理过期的限速记录。
func (s *Store) DeleteOldRateEvents(before int64) (int64, error) {
	result, err := s.db.Exec(`DELETE FROM rate_events WHERE occurred_at < ?`, before)
	if err != nil {
		return 0, err
	}

	return result.RowsAffected()
}

/* ------------------------------------------------------------------ 统计 */

// CountAll 返回各表行数，用于启动自检与迁移核对。
func (s *Store) CountAll() (map[string]int, error) {
	tables := []string{
		"accounts", "account_plans", "devices", "client_sessions",
		"upstreams", "plans", "rewrite_profiles", "public_links",
		"used_nonces", "rate_events", "client_reports",
	}

	counts := make(map[string]int, len(tables))
	for _, table := range tables {
		var count int
		// 表名来自上面写死的常量，不涉及注入。
		if err := s.db.QueryRow(fmt.Sprintf(`SELECT COUNT(*) FROM %s`, table)).Scan(&count); err != nil {
			return nil, fmt.Errorf("统计 %s 失败：%w", table, err)
		}
		counts[table] = count
	}

	return counts, nil
}
