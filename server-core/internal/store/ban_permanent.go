package store

import (
	"fmt"
	"strings"
	"time"
)

// ===========================================================================
// 永久封禁
// ===========================================================================
//
// 账号和设备在库里用的是同一套 status 取值，但"封多久"这件事只有账号有
// 到期时间（accounts.ban_until）。所以两种封禁的落地方式不同：
//
//	账号 永久 = status='disabled' + ban_until=0 + ban_reason 有值
//	账号 临时 = status='disabled' + ban_until>0 + ban_reason 有值
//	设备 永久 = status='blocked' + blocked_at/block_reason 留痕（设备没有到期概念）
//
// 为什么不用 ban_until = -1 表示永久：库里所有读取路径都把 0 当"没有封禁"，
// 把 -1 当"永久"需要改每一处判定，而漏一处就会出现"永久封禁自己解开了"。
// 用 status='disabled' + ban_until=0 表达永久，现有代码本来就认（心跳、登录、
// 取配置都判 status），不需要动协议层。
//
// 关键区别在这两个方法的**意图**：BanAccountPermanent 是站长明确点了
// 「永久封禁」，它会把任何残留的临时到期时间清成 0；而自动解封流程
// （ClearAccountBan）只在 ban_until>0 时才动手，永久封禁不会被它顺手放行。

// BanAccountPermanent 永久封禁一个账号。
//
// 与 BanAccount(until=0) 的区别只是**语义与防呆**：这里会强制把 status 写成
// disabled（哪怕原来就是 disabled），并把 ban_until 清 0，避免出现
// "状态 disabled、ban_until 却在未来"这种下游会困惑的组合。
func (s *Store) BanAccountPermanent(accountID, reason string) error {
	accountID = strings.TrimSpace(accountID)
	if accountID == "" {
		return nil
	}

	reason = strings.TrimSpace(reason)
	if _, err := s.db.Exec(
		`UPDATE accounts SET status = 'disabled', ban_until = 0, ban_reason = ?, updated_at = ?
		 WHERE account_id = ?`,
		reason, time.Now().Unix(), accountID,
	); err != nil {
		return fmt.Errorf("store: 永久封禁账号失败：%w", err)
	}

	return nil
}

// BlockDevicePermanent 永久封禁一台设备，并记下时刻与原因。
//
// 设备本来就没有"封到什么时候"这个概念，所以这里唯一的增量是留痕：
// 后台设备列表能显示"2026-11-10 因为刷流量被封"，而不是只看到一个 blocked。
func (s *Store) BlockDevicePermanent(deviceID, reason string) error {
	deviceID = strings.TrimSpace(deviceID)
	if deviceID == "" {
		return nil
	}

	now := time.Now().Unix()
	reason = strings.TrimSpace(reason)

	if _, err := s.db.Exec(
		`UPDATE devices SET status = 'blocked', blocked_at = ?, block_reason = ?
		 WHERE device_id = ?`,
		now, reason, deviceID,
	); err != nil {
		return fmt.Errorf("store: 永久封禁设备失败：%w", err)
	}

	return nil
}

// UnblockDevice 解除设备封禁：状态回到 active，同时清掉留痕。
//
// 留痕要清掉的理由：不清的话，一台"曾经被封过但已经放行"的设备在页面上
// 仍会显示「封禁原因：刷流量」—— 用户看到会以为它还在被封着。
// 真要保留历史就去看审计日志（device.unblock 那条记着操作人和时间）。
func (s *Store) UnblockDevice(deviceID string) error {
	deviceID = strings.TrimSpace(deviceID)
	if deviceID == "" {
		return nil
	}

	if _, err := s.db.Exec(
		`UPDATE devices SET status = 'active', blocked_at = 0, block_reason = ''
		 WHERE device_id = ?`, deviceID,
	); err != nil {
		return fmt.Errorf("store: 解除设备封禁失败：%w", err)
	}

	return nil
}

// AccountBanState 是账号的封禁展示状态（后台页面用）。
type AccountBanState struct {
	// Banned 是否处于封禁态（status = disabled 且有封禁记录）。
	Banned bool
	// Permanent 永久封禁（ban_until = 0 但有原因）。
	Permanent bool
	// Until 临时封禁的到期时刻（0 = 永久或未封）。
	Until int64
	// Reason 封禁原因。
	Reason string
}

// BanState 读取账号的封禁状态，供页面显示"临时封禁到 X / 永久封禁"。
func (s *Store) BanState(accountID string) (AccountBanState, error) {
	var status, reason string
	var until int64

	err := s.db.QueryRow(
		`SELECT status, ban_until, ban_reason FROM accounts WHERE account_id = ?`, accountID,
	).Scan(&status, &until, &reason)
	if err != nil {
		return AccountBanState{}, err
	}

	state := AccountBanState{Until: until, Reason: reason}
	// 「被封」的判定要同时看 status 和有没有封禁原因：
	// 站长手动把账号改成 disabled（比如用户自己要求停用）不算封禁，
	// 那种情况不该在页面上写「永久封禁」。
	switch {
	case status != "disabled":
		state.Banned = false
	case until > 0:
		state.Banned = true
	case strings.TrimSpace(reason) != "":
		state.Banned = true
		state.Permanent = true
	}

	return state, nil
}
