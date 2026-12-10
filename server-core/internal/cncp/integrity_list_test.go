package cncp_test

import "testing"

// ===========================================================================
// meta.integrity —— 多版本哈希表（android_apk_sha256_list）
// ===========================================================================
// 规则：**配了清单就以清单为准**。清单里的版本发各自的哈希，不在清单里的一律
// 跳过（即使单条 `android_apk_sha256` 还留着，也不拿它兜底）。
//
// 这条规则是为了"以后发新版"不出错：站长只管往清单加行，忘了加的那一版只会
// "不校验"，绝不会"被拦住"。

const (
	hashA = "0c18255f7017b21e5944cc63bd711396680fc82b3452bb3e99a2e93d5a618af7" // 1.3.28
	hashB = "34d3e9f35a6639f1f04c8a1c259e34308ba5d9364729bfc40aa24d6c9aa7f84a" // 1.3.29
	hashC = "d78ced030435cb3052df1181f5c5ca1a76a43967b7b69e0e0e9a3bf4cc0d5476" // 1.3.30
)

func TestMetaIntegrityListPerVersion(t *testing.T) {
	env := setupEnv(t)

	if err := env.data.SetSetting("android_apk_sha256_list",
		"1.3.28 "+hashA+"\n# 注释行会被忽略\n1.3.29 "+hashB, "public"); err != nil {
		t.Fatalf("写清单失败：%v", err)
	}
	if err := env.data.SetSetting("android_latest_client_version", "1.3.30", "public"); err != nil {
		t.Fatalf("写版本失败：%v", err)
	}

	for version, want := range map[string]string{"1.3.28": hashA, "1.3.29": hashB} {
		block := readIntegrity(t, env, integrityUA(version))

		if got, _ := block["androidSha256"].(string); got != want {
			t.Errorf("%s 应当收到自己那一版的哈希 %q，实际 %q", version, want, got)
		}
		if got, _ := block["androidVersion"].(string); got != version {
			t.Errorf("%s 的 androidVersion 应当是它自己，实际 %q", version, got)
		}
	}

	// 不在清单里的版本：跳过（不误报）
	if got, _ := readIntegrity(t, env, integrityUA("1.3.30"))["androidSha256"].(string); got != "" {
		t.Errorf("清单里没有 1.3.30，应当跳过校验，实际 %q", got)
	}
}

func TestMetaIntegrityListOverridesSingleHash(t *testing.T) {
	env := setupEnv(t)

	// 单条：最新版 1.3.30 的哈希，配对版本默认跟随最新版本号。
	setIntegrity(t, env, hashC, "1.3.30")
	// 清单：只有 1.3.28。
	if err := env.data.SetSetting("android_apk_sha256_list", "1.3.28 "+hashA, "public"); err != nil {
		t.Fatalf("写清单失败：%v", err)
	}

	// 1.3.30 明明"等于最新版"，但清单非空 -> 以清单为准 -> 跳过。
	// 这正是"换了版本号却忘了同步哈希"时的安全兜底。
	if got, _ := readIntegrity(t, env, integrityUA("1.3.30"))["androidSha256"].(string); got != "" {
		t.Fatalf("清单非空时不该用单条哈希兜底，实际 %q", got)
	}

	if got, _ := readIntegrity(t, env, integrityUA("1.3.28"))["androidSha256"].(string); got != hashA {
		t.Fatalf("1.3.28 应当收到清单里的哈希，实际 %q", got)
	}
}

func TestMetaIntegrityListIgnoresBadLines(t *testing.T) {
	env := setupEnv(t)

	if err := env.data.SetSetting("android_apk_sha256_list",
		"1.3.28 abc123\n1.3.29 "+hashB, "public"); err != nil {
		t.Fatalf("写清单失败：%v", err)
	}

	// 坏行（哈希太短）-> 那个版本跳过
	if got, _ := readIntegrity(t, env, integrityUA("1.3.28"))["androidSha256"].(string); got != "" {
		t.Errorf("写坏的哈希不该生效，实际 %q", got)
	}

	// 同一份清单里的合法行不受影响
	if got, _ := readIntegrity(t, env, integrityUA("1.3.29"))["androidSha256"].(string); got != hashB {
		t.Errorf("清单里的合法行应当生效，实际 %q", got)
	}
}
