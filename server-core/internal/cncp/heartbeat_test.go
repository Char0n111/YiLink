package cncp_test

import (
	"fmt"
	"testing"
	"time"
)

// ===========================================================================
// 在线时长心跳
// ===========================================================================
// 这套埋点的数字会被站长拿去看"谁在用、用了多久"，而它全是**推算**出来的
//（服务端拿两次心跳的到达时间相减），所以边界比分段函数更容易出错：
//   · 第一次心跳没有"上一次"，不能凭空记 60 秒
//   · 间隔异常大时（合盖睡眠、手机锁屏一夜）必须截断，不能算成在线
//   · 校验失败、令牌无效时不能计时
//
// 这些用例都用**真的 HTTP 请求**走一遍，因为"服务端时钟 + 令牌 + 设备"
// 这三样凑在一起才决定最终数字。

// heartbeat 发一次心跳，返回响应里的 data。
func (e *testEnv) heartbeat(t *testing.T, token string) map[string]any {
	t.Helper()

	status, body := e.call(t, "POST", "/api/v1/connection/heartbeat", map[string]any{}, token)
	if status != 200 {
		t.Fatalf("心跳应当成功，实际 %d：%v", status, body)
	}

	return dataOf(t, body)
}

// heartbeatWithUsage 发一次带用量上报的心跳。
func (e *testEnv) heartbeatWithUsage(t *testing.T, token string, usedBytes int64) map[string]any {
	t.Helper()

	status, body := e.call(t, "POST", "/api/v1/connection/heartbeat",
		map[string]any{"usedBytes": usedBytes}, token)
	if status != 200 {
		t.Fatalf("心跳应当成功，实际 %d：%v", status, body)
	}

	return dataOf(t, body)
}

// TestHeartbeatRecordsClientTraffic：客户端上报的累计值会被换成增量记下来。
//
// ===========================================================================
// 这是"每个账号用了多少"唯一的来源
// ===========================================================================
// 上游只报整条线路的累计用量，所以账号级流量只能由客户端的内核数出来。
// 这条用例同时钉住"老客户端不传 usedBytes 也不会坏"（下面的空请求）。
func TestHeartbeatRecordsClientTraffic(t *testing.T) {
	env := setupEnv(t)
	token := env.registerAndLogin(t)

	const mb = 1024 * 1024

	// 老客户端：请求体是空的，照常成功（只是没有用量）。
	status, body := env.call(t, "POST", "/api/v1/connection/heartbeat", map[string]any{}, token)
	if status != 200 {
		t.Fatalf("不带用量的心跳也应当成功，实际 %d：%v", status, body)
	}
	if added, _ := dataOf(t, body)["addedBytes"].(float64); added != 0 {
		t.Errorf("没有上报时不该计入用量，实际 %v", added)
	}

	// 第一次上报：只记基线（内核从启动起已经跑了多少，我们不知道其中有多少算本站的）
	first := env.heartbeatWithUsage(t, token, 500*mb)
	if added, _ := first["addedBytes"].(float64); added != 0 {
		t.Errorf("第一次上报应当只记基线，实际计入 %v", added)
	}

	// 第二次：涨到 700MB → 这一段用了 200MB
	second := env.heartbeatWithUsage(t, token, 700*mb)
	if added, _ := second["addedBytes"].(float64); added != 200*mb {
		t.Errorf("增量应当是 %d，实际 %v", 200*mb, added)
	}
	if today, _ := second["todayBytes"].(float64); today != 200*mb {
		t.Errorf("今日累计应当是 %d，实际 %v", 200*mb, today)
	}
}

func TestHeartbeatFirstBeatAddsNothing(t *testing.T) {
	env := setupEnv(t)
	token := env.registerAndLogin(t)

	// 第一拍：没有"上一次心跳"，所以不能凭空记一段时间。
	data := env.heartbeat(t, token)

	if added, _ := data["addedSeconds"].(float64); added != 0 {
		t.Errorf("第一拍不该计入时长，实际记了 %v 秒", added)
	}
	if today, _ := data["todaySeconds"].(float64); today != 0 {
		t.Errorf("第一拍之后今日累计应当还是 0，实际 %v", today)
	}
}

