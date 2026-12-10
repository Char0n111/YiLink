package cncp

import (
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Handler 把 cncp/v1 的业务逻辑挂到 HTTP 上。
type Handler struct {
	service *Service
	// baseURL 用于 meta 里的注册页地址（客户端点"注册"要跳到这里）。
	baseURL string
	// trustProxyHeaders 决定是否采信 X-Forwarded-For。
	//
	// 默认**不采信**：这个头是客户端可以随便伪造的，而它被用在**限速的 key** 上。
	// 采信它等于让攻击者每次请求换一个假 IP，把登录失败限速完全绕过。
	// 只有在确实位于受信任的反向代理之后（我们的部署就是 nginx）才打开。
	trustProxyHeaders bool
}

// NewHandler 构造 HTTP 层。
func NewHandler(service *Service, baseURL string, trustProxyHeaders bool) *Handler {
	return &Handler{
		service:           service,
		baseURL:           strings.TrimRight(baseURL, "/"),
		trustProxyHeaders: trustProxyHeaders,
	}
}

// Register 把所有 cncp/v1 路由挂到 mux 上。
//
// 用标准库的 ServeMux（Go 1.22+ 支持方法与通配符），不引入路由框架 ——
// 端点只有 9 个，框架带来的间接层比它省下的代码多。
//
// ⚠️ 端点集必须**覆盖 PHP 版 ClientApi::handle() 的全部路由**。
// 少一个的后果不是"少个功能"，而是**已经装在用户机器上的客户端**某个按钮
// 静默失效 —— 而客户端不会因此报错，只会显示空白或"操作失败"。
// 对照表（PHP 路由 → 本文件）：
//
//	''/'meta'                      → GET  /api/v1/meta
//	devices/register               → POST /api/v1/devices/register
//	devices/{d_xxx}                → GET  /api/v1/devices/{deviceId}
//	auth/register                  → POST /api/v1/auth/register
//	auth/login                     → POST /api/v1/auth/login
//	auth/logout                    → POST /api/v1/auth/logout
//	account                        → GET  /api/v1/account
//	config                         → POST /api/v1/config
//	report                         → POST /api/v1/report
//
// meta 的字段**只增不减**（见 service.go 里 Meta 的说明）。客户端侧新增的
// `feedbackGroup`（出错时「请添加反馈群【…】进行反馈」用的群号）就是走这条
// 已有的 meta 接口下发的，**没有另开平行通道**。
func (h *Handler) Register(mux *http.ServeMux) {
	// 裸 `/api/v1` 是 `/api/v1/meta` 的别名 —— 现有实现就是这样
	// （`ClientApi::handle()` 把空前缀当成 meta），协议文档也把它列为有效入口。
	// 少了它，探测 `/api/v1` 的客户端会拿到 404，而那个 404 看起来像
	// "这台服务器没有 cncp 接口"，与真实情况（只是少了别名）完全不同。
	mux.HandleFunc("GET /api/v1", h.handleMeta)
	mux.HandleFunc("GET /api/v1/meta", h.handleMeta)
	// 套餐目录（客户端「套餐」页）。公开无鉴权 —— 用户买之前得先看到有什么，
	// 这也是整个协议里唯一一个"还没有任何凭据的时刻"就要能调的接口。
	// 契约见 docs/套餐页-服务端套餐目录.md。
	mux.HandleFunc("GET /api/v1/plans", h.handlePlans)
	mux.HandleFunc("GET /api/v1/stats", h.handlePublicStats)
	mux.HandleFunc("POST /api/v1/devices/register", h.handleRegisterDevice)
	mux.HandleFunc("GET /api/v1/devices/{deviceId}", h.handleDeviceStatus)
	mux.HandleFunc("POST /api/v1/auth/register", h.handleRegisterAccount)
	mux.HandleFunc("POST /api/v1/auth/login", h.handleLogin)
	// 邮箱验证码：先 POST /auth/code 拿码，再 POST /auth/login/code 换令牌。
	mux.HandleFunc("POST /api/v1/auth/code", h.handleEmailCode)
	mux.HandleFunc("POST /api/v1/auth/login/code", h.handleLoginByCode)
	mux.HandleFunc("POST /api/v1/auth/logout", h.handleLogout)
	mux.HandleFunc("GET /api/v1/account", h.handleAccount)
	// 在线时长心跳：客户端连着节点时每约 60 秒调一次。
	mux.HandleFunc("POST /api/v1/connection/heartbeat", h.handleHeartbeat)
	mux.HandleFunc("POST /api/v1/config", h.handleConfig)
	// 连接密码：客户端在用户点「连接」时先调这条核一次口令（见 connectpassword.go）。
	// 服务端没开这个功能时它**恒返回成功**，所以老客户端、未开启的站点都不受影响。
	mux.HandleFunc("POST /api/v1/connect-password/verify", h.handleVerifyConnectPassword)
	mux.HandleFunc("POST /api/v1/report", h.handleReport)
	// 云端配置备份：客户端「备份与恢复」的服务端存储（每账号一份，覆盖式）。
	// 内容只有应用偏好，没有节点与订阅，见 accountbackup.go 顶部说明。
	mux.HandleFunc("GET /api/v1/backup", h.handleBackupGet)
	mux.HandleFunc("POST /api/v1/backup", h.handleBackupSave)
	// 被授权账号上传诊断日志（站长在后台点「请求上传日志」后客户端就传这个）
	mux.HandleFunc("POST /api/v1/log", h.handleClientLog)


	// ===========================================================================
	// 测速机（站长自己的那台 Linux）用的两条接口
	// ===========================================================================
	// 它们**不属于 cncp/v1 客户端协议**：客户端不会调用，也不该知道存在。
	// 鉴权用的是后台生成的独立令牌（speedtest_token），不是客户端会话、
	// 也不是管理员口令 —— 那台电脑放在家里，被翻出来时不该等于后台账号泄露。
	//
	//   GET  /plan    现在该不该跑、几点跑、最近一轮是什么时候
	//   POST /report  一轮结果（每个节点：平均/最大速度、下载量、耗时）
	mux.HandleFunc("GET /api/v1/speedtest/plan", h.handleSpeedtestPlan)
	mux.HandleFunc("POST /api/v1/speedtest/report", h.handleSpeedtestReport)

	// 公开订阅链接 `/s/{slug}`。
	//
	// ⚠️ 这条路由**不属于 cncp/v1 协议**，也不被我们的自研客户端调用 ——
	// 它是给第三方 Clash 客户端（FlClash / Clash Verge / ClashMetaForAndroid）
	// 用的，站长把链接发给用户、用户填进自己的客户端。
	// 线上 7 天里它有 140 次请求，其中 100+ 来自真实用户客户端的自动刷新。
	// 详见 subscription.go 顶部的说明。
	mux.HandleFunc("GET /s/{slug}", h.HandlePublicSubscription)
	mux.HandleFunc("HEAD /s/{slug}", h.HandlePublicSubscription)

	// 背景图：客户端拿 meta.background.url 里的这个地址来取图（见 background.go）。
	//
	// 为什么由面板转发而不是让客户端直连站点填的第三方地址：
	// 线上那个 Gitee 带签名直链**实测一直 403**（签名过期 + 防盗链），
	// 而国内图床对"从境外节点过来的请求"常常直接拒绝 —— 客户端连上节点后
	// 去取图基本必然失败。面板取一次、缓存住、用自己的域名发出去，
	// 客户端本来就在访问这个域名，一定通。
	mux.HandleFunc("GET /bg", h.handleBackground)
	mux.HandleFunc("HEAD /bg", h.handleBackground)

	// 客户端安装包**不在本服务托管**（2026-10-01：服务器带宽低，几十 MB 的包
	// 走面板会占满带宽影响所有人）。安装包统一放 GitHub Release（gh-proxy 加速），
	// 地址由设置 windows_download_url / android_download_url 下发。

	// 未匹配的 /api/v1/* 走这里。
	// 不注册它的话，"未知路径"会落到站点根处理器上返回 HTML ——
	// 客户端对 HTML 做 json.Unmarshal 会得到"格式错误"，
	// 与"接口不存在"是完全不同的排查方向。
	mux.HandleFunc("/api/v1/", h.handleNotFound)

	// ⚠️ 遗留的 `/api/*` 管理接口**不在这里**，见 internal/manageapi。
	//
	// 曾经它在这里返回 501 not_implemented。现在那套接口已经移植完毕，
	// 由 manageapi.Handler 注册。两套接口共用 `/api` 前缀纯属历史，
	// 但它们的鉴权、信封、错误码都不一样，所以代码也必须是分开的两份
	// （现有 PHP 实现同样是分开的）。
	//
	// `/api/` 这个兜底**不能**在这里注册：那会把 manageapi 的具体路由
	// 全部盖掉（ServeMux 里 `/api/` 比 `/api/upstreams` 更短、
	// 但注册顺序不决定优先级 —— 具体模式优先，所以其实不会盖掉。
	// 真正的问题是"未匹配的 /api/xxx 该返回什么"由 manageapi 决定，
	// 那里返回的是它自己的 404 文案）。
}

/* ------------------------------------------------------------------ 处理器 */

// handleBackground 把当前配置的背景图发给客户端（`GET /bg`）。
//
// 公开、无鉴权：客户端在**登录之前**就要把界面背景画出来，
// 而这张图本来就是贴在界面上给所有人看的，没有秘密可言。
//
// 缓存头给得很长（1 小时）配合 ETag：图本身不会变，变了就是版本变了
// （站长换了地址 → meta.background.version 跟着变 → 客户端会带新的查询参数来取）。
func (h *Handler) handleBackground(writer http.ResponseWriter, request *http.Request) {
	now := time.Now()

	// 取第几张：`?i=N`。没有该参数（或解析失败）就是第 0 张 ——
	// 只配了一张图的站点、以及这个功能上线前的老客户端，走的都是这一条。
	index := 0
	if raw := strings.TrimSpace(request.URL.Query().Get("i")); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 0 {
			http.NotFound(writer, request)

			return
		}

		index = parsed
	}

	data, contentType, err := h.service.BackgroundAt(now, index)
	if err != nil {
		// 取不到图**不是错误页**：这是纯装饰。给 404，客户端会安静地
		// 退回纯色背景（它的 BackgroundImage.load 就是这么写的）。
		http.NotFound(writer, request)

		return
	}

	version := h.service.BackgroundVersionAt(index)

	// ETag 用版本号：客户端（以及中间的 CDN/网关）不需要每次重下 1MB。
	writer.Header().Set("ETag", `"`+version+`"`)
	writer.Header().Set("Cache-Control", "public, max-age=3600")
	writer.Header().Set("Content-Type", contentType)

	if match := request.Header.Get("If-None-Match"); match != "" && strings.Contains(match, `"`+version+`"`) {
		writer.WriteHeader(http.StatusNotModified)

		return
	}

	writer.Header().Set("Content-Length", strconv.Itoa(len(data)))

	if request.Method == http.MethodHead {
		writer.WriteHeader(http.StatusOK)

		return
	}

	if _, err := writer.Write(data); err != nil {
		slog.Debug("写背景图响应失败（客户端提前断开？）", "error", err)
	}
}

