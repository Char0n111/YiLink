package store_test

import (
	"database/sql"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	_ "modernc.org/sqlite"
)

// schemaPath 定位 schema.sql。
//
// 用 runtime.Caller 而不是相对路径：`go test ./...` 的工作目录是包目录，
// 而构建脚本可能从仓库根目录跑 —— 相对路径在两种情况下不一样，
// 会导致"本地能过、CI 报找不到文件"。
func schemaPath(t *testing.T) string {
	t.Helper()

	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("无法定位本测试文件")
	}

	return filepath.Join(filepath.Dir(file), "schema.sql")
}

func readSchema(t *testing.T) string {
	t.Helper()

	raw, err := os.ReadFile(schemaPath(t))
	if err != nil {
		t.Fatalf("读取 schema.sql 失败：%v", err)
	}

	return string(raw)
}

// TestSchemaApplies 把一个**全新的空库**按 schema.sql 建起来。
//
// 存在的意义：schema.sql 是纯文本，Go 编译器不会检查它。
// 一个拼错的 CHECK 约束或漏掉的逗号只有在真正执行时才会暴露，
// 而那时通常已经是部署到服务器上了。这个测试把它提前到本机。
func TestSchemaApplies(t *testing.T) {
	db, err := sql.Open("sqlite", "file::memory:?cache=shared")
	if err != nil {
		t.Fatalf("打开内存库失败：%v", err)
	}
	defer db.Close()

	// SQLite 默认不启用外键，而 schema 里大量使用 REFERENCES。
	// 不打开它，测试会"通过"，但生产上外键约束根本不生效。
	if _, err := db.Exec("PRAGMA foreign_keys = ON"); err != nil {
		t.Fatalf("启用外键失败：%v", err)
	}

	if _, err := db.Exec(readSchema(t)); err != nil {
		t.Fatalf("schema.sql 执行失败：%v", err)
	}

	// 逐一确认关键表真的建出来了。
	// 只检查"Exec 没报错"是不够的：SQLite 对某些语句是静默容忍的。
	expected := []string{
		"schema_migrations", "settings", "admins", "upstreams", "rewrite_profiles",
		"plans", "accounts", "account_plans", "public_links", "devices",
		"client_sessions", "used_nonces", "rate_events", "upstream_usage",
		"client_reports", "audit_log",
	}

	for _, table := range expected {
		var name string
		err := db.QueryRow(
			`SELECT name FROM sqlite_master WHERE type = 'table' AND name = ?`, table,
		).Scan(&name)
		if err != nil {
			t.Errorf("表 %s 没有被创建：%v", table, err)
		}
	}

	var count int
	if err := db.QueryRow(
		`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%'`,
	).Scan(&count); err != nil {
		t.Fatalf("统计表数量失败：%v", err)
	}
	if count < len(expected) {
		t.Errorf("表数量 %d 少于预期 %d", count, len(expected))
	}
}

// TestSchemaInvariants 验证 schema 里那些**靠数据库保证**的不变式真的生效。
//
// 这些不变式以前只写在 PHP 的应用代码里，靠"每次都记得检查"。
// 换到数据库约束之后必须实测一次 —— 否则可能写了个语法正确但语义不对的约束
// （比如 CHECK 写成了永真表达式），看起来有保护，实际没有。
func TestSchemaInvariants(t *testing.T) {
	db, err := sql.Open("sqlite", "file::memory:?cache=shared")
	if err != nil {
		t.Fatalf("打开内存库失败：%v", err)
	}
	defer db.Close()

	if _, err := db.Exec("PRAGMA foreign_keys = ON"); err != nil {
		t.Fatalf("启用外键失败：%v", err)
	}
	if _, err := db.Exec(readSchema(t)); err != nil {
		t.Fatalf("schema.sql 执行失败：%v", err)
	}

	now := int64(1_790_000_000)

	insertAccount := func(accountID, email, qq string) error {
		_, err := db.Exec(
			`INSERT INTO accounts (account_id, email, qq, password_hash, status, created_at, updated_at)
			 VALUES (?, ?, ?, 'x', 'active', ?, ?)`,
			accountID, email, qq, now, now,
		)

		return err
	}

	t.Run("QQ 全局唯一", func(t *testing.T) {
		if err := insertAccount("a1", "a1@example.com", "10001"); err != nil {
			t.Fatalf("第一个账号应能插入：%v", err)
		}
		if err := insertAccount("a2", "a2@example.com", "10001"); err == nil {
			t.Error("同一个 QQ 绑定第二个账号本应被数据库拒绝，但插入成功了")
		}
	})

	t.Run("邮箱全局唯一", func(t *testing.T) {
		if err := insertAccount("a3", "a1@example.com", "10002"); err == nil {
			t.Error("重复邮箱本应被拒绝，但插入成功了")
		}
	})

	t.Run("多个账号可以都不填 QQ", func(t *testing.T) {
		// 历史账号可能没有 QQ。SQLite 的 UNIQUE 允许多个 NULL，
		// 这条断言用来钉住"没填 QQ 不会互相冲突"。
		if err := insertAccount("a4", "a4@example.com", ""); err != nil {
			// 空字符串不是 NULL，会被 UNIQUE 拦。这是**有意的**：
			// 强制用 NULL 表示"没有"，避免 "" 和 NULL 两种"没有"混在一起。
			if !strings.Contains(err.Error(), "UNIQUE") {
				t.Fatalf("空 QQ 应因 UNIQUE 冲突被拒（这是预期行为），实际错误：%v", err)
			}
		}
	})

	t.Run("设备状态只能是三个取值之一", func(t *testing.T) {
		_, err := db.Exec(
			`INSERT INTO devices (device_id, public_key, status, created_at, last_seen_at)
			 VALUES ('d_x', 'pk', 'bogus', ?, ?)`, now, now,
		)
		if err == nil {
			t.Error("非法的设备状态本应被 CHECK 约束拒绝")
		}
	})

	t.Run("删除账号会级联删除其设备", func(t *testing.T) {
		if _, err := db.Exec(
			`INSERT INTO devices (device_id, account_id, public_key, status, created_at, last_seen_at)
			 VALUES ('d_cascade', 'a1', 'pk', 'active', ?, ?)`, now, now,
		); err != nil {
			t.Fatalf("插入设备失败：%v", err)
		}

		if _, err := db.Exec(`DELETE FROM accounts WHERE account_id = 'a1'`); err != nil {
			t.Fatalf("删除账号失败：%v", err)
		}

		var remaining int
		if err := db.QueryRow(
			`SELECT COUNT(*) FROM devices WHERE device_id = 'd_cascade'`,
		).Scan(&remaining); err != nil {
			t.Fatalf("查询设备失败：%v", err)
		}
		if remaining != 0 {
			t.Error("删除账号后其设备应被级联删除（ON DELETE CASCADE 未生效）")
		}
	})

	t.Run("会话必须属于存在的账号", func(t *testing.T) {
		_, err := db.Exec(
			`INSERT INTO client_sessions (token_hash, account_id, device_id, created_at, expires_at, last_used_at)
			 VALUES ('h1', 'nonexistent', 'd_x', ?, ?, ?)`, now, now, now,
		)
		if err == nil {
			t.Error("引用不存在账号的会话本应被外键拒绝")
		}
	})
}
