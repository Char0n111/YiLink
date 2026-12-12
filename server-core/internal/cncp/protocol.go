// Package cncp 实现 cncp/v1 客户端协议的服务端（见 docs/PROTOCOL-v1.md 第 3 节）。
//
// ===========================================================================
// 这个包是**契约**，不是实现细节
// ===========================================================================
// 客户端（Windows 的 .NET、安卓的 Kotlin）已经装在用户机器上，改不动。
// 所以这里的每一个字段名、每一个错误码、每一个 HTTP 状态码都是既成事实：
//
//   - 字段名改了 → 客户端读到 null，界面显示空白
//   - 错误码改了 → 客户端落到 else 分支，提示"未知错误"
//   - 状态码改了 → 客户端把"设备待激活"当成"服务器故障"
//
// 因此错误码表是从 `ProtocolApi.php` **逐行抄**过来的，包括中文文案。
// 抄而不是"重新设计得更合理"，是因为文案会直接显示给用户，
// 而用户看到的措辞变化会被当成"服务端变了"。
package cncp

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
)

// Protocol 是协议标识，出现在 meta.protocol 与 HKDF 的 info 里。
const Protocol = "cncp/v1"

// AlgName 是内容加密的算法标识（响应里的 alg 字段）。
const AlgName = "x25519-hkdf-sha256-aes256gcm"

// ErrorCode 是协议错误码。
type ErrorCode string

// 错误码表。与 `ProtocolApi::ERRORS` 一一对应，**包括中文文案**。
//
// 命名与文案都要照抄：客户端可能按文案做过匹配（虽然不该），
// 而用户看到的措辞变化会被当成"服务端出问题了"。
const (
	CodeInvalidRequest     ErrorCode = "invalid_request"
	CodeUnauthorized       ErrorCode = "unauthorized"
	CodeForbidden          ErrorCode = "forbidden"
	CodeDeviceNotActive    ErrorCode = "device_not_active"
	CodeDeviceLimitReached ErrorCode = "device_limit_reached"
	// CodeQueueFull 表示站点当前在线人数已满，这台设备要排队（见 queue.go）。
	//
	// 单独一个错误码（而不是复用 device_limit_reached）：两者的用户动作完全不同 ——
	// 前者是"等一会儿再来"，后者是"去删一台不用的设备"。混在一起用户会去删设备，
	// 删完发现还是进不去。
	CodeQueueFull       ErrorCode = "queue_full"
	CodeAccountPending  ErrorCode = "account_pending"
	CodeAccountDisabled ErrorCode = "account_disabled"
	// CodeAccountBanned 是"被风控临时封禁"——与 account_disabled 分开。
	//
	// 为什么不让两者共用一个错误码：被封禁的用户需要知道**为什么**被封、
	// 以及**什么时候**能好（原因文案由服务端下发）。只说一句"账号已被停用"，
	// 用户唯一能做的就是来问客服，而客服手里也只有同一个信息。
	CodeAccountBanned        ErrorCode = "account_banned"
	CodeAccountExpired       ErrorCode = "account_expired"
	CodeQuotaExceeded        ErrorCode = "quota_exceeded"
	CodeNoPlan               ErrorCode = "no_plan"
	CodeQQRequired           ErrorCode = "qq_required"
	CodeNotFound             ErrorCode = "not_found"
	CodeRateLimited          ErrorCode = "rate_limited"
	CodeRegistrationDisabled ErrorCode = "registration_disabled"
	CodeUpstreamError        ErrorCode = "upstream_error"
	CodeInternalError        ErrorCode = "internal_error"
	CodeMethodNotAllowed     ErrorCode = "method_not_allowed"

	// CodeConnectPasswordInvalid 是"连接密码不对"。
	//
	// 与 CodeUnauthorized 分开：客户端要能在**不重登**的情况下把用户留在
	// 密码弹窗上重试。用 unauthorized 的话客户端会把它当成"登录失效"
	// 把用户踢回登录页 —— 而这里的问题只是口令敲错了一个字。
	CodeConnectPasswordInvalid ErrorCode = "connect_password_invalid"

	// CodeAPIQuotaExceeded 是"这个 API Key 的配额用完了"（见 apikey.go）。
	//
	// 与 CodeRateLimited 分开：限速是"你太快了，慢一点还能用"，
	// 配额是"这一档已经用光了" —— 用户要做的事完全不同（一个等几秒，
	// 一个去续费/等下一个周期）。混在一起用户会一直重试，而重试永远不会成功。
	//
	// 429 而不是 403：这是**用量**问题，不是权限问题；
	// 而且 429 会让调用方的通用重试逻辑把它当成"可重试"，符合"下个周期会恢复"。
	CodeAPIQuotaExceeded ErrorCode = "api_quota_exceeded"

	// CodeAPIPlanRequired 是"账号名下没有任何一档允许 API 使用的套餐"。
	//
	// 与 CodeForbidden 分开：说"没有权限"对开发者毫无信息量，他会去猜是
	// Key 失效、地址写错还是服务器故障。明确告诉他"是套餐不支持"，他才知道
	// 下一步该做什么（换一档套餐 / 去开通）。
	//
	// 典型场景是注册赠送的免费套餐：注册即得，默认**不**带 API 资格。
	CodeAPIPlanRequired ErrorCode = "api_plan_required"

	// CodeAPIDisabled 是"站长把开发者 API 整体关掉了"（设置项 ext_api_enabled）。
	//
	// 与 CodeAPIPlanRequired 分开：那个说的是"你的套餐不行，换一档还能用"，
	// 这个说的是"本站现在压根不提供" —— 开发者该做的事完全不同
	// （一个去开通，一个只能等站点开放或另找路子）。
	// 也与 CodeUnauthorized 分开：Key 本身没问题，不该让人以为要重新申请一把。
	CodeAPIDisabled ErrorCode = "api_disabled"
)

