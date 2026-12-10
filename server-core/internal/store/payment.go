package store

// ===========================================================================
// 支付订单（payment_orders）
// ===========================================================================
//
// 这一层只管账本，不碰签名、不碰 HTTP —— 对接细节在 internal/pay 里。
//
// 三条硬规矩，全部为了「一笔钱只能开一次套餐」：
//
//  1. ClaimPaymentOrder 用 UPDATE ... WHERE status <> 'paid' 抢占订单。
//     并发或重试的回调里，只有一个能拿到 RowsAffected == 1。
//  2. 抢占成功但发套餐失败时，必须 ReleasePaymentOrder 把它退回 pending，
//     否则订单卡在 paid 而用户没有套餐，重试也永远返回成功 —— 钱收了、
//     货没给，还不报错。
//  3. 发放结果（grant_id）单独回写，不靠回调参数推断。

import (
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// 订单状态。只有这三个值，写库前必须归一化 —— 表上没有 CHECK，
// 但下游（后台列表、统计）都按这三串做判断。
const (
	PaymentPending = "pending"
	PaymentPaid    = "paid"
	PaymentFailed  = "failed"
)

// PaymentOrder 是一条支付订单。
//
// AccountID 是账号登录名（邮箱或 QQ 数字），与 account_plans.account_id 同口径；
// 下单时用户可能还没账号，这里允许空串，发放阶段再定。
type PaymentOrder struct {
	ID           int64
	OrderNo      string
	TradeNo      string
	AccountID    string
	PlanID       int64
	PlanName     string
	DurationDays int
	AmountCents  int64
	Status       string
	GrantID      string
	Note         string
	Raw          string
	CreatedAt    int64
	PaidAt       int64
}

const paymentOrderColumns = `id, order_no, trade_no, account_id, plan_id, plan_name,
	duration_days, amount_cents, status, grant_id, note, raw, created_at, paid_at`

// ErrPaymentOrderMissing 表示订单号不存在。
var ErrPaymentOrderMissing = errors.New("支付订单不存在")

func scanPaymentOrder(row interface{ Scan(dest ...any) error }) (PaymentOrder, error) {
	var order PaymentOrder

	err := row.Scan(
		&order.ID, &order.OrderNo, &order.TradeNo, &order.AccountID,
		&order.PlanID, &order.PlanName, &order.DurationDays,
		&order.AmountCents, &order.Status, &order.GrantID,
		&order.Note, &order.Raw, &order.CreatedAt, &order.PaidAt,
	)
	if err != nil {
		return PaymentOrder{}, err
	}

	return order, nil
}

// PaymentOrderByNo 按商户订单号查一条。
func (s *Store) PaymentOrderByNo(orderNo string) (*PaymentOrder, error) {
	row := s.db.QueryRow(`SELECT `+paymentOrderColumns+` FROM payment_orders WHERE order_no = ?`, orderNo)

	order, err := scanPaymentOrder(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrPaymentOrderMissing
		}

		return nil, fmt.Errorf("store: 查询支付订单失败：%w", err)
	}

	return &order, nil
}

// SavePaymentOrder 写入或更新一条订单（按 order_no 唯一）。
//
// 新建时状态缺省为 pending；已有订单只更新「描述性」字段，绝不覆盖
// status / grant_id / paid_at —— 那三个字段是账本的事实，只能由
// ClaimPaymentOrder / SetPaymentGrant / MarkPaymentFailed 改。
func (s *Store) SavePaymentOrder(order PaymentOrder) (PaymentOrder, error) {
	if order.OrderNo == "" {
		return PaymentOrder{}, errors.New("store: 支付订单缺少订单号")
	}

	if order.Status == "" {
		order.Status = PaymentPending
	}

	now := order.CreatedAt
	if now == 0 {
		now = time.Now().Unix()
	}

	_, err := s.db.Exec(`INSERT INTO payment_orders
		(order_no, trade_no, account_id, plan_id, plan_name, duration_days,
		 amount_cents, status, grant_id, note, raw, created_at, paid_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(order_no) DO UPDATE SET
			trade_no = CASE WHEN excluded.trade_no <> '' THEN excluded.trade_no ELSE payment_orders.trade_no END,
			account_id = CASE WHEN excluded.account_id <> '' THEN excluded.account_id ELSE payment_orders.account_id END,
			plan_id = CASE WHEN excluded.plan_id > 0 THEN excluded.plan_id ELSE payment_orders.plan_id END,
			plan_name = CASE WHEN excluded.plan_name <> '' THEN excluded.plan_name ELSE payment_orders.plan_name END,
			duration_days = CASE WHEN excluded.duration_days > 0 THEN excluded.duration_days ELSE payment_orders.duration_days END,
			amount_cents = CASE WHEN excluded.amount_cents > 0 THEN excluded.amount_cents ELSE payment_orders.amount_cents END,
			note = CASE WHEN excluded.note <> '' THEN excluded.note ELSE payment_orders.note END,
			raw = CASE WHEN excluded.raw <> '' THEN excluded.raw ELSE payment_orders.raw END`,
		order.OrderNo, order.TradeNo, order.AccountID, order.PlanID, order.PlanName,
		order.DurationDays, order.AmountCents, order.Status, order.GrantID,
		order.Note, order.Raw, now, order.PaidAt)
	if err != nil {
		return PaymentOrder{}, fmt.Errorf("store: 保存支付订单失败：%w", err)
	}

	saved, err := s.PaymentOrderByNo(order.OrderNo)
	if err != nil {
		return PaymentOrder{}, err
	}

	return *saved, nil
}

