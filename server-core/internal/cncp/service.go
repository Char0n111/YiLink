package cncp

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/cupzz/cncp-server/internal/clashcfg"
	"github.com/cupzz/cncp-server/internal/cncpcrypto"
	"github.com/cupzz/cncp-server/internal/markdown"
	"github.com/cupzz/cncp-server/internal/store"
	"github.com/cupzz/cncp-server/internal/upstream"
)

// 限速与防重放参数。**数值必须与现有 PHP 实现一致** ——
// 放宽会让暴力破解变容易，收紧会让正常用户被误锁。
const (
	// LoginFailLimit / LoginFailWindow 是登录失败限速：同一 `IP|账号` 窗口内失败次数上限。
	LoginFailLimit  = 5
	LoginFailWindow = 15 * time.Minute

	// ConfigFetchLimit / ConfigFetchWindow 是取配置限速：同一设备窗口内次数上限。
	// 客户端正常约 2 分钟取一次（配置 expiresAt = issuedAt + 120），6 次/分钟
	// 足够容忍重试，又能挡住批量抓取配置。
	ConfigFetchLimit  = 6
	ConfigFetchWindow = time.Minute

	// SessionTTL 是会话有效期（现有实现是 30 天）。
	SessionTTL = 30 * 24 * time.Hour

	// NonceWindow 是 config 接口的防重放窗口。
	NonceWindow = 10 * time.Minute

	// TimestampSkew 是 config 请求时间戳允许的偏移。
	TimestampSkew = 300 * time.Second
)

// Service 是 cncp/v1 的业务逻辑。
//
// 与 HTTP 层分开，是为了让业务逻辑能在测试里直接调用 ——
// 走 HTTP 测业务要造请求、解析响应，测一条规则的成本高到没人愿意写。
type Service struct {
	store    *store.Store
	upstream *upstream.Client
	// allowPrivateUpstream 仅供测试（上游桩跑在 127.0.0.1）。
	allowPrivateUpstream bool

	// upstreamCache 缓存上游订阅内容。
	//
	// 见 upstreamcache.go：实测每次去上游取订阅要 1.2 秒
	// （DNS 241ms + 连接 188ms + TLS 452ms），而它原来在**每一次取配置**时
	// 都会发生一次 —— 那才是"连接慢"的真正原因，跟加密没关系。
	upstreamCache *upstreamCache

	// connectQueue 是"在线人数满了之后"的等待线（见 queue.go）。
	//
	// 放内存而不是落库：它是一条线，不是数据。服务重启后大家重排一次即可。
	connectQueue *connectionQueue

	// background 是背景图的**服务端缓存**（见 background.go）。
	//
	// 为什么要服务端缓存而不是让客户端直连图床：线上那个 Gitee 直链是带签名的，
	// 错误上报邮件提醒的节流状态（见 maybeAlertErrorReport）。
	// 同一种错误 1 小时最多提醒一次；全局每天最多 20 封。
	alertMu        sync.Mutex
	alertLastSent  map[string]time.Time
	alertSentToday int
	alertDay       string

	// 2026-09-25 实测已经 403 —— 客户端直连的失败率高得离谱，而且国内图床
	// 对"从境外节点过来的请求"常常直接拒绝。
	background backgroundCache
}

// NewService 构造业务层。
// releaseNotesSplitKey 是"更新说明已按平台拆分"的一次性迁移标记。
//
// 它存在的唯一目的：让那次迁移只跑一次。少了它，站长清空某一栏之后，
// 下次重启会把旧文案又搬回来 —— 那种"我明明删了它又出现"最难解释。
const releaseNotesSplitKey = "release_notes_split_v1"

func NewService(data *store.Store, fetchClient *upstream.Client, allowPrivateUpstream bool) *Service {
	service := &Service{
		store:                data,
		upstream:             fetchClient,
		allowPrivateUpstream: allowPrivateUpstream,
		upstreamCache:        newUpstreamCache(),
		alertLastSent:        make(map[string]time.Time),
		connectQueue:         newConnectionQueue(),
	}

	// 后台预热一次，让部署之后的第一个连接也不用等那 1.2 秒。
	// 放在后台：上游不通时不该拖慢服务启动。
	service.warmUpstreamCache()

	// 一次性迁移：把旧的**共用**更新说明挪到"安卓"那一栏，Windows 留空。
	//
	// 为什么是安卓：最后一次发布是安卓（1.3.30），而站长报的正是
	// "Windows 显示了安卓的说明" —— 这段文案本来就属于安卓。
	// 标记位保证只跑一次：否则站长清空安卓那栏之后，重启会把它又变回来。
	if data.Setting(releaseNotesSplitKey, "") == "" {
		legacy := strings.TrimSpace(data.Setting("client_release_notes", ""))
		if legacy != "" && strings.TrimSpace(data.Setting("android_release_notes", "")) == "" {
			if err := data.SetSetting("android_release_notes", legacy, "public"); err != nil {
				slog.Warn("failed to migrate release notes into the Android column", "error", err)
			}
		}

		// 可见性必须是 public / secret / internal 之一（schema 上有 CHECK 约束）。
		//
		// ⚠️ 这里原本写的是 "private" —— 它不在允许值里，于是**每次启动**都会
		// 写入失败、日志里只有一行 WARN，而标记永远没落下。后果不是立刻可见的：
		// 站长清空某一栏的更新说明之后，重启会把旧文案又搬回来。
		// 选 internal 是因为它既不该随 meta 下发，也不是"密钥"。
		if err := data.SetSetting(releaseNotesSplitKey, "1", "internal"); err != nil {
			slog.Warn("failed to write release-notes migration marker", "error", err)
		}
	}

	return service
}

/* ------------------------------------------------------------------ 站点信息 */

// ===========================================================================
// meta 的字段布局是**只增不减**的契约
// ===========================================================================
// 已经发出去的客户端（Windows WPF、安卓、还有更早的 Node 客户端）直接按
// **顶层字段名**读这些值：
//
//	meta.qqNumber / meta.qqGroup / meta.purchaseHint
//	meta.registerUrl / meta.securityNotice / meta.serverTime
//	meta.features.selfRegistration / meta.features.requiresQq ...
//
// 所以下面同时保留两套写法：PHP 面板原本的**扁平字段**（老客户端在读）
// 与新的 `contact` 嵌套对象（新客户端在读）。删掉任何一套都会让某一代
// 客户端在界面上显示不出 QQ 号、或者把"注册账号"按钮藏起来。
//
// 全部字段都是公开信息。**绝不能**放进节点、上游地址、密钥 ——
// 这个接口无需鉴权，任何人都能拉。
type Meta struct {
	Protocol string `json:"protocol"`
	SiteName string `json:"siteName"`
	// MinClient 是**旧字段，语义为 Windows**。理由同下面的 LatestVersion。
	MinClient string       `json:"minClient"`
	Features  MetaFeatures `json:"features"`
	Contact   MetaContact  `json:"contact"`
	Notice    string       `json:"securityNotice"`
	Register  string       `json:"registerUrl"`

	// Announcement 是公告栏原文（Markdown）。
	//
	// ⚠️ 同时发三份，是为了让**不同世代的客户端**都能正确显示：
	//
	//	announcement     原始 Markdown —— 能自己渲染的客户端用（新版两端）
	//	announcementHtml 渲染好的 HTML —— 安卓用 Html.fromHtml 直接显示
	//	securityNotice   纯文本 —— 老客户端读的就是这个字段
	//
	// 只发一份的话，老客户端要么显示一堆 `**` `#`，要么显示它自己写死的
	// 兜底文案（那段文案里已经不合时宜的说法删不掉了）。
	Announcement     string `json:"announcement"`
	AnnouncementHTML string `json:"announcementHtml"`

	// ClientTitle 是客户端界面上显示的名字（窗口标题、登录页顶部那行字）。
	//
	// 为什么单独一个字段而不是复用 siteName：这两个东西经常不一样 ——
	// 网站叫「XX 机场」，而客户端可能叫「XX 加速器」。共用一个字段的话，
	// 站长改网站的标题会顺手把客户端也改了。
	//
	// 站长没配时退回 siteName，再退回默认值。
	ClientTitle string `json:"clientTitle"`

	// ---- 版本与更新（**按平台分开**）----
	//
	// MinClient 与 LatestVersion 的区别很重要：
	//
	//	MinClient      低于它**不让用**（协议不兼容、或者那个版本有严重问题）
	//	LatestVersion  低于它只是**提示更新**，不拦着用
	//
	// 两者都是**服务端配置**，不是写死在客户端里的 ——
	// 站长发新版之后不用重新编译老客户端就能让用户看到升级提示。
	//
	// ===========================================================================
	// 为什么必须分平台
	// ===========================================================================
	// 两端各自发版，版本号对不齐是常态：Windows 发 1.2.11 时安卓可能还在 1.2.9。
	// 共用一个 latestVersion 只有两种结果：
	//
	//   按高的填 → 安卓用户被反复提示"有新版本"，点完更新还是同一个包，
	//              陷入更新循环（那个包本身已经是最新的了）；
	//   按低的填 → Windows 用户永远收不到更新提示。
	//
	// 下面这三个是**旧字段，语义为 Windows**。老客户端（全是 Windows）
	// 只认它们，所以必须继续下发。安卓客户端读下面带 Android 前缀的三个。
	LatestVersion string `json:"latestVersion"`
	// ForceUpdate 为真时客户端必须**拦住用户**直到更新。
	// 它比"把 minClient 调高"更明确：站长可能只是想强推一次
	// 而不想把老版本判成"不能用"。
	ForceUpdate bool `json:"forceUpdate"`

	// ---- 安卓专用的版本设置 ----
	//
	// 留空表示"跟 Windows 一样"：只发一端的时候不用把三条都填一遍。
	AndroidMinClient     string `json:"androidMinClient"`
	AndroidLatestVersion string `json:"androidLatestVersion"`
	AndroidForceUpdate   bool   `json:"androidForceUpdate"`

	// DownloadURL 是**旧字段**，语义为「Windows 客户端的下载地址」。
	//
	// 必须继续下发：老客户端只认这个键，去掉它们就再也拿不到更新地址了。
	// 新客户端请用下面两个按平台分开的字段。
	DownloadURL string `json:"downloadUrl"`

	// ---- 分平台下载地址 ----
	//
	// 为什么要拆开：Windows 的是 exe 安装包，安卓的是 apk，**两者完全不通用**。
	// 只配一个地址的话，手机用户点「去下载」必然下到一个 exe，
	// 然后对着它一脸茫然 —— 而这个错误只有用户会撞上，站长自己测不出来。
	WindowsDownloadURL string `json:"windowsDownloadUrl"`
	AndroidDownloadURL string `json:"androidDownloadUrl"`
	// ReleaseNotes 是更新说明（Markdown），三份形态同公告栏。
	ReleaseNotes     string `json:"releaseNotes"`
	ReleaseNotesHTML string `json:"releaseNotesHtml"`

	// ---- 节点测速 ----
	//
	// DelayTestURL 是客户端做「节点延迟」测试时请求的地址。
	//
	// 为什么由服务端下发而不是写死在客户端里：
	// 测速请求是**穿过代理**发出去的，能不能通取决于线路对目标站点的
	// 可达性。gstatic 在中国大陆的直连完全不可达，某些线路对它的
	// 表现也很差 —— 那种情况下所有节点都会显示「超时」，
	// 用户看到的是「这个功能坏了」，而真正的原因只是一个选错的测速地址。
	//
	// 写死在客户端的话，站长遇到这种情况只能重新编译两个客户端；
	// 下发的话改一个设置就修好了。
	DelayTestURL string `json:"delayTestUrl"`

	// DelayTestTimeoutMS 是单次测速的超时（毫秒）。
	//
	// 也下发：线路慢的站长需要调大它，否则全部节点都判超时。
	DelayTestTimeoutMS int `json:"delayTestTimeoutMs"`

	// ---- 强制弹窗 ----
	//
	// 盖在界面上的弹窗，站长可配内容、时机（含生效时间段）与"几秒后可关"。
	// 详细规则见 popup.go。
	//
	// 为什么整块下发而不是像公告栏那样平铺几个字段：它是**一个功能**，
	// 客户端要么整块用、要么整块忽略（老客户端读不到这个键就什么都不做），
	// 平铺的话新旧字段混在一起，以后每加一项都要担心老客户端误读。
	Popup MetaPopup `json:"popup"`

	// ---- 邮箱验证码（登录 / 找回密码）----
	//
	// 与 Popup 同样的理由整块下发：客户端要么整块用、要么整块忽略
	//（老客户端读不到这个键就只显示密码登录，不会看到半个坏掉的界面）。
	EmailCode MetaEmailCode `json:"emailCode"`

	// ---- 客户端外观 ----
	//
	// 背景图同样整块下发（理由同 Popup）：老客户端读不到 `background` 这个键，
	// 会继续用纯色背景，不会出现"半张背景图"的中间状态。
	Background MetaBackground `json:"background"`

	// ---- 节点速率榜 ----
	//
	// 由站长自己的测速机定时跑一轮、上报到服务端，再统一下发（见 speedtest.go）。
	// **客户端不需要自己测**：测一轮要 4–6GB，那是拿用户的套餐额度做我们的事。
	//
	// 老客户端读不到这个键 → 继续按延迟选点，行为不变。
	SpeedRank SpeedtestRank `json:"speedRank"`

	// ConnectPassword 告诉客户端"要不要在连接前拦一道口令"。
	// **不含密码本身**（见 connectpassword.go 顶部说明）。
	ConnectPassword MetaConnectPassword `json:"connectPassword"`

	// Integrity 是安装包完整性校验用的期望哈希。
	// 客户端拿它和自己算出来的本地哈希比对，不一致就提示并退出。
	Integrity MetaIntegrity `json:"integrity"`

	// ↓↓↓ 以下为兼容既有客户端的扁平字段，与 Contact 内容重复是**故意的**。
	QQNumber     string `json:"qqNumber"`
	QQGroup      string `json:"qqGroup"`
	PurchaseHint string `json:"purchaseHint"`

	// PurchaseURL 是站长配置的**购买页地址**（设置项 `purchase_url`）。
	//
	// 空字符串 = 还没配 → 客户端点套餐卡片时弹「加客服 QQ」的引导弹窗；
	// 非空 → 用系统浏览器打开它。
	//
	// ===========================================================================
	// 为什么放在 meta 而不是每条套餐里
	// ===========================================================================
	// 购买页是"全站一个"：放套餐里等于站长要为每条套餐填一遍同一个网址，
	// 改一次要改 N 处，漏一处就有一档套餐跳到旧页面。
	// 而且 meta 是**登录前**就能拿到的 —— 用户还没登录时点套餐也要能跳转。
	//
	// 与 contact.purchaseUrl 是同一个值（嵌套形态），理由同上面那批扁平字段：
	// 老客户端读顶层、新客户端读 contact，删掉任何一份都会让某一代客户端读不到。
	PurchaseURL string `json:"purchaseUrl"`

	ServerTime int64  `json:"serverTime"`
	Installed  bool   `json:"installed"`
	Brand      string `json:"brand"`

	// DebugLoginAllowlist 是**调试版客户端**允许登录的账号白名单
	//（逗号/分号分隔）。留空 = 用客户端编译时兜底的那份。
	//
	// ===========================================================================
	// 为什么由服务端下发（2026-09-25 站长要求）
	// ===========================================================================
	// 调试包（跟正式包一起编出来的那个）连的是**同一个正式服务端**，
	// 所以它必须限制"谁能登进来"。原来这份名单是**编译进包里的** ——
	// 想换个调试账号就得重新编译、重新装包，而调试包恰恰是"现下现用"的东西。
	//
	// 放服务端之后：后台改一个设置，下次打开调试包就生效。
	//
	// ⚠️ 它会出现在**公开的** meta 里（客户端在登录前就要判断，而登录前
	// 拿不到任何鉴权），所以：
	//   · 别往里写敏感账号（它等于公开了这个邮箱是"站长自己的账号"）；
	//   · 这只是"防误用"，不是安全边界 —— 能反编译的人照样能改掉客户端的判断。
	//     真正的门禁在服务端（账号状态、设备数、套餐）。
	DebugLoginAllowlist string `json:"debugLoginAllowlist,omitempty"`

	// FeedbackGroup 是**出错时引导用户加群反馈**的那个群号。
	//
	// ===========================================================================
	// 为什么由服务端下发（2026-09 线上事故配套）
	// ===========================================================================
	// 线上大量用户（Android 14+ 居多）取配置报
	// `The BC provider no longer provides an implementation for AES/GCM/NoPadding`，
	// 客户端现在会把这类**不可恢复**的错误做成一个弹窗：
	//
	//	发现错误，请添加反馈群【群号】进行反馈
	//
	// 那个【群号】就是这里下发的。**绝不能写死在客户端里**：换群、群满换号、
	// 临时建一个事故群都是常事，而这类提示恰好出现在"用户已经用不了、
	// 正需要找到我们"的时刻 —— 写死就意味着要等一个新版本才能把用户捞回来。
	//
	// 客户端侧的回退顺序（见安卓端 core/FeedbackGroup.kt）：
	// 本字段 → 本机缓存（上次拿到的）→ 客户端编译期兜底值。
	// 服务端这里的回退：`feedback_group` 设置 → `contact_qq_group` → **空**
	//（空 = 让客户端用它自己那份兜底；服务端不代站长对外公布联系方式，
	//  见 DefaultFeedbackGroup 的说明）。
	FeedbackGroup string `json:"feedbackGroup"`

	// Texts 是站长在后台自定义的**客户端界面文案**（键 = 客户端 strings.xml
	// 的资源名，值 = 覆盖后的文字）。客户端拿到后先查这里，查不到再用内置文案，
	// 所以：键名写错/少写都只是"那条用回内置"，永远不会显示空白。
	//
	// 全部内容来自站长在后台填的 JSON（设置键 client_texts），是公开信息 ——
	// 但仍走 omitempty：站长没配时字段整个不发，新客户端无感、老客户端忽略。
	Texts map[string]string `json:"texts,omitempty"`
}