// handlePublicStats 公开连接统计（不需要登录）。
func (h *Handler) handlePublicStats(writer http.ResponseWriter, request *http.Request) {
	if request.Method != http.MethodGet {
		WriteMethodNotAllowed(writer, http.MethodGet)

		return
	}

	stats := h.service.PublicStats()
	WriteOK(writer, stats)
}

func (h *Handler) handleMeta(writer http.ResponseWriter, request *http.Request) {
	if request.Method != http.MethodGet {
		WriteMethodNotAllowed(writer, http.MethodGet)

		return
	}

	// 带上请求方的平台与版本号：
	//   · 版本号 —— 完整性哈希要按版本发（见 integrity.go）
	//   · 平台   —— 更新说明要按平台发（Windows 与安卓完全分开）
	// 两者都从同一个 UA 认出来，不会各认一套。
	userAgent := request.UserAgent()
	WriteOK(writer, h.service.MetaForClient(
		h.baseURL, parseClientVersion(userAgent), clientPlatformFromUA(userAgent)))
}

// handlePlans 返回套餐目录（`GET /api/v1/plans`，公开无鉴权）。
//
// 契约见 docs/套餐页-服务端套餐目录.md。两个容易写错的地方：
//
//  1. 空目录必须返回 `{"ok":true,"data":{"plans":[]}}`，**不是 404** ——
//     404 在客户端那边等于"服务端太老/接口不存在"，会显示
//     「暂时取不到套餐」，而"本站暂时没挂套餐"是正常业务状态。
//  2. 方法不对要 405（见 exportedRoutes），不是 404 —— 与其它端点一致。
func (h *Handler) handlePlans(writer http.ResponseWriter, request *http.Request) {
	if request.Method != http.MethodGet {
		WriteMethodNotAllowed(writer, http.MethodGet)

		return
	}

	view, err := h.service.StorefrontPlans()
	if err != nil {
		h.writeError(writer, err)

		return
	}

	WriteOK(writer, view)
}

