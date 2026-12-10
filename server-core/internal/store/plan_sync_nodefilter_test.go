package store_test

import (
	"testing"

	"github.com/cupzz/cncp-server/internal/store"
)

// 站长在套餐上换一份「节点筛选模板」之后，所有已分配账号必须跟着换。
//
// account_plans 存的是分配那一刻的快照，不同步的话老用户会一直用旧模板，
// 表现就是"套餐页明明套了模板，客户端节点却没变"。
func TestSyncGrantsCarriesNodeFilter(t *testing.T) {
	data := openTestStore(t)

	filter, err := data.SaveNodeFilter(store.NodeFilter{
		Name:    "只留香港",
		Enabled: true,
	}, []store.NodeFilterRule{{
		UpstreamID: 0,
		Mode:       store.NodeFilterAllow,
		Nodes:      []string{"HK 01"},
	}})
	if err != nil {
		t.Fatalf("建筛选模板失败：%v", err)
	}

	if err := data.UpsertPlan(store.Plan{
		Name:          "sync-filter-plan",
		Title:         "同步筛选模板",
		ServiceStatus: "normal",
		DurationDays:  30,
		DeviceLimit:   1,
		ResetMode:     store.ResetModeNone,
	}); err != nil {
		t.Fatalf("建套餐失败：%v", err)
	}

	saved, err := data.PlanByName("sync-filter-plan")
	if err != nil {
		t.Fatalf("读套餐失败：%v", err)
	}

	const accountID = "sync-filter@example.com"

	// account_plans.account_id 有外键指向 accounts，先把账号建出来。
	if err := data.UpsertAccount(store.Account{
		AccountID: accountID,
		Email:     accountID,
		Status:    "active",
	}); err != nil {
		t.Fatalf("建账号失败：%v", err)
	}

	grant, err := data.GrantPlanFromTemplate(accountID, *saved, store.GrantOptions{})
	if err != nil {
		t.Fatalf("分配套餐失败：%v", err)
	}

	if grant.NodeFilterID != nil {
		t.Fatalf("新分配时套餐没有模板，期望 NodeFilterID 为 nil，实际 %d", *grant.NodeFilterID)
	}

	// 套餐挂上模板后再同步一次。
	saved.NodeFilterID = &filter.ID
	if err := data.UpsertPlan(*saved); err != nil {
		t.Fatalf("保存套餐失败：%v", err)
	}

	result, err := data.SyncGrantsToTemplate(saved.ID, 30, 30, saved.TrafficLimitBytes, 1)
	if err != nil {
		t.Fatalf("同步失败：%v", err)
	}
	if result.Grants != 1 {
		t.Fatalf("期望同步 1 份套餐，实际 %d", result.Grants)
	}

	after, err := data.AccountPlanByGrant(accountID, grant.GrantID)
	if err != nil {
		t.Fatalf("读已分配套餐失败：%v", err)
	}
	if after.NodeFilterID == nil || *after.NodeFilterID != filter.ID {
		t.Fatalf("同步后期望 NodeFilterID=%d，实际 %v", filter.ID, after.NodeFilterID)
	}

	// 再把模板撤掉，已分配的也要跟着清空 —— 否则用户会一直被按旧模板筛。
	clean, err := data.PlanByName("sync-filter-plan")
	if err != nil {
		t.Fatalf("读套餐失败：%v", err)
	}
	clean.NodeFilterID = nil
	if err := data.UpsertPlan(*clean); err != nil {
		t.Fatalf("保存套餐失败：%v", err)
	}

	if _, err := data.SyncGrantsToTemplate(clean.ID, 30, 30, clean.TrafficLimitBytes, 1); err != nil {
		t.Fatalf("二次同步失败：%v", err)
	}

	final, err := data.AccountPlanByGrant(accountID, grant.GrantID)
	if err != nil {
		t.Fatalf("读已分配套餐失败：%v", err)
	}
	if final.NodeFilterID != nil {
		t.Fatalf("撤掉模板后期望 NodeFilterID 为 nil，实际 %d", *final.NodeFilterID)
	}
}
