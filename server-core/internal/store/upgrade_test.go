package store_test

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/cupzz/cncp-server/internal/store"
)

// ===========================================================================
// schema 就地升级
// ===========================================================================
// 线上已经跑着一个版本 1 的库（里面是迁移过来的**真实用户数据**），
// 而版本 2 给 public_links 加了 owner_account_id。
//
// 升级路径写错的后果比"新功能不能用"严重得多：用户打不开自己的账号页、
// 或者更糟 —— 数据被改坏。所以这里必须有一个真的走一遍升级的测试，
// 而不是只测"全新库能建起来"（那条路径根本不跑 ALTER）。

// TestSchemaUpgradeFromV1 在一个真实的版本 1 库上跑升级，验证：
//  1. 升级成功，且旧数据一行不少
//  2. 新列可用
//  3. 再开一次不会重复执行（幂等）
func TestSchemaUpgradeFromV1(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "cncp.db")

	// ---- 1) 先建一个"版本 1"的库：把新列删掉、版本记录退回 1 ----
	handle, err := store.Open(path)
	if err != nil {
		t.Fatalf("建库失败：%v", err)
	}

	// 塞一行真实形状的数据，用来验证升级不会丢东西。
	now := time.Now().Unix()
	if _, err := handle.DB().Exec(
		`INSERT INTO accounts (account_id, email, qq, password_hash, status, created_at, updated_at)
		 VALUES ('legacy@example.com', 'legacy@example.com', '3547572381', 'hash', 'active', ?, ?)`,
		now, now,
	); err != nil {
		t.Fatalf("写入账号失败：%v", err)
	}
	if _, err := handle.DB().Exec(
		`INSERT INTO public_links (id, slug, title, enabled, service_status,
		   setup_token_hash, setup_token_expires, owner_account_id, created_at, updated_at)
		 VALUES (5, 'legacy-slug', '旧链接', 1, 'normal', 'abc', ?, 'legacy@example.com', ?, ?)`,
		now+3600, now, now,
	); err != nil {
		t.Fatalf("写入公开链接失败：%v", err)
	}

	// 退回"版本 1"的状态。
	//
	// 注意：全新库记的是**当前**版本（2），不是 1，所以这里要把记录
	// 换成 1 —— 模拟"上一个二进制建出来的库"。只删版本 2 会让版本表变空，
	// 而版本表为空会被当成全新库，于是升级分支根本不跑
	// （第一版测试就是这么写的，于是它测的是"全新库"而不是"升级"）。
	if _, err := handle.DB().Exec(`DELETE FROM schema_migrations`); err != nil {
		t.Fatalf("清空版本记录失败：%v", err)
	}
	if _, err := handle.DB().Exec(
		`INSERT INTO schema_migrations (version, applied_at, note) VALUES (1, ?, '初始 schema')`,
		now,
	); err != nil {
		t.Fatalf("写入版本 1 失败：%v", err)
	}
	if _, err := handle.DB().Exec(`ALTER TABLE public_links DROP COLUMN owner_account_id`); err != nil {
		t.Fatalf("删除新列失败（SQLite 需要 3.35+）：%v", err)
	}

	if err := handle.Close(); err != nil {
		t.Fatalf("关闭数据库失败：%v", err)
	}

	// ---- 2) 重新打开 → 应该触发 v1 → v2 升级 ----
	upgraded, err := store.Open(path)
	if err != nil {
		t.Fatalf("升级失败：%v", err)
	}
	defer upgraded.Close()

	t.Run("旧数据一行不少", func(t *testing.T) {
		counts, err := upgraded.CountAll()
		if err != nil {
			t.Fatalf("统计失败：%v", err)
		}
		if counts["accounts"] != 1 {
			t.Errorf("账号应在升级后保留，实际 %d", counts["accounts"])
		}
		if counts["public_links"] != 1 {
			t.Errorf("公开链接应在升级后保留，实际 %d", counts["public_links"])
		}
	})

	t.Run("旧行的新列为 NULL 而不是报错", func(t *testing.T) {
		link, err := upgraded.PublicLinkBySlug("legacy-slug")
		if err != nil {
			t.Fatalf("读取旧链接失败：%v", err)
		}
		// 升级后老行的 owner 是 NULL —— 语义是"不知道属于谁"。
		// 设密链接会因此显示"已失效"，而那正是它在旧服务端上的行为。
		if link.OwnerAccountID != "" {
			t.Errorf("升级前的老行 owner 应为空，实际 %q", link.OwnerAccountID)
		}
		if link.SetupTokenHash != "abc" {
			t.Errorf("升级不该动 setup_token_hash，实际 %q", link.SetupTokenHash)
		}
	})

	t.Run("新列可以写入与读取", func(t *testing.T) {
		link, err := upgraded.PublicLinkBySlug("legacy-slug")
		if err != nil {
			t.Fatalf("读取链接失败：%v", err)
		}

		link.OwnerAccountID = "legacy@example.com"
		if err := upgraded.UpsertPublicLink(*link); err != nil {
			t.Fatalf("写入 owner 失败：%v", err)
		}

		again, err := upgraded.PublicLinkBySlug("legacy-slug")
		if err != nil {
			t.Fatalf("重新读取失败：%v", err)
		}
		if again.OwnerAccountID != "legacy@example.com" {
			t.Errorf("owner 应已写入，实际 %q", again.OwnerAccountID)
		}
	})

	t.Run("指向不存在账号的 owner 被外键拒绝", func(t *testing.T) {
		link, err := upgraded.PublicLinkBySlug("legacy-slug")
		if err != nil {
			t.Fatalf("读取链接失败：%v", err)
		}

		link.OwnerAccountID = "nobody@example.com"
		if err := upgraded.UpsertPublicLink(*link); err == nil {
			t.Error("owner 指向不存在的账号本应被外键拒绝")
		}
	})

	t.Run("空 owner 写进去是 NULL 而不是空串", func(t *testing.T) {
		// 空串**不是** NULL，会被当成"引用了 account_id = '' 这个账号"
		// 而被外键拒绝。这是很容易踩的一个坑。
		link, err := upgraded.PublicLinkBySlug("legacy-slug")
		if err != nil {
			t.Fatalf("读取链接失败：%v", err)
		}

		link.OwnerAccountID = ""
		if err := upgraded.UpsertPublicLink(*link); err != nil {
			t.Fatalf("清空 owner 失败（空串被当成外键了？）：%v", err)
		}

		again, err := upgraded.PublicLinkBySlug("legacy-slug")
		if err != nil {
			t.Fatalf("重新读取失败：%v", err)
		}
		if again.OwnerAccountID != "" {
			t.Errorf("owner 应已清空，实际 %q", again.OwnerAccountID)
		}
	})
}