func TestHeartbeatAccumulatesInterval(t *testing.T) {
	env := setupEnv(t)
	token := env.registerAndLogin(t)

	env.heartbeat(t, token)

	// 把游标往前挪 60 秒，模拟"60 秒前的那一拍"。
	//
	// 直接改库而不是真等 60 秒：等的话这些用例就没法跑了。
	// 改的是**游标**（上一次心跳的时刻），而累加的是"现在 − 游标"，
	// 所以这样就是在模拟一次正常的心跳间隔。
	if _, err := env.data.DB().Exec(
		`UPDATE connection_cursor SET last_at = last_at - 60`); err != nil {
		t.Fatalf("调整游标失败：%v", err)
	}

	data := env.heartbeat(t, token)

	added, _ := data["addedSeconds"].(float64)
	if added < 60 || added > 61 {
		t.Errorf("第二拍应当记入约 60 秒，实际 %v", added)
	}
	if today, _ := data["todaySeconds"].(float64); today < 60 {
		t.Errorf("今日累计应当至少 60 秒，实际 %v", today)
	}
}

// TestHeartbeatCapsHugeGap 是一条**必须**守住的边界。
//
// 没有上限的话，一台笔记本合盖睡一夜再打开，会往当天记出 8 小时"在线" ——
// 那个数字看起来还挺合理，站长根本发现不了，但它会让"在线时长"整个失去意义。
func TestHeartbeatCapsHugeGap(t *testing.T) {
	env := setupEnv(t)
	token := env.registerAndLogin(t)

	env.heartbeat(t, token)

	// 把游标往前挪 8 小时（模拟睡眠）
	if _, err := env.data.DB().Exec(
		`UPDATE connection_cursor SET last_at = last_at - 28800`); err != nil {
		t.Fatalf("调整游标失败：%v", err)
	}

	data := env.heartbeat(t, token)

	added, _ := data["addedSeconds"].(float64)
	if added > 180 {
		t.Errorf("间隔异常大时必须截断到 180 秒，实际记了 %v 秒", added)
	}
	if added == 0 {
		t.Error("截断之后仍然应当记一小段时间（用户确实刚回来）")
	}
}

// TestHeartbeatDoesNotGoBackwards：时钟回拨（NTP 校正）时不能记负数。
func TestHeartbeatDoesNotGoBackwards(t *testing.T) {
	env := setupEnv(t)
	token := env.registerAndLogin(t)

	env.heartbeat(t, token)

	// 游标跑到未来（相当于系统时钟被往前调过、又调回来）
	if _, err := env.data.DB().Exec(
		`UPDATE connection_cursor SET last_at = last_at + 300`); err != nil {
		t.Fatalf("调整游标失败：%v", err)
	}

	data := env.heartbeat(t, token)

	if added, _ := data["addedSeconds"].(float64); added != 0 {
		t.Errorf("游标在未来时不应当记时长，实际 %v", added)
	}
}

func TestHeartbeatRequiresAuth(t *testing.T) {
	env := setupEnv(t)

	status, _ := env.call(t, "POST", "/api/v1/connection/heartbeat", map[string]any{}, "")
	if status == 200 {
		t.Fatal("没有令牌时心跳不该成功")
	}
}