// errorDefinition 是一个错误码的 HTTP 状态与默认文案。
type errorDefinition struct {
	Status  int
	Message string
}

// errorTable 对应 PHP 的 `ProtocolApi::ERRORS`。
//
// 顺序与内容都保持一致，便于与 PHP 版本逐行对照。
//
// ⚠️ 文案里**不要出现"站长"**。这些句子是给最终用户看的，
// "请联系站长开通" 对用户毫无意义 —— 他既不知道谁是站长，也不知道去哪找。
// 该说清楚的只有一件事：下一步该做什么（买套餐 / 移除设备 / 稍后重试）。
var errorTable = map[ErrorCode]errorDefinition{
	CodeInvalidRequest:     {http.StatusBadRequest, "Invalid request parameters."},
	CodeUnauthorized:       {http.StatusUnauthorized, "The session is invalid or has expired."},
	CodeForbidden:          {http.StatusForbidden, "You are not allowed to perform this operation."},
	CodeDeviceNotActive:    {http.StatusForbidden, "This device is not activated yet. Please sign in again."},
	CodeDeviceLimitReached: {http.StatusForbidden, "The device limit has been reached. Remove unused devices and try again."},
	CodeQueueFull:          {http.StatusServiceUnavailable, "The site is at its online-capacity limit. Please try again later."},
	CodeAccountPending:     {http.StatusForbidden, "The account is awaiting approval. Sign in again once it is approved."},
	CodeAccountDisabled:    {http.StatusForbidden, "This account has been disabled."},
	CodeAccountBanned: {http.StatusForbidden,
		"This account is temporarily banned. Try again later or contact support."},
	CodeAccountExpired:       {http.StatusForbidden, "The plan has expired. Renew to continue."},
	CodeQuotaExceeded:        {http.StatusForbidden, "The traffic quota is exhausted. Renew to continue."},
	CodeNoPlan:               {http.StatusForbidden, "No plan is available yet. Purchase a plan first."},
	CodeQQRequired:           {http.StatusForbidden, "Please bind a QQ number in your profile first."},
	CodeNotFound:             {http.StatusNotFound, "The resource does not exist."},
	CodeRateLimited:          {http.StatusTooManyRequests, "Too many attempts. Please try again later."},
	CodeRegistrationDisabled: {http.StatusForbidden, "Registration is currently closed on this site."},
	CodeUpstreamError:        {http.StatusBadGateway, "The upstream subscription source is temporarily unavailable."},
	CodeInternalError:        {http.StatusInternalServerError, "Internal server error."},
	// 连接密码错误用 403（不是 401）：401 会让客户端误判成"登录失效"。
	CodeConnectPasswordInvalid: {http.StatusForbidden, "Incorrect connect password. Please try again."},
	// 文案里不出现「管理员」这类称呼：用户既不知道谁是、也不知道去哪找。
	// 该给的只有下一步动作（见 wording_test.go 钉住的那条规矩）。
	CodeAPIQuotaExceeded: {http.StatusTooManyRequests,
		"The API quota is exhausted. It resets next cycle, or raise the quota and retry."},
	// 文案指向"买一档支持 API 的套餐"——那是用户唯一能自己执行的动作。
	CodeAPIPlanRequired: {http.StatusForbidden,
		"The current plan does not include API access. Purchase or enable an API-capable plan and retry."},
	// 站点级关闭：告诉调用方"不是你的问题"，别去反复换 Key。
	CodeAPIDisabled: {http.StatusForbidden,
		"The developer API is disabled on this site."},
}