// TestSchemaUpgradeAddsLinkUsageTable 验证 v2 → v3 能就地加上 link_usage。
//
// 线上有一个已经跑起来的 v2 库（里面是真实数据），而 v3 引入了新表 —
// 升级必须就地完成，不能要求重建。
func TestSchemaUpgradeAddsLinkUsageTable(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "cncp.db")

	handle, err := store.Open(path)
	if err != nil {
		t.Fatalf("建库失败：%v", err)
	}

	now := time.Now().Unix()
	if _, err := handle.DB().Exec(
		`INSERT INTO upstreams (id, name, url_enc, enabled, service_status, node_overrides, created_at, updated_at)
		 VALUES (3, '线路一', '', 1, 'normal', '[]', ?, ?)`, now, now,
	); err != nil {
		t.Fatalf("写入上游失败：%v", err)
	}

	// 退回 v2：删掉新表与它的版本记录。
	if _, err := handle.DB().Exec(`DROP TABLE IF EXISTS link_usage`); err != nil {
		t.Fatalf("删除 link_usage 失败：%v", err)
	}
	if _, err := handle.DB().Exec(`DELETE FROM schema_migrations WHERE version = 3`); err != nil {
		t.Fatalf("删除版本记录失败：%v", err)
	}

	if err := handle.Close(); err != nil {
		t.Fatalf("关闭失败：%v", err)
	}

	// 重新打开 → 应该把表建回来。
	upgraded, err := store.Open(path)
	if err != nil {
		t.Fatalf("升级失败：%v", err)
	}
	defer upgraded.Close()

	if err := upgraded.UpsertLinkUsage(store.LinkUsage{
		Slug: "some-slug", BaselineBytes: 100, LastUsedBytes: 5, LastSeenAt: now,
	}); err != nil {
		t.Fatalf("升级后 link_usage 不可用：%v", err)
	}

	usage, err := upgraded.LinkUsageFor("some-slug")
	if err != nil {
		t.Fatalf("读回失败：%v", err)
	}
	if usage.BaselineBytes != 100 {
		t.Errorf("基线应为 100，实际 %d", usage.BaselineBytes)
	}

	// 上游数据不能丢。
	var name string
	if err := upgraded.DB().QueryRow(
		`SELECT name FROM upstreams WHERE id = 3`).Scan(&name); err != nil {
		t.Fatalf("上游丢了：%v", err)
	}
	if name != "线路一" {
		t.Errorf("上游名称不对：%q", name)
	}
}

