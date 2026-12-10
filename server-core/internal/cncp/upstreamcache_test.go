package cncp_test

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

// ===========================================================================
// 上游订阅缓存
// ===========================================================================
//
// 这些用例钉的是一件事：**「连接慢」不该由用户来承担**。
//
// 背景（实测，服务器本机到上游）：
//
//	DNS 241ms + TCP 连接 188ms + TLS 握手 452ms + 首字节 → 总计 1216ms
//
// 而这是**每一次取配置**都要走的一遍 —— 用户每点一次「连接」就等一次。
// 缓存之后，绝大多数连接不该再产生任何上游请求。
//
// 光测"命中缓存"是不够的：真正决定体感的是**缓存过期的那一刻**该怎么办。
// 如果过期就同步去取，那么用户少的时候（几分钟才连一次）缓存永远命中不了，
// 用户感受到的仍然是每次连接都卡 1.2 秒 —— 等于没做。
// 所以下面最重要的两条是「过期先给旧副本」和「并发只发一次请求」。

// configPayload 拼一个取配置的请求体。
func configPayload(env *testEnv, t *testing.T) map[string]any {
	t.Helper()

	return map[string]any{
		"deviceId": env.deviceID,
		"planId":   env.grantID,
		"nonce":    hex.EncodeToString(randomBytes(t, 16)),
		"ts":       time.Now().Unix(),
		"format":   "clash",
	}
}

// TestUpstreamCacheServesRepeatsFromCache 是缓存最基本的承诺：
// 连续取两次配置，上游只该被请求一次。
func TestUpstreamCacheServesRepeatsFromCache(t *testing.T) {
	env := setupEnv(t)
	token := env.registerAndLogin(t)

	env.fetchConfig(t, token, configPayload(env, t))
	afterFirst := env.upstreamHits.Load()

	if afterFirst == 0 {
		t.Fatal("第一次取配置应当真的去请求上游")
	}

	// 再来两次，都应当命中缓存
	env.fetchConfig(t, token, configPayload(env, t))
	env.fetchConfig(t, token, configPayload(env, t))

	if got := env.upstreamHits.Load(); got != afterFirst {
		t.Errorf("缓存命中的请求不该再打上游：第一次之后 %d 次，现在 %d 次", afterFirst, got)
	}
}

// TestUpstreamCacheServesStaleThenRefreshes 是**最关键的一条**。
//
// 缓存过期时，用户必须立刻拿到（稍旧的）节点列表，而不是为此等一次
// 跨公网往返。刷新放到后台去做。
//
// 这条同时验证了后台刷新确实会把新内容换进来 ——
// 只"发出去不等"是不够的，那样缓存会永远停在旧内容上。
func TestUpstreamCacheServesStaleThenRefreshes(t *testing.T) {
	env := setupEnv(t)
	token := env.registerAndLogin(t)

	// TTL 设成 1 秒，让"过期"这件事在测试里等得起
	if err := env.data.SetSetting("upstream_cache_seconds", "1", "public"); err != nil {
		t.Fatalf("写入设置失败：%v", err)
	}

	first := env.decryptConfig(t, env.fetchConfig(t, token, configPayload(env, t)))
	if !strings.Contains(first, "香港 01") {
		t.Fatalf("第一份配置里应当有「香港 01」：%s", first)
	}

	// 上游换了一份内容
	env.upstreamBody.Store(`proxies:
  - {name: "东京 01", type: ss, server: tk1.example.com, port: 443, cipher: aes-256-gcm, password: p1}
proxy-groups:
  - {name: "节点选择", type: select, proxies: ["东京 01"]}
rules:
  - MATCH,节点选择
`)

	// 等过期
	time.Sleep(1100 * time.Millisecond)

	// 这一发**必须立刻**拿到旧内容（香港 01），并且触发后台刷新
	stale := env.decryptConfig(t, env.fetchConfig(t, token, configPayload(env, t)))
	if !strings.Contains(stale, "香港 01") {
		t.Errorf("过期时应当先把旧副本发出去（香港 01），实际拿到：%s", stale)
	}

	// 后台刷新是异步的，等它完成
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)

		current := env.decryptConfig(t, env.fetchConfig(t, token, configPayload(env, t)))
		if strings.Contains(current, "东京 01") {
			return
		}
	}

	t.Error("后台刷新始终没有把新内容换进缓存 —— 缓存会永远停在旧内容上")
}

