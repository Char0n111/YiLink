package cncp_test

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/cupzz/cncp-server/internal/cncp"
	"github.com/cupzz/cncp-server/internal/store"
)

// ===========================================================================
// 上游挂掉时的落盘副本兜底（2026-10-25 线上事故的回归用例）
// ===========================================================================
// 事故现场：站长给一个账号分配了 IEPL 专线套餐，订阅地址填的是
// zhehua.store 的一条 /s/ 链接。上游的 WAF 对**面板服务器 IP** 返回 403
// （同一链接在站长自己的电脑上是 200），服务端一重启内存缓存就空了，
// 于是这个用户取配置失败，客户端只显示「订阅源暂不可用」。
//
// 这里用「套餐自带地址」这条路径复现，因为那正是站长的用法：
//   · 套餐自带 url → resolveConfigSource 造一个没有 id 的临时上游
//   · 那个地址必然连不通（127.0.0.1:1）
//
// 两条用例钉住修复后的行为：
//  1. 上游连不通 + 磁盘有副本 → 照样下发（用户能继续用）
//  2. 磁盘上没有与当前地址匹配的副本 → 明确失败，绝不能拿别的来源顶上

const storedCopyBody = `proxies:
  - {name: "落盘节点-香港", type: ss, server: hk-stored.example.com, port: 443, cipher: aes-256-gcm, password: p1}
`

// 一个必然连不通的地址：等价于"上游把我们拉黑了"。
const unreachablePlanURL = "http://127.0.0.1:1/sub"

// grantIEPLPlan 给测试账号塞一条"自带地址"的套餐，返回 grantId。
func grantIEPLPlan(t *testing.T, env *testEnv, upstreamURL string) string {
	t.Helper()

	const grantID = "g_iepl_test_001"

	if err := env.data.InsertAccountPlan(store.AccountPlan{
		AccountID:        env.accountID,
		GrantID:          grantID,
		Title:            "IEPL 专线",
		PlanName:         "iepl",
		ServiceStatus:    "normal",
		ExpiresAt:        time.Now().Add(30 * 24 * time.Hour).Unix(),
		DeviceLimit:      3,
		TrafficLimitBytes: 100 << 30,
		UpstreamURL:      upstreamURL,
	}); err != nil {
		t.Fatalf("插入套餐失败：%v", err)
	}

	return grantID
}

// TestConfigFallsBackToStoredCopy 是这次修复的正面用例。
func TestConfigFallsBackToStoredCopy(t *testing.T) {
	env := setupEnv(t)
	token := env.registerAndLogin(t)

	grantID := grantIEPLPlan(t, env, unreachablePlanURL)

	// 磁盘上留着一份历史上成功拉取的副本（指纹与当前地址一致）。
	if err := env.data.SaveUpstreamCache(store.UpstreamCacheEntry{
		Key:       store.UpstreamFingerprint(unreachablePlanURL, ""),
		Label:     "IEPL 专线",
		Body:      []byte(storedCopyBody),
		FetchedAt: time.Now().Unix(),
	}); err != nil {
		t.Fatalf("写入落盘副本失败：%v", err)
	}

	payload := configPayload(env, t)
	payload["planId"] = grantID

	data := env.fetchConfig(t, token, payload)
	body := env.decryptConfig(t, data)

	if !strings.Contains(body, "落盘节点-香港") {
		t.Fatalf("上游连不通时应下发落盘副本里的节点，实际配置：\n%s", body)
	}
}

// TestConfigWithoutMatchingStoredCopyStillFails 是**安全**用例。
//
// 磁盘上的副本属于另一个地址时不许拿来用：那会把另一个机场（多半已过期
// 或已欠费）的节点发出去，而界面上一片正常 —— 这种"能连但全不通"
// 比直接报错难查得多。
func TestConfigWithoutMatchingStoredCopyStillFails(t *testing.T) {
	env := setupEnv(t)
	token := env.registerAndLogin(t)

	grantID := grantIEPLPlan(t, env, unreachablePlanURL)

	// 副本属于**另一个**地址（指纹不同）。
	if err := env.data.SaveUpstreamCache(store.UpstreamCacheEntry{
		Key:  store.UpstreamFingerprint("https://another-airport.example.com/sub", ""),
		Body: []byte(storedCopyBody),
	}); err != nil {
		t.Fatalf("写入落盘副本失败：%v", err)
	}

	payload := configPayload(env, t)
	payload["planId"] = grantID

	status, response := env.call(t, http.MethodPost, "/api/v1/config", payload, token)
	if status == http.StatusOK {
		t.Fatal("没有匹配的副本时不该config delivered（那会把别的机场的节点发出去）")
	}

	assertErrorCode(t, response, cncp.CodeUpstreamError)
}
