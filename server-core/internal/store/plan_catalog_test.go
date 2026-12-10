package store_test

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/cupzz/cncp-server/internal/store"
)

// ===========================================================================
// 套餐目录：筛选 / 排序 / 旧库迁移
// ===========================================================================
// 契约见 docs/套餐页-服务端套餐目录.md。三件事决定了客户端看到什么：
//
//	Listed=true 才出现（后台建了没勾上架 = 客户端看不到）
//	sort_order 小的在前，相同再按 id 升序
//	老库升级后三列必须全是 0（默认不上架），否则"一升级用户就看到一堆内部模板"

// TestListStorefrontPlansFiltersAndSorts 钉住筛选与排序。
func TestListStorefrontPlansFiltersAndSorts(t *testing.T) {
	data, err := store.Open(filepath.Join(t.TempDir(), "cncp.db"))
	if err != nil {
		t.Fatalf("打开数据库失败：%v", err)
	}
	defer data.Close()

	// 故意打乱插入顺序，并且让 sort_order 有重复（并列时按 id 升序）
	mustUpsertPlan(t, data, store.Plan{
		Name: "later", Title: "后上架", Listed: true, SortOrder: 30, PriceCents: 1990,
	})
	mustUpsertPlan(t, data, store.Plan{
		Name: "hidden", Title: "不上架", Listed: false, SortOrder: 0,
	})
	mustUpsertPlan(t, data, store.Plan{
		Name: "first", Title: "最前", Listed: true, SortOrder: 10, PriceCents: 990,
	})
	mustUpsertPlan(t, data, store.Plan{
		Name: "tie-a", Title: "并列 A", Listed: true, SortOrder: 20,
	})
	mustUpsertPlan(t, data, store.Plan{
		Name: "tie-b", Title: "并列 B", Listed: true, SortOrder: 20,
	})

	plans, err := data.ListStorefrontPlans()
	if err != nil {
		t.Fatalf("读取套餐目录失败：%v", err)
	}

	names := make([]string, 0, len(plans))
	for _, plan := range plans {
		names = append(names, plan.Name)
	}

	want := []string{"first", "tie-a", "tie-b", "later"}
	if len(names) != len(want) {
		t.Fatalf("上架套餐应有 %d 条（%v），实际 %d 条：%v", len(want), want, len(names), names)
	}
	for index := range want {
		if names[index] != want[index] {
			t.Errorf("第 %d 条是 %q，期望 %q（完整顺序 %v）", index+1, names[index], want[index], names)
		}
	}

	// 没上架的那条必须**完全**不出现
	for _, plan := range plans {
		if plan.Name == "hidden" {
			t.Error("listed=false 的套餐不该出现在客户端目录里")
		}
	}

	// 价格与排序要真的读回来（不是永远 0）
	if plans[0].PriceCents != 990 {
		t.Errorf("价格应为 990 分，实际 %d", plans[0].PriceCents)
	}
	if plans[0].SortOrder != 10 {
		t.Errorf("排序应为 10，实际 %d", plans[0].SortOrder)
	}
	if !plans[0].Listed {
		t.Error("listed=1 的行读回来应当是可上架状态")
	}
}

// TestListStorefrontPlansReturnsEmptyNotNil：空目录要能序列化成 `[]`。
//
// Go 的 nil 切片序列化成 JSON 是 `null`，而契约要求 `plans: []`。
// 客户端（Windows 是强类型反序列化）对 null 数组的处理与空数组未必一致。
func TestListStorefrontPlansReturnsEmptyNotNil(t *testing.T) {
	data, err := store.Open(filepath.Join(t.TempDir(), "cncp.db"))
	if err != nil {
		t.Fatalf("打开数据库失败：%v", err)
	}
	defer data.Close()

	plans, err := data.ListStorefrontPlans()
	if err != nil {
		t.Fatalf("读取套餐目录失败：%v", err)
	}
	if plans == nil {
		t.Fatal("没有上架套餐时应返回空切片，而不是 nil（nil 会序列化成 null）")
	}
	if len(plans) != 0 {
		t.Errorf("新库不该有上架套餐，实际 %d 条", len(plans))
	}
}