// StatusOf 返回错误码对应的 HTTP 状态。未知码按 internal_error 处理 ——
// 与 PHP 的 `?? self::ERRORS['internal_error']` 一致。
func StatusOf(code ErrorCode) int {
	if definition, ok := errorTable[code]; ok {
		return definition.Status
	}

	return http.StatusInternalServerError
}

// MessageOf 返回错误码的默认文案。
func MessageOf(code ErrorCode) string {
	if definition, ok := errorTable[code]; ok {
		return definition.Message
	}

	return errorTable[CodeInternalError].Message
}

// APIError 是一个可以直接写进响应的协议错误。
type APIError struct {
	Code    ErrorCode
	Message string
	// Extra 是附加字段，会平铺进 error 对象。
	// 现有实现用它承载 denyReason 之类的附加信息。
	Extra map[string]any
	// Cause 是内部原因，**不会**返回给客户端，只进日志。
	Cause error
}

func (e *APIError) Error() string {
	if e.Cause != nil {
		return string(e.Code) + ": " + e.Message + ": " + e.Cause.Error()
	}

	return string(e.Code) + ": " + e.Message
}

func (e *APIError) Unwrap() error { return e.Cause }

// Fail 构造一个使用默认文案的协议错误。
func Fail(code ErrorCode) *APIError {
	return &APIError{Code: code, Message: MessageOf(code)}
}

// FailWith 构造一个自定义文案的协议错误。
//
// 文案会**原样显示给用户**，所以要写成人能看懂的中文，不要带内部术语。
func FailWith(code ErrorCode, message string) *APIError {
	return &APIError{Code: code, Message: message}
}

// Wrap 把一个内部错误包成协议错误，保留原因用于日志。
//
// 这是"客户端看到 internal_error、日志里看到真实原因"的实现方式。
// 直接把 err.Error() 返回给客户端会把内部路径、SQL 语句、上游地址泄露出去。
func Wrap(code ErrorCode, cause error) *APIError {
	return &APIError{Code: code, Message: MessageOf(code), Cause: cause}
}

// AsAPIError 判断一个错误是不是协议错误（用于在 handler 里决定状态码）。
func AsAPIError(err error) (*APIError, bool) {
	var apiError *APIError
	if errors.As(err, &apiError) {
		return apiError, true
	}

	return nil, false
}

/* ---------------------------------------------------------------- 响应封装 */

// envelope 是统一响应包：成功 `{ok:true,data:...}`，失败 `{ok:false,error:...}`。
type envelope struct {
	OK    bool           `json:"ok"`
	Data  any            `json:"data,omitempty"`
	Error *errorEnvelope `json:"error,omitempty"`
}