// exportedRoutes 记录每个端点允许的方法，供兜底处理器判断 405 还是 404。
//
// ===========================================================================
// 为什么需要这张表：Go 的 ServeMux 内置 405，但会被兜底路由盖掉
// ===========================================================================
// Go 1.22 的 ServeMux 在"路径匹配上、方法不匹配"时本来会返回 405。
// 但那要求**没有别的模式匹配这个路径**。我们注册了 `/api/v1/` 兜底
// （为了未知路径也能返回 JSON 而不是 HTML），它匹配所有 /api/v1/* ——
// 于是 GET /api/v1/auth/logout 落到兜底，返回 404。
//
// 而 405 是**现有客户端的契约**：`ProtocolApi::failMethodNotAllowed()`
// 返回的就是 405，客户端的自测清单里有这一条。返回 404 会让客户端
// 把"方法用错了"当成"这个接口不存在"。
//
// 所以兜底处理器要自己查这张表：路径认识但方法不对 → 405 + Allow 头。
var exportedRoutes = map[string][]string{
	"/api/v1/meta":                 {http.MethodGet},
	"/api/v1/plans":                {http.MethodGet},
	"/api/v1/stats":                {http.MethodGet},
	"/api/v1/devices/register":     {http.MethodPost},
	"/api/v1/auth/register":        {http.MethodPost},
	"/api/v1/auth/login":           {http.MethodPost},
	"/api/v1/auth/code":            {http.MethodPost},
	"/api/v1/auth/login/code":      {http.MethodPost},
	"/api/v1/auth/logout":          {http.MethodPost},
	"/api/v1/account":              {http.MethodGet},
	"/api/v1/connection/heartbeat": {http.MethodPost},
	"/api/v1/config":               {http.MethodPost},
	"/api/v1/report":               {http.MethodPost},
}

// deviceStatusPath 匹配 `GET /api/v1/devices/{deviceId}` 的路径形态。
//
// 为什么不用 ServeMux 自己的 405：通配符路由（`GET /api/v1/devices/{deviceId}`）
// 在方法不匹配时**不会**触发 ServeMux 的内置 405，而是落到我们注册的
// `/api/v1/` 兜底上。而 exportedRoutes 是张按**字面路径**查的表，
// 带 deviceId 的路径查不到，于是 POST 得到 404 而不是 405。
var deviceStatusPath = regexp.MustCompile(`^/api/v1/devices/d_[a-f0-9]{32}$`)

