package store_test

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/cupzz/cncp-server/internal/store"
)

// ===========================================================================
// 套餐模板改动 → 同步已分配用户
// ===========================================================================
// ⚠️ 这条路径**会动真实用户的配额、到期时间和设备状态**，而且不可撤销
// （没有"撤销同步"这种操作）。所以每一个分支都要钉住：
//
//  1. 到期时间按**差值平移**，不是按"分配时间 + 新天数"重算
//  2. 平移之后已经过期的，**夹到当前时间**而不是变成负数（负时间戳
//     在客户端上显示成 1970 年）
//  3. 设备上限 0 = 不限，**绝不能**当成"上限 0"把所有设备全禁掉
//  4. 撤销过的套餐不碰
//  5. 调**大**上限时不禁用任何设备
func TestSyncGrantsToTemplate(t *testing.T) {
	const (
		planID    = int64(1)
		daySecond = int64(86400)
	)

	// 建一个带模板、账号、已分配套餐、若干部件的环境。
	setup := func(t *testing.T, deviceLimit int, expiresAt int64) (*store.Store, string) {
		t.Helper()

		handle, err := store.Open(filepath.Join(t.TempDir(), "cncp.db"))
		if err != nil {
			t.Fatalf("打开数据库失败：%v", err)
		}
		t.Cleanup(func() { handle.Close() })

		if err := handle.UpsertPlan(store.Plan{
			ID: planID, Name: "basic", Title: "基础套餐", ServiceStatus: "normal",
			DurationDays: 30, DeviceLimit: 2, TrafficLimitBytes: 100 << 30,
		}); err != nil {
			t.Fatalf("写入套餐失败：%v", err)
		}

		accountID := "u@example.com"
		if err := handle.UpsertAccount(store.Account{
			AccountID: accountID, Email: accountID, QQ: "12345",
			PasswordHash: "x", Status: "active",
		}); err != nil {
			t.Fatalf("写入账号失败：%v", err)
		}

		return handle, accountID
	}

	grant := func(t *testing.T, handle *store.Store, accountID, grantID string, expiresAt int64) {
		t.Helper()

		now := time.Now().Unix()
		if err := handle.InsertAccountPlan(store.AccountPlan{
			AccountID: accountID, GrantID: grantID, PlanID: int(planID),
			FromPlanTemplate: true, Title: "基础套餐", PlanName: "basic",
			ServiceStatus: "normal", ExpiresAt: expiresAt,
			DeviceLimit: 2, TrafficLimitBytes: 100 << 30, CreatedAt: now,
		}); err != nil {
			t.Fatalf("写入套餐分配失败：%v", err)
		}
	}

	readGrant := func(t *testing.T, handle *store.Store, grantID string) store.AccountPlan {
		t.Helper()

		// AccountPlans 返回账号的全部套餐，这里按 grantID 找那一条。
		plans, err := handle.AccountPlans("u@example.com")
		if err != nil {
			t.Fatalf("读取套餐失败：%v", err)
		}

		for _, plan := range plans {
			if plan.GrantID == grantID {
				return plan
			}
		}

		t.Fatalf("找不到套餐 %s", grantID)

		return store.AccountPlan{}
	}

	t.Run("流量与设备上限直接改成模板值", func(t *testing.T) {
		handle, accountID := setup(t, 2, time.Now().Unix()+30*daySecond)
		grant(t, handle, accountID, "g_one", time.Now().Unix()+30*daySecond)

		result, err := handle.SyncGrantsToTemplate(planID, 30, 30, 50<<30, 5)
		if err != nil {
			t.Fatalf("同步失败：%v", err)
		}
		if result.Grants != 1 {
			t.Errorf("应当同步 1 份，实际 %d", result.Grants)
		}

		after := readGrant(t, handle, "g_one")
		if after.TrafficLimitBytes != 50<<30 {
			t.Errorf("流量应改成 50G，实际 %d", after.TrafficLimitBytes)
		}
		if after.DeviceLimit != 5 {
			t.Errorf("设备上限应改成 5，实际 %d", after.DeviceLimit)
		}
	})

	t.Run("到期时间按天数差值平移", func(t *testing.T) {
		handle, accountID := setup(t, 2, 0)
		original := time.Now().Unix() + 30*daySecond
		grant(t, handle, accountID, "g_one", original)

		// 30 天 → 20 天：每个用户的到期时间**提前 10 天**。
		result, err := handle.SyncGrantsToTemplate(planID, 30, 20, 100<<30, 2)
		if err != nil {
			t.Fatalf("同步失败：%v", err)
		}
		if result.ExpiryShifted != 1 {
			t.Errorf("应当有 1 份的到期时间被平移，实际 %d", result.ExpiryShifted)
		}

		after := readGrant(t, handle, "g_one")
		if after.ExpiresAt != original-10*daySecond {
			t.Errorf("到期时间应提前 10 天（%d），实际 %d", original-10*daySecond, after.ExpiresAt)
		}
	})

	t.Run("天数没变时到期时间不动", func(t *testing.T) {
		handle, accountID := setup(t, 2, 0)
		original := time.Now().Unix() + 30*daySecond
		grant(t, handle, accountID, "g_one", original)

		result, err := handle.SyncGrantsToTemplate(planID, 30, 30, 100<<30, 2)
		if err != nil {
			t.Fatalf("同步失败：%v", err)
		}
		if result.ExpiryShifted != 0 {
			t.Errorf("天数没变时不该平移，实际 %d 份", result.ExpiryShifted)
		}

		if after := readGrant(t, handle, "g_one"); after.ExpiresAt != original {
			t.Errorf("到期时间不该变，实际 %d", after.ExpiresAt)
		}
	})

	t.Run("平移后已经过期的夹到当前时间，不能变成负数", func(t *testing.T) {
		handle, accountID := setup(t, 2, 0)
		// 还剩 1 天，然后把天数减 30 天 —— 平移之后是 29 天前，早过期了。
		grant(t, handle, accountID, "g_one", time.Now().Unix()+1*daySecond)

		if _, err := handle.SyncGrantsToTemplate(planID, 30, 0+1, 100<<30, 2); err != nil {
			t.Fatalf("同步失败：%v", err)
		}

		after := readGrant(t, handle, "g_one")
		if after.ExpiresAt <= 0 {
			t.Fatalf("到期时间变成了非正数（%d）—— 客户端会显示成 1970 年", after.ExpiresAt)
		}
		if after.ExpiresAt > time.Now().Unix()+5 {
			t.Errorf("已经过期的套餐不该被延长，实际 %d", after.ExpiresAt)
		}
	})

	t.Run("不设到期时间（0）的套餐不平移", func(t *testing.T) {
		handle, accountID := setup(t, 2, 0)
		grant(t, handle, accountID, "g_one", 0)

		result, err := handle.SyncGrantsToTemplate(planID, 30, 10, 100<<30, 2)
		if err != nil {
			t.Fatalf("同步失败：%v", err)
		}
		if result.ExpiryShifted != 0 {
			t.Errorf("0 表示不设到期时间，不该平移，实际 %d 份", result.ExpiryShifted)
		}

		if after := readGrant(t, handle, "g_one"); after.ExpiresAt != 0 {
			t.Errorf("不该动它，实际 %d", after.ExpiresAt)
		}
	})

	t.Run("已撤销的套餐不碰", func(t *testing.T) {
		handle, accountID := setup(t, 2, 0)
		grant(t, handle, accountID, "g_revoked", time.Now().Unix()+30*daySecond)

		if err := handle.RevokeAccountPlan(accountID, "g_revoked"); err != nil {
			t.Fatalf("撤销失败：%v", err)
		}

		result, err := handle.SyncGrantsToTemplate(planID, 30, 20, 10<<30, 1)
		if err != nil {
			t.Fatalf("同步失败：%v", err)
		}
		if result.Grants != 0 {
			t.Errorf("撤销过的套餐不该被同步，实际改了 %d 份", result.Grants)
		}
	})

	t.Run("没有已分配用户时是空操作", func(t *testing.T) {
		handle, _ := setup(t, 2, 0)

		result, err := handle.SyncGrantsToTemplate(planID, 30, 20, 10<<30, 1)
		if err != nil {
			t.Fatalf("同步不该报错：%v", err)
		}
		if result.Grants != 0 || len(result.Accounts) != 0 {
			t.Errorf("应当什么都没改，实际 %+v", result)
		}
	})
}