type errorEnvelope struct {
	Code    ErrorCode      `json:"code"`
	Message string         `json:"message"`
	Extra   map[string]any `json:"-"`
}

// MarshalJSON 让 Extra 的字段平铺进 error 对象，而不是嵌一层。
//
// 现有实现是 `['code'=>..,'message'=>..] + $extra`，PHP 的数组加号运算符
// 就是平铺合并。所以 Go 这边也要平铺 —— 多一层嵌套客户端会读不到。
func (e errorEnvelope) MarshalJSON() ([]byte, error) {
	fields := map[string]any{
		"code":    e.Code,
		"message": e.Message,
	}
	for key, value := range e.Extra {
		// code / message 不允许被 Extra 覆盖：那是协议字段。
		if key == "code" || key == "message" {
			continue
		}
		fields[key] = value
	}

	return json.Marshal(fields)
}

// writeJSON 写一个 JSON 响应。
//
// 三个响应头与 PHP 的 `ProtocolApi::sendHeaders()` 一致：
//   - Cache-Control: no-store —— 配置与令牌绝不能被任何中间层缓存
//   - X-Content-Type-Options: nosniff —— 防止浏览器把 JSON 当 HTML 解析
//   - Referrer-Policy: no-referrer —— 面板地址不该出现在第三方日志里
func writeJSON(writer http.ResponseWriter, status int, payload any) {
	writer.Header().Set("Content-Type", "application/json; charset=utf-8")
	writer.Header().Set("Cache-Control", "no-store")
	writer.Header().Set("X-Content-Type-Options", "nosniff")
	writer.Header().Set("Referrer-Policy", "no-referrer")
	writer.WriteHeader(status)

	// 用 Encoder 而不是 Marshal+Write：中文不转义（客户端按 UTF-8 解析），
	// 斜杠也不转义（URL 里带 \/ 会让客户端解析出的地址多一个反斜杠）。
	encoder := json.NewEncoder(writer)
	encoder.SetEscapeHTML(false)

	if err := encoder.Encode(payload); err != nil {
		// 走到这里说明响应已经开始写了，无法再改状态码。
		// 只能记日志 —— 这正是"序列化要在写之前完成"的原因。
		slog.Error("failed to write JSON response", "error", err)
	}
}

// WriteOK 写成功响应。
func WriteOK(writer http.ResponseWriter, data any) {
	writeJSON(writer, http.StatusOK, envelope{OK: true, Data: data})
}

// WriteOKStatus 写指定状态码的成功响应（注册接口用 201）。
func WriteOKStatus(writer http.ResponseWriter, status int, data any) {
	writeJSON(writer, status, envelope{OK: true, Data: data})
}

// WriteError 写失败响应。
func WriteError(writer http.ResponseWriter, apiError *APIError) {
	// 内部错误要把真实原因记下来，否则线上只有一个"服务器内部错误"，
	// 没有任何可排查的线索。
	if apiError.Code == CodeInternalError && apiError.Cause != nil {
		slog.Error("internal error in the protocol API",
			"code", apiError.Code,
			"cause", apiError.Cause,
		)
	}

	writeJSON(writer, StatusOf(apiError.Code), envelope{
		OK: false,
		Error: &errorEnvelope{
			Code:    apiError.Code,
			Message: apiError.Message,
			Extra:   apiError.Extra,
		},
	})
}

// WriteMethodNotAllowed 写 405，并带上 Allow 头。
func WriteMethodNotAllowed(writer http.ResponseWriter, allowed ...string) {
	if len(allowed) > 0 {
		writer.Header().Set("Allow", joinWith(allowed, ", "))
	}

	writeJSON(writer, http.StatusMethodNotAllowed, envelope{
		OK: false,
		Error: &errorEnvelope{
			Code:    CodeMethodNotAllowed,
			Message: "Request method not allowed.",
		},
	})
}

func joinWith(values []string, separator string) string {
	result := ""
	for index, value := range values {
		if index > 0 {
			result += separator
		}
		result += value
	}

	return result
}