func (h *Handler) handleNotFound(writer http.ResponseWriter, request *http.Request) {
	path := strings.TrimSuffix(request.URL.Path, "/")
	if allowed, known := exportedRoutes[path]; known {
		WriteMethodNotAllowed(writer, allowed...)

		return
	}

	if deviceStatusPath.MatchString(path) {
		WriteMethodNotAllowed(writer, http.MethodGet)

		return
	}

	WriteError(writer, Fail(CodeNotFound))
}

func (h *Handler) handleRegisterDevice(writer http.ResponseWriter, request *http.Request) {
	if request.Method != http.MethodPost {
		WriteMethodNotAllowed(writer, http.MethodPost)

		return
	}

	payload, ok := h.readJSON(writer, request)
	if !ok {
		return
	}

	result, err := h.service.RegisterDevice(request.Context(), DeviceRegistration{
		DeviceID:  stringValue(payload, "deviceId"),
		KeyID:     stringValue(payload, "keyId"),
		PublicKey: stringValue(payload, "publicKey"),
		Name:      stringValue(payload, "name"),
		Platform:  stringValue(payload, "platform"),

		// 版本号优先取注册体里的 appVersion（新客户端都带）；
		// 老客户端（Windows 1.3.31 及更早）不带这个字段，则从 User-Agent 兜底 ——
		// 客户端每个请求都带 `ClashClient/<版本>`，所以拿得到。
		// 少了这层兜底，那些用户即使连上来，「在线用户」页也只能显示「未知」。
		AppVersion: firstNonEmpty(stringValue(payload, "appVersion"), clientVersionFromUA(request.UserAgent())),
		IP:         h.clientIP(request),
	})
	if err != nil {
		h.writeError(writer, err)

		return
	}

	// 注册成功返回 201，与现有实现一致（客户端会检查这个状态码）。
	WriteOKStatus(writer, http.StatusCreated, result)
}

// handleDeviceStatus 回读设备状态（无鉴权）。
//
// 走的是 `GET /api/v1/devices/{deviceId}`。注意 ServeMux 的通配符
// `{deviceId}` 只匹配**单个路径段**，所以 `/api/v1/devices/register`
// 不会落进来（那条路由更具体，优先匹配）。
func (h *Handler) handleDeviceStatus(writer http.ResponseWriter, request *http.Request) {
	if request.Method != http.MethodGet {
		WriteMethodNotAllowed(writer, http.MethodGet)

		return
	}

	view, err := h.service.DeviceStatus(request.PathValue("deviceId"))
	if err != nil {
		h.writeError(writer, err)

		return
	}

	WriteOK(writer, view)
}

// handleRegisterAccount 处理客户端自助注册。
func (h *Handler) handleRegisterAccount(writer http.ResponseWriter, request *http.Request) {
	if request.Method != http.MethodPost {
		WriteMethodNotAllowed(writer, http.MethodPost)

		return
	}

	payload, ok := h.readJSON(writer, request)
	if !ok {
		return
	}

	result, err := h.service.RegisterAccountViaAPI(RegisterAccountRequest{
		Email:    stringValue(payload, "email"),
		Password: stringValue(payload, "password"),
		QQ:       stringValue(payload, "qq"),
		// 站长要求邮箱验证时这个字段必填。字段名用 `code`（与
		// /auth/login/code 一致），让客户端两边共用一套"验证码"的叫法。
		EmailCode: stringValue(payload, "code"),
		IP:        h.clientIP(request),
	})
	if err != nil {
		h.writeError(writer, err)

		return
	}

	// 201 与现有实现一致（客户端会检查这个状态码）。
	WriteOKStatus(writer, http.StatusCreated, result)
}

func (h *Handler) handleLogin(writer http.ResponseWriter, request *http.Request) {
	if request.Method != http.MethodPost {
		WriteMethodNotAllowed(writer, http.MethodPost)

		return
	}

	payload, ok := h.readJSON(writer, request)
	if !ok {
		return
	}

	account := stringValue(payload, "email")
	if account == "" {
		account = stringValue(payload, "account")
	}

	result, err := h.service.Login(request.Context(), LoginRequest{
		Account:  account,
		Password: stringValue(payload, "password"),
		DeviceID: stringValue(payload, "deviceId"),
		IP:       h.clientIP(request),
	})
	if err != nil {
		h.writeError(writer, err)

		return
	}

	WriteOK(writer, map[string]any{
		"token":     result.Token,
		"expiresAt": result.ExpiresAt,
		"account":   result.Account,
		"device":    result.Device,
		// serverTime 供客户端校准时钟：取配置时的 ts 参与防重放，
		// 客户端时钟偏太多会一直拿到一个看不懂的 timestamp_skew。
		"serverTime": time.Now().Unix(),
	})
}

