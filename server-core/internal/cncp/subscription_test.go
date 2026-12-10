package cncp_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/cupzz/cncp-server/internal/store"
)

// ===========================================================================
// 公开订阅链接 `/s/{slug}`
// ===========================================================================
// 这是**第三方 Clash 客户端**在拉的接口（FlClash / Clash Verge /
// ClashMetaForAndroid），不经过 cncp/v1，也不是我们的自研客户端在用。
//
// 所以测试要盯的是那些"第三方客户端看得见"的东西：
//   - HTTP 状态码（它们按状态码判断，不看响应体）
//   - Content-Type 必须是 YAML
//   - subscription-userinfo 头（客户端靠它显示已用/总量/到期）
//   - 正文必须是可用的 YAML（有 proxies）
//
// 线上 7 天里这条路由有 140 次请求。它一旦 404，那些用户的节点
// 会在下一次自动刷新（20 分钟）时集体消失。

// insertPublicLink 造一条公开订阅链接。
func insertPublicLink(t *testing.T, env *testEnv, slug string, mutate func(*store.PublicLink)) {
	t.Helper()

	now := time.Now().Unix()
	upstreamID := int64(1)

	link := store.PublicLink{
		Slug:          slug,
		Title:         "测试订阅",
		Enabled:       true,
		ServiceStatus: "normal",
		UpstreamID:    &upstreamID,
		CreatedAt:     now,
		UpdatedAt:     now,
	}

	if mutate != nil {
		mutate(&link)
	}

	if err := env.data.UpsertPublicLink(link); err != nil {
		t.Fatalf("写入公开链接失败：%v", err)
	}
}

func TestPublicSubscriptionServesYAML(t *testing.T) {
	env := setupEnv(t)
	insertPublicLink(t, env, "pub-basic", nil)

	status, body, header := env.getRaw(t, "/s/pub-basic")

	if status != http.StatusOK {
		t.Fatalf("公开订阅应返回 200，实际 %d：%s", status, truncate(body, 200))
	}

	// Content-Type：第三方客户端按它决定怎么解析。
	if contentType := header.Get("Content-Type"); !strings.HasPrefix(contentType, "text/yaml") {
		t.Errorf("Content-Type 应是 text/yaml，实际 %q", contentType)
	}

	// 正文必须是可用的 YAML。
	if !strings.Contains(body, "proxies:") {
		t.Errorf("响应正文里没有 proxies 段：%s", truncate(body, 300))
	}
	if !strings.Contains(body, "香港 01") {
		t.Errorf("上游节点没有出现在订阅里：%s", truncate(body, 300))
	}

	// 被改写档案排除的节点不该出现。
	//
	// 这条链接**没有**关联改写档案，所以"过期"节点应该在 ——
	// 反过来正好证明改写不是无条件生效的。
	if !strings.Contains(body, "过期 剩余 1 天") {
		t.Error("没有关联改写档案时不该排除任何节点")
	}

	// ---- 第三方客户端依赖的响应头 ----
	if disposition := header.Get("Content-Disposition"); !strings.Contains(disposition, "attachment") {
		t.Errorf("缺少 Content-Disposition: %q", disposition)
	}
	if profileTitle := header.Get("Profile-Title"); !strings.HasPrefix(profileTitle, "base64:") {
		t.Errorf("Profile-Title 应是 base64: 前缀，实际 %q", profileTitle)
	}

	userInfo := header.Get("subscription-userinfo")
	for _, field := range []string{"upload=", "download=", "total=", "expire="} {
		if !strings.Contains(userInfo, field) {
			t.Errorf("subscription-userinfo 缺少 %s：%q", field, userInfo)
		}
	}

	// 订阅内容绝不能被缓存。
	if cacheControl := header.Get("Cache-Control"); !strings.Contains(cacheControl, "no-store") {
		t.Errorf("订阅响应必须 no-store，实际 %q", cacheControl)
	}
}