// MetaFeatures 告诉客户端服务端支持哪些能力。
//
// 用功能标志而不是版本号：客户端按"支持不支持"分支比按版本号比较更不容易出错
// （版本号比较要处理 1.10 > 1.9 这类陷阱），而且新功能上线时老客户端自然忽略。
type MetaFeatures struct {
	// 下面 5 个是 PHP 面板原本就有的标志位，老客户端据此决定界面。
	DeviceRegistration       bool `json:"deviceRegistration"`
	RequiresDeviceActivation bool `json:"requiresDeviceActivation"`
	SelfRegistration         bool `json:"selfRegistration"`
	RequiresQq               bool `json:"requiresQq"`
	RequiresPlanGrant        bool `json:"requiresPlanGrant"`

	ConfigEncryption    string `json:"configEncryption"`
	AutoActivateAccount bool   `json:"autoActivateAccount"`
	NodeSelection       bool   `json:"nodeSelection"`
	ModeSelection       bool   `json:"modeSelection"`
	ErrorReport         bool   `json:"errorReport"`
	DeviceSelfService   bool   `json:"deviceSelfService"`
	// ConfigFormats 列出支持的下发格式。安卓用 singbox、Windows 用 clash。
	ConfigFormats []string `json:"configFormats"`
}

// MetaContact 是站长联系方式（由服务端配置，不硬编码在客户端）。
type MetaContact struct {
	QQ      string `json:"qq"`
	QQGroup string `json:"qqGroup"`
	Hint    string `json:"purchaseHint"`

	// PurchaseURL 与 Meta.PurchaseURL 是**同一个值**（嵌套形态）。
	//
	// 空串 = 没配购买页 → 客户端弹「加客服 QQ」的引导弹窗。
	// 为什么发两份：老客户端读的是顶层扁平字段（qqNumber / purchaseHint …），
	// 新客户端读 `contact` 这个嵌套对象 —— 与那批字段同一个理由。
	PurchaseURL string `json:"purchaseUrl"`

	// FeedbackGroup 与 Meta.FeedbackGroup 是**同一个值**（嵌套形态）。
	//
	// 为什么发两份：老客户端读的是顶层的扁平字段（qqNumber / qqGroup …），
	// 新客户端读 `contact` 这个嵌套对象 —— 与那批字段同一个理由，
	// 删掉任何一份都会让某一代客户端读不到群号。见 Meta 顶部的"只增不减"说明。
	FeedbackGroup string `json:"feedbackGroup"`
}

// MetaConnectPassword 告诉客户端"用户点连接时要不要先问一道口令"。
//
// ===========================================================================
// 为什么只下发 enabled 与 hint，**不下发密码**
// ===========================================================================
// meta 是公开接口（登录前就要拉），把密码放这里等于公开。
// 真值留在服务端，客户端填完 POST 一次由服务端核对（见 connectpassword.go）。
//
// Hint 是"去哪儿拿密码"的提示语，由站长在后台编辑 ——
// 换群、换获取方式都不该需要重新发版。
type MetaConnectPassword struct {
	// Enabled 为假时客户端**不弹**输入框，行为与没有这个功能完全一致。
	Enabled bool `json:"enabled"`
	// Hint 显示在输入框上方（如"请加入官方群 XXX 获取连接密码"）。可能为空。
	Hint string `json:"hint"`
}

// MetaIntegrity 是客户端的**安装包完整性**校验依据。
//
// ===========================================================================
// 它解决什么
// ===========================================================================
// 有人把正式包反编译、插入自己的代码（改接口地址、塞广告/劫持）再分发时，
// 客户端启动会拿本地 APK 的 SHA-256 和这里下发的值比 —— 对不上就提示并退出。
//
// 留空 = 不校验：老服务端、还没配的站点、以及**我们自己改动期间**都不受影响。
// 一旦填了，所有客户端都会开始校验，所以站长更新完 APK 要记得同步这个值。
type MetaIntegrity struct {
	// AndroidSha256 是期望的安卓 APK SHA-256（小写或大写十六进制）。
	// 空串 = 不校验安卓端。
	AndroidSha256 string `json:"androidSha256,omitempty"`

	// AndroidVersion 是上面这个哈希**对应的客户端版本**。
	//
	// 客户端只有在自己运行的版本 == 这个值时才做完整性校验，否则跳过 ——
	// 见 integrity.go 顶部说明：不这么做的话，"发了新版但没开强制更新"会把
	// 所有老版本误报成"安装包被修改"。
	//
	// 空串 = 老服务端（没有这个字段）：客户端退回旧行为（有哈希就校验）。
	AndroidVersion string `json:"androidVersion,omitempty"`
}

// MetaEmailCode 告诉客户端"能不能用邮箱验证码登录 / 找回密码"。
//
// ===========================================================================
// 为什么 ResendSeconds 必须下发（而不是客户端写死 60 秒）
// ===========================================================================
// 服务端对"太快重发"的处理是**静默成功**（见 emailcode.go：任何
// "这个邮箱刚刚发过"的可见反馈都是一条账号枚举路径）。
// 于是如果客户端写死 60 秒、而站长把间隔调成了 180 秒：
// 用户在 60 秒时点「重新获取」→ 服务端静默丢弃 → 界面显示"已发送"
// → 用户等一封永远不会来的信，然后以为这个站坏了。
//
// 把真实值下发下来，客户端的倒计时就与服务端一致，那条静默路径
// 只在"真的有人绕过界面"时才会被碰到。
type MetaEmailCode struct {
	// Enabled 为假时客户端**不该显示任何验证码入口**。
	//
	// 它同时要求"开关打开"与"SMTP 配置完整"：只配了一半的站点
	// 如果显示入口，用户点进去必然收不到信（见 mailConfigured 的注释）。
	Enabled bool `json:"enabled"`
	// ResendSeconds 是同一邮箱两次发码的最小间隔（秒）。
	ResendSeconds int `json:"resendSeconds"`
	// CodeLength 是验证码位数，供客户端限制输入框长度。
	CodeLength int `json:"codeLength"`
	// ResetURL 是网页版「找回密码」地址，客户端可以放一个"忘记密码"链接。
	ResetURL string `json:"resetUrl"`
	// LoginURL 是网页版登录地址（找回密码之后引导用户去改密码/登录）。
	LoginURL string `json:"loginUrl"`
}

// DefaultAnnouncement 是公告栏的默认内容（Markdown）。
//
// ===========================================================================
// 从"关于安全"改成"公告栏"
// ===========================================================================
// 原来这里是一段固定的安全说明，站长改不了措辞、也加不了别的内容。
// 现在它是一个**站长自己写的公告栏**，支持 Markdown。
//
// 默认值刻意留空：公告是站长要说的运营信息（维护通知、活动、注意事项），
// 我们替他拟一段反而会被当成"系统自带的、删不掉的东西"。
// 空公告在客户端就是不显示那一栏。
const DefaultAnnouncement = ""

// DefaultInviteNotice 是邀请码那一栏的**醒目提示**，站长可改。
//
// 为什么给一段默认文案（公告那边是留空的）：这一段的作用是"让用户意识到
// 自己的码可以拿去邀请别人"。留空的话功能等于白做 —— 用户看到一串随机字符，
// 不会去点、也不会去分享。所以这里必须有个东西先把话说明白，
// 站长想换成自己的说法随时可以改。
//
// 支持 Markdown（与公告栏同一套渲染器），所以可以用 **粗体**、标题、列表。
const DefaultInviteNotice = "🎁 **把下面的邀请码发给朋友，你们双方都能拿到奖励**"

// DefaultClientTitle 是客户端显示名的最终兜底。
//
// 只有在站长既没配 client_title、也没配 site_name 时才会用到。
const DefaultClientTitle = "Clash 客户端"

// DefaultFeedbackGroup 是反馈群号的编译期兜底 —— **故意留空**。
//
// ===========================================================================
// 为什么服务端**不**给自己编一个默认群号
// ===========================================================================
// 它会被原样下发到一个**公开、无需鉴权**的接口（/api/v1/meta）里，
// 并且会显示给每一个遇到错误的用户（"请添加反馈群【…】"）。
// 一旦在这里写一个默认号，后果是：任何没配这一项的部署都会把用户
// 导向**一个不属于这位站长的群** —— 用户加进去发现不是这个站，
// 或者干脆加不上，而站长完全不知道发生了什么。
//
// 所以这一层的回退到"购买群"就为止；再往下由**客户端**用它自己编译期
// 写死的那份兜底（安卓端 core/FeedbackGroup.kt 的 BUILT_IN_FALLBACK）——
// 那份兜底不会进任何公开接口，而且是由当面知道站长联系方式的人改的。
//
// （另一条硬约束：`internal/cncp` 的 TestMetaIsPublicAndLeaksNothing 会扫描
//
//	meta 的原始 JSON，禁止出现任何账号级/私有值。往这里塞一个字面量群号
//	迟早会撞上它 —— 撞上是对的，那句断言存在的意义就是"公开接口不许夹带"。）
const DefaultFeedbackGroup = ""

