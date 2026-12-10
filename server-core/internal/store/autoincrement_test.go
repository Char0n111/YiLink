package store_test

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/cupzz/cncp-server/internal/store"
)

// ===========================================================================
// id == 0 必须走自增，不能真的存成 rowid 0
// ===========================================================================
// SQLite 的 INTEGER PRIMARY KEY 只在值是 **NULL** 时自增，显式写 0 会存成 0。
//
// 这个坑踩过两次：
//   - `plans`：plan-create 建出来的模板 id 一直是 0，于是 account_plans.plan_id
//     的外键指向一个不存在的模板，套餐与模板的关联整个断掉。
//   - `public_links`：更隐蔽 —— 那条 INSERT 带 `ON CONFLICT(id) DO UPDATE`，
//     于是**第二条 id=0 的链接会覆盖第一条**。站长给两个用户各发一条设密
//     链接，后发的把先发的顶掉，第一个用户点开看到的是别人的账号名。
//     这个是在线上真机测试时撞出来的（新建的链接 id=0）。
//
// 所以每个"新建时 id 留 0"的表都要有一条这样的测试。

func TestUpsertPublicLinkAutoIncrementsID(t *testing.T) {
	handle, err := store.Open(filepath.Join(t.TempDir(), "cncp.db"))
	if err != nil {
		t.Fatalf("打开数据库失败：%v", err)
	}
	defer handle.Close()

	now := time.Now().Unix()

	// 两条都**不带 id**（ID 留 0），模拟"新建两条链接"。
	for _, slug := range []string{"first-slug", "second-slug"} {
		if err := handle.UpsertPublicLink(store.PublicLink{
			Slug: slug, Title: slug, Enabled: true, ServiceStatus: "normal",
			CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatalf("写入 %s 失败：%v", slug, err)
		}
	}

	links, err := handle.AllPublicLinks()
	if err != nil {
		t.Fatalf("列出链接失败：%v", err)
	}

	// 关键断言：两条都在，而且 id 都不是 0。
	if len(links) != 2 {
		t.Fatalf("应有 2 条链接，实际 %d 条 —— 后写的把先写的覆盖了", len(links))
	}

	seen := map[int64]string{}
	for _, link := range links {
		if link.ID == 0 {
			t.Errorf("链接 %s 的 id 是 0 —— 会与下一条新建的链接互相覆盖", link.Slug)
		}
		if previous, duplicated := seen[link.ID]; duplicated {
			t.Errorf("链接 %s 与 %s 的 id 都是 %d", previous, link.Slug, link.ID)
		}
		seen[link.ID] = link.Slug
	}
}

// TestUpsertPublicLinkUpdatesWhenIDSet 确认"带 id 写入"仍然是更新语义。
//
// 修复自增时最容易的过度修正：把带 id 的路径也改成插入，
// 于是每次保存链接都新建一条，列表里堆满重复项。
func TestUpsertPublicLinkUpdatesWhenIDSet(t *testing.T) {
	handle, err := store.Open(filepath.Join(t.TempDir(), "cncp.db"))
	if err != nil {
		t.Fatalf("打开数据库失败：%v", err)
	}
	defer handle.Close()

	now := time.Now().Unix()

	if err := handle.UpsertPublicLink(store.PublicLink{
		Slug: "only-slug", Title: "原标题", Enabled: true,
		ServiceStatus: "normal", CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("写入失败：%v", err)
	}

	link, err := handle.PublicLinkBySlug("only-slug")
	if err != nil {
		t.Fatalf("读取失败：%v", err)
	}

	link.Title = "新标题"
	link.UpdatedAt = now + 10
	if err := handle.UpsertPublicLink(*link); err != nil {
		t.Fatalf("更新失败：%v", err)
	}

	links, err := handle.AllPublicLinks()
	if err != nil {
		t.Fatalf("列出失败：%v", err)
	}
	if len(links) != 1 {
		t.Fatalf("带 id 的写入应是更新而不是新建，实际有 %d 条", len(links))
	}
	if links[0].Title != "新标题" {
		t.Errorf("标题应已更新，实际 %q", links[0].Title)
	}
}

// TestUpsertUpstreamAutoIncrementsID 守住 upstreams 的同类路径。
//
// 现有调用方都会显式给 id，所以这条分支平时走不到 —— 正因为走不到，
// 更需要测试：它是给"下一个调用方"准备的，而那个调用方不会想到
// 自己要小心 id=0。
func TestUpsertUpstreamAutoIncrementsID(t *testing.T) {
	handle, err := store.Open(filepath.Join(t.TempDir(), "cncp.db"))
	if err != nil {
		t.Fatalf("打开数据库失败：%v", err)
	}
	defer handle.Close()

	for _, name := range []string{"线路甲", "线路乙"} {
		if err := handle.UpsertUpstream(store.Upstream{
			Name: name, URL: "https://upstream.example.com/sub?token=" + name,
			Enabled: true, ServiceStatus: "normal",
		}); err != nil {
			t.Fatalf("写入 %s 失败：%v", name, err)
		}
	}

	var count int
	if err := handle.DB().QueryRow(
		`SELECT COUNT(*) FROM upstreams`).Scan(&count); err != nil {
		t.Fatalf("统计失败：%v", err)
	}
	if count != 2 {
		t.Errorf("应有 2 条上游，实际 %d 条 —— 后写的把先写的覆盖了", count)
	}

	// 加密字段也要能正常读回来。
	all, err := handle.AllUpstreams()
	if err != nil {
		t.Fatalf("读取上游失败：%v", err)
	}
	if len(all) == 0 {
		t.Fatal("没有读到任何上游")
	}
	for _, upstream := range all {
		if upstream.URL == "" {
			t.Errorf("上游 #%d 的地址没有解出来", upstream.ID)
		}
		if upstream.ID == 0 {
			t.Errorf("上游 %q 的 id 是 0 —— 会与下一条新建的上游互相覆盖", upstream.Name)
		}
	}
}

// TestUpsertPlanAutoIncrementsID 守住 plans 那条已经修过一次的路径。
func TestUpsertPlanAutoIncrementsID(t *testing.T) {
	handle, err := store.Open(filepath.Join(t.TempDir(), "cncp.db"))
	if err != nil {
		t.Fatalf("打开数据库失败：%v", err)
	}
	defer handle.Close()

	for _, name := range []string{"plan-a", "plan-b"} {
		if err := handle.UpsertPlan(store.Plan{
			Name: name, Title: name, ServiceStatus: "normal",
			DurationDays: 30, DeviceLimit: 2,
		}); err != nil {
			t.Fatalf("写入 %s 失败：%v", name, err)
		}
	}

	var count int
	if err := handle.DB().QueryRow(
		`SELECT COUNT(*) FROM plans WHERE id > 0`).Scan(&count); err != nil {
		t.Fatalf("统计失败：%v", err)
	}
	if count != 2 {
		t.Errorf("应有 2 条 id>0 的套餐模板，实际 %d 条", count)
	}
}
