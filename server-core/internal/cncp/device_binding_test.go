package cncp_test

import (
	"net/http"
	"testing"

	"github.com/cupzz/cncp-server/internal/store"
	"golang.org/x/crypto/bcrypt"
)

// ===========================================================================
// 一台设备只能绑定一个账号
// ===========================================================================
// 关掉时保持原行为：设备**跟着最后一次登录的账号走**。
// 那是"用户换了个账号登录"的正常场景，但同一个 deviceId 就这样在不同账号
// 之间流转 —— 一个人可以拿一台设备把账号挨个试一遍，
// 而服务端记录里"这台设备属于谁"只剩最后一次登录的那个人。
//
// 打开时拒绝转移，并给出可操作的下一步（换设备 / 用原账号）。
func TestSingleAccountPerDevice(t *testing.T) {
	const (
		otherID       = "other@example.com"
		otherPassword = "AnotherPass123"
	)

	// 建一个"第二个账号"，并注册好共用同一台设备的客户端。
	prepare := func(t *testing.T) *testEnv {
		t.Helper()

		env := setupEnv(t)

		hash, err := bcrypt.GenerateFromPassword([]byte(otherPassword), bcrypt.DefaultCost)
		if err != nil {
			t.Fatalf("生成口令哈希失败：%v", err)
		}

		if err := env.data.UpsertAccount(store.Account{
			AccountID: otherID, Email: otherID, QQ: "999888",
			PasswordHash: string(hash), Status: "active",
		}); err != nil {
			t.Fatalf("写入第二个账号失败：%v", err)
		}

		env.registerDevice(t)

		return env
	}

	login := func(t *testing.T, env *testEnv, email, password string) (int, map[string]any) {
		t.Helper()

		return env.call(t, http.MethodPost, "/api/v1/auth/login", map[string]any{
			"email":    email,
			"password": password,
			"deviceId": env.deviceID,
		}, "")
	}

	deviceOwner := func(t *testing.T, env *testEnv) string {
		t.Helper()

		device, err := env.data.FindDevice(env.deviceID)
		if err != nil {
			t.Fatalf("读取设备失败：%v", err)
		}

		return device.AccountID
	}

	t.Run("默认关闭：设备跟着最后一次登录的账号走", func(t *testing.T) {
		env := prepare(t)

		if status, response := login(t, env, env.accountID, env.password); status != http.StatusOK {
			t.Fatalf("第一个账号登录应 200，实际 %d：%v", status, response)
		}
		if owner := deviceOwner(t, env); owner != env.accountID {
			t.Fatalf("设备应绑到第一个账号，实际 %q", owner)
		}

		// 关掉开关时保持原行为：转移成功。这条**必须**有，
		// 否则"默认关闭"就成了空话。
		if status, response := login(t, env, otherID, otherPassword); status != http.StatusOK {
			t.Fatalf("默认关闭时第二个账号应当能登录并接管设备，实际 %d：%v", status, response)
		}
		if owner := deviceOwner(t, env); owner != otherID {
			t.Errorf("默认关闭时设备应当转移到第二个账号，实际 %q", owner)
		}
	})

	t.Run("打开之后拒绝第二个账号，且设备不被抢走", func(t *testing.T) {
		env := prepare(t)

		if err := env.data.SetSetting("device_single_account", "1", "public"); err != nil {
			t.Fatalf("写设置失败：%v", err)
		}

		if status, response := login(t, env, env.accountID, env.password); status != http.StatusOK {
			t.Fatalf("第一个账号登录应 200，实际 %d：%v", status, response)
		}

		status, response := login(t, env, otherID, otherPassword)
		if status != http.StatusForbidden {
			t.Fatalf("第二个账号应当被拒（403），实际 %d：%v", status, response)
		}

		// 错误文案要给出下一步动作 —— 只说"登录失败"用户只会反复重试。
		message, _ := response["error"].(map[string]any)
		text, _ := message["message"].(string)
		if text == "" {
			text, _ = response["message"].(string)
		}
		if text == "" {
			t.Fatalf("响应里应当有可读的错误信息：%v", response)
		}

		// 设备仍然属于第一个账号 —— 拒绝的意思就是"什么都没发生"。
		if owner := deviceOwner(t, env); owner != env.accountID {
			t.Errorf("被拒之后设备不该易主，实际绑在 %q", owner)
		}
	})

	t.Run("同一台设备反复登录同一个账号不受影响", func(t *testing.T) {
		env := prepare(t)

		if err := env.data.SetSetting("device_single_account", "1", "public"); err != nil {
			t.Fatalf("写设置失败：%v", err)
		}

		for attempt := 0; attempt < 2; attempt++ {
			if status, response := login(t, env, env.accountID, env.password); status != http.StatusOK {
				t.Fatalf("第 %d 次登录同一个账号应 200，实际 %d：%v", attempt+1, status, response)
			}
		}
	})

	t.Run("没有主人的设备仍然可以被认领", func(t *testing.T) {
		// 开关拦的是"从别人手里抢"，不是"第一次绑定"。
		// 拦错的话，新装的客户端会永远绑不上账号。
		env := setupEnv(t)

		if err := env.data.SetSetting("device_single_account", "1", "public"); err != nil {
			t.Fatalf("写设置失败：%v", err)
		}

		env.registerDevice(t)

		if status, response := login(t, env, env.accountID, env.password); status != http.StatusOK {
			t.Fatalf("首次登录应当能认领设备，实际 %d：%v", status, response)
		}
		if owner := deviceOwner(t, env); owner != env.accountID {
			t.Errorf("设备应当被认领，实际绑在 %q", owner)
		}
	})
}
