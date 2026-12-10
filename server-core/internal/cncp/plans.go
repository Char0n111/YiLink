package cncp

// ===========================================================================
// 套餐目录（GET /api/v1/plans）
// ===========================================================================
// 客户端底部导航的「套餐」页要靠这个接口知道"站长在卖什么"。
// 契约见 docs/套餐页-服务端套餐目录.md —— **字段名就是对外协议**，
// 改一个字母客户端就整块读不到（Windows 是强类型反序列化，字段缺失
// 不是"这一项显示空"，而是整条记录解析失败）。
//
// 三件必须守住的事（都由 store.ListStorefrontPlans 与测试保证）：
//
//  1. **公开、无鉴权**：用户买之前得先看到有什么，所以它不能要求登录。
//     这也意味着这里绝不能夹带任何账号级信息（价格、标题是公开的，
//     但"谁买了"不是）。
//  2. 只返回 listed = 1：后台建了但没勾上架的模板不能出现在这里。
//  3. 没有上架套餐时返回**空数组** `plans: []`，不是 404 ——
//     404 在客户端那边是"服务端太老 / 接口挂了"，会走到"暂时取不到套餐"
//     的错误态；而"本站暂时没挂套餐"是一个正常业务状态。

// StorefrontPlan 是套餐目录里的一条（8 个字段的顺序与契约文档一致）。
//
// 为什么不直接暴露 store.Plan：store 里还有 rewrite_profile_id、
// created_at、service_status 这些**内部**字段。直接序列化会把后台的
// 配置细节漏给一个公开接口，而且以后加内部字段就会自动出现在公开响应里 ——
// 那种"加个字段就泄露"的路径不能留。
type StorefrontPlan struct {
	ID                int64  `json:"id"`
	Name              string `json:"name"`
	Title             string `json:"title"`
	DurationDays      int    `json:"durationDays"`
	DeviceLimit       int    `json:"deviceLimit"`
	TrafficLimitBytes int64  `json:"trafficLimitBytes"`
	// PriceCents 是价格（分）。0 = 不标价（客户端显示「联系客服询价」）。
	PriceCents int64 `json:"priceCents"`
	SortOrder  int   `json:"sortOrder"`
}

// PlansView 是 `data` 那一层：`{"plans":[...]}`。
type PlansView struct {
	// Plans 永远是数组，不会是 null —— 空目录也要能序列化成 `[]`。
	Plans []StorefrontPlan `json:"plans"`
}

// StorefrontPlans 返回客户端可见的套餐目录。
//
// 排序与过滤都在 store 层做（见 store.ListStorefrontPlans 的说明）：
// 那是契约的一部分，只写一处才不会出现"某个调用方忘了过滤 listed"。
func (s *Service) StorefrontPlans() (PlansView, error) {
	plans, err := s.store.ListStorefrontPlans()
	if err != nil {
		return PlansView{}, err
	}

	// 用 make 保证非 nil：nil 切片会序列化成 null，
	// 而客户端对 `plans: null` 的处理与 `plans: []` 未必一样
	// （强类型解析里 null 可能直接给 null 数组）。
	views := make([]StorefrontPlan, 0, len(plans))

	for _, plan := range plans {
		views = append(views, StorefrontPlan{
			ID:                plan.ID,
			Name:              plan.Name,
			Title:             plan.Title,
			DurationDays:      plan.DurationDays,
			DeviceLimit:       plan.DeviceLimit,
			TrafficLimitBytes: plan.TrafficLimitBytes,
			PriceCents:        plan.PriceCents,
			SortOrder:         plan.SortOrder,
		})
	}

	return PlansView{Plans: views}, nil
}
