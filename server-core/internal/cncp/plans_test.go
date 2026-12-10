package cncp_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/cupzz/cncp-server/internal/store"
)

// ===========================================================================
// GET /api/v1/plans —— 客户端「套餐」页的数据源
// ===========================================================================
// 契约见 docs/套餐页-服务端套餐目录.md。这里钉四件事：
//
//  1. **公开无鉴权**：不带任何 token 也能取到（用户买之前还没登录）
//  2. 只返回 listed=1，且按 sort_order, id 升序
//  3. 空目录返回 `plans: []`（200），不是 404、也不是 null
//  4. 方法不对 → 405（不是 404）
//
// 走真实 HTTP 而不是直接调 Service：JSON 字段名、状态码这些
// 只有经过序列化与路由才可能出错，而它们恰恰是客户端唯一的依据。

// TestStorefrontPlansIsPublicAndFiltersListed 覆盖"谁能看到"与"按什么顺序"。
func TestStorefrontPlansIsPublicAndFiltersListed(t *testing.T) {
	env := setupEnv(t)

	// 一条上架的、一条没上架的、两条排序并列的。
	// 插入顺序故意与期望的展示顺序不同。
	for _, plan := range []store.Plan{
		{Name: "later", Title: "后一档", Listed: true, SortOrder: 30, PriceCents: 1990,
			DurationDays: 30, DeviceLimit: 3, TrafficLimitBytes: 200 * 1024 * 1024 * 1024},
		{Name: "hidden", Title: "内部测试", Listed: false, SortOrder: 0,
			DurationDays: 1, DeviceLimit: 0, TrafficLimitBytes: 0},
		{Name: "first", Title: "第一档", Listed: true, SortOrder: 10, PriceCents: 990,
			DurationDays: 30, DeviceLimit: 2, TrafficLimitBytes: 100 * 1024 * 1024 * 1024},
		{Name: "tie-a", Title: "并列 A", Listed: true, SortOrder: 20, PriceCents: 0},
		{Name: "tie-b", Title: "并列 B", Listed: true, SortOrder: 20, PriceCents: 0},
	} {
		if err := env.data.UpsertPlan(plan); err != nil {
			t.Fatalf("写入套餐 %q 失败：%v", plan.Name, err)
		}
	}

	// 不带 token（未登录）
	status, response := env.call(t, http.MethodGet, "/api/v1/plans", nil, "")
	if status != http.StatusOK {
		t.Fatalf("/plans 应 200（公开接口），实际 %d：%v", status, response)
	}

	if ok, _ := response["ok"].(bool); !ok {
		t.Errorf("信封 ok 应为 true，实际 %v", response["ok"])
	}

	data, _ := response["data"].(map[string]any)
	rawPlans, ok := data["plans"].([]any)
	if !ok {
		t.Fatalf("data.plans 应当是数组，实际 %T：%v", data["plans"], data["plans"])
	}

	names := make([]string, 0, len(rawPlans))
	for _, item := range rawPlans {
		plan, _ := item.(map[string]any)
		name, _ := plan["name"].(string)
		names = append(names, name)
	}

	want := []string{"first", "tie-a", "tie-b", "later"}
	if len(names) != len(want) {
		t.Fatalf("应返回 %d 条上架套餐（%v），实际 %d 条：%v", len(want), want, len(names), names)
	}
	for index := range want {
		if names[index] != want[index] {
			t.Errorf("第 %d 条是 %q，期望 %q（完整顺序 %v）", index+1, names[index], want[index], names)
		}
	}

	if names[len(names)-1] == "hidden" {
		t.Error("listed=false 的套餐不该出现在公开目录里")
	}

	// 第一条的**每一个字段**都要对：客户端是强类型反序列化，
	// 字段名错一个字母整条记录就读不出来。
	first, _ := rawPlans[0].(map[string]any)
	expected := map[string]any{
		"name":              "first",
		"title":             "第一档",
		"durationDays":      float64(30),
		"deviceLimit":       float64(2),
		"trafficLimitBytes": float64(100 * 1024 * 1024 * 1024),
		"priceCents":        float64(990),
		"sortOrder":         float64(10),
	}
	for key, want := range expected {
		if got := first[key]; got != want {
			t.Errorf("plans[0].%s = %v，期望 %v", key, got, want)
		}
	}
	if id, ok := first["id"].(float64); !ok || id <= 0 {
		t.Errorf("plans[0].id 应当是正整数，实际 %v", first["id"])
	}
}