// handleEmailCode 下发一个验证码（`POST /api/v1/auth/code`）。
//
// ===========================================================================
// 为什么 response 里**没有**任何"发没发出去"的字段
// ===========================================================================
// 接口一律返回 sent=true 与同一句话，包括"这个邮箱根本没注册"的情况。
// 这不是偷懒，而是这个接口的全部安全设计：它无需登录、无需密码，
// 如果它能区分"注册过"与"没注册过"，它就是一个批量查库工具。
// 详见 emailcode.go 顶部的第 1 条原则。
func (h *Handler) handleEmailCode(writer http.ResponseWriter, request *http.Request) {
	if request.Method != http.MethodPost {
		WriteMethodNotAllowed(writer, http.MethodPost)

		return
	}

	payload, ok := h.readJSON(writer, request)
	if !ok {
		return
	}

	err := h.service.RequestEmailCode(EmailCodeRequest{
		Email: stringValue(payload, "email"),
		// 客户端只会用验证码登录，所以用途**不开放给调用方指定**。
		// 让它可指定的话，客户端就能拿这里当"重置密码"的发码接口，
		// 而两条路径的限速与文案是不同的，等于开了一个绕过口。
		Purpose: purposeLogin,
		IP:      h.clientIP(request),
	})
	if err != nil {
		h.writeError(writer, err)

		return
	}

	WriteOK(writer, map[string]any{
		"sent":        true,
		"message":     EmailCodeSentMessage(),
		"resendAfter": h.service.EmailCodeResendSeconds(),
		"serverTime":  time.Now().Unix(),
	})
}

// handleLoginByCode 用邮箱验证码登录（`POST /api/v1/auth/login/code`）。
//
// 成功时的响应形状与密码登录**逐字段一致**：客户端两条路径共用同一个
// 解析器（否则客户端要维护两份"登录成功之后做什么"的代码）。
func (h *Handler) handleLoginByCode(writer http.ResponseWriter, request *http.Request) {
	if request.Method != http.MethodPost {
		WriteMethodNotAllowed(writer, http.MethodPost)

		return
	}

	payload, ok := h.readJSON(writer, request)
	if !ok {
		return
	}

	result, err := h.service.LoginByCode(request.Context(), CodeLoginRequest{
		Email:    stringValue(payload, "email"),
		Code:     stringValue(payload, "code"),
		DeviceID: stringValue(payload, "deviceId"),
		IP:       h.clientIP(request),
	})
	if err != nil {
		h.writeError(writer, err)

		return
	}

	WriteOK(writer, map[string]any{
		"token":      result.Token,
		"expiresAt":  result.ExpiresAt,
		"account":    result.Account,
		"device":     result.Device,
		"serverTime": time.Now().Unix(),
	})
}

func (h *Handler) handleLogout(writer http.ResponseWriter, request *http.Request) {
	if request.Method != http.MethodPost {
		WriteMethodNotAllowed(writer, http.MethodPost)

		return
	}

	session, err := h.authenticate(request)
	if err != nil {
		h.writeError(writer, err)

		return
	}

	if err := h.service.Logout(session); err != nil {
		h.writeError(writer, err)

		return
	}

	WriteOK(writer, map[string]any{
		"revoked":   true,
		"accountId": session.Account.AccountID,
	})
}

// handleHeartbeat 记录一次在线心跳（`POST /api/v1/connection/heartbeat`）。
//
// 请求体只有两个可选字段：`usedBytes`（客户端内核的代理流量累计值）。
// 除此之外心跳的内容就是"我来了"这一个事实 —— 账号、设备、时刻全部来自
// 令牌与服务端时钟。
//
// 为什么不让客户端上报"我这次在线了多少秒"：见 Service.RecordHeartbeat
// 的说明 —— 那样就依赖客户端时钟与它自己的算术，而两者都不可信。
//
// 为什么可以收 `usedBytes`：那个数字是**内核自己维护的累计计数器**
// （不是客户端算出来的差值），服务端拿两次上报相减，仍然只依赖服务端自己能
// 核对的数据。详见 store.RecordClientTraffic。
func (h *Handler) handleHeartbeat(writer http.ResponseWriter, request *http.Request) {
	if request.Method != http.MethodPost {
		WriteMethodNotAllowed(writer, http.MethodPost)

		return
	}

	session, err := h.authenticate(request)
	if err != nil {
		h.writeError(writer, err)

		return
	}

	// 请求体可以完全是空的（老客户端就是这样），所以解析失败**不报错** ——
	// 心跳本身仍然有价值（在线时长）。
	input := HeartbeatInput{}

	if request.Body != nil {
		var payload struct {
			UsedBytes     int64  `json:"usedBytes"`
			ClientVersion string `json:"clientVersion"`
		}

		if err := json.NewDecoder(io.LimitReader(request.Body, 4096)).Decode(&payload); err == nil {
			input.UsedBytes = payload.UsedBytes
			input.ClientVersion = strings.TrimSpace(payload.ClientVersion)
		}
	}

	result, err := h.service.RecordHeartbeatWith(session, h.clientIP(request), input)
	if err != nil {
		h.writeError(writer, err)

		return
	}

	WriteOK(writer, result)
}

