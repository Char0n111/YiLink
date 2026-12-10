package cncp_test

import (
	"net/http"
	"testing"
	"time"

	"github.com/cupzz/cncp-server/internal/cncp"
	"github.com/cupzz/cncp-server/internal/store"
)

// ===========================================================================
// 注册送套餐
// ===========================================================================
// 这是站长的一个运营开关：注册就送试用（提高转化），或者什么都不送
// （避免被白嫖带宽）。两种都合法，所以做成设置项，默认关闭。
//
// 这里钉住四件事：
//  1. 没配 → 不发（老行为不变）；
//  2. 配了 → 发，而且**用的是模板自己的时长/流量/设备上限**；
//  3. 配了个不存在的模板名 → **注册照样成功**，只是不发；
//  4. 网页注册与客户端注册走同一条路（都经过 Service.RegisterAccount）。
func TestFreePlanOnRegistration(t *testing.T) {
	// 建一个"免费试用"模板：1 天 / 5 GB / 1 台设备。
	// 故意和 setupEnv 里那个账号已有的套餐区分开，才能断言"发的是模板里的值"。
	newTrialPlan := func(t *testing.T, env *testEnv) {
		t.Helper()

		if err := env.data.UpsertPlan(store.Plan{
			Name:              "免费试用",
			Title:             "体验套餐",
			ServiceStatus:     "normal",
			DurationDays:      1,
			DeviceLimit:       1,
			TrafficLimitBytes: 5 * 1024 * 1024 * 1024,
		}); err != nil {
			t.Fatalf("创建免费套餐模板失败：%v", err)
		}
	}

	// 注册一个新账号（走 HTTP，覆盖真实的接口路径）
	register := func(t *testing.T, env *testEnv, email string) (int, map[string]any) {
		t.Helper()

		return env.call(t, http.MethodPost, "/api/v1/auth/register", map[string]any{
			"email":    email,
			"password": "RegisterPass123",
			"qq":       "12345678",
		}, "")
	}

	countPlans := func(t *testing.T, env *testEnv, accountID string) []store.AccountPlan {
		t.Helper()

		plans, err := env.data.AccountPlans(accountID)
		if err != nil {
			t.Fatalf("读取套餐失败：%v", err)
		}

		return plans
	}

	t.Run("没配就不发（默认行为不变）", func(t *testing.T) {
		env := setupEnv(t)

		status, _ := register(t, env, "nofree@example.com")
		if status != http.StatusCreated {
			t.Fatalf("注册应 201，实际 %d", status)
		}

		if plans := countPlans(t, env, "nofree@example.com"); len(plans) != 0 {
			t.Errorf("没配「注册送套餐」时不该发任何套餐，实际发了 %d 条", len(plans))
		}
	})

	t.Run("配了就发，且用模板自己的参数", func(t *testing.T) {
		env := setupEnv(t)
		newTrialPlan(t, env)

		if err := env.data.SetSetting("free_plan", "免费试用", "public"); err != nil {
			t.Fatalf("写入设置失败：%v", err)
		}

		status, _ := register(t, env, "free@example.com")
		if status != http.StatusCreated {
			t.Fatalf("注册应 201，实际 %d", status)
		}

		plans := countPlans(t, env, "free@example.com")
		if len(plans) != 1 {
			t.Fatalf("应当发 1 条套餐，实际 %d 条", len(plans))
		}

		grant := plans[0]
		if !grant.FromPlanTemplate {
			t.Error("注册送的套餐应当标记为来自模板（FromPlanTemplate）")
		}
		if grant.PlanName != "免费试用" || grant.Title != "体验套餐" {
			t.Errorf("套餐名/标题不对：%q / %q", grant.PlanName, grant.Title)
		}
		if grant.DeviceLimit != 1 {
			t.Errorf("设备上限应当取模板的 1，实际 %d", grant.DeviceLimit)
		}
		if grant.TrafficLimitBytes != 5*1024*1024*1024 {
			t.Errorf("流量上限应当取模板的 5GB，实际 %d", grant.TrafficLimitBytes)
		}

		// 到期时间应当是"1 天后"，不是 30 天后（模板 days=1）。
		// 给 2 分钟容差，避免测试跑在整点边界上抖动。
		want := time.Now().AddDate(0, 0, 1).Unix()
		if diff := grant.ExpiresAt - want; diff > 120 || diff < -120 {
			t.Errorf("到期时间应在 1 天后，实际差 %d 秒（expiresAt=%d）", diff, grant.ExpiresAt)
		}

		// 上游要自动挂上，否则客户端会报"还没有配置可用的订阅源"。
		if grant.UpstreamID == nil {
			t.Error("发出去的套餐必须挂上游，否则用户拿到的是一个取不到配置的套餐")
		}

		// grant id 形如 g_xxx，客户端会原样当 planId 传回来
		if len(grant.GrantID) != 13 || grant.GrantID[:2] != "g_" {
			t.Errorf("grant id 形态不对：%q", grant.GrantID)
		}
	})

	t.Run("模板名写错了：注册照样成功，只是不发", func(t *testing.T) {
		env := setupEnv(t)

		if err := env.data.SetSetting("free_plan", "这个模板不存在", "public"); err != nil {
			t.Fatalf("写入设置失败：%v", err)
		}

		status, body := register(t, env, "broken@example.com")
		if status != http.StatusCreated {
			t.Fatalf("配置错误不该让注册失败，实际 %d：%v", status, body)
		}

		// 关键：账号**必须**建出来了。如果因为送套餐失败而回滚注册，
		// 用户会看到"注册失败"但邮箱已被占用 —— 自己把自己卡死。
		if _, err := env.data.FindAccountByEmail("broken@example.com"); err != nil {
			t.Fatalf("账号应当已经创建：%v", err)
		}

		if plans := countPlans(t, env, "broken@example.com"); len(plans) != 0 {
			t.Errorf("模板不存在时不该发出任何套餐，实际 %d 条", len(plans))
		}
	})

	t.Run("网页注册走同一条路", func(t *testing.T) {
		env := setupEnv(t)
		newTrialPlan(t, env)

		if err := env.data.SetSetting("free_plan", "免费试用", "public"); err != nil {
			t.Fatalf("写入设置失败：%v", err)
		}

		// 直接调 Service 层的网页注册入口（/register 表单最终也是调它）
		accountID, err := env.service.RegisterAccount(cncp.RegisterAccountRequest{
			Email:    "web@example.com",
			Password: "RegisterPass123",
			QQ:       "12345679",
			IP:       "10.0.0.1",
		})
		if err != nil {
			t.Fatalf("网页注册失败：%v", err)
		}

		if plans := countPlans(t, env, accountID); len(plans) != 1 {
			t.Errorf("网页注册也应当拿到免费套餐，实际 %d 条", len(plans))
		}
	})

	t.Run("FreePlan() 给注册页用：没配/配错都返回 nil", func(t *testing.T) {
		env := setupEnv(t)

		if plan := env.service.FreePlan(); plan != nil {
			t.Errorf("没配时应当返回 nil，实际 %+v", plan)
		}

		if err := env.data.SetSetting("free_plan", "不存在", "public"); err != nil {
			t.Fatalf("写入设置失败：%v", err)
		}
		if plan := env.service.FreePlan(); plan != nil {
			t.Errorf("模板不存在时应当返回 nil（页面就不显示送套餐），实际 %+v", plan)
		}

		newTrialPlan(t, env)
		if err := env.data.SetSetting("free_plan", "免费试用", "public"); err != nil {
			t.Fatalf("写入设置失败：%v", err)
		}
		if plan := env.service.FreePlan(); plan == nil || plan.Name != "免费试用" {
			t.Errorf("配好之后应当返回该模板，实际 %+v", plan)
		}
	})
}