func TestPublicSubscriptionAppliesRewriteProfile(t *testing.T) {
	env := setupEnv(t)
	insertPublicLink(t, env, "pub-rewrite", func(link *store.PublicLink) {
		profile, err := env.data.CreateRewriteProfile(store.RewriteProfile{
			Name:            "订阅档案",
			ExcludedProxies: `["过期"]`,
			GroupRenames:    `{"节点选择":"我的节点"}`,
			ShowTrafficNode: false,
			ShowExpireNode:  false,
		})
		if err != nil {
			t.Fatalf("建改写档案失败：%v", err)
		}
		link.RewriteProfileID = &profile
	})

	status, body, _ := env.getRaw(t, "/s/pub-rewrite")
	if status != http.StatusOK {
		t.Fatalf("应返回 200，实际 %d：%s", status, truncate(body, 200))
	}

	if strings.Contains(body, "过期 剩余 1 天") {
		t.Error("被档案排除的节点仍然出现（改写没生效）")
	}
	if !strings.Contains(body, "我的节点") {
		t.Error("节点组重命名没有生效")
	}
}

func TestPublicSubscriptionStatusCodes(t *testing.T) {
	env := setupEnv(t)

	insertPublicLink(t, env, "pub-ok", nil)
	insertPublicLink(t, env, "pub-disabled", func(link *store.PublicLink) {
		link.Enabled = false
	})
	insertPublicLink(t, env, "pub-stopped", func(link *store.PublicLink) {
		link.ServiceStatus = "stopped"
	})
	insertPublicLink(t, env, "pub-maintenance", func(link *store.PublicLink) {
		link.ServiceStatus = "maintenance"
	})
	insertPublicLink(t, env, "pub-expired", func(link *store.PublicLink) {
		past := time.Now().Add(-time.Hour).Unix()
		link.ExpiresAt = &past
	})

	cases := []struct {
		name   string
		slug   string
		status int
		// 未启用的链接对外必须表现为"不存在"，而不是"被关了" ——
		// 403 等于确认了这个 slug 存在，而 slug 不该能被探测。
		why string
	}{
		{"不存在的 slug", "pub-missing", http.StatusNotFound, "第三方客户端按 404 决定删不删订阅"},
		{"未启用的链接", "pub-disabled", http.StatusNotFound, "对外表现为不存在，不泄露 slug 是否存在"},
		{"已停止服务", "pub-stopped", http.StatusForbidden, "403 让客户端保留订阅但报错"},
		{"维护中", "pub-maintenance", http.StatusServiceUnavailable, "503 让客户端稍后重试而不是删掉"},
		{"已到期", "pub-expired", http.StatusForbidden, "与现有实现一致"},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			status, body, _ := env.getRaw(t, "/s/"+testCase.slug)
			if status != testCase.status {
				t.Errorf("应返回 %d（%s），实际 %d：%s",
					testCase.status, testCase.why, status, truncate(body, 120))
			}
			// 错误响应必须是纯文本：第三方客户端不理解我们的 JSON 信封，
			// 返回 JSON 会让它把"订阅被停用"显示成"格式错误"。
			if strings.HasPrefix(strings.TrimSpace(body), "{") {
				t.Errorf("错误响应不该是 JSON：%s", truncate(body, 120))
			}
		})
	}

	t.Run("维护中要带 Retry-After", func(t *testing.T) {
		_, _, header := env.getRaw(t, "/s/pub-maintenance")
		if header.Get("Retry-After") != "3600" {
			t.Errorf("维护中应带 Retry-After: 3600，实际 %q", header.Get("Retry-After"))
		}
	})

	t.Run("只接受 GET/HEAD", func(t *testing.T) {
		status, _, header := env.callRaw(t, http.MethodPost, "/s/pub-ok", "")
		if status != http.StatusMethodNotAllowed {
			t.Errorf("POST 应返回 405，实际 %d", status)
		}
		if allow := header.Get("Allow"); !strings.Contains(allow, "GET") {
			t.Errorf("405 应带 Allow 头，实际 %q", allow)
		}
	})

	t.Run("HEAD 返回头但没有正文", func(t *testing.T) {
		status, body, header := env.callRaw(t, http.MethodHead, "/s/pub-ok", "")
		if status != http.StatusOK {
			t.Fatalf("HEAD 应返回 200，实际 %d", status)
		}
		if body != "" {
			t.Errorf("HEAD 不该有正文，实际 %d 字节", len(body))
		}
		if !strings.Contains(header.Get("subscription-userinfo"), "total=") {
			t.Error("HEAD 也应该带 subscription-userinfo 头")
		}
	})
}