// TestPlansDefaultToNotListed：后台/命令行**不传**这三项时必须是"不上架"。
//
// 默认上架是危险的：模板在这之前只是内部配置（标题可能写着"测试"），
// 一旦默认上架，升级完用户就看到一堆不该卖的东西。
func TestPlansDefaultToNotListed(t *testing.T) {
	data, err := store.Open(filepath.Join(t.TempDir(), "cncp.db"))
	if err != nil {
		t.Fatalf("打开数据库失败：%v", err)
	}
	defer data.Close()

	mustUpsertPlan(t, data, store.Plan{Name: "plain", Title: "不传目录字段"})

	plan, err := data.PlanByName("plain")
	if err != nil {
		t.Fatalf("读取套餐失败：%v", err)
	}
	if plan.PriceCents != 0 {
		t.Errorf("默认价格应为 0（不标价），实际 %d", plan.PriceCents)
	}
	if plan.Listed {
		t.Error("默认不该上架（客户端不该看到它）")
	}
	if plan.SortOrder != 0 {
		t.Errorf("默认排序应为 0，实际 %d", plan.SortOrder)
	}
}

// ===========================================================================
// 旧库迁移：已有库加上三列
// ===========================================================================
// 线上跑着的是**已经存在**的库：schema.sql 里的 CREATE TABLE IF NOT EXISTS
// 对它没有任何作用，只有 ensureSchema 里的 ALTER 能让它多出这三列。
//
// 所以这条测试真的把三列**删掉**、把版本退回 14，再打开一次 ——
// 模拟"上一个二进制建出来的库"。

