package store_test

import (
	"path/filepath"
	"testing"

	"github.com/cupzz/cncp-server/internal/store"
)

// ===========================================================================
// schema v5 → v6：email_codes 的 purpose 多一个 'register'
// ===========================================================================
// ===========================================================================
// 为什么这一步特别需要测试（而不是只测"新库能建起来"）
// ===========================================================================
// 前面几处迁移要么是 ADD COLUMN（非破坏性），要么是新表（schema.sql 已经
// 建好、只记版本号）。**只有这一步是重建表**：
//
//	SQLite 不能修改 CHECK 约束，只能"建新表 → 拷数据 → 删旧表 → 改名"。
//
// 而"删旧表"这一步是不可逆的：拷贝语句写错（列顺序、漏列）或者中途失败，
// 丢的是真实数据 —— 那些行是用户正在用的验证码，以及更重要的：
// 这张表还承担着**限速**职责（60 秒冷却、每日上限都靠数它）。
// 表被清空的表现是"限速突然全部失效"，而没有任何东西会报错。
//
// 所以这条用例必须：
//  1. 在**真的旧形状**的表上放一行数据
//  2. 走一遍升级
//  3. 确认那行数据一字不差地还在
//  4. 确认新取值 'register' 现在能写进去了
//  5. 确认再开一次不会重复执行（幂等）

// oldEmailCodesDDL 是 v5 时代的 email_codes 定义（purpose 只允许两个值）。
//
// 必须**照抄**当时的样子，包括索引 —— 用它替换掉新库里的表，
// 才能构造出一个真正的"版本 5 的库"。要是偷懒只改个版本号，
// 表还是新形状，那这条用例就什么都没测。
const oldEmailCodesDDL = `
DROP TABLE IF EXISTS email_codes;
CREATE TABLE email_codes (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    email       TEXT NOT NULL,
    purpose     TEXT NOT NULL CHECK (purpose IN ('login', 'reset')),
    code_hash   TEXT NOT NULL,
    attempts    INTEGER NOT NULL DEFAULT 0,
    created_at  INTEGER NOT NULL,
    expires_at  INTEGER NOT NULL,
    consumed_at INTEGER,
    ip          TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_email_codes_lookup
    ON email_codes(email, purpose, created_at);
CREATE INDEX IF NOT EXISTS idx_email_codes_expires ON email_codes(expires_at);
`