func TestPublicSubscriptionEnforcesTrafficLimit(t *testing.T) {
	env := setupEnv(t)

	// 上游桩报的是"整条线路"的用量：upload=1000; download=2000（合计 3000）。
	// 这里把链接的上限设成比它小，第一次拉取就会立刻判定超额。
	insertPublicLink(t, env, "pub-over", func(link *store.PublicLink) {
		link.TrafficLimitBytes = 100
	})

	// 第一次：建立基线（基线 = 当前用量），已用量因此是 0。
	status, _, _ := env.getRaw(t, "/s/pub-over")
	if status != http.StatusOK {
		t.Fatalf("首次拉取应成功（基线刚建立），实际 %d", status)
	}

	// 现在把基线压回 0，模拟"上游累计用量涨上去了"。
	if _, err := env.data.DB().Exec(
		`UPDATE link_usage SET baseline_bytes = 0 WHERE slug = 'pub-over'`); err != nil {
		t.Fatalf("改基线失败：%v", err)
	}

	status, body, _ := env.getRaw(t, "/s/pub-over")
	if status != http.StatusForbidden {
		t.Errorf("用量超额应返回 403，实际 %d：%s", status, truncate(body, 120))
	}
}

// TestPublicSubscriptionEnforcesLimitWithoutLinkedUpstream 是线上真机发现的那个 bug。
//
// ===========================================================================
// 背景
// ===========================================================================
// 线上 4 条公开链接里有 3 条**没有关联上游**（各自带一份快照地址），
// 而它们都配了 250 GB 的流量上限。
//
// 第一版把用量基线记在 `upstream_usage` 里，那张表的 upstream_id 有外键约束 ——
// 没有关联上游的链接根本落不了行，于是：
//
//	基线永远是"当前用量" → 已用量永远是 0 → **流量上限永远不生效**
//
// 这条测试专门盯"没有 upstream_id 的链接也要能限流"。
func TestPublicSubscriptionEnforcesLimitWithoutLinkedUpstream(t *testing.T) {
	env := setupEnv(t)

	insertPublicLink(t, env, "pub-nolink", func(link *store.PublicLink) {
		// 关键：没有关联上游，只用自带地址。
		link.UpstreamID = nil
		link.UpstreamURL = env.upstreamURL
		link.TrafficLimitBytes = 100
	})

	// 首次拉取建立基线。
	status, _, _ := env.getRaw(t, "/s/pub-nolink")
	if status != http.StatusOK {
		t.Fatalf("首次拉取应成功，实际 %d", status)
	}

	// 基线必须真的被记下来了 —— 这是这个 bug 的核心。
	usage, err := env.data.LinkUsageFor("pub-nolink")
	if err != nil {
		t.Fatalf("没有关联上游的链接也必须记基线（否则流量上限永不生效）：%v", err)
	}
	if usage.BaselineBytes <= 0 {
		t.Errorf("基线应记成上游当前用量，实际 %d", usage.BaselineBytes)
	}

	// 上游累计用量涨上去之后必须判超额。
	if _, err := env.data.DB().Exec(
		`UPDATE link_usage SET baseline_bytes = 0 WHERE slug = 'pub-nolink'`); err != nil {
		t.Fatalf("改基线失败：%v", err)
	}

	status, body, _ := env.getRaw(t, "/s/pub-nolink")
	if status != http.StatusForbidden {
		t.Errorf("没有关联上游的链接也必须限流，实际 %d：%s", status, truncate(body, 120))
	}
}

// TestPublicSubscriptionBaselineIsPerLink 验证基线按链接分开记。
//
// 若基线记成共享的，第二条链接一上来就会被算成"已经用了第一条的量"，
// 于是它无端超额。这是"多用户共用一条上游"场景下最容易出的错。
func TestPublicSubscriptionBaselineIsPerLink(t *testing.T) {
	env := setupEnv(t)

	insertPublicLink(t, env, "pub-a", func(link *store.PublicLink) {
		link.TrafficLimitBytes = 1000
	})
	insertPublicLink(t, env, "pub-b", func(link *store.PublicLink) {
		link.TrafficLimitBytes = 1000
	})

	// 先让 A 建立基线，再把 A 的基线压到 0（A 用超）。
	env.getRaw(t, "/s/pub-a")
	if _, err := env.data.DB().Exec(
		`UPDATE link_usage SET baseline_bytes = 0 WHERE slug = 'pub-a'`); err != nil {
		t.Fatalf("改基线失败：%v", err)
	}

	// A 超了。
	if status, _, _ := env.getRaw(t, "/s/pub-a"); status != http.StatusForbidden {
		t.Errorf("A 应已超额，实际 %d", status)
	}

	// B 是首次拉取，应该正常拿到配置。
	status, body, _ := env.getRaw(t, "/s/pub-b")
	if status != http.StatusOK {
		t.Errorf("B 不该受 A 的用量影响，实际 %d：%s", status, truncate(body, 120))
	}

	// 两条链接各有各的基线行。
	var count int
	if err := env.data.DB().QueryRow(`SELECT COUNT(*) FROM link_usage`).Scan(&count); err != nil {
		t.Fatalf("统计失败：%v", err)
	}
	if count != 2 {
		t.Errorf("两条链接应有各自的基线行，实际 %d 行", count)
	}
}