// feedbackGroup 决定下发给客户端的反馈群号。
//
// 回退顺序（两级，都是为了"老站点不改配置也能用"）：
//
//	feedback_group（后台新设置）→ contact_qq_group（老设置，购买群）→ 空
//
// 为什么退回 contact_qq_group：很多站的"购买群"与"反馈群"就是同一个群，
// 而那些站点的后台里只有 `contact_qq_group` 这一个群号字段。
//
// 最后为什么可以是空：客户端那一侧还有自己的兜底（服务端下发的 → 本机缓存
// → 客户端编译期兜底）。服务端在这里编一个号 = 代替站长对外公布一个联系方式，
// 那不是服务端该做的决定（见 DefaultFeedbackGroup 的说明）。
// clientTexts 解析后台的 client_texts 设置（JSON 对象：键 = 客户端 strings.xml
// 资源名，值 = 覆盖文案）。
//
// 为什么解析失败时返回 nil 而不是报错：meta 是**所有客户端每次启动都要拉**的
// 公共接口，一条写坏的 JSON 不能让整个 meta 挂掉 —— 最多是"文案没生效"，
// 客户端整体回退内置文字。保存侧（adminpanel）已经做了校验，这里是双保险。
func (s *Service) clientTexts() map[string]string {
	raw := strings.TrimSpace(s.setting("client_texts", ""))
	if raw == "" || raw == "{}" {
		return nil
	}

	var texts map[string]string
	if err := json.Unmarshal([]byte(raw), &texts); err != nil {
		slog.Warn("client_texts is not a valid JSON object; meta will not include custom texts", "error", err)

		return nil
	}

	// 空键/空值没意义，滤掉；其余原样下发（内容是站长自己的话术）。
	clean := make(map[string]string, len(texts))
	for key, value := range texts {
		key = strings.TrimSpace(key)
		value = strings.TrimSpace(value)
		if key == "" || value == "" {
			continue
		}
		clean[key] = value
	}
	if len(clean) == 0 {
		return nil
	}

	return clean
}

func (s *Service) feedbackGroup(qqGroup string) string {
	group := strings.TrimSpace(s.setting("feedback_group", ""))

	// 含空白的值多半是站长粘错了（群号后面跟着说明文字之类）。
	// 直接下发会把提示语排版弄乱，而且用户照着加不上群 —— 当作没填。
	if strings.ContainsAny(group, " \t\r\n") {
		slog.Warn("feedback group contains whitespace; ignored", "value", group)

		group = ""
	}

	if group == "" {
		group = strings.TrimSpace(qqGroup)
	}

	return group
}

// DefaultSecurityNotice 是**公告栏为空时**发给老客户端的兜底文案。
//
// ===========================================================================
// 为什么不写"配置由服务端加密下发""密钥由 DPAPI 保护"这类话
// ===========================================================================
// 那种写法有两个问题：
//
//  1. **对用户没用**。"加密下发""DPAPI"是实现细节，用户看不懂，
//     而他真正需要知道的只有"我看不到、也不需要看节点配置"。
//
//  2. **容易被读成安全承诺**。实测存在过的那段话里还带着
//     "复制到其他电脑也无法解密"这种绝对化表述 —— 哪天被绕过了，
//     站长会很难解释。安全说明只该讲**能当场验证的事实**。
//
// 所以默认值只留一条既准确、又对用户有意义的事实。
// 站长想在公告栏里补充什么，那是他的内容（见 DefaultAnnouncement）。
const DefaultSecurityNotice = "本客户端不提供查看、复制或导出节点配置的功能，这是有意设计的。"

// Meta 返回站点公开信息。
func (s *Service) Meta(baseURL string) Meta {
	return s.MetaForClient(baseURL, "", "")
}

// MetaForClient 与 Meta 相同，但知道**请求方客户端的版本号**。
//
// 为什么需要它：安装包完整性校验的哈希必须**按版本发**（见 integrity.go）——
// 把"最新版"的哈希发给老版本客户端，会把它误报成"安装包被修改"，
// 而事实只是它没升级。clientVersion 为空表示"版本未知"。
func (s *Service) MetaForClient(baseURL, clientVersion, platform string) Meta {
	qq := s.setting("contact_qq", "")
	qqGroup := s.setting("contact_qq_group", "")
	hint := s.setting("purchase_hint", "")
	// 购买页地址：空串 = 没配（客户端退回「加客服 QQ」弹窗）。
	// 只去掉首尾空白：粘贴时最常见的错误就是尾巴上带一个换行，
	// 而带换行的 URL 在客户端打开时会变成"地址无效"，站长完全看不出原因。
	purchaseURL := strings.TrimSpace(s.setting("purchase_url", ""))
	siteName := s.setting("site_name", "Clash 节点分发")
	register := strings.TrimRight(baseURL, "/") + "/register"
	siteRoot := strings.TrimRight(baseURL, "/")

	// 公告栏：优先 `announcement`，为空则退回旧的 `security_notice` 设置。
	//
	// 退回这一步是为了**迁移平滑**：线上如果有人填过 `security_notice`，
	// 公告栏上线后那段话不该凭空消失。
	announcement := strings.TrimSpace(s.setting("announcement", DefaultAnnouncement))
	if announcement == "" {
		announcement = strings.TrimSpace(s.setting("security_notice", ""))
	}

	legacyNotice := markdown.PlainText(announcement)
	if legacyNotice == "" {
		legacyNotice = DefaultSecurityNotice
	}

	// 更新说明：与公告栏同一套三份形态。
	// 更新说明**按平台分开**（2026-10-14 站长要求：安卓和 Windows 完全分开）。
	//
	// 原来两者共用 client_release_notes，于是"发安卓版时写的说明"会显示在
	// Windows 用户的更新提示里 —— 站长看到的就是"Windows 显示安卓的版本"。
	//
	// ⚠️ 这里**故意没有回落**：Windows 那栏空着就是没有说明，不会去借安卓的。
	// 一旦回落，"某次忘了填"就会静默把另一端的文案发出去，正是要修的那个毛病。
	// 旧的共用键 client_release_notes 只作为一次性迁移的来源（见 NewService）。
	releaseNotes := ""
	switch platform {
	case "windows":
		releaseNotes = strings.TrimSpace(s.setting("windows_release_notes", ""))
	case "android":
		releaseNotes = strings.TrimSpace(s.setting("android_release_notes", ""))
	}

	// 客户端显示名：专门的设置优先，没配就跟站点名走，最后兜底。
	//
	// 三步回退是为了"站长只改了一个地方，两处都对"：
	// 大多数站长希望客户端和网站同名，那就只填站点名；
	// 想让客户端单独叫一个名字时才填 client_title。
	clientTitle := strings.TrimSpace(s.setting("client_title", ""))
	if clientTitle == "" {
		clientTitle = siteName
	}
	if clientTitle == "" {
		clientTitle = DefaultClientTitle
	}

	windowsDownload, androidDownload := s.platformDownloadURLs()
	windowsLatest, windowsMin, windowsForce := s.windowsVersions()
	androidLatest, androidMin, androidForce := s.androidVersions(windowsLatest, windowsMin, windowsForce)

	// 只取一次"现在"：弹窗的生效时间段与 serverTime 必须基于同一个时刻，
	// 否则在整点边界上会出现"服务端说 22:00 生效、但下发的 serverTime 还是 21:59"。
	now := time.Now()

	// 出错时的反馈群：后台 feedback_group → 购买群 → 编译期兜底（见 feedbackGroup）
	feedbackGroup := s.feedbackGroup(qqGroup)

	// 客户端界面文案：后台 client_texts（JSON 对象）。解析失败/没配 → 不下发，
	// 客户端整体回退内置文案（见 Texts 字段说明）。
	texts := s.clientTexts()

	return Meta{
		Protocol: Protocol,
		SiteName: siteName,
		// 旧字段 = Windows 的值，供老客户端（全是 Windows）继续使用。
		MinClient: windowsMin,
		Features: MetaFeatures{
			// 自助注册开关跟着设置走：关掉之后老客户端不会再显示注册入口。
			SelfRegistration:         s.registrationAllowed(),
			DeviceRegistration:       true,
			RequiresDeviceActivation: true,
			RequiresQq:               true,
			RequiresPlanGrant:        true,

			ConfigEncryption:    AlgName,
			AutoActivateAccount: s.settingBool("auto_activate_account", true),
			NodeSelection:       true,
			ModeSelection:       true,
			ErrorReport:         true,
			DeviceSelfService:   true,
			ConfigFormats:       []string{"clash", "singbox"},
		},
		Contact: MetaContact{
			QQ:      qq,
			QQGroup: qqGroup,
			Hint:    hint,
			// 购买页地址（与下面的顶层 PurchaseURL 是同一个值）
			PurchaseURL: purchaseURL,
			// 与下面的顶层 FeedbackGroup 是同一个值（见 MetaContact 的说明）
			FeedbackGroup: feedbackGroup,
		},
		// securityNotice 是发给老客户端的纯文本版本。
		//
		// 优先用公告栏的内容（去掉 Markdown 标记）；公告栏为空时退回
		// 旧的 `security_notice` 设置 —— 线上可能有人已经填过它。
		Notice:   legacyNotice,
		Register: register,

		Announcement:     announcement,
		AnnouncementHTML: string(markdown.Render(announcement)),

		// 客户端显示名：专门配置优先，其次跟站点名走，最后兜底。
		ClientTitle: clientTitle,

		LatestVersion: windowsLatest,
		ForceUpdate:   windowsForce,

		// 安卓三条：留空就跟 Windows 一样（见 platformVersions 的注释）。
		AndroidMinClient:     androidMin,
		AndroidLatestVersion: androidLatest,
		AndroidForceUpdate:   androidForce,

		// 旧字段跟着 Windows 那条走：老客户端全是 Windows，
		// 给它们安卓的 apk 地址等于什么都不给。
		DownloadURL:        windowsDownload,
		WindowsDownloadURL: windowsDownload,
		AndroidDownloadURL: androidDownload,

		ReleaseNotes:     releaseNotes,
		ReleaseNotesHTML: string(markdown.Render(releaseNotes)),

		DelayTestURL:       s.delayTestURL(),
		DelayTestTimeoutMS: s.delayTestTimeoutMS(),

		Popup: s.metaPopup(siteName, now),

		EmailCode: MetaEmailCode{
			Enabled:       s.MailConfigured(),
			ResendSeconds: int(s.EmailCodeResendSeconds()),
			CodeLength:    emailCodeLength,
			ResetURL:      siteRoot + "/forgot",
			LoginURL:      siteRoot + "/login",
		},

		Background: s.metaBackground(baseURL),

		SpeedRank: s.MetaSpeedtestRank(now),

		// 连接前的口令闸门（只发开关与提示语，密码留在服务端）
		ConnectPassword: s.MetaConnectPassword(),

		// 安装包完整性：**按请求方版本发**（见 integrity.go 的 integrityForClient）——
		// 版本对不上就发空串，老客户端会跳过校验而不是误报"包被修改"。
		Integrity: s.integrityForClient(clientVersion, androidLatest),

		QQNumber:     qq,
		QQGroup:      qqGroup,
		PurchaseHint: hint,
		// 购买页地址（空串 = 没配 → 客户端弹「加客服 QQ」引导弹窗）
		PurchaseURL: purchaseURL,
		// 出错时引导用户加的那个群（见 Meta.FeedbackGroup 的说明）
		FeedbackGroup: feedbackGroup,
		// 调试版白名单（见 Meta.DebugLoginAllowlist）：留空时客户端用编译时的兜底
		DebugLoginAllowlist: strings.TrimSpace(s.setting("debug_login_allowlist", "")),
		ServerTime:          now.Unix(),
		Installed:           true,
		Brand:               siteName,
		Texts:               texts,
	}
}

// MetaBackground 是客户端界面的背景图（目前安卓端在用）。
//
// ===========================================================================
// 为什么整块下发，而不是平铺两个字段
// ===========================================================================
// 与 Popup / EmailCode 同样的理由：客户端要么整块用、要么整块忽略。
// 老客户端读不到 `background` 这个键，就继续用纯色背景 ——
// 不会出现"背景图铺了一半、卡片还是纯色"的中间状态。
type MetaBackground struct {
	// URL 是背景图直链。**空串 = 不启用背景图**（客户端用纯色背景）。
	URL string `json:"url"`

	// Dim 是遮罩强度 0~0.85：垫在背景图与卡片之间的一层半透明遮罩。
	//
	// 为什么必须让这张图"暗一点"：卡片的毛玻璃是半透明的，背景图越花，
	// 卡片上的字越难读；而站长的图往往是从网上随手挑的。
	// 遮罩颜色**跟着深浅色走**（浅色=白、深色=黑），所以它同时保证了两端的对比度。
	Dim float64 `json:"dim"`

	// Version 是这张图的版本号（URL 的哈希），客户端按它判断"要不要重新下载"。
	//
	// 为什么要单独给一个版本号：站长的图可能放在固定名字的对象存储上
	//（`bg.jpg`），内容换了地址没换。客户端只比对 URL 的话就会一直用缓存里的旧图。
	Version string `json:"version"`

	// Items 是**可选的背景图清单**（站长配了一组图时才有，≥2 条）。
	//
	// 客户端选「随机背景」时从这里随机挑一张 —— 每张都有自己的
	// url（面板的 /bg?i=N）与 version（各自的缓存键）。
	//
	// 为什么单独给一份 Items 而不是让客户端拼：索引与服务端必须一致，
	// 让客户端按数组下标去拼 /bg?i= 很容易与服务端的清单顺序错位。
	//
	// ⚠️ 它是**只增不减**的：老客户端读不到这个键，就继续用 url/version 那张
	//（= 清单里的第一张），行为与没有这个功能时完全一样。
	Items []MetaBackgroundItem `json:"items,omitempty"`
}

