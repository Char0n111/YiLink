package cncp_test

import (
	"net/http"
	"testing"
)

// ===========================================================================
// meta.purchaseUrl —— 购买页地址
// ===========================================================================
// 契约（docs/套餐页-服务端套餐目录.md 2.3）：
//
//	设置项 purchase_url（后台「站点设置」）
//	/api/v1/meta 的 data 里同时给两份：
//	  顶层  "purchaseUrl"：非空 → 客户端用浏览器打开；空串 → 弹客服 QQ 弹窗
//	  contact.purchaseUrl：同一个值（与 qqNumber / contact.qq 的双份理由一致）
//
// 为什么值得单独测：客户端就是靠"它是不是空串"决定点击行为的。
// 如果服务端把"没配"发成 null、或者干脆不带这个键，
// 客户端拿到的不是"没配"而是"解析失败/未知"，行为就不确定了。

// TestMetaCarriesPurchaseURLWhenConfigured：配了就要原样下发（两份都对）。
func TestMetaCarriesPurchaseURLWhenConfigured(t *testing.T) {
	env := setupEnv(t)

	const want = "https://pay.example.com/buy?from=client"
	if err := env.data.SetSetting("purchase_url", want, "public"); err != nil {
		t.Fatalf("写入 purchase_url 失败：%v", err)
	}

	status, response := env.call(t, http.MethodGet, "/api/v1/meta", nil, "")
	if status != http.StatusOK {
		t.Fatalf("meta 应 200，实际 %d：%v", status, response)
	}

	data, _ := response["data"].(map[string]any)
	if got, _ := data["purchaseUrl"].(string); got != want {
		t.Errorf("meta.purchaseUrl = %q，期望 %q", got, want)
	}

	contact, _ := data["contact"].(map[string]any)
	if got, _ := contact["purchaseUrl"].(string); got != want {
		t.Errorf("meta.contact.purchaseUrl = %q，期望 %q（两份必须是同一个值）", got, want)
	}
}

// TestMetaPurchaseURLIsEmptyStringWhenUnset：没配时是**空串**，不是缺字段/ null。
//
// 客户端判断的是 `!string.IsNullOrEmpty(purchaseUrl)`。
// 字段缺失在 Windows 那边反序列化出来也是 null → 再转成 ""，看起来一样；
// 但安卓的 JSON 库、以及以后别的客户端未必如此，所以服务端必须**始终**
// 带这个键、且空的时候是空串。
func TestMetaPurchaseURLIsEmptyStringWhenUnset(t *testing.T) {
	env := setupEnv(t)

	// 不写 purchase_url，保持默认（没有任何值）
	status, response := env.call(t, http.MethodGet, "/api/v1/meta", nil, "")
	if status != http.StatusOK {
		t.Fatalf("meta 应 200，实际 %d：%v", status, response)
	}

	data, _ := response["data"].(map[string]any)

	value, exists := data["purchaseUrl"]
	if !exists {
		t.Fatal("meta 必须始终带 purchaseUrl 字段（未配置时为空串）")
	}
	if got, ok := value.(string); !ok || got != "" {
		t.Errorf("未配置时 meta.purchaseUrl 应为空串，实际 %#v", value)
	}

	contact, _ := data["contact"].(map[string]any)
	contactValue, exists := contact["purchaseUrl"]
	if !exists {
		t.Fatal("meta.contact 必须始终带 purchaseUrl 字段（未配置时为空串）")
	}
	if got, ok := contactValue.(string); !ok || got != "" {
		t.Errorf("未配置时 meta.contact.purchaseUrl 应为空串，实际 %#v", contactValue)
	}
}

// TestMetaPurchaseURLTrimsPastedWhitespace：粘贴带换行的地址要被清掉。
//
// 这是站长最常犯的错：从别处复制地址时尾巴上带一个换行/空格。
// 带换行的 URL 在客户端打开就是「地址无效」，而站长看着后台里
// 那一栏"明明填了"，完全查不出原因。
func TestMetaPurchaseURLTrimsPastedWhitespace(t *testing.T) {
	env := setupEnv(t)

	if err := env.data.SetSetting("purchase_url", "  https://pay.example.com/buy\n", "public"); err != nil {
		t.Fatalf("写入 purchase_url 失败：%v", err)
	}

	_, response := env.call(t, http.MethodGet, "/api/v1/meta", nil, "")
	data, _ := response["data"].(map[string]any)

	if got, _ := data["purchaseUrl"].(string); got != "https://pay.example.com/buy" {
		t.Errorf("meta.purchaseUrl = %q，期望去掉首尾空白后的地址", got)
	}

	// 清空之后要变回空串（站长换主意 = 回到弹客服 QQ 的行为）
	if err := env.data.SetSetting("purchase_url", "", "public"); err != nil {
		t.Fatalf("清空 purchase_url 失败：%v", err)
	}

	_, response = env.call(t, http.MethodGet, "/api/v1/meta", nil, "")
	data, _ = response["data"].(map[string]any)
	if got, _ := data["purchaseUrl"].(string); got != "" {
		t.Errorf("清空后 meta.purchaseUrl 应为空串，实际 %q", got)
	}
}