func TestSchemaUpgradeAddsPlanCatalogColumns(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cncp.db")

	handle, err := store.Open(path)
	if err != nil {
		t.Fatalf("建库失败：%v", err)
	}

	// 一条"老版本"的套餐：只有老字段有值。
	now := time.Now().Unix()
	if _, err := handle.DB().Exec(
		`INSERT INTO plans (id, name, title, service_status, duration_days, device_limit,
		                    traffic_limit_bytes, created_at, updated_at)
		 VALUES (7, 'legacy', '老套餐', 'normal', 30, 2, 107374182400, ?, ?)`,
		now, now,
	); err != nil {
		t.Fatalf("写入老套餐失败：%v", err)
	}

	// 退回 v14：把三列删掉（SQLite 3.35+ 支持 DROP COLUMN），
	// 并把版本记录**换成 14**。
	//
	// ⚠️ 只能"删 15 再插 14"，不能只删 15：版本表为空会被当成**全新库**，
	// 于是升级分支根本不跑（upgrade_test.go 里记过同一个坑）。
	for _, column := range []string{"price_cents", "listed", "sort_order"} {
		if _, err := handle.DB().Exec(`ALTER TABLE plans DROP COLUMN ` + column); err != nil {
			t.Fatalf("删除列 %s 失败（SQLite 需要 3.35+）：%v", column, err)
		}
	}
	if _, err := handle.DB().Exec(`DELETE FROM schema_migrations`); err != nil {
		t.Fatalf("清空版本记录失败：%v", err)
	}
	if _, err := handle.DB().Exec(
		`INSERT INTO schema_migrations (version, applied_at, note) VALUES (14, ?, '上一版')`,
		now,
	); err != nil {
		t.Fatalf("写入版本 14 失败：%v", err)
	}

	if err := handle.Close(); err != nil {
		t.Fatalf("关闭失败：%v", err)
	}

	// ---- 重新打开 → 触发 v14 → v15 升级 ----
	upgraded, err := store.Open(path)
	if err != nil {
		t.Fatalf("升级失败：%v", err)
	}
	defer upgraded.Close()

	t.Run("老数据一行不少", func(t *testing.T) {
		counts, err := upgraded.CountAll()
		if err != nil {
			t.Fatalf("统计失败：%v", err)
		}
		if counts["plans"] != 1 {
			t.Errorf("套餐应在升级后保留，实际 %d 条", counts["plans"])
		}
	})

	t.Run("三列真的加上了", func(t *testing.T) {
		for _, column := range []string{"price_cents", "listed", "sort_order"} {
			var count int
			if err := upgraded.DB().QueryRow(
				`SELECT COUNT(*) FROM pragma_table_info('plans') WHERE name = ?`, column,
			).Scan(&count); err != nil {
				t.Fatalf("检查列 %s 失败：%v", column, err)
			}
			if count != 1 {
				t.Errorf("升级后 plans 应当有 %s 列", column)
			}
		}
	})

	t.Run("已有套餐三列全是 0（默认不上架）", func(t *testing.T) {
		plan, err := upgraded.PlanByName("legacy")
		if err != nil {
			t.Fatalf("读取老套餐失败：%v", err)
		}
		if plan.PriceCents != 0 {
			t.Errorf("老套餐的 price_cents 应为 0，实际 %d", plan.PriceCents)
		}
		if plan.Listed {
			t.Error("老套餐升级后**不该**自动上架 —— 默认值必须是「未上架」")
		}
		if plan.SortOrder != 0 {
			t.Errorf("老套餐的 sort_order 应为 0，实际 %d", plan.SortOrder)
		}

		// 老字段不能被迁移动到
		if plan.Title != "老套餐" || plan.DurationDays != 30 || plan.TrafficLimitBytes != 107374182400 {
			t.Errorf("升级不该改动老字段，实际 %+v", plan)
		}
	})

	t.Run("升级后老套餐不出现在客户端目录", func(t *testing.T) {
		plans, err := upgraded.ListStorefrontPlans()
		if err != nil {
			t.Fatalf("读取套餐目录失败：%v", err)
		}
		if len(plans) != 0 {
			t.Errorf("老套餐默认不上架，目录应为空，实际 %d 条", len(plans))
		}
	})

	t.Run("升级后能写入这三列", func(t *testing.T) {
		plan, err := upgraded.PlanByName("legacy")
		if err != nil {
			t.Fatalf("读取老套餐失败：%v", err)
		}

		plan.PriceCents = 990
		plan.Listed = true
		plan.SortOrder = 10
		if err := upgraded.UpsertPlan(*plan); err != nil {
			t.Fatalf("写入三列失败：%v", err)
		}

		again, err := upgraded.PlanByName("legacy")
		if err != nil {
			t.Fatalf("重新读取失败：%v", err)
		}
		if again.PriceCents != 990 || !again.Listed || again.SortOrder != 10 {
			t.Errorf("三列没有存进去：%+v", again)
		}

		listed, err := upgraded.ListStorefrontPlans()
		if err != nil {
			t.Fatalf("读取套餐目录失败：%v", err)
		}
		if len(listed) != 1 || listed[0].Name != "legacy" {
			t.Errorf("上架后应当出现在目录里，实际 %+v", listed)
		}
	})

	t.Run("版本号记到当前值", func(t *testing.T) {
		var version int
		if err := upgraded.DB().QueryRow(
			`SELECT COALESCE(MAX(version), 0) FROM schema_migrations`).Scan(&version); err != nil {
			t.Fatalf("读版本失败：%v", err)
		}
		if version != store.SchemaVersion {
			t.Errorf("升级后版本应为 %d，实际 %d", store.SchemaVersion, version)
		}
	})
}

// mustUpsertPlan 写一条套餐模板，失败即终止。
func mustUpsertPlan(t *testing.T, data *store.Store, plan store.Plan) {
	t.Helper()

	if err := data.UpsertPlan(plan); err != nil {
		t.Fatalf("写入套餐 %q 失败：%v", plan.Name, err)
	}
}
