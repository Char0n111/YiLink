package store_test

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cupzz/cncp-server/internal/store"
)

// ===========================================================================
// 邀请码
// ===========================================================================
// 这块的风险集中在两处，测试也就围绕这两处：
//
//  1. **刷奖励**。同一个账号重复填码、用自己的码、码长度/字符集被放宽，
//     都会让站长白送额度。
//  2. **加总口径**。实际额度 = 套餐 + 奖励，这个加法只要有一处算错，
//     用户看到的数字就是错的，而且他没法判断哪个是对的。
//
// TestDiscountLabel 钉住"减百分之几"到中文"折"的换算。
//
// ⚠️ 中文的「折」是十分之几：八折 = 付 80% = 减 20%。
// 把减 20% 写成 `100-20=80` 就成了"80 折"—— 一个不存在的说法，
// 而它出现在用户面板上，用户只会以为系统坏了。
//
// 这条是**真的写错过**：第一版两个客户端加后台全都显示"80 折"。
func TestDiscountLabel(t *testing.T) {
	cases := map[int]string{
		0:   "",
		10:  "9 折",
		20:  "8 折",
		15:  "8.5 折",
		5:   "9.5 折",
		50:  "5 折",
		95:  "0.5 折",
		-1:  "",
		100: "",
		120: "",
	}

	for percent, want := range cases {
		if got := store.DiscountLabel(percent); got != want {
			t.Errorf("DiscountLabel(%d) = %q，期望 %q", percent, got, want)
		}
	}
}

// TestInviteCodesAreDistinct 钉住"生成的邀请码是随机的"。
//
// ===========================================================================
// 为什么只测"能生成一个非空码"是不够的
// ===========================================================================
// 这条测试是线上出事之后补的：newInviteCode 里的随机 buffer
// **从来没被填过**（填充靠 `index >= len(buffer)` 触发，而 index 从 0 开始，
// 这个条件一开始就是假的），于是每个字节都读到零值，
// `inviteAlphabet[0%31]` 恒为 '2'，生成的码**永远是 "22222222"**。
//
// 只断言"码非空、长度 8"的话，那个 bug 会完美通过 —— 恒定值也是非空的 8 位串。
//
// 线上的真实后果不是"偶尔撞码"，而是**整个系统只能存在一个邀请码**：
// 第一个用户拿到 22222222，之后每个人的生成都撞主键唯一约束，
// 重试 8 次全是同一个值，最后报「连续 8 次都没能生成不冲突的邀请码」——
// 而用户看到的是邀请码和邀请链接都是**空白**。
//
// 所以这里必须断言"一批码互不相同"。
func TestInviteCodesAreDistinct(t *testing.T) {
	handle, err := store.Open(filepath.Join(t.TempDir(), "cncp.db"))
	if err != nil {
		t.Fatalf("打开数据库失败：%v", err)
	}
	t.Cleanup(func() { handle.Close() })

	const count = 40

	seen := make(map[string]bool, count)

	for index := 0; index < count; index++ {
		accountID := fmt.Sprintf("u%d@example.com", index)

		// owner_account_id 有外键指向 accounts，所以账号必须先存在
		if err := handle.UpsertAccount(store.Account{
			AccountID: accountID, Email: accountID, QQ: fmt.Sprintf("qq%d", index),
			PasswordHash: "x", Status: "active",
		}); err != nil {
			t.Fatalf("写入账号失败：%v", err)
		}

		code, err := handle.EnsureInviteCode(accountID)
		if err != nil {
			t.Fatalf("第 %d 个账号生成邀请码失败：%v —— "+
				"若报「连续 8 次都没能生成不冲突的邀请码」，"+
				"说明生成的码是恒定值（随机 buffer 没被填充）", index, err)
		}

		if len(code) != 8 {
			t.Fatalf("邀请码应当是 8 位，实际 %q", code)
		}

		if seen[code] {
			t.Fatalf("第 %d 个账号拿到了重复的邀请码 %q —— 邀请码不是随机的", index, code)
		}
		seen[code] = true
	}

	// 顺手确认字符集：去掉了容易认错的 0/O/1/I/L
	const alphabet = "23456789ABCDEFGHJKMNPQRSTUVWXYZ"

	for code := range seen {
		for _, char := range code {
			if !strings.ContainsRune(alphabet, char) {
				t.Errorf("邀请码 %q 里出现了不该有的字符 %q", code, char)
			}
		}
	}
}