// MetaBackgroundItem 是背景图清单里的一张（见 MetaBackground.Items）。
type MetaBackgroundItem struct {
	// URL 是面板自己的取图地址（形如 `{base}/bg?i=2`）。
	URL string `json:"url"`
	// Version 是这一张的缓存键（内容/地址的哈希）。
	Version string `json:"version"`
}

// 背景图遮罩强度的取值范围与默认值。
//
// 上限 0.85 而不是 1：填 1 等于把背景图完全盖住，"有背景图"这件事
// 就在界面上完全看不出来了 —— 而站长会以为自己没配对。
const (
	defaultBackgroundDim = 0.35
	maxBackgroundDim     = 0.85
)

// metaBackground 读背景图设置并收敛成客户端能直接用的值。
func (s *Service) metaBackground(baseURL string) MetaBackground {
	dim := defaultBackgroundDim
	if raw := strings.TrimSpace(s.setting("client_background_dim", "")); raw != "" {
		if value, err := strconv.ParseFloat(raw, 64); err == nil {
			dim = value
		} else {
			slog.Warn("background dim value is not a number; using the default", "value", raw)
		}
	}
	if dim < 0 {
		dim = 0
	}
	if dim > maxBackgroundDim {
		dim = maxBackgroundDim
	}

	// ===========================================================================
	// 下发给客户端的地址是**面板自己的** /bg，不是站长填的那个第三方地址
	// ===========================================================================
	// 由面板去取图、缓存、再发出去（见 background.go 的说明：线上那个带签名的
	// Gitee 直链实测 403，而且国内图床对境外 IP 常常直接拒绝 —— 客户端
	// 连着节点去取图，等于必然失败）。
	//
	// version 仍然按**原始地址**算（见 backgroundSources）：站长换了图 →
	// 版本变 → 客户端缓存自动失效。
	root := strings.TrimRight(baseURL, "/")
	sources := s.backgroundSources()

	// 只有一张图时地址保持 `/bg` 不带参数 —— 与这个功能上线前**逐字节一致**，
	// 老客户端的缓存/ETag 行为不受任何影响。多张时才带 `?i=`（含第 0 张），
	// 这样每一张的地址都明确无歧义。
	multi := len(sources) > 1

	items := make([]MetaBackgroundItem, 0, len(sources))
	for index, source := range sources {
		url := root + backgroundPath
		if multi {
			url = fmt.Sprintf("%s%s?i=%d", root, backgroundPath, index)
		}

		items = append(items, MetaBackgroundItem{URL: url, Version: source.version})
	}

	result := MetaBackground{Dim: dim}

	// 顶层 url/version = 清单里的第一张：老客户端读的就是这两个字段，
	// 于是"没配随机"的站点与以前完全一样，配了的也能正常显示。
	if len(items) > 0 {
		result.URL = items[0].URL
		result.Version = items[0].Version
	}

	// items 只在**多于一张**时才下发：一张时它就是 url/version 的重复，
	// 白白让客户端多解析一段 JSON。
	if multi {
		result.Items = items
	}

	return result
}

// backgroundPath 是面板对外提供的背景图路径。
//
// 放成顶层的一个短路径（而不是 /api/v1/background）：它会被客户端当图片
// 直接下载，路径越短越不容易被中间的缓存/网关搞出意外。
const backgroundPath = "/bg"

// backgroundVersion 把地址折成一个短版本号。
//
// 用哈希而不是直接用 URL：这个值会进客户端的缓存文件名，而地址里可能带
// token/查询串。哈希之后既不泄露地址，也能在地址变化时自然换一个文件名。
func backgroundVersion(url string) string {
	if url == "" {
		return ""
	}

	sum := sha256.Sum256([]byte(url))

	return hex.EncodeToString(sum[:8])
}

// registrationAllowed 表示自助注册是否开启。
//
// 默认**开启**：PHP 面板的 `allow_registration` 默认也是开的，
// 迁移过来的设置里若没有这一项，行为必须与原来一致。
// PublicStats 返回公开的连接统计（在线用户/今日连接/总连接）。
// 不需要登录 —— 客户端在登录页也要展示这些数字。
func (s *Service) PublicStats() store.PublicStats {
	stats, err := s.store.GetPublicStats(time.Now())
	if err != nil {
		return store.PublicStats{}
	}

	return stats
}

func (s *Service) registrationAllowed() bool {
	return s.settingBool("allow_registration", true)
}

func (s *Service) setting(key, fallback string) string {
	return s.store.Setting(key, fallback)
}

// 节点测速的默认参数。
//
// 测速地址用 generate_204 而不是具体网站：它只回一个 204、没有响应体，
// 量的是**建立连接并拿到首个响应**的耗时，不受页面大小和服务器抖动影响。
//
// ===========================================================================
// ⚠️ 开头的 `HTTP://` 是**大写**的 —— 这不是笔误，别"顺手改回来"
// ===========================================================================
// 这是绕开 sing-box 内核里一个硬编码判断的唯一办法，2026-09-25 实测过。
//
// 安卓端的内核是 sing-box，它的 Clash 兼容接口
// （experimental/clashapi/proxies.go，1.14.1 版原文）里有这么两行：
//
//	url := query.Get("url")
//	if strings.HasPrefix(url, "http://") {   // ← 大小写敏感
//	    url = ""                             // ← 明文地址被丢掉
//	}
//
// 丢掉之后会退回它内置的 "https://www.gstatic.com/generate_204"。
// 也就是说：**安卓端从来收不到我们配的明文地址**，一直在用 https 测 ——
// 每测一个节点都要多做一次 TLS 握手。站长反映的"安卓端比 Clash / Windows
// 多 100 多毫秒、很多节点超时"就是这么来的（TLS 实测 +50~170ms，
// 而慢节点本来就在超时边缘）。
//
// 而 Go 的 url.Parse 会把 scheme **规范化成小写**，所以写成 `HTTP://` 时：
//
//	· 上面那个 HasPrefix 不匹配（大小写敏感）→ 地址被保留 ✔
//	· url.Parse 认成 http、端口 80 → 真的发**明文**请求 ✔
//	· mihomo 系客户端（Windows / FlClash）没有那个判断，一样按 http 走 ✔
//
// 真机验证（sing-box 1.14.1，direct 出站，同一台机器、同一时刻）：
//
//	传 http://www.baidu.com/    → 325ms（被丢掉，实际测的是 https gstatic）
//	传 HTTP://www.baidu.com/    →  64ms（明文 http，真的生效）
//	传 https://www.baidu.com/   → 106ms（TLS 的代价）
//	传 http://www.gstatic.com/… → 255ms（被丢掉）
//	传 HTTP://www.gstatic.com/… →  84ms（明文）
//
// 万一以后某个内核版本把大小写也规范化了：地址再次被丢掉 → 退回 https gstatic，
// 也就是**今天的行为**，不会更糟。所以这个写法是"只赚不亏"的。
//
// 超时从 5 秒提到 8 秒：慢节点（那批 1.4–2.6 秒的 CTCU / 低倍率）在手机上
// 加上网络抖动经常贴着 5 秒边缘，"超时"会把"它其实能通、只是很慢"这件事
// 完全盖掉。宁可多等几秒，也要让用户看到真实数字 —— 后台可以再调。
const (
	DefaultDelayTestURL       = "HTTP://www.gstatic.com/generate_204"
	DefaultDelayTestTimeoutMS = 8000
)

// delayTestURL 返回客户端测速时应当请求的地址。
//
// 留空即默认值：绝大多数站长不需要碰它，所以后台默认是空的，
// 而不是预先填一个"看起来像配置"的值。
func (s *Service) delayTestURL() string {
	url := strings.TrimSpace(s.setting("delay_test_url", ""))
	if url == "" {
		return DefaultDelayTestURL
	}

	return url
}

// delayTestTimeoutMS 返回单次测速的超时（毫秒）。
//
// 填了不合法的值（非数字、0、负数）时**退回默认**而不是报错：
// 这是一个纯展示参数，为它让整个 meta 接口失败是不划算的。
// 上下限也要夹 —— 太小会让正常节点全判超时，太大用户点一次要干等。
func (s *Service) delayTestTimeoutMS() int {
	raw := strings.TrimSpace(s.setting("delay_test_timeout_ms", ""))
	if raw == "" {
		return DefaultDelayTestTimeoutMS
	}

	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return DefaultDelayTestTimeoutMS
	}

	if n < 1000 {
		n = 1000
	}
	if n > 60000 {
		n = 60000
	}

	return n
}

// 上游订阅缓存的默认与边界（秒）。
//
// 60 秒是个折中：节点列表很少变，而 60 秒的窗口足以让"连续几次连接"
// 都命中缓存。但真正让连接变快的不是这个 TTL，而是
// upstreamcache.go 里的「先给旧副本、再后台刷新」——
// 用户少的时候（几分钟才连一次）纯 TTL 根本命中不了。
const (
	DefaultUpstreamCacheSeconds = 60
	MaxUpstreamCacheSeconds     = 3600
)

// upstreamCacheTTL 返回上游订阅缓存的有效期。
//
// 0 = **关闭缓存**，行为与本功能上线前完全一致（每次取配置都真去请求上游）。
// 留这个开关是为了万一个别上游的节点列表变化极快、站长宁可慢也要新鲜。
func (s *Service) upstreamCacheTTL() time.Duration {
	raw := strings.TrimSpace(s.setting("upstream_cache_seconds", ""))
	if raw == "" {
		return DefaultUpstreamCacheSeconds * time.Second
	}

	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 {
		// 填了不合法的值就退回默认，而不是让整个取配置流程失败 ——
		// 这是个纯性能参数。
		return DefaultUpstreamCacheSeconds * time.Second
	}

	if n > MaxUpstreamCacheSeconds {
		n = MaxUpstreamCacheSeconds
	}

	return time.Duration(n) * time.Second
}

// platformDownloadURLs 返回 (Windows, 安卓) 两个平台的客户端下载地址。
//
// 规则本身在 store 里（三处调用方共用一份，避免各写各的导致不一致）。
func (s *Service) platformDownloadURLs() (string, string) {
	return s.store.PlatformDownloadURLs()
}

// windowsVersions 返回 Windows 客户端的三条版本设置。
//
// `min_client_version` 留空时给 "1.0.0" —— 与旧行为一致：
// 空值表示"不限制最低版本"，而客户端把它当 1.0.0 处理。
func (s *Service) windowsVersions() (latest, min string, force bool) {
	return strings.TrimSpace(s.setting("latest_client_version", "")),
		s.setting("min_client_version", "1.0.0"),
		s.settingBool("force_client_update", false)
}

// androidVersions 返回安卓客户端的三条版本设置。
//
// ===========================================================================
// 留空 = 跟 Windows 一样
// ===========================================================================
// 站长常常只发一端。要求他把六项都填一遍的话，实际结果是：
// 他填了 Windows 那三条、忘了安卓那三条，而"留空"如果被当成"不做版本提示"，
// 安卓用户就永远收不到更新 —— 而且没有任何报错。
//
// 所以安卓这三条留空时**继承 Windows 的值**，行为与拆分之前完全一致；
// 想给安卓单独设一个版本时再填。
func (s *Service) androidVersions(windowsLatest, windowsMin string, windowsForce bool) (latest, min string, force bool) {
	latest = strings.TrimSpace(s.setting("android_latest_client_version", ""))
	if latest == "" {
		latest = windowsLatest
	}

	min = strings.TrimSpace(s.setting("android_min_client_version", ""))
	if min == "" {
		min = windowsMin
	}

	// 强制更新是布尔量，要区分"没配"和"配成了 0"。
	//
	// 不能用 `s.settingBool(key, windowsForce)`：那样"安卓明确填了 0"
	// 和"安卓没填"会得到同一个结果（都继承 Windows），
	// 而站长明明把安卓的强制更新关掉了却还在强推，是说不通的。
	// 先看原始值是空还是有值，再决定继不继承。
	force = windowsForce
	if raw := strings.TrimSpace(s.setting("android_force_client_update", "")); raw != "" {
		force = s.settingBool("android_force_client_update", false)
	}

	return latest, min, force
}

func (s *Service) settingBool(key string, fallback bool) bool {
	value := s.store.Setting(key, "")

	switch strings.ToLower(value) {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	}

	return fallback
}

/* ------------------------------------------------------------------ 设备注册 */

// DeviceRegistration 是设备注册请求。
type DeviceRegistration struct {
	DeviceID   string
	KeyID      string
	PublicKey  string
	Name       string
	Platform   string
	AppVersion string
	IP         string
}

// DeviceRegistrationResult 是注册结果。
//
// `created` 是**既有客户端在用的字段**：Windows 客户端据此区分
// "这是一台新设备，正在等待站长激活"与"设备之前就注册过了，公钥没变"。
// 少了它客户端只会一直显示同一种文案。
type DeviceRegistrationResult struct {
	DeviceID   string `json:"deviceId"`
	Status     string `json:"status"`
	Created    bool   `json:"created"`
	ServerTime int64  `json:"serverTime"`
}