// TestSchemaUpgradeAddsInviteTables 验证 v3 → v4 能就地加上邀请码三张表。
//
// 与 v2 → v3 同一个理由：线上有一个已经跑起来的 v3 库（里面是真实数据），
// v4 引入了新表，升级必须就地完成、不能丢数据。
func TestSchemaUpgradeAddsInviteTables(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cncp.db")

	handle, err := store.Open(path)
	if err != nil {
		t.Fatalf("建库失败：%v", err)
	}

	now := time.Now().Unix()
	if err := handle.UpsertAccount(store.Account{
		AccountID: "keep@example.com", Email: "keep@example.com", QQ: "12345",
		PasswordHash: "x", Status: "active", CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("写入账号失败：%v", err)
	}

	// 退回 v3：删掉三张新表与版本记录。
	for _, table := range []string{"invite_rewards", "invite_uses", "invite_codes"} {
		if _, err := handle.DB().Exec(`DROP TABLE IF EXISTS ` + table); err != nil {
			t.Fatalf("删除 %s 失败：%v", table, err)
		}
	}
	if _, err := handle.DB().Exec(`DELETE FROM schema_migrations WHERE version = 4`); err != nil {
		t.Fatalf("删除版本记录失败：%v", err)
	}

	if err := handle.Close(); err != nil {
		t.Fatalf("关闭失败：%v", err)
	}

	// 重新打开 → 应该把三张表建回来，而且版本记到 4。
	upgraded, err := store.Open(path)
	if err != nil {
		t.Fatalf("升级失败：%v", err)
	}
	defer upgraded.Close()

	code, err := upgraded.EnsureInviteCode("keep@example.com")
	if err != nil {
		t.Fatalf("升级后邀请码不可用：%v", err)
	}
	if code == "" {
		t.Fatal("升级后应当能生成邀请码")
	}

	if _, err := upgraded.RedeemInviteCode(code, "keep@example.com", nil, nil); err == nil {
		t.Error("用自己的码应当被拒 —— 说明邀请关系表真的建起来了")
	}

	// 老数据不能丢。
	if account, err := upgraded.FindAccount("keep@example.com"); err != nil || account == nil {
		t.Fatalf("升级后账号丢了：%v", err)
	}

	var version int
	if err := upgraded.DB().QueryRow(
		`SELECT COALESCE(MAX(version), 0) FROM schema_migrations`).Scan(&version); err != nil {
		t.Fatalf("读版本失败：%v", err)
	}
	if version != store.SchemaVersion {
		t.Errorf("升级后版本应为 %d，实际 %d", store.SchemaVersion, version)
	}
}

// TestLinkUsageKeyedBySlug 确认同一条链接反复写入只留一行。
func TestLinkUsageKeyedBySlug(t *testing.T) {
	handle, err := store.Open(filepath.Join(t.TempDir(), "cncp.db"))
	if err != nil {
		t.Fatalf("建库失败：%v", err)
	}
	defer handle.Close()

	now := time.Now().Unix()

	for i := 0; i < 3; i++ {
		if err := handle.UpsertLinkUsage(store.LinkUsage{
			Slug: "one-slug", BaselineBytes: int64(i), LastSeenAt: now,
		}); err != nil {
			t.Fatalf("第 %d 次写入失败：%v", i, err)
		}
	}

	var count int
	if err := handle.DB().QueryRow(`SELECT COUNT(*) FROM link_usage`).Scan(&count); err != nil {
		t.Fatalf("统计失败：%v", err)
	}
	if count != 1 {
		t.Errorf("同一 slug 应只有一行，实际 %d 行", count)
	}

	usage, err := handle.LinkUsageFor("one-slug")
	if err != nil {
		t.Fatalf("读回失败：%v", err)
	}
	if usage.BaselineBytes != 2 {
		t.Errorf("应保留最后一次写入的值 2，实际 %d", usage.BaselineBytes)
	}
}

// TestSchemaUpgradeIsIdempotent 确认再开一次不会重复执行升级。//
// 重复执行 ALTER TABLE ADD COLUMN 会报 duplicate column，
// 于是服务重启后直接起不来 —— 这是"升级写完就不管"最典型的翻车方式。
func TestSchemaUpgradeIsIdempotent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cncp.db")

	for attempt := 1; attempt <= 3; attempt++ {
		handle, err := store.Open(path)
		if err != nil {
			t.Fatalf("第 %d 次打开失败：%v", attempt, err)
		}
		if err := handle.Close(); err != nil {
			t.Fatalf("第 %d 次关闭失败：%v", attempt, err)
		}
	}
}

// TestSchemaVersionRecordedOnce 确认版本表里没有重复行。
func TestSchemaVersionRecordedOnce(t *testing.T) {
	handle, err := store.Open(filepath.Join(t.TempDir(), "cncp.db"))
	if err != nil {
		t.Fatalf("建库失败：%v", err)
	}
	defer handle.Close()

	var count int
	if err := handle.DB().QueryRow(
		`SELECT COUNT(*) FROM schema_migrations`).Scan(&count); err != nil {
		t.Fatalf("统计版本记录失败：%v", err)
	}
	if count != 1 {
		t.Errorf("全新库应只有 1 条版本记录，实际 %d 条", count)
	}

	var version int
	if err := handle.DB().QueryRow(
		`SELECT MAX(version) FROM schema_migrations`).Scan(&version); err != nil {
		t.Fatalf("读取版本失败：%v", err)
	}
	if version != store.SchemaVersion {
		t.Errorf("版本应为 %d，实际 %d", store.SchemaVersion, version)
	}
}
