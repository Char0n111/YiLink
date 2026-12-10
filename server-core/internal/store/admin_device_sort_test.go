package store_test

import (
	"path/filepath"
	"testing"

	"github.com/cupzz/cncp-server/internal/store"
)

// ===========================================================================
// 设备列表的筛选与排序（后台「设备」页）
// ===========================================================================
// 与账号列表同一套规矩：排序键必须过白名单（防注入），脏值回默认。
// 之前设备列表只有筛选没有排序 —— 长列表找一台设备只能靠肉眼扫。

func openDeviceStore(t *testing.T) *store.Store {
	t.Helper()

	handle, err := store.Open(filepath.Join(t.TempDir(), "cncp.db"))
	if err != nil {
		t.Fatalf("打开数据库失败：%v", err)
	}
	t.Cleanup(func() { handle.Close() })

	return handle
}

func TestValidDeviceSortKey(t *testing.T) {
	for _, key := range []string{"last_seen_at", "created_at", "device_id", "account_id", "status"} {
		if !store.ValidDeviceSortKey(key) {
			t.Errorf("%q 应当是合法的排序键", key)
		}
	}
	for _, key := range []string{"", "name; DROP TABLE devices", "last_seen_at DESC", "1"} {
		if store.ValidDeviceSortKey(key) {
			t.Errorf("%q 不该被当成合法排序键", key)
		}
	}
}

func TestAllDevicesFilteredSortAndFilter(t *testing.T) {
	handle := openDeviceStore(t)

	// device.account_id 有指向 accounts 的外键，先把两个属主账号建出来。
	for _, accountID := range []string{"a@example.com", "b@example.com"} {
		if err := handle.UpsertAccount(store.Account{
			AccountID: accountID, Email: accountID,
			PasswordHash: "x", Status: "active",
		}); err != nil {
			t.Fatalf("写入账号失败：%v", err)
		}
	}

	devices := []store.Device{
		{DeviceID: "d_c", AccountID: "b@example.com", Status: "active",
			CreatedAt: 300, LastSeenAt: 300},
		{DeviceID: "d_a", AccountID: "a@example.com", Status: "pending",
			CreatedAt: 100, LastSeenAt: 100},
		{DeviceID: "d_b", AccountID: "a@example.com", Status: "blocked",
			CreatedAt: 200, LastSeenAt: 200},
	}
	for _, device := range devices {
		if err := handle.UpsertDevice(device); err != nil {
			t.Fatalf("写入设备失败：%v", err)
		}
	}

	t.Run("默认按最近出现倒序", func(t *testing.T) {
		list, err := handle.AllDevicesFiltered("", "", "", false)
		if err != nil {
			t.Fatalf("读取设备失败：%v", err)
		}
		if len(list) != 3 || list[0].DeviceID != "d_c" {
			t.Errorf("应当按 last_seen_at 倒序，实际 %+v", list)
		}
	})

	t.Run("按设备 ID 升序", func(t *testing.T) {
		list, err := handle.AllDevicesFiltered("", "", "device_id", true)
		if err != nil {
			t.Fatalf("读取设备失败：%v", err)
		}
		if list[0].DeviceID != "d_a" || list[2].DeviceID != "d_c" {
			t.Errorf("应当按 device_id 升序，实际 %+v", list)
		}
	})

	t.Run("非法排序键回退默认而不是报错", func(t *testing.T) {
		list, err := handle.AllDevicesFiltered("", "", "name; DROP TABLE devices", false)
		if err != nil {
			t.Fatalf("非法排序键不该报错：%v", err)
		}
		if len(list) != 3 || list[0].DeviceID != "d_c" {
			t.Errorf("应当回退到 last_seen_at 倒序，实际 %+v", list)
		}
	})

	t.Run("状态筛选仍然生效", func(t *testing.T) {
		list, err := handle.AllDevicesFiltered("", "active", "", false)
		if err != nil {
			t.Fatalf("读取设备失败：%v", err)
		}
		if len(list) != 1 || list[0].DeviceID != "d_c" {
			t.Errorf("只应当剩一台已激活设备，实际 %+v", list)
		}
	})
}

func TestBatchCountsByAccount(t *testing.T) {
	handle := openDeviceStore(t)

	if err := handle.UpsertAccount(store.Account{
		AccountID: "u@example.com", Email: "u@example.com",
		PasswordHash: "x", Status: "active",
	}); err != nil {
		t.Fatalf("写入账号失败：%v", err)
	}
	for _, device := range []store.Device{
		{DeviceID: "d_1", AccountID: "u@example.com", Status: "active"},
		{DeviceID: "d_2", AccountID: "u@example.com", Status: "pending"},
	} {
		if err := handle.UpsertDevice(device); err != nil {
			t.Fatalf("写入设备失败：%v", err)
		}
	}

	deviceCounts, err := handle.ActiveDeviceCountsByAccount()
	if err != nil {
		t.Fatalf("批量设备数失败：%v", err)
	}
	if deviceCounts["u@example.com"] != 1 {
		t.Errorf("只有一台已激活设备，实际 %d", deviceCounts["u@example.com"])
	}

	// 没有任何数据的账号不出现，但查表方必须把缺失当成 0。
	if _, ok := deviceCounts["nobody@example.com"]; ok {
		t.Error("没有设备的账号不该出现在批量统计里")
	}
}