func TestSchemaUpgradeAddsRegisterPurpose(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cncp.db")

	// ---- 1) 先建一个当前版本的库，再把它"降级"成 v5 的形状 ----
	handle, err := store.Open(path)
	if err != nil {
		t.Fatalf("建库失败：%v", err)
	}

	if _, err := handle.DB().Exec(oldEmailCodesDDL); err != nil {
		t.Fatalf("替换成 v5 形状的 email_codes 失败：%v", err)
	}

	// 塞一行真实形状的数据：升级之后它必须还在。
	if _, err := handle.DB().Exec(
		`INSERT INTO email_codes (email, purpose, code_hash, attempts, created_at, expires_at, ip)
		 VALUES ('keep@example.com', 'login', 'deadbeef', 3, 1000, 2000, '10.0.0.1')`,
	); err != nil {
		t.Fatalf("写入旧数据失败：%v", err)
	}

	// 版本记录退回 5 —— 模拟"上一个二进制建出来的库"。
	//
	// ⚠️ 只删版本 6 会让版本表变空，而空版本表会被当成**全新库**，
	// 于是升级分支根本不跑（升级测试最经典的一个坑）。
	if _, err := handle.DB().Exec(`DELETE FROM schema_migrations`); err != nil {
		t.Fatalf("清空版本记录失败：%v", err)
	}

	if _, err := handle.DB().Exec(
		`INSERT INTO schema_migrations (version, applied_at, note) VALUES (5, 1000, 'v5')`,
	); err != nil {
		t.Fatalf("写入版本 5 失败：%v", err)
	}

	// 旧形状下 'register' 必须写不进去 —— 否则这条用例根本没构造出旧状态。
	if _, err := handle.DB().Exec(
		`INSERT INTO email_codes (email, purpose, code_hash, created_at, expires_at)
		 VALUES ('probe@example.com', 'register', 'x', 1, 2)`,
	); err == nil {
		t.Fatal("v5 的 CHECK 本该拒绝 purpose='register'，说明测试没有构造出旧形状")
	}

	if err := handle.Close(); err != nil {
		t.Fatalf("关闭失败：%v", err)
	}

	// ---- 2) 重新打开：应当触发 v5 → v6 的迁移 ----
	upgraded, err := store.Open(path)
	if err != nil {
		t.Fatalf("升级失败：%v", err)
	}
	defer upgraded.Close()

	// ---- 3) 旧数据一字不差 ----
	var (
		email     string
		purpose   string
		hash      string
		attempts  int
		createdAt int64
		expiresAt int64
		ip        string
	)

	err = upgraded.DB().QueryRow(
		`SELECT email, purpose, code_hash, attempts, created_at, expires_at, ip
		 FROM email_codes WHERE email = 'keep@example.com'`,
	).Scan(&email, &purpose, &hash, &attempts, &createdAt, &expiresAt, &ip)
	if err != nil {
		t.Fatalf("升级后读不到旧数据（数据可能在重建时丢了）：%v", err)
	}

	if email != "keep@example.com" || purpose != "login" || hash != "deadbeef" ||
		attempts != 3 || createdAt != 1000 || expiresAt != 2000 || ip != "10.0.0.1" {
		t.Errorf("旧行被改动了：%s/%s/%s/%d/%d/%d/%s",
			email, purpose, hash, attempts, createdAt, expiresAt, ip)
	}

	// ---- 4) 新取值现在能写进去了 ----
	if _, err := upgraded.DB().Exec(
		`INSERT INTO email_codes (email, purpose, code_hash, created_at, expires_at)
		 VALUES ('newbie@example.com', 'register', 'abc123', 1, 2)`,
	); err != nil {
		t.Fatalf("升级之后仍然写不进 purpose='register'：%v", err)
	}

	// ---- 5) 索引也要跟着回来（DROP TABLE 会把索引一起删掉）----
	var indexCount int
	if err := upgraded.DB().QueryRow(
		`SELECT COUNT(*) FROM sqlite_master
		 WHERE type = 'index' AND tbl_name = 'email_codes'
		   AND name IN ('idx_email_codes_lookup', 'idx_email_codes_expires')`,
	).Scan(&indexCount); err != nil {
		t.Fatalf("查询索引失败：%v", err)
	}
	if indexCount != 2 {
		t.Errorf("重建后应当有两个索引，实际 %d 个 —— 限速相关的查询会退化成全表扫", indexCount)
	}

	// ---- 6) 版本 6 已经记上了 ----
	//
	// ⚠️ 断言的是"**包含** 6"而不是"等于当前版本"：
	// 这条用例只负责 v5→v6 这一跳，而之后还会加 v7、v8……
	// 写成等于具体数字的话，每加一次 schema 都要回来改这里
	//（第一版就是写成 `!= 6` 失败的）。
	var hasV6 int
	if err := upgraded.DB().QueryRow(
		`SELECT COUNT(*) FROM schema_migrations WHERE version = 6`).Scan(&hasV6); err != nil {
		t.Fatalf("读版本失败：%v", err)
	}
	if hasV6 != 1 {
		t.Error("升级后应当有且只有一个版本 6 的记录")
	}

	var version int
	if err := upgraded.DB().QueryRow(
		`SELECT COALESCE(MAX(version), 0) FROM schema_migrations`).Scan(&version); err != nil {
		t.Fatalf("读版本失败：%v", err)
	}
	if version < 6 {
		t.Errorf("升级后版本应当至少是 6，实际 %d", version)
	}

	// ---- 7) 幂等：再开一次不该重复执行（重复重建会再删一次表）----
	if err := upgraded.Close(); err != nil {
		t.Fatalf("关闭失败：%v", err)
	}

	again, err := store.Open(path)
	if err != nil {
		t.Fatalf("第二次打开失败（迁移不幂等？）：%v", err)
	}
	defer again.Close()

	var rows int
	if err := again.DB().QueryRow(`SELECT COUNT(*) FROM email_codes`).Scan(&rows); err != nil {
		t.Fatalf("第二次打开后查询失败：%v", err)
	}
	if rows != 2 {
		t.Errorf("第二次打开后应当有 2 行，实际 %d —— 迁移被重复执行了", rows)
	}
}
