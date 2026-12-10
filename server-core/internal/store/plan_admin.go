package store

import (
	"errors"
	"fmt"
	"time"
)

// ErrPlanInUse 表示套餐模板还有未撤销的账号套餐在引用它。
//
// 单独定义成哨兵错误，是为了让调用方（后台页面 / `/api` 管理接口）
// 各自决定怎么说这句话 —— 后台要渲染 HTML，管理接口要返回 JSON。
var ErrPlanInUse = errors.New("套餐还有账号在用")

// PlanGrantsInUse 统计某个套餐模板下**未撤销**的已分配套餐数量。
//
// 已撤销（revoked_at 非空）的不算：那些账号已经不用这个套餐了，
// 只是历史记录还留着，不该阻止站长删模板。
func (s *Store) PlanGrantsInUse(planID int64) (int, error) {
	var count int

	err := s.db.QueryRow(
		`SELECT COUNT(*) FROM account_plans WHERE plan_id = ? AND revoked_at IS NULL`,
		planID,
	).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("store: 统计套餐使用数失败：%w", err)
	}

	return count, nil
}

// DeletePlan 删除一个套餐模板。
//
// 有账号在用时返回 ErrPlanInUse（见 PlanGrantsInUse），**不做静默级联**：
//
//   - 级联删掉 account_plans 会让用户手上的套餐凭空消失（他的配置、
//     到期时间、流量上限全没了，而客户端只会说"套餐不存在"）；
//   - 只把 plan_id 置 NULL 更糟 —— 那条套餐从此对不上任何模板，
//     站长在后台看到的是一条点不进去的孤儿记录。
//
// 站长想删就该先撤销那些账号的套餐，这是他要做的决定，不是能替他猜的。
func (s *Store) DeletePlan(planID int64) error {
	if planID <= 0 {
		return ErrNotFound
	}

	inUse, err := s.PlanGrantsInUse(planID)
	if err != nil {
		return err
	}
	if inUse > 0 {
		return ErrPlanInUse
	}

	result, err := s.db.Exec(`DELETE FROM plans WHERE id = ?`, planID)
	if err != nil {
		return fmt.Errorf("store: 删除套餐失败：%w", err)
	}

	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("store: 删除套餐失败：%w", err)
	}
	if affected == 0 {
		return ErrNotFound
	}

	return nil
}

// PlanByID 按 id 读一条套餐模板。不存在时返回 ErrNotFound。
func (s *Store) PlanByID(planID int64) (*Plan, error) {
	plans, err := s.ListPlans()
	if err != nil {
		return nil, err
	}

	for index := range plans {
		if plans[index].ID == planID {
			plan := plans[index]

			return &plan, nil
		}
	}

	return nil, ErrNotFound
}

// EndActiveGrants 把某个账号下**所有未撤销**的套餐标记成已撤销。
//
// 只有"账号被删/彻底停用"这类场景才该用它 —— 单独撤销某一条请用
// RevokeAccountPlan，它带 grant_id 定位。
func (s *Store) EndActiveGrants(accountID string) (int64, error) {
	if accountID == "" {
		return 0, nil
	}

	now := time.Now().Unix()

	result, err := s.db.Exec(
		`UPDATE account_plans SET revoked_at = ?, updated_at = ? WHERE account_id = ? AND revoked_at IS NULL`,
		now, now, accountID,
	)
	if err != nil {
		return 0, fmt.Errorf("store: 撤销账号套餐失败：%w", err)
	}

	return result.RowsAffected()
}