func TestPublicSubscriptionUpstreamFailureIs502(t *testing.T) {
	env := setupEnv(t)

	// 指向一个拉不到的上游。
	insertPublicLink(t, env, "pub-bad", func(link *store.PublicLink) {
		link.UpstreamID = nil
		link.UpstreamURL = "http://127.0.0.1:1/definitely-not-listening"
	})

	status, body, _ := env.getRaw(t, "/s/pub-bad")
	if status != http.StatusBadGateway {
		t.Errorf("上游拉不到应返回 502，实际 %d：%s", status, truncate(body, 120))
	}
}

// TestPublicSubscriptionRespectsDisabledUpstream 验证停用上游真的生效。
//
// 站长停用一条线路的意图是"别再从这里出节点了"。如果代码在
// "关联的上游不可用"时回退到链接自带的旧地址，停用就静默失效了 ——
// 而这恰恰是最需要它生效的地方。
func TestPublicSubscriptionRespectsDisabledUpstream(t *testing.T) {
	env := setupEnv(t)
	insertPublicLink(t, env, "pub-disabled-upstream", func(link *store.PublicLink) {
		// 链接自带一份能用的地址，但关联的上游被停用了。
		link.UpstreamURL = "https://fallback.example.com/sub"
	})

	if _, err := env.data.DB().Exec(
		`UPDATE upstreams SET enabled = 0 WHERE id = 1`); err != nil {
		t.Fatalf("停用上游失败：%v", err)
	}

	status, body, _ := env.getRaw(t, "/s/pub-disabled-upstream")
	if status == http.StatusOK {
		t.Errorf("上游被停用后不该继续供节点（回退到旧地址等于停用失效）：%s",
			truncate(body, 200))
	}
	if status != http.StatusBadGateway {
		t.Errorf("应返回 502，实际 %d", status)
	}
}

/* ------------------------------------------------- 可空字段不能拿 0 顶替 */