// ClaimPaymentOrder 把订单从「未支付」抢占为「已支付」。
//
// 返回 true 表示**这次调用**完成了抢占，调用方负责发放套餐；
// 返回 false 表示订单已经是 paid（重复回调、或上一次已经发放过），
// 调用方应当直接回复支付平台「成功」，不要重复发放。
//
// 这是整个支付对接的幂等闸门：并发回调里只有一个能拿到 true。
func (s *Store) ClaimPaymentOrder(orderNo, tradeNo string, paidAt int64) (bool, error) {
	if paidAt == 0 {
		paidAt = time.Now().Unix()
	}

	result, err := s.db.Exec(`UPDATE payment_orders
		SET status = ?, trade_no = CASE WHEN ? <> '' THEN ? ELSE trade_no END, paid_at = ?
		WHERE order_no = ? AND status <> ?`,
		PaymentPaid, tradeNo, tradeNo, paidAt, orderNo, PaymentPaid)
	if err != nil {
		return false, fmt.Errorf("store: 抢占支付订单失败：%w", err)
	}

	affected, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("store: 抢占支付订单失败：%w", err)
	}

	return affected == 1, nil
}

// SetPaymentGrant 回写发放结果。
func (s *Store) SetPaymentGrant(orderNo, grantID, note string) error {
	_, err := s.db.Exec(`UPDATE payment_orders
		SET grant_id = ?, note = CASE WHEN ? <> '' THEN ? ELSE note END
		WHERE order_no = ?`, grantID, note, note, orderNo)
	if err != nil {
		return fmt.Errorf("store: 回写支付订单发放结果失败：%w", err)
	}

	return nil
}

// MarkPaymentFailed 标记失败（平台判定失败、或金额不符）。
func (s *Store) MarkPaymentFailed(orderNo, note string) error {
	_, err := s.db.Exec(`UPDATE payment_orders
		SET status = ?, note = CASE WHEN ? <> '' THEN ? ELSE note END
		WHERE order_no = ?`, PaymentFailed, note, note, orderNo)
	if err != nil {
		return fmt.Errorf("store: 标记支付订单失败：%w", err)
	}

	return nil
}

// ReleasePaymentOrder 把已抢占但发放失败的订单退回 pending。
//
// 必须调：否则订单停在 paid、grant_id 为空，用户没有套餐，而支付平台
// 重试回调时 ClaimPaymentOrder 返回 false，服务端会一直回「成功」——
// 钱收了、货没给，且永远不会重试。
func (s *Store) ReleasePaymentOrder(orderNo, note string) error {
	_, err := s.db.Exec(`UPDATE payment_orders
		SET status = ?, paid_at = 0, trade_no = '', grant_id = '',
		    note = CASE WHEN ? <> '' THEN ? ELSE note END
		WHERE order_no = ? AND grant_id = ''`,
		PaymentPending, note, note, orderNo)
	if err != nil {
		return fmt.Errorf("store: 退回支付订单失败：%w", err)
	}

	return nil
}