// TestHeartbeatIsPerDevice：两台设备各算各的。
//
// 合成一份的话，"手机和电脑同时在线两小时"会只算两小时，
// 而站长看到的是"这个账号今天在线 2 小时"——少算了一半。
func TestHeartbeatIsPerDevice(t *testing.T) {
	env := setupEnv(t)
	first := env.registerAndLogin(t)

	// 第二台设备
	second := env.newDeviceToken(t)

	for _, token := range []string{first, second} {
		env.heartbeat(t, token)
	}

	// 两台设备的游标各往前挪 60 秒
	if _, err := env.data.DB().Exec(
		`UPDATE connection_cursor SET last_at = last_at - 60`); err != nil {
		t.Fatalf("调整游标失败：%v", err)
	}

	env.heartbeat(t, first)
	data := env.heartbeat(t, second)

	// 两台各 60 秒 → 合计约 120 秒
	today, _ := data["todaySeconds"].(float64)
	if today < 120 {
		t.Errorf("两台设备应当各算各的（合计 ≥120 秒），实际 %v", today)
	}
}

// TestHeartbeatShowsUpInStats：心跳产生的时长要能出现在后台统计里。
//
// 这一条把"埋点"与"报表"接起来 —— 两头各自都对、但中间字段对不上，
// 是这类功能最常见的失败方式（页面永远显示 0）。
func TestHeartbeatShowsUpInStats(t *testing.T) {
	env := setupEnv(t)
	token := env.registerAndLogin(t)

	env.heartbeat(t, token)
	if _, err := env.data.DB().Exec(
		`UPDATE connection_cursor SET last_at = last_at - 90`); err != nil {
		t.Fatalf("调整游标失败：%v", err)
	}
	env.heartbeat(t, token)

	series, err := env.data.ConnectionSeries(1, time.Now())
	if err != nil {
		t.Fatalf("读在线时长失败：%v", err)
	}

	if len(series) != 1 {
		t.Fatalf("应当返回 1 天的序列，实际 %d", len(series))
	}
	if series[0].Seconds < 90 {
		t.Errorf("统计里的在线时长应当 ≥90 秒，实际 %d", series[0].Seconds)
	}
}

// TestHeartbeatTodaySecondsMatchesSeries：心跳响应里回显的"今日累计"
// 必须与统计页读到的一致（同一个口径）。
func TestHeartbeatTodaySecondsMatchesSeries(t *testing.T) {
	env := setupEnv(t)
	token := env.registerAndLogin(t)

	env.heartbeat(t, token)
	if _, err := env.data.DB().Exec(
		`UPDATE connection_cursor SET last_at = last_at - 120`); err != nil {
		t.Fatalf("调整游标失败：%v", err)
	}

	data := env.heartbeat(t, token)
	reported, _ := data["todaySeconds"].(float64)

	series, err := env.data.ConnectionSeries(1, time.Now())
	if err != nil {
		t.Fatalf("读在线时长失败：%v", err)
	}

	if int64(reported) != series[0].Seconds {
		t.Errorf("心跳回显 %v 秒，统计页读到 %d 秒 —— 两处口径不一致",
			reported, series[0].Seconds)
	}
}

// newDeviceToken 让同一个账号再登录一台新设备，返回它的令牌。
func (e *testEnv) newDeviceToken(t *testing.T) string {
	t.Helper()

	deviceID := fmt.Sprintf("d_%032x", time.Now().UnixNano())

	// 注册设备（用与 registerDevice 相同的形状）
	if _, err := e.data.DB().Exec(
		`INSERT INTO devices (device_id, account_id, key_id, public_key, name, platform, status, created_at, last_seen_at, activated_at)
		 VALUES (?, ?, 'k2', 'pk', '第二台', 'android', 'active', ?, ?, ?)`,
		deviceID, e.accountID, time.Now().Unix(), time.Now().Unix(), time.Now().Unix(),
	); err != nil {
		t.Fatalf("写入第二台设备失败：%v", err)
	}

	status, body := e.call(t, "POST", "/api/v1/auth/login", map[string]any{
		"email": e.accountID, "password": e.password, "deviceId": deviceID,
	}, "")
	if status != 200 {
		t.Fatalf("第二台设备登录失败：%d %v", status, body)
	}

	token, _ := dataOf(t, body)["token"].(string)
	if token == "" {
		t.Fatal("第二台设备没拿到令牌")
	}

	return token
}