// RegisterDevice 注册（或更新）一台设备的公钥。
//
// 幂等规则很重要，写错会导致"用户重装客户端后公钥被换掉"或"别人的公钥被覆盖"：
//   - 同一 deviceId 重复注册只刷新 name/platform/lastSeen，**不动 publicKey**
//   - 换了公钥 = 换了一台机器/一次重装 → 状态回到 pending（需要重新激活）
//   - 空的 accountId 是"**没有意见**"，不是"解绑"
//
// 最后一条踩过坑：注册接口在**每次 App 启动**时都会被调用，而那时客户端
// 还没有令牌，只能传空 accountId。若无条件写进去，
// 「登录成功 → 绑定账号 → 下次启动 → 又被空串抹掉」，设备在后台显示成孤儿。
func (s *Service) RegisterDevice(ctx context.Context, request DeviceRegistration) (DeviceRegistrationResult, error) {
	if !cncpcrypto.ValidDeviceID(request.DeviceID) {
		return DeviceRegistrationResult{}, FailWith(CodeInvalidRequest, "Invalid deviceId format.")
	}

	publicKeyBytes, err := cncpcrypto.DecodePublicKey(request.PublicKey)
	if err != nil {
		return DeviceRegistrationResult{}, FailWith(CodeInvalidRequest, "Invalid device public key.")
	}

	// 平台与名字都会进管理界面，必须限长并去掉控制字符 ——
	// 一个含换行的名字能让后台的设备列表排版错乱（还能用来做钓鱼话术）。
	name := sanitizeDisplayName(request.Name)
	platform := normalizePlatform(request.Platform)

	now := time.Now().Unix()

	existing, err := s.store.FindDevice(request.DeviceID)
	if errors.Is(err, store.ErrNotFound) {
		device := store.Device{
			DeviceID:   request.DeviceID,
			KeyID:      request.KeyID,
			PublicKey:  cncpcrypto.EncodePublicKey(publicKeyBytes),
			Name:       name,
			Platform:   platform,
			Status:     "pending",
			CreatedAt:  now,
			LastSeenAt: now,
			LastSeenIP: request.IP,
		}
		if err := s.store.UpsertDevice(device); err != nil {
			return DeviceRegistrationResult{}, Wrap(CodeInternalError, err)
		}

		// 记录注册时声明的客户端版本（「在线用户」页展示用）。
		//
		// ⚠️ 这一句原来被写在上面那个 **失败分支** 里（紧跟 UpsertDevice 的
		// `if err != nil`），于是只有"插入失败"时才会写版本 —— 新设备注册成功
		// 反而永远是空的，管理后台「在线用户」只能显示「未知（注册于旧版本）」。
		// 而 Windows 客户端的心跳与登录都不带版本，只有注册带 appVersion，
		// 所以这个位置错了就等于**从来没有**记录过版本。
		rememberDeviceVersion(s.store, request.DeviceID, request.AppVersion)

		slog.Info("device registered",
			"deviceId", request.DeviceID,
			"platform", platform,
			"appVersion", request.AppVersion,
		)

		return DeviceRegistrationResult{
			DeviceID:   request.DeviceID,
			Status:     "pending",
			Created:    true,
			ServerTime: now,
		}, nil
	}
	if err != nil {
		return DeviceRegistrationResult{}, Wrap(CodeInternalError, err)
	}

	// ---- 已存在的设备：按幂等规则更新 ----
	updated := *existing
	updated.Name = name
	updated.Platform = platform
	updated.LastSeenAt = now
	updated.LastSeenIP = request.IP
	updated.KeyID = request.KeyID

	if existing.PublicKey != cncpcrypto.EncodePublicKey(publicKeyBytes) {
		// 换了公钥 = 换了一台机器/一次重装：必须重新激活。
		// 这是防「用已知 deviceId 覆盖别人公钥后直接取配置」的关键一步。
		updated.PublicKey = cncpcrypto.EncodePublicKey(publicKeyBytes)
		updated.Status = "pending"
		updated.ActivatedAt = nil

		slog.Info("device public key changed; status reset to pending", "deviceId", request.DeviceID)
	}

	if err := s.store.UpsertDevice(updated); err != nil {
		return DeviceRegistrationResult{}, Wrap(CodeInternalError, err)
	}

	// 已存在的设备同样刷新版本：客户端每次启动都会注册一遍，
	// 用户升级到新版本后，这里就是「在线用户」页显示新版本号的唯一机会
	//（Windows 客户端的心跳与登录都不带版本）。
	rememberDeviceVersion(s.store, updated.DeviceID, request.AppVersion)

	return DeviceRegistrationResult{
		DeviceID:   updated.DeviceID,
		Status:     updated.Status,
		Created:    false,
		ServerTime: now,
	}, nil
}

// rememberDeviceVersion 记录设备声明的客户端版本。
//
// 版本只用于「在线用户」页展示，所以**失败不影响注册结果**：写不进去时
// 最坏就是那一行显示「未知」，而让注册整体失败会把一个展示问题升级成
// 用户登不上去。空版本（老客户端不传 appVersion）直接跳过 ——
// SetDeviceVersion 自身也会忽略空串，这里显式判一次是为了不去碰库里已有的值。
func rememberDeviceVersion(s *store.Store, deviceID, appVersion string) {
	appVersion = strings.TrimSpace(appVersion)
	if appVersion == "" {
		return
	}

	if err := s.SetDeviceVersion(deviceID, appVersion); err != nil {
		slog.Warn("failed to record device version", "deviceId", deviceID, "appVersion", appVersion, "error", err)
	}
}

// sanitizeDisplayName 清理设备名，防止控制字符进入管理界面。
func sanitizeDisplayName(name string) string {
	name = strings.TrimSpace(name)
	name = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7F {
			return -1
		}

		return r
	}, name)

	runes := []rune(name)
	if len(runes) > 80 {
		name = string(runes[:80])
	}

	return name
}

// normalizePlatform 把平台名收敛到已知取值。
//
// 收敛而不是原样存：平台名会被管理界面用来渲染图标与筛选，
// 让客户端随意填会让后台出现一堆无法识别的平台。
func normalizePlatform(platform string) string {
	normalized := strings.ToLower(strings.TrimSpace(platform))

	for _, known := range []string{"windows", "android", "macos", "linux", "ios"} {
		if normalized == known {
			return known
		}
	}

	return "unknown"
}

/* ---------------------------------------------------------------------- 登录 */

// LoginRequest 是登录请求。
type LoginRequest struct {
	Account  string
	Password string
	DeviceID string
	IP       string
}

// LoginResult 是登录成功的结果。
type LoginResult struct {
	Token     string
	ExpiresAt int64
	Account   LoginAccountView
	Device    LoginDeviceView
}

// LoginAccountView 是登录响应里的账号部分。
type LoginAccountView struct {
	Email             string `json:"email"`
	QQ                string `json:"qq"`
	PlanCount         int    `json:"planCount"`
	SubscriptionCount int    `json:"subscriptionCount"`
	Status            string `json:"status"`
	// LogPersist 见 AccountView.LogPersist：是否被允许把诊断日志落盘。
	// 登录响应里也带一份，是为了"登录成功当场就能开始记录"。
	LogPersist bool `json:"logPersist"`
}

// LoginDeviceView 是登录响应里的设备部分。
type LoginDeviceView struct {
	DeviceID string `json:"deviceId"`
	Status   string `json:"status"`
	Name     string `json:"name"`
}

// Login 校验凭据并签发会话令牌。
func (s *Service) Login(ctx context.Context, request LoginRequest) (LoginResult, error) {
	accountID, err := normalizeAccountID(request.Account)
	if err != nil {
		return LoginResult{}, err
	}

	if strings.TrimSpace(request.Password) == "" {
		return LoginResult{}, FailWith(CodeInvalidRequest, "Please enter your e-mail and password.")
	}
	if len(request.Password) > 200 {
		return LoginResult{}, FailWith(CodeInvalidRequest, "The password is too long.")
	}
	if !cncpcrypto.ValidDeviceID(request.DeviceID) {
		return LoginResult{}, FailWith(CodeInvalidRequest, "Invalid deviceId format.")
	}

	rateKey := request.IP + "|" + accountID
	if err := s.checkLoginRate(rateKey); err != nil {
		return LoginResult{}, err
	}

	device, err := s.store.FindDevice(request.DeviceID)
	if errors.Is(err, store.ErrNotFound) {
		return LoginResult{}, FailWith(CodeDeviceNotActive, "Device not registered. Please reopen the client.")
	}
	if err != nil {
		return LoginResult{}, Wrap(CodeInternalError, err)
	}

	// 被封禁的设备直接拒绝。
	// 注意这里**先验密码再判断归属**会更安全（避免用错误密码探测设备归属），
	// 但现有实现是提前拒绝的 —— 保持一致的另一个原因见下面的账号查找顺序。
	if device.Status == "blocked" && device.AccountID == accountID {
		return LoginResult{}, FailWith(CodeDeviceNotActive, "This device has been banned.")
	}

	account, err := s.store.FindAccountByEmail(accountID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return LoginResult{}, Wrap(CodeInternalError, err)
	}

	// 账号不存在与密码错误返回**完全相同**的响应。
	// 区分它们等于给攻击者一个枚举有效账号的接口。
	if account == nil {
		s.recordLoginFailure(rateKey)

		return LoginResult{}, FailWith(CodeUnauthorized, "Incorrect account or password.")
	}

	if err := bcrypt.CompareHashAndPassword([]byte(account.PasswordHash), []byte(request.Password)); err != nil {
		s.recordLoginFailure(rateKey)

		return LoginResult{}, FailWith(CodeUnauthorized, "Incorrect account or password.")
	}

	// 密码已通过：清除失败计数
	_ = s.store.ClearRateEvents("login", rateKey)

	return s.completeLogin(ctx, account, request.DeviceID, request.IP, "密码")
}

// completeLogin 是"凭据已经验证通过"之后的**公共收尾**。
//
// ===========================================================================
// 为什么必须抽出来共用（而不是在验证码登录里复制一份）
// ===========================================================================
// 下面这段里有三条**站长会去后台改的运营策略**：
//
//	· 账号状态门禁（pending / disabled）
//	· 「一台设备只能绑一个账号」（singleAccountPerDevice）
//	· 设备名额与自动激活 / 顶替（autoActivateIfRoom）
//
// 各写一份的结果是：某天站长把「一台设备只能绑一个账号」打开，
// 密码登录生效了、验证码登录没生效 —— 而两条路径都在线上跑着，
// 用户只要换一种登录方式就绕过了策略。
//
// 所以这里的分界线不是"密码/验证码"，而是**"凭据验证" 与 "凭据验证之后"**。
// how 只用于日志（"密码" / "验证码"），不参与任何判断。
func (s *Service) completeLogin(
	ctx context.Context,
	account *store.Account,
	deviceID, ip, how string,
) (LoginResult, error) {
	// 重新读一次设备：调用方在读它之后可能又发生了什么，
	// 而下面的绑定/转移判断必须基于**当前**状态。
	device, err := s.store.FindDevice(deviceID)
	if errors.Is(err, store.ErrNotFound) {
		return LoginResult{}, FailWith(CodeDeviceNotActive, "Device not registered. Please reopen the client.")
	}
	if err != nil {
		return LoginResult{}, Wrap(CodeInternalError, err)
	}

	// 封禁的设备直接拒绝。
	if device.Status == "blocked" && device.AccountID == account.AccountID {
		return LoginResult{}, FailWith(CodeDeviceNotActive, "This device has been banned.")
	}

	// 账号级门禁。**刻意放在凭据校验之后** ——
	// 放前面会让「未审核」变成"这个账号存在吗"的探测手段。
	switch account.Status {
	case "pending":
		return LoginResult{}, FailWith(CodeAccountPending, "The account is registered and awaiting approval.")
	case "disabled":
		if refreshed, err := s.store.FindAccount(account.AccountID); err == nil {
			if refreshed.Status != "disabled" {
				account = refreshed

				break
			}
		}

		return LoginResult{}, Fail(CodeAccountDisabled)
	}

	// 账号通过后才允许绑定/转移设备
	if device.AccountID == "" {
		if err := s.store.ClaimDevice(deviceID, account.AccountID); err != nil {
			return LoginResult{}, Wrap(CodeInternalError, err)
		}
	} else if device.AccountID != account.AccountID {
		// ===========================================================================
		// 「一个设备只能绑定一个账号」
		// ===========================================================================
		// 关掉时保持原行为：设备**跟着最后一次登录的账号走**（TransferDevice）。
		// 那是"用户换了个账号登录"的正常场景，但同一个 deviceId 就这样
		// 在不同账号之间流转 —— 一个人可以拿一台设备把账号挨个试一遍，
		// 而站长在后台看到的是"这台设备属于最后登录的那个人"。
		//
		// 打开时直接拒绝，并告诉他怎么办（换设备 / 先在原账号里移除设备）。
		// 不说清楚的话，用户只会看到"登录失败"然后反复重试。
		//
		// ⚠️ 检查放在**凭据校验之后**：放前面会让"这个 deviceId 绑了别的账号吗"
		// 变成一个不需要密码就能探测的接口。
		if s.singleAccountPerDevice() {
			slog.Warn("device bound to another account; sign-in rejected",
				"deviceId", deviceID,
				"boundTo", device.AccountID,
				"attempted", account.AccountID,
				"ip", ip,
				"method", how)

			return LoginResult{}, FailWith(CodeForbidden,
				"这台设备已经登录过别的账号了。一台设备只能绑定一个账号 —— "+
					"请改用你原来的账号登录，或者换一台设备。")
		}

		if err := s.store.TransferDevice(deviceID, account.AccountID); err != nil {
			return LoginResult{}, Wrap(CodeInternalError, err)
		}
	}

	// ===========================================================================
	// 风控：记下"这台设备绑过这个账号"，并检查是不是绑得太多了
	// ===========================================================================
	// 记录必须**每次登录都做**（INSERT OR IGNORE，同一对只留第一次），
	// 因为刷号的人正是靠"反复注册 + 反复登录"来堆账号的，
	// 只在第一次绑定时记会漏掉后面的。
	//
	// 判定放在绑定之后：设备与被封账号的关系要先落库，站长的证据链才完整。
	if err := s.store.BindDeviceAccount(deviceID, account.AccountID, time.Now().Unix()); err != nil {
		slog.Warn("abuse: failed to record the device-account binding", "deviceId", deviceID, "error", err)
	}

	plans, err := s.store.AccountPlans(account.AccountID)
	if err != nil {
		return LoginResult{}, Wrap(CodeInternalError, err)
	}

	deviceLimit := maxDeviceLimit(plans)

	if err := s.autoActivateIfRoom(account.AccountID, deviceLimit, deviceID); err != nil {
		return LoginResult{}, err
	}

	// 重新读设备：上面可能改了它的状态
	device, err = s.store.FindDevice(deviceID)
	if err != nil {
		return LoginResult{}, Wrap(CodeInternalError, err)
	}

	token, tokenHash, err := cncpcrypto.IssueSessionToken()
	if err != nil {
		return LoginResult{}, Wrap(CodeInternalError, err)
	}

	now := time.Now()
	expiresAt := now.Add(SessionTTL).Unix()

	if err := s.store.UpsertSession(store.Session{
		TokenHash:  tokenHash,
		AccountID:  account.AccountID,
		DeviceID:   deviceID,
		CreatedAt:  now.Unix(),
		ExpiresAt:  expiresAt,
		LastUsedAt: now.Unix(),
	}); err != nil {
		return LoginResult{}, Wrap(CodeInternalError, err)
	}

	if err := s.store.UpdateAccountLastLogin(account.AccountID, now.Unix()); err != nil {
		// 记录登录时间失败不该阻断登录 —— 它只是统计信息。
		slog.Warn("failed to update last-login time", "account", account.AccountID, "error", err)
	}

	slog.Info("client signed in",
		"account", account.AccountID,
		"deviceId", deviceID,
		"deviceStatus", device.Status,
		"planCount", len(plans),
		"method", how,
	)

	return LoginResult{
		Token:     token,
		ExpiresAt: expiresAt,
		Account: LoginAccountView{
			Email:             account.Email,
			QQ:                account.QQ,
			PlanCount:         len(plans),
			SubscriptionCount: len(plans),
			Status:            account.Status,
			// 登录就带上：客户端不必等下一次 /account 轮询才开始落盘日志
			LogPersist: account.LogEnabled,
		},
		Device: LoginDeviceView{
			DeviceID: device.DeviceID,
			Status:   device.Status,
			Name:     device.Name,
		},
	}, nil
}