// ListPaymentOrders 列出最近的订单（新→旧）。
func (s *Store) ListPaymentOrders(limit int) ([]PaymentOrder, error) {
	if limit <= 0 {
		limit = 100
	}

	if limit > 1000 {
		limit = 1000
	}

	rows, err := s.db.Query(`SELECT `+paymentOrderColumns+` FROM payment_orders
		ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, fmt.Errorf("store: 查询支付订单失败：%w", err)
	}

	defer rows.Close()

	var orders []PaymentOrder

	for rows.Next() {
		order, err := scanPaymentOrder(rows)
		if err != nil {
			return nil, fmt.Errorf("store: 读取支付订单失败：%w", err)
		}

		orders = append(orders, order)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: 读取支付订单失败：%w", err)
	}

	return orders, nil
}

// PaymentTotals 汇总已支付订单的笔数与金额（分）。
func (s *Store) PaymentTotals() (count int, amountCents int64, err error) {
	row := s.db.QueryRow(`SELECT COUNT(*), COALESCE(SUM(amount_cents), 0)
		FROM payment_orders WHERE status = ?`, PaymentPaid)

	if err := row.Scan(&count, &amountCents); err != nil {
		return 0, 0, fmt.Errorf("store: 汇总支付订单失败：%w", err)
	}

	return count, amountCents, nil
}

// ExtendGrant 把一条已分配套餐的到期时间往后推 days 天。
//
// 续费为什么要动已有那条、而不是新开一条：包月会员的直觉是「时长累加」。
// 新开一条会让用户同时挂着两条 grant（设备上限算两次、统计对不上、
// 到期时间出现两个值）。所以同套餐续费走这里。
//
// 已经过期的 grant 从「现在」开始算，而不是从旧的到期时间 —— 否则
// 用户停了一个月回来续费，会收到「已经又过期了」的套餐。
func (s *Store) ExtendGrant(accountID, grantID string, days int) (*AccountPlan, error) {
	if days <= 0 {
		return nil, errors.New("store: 续费天数必须大于 0")
	}

	current, err := s.AccountPlanByGrant(accountID, grantID)
	if err != nil {
		return nil, err
	}

	if current.RevokedAt != nil && *current.RevokedAt != 0 {
		return nil, errors.New("store: 这条套餐已经撤销，不能续费")
	}

	now := time.Now().Unix()

	if current.ExpiresAt <= 0 {
		// 0 = 不限期。给不限期套餐续费没有意义，把到期时间算成
		// 「现在 + 天数」也不对（那是把永久改成限时）。保持永久。
		return current, nil
	}

	add := int64(days) * 86400

	// 归零时刻跟着新周期重算：规则没变，但从「新的起点」往后推，
	// 否则用户续费后仍按上一次的相位归零，可能出现「刚续费就被清零」。
	nextReset := NextResetAt(current.ResetMode, current.ResetDay, current.ResetIntervalDays, now)

	// 到期时间在 SQL 里自增，不做「读出来 → 加 → 写回」。
	//
	// 读-算-写的写法有个真实的坑：用户连下两单买两个月，两个回调几乎
	// 同时打进来，两边都读到同一个 expires_at，各自 +30 天写回，
	// 后写的把先写的盖掉 —— 用户付了两个月的钱只拿到一个月。
	// 放在 UPDATE 里让 SQLite 自己累加，两个回调就一定叠成 60 天。
	//
	// CASE 处理三种起点：不限期（0）保持 0；已经过期从「现在」起算；
	// 还没过期就在原到期时间上累加。
	result, err := s.db.Exec(`UPDATE account_plans
		SET expires_at = CASE
				WHEN expires_at <= 0 THEN 0
				WHEN expires_at < ? THEN ? + ?
				ELSE expires_at + ?
			END,
			traffic_reset_at = ?, updated_at = ?
		WHERE account_id = ? AND grant_id = ?
			AND (revoked_at IS NULL OR revoked_at = 0)`,
		now, now, add, add, nextReset, now, accountID, grantID)
	if err != nil {
		return nil, fmt.Errorf("store: 续费失败：%w", err)
	}

	if affected, rowsErr := result.RowsAffected(); rowsErr == nil && affected == 0 {
		// 读的时候还在、写的时候被撤销了：并发撤销，别假装续上了。
		return nil, errors.New("store: 这条套餐已经撤销，不能续费")
	}

	return s.AccountPlanByGrant(accountID, grantID)
}
