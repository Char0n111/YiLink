package store

import (
	"database/sql"
	"errors"
	"fmt"
)

// ===========================================================================
// 邮箱验证码
// ===========================================================================
// 表结构见 schema.sql 里 email_codes 的注释（为什么存哈希、为什么不加外键）。
//
// 这一层只做**存取**，不含任何业务判断（有效期多长、能试几次、多久能重发
// 都是调用方的事）—— 那些是运营参数，会随设置变化；把它们写进 SQL
// 会让"改一个设置"变成"改一次数据库查询"。

// EmailCode 是一行验证码记录。
//
// ⚠️ 没有 Code 字段：明文验证码**从来不落库**，所以也不存在"读出来"。
// 校验只能通过 Store.VerifyEmailCode 走哈希比较。
type EmailCode struct {
	ID      int64
	Email   string
	Purpose string
	// CodeHash 是验证码的哈希（写入时由调用方给，读出时不会被用到 ——
	// 校验走 VerifyEmailCode 的带条件 UPDATE，不在这里比较）。
	CodeHash   string
	Attempts   int
	CreatedAt  int64
	ExpiresAt  int64
	ConsumedAt *int64
	IP         string
}

// EmailCodePurpose 是验证码的用途。
type EmailCodePurpose = string

const (
	// EmailCodeLogin 用于"验证码登录"。
	EmailCodeLogin EmailCodePurpose = "login"
	// EmailCodeReset 用于"找回密码"。
	EmailCodeReset EmailCodePurpose = "reset"
	// EmailCodeRegister 用于"注册时验证邮箱"。
	//
	// ⚠️ 它的发信条件与上两个**相反**：只有邮箱还没有账号时才发。
	// 见 schema.sql 里 purpose 那一列的说明。
	EmailCodeRegister EmailCodePurpose = "register"
	// EmailCodeExtQuery 用于外部 API「查询指定账号」（/api/v1/ext/query）。
	//
	// 它发给**目标账号的邮箱**：调用方拿它证明"我有权看这个账号"。
	// 独立用途而不是复用 login —— 否则两者共用一个重发冷却和每日上限，
	// 开发者调一次查询就把用户"验证码登录"的额度挤掉了。
	EmailCodeExtQuery EmailCodePurpose = "ext_query"
)

// DiscardPendingEmailCodes 作废某个邮箱在某用途下**全部**未使用的验证码。
//
// ===========================================================================
// 为什么发新码时要作废旧码
// ===========================================================================
// 不作废的话，用户先后要了 A、B 两个码，两个都仍然有效：
//
//	· 表面上看没问题（两封都发到了同一个邮箱）
//	· 但"验证码是一次性的"这句话就成了半真半假 ——
//	  用户以为旧的那条已经作废，实际它还能再用
//
// 更实际的一个理由：LatestEmailCode 只取**最新一条未使用**的，
// 所以旧码在新码被用掉之后会"复活"（它又变成最新的未使用行了）。
// 线上实测就是这么冒出来的：同一个码连续成功登录了两次 ——
// 第二次用的其实是更早的那一行，哈希恰好相同。
//
// 发新码 = "之前那些作废"，是用户的直觉，也是唯一说得清的行为。
func (s *Store) DiscardPendingEmailCodes(email string, purpose EmailCodePurpose, now int64) error {
	_, err := s.db.Exec(
		`UPDATE email_codes SET consumed_at = ?
		 WHERE email = ? AND purpose = ? AND consumed_at IS NULL`,
		now, email, purpose,
	)
	if err != nil {
		return fmt.Errorf("store: 作废旧验证码失败：%w", err)
	}

	return nil
}

// InsertEmailCode 写入一条验证码。
//
// codeHash 由调用方算好（见 cncp.hashEmailCode）—— 哈希规则属于业务规则，
// store 不应该知道它，否则以后想换算法要动两层。
func (s *Store) InsertEmailCode(code EmailCode) (int64, error) {
	result, err := s.db.Exec(
		`INSERT INTO email_codes (email, purpose, code_hash, attempts, created_at, expires_at, ip)
		 VALUES (?, ?, ?, 0, ?, ?, ?)`,
		code.Email, code.Purpose, code.CodeHash, code.CreatedAt, code.ExpiresAt, code.IP,
	)
	if err != nil {
		return 0, fmt.Errorf("store: 写入验证码失败：%w", err)
	}

	return result.LastInsertId()
}

// LatestEmailCode 取某个邮箱在某用途下**最近一条未被使用**的验证码。
//
// 不过滤过期：调用方需要区分"没发过"和"发过但过期了"，
// 前者的文案是"请先获取验证码"，后者是"验证码已过期"。
// 把它们合并成一句"验证码不正确"会让用户不知道自己该做什么。
func (s *Store) LatestEmailCode(email string, purpose EmailCodePurpose) (*EmailCode, error) {
	row := s.db.QueryRow(
		`SELECT id, email, purpose, attempts, created_at, expires_at, consumed_at, ip
		 FROM email_codes
		 WHERE email = ? AND purpose = ? AND consumed_at IS NULL
		 ORDER BY created_at DESC, id DESC
		 LIMIT 1`,
		email, purpose,
	)

	var code EmailCode
	var consumed sql.NullInt64

	err := row.Scan(
		&code.ID, &code.Email, &code.Purpose, &code.Attempts,
		&code.CreatedAt, &code.ExpiresAt, &consumed, &code.IP,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("store: 读取验证码失败：%w", err)
	}

	if consumed.Valid {
		code.ConsumedAt = &consumed.Int64
	}

	return &code, nil
}