// autoActivateIfRoom 在有名额时激活待激活设备；名额满时顶掉最久未使用的。
//
// ===========================================================================
// 这段逻辑的核心是 Android 清数据的问题
// ===========================================================================
// 安卓端清除应用数据（或重装）必然生成**新的 deviceId**，服务端只能当成新设备。
// 旧行为下它会停在 pending，用户看到"等待站长激活"—— 而清数据前那台设备
// 其实就是同一台手机，早就在占名额了。用户按最自然的提示操作一次
// （清数据重试）就把自己锁在门外，还得找人解。
//
// ===========================================================================
// ⚠️ 只在**确实有待激活设备**时才顶名额
// ===========================================================================
// 早先的实现只看「active 数 >= 上限就顶掉一台」，没有先问一句
// 「真的有设备需要激活吗」。于是**普通重复登录**（当前设备本来就是 active）
// 也会白白顶掉一台在用的设备 —— 用户多登录几次就把自己所有设备都顶没了。
//
// 顶替只应该发生在一件事上：**有一台待激活的设备要进来，而名额满了**。
func (s *Service) autoActivateIfRoom(accountID string, deviceLimit int, currentDeviceID string) error {
	devices, err := s.store.DevicesByAccount(accountID)
	if err != nil {
		return Wrap(CodeInternalError, err)
	}

	hasPending := false
	for _, device := range devices {
		if device.Status == "pending" {
			hasPending = true

			break
		}
	}

	if !hasPending {
		return nil
	}

	if deviceLimit > 0 {
		activeCount := 0
		for _, device := range devices {
			if device.Status == "active" {
				activeCount++
			}
		}

		if activeCount >= deviceLimit {
			victim, err := s.store.LeastRecentlySeenDevice(accountID, currentDeviceID)
			if err == nil && victim != nil {
				if err := s.store.SetDeviceStatus(victim.DeviceID, "blocked"); err != nil {
					return Wrap(CodeInternalError, err)
				}

				// 被顶掉的设备必须**同时注销会话**。
				// 只改设备状态的话，那台设备手里的令牌仍然有效，
				// 而取配置时会因为设备已封禁而被拒 —— 用户看到的是
				// "刚才还能用，突然连不上了"，而原因在另一台设备上。
				if err := s.store.RevokeSessionsForDevice(victim.DeviceID); err != nil {
					slog.Warn("failed to revoke sessions of the displaced device", "deviceId", victim.DeviceID, "error", err)
				}

				slog.Info("device slots full; evicting the least-recently-used device",
					"account", accountID,
					"blocked", victim.DeviceID,
					"lastSeenAt", victim.LastSeenAt,
					"forNew", currentDeviceID,
				)
			} else if !errors.Is(err, store.ErrNotFound) {
				return Wrap(CodeInternalError, err)
			}
			// 一台可顶的都没有（理论上不会）：保持 pending，让站长处理
		}
	}

	// 激活待激活的设备，边激活边检查名额
	for _, device := range devices {
		if device.Status != "pending" {
			continue
		}

		if deviceLimit > 0 {
			count, err := s.store.ActiveDeviceCount(accountID)
			if err != nil {
				return Wrap(CodeInternalError, err)
			}
			if count >= deviceLimit {
				break
			}
		}

		if err := s.store.SetDeviceStatus(device.DeviceID, "active"); err != nil {
			return Wrap(CodeInternalError, err)
		}

		slog.Info("device auto-activated", "deviceId", device.DeviceID, "account", accountID)
	}

	return nil
}

// maxDeviceLimit 取账号所有套餐里的最大设备上限。0 表示不限。
//
// 取最大值而不是第一条：用户可能同时有多个套餐，
// 而"能被几台设备用"应当按最宽松的那个算 —— 否则续费更大套餐后
// 设备上限反而变小，用户会觉得"续费把我的设备踢了"。
func maxDeviceLimit(plans []store.AccountPlan) int {
	limit := 0
	for _, plan := range plans {
		if plan.DeviceLimit > limit {
			limit = plan.DeviceLimit
		}
	}

	return limit
}

// checkLoginRate 检查登录失败限速。
func (s *Service) checkLoginRate(key string) error {
	since := time.Now().Add(-LoginFailWindow).Unix()

	count, err := s.store.CountRateEvents("login", key, since)
	if err != nil {
		// 限速查询失败时**放行**而不是拒绝：拒绝会让限速表出问题
		// 变成"所有人都登录不了"，比暂时不限速严重得多。
		slog.Warn("login rate-limit lookup failed; allowing this request", "error", err)

		return nil
	}

	if count >= LoginFailLimit {
		return FailWith(CodeRateLimited, "Too many failed sign-in attempts. Please try again in 15 minutes.")
	}

	return nil
}

// checkConfigRate 检查取配置限速（按设备）。
func (s *Service) checkConfigRate(deviceID string) error {
	since := time.Now().Add(-ConfigFetchWindow).Unix()

	count, err := s.store.CountRateEvents("config", deviceID, since)
	if err != nil {
		// 限速查询失败时放行，与登录限速同一取舍。
		slog.Warn("config rate-limit lookup failed; allowing this request", "error", err)

		return nil
	}

	if count >= ConfigFetchLimit {
		return FailWith(CodeRateLimited, "Too many config fetches. Please try again later.")
	}

	return nil
}

func (s *Service) recordConfigFetch(deviceID string) {
	if err := s.store.RecordRateEvent("config", deviceID, time.Now().Unix()); err != nil {
		slog.Warn("failed to record a config-fetch rate event", "error", err)
	}
}

func (s *Service) recordLoginFailure(key string) {
	if err := s.store.RecordRateEvent("login", key, time.Now().Unix()); err != nil {
		slog.Warn("failed to record a login-failure rate event", "error", err)
	}
}

// normalizeAccountID 规范化账号标识。
//
// 两种形态都要支持：邮箱（新注册）与 5-12 位纯数字（历史账号）。
// 数字形态不能砍 —— 现有用户里有账号就是纯数字，
// 它们的客户端会拿数字当账号名登录，砍了这些用户直接登录不了。
func normalizeAccountID(raw string) (string, error) {
	value := strings.TrimSpace(raw)
	if value == "" {
		return "", FailWith(CodeInvalidRequest, "Please enter your e-mail and password.")
	}

	if len(value) > 190 {
		return "", FailWith(CodeInvalidRequest, "邮箱格式不正确。")
	}

	for _, r := range value {
		if r < 0x20 || r == 0x7F {
			return "", FailWith(CodeInvalidRequest, "邮箱格式不正确。")
		}
	}

	lowered := strings.ToLower(value)

	// 历史数字账号
	if isDigits(lowered) && len(lowered) >= 5 && len(lowered) <= 12 {
		return lowered, nil
	}

	// 邮箱：必须有 @ 与一个点，且不含空白。
	// 不追求完整实现 RFC 5322 —— 那是无底洞，而真正的验证是"能不能收到邮件"。
	at := strings.Index(lowered, "@")
	if at <= 0 || at == len(lowered)-1 || strings.ContainsAny(lowered, " \t") {
		return "", FailWith(CodeInvalidRequest, "邮箱格式不正确。")
	}
	if !strings.Contains(lowered[at+1:], ".") {
		return "", FailWith(CodeInvalidRequest, "邮箱格式不正确。")
	}

	return lowered, nil
}

func isDigits(value string) bool {
	if value == "" {
		return false
	}
	for _, r := range value {
		if r < '0' || r > '9' {
			return false
		}
	}

	return true
}

/* -------------------------------------------------------------------- 会话 */

// Session 是校验通过的会话（含账号与设备）。
type Session struct {
	TokenHash string
	Account   *store.Account
	Device    *store.Device
}

// Authenticate 校验 Bearer 令牌。
func (s *Service) Authenticate(token string) (*Session, error) {
	if strings.TrimSpace(token) == "" {
		return nil, Fail(CodeUnauthorized)
	}

	tokenHash := cncpcrypto.HashSessionToken(token)

	record, err := s.store.FindSession(tokenHash)
	if errors.Is(err, store.ErrNotFound) {
		return nil, Fail(CodeUnauthorized)
	}
	if err != nil {
		return nil, Wrap(CodeInternalError, err)
	}

	now := time.Now().Unix()
	if record.ExpiresAt > 0 && record.ExpiresAt < now {
		// 过期会话顺手删掉，避免表无限增长
		_ = s.store.RevokeSession(tokenHash)

		return nil, Fail(CodeUnauthorized)
	}

	account, err := s.store.FindAccount(record.AccountID)
	if errors.Is(err, store.ErrNotFound) {
		// 会话指向一个已不存在的账号（现有面板删账号时没清会话，
		// 线上实测有 25 条这种孤儿记录）。这个令牌不该再能用。
		_ = s.store.RevokeSession(tokenHash)

		return nil, Fail(CodeUnauthorized)
	}
	if err != nil {
		return nil, Wrap(CodeInternalError, err)
	}

	device, err := s.store.FindDevice(record.DeviceID)
	if errors.Is(err, store.ErrNotFound) {
		_ = s.store.RevokeSession(tokenHash)

		return nil, FailWith(CodeUnauthorized, "This device has been removed. Please sign in again.")
	}
	if err != nil {
		return nil, Wrap(CodeInternalError, err)
	}

	if err := s.store.TouchSession(tokenHash, now); err != nil {
		slog.Warn("failed to refresh session time", "error", err)
	}

	return &Session{TokenHash: tokenHash, Account: account, Device: device}, nil
}

// Logout 注销当前会话。
func (s *Service) Logout(session *Session) error {
	if err := s.store.RevokeSession(session.TokenHash); err != nil {
		return Wrap(CodeInternalError, err)
	}

	return nil
}

/* -------------------------------------------------------------- 账号视图 */

// PlanView 是客户端看到的单条套餐。
//
// ⚠️ 这些字段是**客户端界面渲染的全部依据**。绝不能加节点地址、
// 上游域名、原始订阅链接 —— 那是整个方案的保密前提。
//
// ===========================================================================
// 可空字段必须真的是"可空"（指针），不能用 0 顶替
// ===========================================================================
// 现有实现里 `remainingDays` / `usedBytes` / `remainingBytes` / `usedPercent`
// 在"没有这个概念"时返回 **null**，而不是 0：
//
//	remainingDays = null  → "长期有效" / "不限"
//	remainingDays = 0     → "今天到期" / "剩余 0 天"
//
// 三个已发布的客户端都按 null 分支渲染（Windows `MainWindow.xaml.cs` 的
// FormatDays、安卓 `MainActivity.formatDays`、网页 `app.js`）。
// 用 0 顶替会让"永不过期"的套餐在用户界面显示成"今天到期" ——
// 这比少一个字段更糟，因为它显示的是一个**看起来合理但是错的**结论。
type PlanView struct {
	ID                string   `json:"id"`
	GrantID           string   `json:"grantId"`
	Title             string   `json:"title"`
	PlanName          string   `json:"planName"`
	ServiceStatus     string   `json:"serviceStatus"`
	Enabled           bool     `json:"enabled"`
	ExpiresAt         string   `json:"expiresAt"`
	RemainingDays     *int     `json:"remainingDays"`
	TrafficLimitBytes int64    `json:"trafficLimitBytes"`
	UsedBytes         *int64   `json:"usedBytes"`
	RemainingBytes    *int64   `json:"remainingBytes"`
	UsedPercent       *float64 `json:"usedPercent"`
	// UsageUpdatedAt 是用量最后一次更新的时间（没有则为 null）。
	UsageUpdatedAt *int64 `json:"usageUpdatedAt"`
	DeviceLimit    int    `json:"deviceLimit"`
	ActiveDevices  int    `json:"activeDevices"`
	CanConnect     bool   `json:"canConnect"`
	// DenyReason 取值见协议文档。**必须始终存在**（可以是 null）——
	// 客户端用 `array_key_exists` 判断字段在不在。
	DenyReason *string `json:"denyReason"`
}