func (h *Handler) handleAccount(writer http.ResponseWriter, request *http.Request) {
	if request.Method != http.MethodGet {
		WriteMethodNotAllowed(writer, http.MethodGet)

		return
	}

	session, err := h.authenticate(request)
	if err != nil {
		h.writeError(writer, err)

		return
	}

	view, err := h.service.Account(session)
	if err != nil {
		h.writeError(writer, err)

		return
	}

	// 邀请信息在这里补上，而不是塞进 service.Account ——
	// 拼邀请链接需要 baseURL，而那是 Handler 才知道的东西（service 不持有站点地址）。
	//
	// 副作用：打开账号接口就会**按需生成**邀请码（EnsureInviteCode 幂等）。
	// 这是有意的：客户端要在主界面大字显示用户的邀请码，等到用户主动找
	// "我的邀请码"页面才生成的话，那一栏就是空的。
	invite := h.service.InviteSummaryFor(session.Account.AccountID, h.baseURL)
	view.Invite = &InviteView{
		Enabled:       invite.Enabled,
		Code:          invite.Code,
		Link:          invite.Link,
		InvitedCount:  invite.InvitedCount,
		Notice:        invite.Notice,
		InviterReward: invite.InviterReward,
		InviteeReward: invite.InviteeReward,
	}

	WriteOK(writer, view)
}

func (h *Handler) handleConfig(writer http.ResponseWriter, request *http.Request) {
	if request.Method != http.MethodPost {
		WriteMethodNotAllowed(writer, http.MethodPost)

		return
	}

	session, err := h.authenticate(request)
	if err != nil {
		h.writeError(writer, err)

		return
	}

	payload, ok := h.readJSON(writer, request)
	if !ok {
		return
	}

	response, err := h.service.Config(request.Context(), session, ConfigRequest{
		DeviceID: stringValue(payload, "deviceId"),
		PlanID:   planIDValue(payload),
		Nonce:    stringValue(payload, "nonce"),
		TS:       intValue(payload, "ts"),
		Format:   stringValue(payload, "format"),
		Node:     stringValue(payload, "node"),
		Mode:     stringValue(payload, "mode"),
	})
	if err != nil {
		h.writeError(writer, err)

		return
	}

	WriteOK(writer, response)
}

// handleVerifyConnectPassword 核对"连接口令"（`POST /api/v1/connect-password/verify`）。
//
// 请求体：`{"password": "..."}`
// 未开启连接密码功能时**恒成功**（响应 data.ok=true），这样客户端可以无脑调。
func (h *Handler) handleVerifyConnectPassword(writer http.ResponseWriter, request *http.Request) {
	if request.Method != http.MethodPost {
		WriteMethodNotAllowed(writer, http.MethodPost)

		return
	}

	session, err := h.authenticate(request)
	if err != nil {
		h.writeError(writer, err)

		return
	}

	payload, ok := h.readJSON(writer, request)
	if !ok {
		return
	}

	if err := h.service.VerifyConnectPassword(session, stringValue(payload, "password"), time.Now()); err != nil {
		h.writeError(writer, err)

		return
	}

	WriteOK(writer, map[string]any{"ok": true})
}

func (h *Handler) handleReport(writer http.ResponseWriter, request *http.Request) {
	if request.Method != http.MethodPost {
		WriteMethodNotAllowed(writer, http.MethodPost)

		return
	}

	session, err := h.authenticate(request)
	if err != nil {
		h.writeError(writer, err)

		return
	}

	// 错误日志可能很长，用放宽后的上限。
	// 默认的 16 KB 会把正常日志截断 —— 而客户端把"上报失败"当成"下次再传"，
	// 于是同一份日志永远传不完，站长那边什么都看不到。
	payload, ok := h.readJSONLimit(writer, request, maxReportBody)
	if !ok {
		return
	}

	dropped, err := h.service.ReportError(session, ErrorReport{
		Platform:      stringValue(payload, "platform"),
		ClientVersion: stringValue(payload, "clientVersion"),
		Stage:         stringValue(payload, "stage"),
		Message:       stringValue(payload, "message"),
	}, h.clientIP(request))
	if err != nil {
		h.writeError(writer, err)

		return
	}

	// 202 + accepted，与现有实现一致。
	//
	// `dropped=true` 表示"超限了，这条没收，但你当作成功"——
	// 见 Service.ReportError 的说明：回 429 会让客户端永远重试同一份日志。
	response := map[string]any{"accepted": true, "serverTime": time.Now().Unix()}
	if dropped {
		response["dropped"] = true
	}

	WriteOKStatus(writer, http.StatusAccepted, response)
}

/* ------------------------------------------------------- 客户端日志上传 */

