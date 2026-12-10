package store

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"time"
)

// ===========================================================================
// 按套餐模板给账号分配套餐
// ===========================================================================
// 这段逻辑原来在**三个地方**各写了一遍：命令行 `admin grant`、管理后台的
// 「分配套餐」表单，以及现在新增的「注册送套餐」。三份代码的默认值处理、
// 上游兜底、到期时间算法必须完全一致 —— 任何一处漂移都会变成
// "后台分配的套餐能用、注册送的不能用"这种极难排查的问题。
//
// 所以统一收到这里，上层只负责解析参数与打印结果。

// NewGrantID 生成套餐标识（客户端协议里的 planId）。
//
// 形如 `g_AbCdEfGhIjK`。**格式不能变**：老客户端会把这个字符串原样传回来，
// 变了就会对不上，表现为客户端报"套餐不存在"。
func NewGrantID() (string, error) {
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("生成套餐标识失败：%w", err)
	}

	// RawURLEncoding：只含 [A-Za-z0-9_-]，放进 URL 与 JSON 都不需要转义。
	return "g_" + base64.RawURLEncoding.EncodeToString(raw)[:11], nil
}

// GrantOptions 是分配套餐时的覆盖值。
//
// **零值表示"用模板默认"**，所以故意都用指针：`DurationDays = 0` 是
// 一个合法的取值（不限期），不能和"没指定"混为一谈。
type GrantOptions struct {
	// DurationDays 覆盖时长（天数）。nil = 用模板；<= 0 = 不限期。
	DurationDays *int
	// TrafficBytes 覆盖流量上限（字节）。nil = 用模板；0 = 不限。
	TrafficBytes *int64
	// DeviceLimit 覆盖设备上限。nil = 用模板；0 = 不限。
	DeviceLimit *int
	// UpstreamID 指定上游。nil = 自动取第一个可用上游。
	UpstreamID *int64
}

// GrantPlanFromTemplate 按模板给账号分配一条套餐，返回实际写入的那一条。
//
// 返回结构体而不是只返回 grant id：调用方要把"最终生效的值"打印出来，
// 而这些值可能来自模板、也可能来自覆盖 —— 让它自己去算就会和第二份代码
// 产生同样的漂移问题。
func (s *Store) GrantPlanFromTemplate(accountID string, plan Plan, options GrantOptions) (AccountPlan, error) {
	if accountID == "" {
		return AccountPlan{}, errors.New("缺少账号")
	}

	days := plan.DurationDays
	if options.DurationDays != nil {
		days = *options.DurationDays
	}

	traffic := plan.TrafficLimitBytes
	if options.TrafficBytes != nil {
		traffic = *options.TrafficBytes
	}

	devices := plan.DeviceLimit
	if options.DeviceLimit != nil {
		devices = *options.DeviceLimit
	}

	// days <= 0 表示不限期 → expiresAt 保持 0，
	// 而 denyReason 只在 expiresAt > 0 时才判到期。
	var expiresAt int64
	if days > 0 {
		expiresAt = time.Now().AddDate(0, 0, days).Unix()
	}

	upstreamID := options.UpstreamID
	if upstreamID == nil {
		// 不指定就取第一个可用上游。不这么做的话，新分配的套餐在客户端上
		// 会显示"还没有配置可用的订阅源" —— 站长会以为分配失败了，
		// 而其实是少配了一个上游。
		if first, err := s.FirstEnabledUpstream(); err == nil {
			value := first.ID
			upstreamID = &value
		}
	}

	grantID, err := NewGrantID()
	if err != nil {
		return AccountPlan{}, err
	}

	grant := AccountPlan{
		AccountID:         accountID,
		GrantID:           grantID,
		PlanID:            int(plan.ID),
		FromPlanTemplate:  true,
		Title:             plan.Title,
		PlanName:          plan.Name,
		ServiceStatus:     "normal",
		ExpiresAt:         expiresAt,
		DeviceLimit:       devices,
		TrafficLimitBytes: traffic,
		// 分配时就把「第一次归零」算出来，别等站长为每个人手填日期。
		// 规则本身也要快照：只存结果的话，归零之后就算不出下一次了。
		TrafficResetAt:    NextResetAt(plan.ResetMode, plan.ResetDay, plan.ResetIntervalDays, time.Now().Unix()),
		ResetMode:         plan.ResetMode,
		ResetDay:          plan.ResetDay,
		ResetIntervalDays: plan.ResetIntervalDays,
		RewriteProfileID:  plan.RewriteProfileID,
		NodeFilterID:      plan.NodeFilterID,
		UpstreamID:        upstreamID,
		CreatedAt:         time.Now().Unix(),
	}

	if err := s.InsertAccountPlan(grant); err != nil {
		return AccountPlan{}, err
	}

	return grant, nil
}