// TestPlanNullabilityMatchesClients 守住 remainingDays / usedBytes 的可空语义。
//
// 三个已发布客户端都按 null 分支渲染：
//   - Windows FormatDays：null → "不限"，0 → "0 天"
//   - 安卓 formatDays：null → "长期有效"，0 → "今天到期"
//   - 网页 app.js：`!value` → "长期有效"
//
// 用 0 顶替会让"永不过期"的套餐显示成"今天到期" —— 一个看起来合理
// 但是错的结论，比缺字段更糟。
func TestPlanNullabilityMatchesClients(t *testing.T) {
	env := setupEnv(t)
	token := env.registerAndLogin(t)

	// 造一条**永不过期、不限流量**的套餐。
	if _, err := env.data.DB().Exec(
		`UPDATE account_plans SET expires_at = 0, traffic_limit_bytes = 0 WHERE grant_id = ?`,
		env.grantID); err != nil {
		t.Fatalf("修改套餐失败：%v", err)
	}

	status, response := env.call(t, http.MethodGet, "/api/v1/account", nil, token)
	if status != http.StatusOK {
		t.Fatalf("account 应返回 200，实际 %d", status)
	}

	data, _ := response["data"].(map[string]any)
	plans, _ := data["plans"].([]any)
	if len(plans) != 1 {
		t.Fatalf("应有 1 条套餐，实际 %d", len(plans))
	}
	plan, _ := plans[0].(map[string]any)

	// 字段必须**存在**，但值是 null。
	for _, key := range []string{"remainingDays", "usedBytes", "remainingBytes", "usedPercent"} {
		value, exists := plan[key]
		if !exists {
			t.Errorf("%s 字段必须存在（客户端用字段存在性判断）", key)

			continue
		}
		if value != nil {
			t.Errorf("永不过期/不限流量的套餐，%s 应为 null，实际 %v（0 会被客户端显示成「今天到期」）",
				key, value)
		}
	}

	// 反向：有到期时间与流量上限时必须是数字，不能还是 null。
	if _, err := env.data.DB().Exec(
		`UPDATE account_plans SET expires_at = ?, traffic_limit_bytes = 1000000 WHERE grant_id = ?`,
		time.Now().Add(10*24*time.Hour).Unix(), env.grantID); err != nil {
		t.Fatalf("修改套餐失败：%v", err)
	}

	_, response = env.call(t, http.MethodGet, "/api/v1/account", nil, token)
	data, _ = response["data"].(map[string]any)
	plans, _ = data["plans"].([]any)
	plan, _ = plans[0].(map[string]any)

	for _, key := range []string{"remainingDays", "usedBytes", "remainingBytes", "usedPercent"} {
		value, exists := plan[key]
		if !exists || value == nil {
			t.Errorf("有到期时间与流量上限时 %s 应是数字，实际 %v", key, value)

			continue
		}
		if _, ok := value.(float64); !ok {
			t.Errorf("%s 应是数字，实际 %T", key, value)
		}
	}

	if days, _ := plan["remainingDays"].(float64); days < 9 || days > 10 {
		t.Errorf("剩余天数应约为 10，实际 %v", plan["remainingDays"])
	}
}

// TestAccountNoticeDistinguishesPending 验证待审核账号的提示语不同。
func TestAccountNoticeDistinguishesPending(t *testing.T) {
	env := setupEnv(t)
	token := env.registerAndLogin(t)

	// 把账号改成待审核（并撤掉套餐，否则提示语不出现）。
	if _, err := env.data.DB().Exec(
		`UPDATE accounts SET status = 'pending' WHERE account_id = ?`, env.accountID); err != nil {
		t.Fatalf("改账号状态失败：%v", err)
	}
	if _, err := env.data.DB().Exec(
		`UPDATE account_plans SET revoked_at = ? WHERE grant_id = ?`,
		time.Now().Unix(), env.grantID); err != nil {
		t.Fatalf("撤销套餐失败：%v", err)
	}

	_, response := env.call(t, http.MethodGet, "/api/v1/account", nil, token)
	data, _ := response["data"].(map[string]any)

	notice, _ := data["notice"].(string)
	if notice == "" {
		t.Fatal("没有套餐时必须给出提示语")
	}
	if !strings.Contains(notice, "审核") {
		t.Errorf("待审核账号的提示应说明「等站长审核」，实际 %q", notice)
	}
}

// TestBareAPIV1AliasesMeta 验证裸 `/api/v1` 等价于 meta。
func TestBareAPIV1AliasesMeta(t *testing.T) {
	env := setupEnv(t)

	bareStatus, bareBody, _ := env.getRaw(t, "/api/v1")
	metaStatus, metaBody, _ := env.getRaw(t, "/api/v1/meta")

	if bareStatus != http.StatusOK {
		t.Fatalf("裸 /api/v1 应返回 200，实际 %d：%s", bareStatus, truncate(bareBody, 200))
	}
	if metaStatus != http.StatusOK {
		t.Fatalf("/api/v1/meta 应返回 200，实际 %d", metaStatus)
	}

	var bare, meta map[string]any
	if err := json.Unmarshal([]byte(bareBody), &bare); err != nil {
		t.Fatalf("裸 /api/v1 的响应不是合法 JSON：%v", err)
	}
	if err := json.Unmarshal([]byte(metaBody), &meta); err != nil {
		t.Fatalf("/api/v1/meta 的响应不是合法 JSON：%v", err)
	}

	bareData, _ := bare["data"].(map[string]any)
	metaData, _ := meta["data"].(map[string]any)

	if bareData["protocol"] != metaData["protocol"] {
		t.Errorf("裸 /api/v1 与 /api/v1/meta 的 protocol 不一致：%v vs %v",
			bareData["protocol"], metaData["protocol"])
	}
}
