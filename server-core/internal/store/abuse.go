package store

import (
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// ===========================================================================
// 风控：异常流量与刷号的存取层
// ===========================================================================
// 这里的每个方法都只做"读写事实"，判断规则**不在这里**（在 internal/cncp
// 的 abuse.go 里）。分开的理由：规则会随着运营调整（阈值、封多久、什么措辞），
// 而"最近一小时用了多少字节"这种事实不会变。混在一起的话，调一次阈值
// 就得重新读一遍 SQL。

// TrafficWindowSample 是一次"窗口内用量"查询的结果。
type TrafficWindowSample struct {
	Bytes int64
	Count int64
}

// AddTrafficSample 记下一拍增量，并顺手清理过期样本。
//
// ⚠️ 只记**大于 0** 的样本：客户端每 60 秒上报一次累计值，没在下载的用户
// 每一拍都是 0 —— 那些行对"最近一小时用了多少"毫无贡献，却会把表撑大
// （一台设备一天就能产生 1400 多行 0）。
func (s *Store) AddTrafficSample(accountID, deviceID string, at int64, bytes int64, keepSeconds int64) error {
	if accountID == "" || bytes <= 0 {
		return nil
	}

	if _, err := s.db.Exec(
		`INSERT INTO traffic_samples (account_id, device_id, at, bytes) VALUES (?, ?, ?, ?)`,
		accountID, deviceID, at, bytes,
	); err != nil {
		return fmt.Errorf("store: 写入流量样本失败：%w", err)
	}

	// 清理放在写入之后：先写后删，最坏是这一次没删掉（下次一定删得掉），
	// 反过来则可能把刚写进去的这条删掉（时钟边界）。
	if keepSeconds > 0 {
		if _, err := s.db.Exec(
			`DELETE FROM traffic_samples WHERE at < ?`, at-keepSeconds,
		); err != nil {
			// 清理失败不影响判定，只是表在变大
			return nil
		}
	}

	return nil
}

// TrafficInWindow 返回某个账号在 [since, now] 内的用量字节数与样本条数。
func (s *Store) TrafficInWindow(accountID string, since int64) (TrafficWindowSample, error) {
	var sample TrafficWindowSample

	err := s.db.QueryRow(
		`SELECT COALESCE(SUM(bytes), 0), COUNT(*) FROM traffic_samples
		 WHERE account_id = ? AND at >= ?`,
		accountID, since,
	).Scan(&sample.Bytes, &sample.Count)
	if err != nil {
		return TrafficWindowSample{}, fmt.Errorf("store: 统计窗口用量失败：%w", err)
	}

	return sample, nil
}

// PruneTrafficSamples 删除早于 keepSeconds 的样本。
//
// 单独暴露一个入口是为了让"启动时清一次"成为可能：服务重启前留下的样本
// 可能已经很旧了，而清理只挂在写入路径上的话，安静的服务会一直留着它们。
func (s *Store) PruneTrafficSamples(now int64, keepSeconds int64) error {
	if keepSeconds <= 0 {
		return nil
	}

	if _, err := s.db.Exec(`DELETE FROM traffic_samples WHERE at < ?`, now-keepSeconds); err != nil {
		return fmt.Errorf("store: 清理流量样本失败：%w", err)
	}

	return nil
}

// BindDeviceAccount 记下"这台设备绑过这个账号"。
//
// 幂等：同一对 (device_id, account_id) 只留第一次的时间。重复绑定
// （用户每天登录一次）不该被算成多条记录 —— 否则"绑过几个账号"这个
// 数字会被自己的重复登录撑大，然后误封。
func (s *Store) BindDeviceAccount(deviceID, accountID string, at int64) error {
	if deviceID == "" || accountID == "" {
		return nil
	}

	if _, err := s.db.Exec(
		`INSERT OR IGNORE INTO device_account_bindings (device_id, account_id, first_seen_at)
		 VALUES (?, ?, ?)`,
		deviceID, accountID, at,
	); err != nil {
		return fmt.Errorf("store: 记录设备-账号绑定失败：%w", err)
	}

	return nil
}

// AccountsBoundToDevice 返回这台设备历史上绑过的账号数。
func (s *Store) AccountsBoundToDevice(deviceID string) (int, error) {
	if deviceID == "" {
		return 0, nil
	}

	var count int
	if err := s.db.QueryRow(
		`SELECT COUNT(*) FROM device_account_bindings WHERE device_id = ?`, deviceID,
	).Scan(&count); err != nil {
		return 0, fmt.Errorf("store: 统计设备绑定账号数失败：%w", err)
	}

	return count, nil
}

// AccountsRegisteredFromIP 返回某个 IP 在 since 之后注册的账号数。
//
// 用 accounts.registered_ip：它是注册那一刻记下来的，事后不会被登录 IP 覆盖
// （如果拿"最后登录 IP"来数，同一栋楼共用出口 IP 的老用户会互相把对方拖下水）。
func (s *Store) AccountsRegisteredFromIP(ip string, since int64) (int, error) {
	if ip == "" {
		return 0, nil
	}

	var count int
	if err := s.db.QueryRow(
		`SELECT COUNT(*) FROM accounts WHERE registered_ip = ? AND created_at >= ?`,
		ip, since,
	).Scan(&count); err != nil {
		return 0, fmt.Errorf("store: 统计同 IP 注册数失败：%w", err)
	}

	return count, nil
}

// BanAccount 把账号临时封禁到 until，并记下原因。
//
// 不改 status 的取值（仍是 disabled）：见 schema.sql 里那段说明 ——
// 临时封禁与手动禁用的执行效果一样，区别只是"会不会自己好"。
func (s *Store) BanAccount(accountID string, until int64, reason string) error {
	if accountID == "" {
		return nil
	}

	if _, err := s.db.Exec(
		`UPDATE accounts SET status = 'disabled', ban_until = ?, ban_reason = ?, updated_at = ?
		 WHERE account_id = ?`,
		until, reason, time.Now().Unix(), accountID,
	); err != nil {
		return fmt.Errorf("store: 封禁账号失败：%w", err)
	}

	return nil
}

// ClearAccountBan 解除临时封禁（把状态恢复成 active）。
//
// 只在"确实是临时封禁"时调用：手动禁用的账号（ban_until = 0）不该被
// 自动解封流程顺手放行 —— 那是一个安全漏洞（站长禁掉的人过一天自己回来了）。
func (s *Store) ClearAccountBan(accountID string) error {
	if accountID == "" {
		return nil
	}

	if _, err := s.db.Exec(
		`UPDATE accounts SET status = 'active', ban_until = 0, ban_reason = '', updated_at = ?
		 WHERE account_id = ? AND ban_until > 0`,
		time.Now().Unix(), accountID,
	); err != nil {
		return fmt.Errorf("store: 解除封禁失败：%w", err)
	}

	return nil
}

// BanInfo 是一个账号的封禁状态。
type BanInfo struct {
	Until  int64
	Reason string
}

// BanInfoFor 读账号的封禁信息。没有封禁时 Until = 0。
func (s *Store) BanInfoFor(accountID string) (BanInfo, error) {
	var info BanInfo

	err := s.db.QueryRow(
		`SELECT COALESCE(ban_until, 0), COALESCE(ban_reason, '') FROM accounts WHERE account_id = ?`,
		accountID,
	).Scan(&info.Until, &info.Reason)
	if errors.Is(err, sql.ErrNoRows) {
		return BanInfo{}, ErrNotFound
	}
	if err != nil {
		return BanInfo{}, fmt.Errorf("store: 读取封禁信息失败：%w", err)
	}

	return info, nil
}

// SetBanReason 只改原因，不动解封时间。
//
// 站长在后台把自动生成的原因改成更合适的说法（"检测到异常流量"→
// "请勿把账号分享给他人"）时必须走这条路：重新封一次会**重置 12 小时**，
// 那等于因为改了句文案而延长处罚。
func (s *Store) SetBanReason(accountID, reason string) error {
	if accountID == "" {
		return nil
	}

	if _, err := s.db.Exec(
		`UPDATE accounts SET ban_reason = ?, updated_at = ? WHERE account_id = ?`,
		reason, time.Now().Unix(), accountID,
	); err != nil {
		return fmt.Errorf("store: 修改封禁原因失败：%w", err)
	}

	return nil
}

// AbuseAction 是一条自动封禁记录。
type AbuseAction struct {
	ID        int64
	AccountID string
	DeviceID  string
	Rule      string
	Detail    string
	Reason    string
	CreatedAt int64
	Until     int64
}

// RecordAbuseAction 记下这次自动封禁。
func (s *Store) RecordAbuseAction(action AbuseAction) error {
	if _, err := s.db.Exec(
		`INSERT INTO abuse_actions (account_id, device_id, rule, detail, reason, created_at, until)
		 VALUES (?, ?, ?, ?, ?, ?, ?)`,
		action.AccountID, action.DeviceID, action.Rule, action.Detail,
		action.Reason, action.CreatedAt, action.Until,
	); err != nil {
		return fmt.Errorf("store: 记录封禁动作失败：%w", err)
	}

	return nil
}

// AbuseActionsFor 返回某个账号最近的封禁记录（新的在前）。
func (s *Store) AbuseActionsFor(accountID string, limit int) ([]AbuseAction, error) {
	if limit <= 0 {
		limit = 10
	}

	rows, err := s.db.Query(
		`SELECT id, account_id, device_id, rule, detail, reason, created_at, until
		 FROM abuse_actions WHERE account_id = ? ORDER BY created_at DESC LIMIT ?`,
		accountID, limit,
	)
	if err != nil {
		return nil, fmt.Errorf("store: 读取封禁记录失败：%w", err)
	}

	defer rows.Close()

	// ⚠️ 先把所有行读完再返回：单连接下"边遍历游标边发新查询"会死锁
	//（这个坑在本项目里踩过不止一次）。
	actions := make([]AbuseAction, 0, limit)

	for rows.Next() {
		var action AbuseAction

		if err := rows.Scan(
			&action.ID, &action.AccountID, &action.DeviceID, &action.Rule,
			&action.Detail, &action.Reason, &action.CreatedAt, &action.Until,
		); err != nil {
			return nil, fmt.Errorf("store: 读取封禁记录失败：%w", err)
		}

		actions = append(actions, action)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: 读取封禁记录失败：%w", err)
	}

	return actions, nil
}