// TestSyncGrantsDisablesExcessDevices 验证设备上限调小后禁用超出的设备。
func TestSyncGrantsDisablesExcessDevices(t *testing.T) {
	const planID = int64(1)

	setup := func(t *testing.T) (*store.Store, string) {
		t.Helper()

		handle, err := store.Open(filepath.Join(t.TempDir(), "cncp.db"))
		if err != nil {
			t.Fatalf("打开数据库失败：%v", err)
		}
		t.Cleanup(func() { handle.Close() })

		if err := handle.UpsertPlan(store.Plan{
			ID: planID, Name: "basic", Title: "基础套餐", ServiceStatus: "normal",
			DurationDays: 30, DeviceLimit: 5, TrafficLimitBytes: 100 << 30,
		}); err != nil {
			t.Fatalf("写入套餐失败：%v", err)
		}

		accountID := "u@example.com"
		if err := handle.UpsertAccount(store.Account{
			AccountID: accountID, Email: accountID, QQ: "12345",
			PasswordHash: "x", Status: "active",
		}); err != nil {
			t.Fatalf("写入账号失败：%v", err)
		}

		now := time.Now().Unix()
		if err := handle.InsertAccountPlan(store.AccountPlan{
			AccountID: accountID, GrantID: "g_one", PlanID: int(planID),
			FromPlanTemplate: true, Title: "基础套餐", PlanName: "basic",
			ServiceStatus: "normal", ExpiresAt: now + 30*86400,
			DeviceLimit: 5, TrafficLimitBytes: 100 << 30, CreatedAt: now,
		}); err != nil {
			t.Fatalf("写入套餐分配失败：%v", err)
		}

		return handle, accountID
	}

	// 建 n 台 active 设备，激活时间依次递增（d1 最早，dn 最新）。
	addDevices := func(t *testing.T, handle *store.Store, accountID string, n int) {
		t.Helper()

		base := time.Now().Unix() - int64(n)*100
		for index := 1; index <= n; index++ {
			activated := base + int64(index)*100
			if err := handle.UpsertDevice(store.Device{
				DeviceID: "d" + string(rune('0'+index)), AccountID: accountID,
				PublicKey: "pk", Status: "active", CreatedAt: activated,
				ActivatedAt: &activated,
			}); err != nil {
				t.Fatalf("写入设备失败：%v", err)
			}
		}
	}

	activeIDs := func(t *testing.T, handle *store.Store, accountID string) []string {
		t.Helper()

		devices, err := handle.DevicesByAccount(accountID)
		if err != nil {
			t.Fatalf("读取设备失败：%v", err)
		}

		var ids []string
		for _, device := range devices {
			if device.Status == "active" {
				ids = append(ids, device.DeviceID)
			}
		}

		return ids
	}

	t.Run("上限调小也不禁用任何设备", func(t *testing.T) {
		// 保存套餐的副作用曾经在这里踢人：模板填 1，该套餐下每个账号
		// 只留 1 台、其余置 blocked。改成"上限只对新设备生效"之后，
		// 已经激活的设备必须原样保留，一台都不能掉。
		handle, accountID := setup(t)
		addDevices(t, handle, accountID, 4)

		result, err := handle.SyncGrantsToTemplate(planID, 30, 30, 100<<30, 2)
		if err != nil {
			t.Fatalf("同步失败：%v", err)
		}

		if result.DevicesDisabled != 0 {
			t.Errorf("同步不该禁用设备，实际禁了 %d 台", result.DevicesDisabled)
		}

		if remaining := activeIDs(t, handle, accountID); len(remaining) != 4 {
			t.Fatalf("4 台设备都应当保留，实际 %v", remaining)
		}

		// 新上限本身仍要写进已分配套餐 —— 只是不当场踢人。
		grants, err := handle.AccountPlans(accountID)
		if err != nil {
			t.Fatalf("读取套餐失败：%v", err)
		}

		found := false
		for _, grant := range grants {
			if grant.DeviceLimit == 2 {
				found = true
			}
		}
		if !found {
			t.Errorf("新上限应当写进已分配套餐，实际未找到 device_limit=2")
		}
	})

	t.Run("上限调大时不禁用任何设备", func(t *testing.T) {
		handle, accountID := setup(t)
		addDevices(t, handle, accountID, 3)

		result, err := handle.SyncGrantsToTemplate(planID, 30, 30, 100<<30, 10)
		if err != nil {
			t.Fatalf("同步失败：%v", err)
		}

		if result.DevicesDisabled != 0 {
			t.Errorf("调大上限不该禁用设备，实际禁了 %d 台", result.DevicesDisabled)
		}
		if len(activeIDs(t, handle, accountID)) != 3 {
			t.Error("设备应当全部保留")
		}
	})

	t.Run("上限改成 0（不限）时一台都不禁", func(t *testing.T) {
		// 这一条是最危险的误操作：把 0 当成"上限 0"会把所有人的设备全禁掉。
		handle, accountID := setup(t)
		addDevices(t, handle, accountID, 4)

		result, err := handle.SyncGrantsToTemplate(planID, 30, 30, 100<<30, 0)
		if err != nil {
			t.Fatalf("同步失败：%v", err)
		}

		if result.DevicesDisabled != 0 {
			t.Fatalf("0 表示不限，不该禁用设备，实际禁了 %d 台", result.DevicesDisabled)
		}
		if len(activeIDs(t, handle, accountID)) != 4 {
			t.Error("设备应当全部保留")
		}
	})

	t.Run("设备数没超标时不禁", func(t *testing.T) {
		handle, accountID := setup(t)
		addDevices(t, handle, accountID, 2)

		result, err := handle.SyncGrantsToTemplate(planID, 30, 30, 100<<30, 3)
		if err != nil {
			t.Fatalf("同步失败：%v", err)
		}

		if result.DevicesDisabled != 0 {
			t.Errorf("没超标不该禁用，实际 %d", result.DevicesDisabled)
		}
	})

	t.Run("已经被禁用的设备不会被重复计数", func(t *testing.T) {
		handle, accountID := setup(t)
		addDevices(t, handle, accountID, 3)

		if err := handle.SetDeviceStatus("d3", "blocked"); err != nil {
			t.Fatalf("手动禁用失败：%v", err)
		}

		// 现在 active 只剩 2 台，上限设成 2 —— 一台都不该再禁。
		result, err := handle.SyncGrantsToTemplate(planID, 30, 30, 100<<30, 2)
		if err != nil {
			t.Fatalf("同步失败：%v", err)
		}

		if result.DevicesDisabled != 0 {
			t.Errorf("已经禁用的不该再算一次，实际 %d", result.DevicesDisabled)
		}
	})
}

