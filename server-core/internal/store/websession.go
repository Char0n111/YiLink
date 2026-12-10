package store

import (
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"time"

	"github.com/cupzz/cncp-server/internal/cncpcrypto"
)

// WebSession 是浏览器自助页的会话。
//
// 与 Session（客户端设备会话）分开的理由见 schema.sql 里 web_sessions 的注释：
// 信任模型不同 —— Cookie 会被浏览器自动带上，必须配 CSRF 校验；
// 而客户端令牌放在请求头里，天然免疫 CSRF。
type WebSession struct {
	TokenHash  string
	AccountID  string
	CSRFToken  string
	CreatedAt  int64
	ExpiresAt  int64
	LastUsedAt int64
}

// WebSessionTTL 是浏览器会话的有效期。
//
// 比客户端的 30 天短得多：浏览器会话在共用电脑上更常见，
// 而用户重新登录的成本只是输一次密码。
const WebSessionTTL = 7 * 24 * time.Hour

// CreateWebSession 新建一个浏览器会话，返回明文令牌与 CSRF token。
//
// 明文令牌只在这一次返回里出现，库里只存哈希 —— 与客户端会话同一套做法：
// 数据库泄露不等于会话可被冒用。
func (s *Store) CreateWebSession(accountID, ip, userAgent string) (token string, csrf string, err error) {
	rawToken := make([]byte, 32)
	if _, err := rand.Read(rawToken); err != nil {
		return "", "", err
	}
	token = hex.EncodeToString(rawToken)

	// CSRF token 用 base64 而不是 hex：它只回显在 HTML 里，
	// 短一点能让表单小一些，而 32 字节的熵已经远超需要。
	rawCSRF := make([]byte, 32)
	if _, err := rand.Read(rawCSRF); err != nil {
		return "", "", err
	}
	csrf = base64.RawURLEncoding.EncodeToString(rawCSRF)

	now := time.Now().Unix()

	// user_agent 只留前 200 字符：它的唯一用途是让用户在"登录设备"
	// 列表里认出自己，不需要完整值，而完整值可能很长。
	if len(userAgent) > 200 {
		userAgent = userAgent[:200]
	}

	_, err = s.db.Exec(
		`INSERT INTO web_sessions (token_hash, account_id, csrf_token, created_at, expires_at, last_used_at, ip, user_agent)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		hashToken(token), accountID, csrf, now, now+int64(WebSessionTTL.Seconds()), now, ip, userAgent)
	if err != nil {
		return "", "", err
	}

	return token, csrf, nil
}

// FindWebSession 按明文令牌查找会话。过期或不存在都返回 ErrNotFound。
func (s *Store) FindWebSession(token string) (*WebSession, error) {
	if token == "" {
		return nil, ErrNotFound
	}

	var session WebSession
	err := s.db.QueryRow(
		`SELECT token_hash, account_id, csrf_token, created_at, expires_at, last_used_at
		 FROM web_sessions WHERE token_hash = ?`, hashToken(token),
	).Scan(
		&session.TokenHash, &session.AccountID, &session.CSRFToken,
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

// TouchWebSession 更新最近使用时间（用于"登录设备"列表的排序）。
func (s *Store) TouchWebSession(token string) error {
	_, err := s.db.Exec(
		`UPDATE web_sessions SET last_used_at = ? WHERE token_hash = ?`,
		time.Now().Unix(), hashToken(token))

	return err
}

// DeleteWebSession 注销一个浏览器会话。
func (s *Store) DeleteWebSession(token string) error {
	_, err := s.db.Exec(`DELETE FROM web_sessions WHERE token_hash = ?`, hashToken(token))

	return err
}

// DeleteExpiredWebSessions 清理过期会话。
func (s *Store) DeleteExpiredWebSessions(now int64) (int64, error) {
	result, err := s.db.Exec(`DELETE FROM web_sessions WHERE expires_at < ?`, now)
	if err != nil {
		return 0, err
	}

	return result.RowsAffected()
}

// hashToken 与会话、客户端令牌用同一套哈希（SHA-256 hex）。
//
// 复用 cncpcrypto 的实现而不是各写一份：令牌哈希一旦两侧不一致，
// 症状是"登录成功但立刻变成未登录"，而两边代码看起来都对。
func hashToken(token string) string {
	return cncpcrypto.HashSessionToken(token)
}
