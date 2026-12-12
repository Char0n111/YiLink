package cncp

import (
	"encoding/hex"
	"log/slog"
	"strings"
)

// ===========================================================================
// 安装包完整性（发行哈希）
// ===========================================================================
// 站长在这里填**正式 APK 的 SHA-256**。客户端启动时算一次本地 APK 的哈希，
// 与下发的值比对，不一致就提示「检测到安装包被修改」并退出。
//
// ⚠️ 这不是防破解：会改包的人也能把这段校验删掉再重编。
// 它拦的是"拿到别人改过的包还不知道"的普通用户 —— 也就是这次要给的那批人。
//
// 值写好之后，**每次发新版都要同步更新**：忘了更新的话所有客户端都会
// 提示"包被修改"，那是比不校验更糟的结果。所以配置为空时一律跳过校验，
// 让"没配/配错"退化成"不拦"，而不是"全员进不去"。
const androidApkSha256Setting = "android_apk_sha256"

// androidApkSha256 读期望的安卓 APK 哈希。
//
// 返回空串表示**不校验**。只接受 64 位十六进制；写坏的值（长度不对、
// 有非 hex 字符）会被忽略并记一行日志 —— 否则一个手滑的粘贴会让
// 全站客户端都判定"包被改过"。
func (s *Service) androidApkSha256() string {
	raw := strings.TrimSpace(s.setting(androidApkSha256Setting, ""))
	if raw == "" {
		return ""
	}

	normalized := normalizeApkHash(raw)
	if normalized == "" {
		slog.Warn("invalid android_apk_sha256 SHA-256, ignored (integrity check disabled)", "value", raw)
	}

	return normalized
}

// normalizeApkHash 校验并规范化一条 APK 哈希：返回小写、去空格的 64 位 hex。
//
// 返回空串表示这条不可用（长度不对 / 含非 hex 字符）。写坏的值一律忽略 ——
// 一个手滑的粘贴如果被原样下发，全站客户端都会判定"包被改过"然后退出，
// 那比不校验严重得多。
func normalizeApkHash(raw string) string {
	raw = strings.ToLower(strings.TrimSpace(raw))
	if len(raw) != 64 {
		return ""
	}

	if _, err := hex.DecodeString(raw); err != nil {
		return ""
	}

	return raw
}

// androidApkSha256ListSetting 是**多版本**哈希表：一行一条 `版本 哈希`。
//
// ===========================================================================
// 为什么需要它（"老版本怎么校验哈希"）
// ===========================================================================
// 一份哈希只对**与它同版本**的那个包成立。只登记最新版时，老版本客户端
// 拿不到"自己那一版"的哈希，只能跳过校验（见 integrityForClient）——
// 这就是"修掉误报"的代价。
//
// 想让还在流通的老版本也照常校验，就得把它们的正版哈希也登记进来：
// 服务端按客户端版本发对应哈希，同版本才比对。站长手里的每个发布包归档
// 都带 `_sha256-apk.txt`，抄过来即可。
//
// 格式（每行一条，# 开头是注释；分隔符空格/制表/逗号/分号/等号都认）：
//
//	1.3.28 0c18255f7017b21e5944cc63bd711396680fc82b3452bb3e99a2e93d5a618af7
//	1.3.29 34d3e9f35a6639f1f04c8a1c259e34308ba5d9364729bfc40aa24d6c9aa7f84a
const androidApkSha256ListSetting = "android_apk_sha256_list"

// androidApkHashList 解析多版本哈希表，返回"版本 -> 哈希"。
//
// 只收录**格式正确**的行：写坏的那一行被忽略，不影响其它版本。
func (s *Service) androidApkHashList() map[string]string {
	raw := s.setting(androidApkSha256ListSetting, "")
	if strings.TrimSpace(raw) == "" {
		return nil
	}

	list := make(map[string]string)

	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}

		fields := strings.FieldsFunc(line, func(r rune) bool {
			return r == ' ' || r == '\t' || r == ',' || r == ';' || r == '='
		})
		if len(fields) < 2 {
			continue
		}

		version := strings.TrimSpace(fields[0])
		hash := normalizeApkHash(fields[1])
		if version == "" || hash == "" {
			continue
		}

		list[version] = hash
	}

	return list
}

// androidApkSha256VersionSetting 记录"上面那个哈希对应哪个客户端版本"。
//
// ===========================================================================
// 为什么必须给哈希配一个版本号（2026-10 修）
// ===========================================================================
// 旧做法是：客户端拿本地 APK 哈希去比**最新版**的哈希，对不上就报"安装包
// 被修改"。可站长发新版、却**没开安卓强制更新**时，老版本用户手里的哈希
// 永远对不上新包的哈希 —— 于是他们一打开就被误报成"包被篡改"，而事实
// 只是"没升级"。把"你过时了"报成"你的包被改了"，比不校验更糟。
//
// 修法：哈希**绑定它对应的版本**。客户端只有在自己跑的就是那一版时才校验；
// 版本对不上（老版本）直接跳过 —— "是不是被篡改"只由与自身版本匹配的那份
// 哈希判定，跟"是不是最新"无关。
const androidApkSha256VersionSetting = "android_apk_sha256_version"

// androidApkSha256Version 返回哈希对应的版本号。
//
// 站长没单独填（留空）时，退回 fallback（= 当前安卓最新版本号）：这样发版时
// 只要顺手更新了哈希，配对就自动完成，不需要多填一项。
func (s *Service) androidApkSha256Version(fallback string) string {
	if raw := strings.TrimSpace(s.setting(androidApkSha256VersionSetting, "")); raw != "" {
		return raw
	}

	return strings.TrimSpace(fallback)
}