// TestStorefrontPlansWireFormatIsExactlyTheContract 钉住字段名集合。
//
// 多一个字段不会让客户端坏掉，但"少一个"或"改了名字"会。
// 这里两边都管：期望的 8 个必须都在，**并且**没有多余的
// （多出来的通常意味着有人把 store.Plan 直接序列化了 ——
//  那会把 rewrite_profile_id 之类的内部配置漏到公开接口里）。
func TestStorefrontPlansWireFormatIsExactlyTheContract(t *testing.T) {
	env := setupEnv(t)

	if err := env.data.UpsertPlan(store.Plan{
		Name: "standard", Title: "标准版 100G", Listed: true, SortOrder: 10, PriceCents: 990,
		DurationDays: 30, DeviceLimit: 2, TrafficLimitBytes: 100 * 1024 * 1024 * 1024,
	}); err != nil {
		t.Fatalf("写入套餐失败：%v", err)
	}

	status, raw, _ := env.getRaw(t, "/api/v1/plans")
	if status != http.StatusOK {
		t.Fatalf("/plans 应 200，实际 %d：%s", status, raw)
	}

	var decoded struct {
		OK   bool `json:"ok"`
		Data struct {
			Plans []map[string]json.RawMessage `json:"plans"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(raw), &decoded); err != nil {
		t.Fatalf("响应不是合法 JSON：%v\n%s", err, raw)
	}
	if !decoded.OK {
		t.Errorf("ok 应为 true：%s", raw)
	}
	if len(decoded.Data.Plans) != 1 {
		t.Fatalf("应有 1 条套餐，实际 %d 条：%s", len(decoded.Data.Plans), raw)
	}

	want := []string{
		"id", "name", "title", "durationDays", "deviceLimit",
		"trafficLimitBytes", "priceCents", "sortOrder",
	}
	for _, key := range want {
		if _, ok := decoded.Data.Plans[0][key]; !ok {
			t.Errorf("plans[0] 缺少字段 %q（客户端按它反序列化）", key)
		}
	}

	if len(decoded.Data.Plans[0]) != len(want) {
		keys := make([]string, 0, len(decoded.Data.Plans[0]))
		for key := range decoded.Data.Plans[0] {
			keys = append(keys, key)
		}
		t.Errorf("plans[0] 有 %d 个字段（%v），契约只允许 %d 个 —— "+
			"多出来的通常意味着内部字段被直接序列化进了公开接口", len(keys), keys, len(want))
	}
}

// TestStorefrontPlansEmptyIsArrayNot404：没有上架套餐时是 200 + `plans: []`。
//
// 为什么不能是 404：客户端把 404 当成"服务端太老/接口不存在"，
// 会显示「暂时取不到套餐」；而"本站暂时没挂套餐"是正常业务状态，
// 两者在用户眼里必须不一样。
func TestStorefrontPlansEmptyIsArrayNot404(t *testing.T) {
	env := setupEnv(t)

	// 注意：setupEnv 里有套餐**分配**（account_plans），但没有任何 plans 模板，
	// 所以目录天然是空的。
	status, raw, _ := env.getRaw(t, "/api/v1/plans")
	if status == http.StatusNotFound {
		t.Fatalf("空目录不该返回 404（客户端会显示「暂时取不到套餐」）：%s", raw)
	}
	if status != http.StatusOK {
		t.Fatalf("空目录应 200，实际 %d：%s", status, raw)
	}

	// 必须看**原始正文**：`plans: []` 与 `plans: null` 在 Go 解成值之后
	// 都是 nil 切片，只有在正文上才分得清。
	if !strings.Contains(raw, `"plans":[]`) {
		t.Errorf("空目录必须是 plans: []（不是 null、不是缺字段）：%s", raw)
	}
}

// TestStorefrontPlansMethodNotAllowed：只允许 GET，其它方法 405 而不是 404。
func TestStorefrontPlansMethodNotAllowed(t *testing.T) {
	env := setupEnv(t)

	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete} {
		status, response := env.call(t, method, "/api/v1/plans", map[string]any{}, "")
		if status == http.StatusNotFound {
			t.Errorf("%s /api/v1/plans 应返回 405（路由存在但方法不对），实际 404 —— "+
				"客户端会把 404 当成「接口不存在」", method)

			continue
		}
		if status != http.StatusMethodNotAllowed {
			t.Errorf("%s /api/v1/plans 应 405，实际 %d：%v", method, status, response)
		}
	}

	// 405 要带 Allow 头：其它端点都是这么做的（见 WriteMethodNotAllowed）。
	status, _, header := env.callRaw(t, http.MethodPost, "/api/v1/plans", "")
	if status != http.StatusMethodNotAllowed {
		t.Errorf("POST 应 405，实际 %d", status)
	}
	if allow := header.Get("Allow"); allow != http.MethodGet {
		t.Errorf("405 的 Allow 头应为 GET，实际 %q", allow)
	}
}