// TestUpstreamCacheKeepsServingWhenUpstreamIsDown 验证上游抖动时的行为。
//
// 上游挂掉时，让所有用户都连不上是**最糟的选择**：他们手里的旧节点
// 多半还是能用的。所以有旧副本就一定继续发。
func TestUpstreamCacheKeepsServingWhenUpstreamIsDown(t *testing.T) {
	env := setupEnv(t)
	token := env.registerAndLogin(t)

	if err := env.data.SetSetting("upstream_cache_seconds", "1", "public"); err != nil {
		t.Fatalf("写入设置失败：%v", err)
	}

	env.fetchConfig(t, token, configPayload(env, t))

	// 上游挂了
	env.upstreamDown.Store(true)
	time.Sleep(1100 * time.Millisecond)

	status, response := env.call(t, http.MethodPost, "/api/v1/config", configPayload(env, t), token)
	if status != http.StatusOK {
		t.Fatalf("有旧副本时上游挂了也该照常出配置，实际 %d：%v", status, response)
	}

	data, _ := response["data"].(map[string]any)
	if plain := env.decryptConfig(t, data); !strings.Contains(plain, "香港 01") {
		t.Errorf("应当继续发旧副本，实际：%s", plain)
	}
}

// TestUpstreamCacheCanBeDisabled 验证 upstream_cache_seconds=0 真的关掉缓存。
//
// 留这个开关是为了万一个别上游的节点列表变化极快、站长宁可慢也要新鲜。
// 关掉之后行为必须与加缓存之前**完全一致** —— 每次取都真请求。
func TestUpstreamCacheCanBeDisabled(t *testing.T) {
	env := setupEnv(t)
	token := env.registerAndLogin(t)

	if err := env.data.SetSetting("upstream_cache_seconds", "0", "public"); err != nil {
		t.Fatalf("写入设置失败：%v", err)
	}

	env.fetchConfig(t, token, configPayload(env, t))
	first := env.upstreamHits.Load()

	env.fetchConfig(t, token, configPayload(env, t))
	second := env.upstreamHits.Load()

	if second <= first {
		t.Errorf("关掉缓存后每次取配置都该真请求上游：%d -> %d", first, second)
	}
}

// TestUpstreamCacheSingleFlight 验证并发时不会同时向上游发一堆请求。
//
// 服务刚起来、缓存还空着的时候，如果 10 台设备同时连接就发 10 个请求，
// 上游多半会限速甚至封掉这条线路 —— 而那是站长花钱买的。
func TestUpstreamCacheSingleFlight(t *testing.T) {
	env := setupEnv(t)
	token := env.registerAndLogin(t)

	const concurrent = 8

	// ⚠️ 每个请求必须用**不同的 nonce**：服务端有防重放，重复的 nonce 会被
	// 直接拒掉，那些请求就根本到不了上游 —— 测试会因为"请求全失败了"
	// 而看似通过，什么都没验证到。
	payloads := make([][]byte, concurrent)
	for i := range payloads {
		encoded, err := json.Marshal(configPayload(env, t))
		if err != nil {
			t.Fatalf("序列化请求失败：%v", err)
		}

		payloads[i] = encoded
	}

	var (
		wg    sync.WaitGroup
		start = make(chan struct{})
	)

	for i := 0; i < concurrent; i++ {
		wg.Add(1)

		go func(body []byte) {
			defer wg.Done()

			<-start

			// 这里**不能**用 env.call：它内部会 t.Fatalf，
			// 而从非测试 goroutine 调用 t.Fatalf 是未定义行为。
			request, err := http.NewRequest(
				http.MethodPost, env.server.URL+"/api/v1/config", bytes.NewReader(body))
			if err != nil {
				return
			}
			request.Header.Set("Content-Type", "application/json")
			request.Header.Set("Authorization", "Bearer "+token)

			response, err := env.server.Client().Do(request)
			if err != nil {
				return
			}
			_, _ = io.Copy(io.Discard, response.Body)
			response.Body.Close()
		}(payloads[i])
	}

	close(start)
	wg.Wait()

	// 同步路径是串行的：第一个发请求，其余等锁后直接用结果。
	// 放宽到 2 是给"后台预热刚好也在跑"留余量 —— 但绝不能是 8。
	if got := env.upstreamHits.Load(); got > 2 {
		t.Errorf("%d 个并发取配置最多只该打上游 1～2 次，实际 %d 次", concurrent, got)
	}
}

// TestUpstreamCacheKeyIncludesUserAgent 验证换了 User-Agent 之后不会拿旧缓存。
//
// 上游经常按 UA 下发不同的配置（有的按 UA 给不同地区）。UA 变了还用旧缓存，
// 表现是"改了 UA 但节点没变"，站长会以为设置没生效。
func TestUpstreamCacheKeyIncludesUserAgent(t *testing.T) {
	env := setupEnv(t)
	token := env.registerAndLogin(t)

	env.fetchConfig(t, token, configPayload(env, t))
	before := env.upstreamHits.Load()

	// 改上游的 UA
	upstreams, err := env.data.AllUpstreams()
	if err != nil || len(upstreams) == 0 {
		t.Fatalf("读取上游失败：%v", err)
	}

	item := upstreams[0]
	item.UserAgent = "clash-verge/v9.9.9"

	if err := env.data.UpsertUpstream(item); err != nil {
		t.Fatalf("更新上游失败：%v", err)
	}

	env.fetchConfig(t, token, configPayload(env, t))

	if got := env.upstreamHits.Load(); got <= before {
		t.Error("改了 User-Agent 之后必须重新去上游取，不能继续用旧缓存")
	}
}
