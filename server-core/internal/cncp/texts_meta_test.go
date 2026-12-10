package cncp_test

import (
	"testing"
)

// ===========================================================================
// meta 的 texts 字段（客户端界面文案下发）
// ===========================================================================
// 设计：后台一个 JSON 设置（client_texts），meta 原样下发解析结果。
// 关键性质：**坏数据只会让字段缺失，永远不会让 meta 整个失败** ——
// meta 是所有客户端启动都要拉的公共接口，不能被一条写坏的 JSON 拖死。
func TestMetaTexts(t *testing.T) {
	setTexts := func(t *testing.T, env *testEnv, raw string) {
		t.Helper()

		if err := env.data.SetSetting("client_texts", raw, "public"); err != nil {
			t.Fatalf("写设置失败：%v", err)
		}
	}

	t.Run("没配置时不下发 texts", func(t *testing.T) {
		env := setupEnv(t)

		_, response := env.call(t, "GET", "/api/v1/meta", nil, "")
		data := response["data"].(map[string]any)
		if _, ok := data["texts"]; ok {
			t.Errorf("没配置时不应下发 texts，实际 %v", data["texts"])
		}
	})

	t.Run("合法 JSON 原样下发", func(t *testing.T) {
		env := setupEnv(t)
		setTexts(t, env, `{"state_connected":"已连接 ✓"}`)

		_, response := env.call(t, "GET", "/api/v1/meta", nil, "")
		data := response["data"].(map[string]any)
		texts, ok := data["texts"].(map[string]any)
		if !ok || texts["state_connected"] != "已连接 ✓" {
			t.Errorf("texts 应当下发覆盖文案，实际 %v", data["texts"])
		}
	})

	t.Run("坏 JSON 只丢文案不丢 meta", func(t *testing.T) {
		env := setupEnv(t)
		setTexts(t, env, `{"state_connected": 不是JSON`)

		_, response := env.call(t, "GET", "/api/v1/meta", nil, "")
		data := response["data"].(map[string]any)
		if _, ok := data["texts"]; ok {
			t.Errorf("坏 JSON 时不应下发 texts，实际 %v", data["texts"])
		}
		if data["siteName"] == "" || data["protocol"] == "" {
			t.Error("meta 其余字段必须照常下发（坏 JSON 不能拖死 meta）")
		}
	})

	t.Run("空键空值被滤掉", func(t *testing.T) {
		env := setupEnv(t)
		setTexts(t, env, `{"":"x","keep":"y","blank":""}`)

		_, response := env.call(t, "GET", "/api/v1/meta", nil, "")
		data := response["data"].(map[string]any)
		texts, ok := data["texts"].(map[string]any)
		if !ok || len(texts) != 1 || texts["keep"] != "y" {
			t.Errorf("空键/空值应当被滤掉，实际 %v", data["texts"])
		}
	})
}
