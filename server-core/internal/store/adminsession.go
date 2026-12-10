package store

import (
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"time"
)

// AdminSession 是后台会话。
//
// 类型上就与 WebSession 分开：管理员的凭据一旦被当成普通用户的凭据处理，
// 就是一个越权漏洞。分开之后，编译器会替我们挡住"把两者互传"的写法。
type AdminSession struct {
	TokenHash  string
	AdminID    int64
	CSRFToken  string
	CreatedAt  int64
	ExpiresAt  int64
	LastUsedAt int64
}

// AdminSessionTTL 是后台会话的有效期。
//
// 比用户会话短得多（8 小时 ≈ 一个工作日）：后台能改所有人的套餐、
// 封禁设备、看到全部账号 —— 它在共用电脑或未锁屏的机器上留着的风险
// 远大于"重新登录一次"的成本。
const AdminSessionTTL = 8 * time.Hour

// CreateAdminSession 新建后台会话，返回明文令牌与 CSRF token。
func (s *Store) CreateAdminSession(adminID int64, ip, userAgent string) (token string, csrf string, err error) {
	rawToken := make([]byte, 32)
	if _, err := rand.Read(rawToken); err != nil {
		return "", "", err
	}
	token = hex.EncodeToString(rawToken)

	rawCSRF := make([]byte, 32)
	if _, err := rand.Read(rawCSRF); err != nil {
		return "", "", err
	}
	csrf = base64.RawURLEncoding.EncodeToString(rawCSRF)

	if len(userAgent) > 200 {
		userAgent = userAgent[:200]
	}

	now := time.Now().Unix()

	_, err = s.db.Exec(
		`INSERT INTO admin_sessions (token_hash, admin_id, csrf_token, created_at, expires_at, last_used_at, ip, user_agent)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		hashToken(token), adminID, csrf, now, now+int64(AdminSessionTTL.Seconds()), now, ip, userAgent)
	if err != nil {
		return "", "", err
	}

	return token, csrf, nil
}

// FindAdminSession 按明文令牌查找后台会话。
func (s *Store) FindAdminSession(token string) (*AdminSession, error) {
	if token == "" {
		return nil, ErrNotFound
	}

	var session AdminSession
	err := s.db.QueryRow(
		`SELECT token_hash, admin_id, csrf_token, created_at, expires_at, last_used_at
		 FROM admin_sessions WHERE token_hash = ?`, hashToken(token),
	).Scan(
		&session.TokenHash, &session.AdminID, &session.CSRFToken,
		&session.CreatedAt, &session.ExpiresAt, &session.LastUsedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}

	if session.ExpiresAt > 0 && session.ExpiresAt < time.Now().Unix() {
		return nil, ErrNotFound
	}

	return &session, nil
}

// DeleteAdminSession 注销一个后台会话。
func (s *Store) DeleteAdminSession(token string) error {
	_, err := s.db.Exec(`DELETE FROM admin_sessions WHERE token_hash = ?`, hashToken(token))

	return err
}

// DeleteAdminSessionsForAdmin 注销某个管理员的全部会话（改密码后调用）。
func (s *Store) DeleteAdminSessionsForAdmin(adminID int64) error {
	_, err := s.db.Exec(`DELETE FROM admin_sessions WHERE admin_id = ?`, adminID)

	return err
}

// DeleteExpiredAdminSessions 清理过期会话。
func (s *Store) DeleteExpiredAdminSessions(now int64) (int64, error) {
	result, err := s.db.Exec(`DELETE FROM admin_sessions WHERE expires_at < ?`, now)
	if err != nil {
		return 0, err
	}

	return result.RowsAffected()
}

// UpdateAdminPassword 修改管理员口令。
func (s *Store) UpdateAdminPassword(adminID int64, passwordHash string) error {
	result, err := s.db.Exec(
		`UPDATE admins SET password_hash = ?, needs_rehash = 0 WHERE id = ?`,
		passwordHash, adminID)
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

// RecordAdminLogin 记录管理员登录时间与来源 IP。
func (s *Store) RecordAdminLogin(adminID int64, ip string) error {
	_, err := s.db.Exec(
		`UPDATE admins SET last_login_at = ?, last_login_ip = ? WHERE id = ?`,
		time.Now().Unix(), ip, adminID)

	return err
}

/* ------------------------------------------------------------------ 审计 */

// AuditEntry 是一条审计记录。
type AuditEntry struct {
	Actor  string
	Action string
	Target string
	Detail string
	IP     string
}

// WriteAudit 写一条审计记录。
//
// 从第二阶段（有后台界面）开始，**改状态的操作不再只有 CLI 一条路**。
// 出问题时必须能回答"是谁、什么时候、把哪台设备怎么了"——
// 没有审计日志，用户说"我的设备被删了"时只能靠猜。
func (s *Store) WriteAudit(entry AuditEntry) error {
	_, err := s.db.Exec(
		`INSERT INTO audit_log (actor, action, target, detail, ip, created_at)
		 VALUES (?, ?, ?, ?, ?, ?)`,
		entry.Actor, entry.Action, entry.Target, entry.Detail, entry.IP, time.Now().Unix())

	return err
}

// RecentAudit 返回最近的审计记录。
func (s *Store) RecentAudit(limit int) ([]AuditEntry, []int64, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}

	rows, err := s.db.Query(
		`SELECT actor, action, target, detail, ip, created_at
		 FROM audit_log ORDER BY created_at DESC, id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()

	var entries []AuditEntry
	var times []int64

	for rows.Next() {
		var entry AuditEntry
		var at int64
		if err := rows.Scan(&entry.Actor, &entry.Action, &entry.Target, &entry.Detail, &entry.IP, &at); err != nil {
			return nil, nil, err
		}
		entries = append(entries, entry)
		times = append(times, at)
	}

	return entries, times, rows.Err()
}

// AdminByID 按 id 查找管理员。
func (s *Store) AdminByID(id int64) (*Admin, error) {
	var admin Admin
	var lastLogin sql.NullInt64

	err := s.db.QueryRow(
		`SELECT id, username, password_hash, needs_rehash, created_at, last_login_at, last_login_ip
		 FROM admins WHERE id = ?`, id,
	).Scan(&admin.ID, &admin.Username, &admin.PasswordHash, &admin.NeedsRehash,
		&admin.CreatedAt, &lastLogin, &admin.LastLoginIP)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}

	if lastLogin.Valid {
		admin.LastLoginAt = &lastLogin.Int64
	}

	return &admin, nil
}
