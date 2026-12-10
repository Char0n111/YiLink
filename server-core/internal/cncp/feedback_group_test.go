package cncp_test

import (
	"net/http"
	"strings"
	"testing"
)

// ===========================================================================
// meta.feedbackGroup —— 出错时「请添加反馈群【…】进行反馈」用的群号
// ===========================================================================
// 背景（2026-09 线上事故）：写死 provider 的 `Cipher.getInstance(..., "BC")`
// 在 Android 14+ 上抛 NoSuchAlgorithmException，用户取配置全部失败。
// 客户端现在把这类不可恢复的错误做成一个弹窗引导用户加群反馈 ——
// 群号由这里下发（后台 `feedback_group`），**不写死在客户端**。
//
// 这三条用例盯的是"下发链路"：新设置项优先、留空退回购买群、都没有时兜底。
// 任何一条坏了，用户在最需要找我们的时候会拿到一个空的或错的群号。

// TestMetaDeliversFeedbackGroup：后台配了 feedback_group 就以它为准。
func TestMetaDeliversFeedbackGroup(t *testing.T) {
	env := setupEnv(t)

	// 两个群号都配上，确保取的是新设置项而不是购买群
	for key, value := range map[string]string{
		"feedback_group":   "888777666",
		"contact_qq_group": "123456789",
	} {
		if err := env.data.SetSetting(key, value, "public"); err != nil {
			t.Fatalf("写入设置 %s 失败：%v", key, err)
		}
	}

	status, response := env.call(t, http.MethodGet, "/api/v1/meta", nil, "")
	if status != http.StatusOK {
		t.Fatalf("meta 应返回 200，实际 %d", status)
	}

	data, _ := response["data"].(map[string]any)

	// 顶层（老客户端读扁平字段的那一套）与 contact 嵌套（新客户端）必须一致
	if got, _ := data["feedbackGroup"].(string); got != "888777666" {
		t.Errorf("meta.feedbackGroup 应为 %q，实际 %q", "888777666", got)
	}

	contact, _ := data["contact"].(map[string]any)
	if got, _ := contact["feedbackGroup"].(string); got != "888777666" {
		t.Errorf("meta.contact.feedbackGroup 应为 %q，实际 %q", "888777666", got)
	}

	// 顺便确认原来的购买群没有被顶掉（两个字段是两回事）
	if got, _ := data["qqGroup"].(string); got != "123456789" {
		t.Errorf("meta.qqGroup 应保持 %q，实际 %q", "123456789", got)
	}
}

// TestMetaFeedbackGroupFallsBackToQQGroup：没单独配 → 用购买群。
//
// 为什么值得钉：很多站的"购买群"和"反馈群"就是同一个群，而那种后台里
// 只有 contact_qq_group 一个群号字段。不退回的话它们会下发编译期兜底值 ——
// 对那位站长来说是个完全陌生的号。
func TestMetaFeedbackGroupFallsBackToQQGroup(t *testing.T) {
	env := setupEnv(t)

	if err := env.data.SetSetting("contact_qq_group", "123456789", "public"); err != nil {
		t.Fatalf("写入 contact_qq_group 失败：%v", err)
	}

	status, response := env.call(t, http.MethodGet, "/api/v1/meta", nil, "")
	if status != http.StatusOK {
		t.Fatalf("meta 应返回 200，实际 %d", status)
	}

	data, _ := response["data"].(map[string]any)

	if got, _ := data["feedbackGroup"].(string); got != "123456789" {
		t.Errorf("feedback_group 没配时应当退回 qqGroup，实际 %q", got)
	}
}

// TestMetaFeedbackGroupStaysEmptyWhenNothingConfigured：两个都没配 → **空串**。
//
// ===========================================================================
// 为什么这里期望空，而不是一个服务端内置的群号
// ===========================================================================
// meta 是**公开、无需鉴权**的接口，而这个值会显示给每一个遇到错误的用户
// （"请添加反馈群【…】"）。服务端在这里编一个默认号 = 代替站长对外公布
// 一个联系方式：任何没配这一项的部署都会把用户导向**不属于这位站长的群**。
//
// 所以服务端只回退到"购买群"（有站长自己填的值）为止；再往下由**客户端**
// 用它编译期写死的兜底（安卓端 core/FeedbackGroup.kt 的 BUILT_IN_FALLBACK）。
// 那份兜底不会进公开接口。
//
// 字段本身必须**存在**（哪怕是空串）：客户端按字段名读，
// 字段缺失与空串在客户端是同一件事，但少发一个键会让契约悄悄漂移。
func TestMetaFeedbackGroupStaysEmptyWhenNothingConfigured(t *testing.T) {
	env := setupEnv(t)

	status, response := env.call(t, http.MethodGet, "/api/v1/meta", nil, "")
	if status != http.StatusOK {
		t.Fatalf("meta 应返回 200，实际 %d", status)
	}

	data, _ := response["data"].(map[string]any)

	group, exists := data["feedbackGroup"]
	if !exists {
		t.Fatal("meta 里必须有 feedbackGroup 这个键（客户端按字段名读）")
	}
	if got, _ := group.(string); got != "" {
		t.Errorf(
			"什么都没配时不该由服务端编一个群号（会把用户导向不属于本站的群），"+
				"期望空串，实际 %q —— 客户端那一侧有它自己的兜底",
			got,
		)
	}

	contact, _ := data["contact"].(map[string]any)
	if got, _ := contact["feedbackGroup"].(string); got != "" {
		t.Errorf("meta.contact.feedbackGroup 同样应当为空，实际 %q", got)
	}
}

// TestMetaFeedbackGroupIgnoresBlankJunk：站长误粘了带空格的说明文字时。
//
// 直接下发会把提示语排版弄乱，用户也照着加不上群 —— 应当当没填，
// 退回购买群（而不是把那段垃圾原样发给用户）。
func TestMetaFeedbackGroupIgnoresBlankJunk(t *testing.T) {
	env := setupEnv(t)

	for key, value := range map[string]string{
		"feedback_group":   "  888777 666  ",
		"contact_qq_group": "123456789",
	} {
		if err := env.data.SetSetting(key, value, "public"); err != nil {
			t.Fatalf("写入设置 %s 失败：%v", key, err)
		}
	}

	status, response := env.call(t, http.MethodGet, "/api/v1/meta", nil, "")
	if status != http.StatusOK {
		t.Fatalf("meta 应返回 200，实际 %d", status)
	}

	data, _ := response["data"].(map[string]any)
	group, _ := data["feedbackGroup"].(string)

	if strings.ContainsAny(group, " \t\r\n") {
		t.Errorf("带空白的值不该被原样下发：%q", group)
	}
	if group != "123456789" {
		t.Errorf("带空白的值应当被忽略并退回 qqGroup，实际 %q", group)
	}
}