// handleClientLog 接收被授权账号上传的诊断日志。
//
// 与 /report 的关键差别：
//
//	· /report 是"错误上报"，任何登录用户都能传（限速 10 条/小时），
//	  服务端存的是**脱敏后的一条条记录**，用于统计与告警；
//	· 这里是"整份日志文件"，**只有被面板授权的账号**能传（见
//	  Service.SaveClientLog），存的是每台设备最新的一份，站长在账号页直接看。
func (h *Handler) handleClientLog(writer http.ResponseWriter, request *http.Request) {
	if request.Method != http.MethodPost {
		WriteMethodNotAllowed(writer, http.MethodPost)

		return
	}

	session, err := h.authenticate(request)
	if err != nil {
		h.writeError(writer, err)

		return
	}

	// 日志正文可能到 512KB，需要单独放宽上限（默认 16KB 会把它截断）。
	payload, ok := h.readJSONLimit(writer, request, maxClientLogBody)
	if !ok {
		return
	}

	size, err := h.service.SaveClientLog(session, ClientLogUpload{
		Platform:      stringValue(payload, "platform"),
		ClientVersion: stringValue(payload, "clientVersion"),
		Content:       stringValue(payload, "content"),
	})
	if err != nil {
		h.writeError(writer, err)

		return
	}

	WriteOK(writer, map[string]any{
		"saved":      true,
		"sizeBytes":  size,
		"serverTime": time.Now().Unix(),
	})
}

/* ------------------------------------------------------- 测速机（对外接口） */

// handleSpeedtestPlan 返回"现在该不该跑测速"。
//
// 时间由**服务端**算（站长要求）：测速机不需要自己理解班次，只看 Due，
// 也就不受那台电脑时区/时间不准的影响。
func (h *Handler) handleSpeedtestPlan(writer http.ResponseWriter, request *http.Request) {
	if !h.service.speedtestTokenMatches(bearerToken(request)) {
		WriteError(writer, Fail(CodeUnauthorized))

		return
	}

	WriteOK(writer, h.service.SpeedtestPlan(time.Now()))
}

// handleSpeedtestReport 收下一轮测速结果。
func (h *Handler) handleSpeedtestReport(writer http.ResponseWriter, request *http.Request) {
	if !h.service.speedtestTokenMatches(bearerToken(request)) {
		WriteError(writer, Fail(CodeUnauthorized))

		return
	}

	payload, ok := h.readJSONLimit(writer, request, maxReportBody)
	if !ok {
		return
	}

	report := SpeedtestReport{
		Slot:       stringValue(payload, "slot"),
		Agent:      stringValue(payload, "agent"),
		Note:       stringValue(payload, "note"),
		StartedAt:  intValue(payload, "startedAt"),
		FinishedAt: intValue(payload, "finishedAt"),
	}

	if raw, ok := payload["samples"].([]any); ok {
		for _, item := range raw {
			entry, ok := item.(map[string]any)
			if !ok {
				continue
			}

			report.Samples = append(report.Samples, SpeedtestSampleInput{
				Name:       stringValue(entry, "name"),
				Endpoint:   stringValue(entry, "endpoint"),
				AvgBps:     intValue(entry, "avgBps"),
				MaxBps:     intValue(entry, "maxBps"),
				Bytes:      intValue(entry, "bytes"),
				DurationMS: intValue(entry, "durationMs"),
				LatencyMS:  intValue(entry, "latencyMs"),
			})
		}
	}

	accepted, err := h.service.RecordSpeedtestReport(report, time.Now())
	if err != nil {
		h.writeError(writer, err)

		return
	}

	WriteOK(writer, map[string]any{"accepted": accepted, "serverTime": time.Now().Unix()})
}

// bearerToken 取 Authorization: Bearer <token>。
func bearerToken(request *http.Request) string {
	header := request.Header.Get("Authorization")

	const prefix = "Bearer "

	if len(header) > len(prefix) && strings.EqualFold(header[:len(prefix)], prefix) {
		return strings.TrimSpace(header[len(prefix):])
	}

	// 也给一个查询参数的形式：站长用 curl 手测时不用去拼请求头
	return strings.TrimSpace(request.URL.Query().Get("token"))
}

/* -------------------------------------------------------------------- 辅助 */

// maxRequestBody 是请求体大小上限。
//
// 16 KB 与现有实现一致。没有上限的 JSON 接口可以被一个 100 MB 的请求打挂 ——
// 而 json.Decoder 是流式的，不加 LimitReader 它会一直读。
const maxRequestBody = 16 * 1024

// maxReportBody 是错误上报专用的上限。
//
// 96 KB，与现有 PHP 实现的 `ProtocolApi::jsonInput(96 * 1024)` 一致。
// 上报的是一整份客户端日志，16 KB 装不下 —— 而截断的日志对排障没用，
// 客户端还会因为"上报失败"而永远重试。
const maxReportBody = 96 * 1024

// maxClientLogBody 是客户端日志上传专用的上限。
//
// 比 /report 宽得多：那一条是一条记录，这一条是**整份日志文件**
// （客户端自己的文件上限就是 512KB）。再加上 JSON 转义的开销
// （换行、引号都会变成两个字符），所以给到 1.5 倍余量。
const maxClientLogBody = 768 * 1024

// readJSON 读并解析请求体。失败时已经写好了响应，返回 false 表示调用方应直接返回。
func (h *Handler) readJSON(writer http.ResponseWriter, request *http.Request) (map[string]any, bool) {
	return h.readJSONLimit(writer, request, maxRequestBody)
}