// AccountView 是 `/api/v1/account` 的响应。
//
// ⚠️ 字段集是**既有客户端的渲染契约**，只增不减。`activeDevices` / `notice` /
// `serverTime` 与 `device.activatedAt` 是 PHP 面板原本就返回的，老客户端
// （Windows WPF 的 `AccountInfo`）会读它们 —— 少一个就是界面上少一块内容
// 或者多一行"0 台设备"的错误提示。
type AccountView struct {
	Email         string `json:"email"`
	QQ            string `json:"qq"`
	Status        string `json:"status"`
	DeviceLimit   int    `json:"deviceLimit"`
	ActiveDevices int    `json:"activeDevices"`
	// CreatedAt 是账号的**注册时间**（Unix 秒）。
	//
	// 客户端「我的」页要显示"注册时间"，而在这之前它只能从套餐的到期时间倒推，
	// 那是错的。走与其它字段一样的约定：**只新增、不改名不改类型** ——
	// 老客户端不认识它会直接忽略（JSON 反序列化不会因此失败）。
	CreatedAt int64 `json:"createdAt"`
	// TrafficUsedBytes 是这个账号**全部时间**的上报用量（客户端统计口径，字节）。
	//
	// 为什么不复用 plans[].usedBytes：那个在共用线路上是**整条线路**的累计
	// （上游只报线路级，见 schema.sql 的说明）。「我的」页要显示"这个账号用了多少"，
	// 只能用客户端上报出来的那个数字。
	//
	// ⚠️ 只有 1.3.2 及以后、且真的连过节点的客户端才会有非 0 值；0 表示
	// "还没有上报"，客户端要显示成"—"而不是"0 B"。
	TrafficUsedBytes int64 `json:"trafficUsedBytes"`
	Device           struct {
		DeviceID string `json:"deviceId"`
		Status   string `json:"status"`
		Name     string `json:"name"`
		Platform string `json:"platform"`
		// ActivatedAt 是 **ISO-8601 字符串**，不是 Unix 秒。
		//
		// ⚠️ 这里踩过一次大坑：原来发的是 JSON 数字（*int64），而 PHP 面板发的是
		// `gmdate('c')`（字符串）。Windows 客户端把该字段声明成 `string?`，
		// System.Text.Json 遇到数字 → 整个 `/api/v1/account` **反序列化失败**，
		// 于是客户端永远拿不到账号信息，点连接时报"没有套餐/套餐用不了" ——
		// 明明套餐是好的，用户却以为被停掉了。
		//
		// 教训：这些字段的类型是**既有客户端的契约**，不是服务端随便定的。
		// 空值仍然出 null（客户端把 0 当成 1970 年显示）。
		ActivatedAt *string `json:"activatedAt"`
		// IsCurrent 标记"这就是当前请求的设备"，供自助页高亮。
		IsCurrent bool `json:"isCurrent"`
	} `json:"device"`
	Plans []PlanView `json:"plans"`
	// Notice 只在**没有套餐**时给出，且是给用户看的"下一步做什么"
	// （例如"No plan is available yet. Purchase a plan first."）。
	// 文案里不出现"站长"这类称呼 —— 见 accountNotice 的说明。
	Notice     string `json:"notice"`
	ServerTime int64  `json:"serverTime"`

	// LogPersist 告诉客户端"这个账号是否被允许把诊断日志落盘"。
	//
	// ===========================================================================
	// 为什么由服务端说了算（站长 2026-09 的要求）
	// ===========================================================================
	// 站长的原话：「把 debug 的日志落盘移植到正式版客户端，但必须在服务端面板里
	// 设置已授权的账号才能日志落盘」。也就是：
	//
	//   · 正式包**不再**靠"设备是否已激活"或本地开关来猜（那两者描述的是
	//     "用户登录过没有"，不是授权）；
	//   · 唯一判据是后台账号页上的那个开关（accounts.log_enabled）。
	//
	// 客户端拿到 false 会立刻停止落盘、拿到 true 才开始；**字段缺失**（老服务端）
	// 时保持原状，不能因为一个老版本服务端把用户的日志关掉。
	//
	// 纯增量字段：老客户端不认识它会直接忽略（见下面 Invite 的说明）。
	LogPersist bool `json:"logPersist"`

	// LogUploadRequested 告诉客户端"站长想现在看你的日志，请传上来"。
	//
	// 站长在后台点「请求上传日志」→ 账号上记一个时间戳 → 这个字段变 true →
	// 客户端在下一次 /account 同步（最多 15 秒）时把日志传上来 →
	// 服务端收到后把时间戳清零（见 store.SaveClientLog），字段随之变回 false。
	//
	// 为什么不做成"客户端定时上传"：日志是排查具体问题时才要的东西，
	// 定时传等于一直在传几百 KB 的无用数据，白花用户的流量与服务端的存储。
	LogUploadRequested bool `json:"logUploadRequested"`

	// Invite 是用户自己的邀请码那一块（要显示在客户端显眼位置）。
	//
	// ===========================================================================
	// 这是**纯增量**的协议变更
	// ===========================================================================
	// 老客户端不认识这个字段，JSON 反序列化时会直接忽略 —— 所以不需要
	// 让老版本停用，也不需要升协议版本号。
	//
	// ⚠️ 反过来不成立：**新增字段可以**，改字段名/改类型不行。
	// 这个结构体里那几个字段的类型是既有客户端的契约（见 Device.ActivatedAt
	// 上那段血泪说明），加字段是安全的，动老字段不是。
	Invite *InviteView `json:"invite,omitempty"`
}

// InviteView 是发给客户端的邀请信息。
//
// 刻意**不含 NoticeHTML**：那是给网页用的 HTML，客户端要渲染它就得内置
// 一个 WebView 或者自己写解析器 —— 都不是这里该干的事。
// 客户端要显示提示就用 Notice（Markdown 原文），或者干脆只显示邀请码和链接，
// 那才是用户真正要的东西。
type InviteView struct {
	Enabled bool `json:"enabled"`
	// Code 是用户自己的邀请码，要大字显示。
	Code string `json:"code"`
	// Link 是拼好的注册直链，带上 ?invite=，用户直接复制发出去。
	Link string `json:"link"`
	// InvitedCount 是已经用这个码成功注册的人数。
	InvitedCount int `json:"invitedCount"`
	// Notice 是站长写的那段提示（Markdown 原文，**不是 HTML**）。
	Notice string `json:"notice"`
	// InviterReward / InviteeReward 是"能得到什么"的一句话说明，空串表示不承诺。
	InviterReward string `json:"inviterReward"`
	InviteeReward string `json:"inviteeReward"`
}

// Account 构造账号视图。
func (s *Service) Account(session *Session) (AccountView, error) {
	storedPlans, err := s.store.AccountPlans(session.Account.AccountID)
	if err != nil {
		return AccountView{}, Wrap(CodeInternalError, err)
	}

	activeDevices, err := s.store.ActiveDeviceCount(session.Account.AccountID)
	if err != nil {
		return AccountView{}, Wrap(CodeInternalError, err)
	}

	// 邀请奖励：一次查询，然后把奖励加进每一份套餐。
	//
	// ⚠️ 必须在**这里**加，而不是在 planView 里逐个查 ——
	// 客户端拿到的 trafficLimitBytes 是它显示"剩余流量"的依据，
	// 加漏了就会出现"网页说还有 20G、客户端说没有了"。
	totals, err := s.store.RewardTotals(session.Account.AccountID)
	if err != nil {
		return AccountView{}, Wrap(CodeInternalError, err)
	}
	plans := store.ApplyRewardsAll(storedPlans, totals)

	deviceLimit := maxDeviceLimit(plans)
	now := time.Now().Unix()

	// 客户端上报的累计用量（「我的」页的"已用流量"）。
	//
	// 失败只记日志、不当成错误：这是展示用的数字，取不到就不显示，
	// 不该让整个账号接口报错（那会让客户端连账号信息都拿不到）。
	trafficUsed, err := s.store.AccountTrafficTotalFor(session.Account.AccountID)
	if err != nil {
		slog.Warn("failed to read the account's cumulative usage", "account", session.Account.AccountID, "error", err)
	}

	view := AccountView{
		Email:            session.Account.Email,
		QQ:               session.Account.QQ,
		Status:           session.Account.Status,
		CreatedAt:        session.Account.CreatedAt,
		TrafficUsedBytes: trafficUsed,
		DeviceLimit:      deviceLimit,
		ActiveDevices:    activeDevices,
		Notice:           s.accountNotice(session.Account.Status, len(plans)),
		ServerTime:       now,
		// 站长在后台按账号开的"允许落盘日志"（见 AccountView.LogPersist 的说明）
		LogPersist: session.Account.LogEnabled,
		// 站长点了「请求上传日志」，还没收到 → 请客户端现在传（见 AccountView.LogUploadRequested）
		LogUploadRequested: session.Account.LogRequestAt > 0,
	}
	view.Device.DeviceID = session.Device.DeviceID
	view.Device.Status = session.Device.Status
	view.Device.Name = session.Device.Name
	view.Device.Platform = session.Device.Platform
	view.Device.ActivatedAt = formatActivatedAt(session.Device.ActivatedAt)
	view.Device.IsCurrent = true

	for _, plan := range plans {
		view.Plans = append(view.Plans, s.planView(plan, session.Device, activeDevices, now))
	}

	return view, nil
}

// accountNotice 在没有套餐时给一句可操作的提示。
//
// 没有这句提示，用户看到的是一张空列表，只能来问"为什么没有节点"。
//
// 两种状态的**下一步动作完全不同**，所以必须分开说：
//   - 待审核：他什么也做不了，等审核通过就行，不该催他去买；
//   - 已通过但没套餐：直接告诉他去购买套餐，这是唯一能推进的动作。
//
// ⚠️ 文案里不要出现"站长"这类称呼。用户既不知道谁是站长、也不知道去哪找，
// "请联系站长开通"对他说了等于没说。该给的只有**下一步动作**。
func (s *Service) accountNotice(status string, planCount int) string {
	if planCount > 0 {
		return ""
	}

	if status == "pending" {
		return "账号正在等待审核，通过后重新登录即可连接。"
	}

	return "No plan is available yet. Purchase a plan first."
}

// planView 把一条套餐渲染成客户端要的形状。
func (s *Service) planView(
	plan store.AccountPlan,
	device *store.Device,
	activeDevices int,
	now int64,
) PlanView {
	view := PlanView{
		ID:                plan.GrantID,
		GrantID:           plan.GrantID,
		Title:             plan.Title,
		PlanName:          plan.PlanName,
		ServiceStatus:     plan.ServiceStatus,
		Enabled:           plan.ServiceStatus == "normal",
		TrafficLimitBytes: plan.TrafficLimitBytes,
		DeviceLimit:       plan.DeviceLimit,
		ActiveDevices:     activeDevices,
	}

	// 有到期时间才给 remainingDays，没有就是 null（= 长期有效）。
	//
	// 注意这里**不能**用 0 表示"没有"：0 的含义是"今天到期"。
	if plan.ExpiresAt > 0 {
		view.ExpiresAt = time.Unix(plan.ExpiresAt, 0).UTC().Format(time.RFC3339)
		days := daysUntil(plan.ExpiresAt, now)
		view.RemainingDays = &days
	}

	// 剩余流量。上限为 0 表示不限 —— 这时 remainingBytes 保持 null，
	// 客户端据此显示"不限量"（-1 是历史遗留的哨兵值，现有实现不发它）。
	if plan.TrafficLimitBytes > 0 {
		remaining := plan.TrafficLimitBytes - plan.LastUsedBytes
		if remaining < 0 {
			remaining = 0
		}
		used := plan.LastUsedBytes
		percent := float64(plan.LastUsedBytes) / float64(plan.TrafficLimitBytes) * 100

		view.RemainingBytes = &remaining
		view.UsedBytes = &used
		view.UsedPercent = &percent
	}

	view.DenyReason = denyReason(plan, device, activeDevices, now)
	view.CanConnect = view.DenyReason == nil

	return view
}

// denyReason 判断这条套餐为什么不能用，返回 nil 表示可用。
//
// ===========================================================================
// 判定顺序是有讲究的
// ===========================================================================
// 从"最不可抗"到"最可抗"排：先服务端停止 → 再到期 → 再超流量 →
// 再设备问题。这样用户看到的是**最需要他采取行动**的那条原因。
//
// 反过来（先报设备问题）会出现误导：套餐早就到期了，却提示"设备未激活"，
// 用户去找站长问设备，站长一看是到期问题 —— 白跑一趟。
func denyReason(plan store.AccountPlan, device *store.Device, activeDevices int, now int64) *string {
	reason := func(value string) *string { return &value }

	// 服务端状态优先：这是站长主动停的，用户做什么都没用
	switch plan.ServiceStatus {
	case "maintenance":
		return reason("maintenance")
	case "stopped":
		return reason("stopped")
	case "disabled":
		return reason("disabled")
	}

	if plan.ExpiresAt > 0 && plan.ExpiresAt < now {
		return reason("expired")
	}

	if plan.TrafficLimitBytes > 0 && plan.LastUsedBytes >= plan.TrafficLimitBytes {
		return reason("quota_exceeded")
	}

	switch device.Status {
	case "blocked":
		return reason("device_blocked")
	case "pending":
		return reason("device_not_active")
	}

	return nil
}

