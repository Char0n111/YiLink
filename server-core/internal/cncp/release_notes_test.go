package cncp_test

import (
	"net/http"
	"testing"
)

// ===========================================================================
// meta.releaseNotes —— 更新说明按平台分开
// ===========================================================================
// 站长 2026-10-14 报的"Windows 显示了安卓的版本"，根因就是两者以前共用
// client_release_notes：发安卓版时写进去的说明，Windows 用户的更新提示里
// 也会出现。现在各读各的、互不回落。

func TestMetaReleaseNotesSplitByPlatform(t *testing.T) {
	env := setupEnv(t)

	for key, value := range map[string]string{
		"windows_release_notes": "WINDOWS-ONLY",
		"android_release_notes": "ANDROID-ONLY",
		"client_release_notes":  "SHARED-LEGACY",
	} {
		if err := env.data.SetSetting(key, value, "public"); err != nil {
			t.Fatalf("写设置失败：%v", err)
		}
	}

	for ua, want := range map[string]string{
		"ClashClient/1.3.26":         "WINDOWS-ONLY",
		"ClashClient-Android/1.3.30": "ANDROID-ONLY",
	} {
		_, response := env.callUA(t, http.MethodGet, "/api/v1/meta", nil, "", ua)
		data, _ := response["data"].(map[string]any)

		if got, _ := data["releaseNotes"].(string); got != want {
			t.Errorf("UA %q 的更新说明应当是 %q，实际 %q —— 两端串了", ua, want, got)
		}
	}
}

// 认不出平台时**什么说明都不下发**。
//
// 宁可让浏览器/老客户端看不到说明，也不要把另一端的文案发出去 ——
// 那正是要修的毛病。
func TestMetaReleaseNotesUnknownPlatformEmpty(t *testing.T) {
	env := setupEnv(t)

	for key, value := range map[string]string{
		"windows_release_notes": "WINDOWS-ONLY",
		"android_release_notes": "ANDROID-ONLY",
	} {
		if err := env.data.SetSetting(key, value, "public"); err != nil {
			t.Fatalf("写设置失败：%v", err)
		}
	}

	_, response := env.callUA(t, http.MethodGet, "/api/v1/meta", nil, "", "")
	data, _ := response["data"].(map[string]any)

	if got, _ := data["releaseNotes"].(string); got != "" {
		t.Fatalf("平台未知时不该下发任何说明，实际 %q", got)
	}
}