// readJSONLimit 与 readJSON 相同，但用调用方给的上限。
func (h *Handler) readJSONLimit(
	writer http.ResponseWriter,
	request *http.Request,
	limit int64,
) (map[string]any, bool) {
	defer request.Body.Close()

	if request.ContentLength > limit {
		WriteError(writer, FailWith(CodeInvalidRequest, "请求内容过大。"))

		return nil, false
	}

	raw, err := io.ReadAll(io.LimitReader(request.Body, limit+1))
	if err != nil {
		WriteError(writer, FailWith(CodeInvalidRequest, "无法读取请求内容。"))

		return nil, false
	}
	if int64(len(raw)) > limit {
		WriteError(writer, FailWith(CodeInvalidRequest, "请求内容过大。"))

		return nil, false
	}

	if len(strings.TrimSpace(string(raw))) == 0 {
		WriteError(writer, FailWith(CodeInvalidRequest, "请求体必须是 JSON。"))

		return nil, false
	}

	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		WriteError(writer, FailWith(CodeInvalidRequest, "JSON 格式不正确。"))

		return nil, false
	}

	return payload, true
}

// authenticate 从 Authorization 头取令牌并校验。
func (h *Handler) authenticate(request *http.Request) (*Session, error) {
	header := strings.TrimSpace(request.Header.Get("Authorization"))

	token := ""
	if len(header) > 7 && strings.EqualFold(header[:7], "bearer ") {
		token = strings.TrimSpace(header[7:])
	}

	if token == "" {
		// 带上 WWW-Authenticate 是 HTTP 规范要求，也让客户端的错误提示更准确。
		// 具体值由调用方写响应头，这里只返回错误。
		return nil, Fail(CodeUnauthorized)
	}

	return h.service.Authenticate(token)
}

// writeError 把任意错误写成协议错误响应。
func (h *Handler) writeError(writer http.ResponseWriter, err error) {
	if apiError, ok := AsAPIError(err); ok {
		if apiError.Code == CodeUnauthorized {
			writer.Header().Set("WWW-Authenticate", `Bearer realm="Clash Client API"`)
		}
		WriteError(writer, apiError)

		return
	}

	// 非协议错误：包成 internal_error，真实原因进日志。
	// 直接把 err.Error() 返回给客户端会泄露内部路径与 SQL 语句。
	WriteError(writer, Wrap(CodeInternalError, err))
}

// clientIP 取客户端 IP。
//
// 只有在**明确配置**了受信任代理时才采信 X-Forwarded-For。
// 默认不采信：那个头客户端可以随便伪造，而它被用作限速的 key ——
// 采信它等于让攻击者每次换一个假 IP 来绕过登录失败限速。
func (h *Handler) clientIP(request *http.Request) string {
	if h.trustProxyHeaders {
		if forwarded := request.Header.Get("X-Forwarded-For"); forwarded != "" {
			// X-Forwarded-For 可能是 "client, proxy1, proxy2"，
			// 第一个是最初的客户端。取**最后**一个其实更安全（那是最近一跳，
			// 也就是我们的 nginx 加上的），但限速要针对真实用户，
			// 所以取第一个 —— 前提是 nginx 会覆盖而不是追加这个头。
			first := strings.TrimSpace(strings.Split(forwarded, ",")[0])
			if first != "" {
				return first
			}
		}
		if real := strings.TrimSpace(request.Header.Get("X-Real-IP")); real != "" {
			return real
		}
	}

	host, _, err := net.SplitHostPort(request.RemoteAddr)
	if err != nil {
		return request.RemoteAddr
	}

	return host
}

/* ------------------------------------------------------------ JSON 取值辅助 */

// firstNonEmpty 返回第一个非空（去掉首尾空白后）的字符串。
func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed
		}
	}

	return ""
}

// stringValue 取字符串字段，容忍数字与布尔。
//
// 容忍数字是必要的：现有客户端可能把 planId 传成数字而不是字符串，
// 而服务端按字符串比较。不转换的话老客户端会因为"缺少参数"被拒。
func stringValue(payload map[string]any, key string) string {
	switch typed := payload[key].(type) {
	case string:
		return typed
	case float64:
		// 用 'f' 而不是默认的 'g'：后者对 1000000 会输出 "1e+06"，
		// 而套餐 id 是数字字符串，变成科学计数法就匹配不上了。
		return strconv.FormatFloat(typed, 'f', -1, 64)
	case bool:
		return strconv.FormatBool(typed)
	case json.Number:
		return typed.String()
	default:
		return ""
	}
}

func intValue(payload map[string]any, key string) int64 {
	switch typed := payload[key].(type) {
	case float64:
		return int64(typed)
	case json.Number:
		value, _ := typed.Int64()

		return value
	case string:
		// 客户端可能把时间戳当字符串传
		value, _ := strconv.ParseInt(strings.TrimSpace(typed), 10, 64)

		return value
	default:
		return 0
	}
}

// planIDValue 取套餐 ID。
//
// 两种形态都要支持：`g_xxx`（站长分配的套餐）与纯数字字符串（历史订阅）。
// 现有客户端对后者可能传整数，所以统一转成字符串再比较。
func planIDValue(payload map[string]any) string {
	return strings.TrimSpace(stringValue(payload, "planId"))
}