// VerifyEmailCode 把候选取值与本行比对，成功则**一次性消费掉**。
//
// ===========================================================================
// 为什么"比较 + 消费"必须是同一个原子操作
// ===========================================================================
// 分成两步（先比较、再标记已用）会出现一个竞态：
// 同一个验证码被两个并发请求同时校验，两边都读出"未使用且匹配"，
// 于是同一个码被用两次。验证码是一次性凭据，这个窗口必须关掉。
//
// 做法是发一条**带条件的 UPDATE**（consumed_at IS NULL），再看影响行数：
// 只有真正把 consumed_at 从 NULL 改成时间的那个请求才算成功。
// SQLite 的单写者模型保证了这一步是原子的。
//
// 失败时只 +1 尝试次数，不消费 —— 用户打错一位还能再试。
func (s *Store) VerifyEmailCode(id int64, codeHash string, now int64) (bool, error) {
	result, err := s.db.Exec(
		`UPDATE email_codes
		 SET consumed_at = ?
		 WHERE id = ? AND code_hash = ? AND consumed_at IS NULL AND expires_at >= ?`,
		now, id, codeHash, now,
	)
	if err != nil {
		return false, fmt.Errorf("store: 校验验证码失败：%w", err)
	}

	affected, err := result.RowsAffected()
	if err != nil {
		return false, err
	}

	if affected > 0 {
		return true, nil
	}

	// 没对上：记一次尝试。失败次数到上限后由调用方丢弃整行。
	if _, err := s.db.Exec(
		`UPDATE email_codes SET attempts = attempts + 1 WHERE id = ? AND consumed_at IS NULL`, id,
	); err != nil {
		// 记不上尝试次数不该让校验变成 500 —— 那会泄露"这一行是存在的"。
		// 调用方按"校验失败"处理即可。
		return false, nil //nolint:nilerr // 见上：失败计数只是防御措施
	}

	return false, nil
}

// DiscardEmailCode 作废一条验证码（尝试次数超限时调用）。
func (s *Store) DiscardEmailCode(id int64, now int64) error {
	_, err := s.db.Exec(
		`UPDATE email_codes SET consumed_at = ? WHERE id = ? AND consumed_at IS NULL`, now, id,
	)

	return err
}

// CountEmailCodesSince 统计某个邮箱在某用途下、某时间之后**发出过**多少条。
//
// 用于"每天最多发几条"和"多少秒内不能重发"。**包括已经被用掉的**
// （用掉也算发过一次），否则用户可以靠"用掉再要"绕过每日上限。
func (s *Store) CountEmailCodesSince(email string, purpose EmailCodePurpose, since int64) (int, error) {
	var count int
	err := s.db.QueryRow(
		`SELECT COUNT(*) FROM email_codes
		 WHERE email = ? AND purpose = ? AND created_at >= ?`,
		email, purpose, since,
	).Scan(&count)

	return count, err
}

// LatestEmailCodeAt 返回某个邮箱在某用途下**最后一次发码的时间**（0 = 没发过）。
//
// 与 CountEmailCodesSince 分开：重发间隔要的是"上一次是什么时候"，
// 而不是"窗口内有几条" —— 用计数实现的话，窗口边界会把间隔算错。
func (s *Store) LatestEmailCodeAt(email string, purpose EmailCodePurpose) (int64, error) {
	var at sql.NullInt64

	err := s.db.QueryRow(
		`SELECT MAX(created_at) FROM email_codes WHERE email = ? AND purpose = ?`,
		email, purpose,
	).Scan(&at)
	if err != nil {
		return 0, fmt.Errorf("store: 读取验证码时间失败：%w", err)
	}

	if !at.Valid {
		return 0, nil
	}

	return at.Int64, nil
}

// DeleteExpiredEmailCodes 清理过期记录。
//
// 保留一小段"过期之后"的时间窗（由调用方通过 before 控制），
// 因为限速要靠这些行来判断"刚刚发过"—— 立刻删掉的话，
// 过期瞬间的重发间隔就失效了。
func (s *Store) DeleteExpiredEmailCodes(before int64) (int64, error) {
	result, err := s.db.Exec(`DELETE FROM email_codes WHERE expires_at < ?`, before)
	if err != nil {
		return 0, err
	}

	return result.RowsAffected()
}

// RevokeSessionsForAccount 注销某个账号的全部客户端会话。
//
// 找回密码之后调用：改密码的常见动机之一是"账号可能被别人用着"，
// 而只改密码不踢会话的话，对方手里的令牌**继续有效**，
// 改密码这件事对他完全没有影响。
func (s *Store) RevokeSessionsForAccount(accountID string) (int64, error) {
	result, err := s.db.Exec(`DELETE FROM client_sessions WHERE account_id = ?`, accountID)
	if err != nil {
		return 0, fmt.Errorf("store: 注销账号会话失败：%w", err)
	}

	return result.RowsAffected()
}

// UpdateAccountPassword 已存在（见 admin_queries.go），这里不再重复定义。