// TestSyncGrantsCarriesResetRule 钉住"改模板的流量重置规则要跟着走到已分配用户"。
//
// 这是实际踩到的坑：模板上设了「每月 1 号归零」，已分配的那几百份快照
// 一条都没动，站长以为全站都生效了 —— 而界面只报"已同步 N 份套餐"，
// 那句话里的 N 只算了流量/设备/到期，不含规则。
//
// 更隐蔽的是 traffic_reset_at 这个**绝对时刻**：只改 reset_mode 而不重算它，
// 用户会按旧规则算出来的那个时刻再被清一次（站长改成"每月 1 号"，
// 用户却在 17 号被清）。所以这里同时断言这个时刻也跟着变。
func TestSyncGrantsCarriesResetRule(t *testing.T) {
	const (
		planID    = int64(1)
		daySecond = int64(86400)
	)

	handle, err := store.Open(filepath.Join(t.TempDir(), "cncp.db"))
	if err != nil {
		t.Fatalf("打开数据库失败：%v", err)
	}
	t.Cleanup(func() { handle.Close() })

	plan := store.Plan{
		ID: planID, Name: "basic", Title: "基础套餐", ServiceStatus: "normal",
		DurationDays: 30, DeviceLimit: 2, TrafficLimitBytes: 100 << 30,
		// 模板一开始只有"每月 1 号"。
		ResetMode: store.ResetModeMonthly, ResetDay: 1,
	}
	if err := handle.UpsertPlan(plan); err != nil {
		t.Fatalf("写入套餐失败：%v", err)
	}

	const accountID = "u@example.com"
	if err := handle.UpsertAccount(store.Account{
		AccountID: accountID, Email: accountID, QQ: "12345",
		PasswordHash: "x", Status: "active",
	}); err != nil {
		t.Fatalf("写入账号失败：%v", err)
	}

	const grantID = "g_reset"
	now := time.Now().Unix()
	if err := handle.InsertAccountPlan(store.AccountPlan{
		AccountID: accountID, GrantID: grantID, PlanID: int(planID),
		FromPlanTemplate: true, Title: "基础套餐", PlanName: "basic",
		ServiceStatus: "normal", ExpiresAt: now + 30*daySecond,
		DeviceLimit: 2, TrafficLimitBytes: 100 << 30, CreatedAt: now,
		// 分配的时候模板还没有规则，所以快照是"不重置"。
		ResetMode: store.ResetModeNone,
	}); err != nil {
		t.Fatalf("写入套餐分配失败：%v", err)
	}

	readGrant := func(t *testing.T) store.AccountPlan {
		t.Helper()

		plans, err := handle.AccountPlans(accountID)
		if err != nil {
			t.Fatalf("读取套餐失败：%v", err)
		}

		for _, item := range plans {
			if item.GrantID == grantID {
				return item
			}
		}

		t.Fatalf("找不到套餐 %s", grantID)

		return store.AccountPlan{}
	}

	t.Run("模板改成每天归零", func(t *testing.T) {
		plan.ResetMode = store.ResetModeDaily
		plan.ResetDay = 0
		if err := handle.UpsertPlan(plan); err != nil {
			t.Fatalf("更新套餐失败：%v", err)
		}

		if _, err := handle.SyncGrantsToTemplate(planID, 30, 30, 100<<30, 2); err != nil {
			t.Fatalf("同步失败：%v", err)
		}

		item := readGrant(t)
		if item.ResetMode != store.ResetModeDaily {
			t.Errorf("规则应当同步成 daily，实际 %q", item.ResetMode)
		}
		// 每天归零 = 下一个 00:00，所以一定在未来 24 小时之内。
		if item.TrafficResetAt <= time.Now().Unix() {
			t.Errorf("下次归零时刻应当在未来，实际 %d", item.TrafficResetAt)
		}
		if item.TrafficResetAt > time.Now().Unix()+daySecond+3600 {
			t.Errorf("每天归零不该超过 24 小时，实际 %d", item.TrafficResetAt)
		}
	})

	t.Run("模板改成每月 20 号", func(t *testing.T) {
		plan.ResetMode = store.ResetModeMonthly
		plan.ResetDay = 20
		if err := handle.UpsertPlan(plan); err != nil {
			t.Fatalf("更新套餐失败：%v", err)
		}

		if _, err := handle.SyncGrantsToTemplate(planID, 30, 30, 100<<30, 2); err != nil {
			t.Fatalf("同步失败：%v", err)
		}

		item := readGrant(t)
		if item.ResetMode != store.ResetModeMonthly || item.ResetDay != 20 {
			t.Errorf("规则应当同步成 monthly/20，实际 %q/%d", item.ResetMode, item.ResetDay)
		}

		at := time.Unix(item.TrafficResetAt, 0)
		if at.Day() != 20 || at.Hour() != 0 || at.Minute() != 0 {
			t.Errorf("下次归零应当是 20 号 00:00，实际 %s", at.Format("2006-01-02 15:04"))
		}
		if item.TrafficResetAt <= time.Now().Unix() {
			t.Errorf("下次归零时刻应当在未来，实际 %d", item.TrafficResetAt)
		}
	})

	t.Run("模板改成每 7 天", func(t *testing.T) {
		plan.ResetMode = store.ResetModeInterval
		plan.ResetDay = 0
		plan.ResetIntervalDays = 7
		if err := handle.UpsertPlan(plan); err != nil {
			t.Fatalf("更新套餐失败：%v", err)
		}

		if _, err := handle.SyncGrantsToTemplate(planID, 30, 30, 100<<30, 2); err != nil {
			t.Fatalf("同步失败：%v", err)
		}

		item := readGrant(t)
		if item.ResetMode != store.ResetModeInterval || item.ResetIntervalDays != 7 {
			t.Errorf("规则应当同步成 interval/7，实际 %q/%d", item.ResetMode, item.ResetIntervalDays)
		}

		want := time.Now().Unix() + 7*daySecond
		if diff := item.TrafficResetAt - want; diff > 60 || diff < -60 {
			t.Errorf("下次归零应当约在 7 天后，实际相差 %d 秒", diff)
		}
	})

	t.Run("模板关掉自动重置", func(t *testing.T) {
		plan.ResetMode = store.ResetModeNone
		plan.ResetIntervalDays = 0
		if err := handle.UpsertPlan(plan); err != nil {
			t.Fatalf("更新套餐失败：%v", err)
		}

		if _, err := handle.SyncGrantsToTemplate(planID, 30, 30, 100<<30, 2); err != nil {
			t.Fatalf("同步失败：%v", err)
		}

		item := readGrant(t)
		if item.ResetMode != store.ResetModeNone {
			t.Errorf("规则应当同步成 none，实际 %q", item.ResetMode)
		}
		// 关掉之后这个时刻必须归零：留着旧值的话，ticker 会按旧时刻
		// 再清一次，等于"关了还在重置"。
		if item.TrafficResetAt != 0 {
			t.Errorf("关掉自动重置后 traffic_reset_at 应当归 0，实际 %d", item.TrafficResetAt)
		}
	})
}