// TestEnsureInviteCode 生成与复用码。
func TestEnsureInviteCode(t *testing.T) {
	open := func(t *testing.T) *store.Store {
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

	t.Run("同一个账号反复取都是同一个码", func(t *testing.T) {
		handle := open(t)

		first, err := handle.EnsureInviteCode("u@example.com")
		if err != nil {
			t.Fatalf("生成邀请码失败：%v", err)
		}
		second, err := handle.EnsureInviteCode("u@example.com")
		if err != nil {
			t.Fatalf("第二次取邀请码失败：%v", err)
		}

		if first != second {
			t.Fatalf("两次取到的码不一样：%q vs %q", first, second)
		}
	})

	t.Run("码的形态：长度固定且不含易混字符", func(t *testing.T) {
		handle := open(t)

		code, err := handle.EnsureInviteCode("u@example.com")
		if err != nil {
			t.Fatalf("生成邀请码失败：%v", err)
		}

		if len(code) != 8 {
			t.Errorf("邀请码应当 8 位，实际 %d 位：%q", len(code), code)
		}

		// 0/O/1/I/L 必须排除：用户要手打或念给朋友，
		// 混了这几个字符就会抄错，而错误提示只是"邀请码不存在"。
		for _, bad := range []string{"0", "O", "1", "I", "L"} {
			if strings.Contains(code, bad) {
				t.Errorf("邀请码里不该出现易混字符 %q：%q", bad, code)
			}
		}

		if !store.IsValidInviteCodeFormat(code) {
			t.Errorf("生成的码没通过自己的形态校验：%q", code)
		}
	})

	t.Run("不同账号的码不重复", func(t *testing.T) {
		handle := open(t)

		if err := handle.UpsertAccount(store.Account{
			AccountID: "v@example.com", Email: "v@example.com", QQ: "67890",
			PasswordHash: "x", Status: "active",
		}); err != nil {
			t.Fatalf("写入第二个账号失败：%v", err)
		}

		// ⚠️ 这两个错误**必须检查**。
		//
		// 原来这里是 `first, _ := ...` / `second, _ := ...`，于是
		// "生成的码恒定"那个 bug 完美躲过了这条测试：第一个账号拿到
		// 22222222，第二个账号撞主键唯一约束、重试 8 次后**返回空串**，
		// 而错误被丢掉 —— `"22222222" == ""` 是 false，测试就绿了。
		//
		// 教训：断言"两个值不同"之前，先确认两个值都真的拿到了。
		first, err := handle.EnsureInviteCode("u@example.com")
		if err != nil || first == "" {
			t.Fatalf("第一个账号没拿到邀请码：%q / %v", first, err)
		}

		second, err := handle.EnsureInviteCode("v@example.com")
		if err != nil || second == "" {
			t.Fatalf("第二个账号没拿到邀请码：%q / %v —— "+
				"若报「连续 8 次都没能生成不冲突的邀请码」，说明生成的码是恒定值",
				second, err)
		}

		if first == second {
			t.Fatalf("两个账号拿到了同一个码：%q", first)
		}
	})
}

func TestNormalizeInviteCode(t *testing.T) { // 用户会把码抄成小写、带空格、带连字符。这些都不该导致"邀请码不存在"。
	cases := map[string]string{
		"abcd2345":    "ABCD2345",
		"  abcd2345 ": "ABCD2345",
		"ABCD-2345":   "ABCD2345",
		"ABCD 2345":   "ABCD2345",
		"":            "",
	}

	for input, want := range cases {
		if got := store.NormalizeInviteCode(input); got != want {
			t.Errorf("NormalizeInviteCode(%q) = %q，期望 %q", input, got, want)
		}
	}
}

func TestIsValidInviteCodeFormat(t *testing.T) {
	if !store.IsValidInviteCodeFormat("abcd2345") {
		t.Error("小写输入应当被接受（会先规整成大写）")
	}
	if store.IsValidInviteCodeFormat("abcd") {
		t.Error("太短的码不该通过")
	}
	if store.IsValidInviteCodeFormat("ABCD234O") {
		t.Error("字母表之外的字符（O）不该通过")
	}
}

// TestRedeemInviteCode 走一遍真实兑换流程。
func TestRedeemInviteCode(t *testing.T) {
	setup := func(t *testing.T) (*store.Store, string, string) {
		t.Helper()

		handle, err := store.Open(filepath.Join(t.TempDir(), "cncp.db"))
		if err != nil {
			t.Fatalf("打开数据库失败：%v", err)
		}
		t.Cleanup(func() { handle.Close() })

		for _, id := range []string{"inviter@example.com", "invitee@example.com"} {
			if err := handle.UpsertAccount(store.Account{
				AccountID: id, Email: id, QQ: strings.Split(id, "@")[0],
				PasswordHash: "x", Status: "active",
			}); err != nil {
				t.Fatalf("写入账号 %s 失败：%v", id, err)
			}
		}

		code, err := handle.EnsureInviteCode("inviter@example.com")
		if err != nil {
			t.Fatalf("生成邀请码失败：%v", err)
		}

		return handle, code, "inviter@example.com"
	}

	bothRewards := func(code string) (*store.InviteReward, *store.InviteReward) {
		return &store.InviteReward{
				AccountID: "invitee@example.com", Reason: "invitee", Counterparty: "inviter@example.com",
				TrafficBytes: 10 << 30, DeviceCount: 1, DurationDays: 3,
			}, &store.InviteReward{
				AccountID: "inviter@example.com", Reason: "inviter", Counterparty: "invitee@example.com",
				TrafficBytes: 5 << 30, DeviceCount: 0, DurationDays: 7, DiscountPercent: 20,
			}
	}

	t.Run("双方各拿一份奖励", func(t *testing.T) {
		handle, code, _ := setup(t)

		invitee, inviter := bothRewards(code)
		if _, err := handle.RedeemInviteCode(code, "invitee@example.com", invitee, inviter); err != nil {
			t.Fatalf("兑换失败：%v", err)
		}

		inviteeRewards, err := handle.InviteRewards("invitee@example.com")
		if err != nil {
			t.Fatalf("读取奖励失败：%v", err)
		}
		if len(inviteeRewards) != 1 || inviteeRewards[0].TrafficBytes != 10<<30 {
			t.Fatalf("被邀请者应当拿到 10G，实际 %+v", inviteeRewards)
		}

		inviterRewards, err := handle.InviteRewards("inviter@example.com")
		if err != nil {
			t.Fatalf("读取奖励失败：%v", err)
		}
		if len(inviterRewards) != 1 || inviterRewards[0].DurationDays != 7 {
			t.Fatalf("邀请人应当拿到 7 天，实际 %+v", inviterRewards)
		}

		count, err := handle.CountInvitees("inviter@example.com")
		if err != nil {
			t.Fatalf("统计邀请人数失败：%v", err)
		}
		if count != 1 {
			t.Errorf("邀请人数应为 1，实际 %d", count)
		}
	})

	t.Run("同一个账号不能再被邀请一次", func(t *testing.T) {
		handle, code, _ := setup(t)

		invitee, inviter := bothRewards(code)
		if _, err := handle.RedeemInviteCode(code, "invitee@example.com", invitee, inviter); err != nil {
			t.Fatalf("首次兑换失败：%v", err)
		}

		// 再来一次：这是"刷奖励"最直接的路径。
		invitee2, inviter2 := bothRewards(code)
		_, err := handle.RedeemInviteCode(code, "invitee@example.com", invitee2, inviter2)
		if !errors.Is(err, store.ErrAlreadyInvited) {
			t.Fatalf("重复兑换应当返回 ErrAlreadyInvited，实际 %v", err)
		}

		// 而且**一笔奖励都不能多写** —— 关系与奖励必须同生同死。
		inviterRewards, _ := handle.InviteRewards("inviter@example.com")
		if len(inviterRewards) != 1 {
			t.Errorf("重复兑换不该再发奖励，实际有 %d 笔", len(inviterRewards))
		}
	})

	t.Run("不能用自己的邀请码", func(t *testing.T) {
		handle, code, _ := setup(t)

		_, err := handle.RedeemInviteCode(code, "inviter@example.com", nil, nil)
		if err == nil {
			t.Fatal("用自己码应当报错")
		}
	})

	t.Run("码不存在", func(t *testing.T) {
		handle, _, _ := setup(t)

		_, err := handle.RedeemInviteCode("ZZZZ9999", "invitee@example.com", nil, nil)
		if !errors.Is(err, store.ErrInviteCodeNotFound) {
			t.Fatalf("应当返回 ErrInviteCodeNotFound，实际 %v", err)
		}
	})

	t.Run("两边都不发奖励时只建立关系", func(t *testing.T) {
		handle, code, _ := setup(t)

		if _, err := handle.RedeemInviteCode(code, "invitee@example.com", nil, nil); err != nil {
			t.Fatalf("兑换失败：%v", err)
		}

		rewards, _ := handle.InviteRewards("inviter@example.com")
		if len(rewards) != 0 {
			t.Errorf("没配奖励时不该写奖励记录，实际 %d 笔", len(rewards))
		}

		count, _ := handle.CountInvitees("inviter@example.com")
		if count != 1 {
			t.Errorf("关系仍应建立，邀请人数应为 1，实际 %d", count)
		}
	})

	t.Run("大小写与空格不影响兑换", func(t *testing.T) {
		handle, code, _ := setup(t)

		messy := " " + strings.ToLower(code[:4]) + "-" + strings.ToLower(code[4:]) + " "
		if _, err := handle.RedeemInviteCode(messy, "invitee@example.com", nil, nil); err != nil {
			t.Fatalf("带空格/小写/连字符的码应当能兑换，实际 %v", err)
		}
	})
}

// TestEntitlementsFor 钉住"实际额度 = 套餐 + 奖励"这个唯一的加总口径。
func TestEntitlementsFor(t *testing.T) {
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

	plan := &store.AccountPlan{
		AccountID:         "u@example.com",
		TrafficLimitBytes: 100 << 30,
		DeviceLimit:       2,
		ExpiresAt:         1_800_000_000,
	}

	t.Run("没有奖励时就是套餐本身", func(t *testing.T) {
		got, err := handle.EntitlementsFor("u@example.com", plan)
		if err != nil {
			t.Fatalf("计算失败：%v", err)
		}

		if got.TrafficLimitBytes != 100<<30 || got.DeviceLimit != 2 || got.ExpiresAt != 1_800_000_000 {
			t.Fatalf("没有奖励时应当等于套餐本身，实际 %+v", got)
		}
		if got.BonusTrafficBytes != 0 || got.BonusDays != 0 {
			t.Errorf("没有奖励时奖励项应为 0，实际 %+v", got)
		}
	})

	t.Run("多笔奖励累加，天数折成秒加在到期时间上", func(t *testing.T) {
		for _, reward := range []store.InviteReward{
			{AccountID: "u@example.com", Reason: "invitee", TrafficBytes: 10 << 30, DeviceCount: 1, DurationDays: 3},
			{AccountID: "u@example.com", Reason: "inviter", TrafficBytes: 5 << 30, DeviceCount: 2, DurationDays: 7},
		} {
			if err := handle.AddInviteReward(reward); err != nil {
				t.Fatalf("写入奖励失败：%v", err)
			}
		}

		got, err := handle.EntitlementsFor("u@example.com", plan)
		if err != nil {
			t.Fatalf("计算失败：%v", err)
		}

		if got.TrafficLimitBytes != 115<<30 {
			t.Errorf("流量应为 100+10+5=115G，实际 %d", got.TrafficLimitBytes)
		}
		if got.DeviceLimit != 5 {
			t.Errorf("设备应为 2+1+2=5，实际 %d", got.DeviceLimit)
		}
		if got.ExpiresAt != 1_800_000_000+10*86400 {
			t.Errorf("到期时间应加 10 天，实际 %d", got.ExpiresAt)
		}

		// 界面要分开显示"套餐多少、奖励多少"，所以两组值都得在。
		if got.PlanTrafficBytes != 100<<30 || got.BonusTrafficBytes != 15<<30 {
			t.Errorf("套餐与奖励应当分开保留，实际 %+v", got)
		}
	})

	t.Run("不限流量/不限设备时奖励加不上去", func(t *testing.T) {
		unlimited := &store.AccountPlan{
			AccountID: "u@example.com", TrafficLimitBytes: 0, DeviceLimit: 0,
			ExpiresAt: 1_800_000_000,
		}

		got, err := handle.EntitlementsFor("u@example.com", unlimited)
		if err != nil {
			t.Fatalf("计算失败：%v", err)
		}

		// 0 表示不限。不限 + 15G 还是不限 —— 不能变成一个具体的数字，
		// 否则"不限"会被一次邀请奖励悄悄改成"115G"。
		if got.TrafficLimitBytes != 0 {
			t.Errorf("不限流量时实际额度应仍是 0（不限），实际 %d", got.TrafficLimitBytes)
		}
		if got.DeviceLimit != 0 {
			t.Errorf("不限设备时实际额度应仍是 0（不限），实际 %d", got.DeviceLimit)
		}
		if !got.UnlimitedTraffic() || !got.UnlimitedDevices() {
			t.Error("Unlimited* 判定应当为 true")
		}
	})

	t.Run("折扣取最优惠的那一个", func(t *testing.T) {
		if err := handle.AddInviteReward(store.InviteReward{
			AccountID: "u@example.com", Reason: "manual", DiscountPercent: 20,
		}); err != nil {
			t.Fatalf("写入奖励失败：%v", err)
		}
		if err := handle.AddInviteReward(store.InviteReward{
			AccountID: "u@example.com", Reason: "manual", DiscountPercent: 35,
		}); err != nil {
			t.Fatalf("写入奖励失败：%v", err)
		}

		got, err := handle.EntitlementsFor("u@example.com", plan)
		if err != nil {
			t.Fatalf("计算失败：%v", err)
		}

		if got.DiscountPercent != 35 {
			t.Errorf("折扣应取最大的 35，实际 %d", got.DiscountPercent)
		}
	})

	t.Run("没有套餐时只有奖励本身有效", func(t *testing.T) {
		got, err := handle.EntitlementsFor("u@example.com", nil)
		if err != nil {
			t.Fatalf("计算失败：%v", err)
		}

		if got.PlanTrafficBytes != 0 || got.PlanDeviceLimit != 0 || got.PlanExpiresAt != 0 {
			t.Errorf("没有套餐时套餐项应为 0，实际 %+v", got)
		}
	})
}

// TestDeleteInviteReward 验证奖励可以单独撤销（活动结束、发现刷号）。
func TestDeleteInviteReward(t *testing.T) {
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

	if err := handle.AddInviteReward(store.InviteReward{
		AccountID: "u@example.com", Reason: "manual", TrafficBytes: 1 << 30,
	}); err != nil {
		t.Fatalf("写入奖励失败：%v", err)
	}

	rewards, _ := handle.InviteRewards("u@example.com")
	if len(rewards) != 1 {
		t.Fatalf("应当有 1 笔奖励，实际 %d", len(rewards))
	}

	if err := handle.DeleteInviteReward("u@example.com", rewards[0].ID); err != nil {
		t.Fatalf("删除奖励失败：%v", err)
	}

	after, _ := handle.InviteRewards("u@example.com")
	if len(after) != 0 {
		t.Errorf("删除后应当没有奖励，实际 %d 笔", len(after))
	}

	// 删别的账号的奖励必须失败 —— 这是归属校验。
	if err := handle.DeleteInviteReward("someone-else@example.com", rewards[0].ID); err == nil {
		t.Error("删别人账号的奖励应当失败")
	}
}

// ===========================================================================
// 修复"生成器写坏时留下的那批邀请码"
// ===========================================================================
// 判据和替换逻辑都要钉住，因为这是**唯一**会改动用户已有邀请码的地方 ——
// 改错了（比如把正常的码也换掉）会让已经发出去的邀请链接失效。

func TestDegenerateInviteCode(t *testing.T) {
	// 坏码：早先的生成器读零值 buffer，每个字符都取字母表第 0 个 '2'
	for _, bad := range []string{"22222222", "AAAAAAAA", "9999", "zz"} {
		if !store.DegenerateInviteCode(bad) {
			t.Errorf("%q 应当被判为异常码（所有字符相同）", bad)
		}
	}

	// 正常码绝不能误判 —— 误判会让用户的邀请链接失效
	for _, good := range []string{"NADB5SRD", "23456789", "A2B3C4D5", ""} {
		if store.DegenerateInviteCode(good) {
			t.Errorf("%q 是正常码，不该被判为异常", good)
		}
	}
}

func TestRepairDegenerateInviteCodes(t *testing.T) {
	handle, err := store.Open(filepath.Join(t.TempDir(), "cncp.db"))
	if err != nil {
		t.Fatalf("打开数据库失败：%v", err)
	}
	t.Cleanup(func() { handle.Close() })

	for index, accountID := range []string{"bad@example.com", "good@example.com"} {
		if err := handle.UpsertAccount(store.Account{
			AccountID: accountID, Email: accountID,
			QQ:           fmt.Sprintf("r%d", index),
			PasswordHash: "x", Status: "active",
		}); err != nil {
			t.Fatalf("写入账号失败：%v", err)
		}
	}

	// 造出"坏码"和"好码"各一个 —— 用 UpsertUpstream 那类写接口进不去，
	// invite_codes 只能通过 EnsureInviteCode 建，所以坏码得直接写库。
	good, err := handle.EnsureInviteCode("good@example.com")
	if err != nil {
		t.Fatalf("生成正常码失败：%v", err)
	}

	if _, err := handle.DB().Exec(
		`INSERT INTO invite_codes (code, owner_account_id, created_at) VALUES (?, ?, ?)`,
		"22222222", "bad@example.com", 0,
	); err != nil {
		t.Fatalf("写入坏码失败：%v", err)
	}

	repaired, err := handle.RepairDegenerateInviteCodes()
	if err != nil {
		t.Fatalf("修复失败：%v", err)
	}
	if repaired != 1 {
		t.Fatalf("应当只替换 1 个坏码，实际 %d", repaired)
	}

	// 坏码必须消失、账号拿到一个新的正常码
	if _, err := handle.InviteCodeOwner("22222222"); err == nil {
		t.Error("坏码 22222222 应当已经被替换掉")
	}

	fixed, err := handle.InviteCodeByOwner("bad@example.com")
	if err != nil || fixed == "" {
		t.Fatalf("替换后应当能读回新码：%v / %q", err, fixed)
	}
	if store.DegenerateInviteCode(fixed) {
		t.Errorf("替换后的码仍然是异常形态：%q", fixed)
	}

	// **正常码绝不能被碰** —— 换了会让这个用户的邀请链接失效
	if again, _ := handle.InviteCodeByOwner("good@example.com"); again != good {
		t.Errorf("正常码被误改了：原来 %q，现在 %q", good, again)
	}

	// 幂等：再跑一次什么都不做
	if second, err := handle.RepairDegenerateInviteCodes(); err != nil || second != 0 {
		t.Errorf("第二次修复应当无事可做，实际 %d / %v", second, err)
	}
}

// TestRepairKeepsCodesThatWereAlreadyUsed 验证"有使用记录的坏码不自动替换"。
//
// 换了会让 invite_uses 里那条记录指向一个不存在的码，等于抹掉
// "是谁邀请了他"这段历史。宁可留着让站长自己判断。
func TestRepairKeepsCodesThatWereAlreadyUsed(t *testing.T) {
	handle, err := store.Open(filepath.Join(t.TempDir(), "cncp.db"))
	if err != nil {
		t.Fatalf("打开数据库失败：%v", err)
	}
	t.Cleanup(func() { handle.Close() })

	for index, accountID := range []string{"owner@example.com", "invitee@example.com"} {
		if err := handle.UpsertAccount(store.Account{
			AccountID: accountID, Email: accountID,
			QQ:           fmt.Sprintf("u%d", index),
			PasswordHash: "x", Status: "active",
		}); err != nil {
			t.Fatalf("写入账号失败：%v", err)
		}
	}

	if _, err := handle.DB().Exec(
		`INSERT INTO invite_codes (code, owner_account_id, created_at) VALUES (?, ?, ?)`,
		"22222222", "owner@example.com", 0,
	); err != nil {
		t.Fatalf("写入坏码失败：%v", err)
	}
	if _, err := handle.DB().Exec(
		`INSERT INTO invite_uses (code, inviter_account_id, invitee_account_id, created_at)
		 VALUES (?, ?, ?, ?)`,
		"22222222", "owner@example.com", "invitee@example.com", 0,
	); err != nil {
		t.Fatalf("写入使用记录失败：%v", err)
	}

	repaired, err := handle.RepairDegenerateInviteCodes()
	if err != nil {
		t.Fatalf("修复失败：%v", err)
	}
	if repaired != 0 {
		t.Errorf("有使用记录的码不该被自动替换，实际替换了 %d 个", repaired)
	}

	if _, err := handle.InviteCodeOwner("22222222"); err != nil {
		t.Error("有使用记录的码应当被保留，而不是删掉")
	}
}
