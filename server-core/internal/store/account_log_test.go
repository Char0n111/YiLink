package store_test

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/cupzz/cncp-server/internal/store"
)

// ===========================================================================
// 账号的「允许客户端落盘日志」授权（站长 2026-09 的要求）
// ===========================================================================
// 站长的原话：「把 debug 的日志落盘移植到正式版客户端，但必须在服务端面板里
// 设置已授权的账号才能日志落盘」。也就是这一列（accounts.log_enabled）是
// **唯一**的授权来源，所以它必须满足三件事：
//
//  1. 默认关（谁都不许凭空在用户手机上留日志）；
//  2. 能开关，并且读回来一致（面板与客户端都靠它）；
//  3. **不会被别的写入顺手冲掉** —— 这一条最容易漏，后果是
//     "站长明明开了，过几天又变回关"，而且完全找不到原因。

func openAccountStore(t *testing.T) *store.Store {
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

	return handle
}

func TestAccountLogEnabledRoundTrip(t *testing.T) {
	handle := openAccountStore(t)

	t.Run("默认是关的", func(t *testing.T) {
		account, err := handle.FindAccount("u@example.com")
		if err != nil {
			t.Fatalf("读取账号失败：%v", err)
		}
		if account.LogEnabled {
			t.Error("新账号默认不该被允许落盘日志 —— 默认开等于所有人都在被收集日志")
		}
	})

	t.Run("开了之后按账号与按邮箱都读得到", func(t *testing.T) {
		if err := handle.SetAccountLogEnabled("u@example.com", true); err != nil {
			t.Fatalf("开启失败：%v", err)
		}

		byID, err := handle.FindAccount("u@example.com")
		if err != nil {
			t.Fatalf("读取账号失败：%v", err)
		}
		if !byID.LogEnabled {
			t.Error("按账号标识读回来应当是开着的")
		}

		// 登录走的是 FindAccountByEmail（面板里可能是邮箱、历史账号可能是 QQ）
		byEmail, err := handle.FindAccountByEmail("u@example.com")
		if err != nil {
			t.Fatalf("按邮箱读取账号失败：%v", err)
		}
		if !byEmail.LogEnabled {
			t.Error("按邮箱读回来也应当是开着的 —— 登录路径用的是这个查询")
		}

		// 列表页（管理端）同样要带上，否则站长看不出谁开着
		list, err := handle.ListAccountsFiltered(store.AccountListFilter{})
		if err != nil {
			t.Fatalf("读取账号列表失败：%v", err)
		}
		if len(list) != 1 || !list[0].LogEnabled {
			t.Errorf("管理端列表应当带上日志授权，实际 %+v", list)
		}
	})

	t.Run("关掉之后立刻变回不许", func(t *testing.T) {
		if err := handle.SetAccountLogEnabled("u@example.com", true); err != nil {
			t.Fatalf("开启失败：%v", err)
		}
		if err := handle.SetAccountLogEnabled("u@example.com", false); err != nil {
			t.Fatalf("关闭失败：%v", err)
		}

		account, err := handle.FindAccount("u@example.com")
		if err != nil {
			t.Fatalf("读取账号失败：%v", err)
		}
		if account.LogEnabled {
			t.Error("关掉之后不该还是开着的")
		}
	})

	t.Run("账号不存在时报找不到", func(t *testing.T) {
		if err := handle.SetAccountLogEnabled("nobody@example.com", true); err == nil {
			t.Error("给不存在的账号授权应当报错，而不是静默成功")
		}
	})
}

// TestUpsertAccountKeepsLogAuthorization 是这套东西里**最关键**的一条。
//
// UpsertAccount 是"整条账号写一遍"的入口，注册、迁移、管理命令都走它。
// 如果它的 ON CONFLICT 分支把 log_enabled 也覆盖了，那么任何一次这种写入
// 都会把站长开的授权悄悄关掉 —— 现象是"我明明开了日志，过几天又没了"，
// 而 root cause 藏在一个跟日志毫无关系的注册/迁移代码里。
func TestUpsertAccountKeepsLogAuthorization(t *testing.T) {
	handle := openAccountStore(t)

	if err := handle.SetAccountLogEnabled("u@example.com", true); err != nil {
		t.Fatalf("开启失败：%v", err)
	}

	// 模拟一次"整条账号 upsert"：调用方构造的 Account 里 LogEnabled 是零值 false。
	if err := handle.UpsertAccount(store.Account{
		AccountID: "u@example.com", Email: "u@example.com", QQ: "12345",
		PasswordHash: "y", Status: "active",
	}); err != nil {
		t.Fatalf("再次写入账号失败：%v", err)
	}

	account, err := handle.FindAccount("u@example.com")
	if err != nil {
		t.Fatalf("读取账号失败：%v", err)
	}
	if !account.LogEnabled {
		t.Error("UpsertAccount 不该把站长开的日志授权冲掉（它有自己的入口 SetAccountLogEnabled）")
	}
	if account.PasswordHash != "y" {
		t.Error("其余字段仍然应该被 upsert 覆盖（只保留 log_enabled 不动）")
	}
}

// TestSchemaUpgradeAddsAccountLogColumn 走一遍 v12 → v13 的真实升级：
// 老库里没有这一列，升级后必须出现，且老行取默认值 0（= 不许落盘）。
func TestSchemaUpgradeAddsAccountLogColumn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cncp.db")

	handle, err := store.Open(path)
	if err != nil {
		t.Fatalf("建库失败：%v", err)
	}

	now := time.Now().Unix()
	if _, err := handle.DB().Exec(
		`INSERT INTO accounts (account_id, email, qq, password_hash, status, created_at, updated_at)
		 VALUES ('legacy@example.com', 'legacy@example.com', '3547572381', 'hash', 'active', ?, ?)`,
		now, now,
	); err != nil {
		t.Fatalf("写入账号失败：%v", err)
	}

	// 退回"版本 12 的库"：删掉新列 + 把版本记录改成 12
	// （只删版本会让版本表变空 = 被当成全新库，那样升级分支根本不跑）。
	if _, err := handle.DB().Exec(`ALTER TABLE accounts DROP COLUMN log_enabled`); err != nil {
		t.Fatalf("删除新列失败（SQLite 需要 3.35+）：%v", err)
	}
	if _, err := handle.DB().Exec(`DELETE FROM schema_migrations`); err != nil {
		t.Fatalf("清空版本记录失败：%v", err)
	}
	if _, err := handle.DB().Exec(
		`INSERT INTO schema_migrations (version, applied_at, note) VALUES (12, ?, 'speedtest')`,
		now,
	); err != nil {
		t.Fatalf("写入版本 12 失败：%v", err)
	}

	if err := handle.Close(); err != nil {
		t.Fatalf("关闭数据库失败：%v", err)
	}

	upgraded, err := store.Open(path)
	if err != nil {
		t.Fatalf("升级失败：%v", err)
	}
	defer upgraded.Close()

	account, err := upgraded.FindAccount("legacy@example.com")
	if err != nil {
		t.Fatalf("升级后读取老账号失败：%v", err)
	}
	if account.LogEnabled {
		t.Error("老库升级上来的账号必须默认**不**落盘日志")
	}
	// 而且老账号仍然能被正常授权
	if err := upgraded.SetAccountLogEnabled("legacy@example.com", true); err != nil {
		t.Fatalf("升级后授权失败：%v", err)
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
