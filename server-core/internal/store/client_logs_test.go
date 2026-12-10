package store_test

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/cupzz/cncp-server/internal/store"
)

// ===========================================================================
// 客户端日志上传 / 面板查看的存储层（站长 2026-09-26 的要求）
// ===========================================================================
// 这个功能把"用户设备上的诊断信息"搬到了服务端，所以三条契约必须钉死：
//
//  1. 每台设备只留**最新一份**（日志是"当前现场"，不是历史归档）；
//  2. 上传成功要**同时清掉"请求上传"标记** —— 只写日志不清标记，
//     客户端会在每次同步时重复上传同一份日志（站长点了请求之后就一直传）；
//  3. 删得掉（这些是用户设备上的信息，站长看完就该能清）。

func openLogStore(t *testing.T) *store.Store {
	t.Helper()

	handle, err := store.Open(filepath.Join(t.TempDir(), "cncp.db"))
	if err != nil {
		t.Fatalf("打开数据库失败：%v", err)
	}
	t.Cleanup(func() { handle.Close() })

	if err := handle.UpsertAccount(store.Account{
		AccountID: "u@example.com", Email: "u@example.com",
		PasswordHash: "x", Status: "active",
	}); err != nil {
		t.Fatalf("写入账号失败：%v", err)
	}

	return handle
}

func TestClientLogRoundTrip(t *testing.T) {
	handle := openLogStore(t)

	t.Run("默认没有任何日志", func(t *testing.T) {
		logs, err := handle.ClientLogsByAccount("u@example.com")
		if err != nil {
			t.Fatalf("读取失败：%v", err)
		}
		if len(logs) != 0 {
			t.Errorf("新账号不该有客户端日志，实际 %d 条", len(logs))
		}
	})

	t.Run("同一台设备只留最新一份", func(t *testing.T) {
		for _, content := range []string{"第一版日志", "第二版日志（更新）"} {
			if err := handle.SaveClientLog(store.ClientLog{
				AccountID: "u@example.com", DeviceID: "d_1", Platform: "android",
				ClientVersion: "1.3.16", DeviceName: "Moto G", Content: content,
				SizeBytes: int64(len(content)),
			}); err != nil {
				t.Fatalf("保存失败：%v", err)
			}
		}

		logs, err := handle.ClientLogsByAccount("u@example.com")
		if err != nil {
			t.Fatalf("读取失败：%v", err)
		}
		if len(logs) != 1 {
			t.Fatalf("同一台设备应当只有一条，实际 %d 条", len(logs))
		}

		item, err := handle.ClientLog("u@example.com", "d_1")
		if err != nil {
			t.Fatalf("取正文失败：%v", err)
		}
		if item.Content != "第二版日志（更新）" {
			t.Errorf("应当留下最新那一份，实际 %q", item.Content)
		}
		if item.Platform != "android" || item.ClientVersion != "1.3.16" {
			t.Errorf("平台/版本应当一起更新，实际 %q / %q", item.Platform, item.ClientVersion)
		}
	})

	t.Run("列表里不带正文（面板只为了看有哪些设备传过）", func(t *testing.T) {
		logs, err := handle.ClientLogsByAccount("u@example.com")
		if err != nil {
			t.Fatalf("读取失败：%v", err)
		}
		if logs[0].Content != "" {
			t.Error("列表查询不该把几百 KB 的正文一起捞出来")
		}
	})

	t.Run("多台设备各自一行", func(t *testing.T) {
		if err := handle.SaveClientLog(store.ClientLog{
			AccountID: "u@example.com", DeviceID: "d_2", Platform: "windows",
			ClientVersion: "1.3.7", Content: "windows 的日志", SizeBytes: 20,
		}); err != nil {
			t.Fatalf("保存失败：%v", err)
		}

		logs, err := handle.ClientLogsByAccount("u@example.com")
		if err != nil {
			t.Fatalf("列表失败：%v", err)
		}
		if len(logs) != 2 {
			t.Errorf("应当有两台设备，实际 %d", len(logs))
		}
	})

	t.Run("删除单台与整账号", func(t *testing.T) {
		if err := handle.DeleteClientLog("u@example.com", "d_2"); err != nil {
			t.Fatalf("删除失败：%v", err)
		}
		if _, err := handle.ClientLog("u@example.com", "d_2"); err == nil {
			t.Error("删掉之后不该还能取到")
		}
		if err := handle.DeleteClientLog("u@example.com", "d_2"); err == nil {
			t.Error("删除不存在的记录应当报错，而不是静默成功（面板要据此提示）")
		}

		removed, err := handle.DeleteClientLogsForAccount("u@example.com")
		if err != nil {
			t.Fatalf("整账号删除失败：%v", err)
		}
		if removed != 1 {
			t.Errorf("应当删掉剩下那一条，实际 %d", removed)
		}
	})
}

// TestSaveClientLogClearsRequest 是这套逻辑里最容易漏的一条。
//
// 站长点「请求上传」→ 账号上记一个时间戳；客户端传上来之后如果**不清它**，
// 客户端每次 /account 同步都会看到"请上传"，于是一直重复上传同一份日志。
func TestSaveClientLogClearsRequest(t *testing.T) {
	handle := openLogStore(t)

	if err := handle.SetAccountLogRequest("u@example.com", 1700000000); err != nil {
		t.Fatalf("记请求失败：%v", err)
	}

	account, err := handle.FindAccount("u@example.com")
	if err != nil {
		t.Fatalf("读账号失败：%v", err)
	}
	if account.LogRequestAt != 1700000000 {
		t.Fatalf("请求标记应当被记下，实际 %d", account.LogRequestAt)
	}

	if err := handle.SaveClientLog(store.ClientLog{
		AccountID: "u@example.com", DeviceID: "d_1", Content: "日志", SizeBytes: 6,
	}); err != nil {
		t.Fatalf("保存失败：%v", err)
	}

	account, err = handle.FindAccount("u@example.com")
	if err != nil {
		t.Fatalf("读账号失败：%v", err)
	}
	if account.LogRequestAt != 0 {
		t.Errorf("上传成功后必须清掉请求标记，否则客户端会一直重复上传（实际 %d）", account.LogRequestAt)
	}
}

// TestUpsertAccountKeepsLogRequest 与 log_enabled 那条同理：
// 「请求上传」不能因为一次"整条账号 upsert"（注册、迁移、管理命令）被抹掉，
// 否则站长点了请求却永远收不到日志，而且完全找不到原因。
func TestUpsertAccountKeepsLogRequest(t *testing.T) {
	handle := openLogStore(t)

	if err := handle.SetAccountLogRequest("u@example.com", 1700000000); err != nil {
		t.Fatalf("记请求失败：%v", err)
	}

	if err := handle.UpsertAccount(store.Account{
		AccountID: "u@example.com", Email: "u@example.com",
		PasswordHash: "y", Status: "active",
	}); err != nil {
		t.Fatalf("再次写入账号失败：%v", err)
	}

	account, err := handle.FindAccount("u@example.com")
	if err != nil {
		t.Fatalf("读账号失败：%v", err)
	}
	if account.LogRequestAt == 0 {
		t.Error("UpsertAccount 不该把「请求上传」标记冲掉")
	}
	if !strings.Contains(account.PasswordHash, "y") {
		t.Error("其余字段仍然应该被 upsert 覆盖（只保留日志相关两列不动）")
	}
}