func daysUntil(timestamp, now int64) int {
	if timestamp <= now {
		return 0
	}

	// 向上取整：还剩几小时应当显示"1 天"，显示"0 天"会让用户以为已到期。
	seconds := timestamp - now

	return int((seconds + 86399) / 86400)
}

// formatActivatedAt 把设备的激活时间格式化成 **ISO-8601 字符串**（UTC）。
//
// 为什么要专门写一个函数：这个字段的类型是**既有客户端的契约**。
// 服务端曾经直接发 Unix 数字，而 Windows 客户端的属性声明是 `string?`，
// System.Text.Json 遇到数字就抛异常 → 整个 `/api/v1/account` 反序列化失败
// → 客户端拿不到账号信息 → 用户点连接时看到"没有套餐"（套餐其实是好的）。
//
// 格式对齐 PHP 面板的 `gmdate('c')`。空值返回 nil（JSON null）：
// 客户端把 0 或零值时间显示成 1970 年。
func formatActivatedAt(unix *int64) *string {
	if unix == nil || *unix <= 0 {
		return nil
	}

	formatted := time.Unix(*unix, 0).UTC().Format(time.RFC3339)

	return &formatted
}

/* ---------------------------------------------------------------- 错误上报 */

// ErrorReport 是客户端上报的错误。
//
// 服务端**只写不读**（没有任何读回接口）。这是有意的：
// 上报内容来自客户端，可能包含客户端本地路径、设备名等信息，
// 提供读回接口就等于给了一个"看别人设备信息"的入口。
type ErrorReport struct {
	Platform      string `json:"platform"`
	ClientVersion string `json:"clientVersion"`
	Stage         string `json:"stage"`
	Message       string `json:"message"`
}

// ReportError 接收并保存一条客户端错误上报。
//
// 返回值 dropped 表示"超出限速，这条没收，但请当作成功"。
//
// 为什么超限也返回成功而不是 429：客户端收到失败会**保留本地日志下次重试**，
// 于是它每小时都来撞一次墙，日志里全是同一个账号的重试记录。
// 告诉它"收到了"让它把本地那份删掉，比让它无限重试更好 ——
// 而"这个账号在频繁报错"这件事，从限速计数里本来就看得出来。
func (s *Service) ReportError(session *Session, report ErrorReport, ip string) (bool, error) {
	// 限速：每账号每小时 10 条。客户端异常循环上报会把库写满。
	since := time.Now().Add(-time.Hour).Unix()
	count, err := s.store.CountRateEvents("report", session.Account.AccountID, since)
	if err != nil {
		slog.Warn("report rate-limit lookup failed; allowing this request", "error", err)
	}
	if count >= 10 {
		slog.Info("error report over the limit; dropped",
			"account", session.Account.AccountID, "stage", report.Stage)

		return true, nil
	}

	if err := s.store.RecordRateEvent("report", session.Account.AccountID, time.Now().Unix()); err != nil {
		slog.Warn("failed to record a report rate event", "error", err)
	}

	// 服务端**再脱敏一次**。不能只依赖客户端 —— 客户端可能是改过的版本，
	// 也可能因为 bug 漏掉某条规则。日志里出现上游地址就等于配置泄露。
	scrubbed := ScrubReport(report.Message)

	if err := s.store.InsertClientReport(store.ClientReport{
		AccountID:     session.Account.AccountID,
		DeviceID:      session.Device.DeviceID,
		Platform:      report.Platform,
		ClientVersion: report.ClientVersion,
		Stage:         report.Stage,
		Message:       scrubbed,
		IP:            ip,
		CreatedAt:     time.Now().Unix(),
	}); err != nil {
		return false, Wrap(CodeInternalError, err)
	}

	return false, nil
}

// MaxClientLogBytes 是一次上传的日志正文上限（512KB，与客户端的文件上限一致）。
const MaxClientLogBytes = 512 * 1024

// ClientLogUpload 是客户端上传的诊断日志。
type ClientLogUpload struct {
	Platform      string
	ClientVersion string
	Content       string
}

// SaveClientLog 保存客户端上传的诊断日志。
//
// ===========================================================================
// 只有**被授权的账号**能传（这是这个功能的安全边界）
// ===========================================================================
// 面板里的「日志落盘」开关（accounts.log_enabled）是唯一的授权来源：
//
//	· 没开 → 直接拒绝（错误码 log_not_allowed），一个字节都不收；
//	· 开了 → 存下来（每台设备只留最新一份），并**清掉待处理的请求标记**。
//
// 为什么坚持这道门：这张表里装的是用户设备上的诊断信息。允许任何登录用户
// 随便传，等于把面板变成"谁都能往里塞东西的仓库"——站长既分不清真假，
// 也失去了"我授权了谁"这件事的意义。
func (s *Service) SaveClientLog(session *Session, upload ClientLogUpload) (int, error) {
	if !session.Account.LogEnabled {
		return 0, FailWith(CodeForbidden, "This account is not authorized to upload logs.")
	}

	content := upload.Content
	truncated := false
	if len(content) > MaxClientLogBytes {
		content = content[:MaxClientLogBytes]
		truncated = true
	}

	if strings.TrimSpace(content) == "" {
		return 0, FailWith(CodeInvalidRequest, "The log content is empty.")
	}

	// 服务端**再脱敏一次**（同 ReportError 的理由：客户端可能是改过的版本，
	// 也可能因为 bug 漏掉某条规则）。日志里出现上游地址就等于配置泄露。
	content = ScrubReport(content)

	if err := s.store.SaveClientLog(store.ClientLog{
		AccountID:     session.Account.AccountID,
		DeviceID:      session.Device.DeviceID,
		Platform:      upload.Platform,
		ClientVersion: upload.ClientVersion,
		DeviceName:    session.Device.Name,
		SizeBytes:     int64(len(content)),
		Content:       content,
	}); err != nil {
		return 0, Wrap(CodeInternalError, err)
	}

	slog.Info("client log saved",
		"account", session.Account.AccountID,
		"device", session.Device.DeviceID,
		"bytes", len(content),
		"truncated", truncated,
	)

	return len(content), nil
}

/* ------------------------------------------------------------------ 设备状态 */

// DeviceStatusView 是 `GET /api/v1/devices/{deviceId}` 的响应。
//
// ⚠️ **无鉴权**接口。所以这里只回状态，绝不回公钥、账号、套餐、节点 ——
// deviceId 是可以被枚举猜测的（虽然 32 位 hex 很难猜中），
// 一旦回任何可用于关联的信息，它就成了一个免费的探测接口。
type DeviceStatusView struct {
	DeviceID   string `json:"deviceId"`
	Found      bool   `json:"found"`
	Status     string `json:"status"`
	Created    bool   `json:"created"`
	HasAccount bool   `json:"hasAccount"`
	ServerTime int64  `json:"serverTime"`
}

// DeviceStatus 回读一台设备在服务端的真实状态。
//
// ===========================================================================
// 为什么需要这个接口
// ===========================================================================
// `devices/register` 的响应只是"我们处理了这次注册"，
// 客户端据此无法确认写入真的落库了。注册后回读一次，
// 才能把"设备未注册"这类错误在**登录之前**就拦下来并给出准确原因 ——
// 否则用户看到的是登录接口报的 `device_not_active`，而真正的原因
// （注册请求压根没成功、或者被中间设备拦了）被掩盖了。
//
// 设备不存在**不是错误**：返回 `found=false` + 200，让客户端自己决定怎么提示。
func (s *Service) DeviceStatus(deviceID string) (DeviceStatusView, error) {
	if !cncpcrypto.ValidDeviceID(deviceID) {
		return DeviceStatusView{}, FailWith(CodeInvalidRequest, "Invalid deviceId format.")
	}

	now := time.Now().Unix()

	device, err := s.store.FindDevice(deviceID)
	if errors.Is(err, store.ErrNotFound) {
		return DeviceStatusView{
			DeviceID:   deviceID,
			Found:      false,
			Status:     "unknown",
			ServerTime: now,
		}, nil
	}
	if err != nil {
		return DeviceStatusView{}, Wrap(CodeInternalError, err)
	}

	return DeviceStatusView{
		DeviceID: deviceID,
		Found:    true,
		Status:   device.Status,
		Created:  false,
		// 只回"有没有归属账号"，不回是谁 —— 后者是可用于关联的信息。
		HasAccount: device.AccountID != "",
		ServerTime: now,
	}, nil
}

/* ------------------------------------------------------------------ 工具 */

// ConfigSource 是一次出配置所需的全部素材。
type ConfigSource struct {
	Plan     store.AccountPlan
	Upstream *store.Upstream
	Profile  *store.RewriteProfile
}

// resolveConfigSource 找出"给这条套餐出配置要用哪个上游与哪份改写规则"。
//
// ===========================================================================
// 这是整条链路里最容易出错的一步，因为素材分散在三处
// ===========================================================================
//  1. 套餐自带的地址（account_plans.upstream_url_enc）—— 优先
//  2. 套餐关联的上游（account_plans.upstream_id）
//  3. 兜底的第一个可用上游
//
// 现有 PHP 实现还有更绕的一层：grant 型套餐自己不带上游地址，
// 要先按 plan_name 去匹配该账号的订阅。新架构把那个间接层去掉了 ——
// 迁移时已经把解析结果落到 account_plans.upstream_url_enc。
//
// 顺序反了（先看 upstream_id 而不是自带地址）的后果：套餐单独指定的地址
// 被忽略，用了账号级的上游 —— 用户看到的节点与站长配的不一致。
func (s *Service) resolveConfigSource(plan store.AccountPlan) (ConfigSource, error) {
	source := ConfigSource{Plan: plan}

	// 1) 套餐自带的地址
	if plan.UpstreamURL != "" {
		source.Upstream = &store.Upstream{
			Name:          plan.Title,
			URL:           plan.UpstreamURL,
			UserAgent:     "",
			Enabled:       true,
			ServiceStatus: "normal",
		}
	} else if plan.UpstreamID != nil {
		// 2) 关联的上游
		item, err := s.store.UpstreamByID(*plan.UpstreamID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return source, Wrap(CodeInternalError, err)
		}
		source.Upstream = item
	}

	// 3) 兜底
	if source.Upstream == nil || source.Upstream.URL == "" {
		fallback, err := s.store.FirstEnabledUpstream()
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return source, Wrap(CodeInternalError, err)
		}
		if fallback != nil && fallback.URL != "" {
			source.Upstream = fallback
		}
	}

	if source.Upstream == nil || source.Upstream.URL == "" {
		return source, FailWith(CodeUpstreamError,
			"这条套餐还没有配置可用的订阅源，请稍后重试。")
	}

	if source.Upstream.URLDecryptError != nil {
		return source, Wrap(CodeInternalError, fmt.Errorf(
			"上游地址无法解密（master.key 是否与数据一起恢复过？）：%w", source.Upstream.URLDecryptError))
	}

	// 改写规则：没有就用零值（不改写）
	if plan.RewriteProfileID != nil {
		profile, err := s.store.RewriteProfileByID(*plan.RewriteProfileID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return source, Wrap(CodeInternalError, err)
		}
		source.Profile = profile
	}

	return source, nil
}

// upstreamInfoNodePatterns 是**上游自带的信息节点**名称特征。
//
// ===========================================================================
// 为什么必须无条件排掉它们
// ===========================================================================
// 上游订阅商会往配置里塞几条"假节点"，名字本身就是给用户看的公告：
//
//	剩余流量：931.61 GB
//	距离下次重置剩余：8 天
//	套餐到期：2026-09-27
//
// 这些数字是**上游账号的**，不是我们用户的：831GB 是站长批发的额度、
// 09-27 是站长跟上游的结算日。原样下发有两个后果：
//  1. 用户看到的是别人的账，会来问"我的流量怎么少了"；
//  2. 等于把站长的上游成本结构（额度、结算日）摊给所有用户看。
//
// 而本站**自己也会注入**两条信息节点（"剩余流量："/"套餐到期："），
// 用的是这条套餐的真实数据。所以上游那几条永远是多余的，直接删掉。
//
// 为什么不靠站长在"排除节点"里填：他太容易漏（线上两个套餐档案里
// 就有一个是空的），而漏了的后果是**泄漏上游账目**，不是少个功能。
// 这里做成默认行为，站长想改也改不掉 —— 这是有意的。
var upstreamInfoNodePatterns = []string{"流量", "重置", "到期"}

// rewriteOptions 把改写档案转成 clashcfg 的参数。
func rewriteOptions(profile *store.RewriteProfile) clashcfg.RewriteOptions {
	if profile == nil {
		return clashcfg.RewriteOptions{}
	}

	return clashcfg.RewriteOptions{
		ExcludedProxies: decodeStringList(profile.ExcludedProxies),
		GroupRenames:    decodeStringMap(profile.GroupRenames),
		DeletedGroups:   decodeStringList(profile.DeletedGroups),
		NodeNamePrefix:  profile.NodeNamePrefix,
		NodeNameSuffix:  profile.NodeNameSuffix,
		NodeNameRules:   decodeStringMap(profile.NodeNameRules),
		ServerRewrites:  decodeStringMap(profile.ServerRewrites),
		RewriteHosts:    profile.RewriteSNI,
	}
}
