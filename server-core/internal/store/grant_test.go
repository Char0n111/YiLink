package store_test

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/cupzz/cncp-server/internal/store"
)

// ===========================================================================
// 按模板分配套餐
// ===========================================================================
// 这段逻辑原来在命令行、管理后台、注册送套餐三处各写一遍。合并成一个之后，
// 这里钉住它的三件事：模板默认值、覆盖值、上游兜底。
func TestGrantPlanFromTemplate(t *testing.T) {
	open := func(t *testing.T) (*store.Store, store.Plan) {
		t.Helper()

		handle, err := store.Open(filepath.Join(t.TempDir(), "cncp.db"))
		if err != nil {
			t.Fatalf("打开数据库失败：%v", err)
		}
		t.Cleanup(func() { handle.Close() })

		if err := handle.UpsertAccount(store.Account{
			AccountID: "u@example.com", Email: "u@example.com", QQ: "12345",
			PasswordHash: "x", Status: "active",
		}); err != nil {
			t.Fatalf("写入账号失败：%v", err)
		}

		plan := store.Plan{
			Name:              "基础套餐",
			Title:             "我的机场",
			ServiceStatus:     "normal",
			DurationDays:      30,
			DeviceLimit:       3,
			TrafficLimitBytes: 100 * 1024 * 1024 * 1024,
		}
		if err := handle.UpsertPlan(plan); err != nil {
			t.Fatalf("写入套餐模板失败：%v", err)
		}

		// 读回来拿自增 id（UpsertPlan 不回填）
		stored, err := handle.PlanByName("基础套餐")
		if err != nil {
			t.Fatalf("读取套餐模板失败：%v", err)
		}

		return handle, *stored
	}

	t.Run("零值选项 = 用模板默认", func(t *testing.T) {
		handle, plan := open(t)

		grant, err := handle.GrantPlanFromTemplate("u@example.com", plan, store.GrantOptions{})
		if err != nil {
			t.Fatalf("分配失败：%v", err)
		}

		if grant.PlanName != plan.Name || grant.Title != plan.Title {
			t.Errorf("套餐名/标题应当来自模板：%q / %q", grant.PlanName, grant.Title)
		}
		if grant.DeviceLimit != 3 || grant.TrafficLimitBytes != plan.TrafficLimitBytes {
			t.Errorf("设备/流量应当来自模板：%d / %d", grant.DeviceLimit, grant.TrafficLimitBytes)
		}
		if !grant.FromPlanTemplate {
			t.Error("必须标记为来自模板，否则 plan_id 的含义会被误解")
		}
		if grant.ServiceStatus != "normal" {
			t.Errorf("服务状态应为 normal，实际 %q", grant.ServiceStatus)
		}

		want := time.Now().AddDate(0, 0, 30).Unix()
		if diff := grant.ExpiresAt - want; diff > 120 || diff < -120 {
			t.Errorf("到期时间应在 30 天后，实际差 %d 秒", diff)
		}

		if len(grant.GrantID) != 13 || grant.GrantID[:2] != "g_" {
			t.Errorf("grant id 形态不对：%q（客户端会原样传回来）", grant.GrantID)
		}
	})

	t.Run("覆盖值优先于模板", func(t *testing.T) {
		handle, plan := open(t)

		days, devices, traffic := 7, 1, int64(1024*1024*1024)
		grant, err := handle.GrantPlanFromTemplate("u@example.com", plan, store.GrantOptions{
			DurationDays: &days,
			DeviceLimit:  &devices,
			TrafficBytes: &traffic,
		})
		if err != nil {
			t.Fatalf("分配失败：%v", err)
		}

		if grant.DeviceLimit != 1 || grant.TrafficLimitBytes != traffic {
			t.Errorf("覆盖值没生效：设备 %d / 流量 %d", grant.DeviceLimit, grant.TrafficLimitBytes)
		}

		want := time.Now().AddDate(0, 0, 7).Unix()
		if diff := grant.ExpiresAt - want; diff > 120 || diff < -120 {
			t.Errorf("到期时间应在 7 天后，实际差 %d 秒", diff)
		}
	})

	t.Run("时长 0 = 不限期（expiresAt 保持 0）", func(t *testing.T) {
		handle, plan := open(t)

		days := 0
		grant, err := handle.GrantPlanFromTemplate("u@example.com", plan, store.GrantOptions{
			DurationDays: &days,
		})
		if err != nil {
			t.Fatalf("分配失败：%v", err)
		}

		// 0 不是"今天到期"，是"没有到期时间"。denyReason 只判 expiresAt > 0，
		// 所以这个套餐永远不会因为到期被拒。
		if grant.ExpiresAt != 0 {
			t.Errorf("不限期时 expiresAt 应为 0，实际 %d（会被当成 1970 年）", grant.ExpiresAt)
		}
	})

	t.Run("自动挂上第一个可用上游", func(t *testing.T) {
		handle, plan := open(t)

		if err := handle.UpsertUpstream(store.Upstream{
			Name: "线路一", URL: "https://example.com/sub", Enabled: true,
		}); err != nil {
			t.Fatalf("写入上游失败：%v", err)
		}

		grant, err := handle.GrantPlanFromTemplate("u@example.com", plan, store.GrantOptions{})
		if err != nil {
			t.Fatalf("分配失败：%v", err)
		}

		// 不自动挂上游的话，用户拿到的套餐在客户端上会报
		// "还没有配置可用的订阅源"，而站长以为分配成功了。
		if grant.UpstreamID == nil {
			t.Fatal("应当自动选一个可用上游")
		}
	})

	t.Run("一个上游都没有时不报错，只是留空", func(t *testing.T) {
		handle, plan := open(t)

		grant, err := handle.GrantPlanFromTemplate("u@example.com", plan, store.GrantOptions{})
		if err != nil {
			t.Fatalf("没有上游不该让分配失败：%v", err)
		}
		if grant.UpstreamID != nil {
			t.Errorf("没有可用上游时应当留空，实际 %v", *grant.UpstreamID)
		}
	})

	t.Run("指定上游", func(t *testing.T) {
		handle, plan := open(t)

		if err := handle.UpsertUpstream(store.Upstream{
			Name: "线路一", URL: "https://example.com/sub", Enabled: true,
		}); err != nil {
			t.Fatalf("写入上游失败：%v", err)
		}

		first, err := handle.FirstEnabledUpstream()
		if err != nil {
			t.Fatalf("读取上游失败：%v", err)
		}
		id := first.ID

		grant, err := handle.GrantPlanFromTemplate("u@example.com", plan, store.GrantOptions{
			UpstreamID: &id,
		})
		if err != nil {
			t.Fatalf("分配失败：%v", err)
		}
		if grant.UpstreamID == nil || *grant.UpstreamID != id {
			t.Errorf("应当用指定的上游 #%d，实际 %v", id, grant.UpstreamID)
		}
	})
}