// integrityForClient 决定"给这个版本的客户端发什么完整性信息"。
//
// 线上真实事故：站长发新版后把 `android_apk_sha256` 更新成了新包的哈希，
// 但**没有开安卓强制更新**。于是还停在老版本的用户，启动时拿自己那份 APK
// 的哈希去比"新包"的哈希 —— 永远对不上 → 被弹「安装包被修改」并退出。
// 用户什么都没干，App 却告诉他说他的包被人改过。
//
// 根因是"哈希"与"版本"被拆开了：一份哈希只对**与它同版本**的包成立。
// 所以这里按请求方的版本决定：
//   - 版本等于哈希对应的版本 → 发哈希（客户端校验，同版本才可能通过）
//   - 版本对不上 / 版本未知   → 发空串（客户端跳过校验）
//
// 结果：老版本用户不再被误报；最新版用户照常校验，盗版的最新版包依旧会被拦下。
// 这也让**已经在用户手里的老客户端**无需重装即可恢复 —— 它们本来就带
// `ClashClient-Android/<版本>` 的 User-Agent（见 parseClientVersion）。
func (s *Service) integrityForClient(clientVersion, latestAndroid string) MetaIntegrity {
	clientVersion = strings.TrimSpace(clientVersion)
	if clientVersion == "" {
		// 版本未知（浏览器 / curl / 别的客户端）：不校验，避免用"最新版的哈希"误伤。
		return MetaIntegrity{}
	}

	// 1) **配了清单就以清单为准**：清单里有这个版本就发它的哈希，没有就跳过。
	//
	// 为什么不在这里退回"单条最新版哈希"兜底：单条那项的配对版本默认跟随
	// "最新版本号"，站长一旦改了版本号却忘了同步哈希，兜底就会把**新版本**
	// 误判成"包被改过"。既然用了清单，就让清单说了算，行为完全可预测。
	if list := s.androidApkHashList(); len(list) > 0 {
		if hash := list[clientVersion]; hash != "" {
			return MetaIntegrity{AndroidSha256: hash, AndroidVersion: clientVersion}
		}

		return MetaIntegrity{}
	}

	// 2) 没配清单：退回"单条最新版哈希"，且只有版本正好是它配对的那一版才发。
	hash := s.androidApkSha256()
	if hash == "" {
		return MetaIntegrity{}
	}

	want := s.androidApkSha256Version(latestAndroid)
	if want == "" || clientVersion != want {
		return MetaIntegrity{}
	}

	return MetaIntegrity{AndroidSha256: hash, AndroidVersion: want}
}

// parseClientVersion 从 User-Agent 里取客户端版本号。
//
// 客户端**每个请求**都带 `ClashClient-Android/<版本>`（见 PanelClient 的
// setRequestProperty），meta 这个匿名请求也不例外 —— 于是服务端能据此
// 判断"该不该给这个客户端发完整性哈希"。
//
// 取不到（老客户端 / 其它客户端 / 浏览器）时返回空串：调用方按"版本未知"
// 处理，也就是**不校验**。宁可漏检，也不要把"没升级"报成"包被改过"。
func parseClientVersion(userAgent string) string {
	const marker = "ClashClient-Android/"

	index := strings.Index(userAgent, marker)
	if index < 0 {
		return ""
	}

	rest := userAgent[index+len(marker):]
	if cut := strings.IndexAny(rest, " \t;,"); cut >= 0 {
		rest = rest[:cut]
	}

	return strings.TrimSpace(rest)
}

// clientPlatformFromUA 判断请求方是哪个平台的客户端。
//
// 安卓客户端发 `ClashClient-Android/<版本>`，Windows 发 `ClashClient/<版本>`
// （见两端 PanelClient 的 setRequestProperty）。认不出来的（浏览器、curl、
// 老客户端）返回空串 —— 调用方按"平台未知"处理。
//
// 用途：更新说明按平台分发（见 service.go 里 ReleaseNotes 的选择）。
// 这一条与「安装包完整性」共用同一套 UA 约定，所以两件事不会各认一套。
func clientPlatformFromUA(userAgent string) string {
	switch {
	case strings.Contains(userAgent, "ClashClient-Android/"):
		return "android"
	case strings.Contains(userAgent, "ClashClient/"):
		return "windows"
	default:
		return ""
	}
}

// clientVersionFromUA 从 User-Agent 里取客户端版本号（**两个平台都认**）。
//
// 与 parseClientVersion 分开、而不是把它改宽，是因为两者的用途不同：
//   - parseClientVersion 只认安卓：它决定要不要下发 **APK 的完整性哈希**，
//     Windows 客户端没有 APK，认出个版本来也没有对应物可比；
//   - 这个函数是给「在线用户」页记录版本用的，两个平台都要认。
//
// 存在的意义：Windows 1.3.31 及更早的客户端注册时**不带 appVersion**
// （注册体里只有设备公钥与名字），服务端只能从 UA 里拿。少了这层兜底，
// 那些用户即使连上来，后台版本列也只能显示「未知」，直到他们升级客户端。
func clientVersionFromUA(userAgent string) string {
	// 顺序重要：`ClashClient-Android/` 里也含 `ClashClient/` 之外的写法，
	// 但**不含** `ClashClient/`（多了一个 -Android），所以先试安卓再试通用，
	// 反过来也能工作；这里显式按平台顺序写，避免以后有人加平台时漏掉。
	for _, marker := range []string{"ClashClient-Android/", "ClashClient/"} {
		index := strings.Index(userAgent, marker)
		if index < 0 {
			continue
		}

		rest := userAgent[index+len(marker):]
		if cut := strings.IndexAny(rest, " \t;,"); cut >= 0 {
			rest = rest[:cut]
		}

		if version := strings.TrimSpace(rest); version != "" {
			return version
		}
	}

	return ""
}
