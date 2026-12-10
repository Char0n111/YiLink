package store_test

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/cupzz/cncp-server/internal/store"
)

func newBanFixture(t *testing.T) (*store.Store, string, string) {
	t.Helper()

	data, err := store.Open(filepath.Join(t.TempDir(), "cncp.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = data.Close() })

	const (
		accountID = "ban-fixture@example.com"
		deviceID  = "d_banfixture0000000000000000000001"
	)

	if err := data.UpsertAccount(store.Account{
		AccountID:    accountID,
		Email:        accountID,
		Name:         "封禁测试",
		PasswordHash: "$2a$10$abcdefghijklmnopqrstuv",
		Status:       "active",
	}); err != nil {
		t.Fatalf("upsert account: %v", err)
	}

	if err := data.UpsertDevice(store.Device{
		DeviceID:   deviceID,
		AccountID:  accountID,
		PublicKey:  "pubkey",
		Platform:   "android",
		Status:     "active",
		CreatedAt:  time.Now().Unix(),
		LastSeenAt: time.Now().Unix(),
	}); err != nil {
		t.Fatalf("upsert device: %v", err)
	}

	return data, accountID, deviceID
}

// 永久封禁必须落到「status=disabled + ban_until=0 + 有原因」这个组合上：
// 协议层只看 status，看 ban_until 的是自动解封流程 —— 两者必须同时对上，
// 否则就会出现"账号显示永久封禁但还能登录"或"第二天自己解了"。
func TestBanAccountPermanent(t *testing.T) {
	data, accountID, _ := newBanFixture(t)

	if err := data.BanAccountPermanent(accountID, "转卖订阅链接"); err != nil {
		t.Fatalf("ban permanent: %v", err)
	}

	account, err := data.FindAccount(accountID)
	if err != nil {
		t.Fatalf("find account: %v", err)
	}

	if account.Status != "disabled" {
		t.Fatalf("status = %q, want disabled", account.Status)
	}

	info, err := data.BanInfoFor(accountID)
	if err != nil {
		t.Fatalf("ban info: %v", err)
	}

	if info.Until != 0 {
		t.Fatalf("ban_until = %d, want 0（永久封禁不能有到期时间）", info.Until)
	}

	if info.Reason != "转卖订阅链接" {
		t.Fatalf("ban_reason = %q", info.Reason)
	}

	state, err := data.BanState(accountID)
	if err != nil {
		t.Fatalf("ban state: %v", err)
	}

	if !state.Banned || !state.Permanent {
		t.Fatalf("state = %+v, want Banned && Permanent", state)
	}
}

// 自动解封流程（ClearAccountBan）只处理临时封禁，永久封禁不能被它顺手放行。
func TestClearAccountBanDoesNotLiftPermanent(t *testing.T) {
	data, accountID, _ := newBanFixture(t)

	if err := data.BanAccountPermanent(accountID, "屡次刷量"); err != nil {
		t.Fatalf("ban permanent: %v", err)
	}

	if err := data.ClearAccountBan(accountID); err != nil {
		t.Fatalf("clear ban: %v", err)
	}

	account, err := data.FindAccount(accountID)
	if err != nil {
		t.Fatalf("find account: %v", err)
	}

	if account.Status != "disabled" {
		t.Fatalf("status = %q, want disabled（永久封禁不该被自动解封）", account.Status)
	}
}

// 临时封禁要被 ClearAccountBan 解开，而且解完 BanState 应该是"没封"。
func TestClearAccountBanLiftsTemporary(t *testing.T) {
	data, accountID, _ := newBanFixture(t)

	until := time.Now().Add(6 * time.Hour).Unix()
	if err := data.BanAccount(accountID, until, "临时封禁 6 小时"); err != nil {
		t.Fatalf("ban: %v", err)
	}

	state, err := data.BanState(accountID)
	if err != nil {
		t.Fatalf("ban state: %v", err)
	}

	if !state.Banned || state.Permanent {
		t.Fatalf("state = %+v, want Banned && !Permanent", state)
	}

	if err := data.ClearAccountBan(accountID); err != nil {
		t.Fatalf("clear ban: %v", err)
	}

	state, err = data.BanState(accountID)
	if err != nil {
		t.Fatalf("ban state: %v", err)
	}

	if state.Banned {
		t.Fatalf("state = %+v, want 已解封", state)
	}
}

// 设备封禁必须留痕，并且 FindDevice / DevicesByAccount 都要读得出来 ——
// 后台设备列表与账号详情两个页面读的是这两条查询。
func TestBlockDevicePermanentRecordsReason(t *testing.T) {
	data, accountID, deviceID := newBanFixture(t)

	if err := data.BlockDevicePermanent(deviceID, "同 IP 下刷了 200 个账号"); err != nil {
		t.Fatalf("block device: %v", err)
	}

	device, err := data.FindDevice(deviceID)
	if err != nil {
		t.Fatalf("find device: %v", err)
	}

	if device.Status != "blocked" {
		t.Fatalf("status = %q, want blocked", device.Status)
	}

	if device.BlockReason != "同 IP 下刷了 200 个账号" {
		t.Fatalf("block_reason = %q", device.BlockReason)
	}

	if device.BlockedAt == 0 {
		t.Fatal("blocked_at 应该记录封禁时刻")
	}

	devices, err := data.DevicesByAccount(accountID)
	if err != nil {
		t.Fatalf("devices by account: %v", err)
	}

	if len(devices) != 1 || devices[0].BlockReason == "" {
		t.Fatalf("devices = %+v, 列表查询也要带出封禁原因", devices)
	}
}

// 解封要清掉留痕，否则页面会显示「已激活」+「因刷量被封」这种自相矛盾的组合。
func TestUnblockDeviceClearsTrace(t *testing.T) {
	data, _, deviceID := newBanFixture(t)

	if err := data.BlockDevicePermanent(deviceID, "刷量"); err != nil {
		t.Fatalf("block device: %v", err)
	}

	if err := data.UnblockDevice(deviceID); err != nil {
		t.Fatalf("unblock device: %v", err)
	}

	device, err := data.FindDevice(deviceID)
	if err != nil {
		t.Fatalf("find device: %v", err)
	}

	if device.Status != "active" {
		t.Fatalf("status = %q, want active", device.Status)
	}

	if device.BlockReason != "" || device.BlockedAt != 0 {
		t.Fatalf("留痕没清干净：reason=%q at=%d", device.BlockReason, device.BlockedAt)
	}
}
