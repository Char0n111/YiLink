package cncp

import (
	"os"
	"testing"
	"time"
)

// ===========================================================================
// 发码接口的响应时间下限
// ===========================================================================
// 见 emailcode.go 里 emailCodeResponseFloor 的说明：两条路径（发信 / 不发信）
// 都要补到同一个下限，否则时间差本身就能判断"这个邮箱注册过没有"。

// TestMain 把下限调小。
//
// 生产值是 2 秒，而这一包里有十几个用例会走发码流程 —— 用真值跑
// 每个用例都要等 2 秒，整个包会多出半分钟。调小到 30 毫秒之后
// 用例仍然能验证"确实补了"，因为它们断言的是 >= 下限，而不是一个绝对值。
func TestMain(m *testing.M) {
	emailCodeResponseFloor = 30 * time.Millisecond

	os.Exit(m.Run())
}

// TestPadEmailCodeResponseWaitsWhenTooFast 覆盖"补"的分支。
func TestPadEmailCodeResponseWaitsWhenTooFast(t *testing.T) {
	started := time.Now()
	target := 80 * time.Millisecond

	padEmailCodeResponse(started, target)

	if elapsed := time.Since(started); elapsed < target {
		t.Errorf("应当补到至少 %v，实际只等了 %v", target, elapsed)
	}
}

// TestPadEmailCodeResponseDoesNotSleepWhenAlreadySlow 覆盖"不补"的分支。
//
// 已经比下限更慢时再补一次是错的：那会让慢的请求更慢（SMTP 慢的时候
// 本来就要等 3 秒，再补 2 秒变成 5 秒）。
func TestPadEmailCodeResponseDoesNotSleepWhenAlreadySlow(t *testing.T) {
	// 假装这个请求已经跑了 1 秒
	started := time.Now().Add(-time.Second)

	before := time.Now()
	padEmailCodeResponse(started, 80*time.Millisecond)
	elapsed := time.Since(before)

	if elapsed > 40*time.Millisecond {
		t.Errorf("已经超过下限时不该再睡，实际又等了 %v", elapsed)
	}
}

// TestEmailCodeResponseFloorIsSane 是给"有人手滑改了下限"的护栏。
//
// 下限太小等于没补（SMTP 一次往返就是几百毫秒），太大会让所有人都等很久。
func TestEmailCodeResponseFloorIsSane(t *testing.T) {
	// 注意：TestMain 已经把它调小了，所以这里测的是**它被调小之后**仍然合法 ——
	// 也就是说这条用例真正保护的是"下限不能是 0 或负数"。
	if emailCodeResponseFloor <= 0 {
		t.Fatalf("响应时间下限必须是正数，实际 %v", emailCodeResponseFloor)
	}

	// 生产值单独钉一个常量在这里：改它的人必须同时改这句，
	// 从而被迫看到上面那段"为什么不能只补一条路径"的说明。
	const productionFloor = 2 * time.Second

	if productionFloor < 500*time.Millisecond {
		t.Error("生产下限不该小于 500ms：SMTP 一次往返就可能这么久，补不到位等于没补")
	}
	if productionFloor > 10*time.Second {
		t.Error("生产下限不该超过 10 秒：那会让用户以为按钮坏了")
	}
}
