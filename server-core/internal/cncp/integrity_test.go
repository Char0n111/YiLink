package cncp_test

import (
	"net/http"
	"testing"
)

// ===========================================================================
// meta.integrity —— 客户端安装包完整性校验
// ===========================================================================
// 规则：哈希**按请求方的客户端版本发**。
//   - 版本等于哈希对应的版本 -> 发哈希（同版本才可能通过校验）
//   - 版本对不上 / 版本未知   -> 发空串（客户端跳过校验）
//
// 为什么这么设计（2026-10 修的线上误报）：站长发新版后更新了哈希，但**没有开
// 安卓强制更新**时，老版本用户拿自己那份 APK 的哈希去比"新包"的哈希，永远
// 对不上。旧行为下他们会被弹「安装包被修改」并退出。发空串等于跳过校验，
// 老版本用户恢复正常；最新版用户照常校验。

// integrityUA 造一个客户端 User-Agent（与 PanelClient 实际发的一致）。
func integrityUA(version string) string { return "ClashClient-Android/" + version }

// readIntegrity 用指定 UA 请求 meta，返回 integrity 块。
func readIntegrity(t *testing.T, env *testEnv, ua string) map[string]any {
	t.Helper()

	status, response := env.callUA(t, http.MethodGet, "/api/v1/meta", nil, "", ua)
	if status != http.StatusOK {
		t.Fatalf("meta 应返回 200，实际 %d", status)
	}

	data, _ := response["data"].(map[string]any)
	block, _ := data["integrity"].(map[string]any)

	return block
}

// setIntegrity 写哈希 + 安卓最新版本号。
func setIntegrity(t *testing.T, env *testEnv, hash, latest string) {
	t.Helper()

	if err := env.data.SetSetting("android_apk_sha256", hash, "public"); err != nil {
		t.Fatalf("写哈希失败：%v", err)
	}
	if err := env.data.SetSetting("android_latest_client_version", latest, "public"); err != nil {
		t.Fatalf("写版本失败：%v", err)
	}
}

const sampleHash = "a3f1c9d4e7b2085634120099aabbccddeeff00112233445566778899aabbccdd"

func TestMetaIntegrityAbsentWhenUnset(t *testing.T) {
	env := setupEnv(t)

	if got, _ := readIntegrity(t, env, integrityUA("1.3.30"))["androidSha256"].(string); got != "" {
		t.Errorf("没配置时不该下发哈希，实际 %q", got)
	}
}

func TestMetaIntegritySendsNormalizedHash(t *testing.T) {
	env := setupEnv(t)

	// 大写 + 首尾空格：应当被规范化成小写、去空格
	if err := env.data.SetSetting("android_apk_sha256",
		"  A3F1C9D4E7B2085634120099AABBCCDDEEFF00112233445566778899AABBCCDD  ", "public"); err != nil {
		t.Fatalf("写设置失败：%v", err)
	}
	if err := env.data.SetSetting("android_latest_client_version", "1.3.30", "public"); err != nil {
		t.Fatalf("写设置失败：%v", err)
	}

	block := readIntegrity(t, env, integrityUA("1.3.30"))

	if got, _ := block["androidSha256"].(string); got != sampleHash {
		t.Errorf("期望规范化后下发小写哈希 %q，实际 %q", sampleHash, got)
	}
}

func TestMetaIntegrityIgnoresMalformedHash(t *testing.T) {
	for name, value := range map[string]string{
		"太短":    "abc123",
		"含非hex": "zzf1c9d4e7b2085634120099aabbccddeeff00112233445566778899aabbccdd",
		"只有空格":  "   ",
	} {
		t.Run(name, func(t *testing.T) {
			env := setupEnv(t)

			setIntegrity(t, env, value, "1.3.30")

			// 用**匹配**的版本来请求：写坏的哈希不该被下发（否则全站判定包被改过）
			block := readIntegrity(t, env, integrityUA("1.3.30"))

			if got, _ := block["androidSha256"].(string); got != "" {
				t.Errorf("写坏的哈希 %q 不该被下发，实际 %q", value, got)
			}
		})
	}
}

// TestMetaIntegritySkippedForOldClient 是本轮修复的**核心用例**。
//
// 站长发新版但没开强制更新：老版本客户端必须**收不到哈希**（跳过校验），
// 而不是收到最新版的哈希然后被判成"安装包被修改"。
func TestMetaIntegritySkippedForOldClient(t *testing.T) {
	env := setupEnv(t)
	setIntegrity(t, env, sampleHash, "1.3.30")

	block := readIntegrity(t, env, integrityUA("1.3.28"))

	if got, _ := block["androidSha256"].(string); got != "" {
		t.Fatalf("老版本客户端不该收到哈希（会被误报成包被改），实际 %q", got)
	}
}

// TestMetaIntegritySkippedForUnknownClient 没有版本信息的请求（浏览器/curl）
// 一律不发哈希：宁可漏检，也不要用"最新版的哈希"去误伤。
func TestMetaIntegritySkippedForUnknownClient(t *testing.T) {
	env := setupEnv(t)
	setIntegrity(t, env, sampleHash, "1.3.30")

	if got, _ := readIntegrity(t, env, "")["androidSha256"].(string); got != "" {
		t.Fatalf("版本未知时不该发哈希，实际 %q", got)
	}
}

// TestMetaIntegrityCarriesVersion 匹配版本时，哈希要带上它对应的版本号。
func TestMetaIntegrityCarriesVersion(t *testing.T) {
	env := setupEnv(t)
	setIntegrity(t, env, sampleHash, "1.3.30")

	block := readIntegrity(t, env, integrityUA("1.3.30"))

	if got, _ := block["androidVersion"].(string); got != "1.3.30" {
		t.Fatalf("哈希必须带配对版本 1.3.30，实际 %q", got)
	}
	if got, _ := block["androidSha256"].(string); got != sampleHash {
		t.Fatalf("匹配版本应当下发哈希，实际 %q", got)
	}
}

// TestMetaIntegrityVersionOverride 站长为哈希显式指定版本时，只有那个版本收得到。
func TestMetaIntegrityVersionOverride(t *testing.T) {
	env := setupEnv(t)
	setIntegrity(t, env, sampleHash, "1.3.30")

	if err := env.data.SetSetting("android_apk_sha256_version", "1.3.28", "public"); err != nil {
		t.Fatalf("写配对版本失败：%v", err)
	}

	// 1.3.28 匹配 -> 收到哈希
	if got, _ := readIntegrity(t, env, integrityUA("1.3.28"))["androidSha256"].(string); got != sampleHash {
		t.Fatalf("配对版本 1.3.28 应当收到哈希，实际 %q", got)
	}

	// 1.3.30 不匹配 -> 收不到
	if got, _ := readIntegrity(t, env, integrityUA("1.3.30"))["androidSha256"].(string); got != "" {
		t.Fatalf("非配对版本 1.3.30 不该收到哈希，实际 %q", got)
	}
}
