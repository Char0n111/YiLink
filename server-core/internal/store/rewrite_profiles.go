package store

import "fmt"

// ===========================================================================
// 改写档案：引用统计与删除
// ===========================================================================
// 创建/更新/读取在 store.go 与 queries.go 里（迁移时就有的），
// 这里补上后台「改写档案」页需要的两个操作。
//
// ===========================================================================
// 为什么必须先看引用再允许删除
// ===========================================================================
// 引用有**三处**，一个都不能漏：
//
//	account_plans.rewrite_profile_id  已分配给用户的套餐（快照）
//	plans.rewrite_profile_id          套餐模板（以后新分配时套用）
//	public_links.rewrite_profile_id   公开订阅链接
//
// 它们都是 ON DELETE SET NULL —— 删掉一份被引用的档案之后，引用会被
// **静默**置空：
//
//	· 用户那边的节点名突然变回上游原名、分组名也变了
//	· 上游节点域名不再替换成站长的域名（这条最危险：本来是为了遮蔽真实地址）
//
// ⚠️ **漏掉"套餐模板"这一次是实测踩到的**（写这个页面时被用例抓出来）：
// 只查 account_plans 的话，被模板引用着的档案会被"删除成功"，
// 而症状是**以后新分配的套餐悄悄少了那套改写规则** —— 新老用户的节点名
// 从此不一样，站长完全看不出原因（他以为删的是一份没人用的档案）。
func (s *Store) RewriteProfileUsage(profileID int64) (plans int, links int, err error) {
	var assigned int
	if err := s.db.QueryRow(
		`SELECT COUNT(*) FROM account_plans WHERE rewrite_profile_id = ?`, profileID,
	).Scan(&assigned); err != nil {
		return 0, 0, fmt.Errorf("store: 统计改写档案引用失败：%w", err)
	}

	var templates int
	if err := s.db.QueryRow(
		`SELECT COUNT(*) FROM plans WHERE rewrite_profile_id = ?`, profileID,
	).Scan(&templates); err != nil {
		return 0, 0, fmt.Errorf("store: 统计改写档案引用失败：%w", err)
	}

	if err := s.db.QueryRow(
		`SELECT COUNT(*) FROM public_links WHERE rewrite_profile_id = ?`, profileID,
	).Scan(&links); err != nil {
		return plans, 0, fmt.Errorf("store: 统计改写档案引用失败：%w", err)
	}

	return assigned + templates, links, nil
}

// DeleteRewriteProfile 删除一份改写档案。调用方**必须**先查 RewriteProfileUsage。
func (s *Store) DeleteRewriteProfile(profileID int64) error {
	if _, err := s.db.Exec(`DELETE FROM rewrite_profiles WHERE id = ?`, profileID); err != nil {
		return fmt.Errorf("store: 删除改写档案失败：%w", err)
	}

	return nil
}
