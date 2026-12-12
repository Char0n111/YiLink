package cncp

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/cupzz/cncp-server/internal/cncpcrypto"
	"github.com/cupzz/cncp-server/internal/store"
)

// ===========================================================================
// 邮箱验证码：下发、校验、验证码登录、找回密码
// ===========================================================================
//
// ===========================================================================
// 三条贯穿全文件的原则
// ===========================================================================
//
//  1. **不泄露"这个邮箱注册过没有"。**
//     对未注册的邮箱，下发接口返回的东西与注册过的**完全一样**（含响应时间）。
//     否则这个接口就成了一个"批量查库"工具 —— 而它无需登录、无需密码。
//     具体做法见 requestEmailCode 里的注释。
//
//  2. **限速按 IP 与邮箱各来一遍。**
//     只按邮箱：攻击者拿一万个邮箱轮着发，把发信额度打满（邮件配额是真的钱）。
//     只按 IP：一个代理池就能绕过。两条都要。
//
//  3. **验证码一次性、且有尝试上限。**
//     见 store.VerifyEmailCode 的注释：校验与消费是同一个原子操作，
//     所以并发也放不进同一个码两次。

const (
	purposeLogin = store.EmailCodeLogin
	purposeReset = store.EmailCodeReset
	// purposeRegister 是"注册时要验证邮箱"用的验证码。
	//
	// ⚠️ 它的**发信条件与另外两个相反**：只有邮箱**还没有账号**时才发。
	// 混用会有两个后果：登录码能拿去注册（等于绕过了"注册要验证邮箱"），
	// 以及给从未在本站注册过的邮箱发"你的登录验证码"（纯骚扰信）。
	purposeRegister = store.EmailCodeRegister
	// purposeExtQuery 是外部 API「查询指定账号」用的验证码。
	//
	// 它发给**目标账号**的邮箱：调用方拿它证明"我有权看这个账号的数据"。
	// 独立用途而不是复用 login —— 否则共用同一套重发冷却与每日上限，
	// 开发者查一次就把用户「验证码登录」的额度挤掉了。
	purposeExtQuery = store.EmailCodeExtQuery
)

// 导出给 web 层用的同义常量。
//
// 为什么不直接导出 purposeLogin：那两个字面量名在 cncp 内部读起来更顺
// （"purpose"是这里的核心概念），而 web 层需要的是"这个用途属于谁"。
// 两个名字指向同一个值，改一处就够了。
const (
	EmailCodePurposeLogin    = purposeLogin
	EmailCodePurposeReset    = purposeReset
	EmailCodePurposeRegister = purposeRegister
)

// emailCodeGenericSentMessage 是下发接口**永远**返回的那句话。
//
// 无论邮箱是否存在、是否刚刚发过、是否撞了每日上限 —— 都用它。
// 唯一的例外是"邮件功能没开"与"配置有错"，那两种情况对所有人一致，
// 不构成对某个邮箱的探测。
//
// ⚠️ 注册用途**不用**这句话：见 emailCodeAlreadyRegisteredMessage 的说明。
const emailCodeGenericSentMessage = "If this e-mail is registered, the code has been sent — check your inbox (and spam folder)."

// emailCodeRegisterSentMessage 是注册用途下发成功后的提示。
const emailCodeRegisterSentMessage = "验证码已发出，请查收（含垃圾箱），并在 10 分钟内完成注册。"

// emailCodeAlreadyRegisteredMessage 是注册时"这个邮箱已经有账号了"的提示。
//
// ===========================================================================
// 为什么注册用途**可以**明说"已注册"，而登录/找回密码不可以
// ===========================================================================
// 登录与找回密码必须含糊：那两个接口完全没有别的途径能证明邮箱是否存在，
// 一旦说破就成了批量查库工具（见 emailCodeGenericSentMessage）。
//
// 但**注册表单本身必然会暴露这件事** —— 用户提交时如果邮箱已被占用，
// 服务端必须告诉他"该邮箱已注册，请直接登录"，否则他永远不知道自己
// 为什么注册不上。既然提交时一定会说，那么在"获取验证码"这一步就说明白
// 只是把同一句话提前了几秒，**不构成新的信息泄露**，而用户少等一个
// 永远收不到的验证码。
const emailCodeAlreadyRegisteredMessage = "This e-mail is already registered. Please sign in, or reset your password via 'Forgot password'."

// EmailCodeRequest 是"给我发一个验证码"。
type EmailCodeRequest struct {
	Email string
	// Purpose 是 login 或 reset。
	Purpose string
	IP      string
}

// RequestEmailCode 下发一个验证码。
//
// 返回值刻意只有一个 error，而且**正常情况下永远是 nil**：
// 调用方拿不到"到底发没发"这个信息，也就无从泄露它。
// 唯一会返回错误的情况是邮件功能没开或配置不全（对所有人一致）。
func (s *Service) RequestEmailCode(request EmailCodeRequest) error {
	if !s.MailConfigured() {
		return FailWith(CodeForbidden,
			"E-mail verification codes are not enabled on this site (or the mail configuration is incomplete). Please sign in with your password or contact the site administrator.")
	}

	email, err := normalizeAccountID(request.Email)
	if err != nil || isDigits(email) {
		// 格式不对。这里**可以**直接报错：它与"某个邮箱是否存在"无关。
		return FailWith(CodeInvalidRequest, "Please enter a valid e-mail address.")
	}

	started := time.Now()
	now := started.Unix()

	// ---- 按 IP 限速 ----
	//
	// 这一条同样**不能**泄露信息，所以它不是"检查后返回错误"，
	// 而是"超了就直接当作成功返回"。继续往下走的行为完全一样。
	if s.emailCodeIPLimited(request.IP) {
		slog.Warn("code request over the per-IP limit; silently dropped", "ip", request.IP)
		padEmailCodeResponse(started, emailCodeResponseFloor)

		return nil
	}

	s.recordEmailCodeRequest(request.IP, now)

	account, err := s.store.FindAccountByEmail(email)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return Wrap(CodeInternalError, err)
	}

	// ===========================================================================
	// 注册用途：发信条件与另外两个**正好相反**
	// ===========================================================================
	// 登录/找回密码只给**已注册**的邮箱发码；注册只给**还没有账号**的邮箱发码
	//（注册的前提就是还没有账号）。
	//
	// 这里能明说"已注册"，而登录那边不能 —— 因为注册表单本身必然会说出这件事
	//（邮箱被占用时必须告诉用户"请直接登录"，否则他永远不知道自己为什么注册不上）。
	// 既然提交时一定会说，提前到这一步说只是让用户少等一个永远收不到的验证码。
	// 详见 emailCodeAlreadyRegisteredMessage 的说明。
	if request.Purpose == purposeRegister {
		if account != nil {
			// 照样要补时间：不补的话，"这个邮箱已注册"会以几百毫秒的
			// 响应出现，而"已发信"要 2 秒多 —— 响应快慢本身又成了一个信号。
			padEmailCodeResponse(started, emailCodeResponseFloor)

			return FailWith(CodeInvalidRequest, emailCodeAlreadyRegisteredMessage)
		}

		return s.sendRegisterCode(started, email, request, now)
	}

	// ===========================================================================
	// 未注册的邮箱：不发信，但**照样等一段时间和返回成功**
	// ===========================================================================
	// 只返回成功是不够的。真发信要走一次 SMTP 往返（163 实测 1–3 秒），
	// 而不发信是几毫秒 —— 攻击者量一下响应时间就能判断这个邮箱存不存在，
	// 于是"不泄露"这个目标在时间维度上就失守了。
	//
	// 所以不发信时故意把响应拖到与发信相当（见 padEmailCodeResponse）。
	// 代价是所有手滑打错邮箱的用户都要多等这一会儿 —— 这是有意的取舍。
	if account == nil {
		padEmailCodeResponse(started, emailCodeResponseFloor)

		return nil
	}

	// ---- 重发间隔与每日上限：超了就静默成功 ----
	//
	// 为什么静默：报"发送太频繁"等于确认了**刚刚有一条被记下发过**，
	// 而未注册的邮箱永远不会被记 —— 又是一条探测路径。
	if s.emailCodeResendTooSoon(email, request.Purpose, now) {
		padEmailCodeResponse(started, emailCodeResponseFloor)

		return nil
	}

	if s.emailCodeDailyLimitReached(email, request.Purpose, now) {
		slog.Warn("code over the daily cap; silently dropped", "account", account.AccountID, "purpose", request.Purpose)
		padEmailCodeResponse(started, emailCodeResponseFloor)

		return nil
	}

	return s.sendEmailCode(started, email, request, now)
}

// sendRegisterCode 是注册用途的发码路径。
//
// ===========================================================================
// 为什么单独一条而不是复用上面那条
// ===========================================================================
// 因为"要不要发"的判断正好相反（见调用点的说明），而且日志里没有 account
// （注册时账号还不存在，写 account 字段会误导排查）。发码本身复用
// sendEmailCode —— 存储、作废旧码、补时间这些细节两边必须完全一致。
func (s *Service) sendRegisterCode(
	started time.Time,
	email string,
	request EmailCodeRequest,
	now int64,
) error {
	if s.emailCodeResendTooSoon(email, request.Purpose, now) {
		padEmailCodeResponse(started, emailCodeResponseFloor)

		return nil
	}

	if s.emailCodeDailyLimitReached(email, request.Purpose, now) {
		slog.Warn("registration code over the daily cap; silently dropped", "email", email)
		padEmailCodeResponse(started, emailCodeResponseFloor)

		return nil
	}

	return s.sendEmailCode(started, email, request, now)
}

// sendEmailCode 真正生成并投递一个验证码。
//
// 三种用途共用：存储、作废旧码、补响应时间、错误处理都必须一模一样，
// 各写一份迟早会漂移（比如某一条忘了作废旧码）。
func (s *Service) sendEmailCode(
	started time.Time,
	email string,
	request EmailCodeRequest,
	now int64,
) error {
	code, err := GenerateEmailCode()
	if err != nil {
		return Wrap(CodeInternalError, err)
	}

	ttl := s.EmailCodeTTLSeconds()

	// 先把该邮箱该用途下**旧的**未使用验证码作废，再插入新的。
	//
	// 顺序不能反：反过来的话，插入之后立刻作废会把新码自己也作废掉
	//（除非再加一个 "id <> ?" 的条件，而那样更容易写错）。
	//
	// 为什么必须作废旧的：见 store.DiscardPendingEmailCodes 的说明 ——
	// 旧码会在新码被用掉之后"复活"，于是同一个码能用两次（线上实测到的）。
	if err := s.store.DiscardPendingEmailCodes(email, request.Purpose, now); err != nil {
		// 作废失败不该拦住发码：用户至少能拿到新码，
		// 最坏情况只是"旧码也还能用"，与不做这一步的旧行为相同。
		slog.Warn("failed to invalidate old codes; sending a new one anyway", "email", email, "error", err)
	}

	if _, err := s.store.InsertEmailCode(store.EmailCode{
		Email:     email,
		Purpose:   request.Purpose,
		CodeHash:  hashEmailCode(email, request.Purpose, code),
		CreatedAt: now,
		ExpiresAt: now + ttl,
		IP:        request.IP,
	}); err != nil {
		return Wrap(CodeInternalError, err)
	}

	minutes := int(ttl / 60)
	text, htmlBody := s.renderEmailCode(request.Purpose, code, minutes)

	if err := s.SendMail(email, s.emailCodeSubject(request.Purpose, code), text, htmlBody); err != nil {
		// 发不出去时**必须**告诉用户，否则他会一直等一封永远不会来的信。
		//
		// ⚠️ 这里确实留下一个很窄的信息差：SMTP 挂掉的时候，
		// "账号存在"会走到这句错误、"账号不存在"会返回成功。
		// 但这是**故障期间**才成立的条件，且此时站长已经在处理了；
		// 相比之下"让所有用户白等"是必然发生的坏事。
		slog.Error("failed to send the verification-code e-mail",
			"email", email, "purpose", request.Purpose, "error", err)

		return FailWith(CodeInternalError, "failed to send the verification-code e-mail，请稍后重试或联系站点管理员。")
	}

	slog.Info("verification code sent",
		"email", email,
		"purpose", request.Purpose,
		"ip", request.IP,
		"expiresInSeconds", ttl)

	// ⚠️ 发信成功的这条路径**也要补**，见 emailCodeResponseFloor 的说明：
	// 线上实测过"发信 0.5 秒 / 不发信 2.8 秒"——只补一边的话时间差反而更大。
	padEmailCodeResponse(started, emailCodeResponseFloor)

	return nil
}

// EmailCodeSentMessage 返回给界面的那句统一提示。
func EmailCodeSentMessage() string { return emailCodeGenericSentMessage }

// EmailCodeRegisterSentMessage 是注册用途下发成功后的提示。
//
// 与登录那颗的区别：注册没有"不泄露邮箱是否存在"的顾虑（注册表单本身
// 必然要暴露这件事），所以这里可以直说"验证码已发出"，并提示有效期。
func EmailCodeRegisterSentMessage() string { return emailCodeRegisterSentMessage }

// emailCodeResponseFloor 是发码接口的**最短**响应时间。
//
// ===========================================================================
// ⚠️ 两条路径都要补到它，只补一条等于没补
// ===========================================================================
// 这个下限的全部作用是掩盖"这次到底发没发信"。
//
// 第一版只给"没发信"的那条路径补了 2 秒，结果**线上实测**：
//
//	未注册的邮箱 → 2.8 秒（2 秒补 + 网络往返）
//	注册过的邮箱 → 0.5 秒（163 收得很快，没补）
//
// 时间差反而更明显了 —— 攻击者量一下就能判断邮箱是否注册，
// 而"不泄露账号是否存在"正是这个接口的核心设计。所以现在
// **发信成功的那条路径也要补**，两条都拉到同一个下限。
//
// 2 秒的来历：163 实测 0.4–3 秒收下，取 5 倍余量。代价是每次点
// 「获取验证码」都要等 2 秒多（用户能感知，但可接受）——
// 比它更重要的是"不用等待时长泄露用户信息"。
//
// 残留的边界：SMTP 偶尔超过 2 秒时那次请求会更久，仍然能被统计出来。
// 要彻底消除只能改成异步发信（排队 + 后台投递），但那样就没法把
// SMTP 的报错直接告诉用户了 —— 而那个报错正是「发送测试邮件」的价值所在。
//
// ⚠️ 它是 var 而不是 const：唯一的用途是让测试把它调小，
// 否则每个发码用例都要真等 2 秒（一个包下来多出半分钟）。
// 生产代码不要改它 —— 见 emailcode_floor_test.go。
var emailCodeResponseFloor = 2 * time.Second

// padEmailCodeResponse 把响应时间补到 atLeast。
//
// 已经花掉更久就不补 —— 补是为了**掩盖"没发信"**，
// 而不是为了保证每次都精确等 2 秒。
func padEmailCodeResponse(started time.Time, atLeast time.Duration) {
	elapsed := time.Since(started)
	if elapsed >= atLeast {
		return
	}

	time.Sleep(atLeast - elapsed)
}

// emailCodeIPLimited 检查 IP 维度的限速。
func (s *Service) emailCodeIPLimited(ip string) bool {
	since := time.Now().Add(-time.Hour).Unix()

	count, err := s.store.CountRateEvents("email_code_ip", ip, since)
	if err != nil {
		// 查不到就放行：限速表出问题不该让所有人都收不到验证码。
		slog.Warn("code-per-IP rate-limit lookup failed; allowing this request", "error", err)

		return false
	}

	return count >= EmailCodeHourlyIPLimit
}

func (s *Service) recordEmailCodeRequest(ip string, at int64) {
	if err := s.store.RecordRateEvent("email_code_ip", ip, at); err != nil {
		slog.Warn("failed to record a code-request rate event", "error", err)
	}
}

// emailCodeResendTooSoon 判断是否还在重发冷却里。
func (s *Service) emailCodeResendTooSoon(email, purpose string, now int64) bool {
	last, err := s.store.LatestEmailCodeAt(email, purpose)
	if err != nil {
		slog.Warn("failed to read the last code-send time; treating as allowed", "error", err)

		return false
	}

	if last == 0 {
		return false
	}

	return now-last < s.EmailCodeResendSeconds()
}

// emailCodeDailyLimitReached 判断是否超过每日发码上限。
func (s *Service) emailCodeDailyLimitReached(email, purpose string, now int64) bool {
	count, err := s.store.CountEmailCodesSince(email, purpose, now-86400)
	if err != nil {
		slog.Warn("daily code-count tracking failed; treating as allowed", "error", err)

		return false
	}

	return count >= s.emailCodeDailyLimit()
}

// GenerateEmailCode 生成一个 6 位数字验证码。
//
// 用 crypto/rand 而不是 math/rand：后者是可预测的（种子固定时序列固定），
// 而验证码是**凭据** —— 可预测的凭据等于没有凭据。
func GenerateEmailCode() (string, error) {
	limit := big.NewInt(1)
	for range emailCodeLength {
		limit.Mul(limit, big.NewInt(10))
	}

	value, err := rand.Int(rand.Reader, limit)
	if err != nil {
		return "", fmt.Errorf("生成验证码失败：%w", err)
	}

	return fmt.Sprintf("%0*d", emailCodeLength, value.Int64()), nil
}

// hashEmailCode 算验证码的哈希。
//
// 混入 email 与 purpose：否则同一个 6 位码在所有账号、所有用途下
// 是同一个哈希，一张 100 万条的彩虹表就能反过来查出任意一行对应的码。
//
// ⚠️ 这里**只用 sha256 而不加盐**是有意的：验证码本身的有效期只有几分钟、
// 尝试次数上限 5 次，攻击者拿不到"大量同盐样本"去做离线爆破的前提；
// 而加盐会让"同一行必须能被重新算出来校验"变得需要额外存盐。
// 真要更强的话应当上 HMAC + 服务端密钥，但那要引入密钥轮换 ——
// 对"活 10 分钟、只能试 5 次"的凭据来说不划算。
func hashEmailCode(email, purpose, code string) string {
	sum := sha256.Sum256([]byte("cncp-email-code|" + purpose + "|" + email + "|" + code))

	return hex.EncodeToString(sum[:])
}

// verifyEmailCode 校验并消费一个验证码。
//
// 失败时返回的文案**故意只有两种**：
//   - 没有可用的码（没发过 / 已用过 / 已过期）→ "请先获取验证码"
//   - 码不对、或试太多次 → "验证码不正确或已过期"
//
// 不区分"过期"与"错误"能少一条"这个邮箱是不是收过码"的探测路径，
// 而且对正常用户来说这两种情况的下一步动作是同一个：重新获取。
func (s *Service) verifyEmailCode(email, purpose, code string) error {
	code = strings.TrimSpace(code)
	if code == "" {
		return FailWith(CodeInvalidRequest, "Please enter the verification code.")
	}

	now := time.Now().Unix()

	record, err := s.store.LatestEmailCode(email, purpose)
	if errors.Is(err, store.ErrNotFound) {
		return FailWith(CodeUnauthorized, "The verification code is incorrect or expired. Please request a new one.")
	}
	if err != nil {
		return Wrap(CodeInternalError, err)
	}

	if record.Attempts >= emailCodeMaxAttempts {
		if err := s.store.DiscardEmailCode(record.ID, now); err != nil {
			slog.Warn("failed to invalidate verification codes", "error", err)
		}

		return FailWith(CodeRateLimited, "Too many incorrect verification codes. Please request a new one.")
	}

	// 过期的码直接作废，避免它一直挂在"最近一条"的位置上
	// 把后面新发的码挡住（LatestEmailCode 取的是最近一条未使用的）。
	if record.ExpiresAt < now {
		if err := s.store.DiscardEmailCode(record.ID, now); err != nil {
			slog.Warn("failed to invalidate expired codes", "error", err)
		}

		return FailWith(CodeUnauthorized, "The verification code is incorrect or expired. Please request a new one.")
	}

	matched, err := s.store.VerifyEmailCode(record.ID, hashEmailCode(email, purpose, code), now)
	if err != nil {
		return Wrap(CodeInternalError, err)
	}

	if !matched {
		return FailWith(CodeUnauthorized, "The verification code is incorrect or expired. Please request a new one.")
	}

	return nil
}

/* ---------------------------------------------------------- 验证码登录 */

// CodeLoginRequest 是客户端的"验证码登录"。
type CodeLoginRequest struct {
	Email    string
	Code     string
	DeviceID string
	IP       string
}

// LoginByCode 校验邮箱验证码并签发会话令牌。
//
// 除了"凭据是什么"之外，其余流程与密码登录**完全一致**：
// 设备绑定、设备上限、自动激活、账号状态门禁，全都走同一个 completeLogin。
//
// 为什么必须共用：这些规则里有几条是"站长会去后台改的运营策略"
// （一台设备一个账号、自动激活）。各写一份的结果是某天改了一条策略，
// 密码登录生效了、验证码登录没生效 —— 而两条都在线上跑着。
func (s *Service) LoginByCode(ctx context.Context, request CodeLoginRequest) (LoginResult, error) {
	if !s.MailConfigured() {
		return LoginResult{}, FailWith(CodeForbidden, "Code sign-in is not enabled on this site. Please use your password.")
	}

	email, err := normalizeAccountID(request.Email)
	if err != nil || isDigits(email) {
		return LoginResult{}, FailWith(CodeInvalidRequest, "Please enter a valid e-mail address.")
	}

	if !cncpcrypto.ValidDeviceID(request.DeviceID) {
		return LoginResult{}, FailWith(CodeInvalidRequest, "Invalid deviceId format.")
	}

	// 与密码登录共用限速 key，并且**共用同一个计数器**：
	// 攻击者不能"在验证码接口试 4 次、在密码接口试 4 次"。
	// 对验证码来说这一条更关键 —— 它是 6 位纯数字。
	rateKey := request.IP + "|" + email
	if err := s.checkLoginRate(rateKey); err != nil {
		return LoginResult{}, err
	}

	if err := s.verifyEmailCode(email, purposeLogin, request.Code); err != nil {
		s.recordLoginFailure(rateKey)

		return LoginResult{}, err
	}

	account, err := s.store.FindAccountByEmail(email)
	if errors.Is(err, store.ErrNotFound) {
		// 正常走不到：验证码只发给已存在的账号。除非账号在拿到码之后被删了。
		s.recordLoginFailure(rateKey)

		return LoginResult{}, FailWith(CodeUnauthorized, "This account does not exist. Please register.")
	}
	if err != nil {
		return LoginResult{}, Wrap(CodeInternalError, err)
	}

	_ = s.store.ClearRateEvents("login", rateKey)

	slog.Info("code sign-in succeeded", "account", account.AccountID, "deviceId", request.DeviceID, "ip", request.IP)

	return s.completeLogin(ctx, account, request.DeviceID, request.IP, "验证码")
}

/* ---------------------------------------------------------- 注册验证码 */

// registrationEmailCodeRequested 读「注册需要邮箱验证码」这个开关。
//
// ===========================================================================
// 默认**关闭**，而且是刻意选的
// ===========================================================================
// 打开它意味着"没有可用的邮件服务就注册不了"。如果默认打开，那任何
// 还没配 SMTP 的部署（包括开源版第一次跑起来的人）都会发现**注册入口
// 直接不能用**，而错误信息指向的是站长根本没听说过的邮件设置。
//
// 所以默认关闭 = 保持原行为（注册不需要验证码），要邮箱验证得显式打开。
// 打开之后如果邮件挂了，就会明确拒绝注册而不是悄悄放行（见下面那条注释）。
//
// ⚠️ 这个默认值在**两处**被读到（这里和 RegisterAccount 的错误分支），
// 所以收成一个方法 —— 两处各写一遍迟早会一个 true 一个 false，
// 表现是"判断要验证码、但报错时又说不要求"，非常难查。
func (s *Service) registrationEmailCodeRequested() bool {
	return s.settingBool("registration_require_email_code", false)
}

// RegistrationRequiresEmailCode 表示"注册必须先用邮箱验证码验证邮箱"。
//
// 导出是因为它有三个调用方（注册逻辑、网页注册页、以及页面上"要不要显示
// 验证码那一行"），三处必须用同一个判断 —— 各判各的迟早出现
// "页面不显示输入框、服务端却要求填"这种谁也过不去的注册流程。
//
// ===========================================================================
// 三个条件同时成立才算"要验证码"
// ===========================================================================
//  1. 站长在后台把「注册需要邮箱验证码」打开了
//  2. 邮件功能真的可用（MailConfigured）
//  3. 注册本身是开着的
//
// 第 2 条最关键，而且**不能**降级处理：如果开关是开的、但 SMTP 挂了，
// 我们**拒绝注册**并给一句明确的话，而不是"那就先不验证了吧"。
//
// 为什么不悄悄放行：那等于在邮件故障期间静默关掉了站长要求的这道验证，
// 而且**没有任何人会发现** —— 放进来一批没验证过邮箱的账号，
// 事后完全查不出来是谁。相比之下"注册暂时不可用"是响亮的、
// 站长点一次「发送测试邮件」就能定位，恢复了就自动好。
//
// 这个取舍与 mailer 里"服务器不支持 STARTTLS 时必须报错而不是退回明文"
// 是同一条原则：**安全相关的降级必须显式发生，不能默默发生**。
func (s *Service) RegistrationRequiresEmailCode() bool {
	if !s.registrationAllowed() {
		return false
	}

	if !s.registrationEmailCodeRequested() {
		return false
	}

	return s.MailConfigured()
}

// verifyRegisterCode 校验注册验证码。
//
// 与登录/找回密码共用同一个校验实现（一次性、尝试上限、过期作废都一致）。
func (s *Service) verifyRegisterCode(email, code, ip string) error {
	// 与登录共用 IP+邮箱 的失败计数：否则这里就成了"不限次数试注册验证码"的入口。
	rateKey := ip + "|" + email
	if err := s.checkLoginRate(rateKey); err != nil {
		return err
	}

	if err := s.verifyEmailCode(email, purposeRegister, code); err != nil {
		s.recordLoginFailure(rateKey)

		return err
	}

	// 验证通过就清掉失败计数：用户刚刚证明了他是这个邮箱的主人。
	_ = s.store.ClearRateEvents("login", rateKey)

	return nil
}

/* ---------------------------------------------------------- 找回密码 */

// AuthenticateWebLoginByCode 校验网页端的「邮箱 + 验证码」登录，返回账号标识。
//
// ===========================================================================
// 为什么不复用 LoginByCode
// ===========================================================================
// 客户端登录必须带 deviceId（要绑定设备、占设备名额），而**浏览器不是设备** ——
// 让网页登录占一个设备名额是明显的错（用户在公司电脑上开一次网页，
// 就少了一台能连节点的设备）。
//
// 所以这里只对齐"凭据校验 + 账号状态门禁 + 登录时间"这三件事，
// 与 AuthenticateWebLogin（密码版）逐条一致；设备相关的一概不碰。
// 校验顺序也保持一致：**先限速，再验码，最后才看账号状态** ——
// 顺序反了会让"账号是否被禁用"变成一个不需要凭据就能探测的信息。
func (s *Service) AuthenticateWebLoginByCode(email, code, ip string) (string, error) {
	if !s.MailConfigured() {
		return "", FailWith(CodeForbidden, "本站没有开启验证码登录，请用密码登录。")
	}

	accountID, err := normalizeAccountID(email)
	if err != nil || isDigits(accountID) {
		return "", FailWith(CodeUnauthorized, "Incorrect account or verification code.")
	}

	rateKey := ip + "|" + accountID
	if err := s.checkLoginRate(rateKey); err != nil {
		return "", err
	}

	if err := s.verifyEmailCode(accountID, purposeLogin, code); err != nil {
		s.recordLoginFailure(rateKey)

		return "", err
	}

	record, err := s.store.FindAccountByEmail(accountID)
	if errors.Is(err, store.ErrNotFound) {
		return "", FailWith(CodeUnauthorized, "Incorrect account or verification code.")
	}
	if err != nil {
		return "", Wrap(CodeInternalError, err)
	}

	_ = s.store.ClearRateEvents("login", rateKey)

	switch record.Status {
	case "pending":
		return "", FailWith(CodeAccountPending, "账号正在等待审核，请稍后再试。")
	case "disabled":
		return "", Fail(CodeAccountDisabled)
	}

	if err := s.store.UpdateAccountLastLogin(record.AccountID, time.Now().Unix()); err != nil {
		slog.Warn("failed to update last-login time", "account", record.AccountID, "error", err)
	}

	return record.AccountID, nil
}

// ResetPasswordRequest 是网页/客户端的"用验证码重设密码"。
type ResetPasswordRequest struct {
	Email       string
	Code        string
	NewPassword string
	IP          string
}

// ResetPasswordByCode 校验验证码并改掉密码。
//
// ===========================================================================
// 改完密码会**注销该账号的全部客户端会话**
// ===========================================================================
// 改密码的常见动机之一就是"账号可能被别人用着"。只改密码不清会话的话，
// 对方手里的令牌继续有效 —— 改密码这件事对他完全没有影响，
// 而用户会以为"我已经把他踢掉了"。
//
// 代价是用户自己的设备也要重新登录一次。这个代价必须由界面**明确告知**，
// 所以返回文案里写清楚了（见下面 slog 与 web 层的提示）。
func (s *Service) ResetPasswordByCode(request ResetPasswordRequest) error {
	if !s.MailConfigured() {
		return FailWith(CodeForbidden,
			"本站没有开启邮箱验证码（或邮件配置不完整），无法自助找回密码，请联系站点管理员。")
	}

	email, err := normalizeAccountID(request.Email)
	if err != nil || isDigits(email) {
		return FailWith(CodeInvalidRequest, "Please enter a valid e-mail address.")
	}

	if len(request.NewPassword) < 8 {
		return FailWith(CodeInvalidRequest, "The password must be at least 8 characters.")
	}
	if len(request.NewPassword) > 200 {
		return FailWith(CodeInvalidRequest, "The password is too long.")
	}

	// 与登录共用 IP+邮箱 的失败计数：否则这里就成了"不限次数试验证码"的入口。
	rateKey := request.IP + "|" + email
	if err := s.checkLoginRate(rateKey); err != nil {
		return err
	}

	if err := s.verifyEmailCode(email, purposeReset, request.Code); err != nil {
		s.recordLoginFailure(rateKey)

		return err
	}

	account, err := s.store.FindAccountByEmail(email)
	if errors.Is(err, store.ErrNotFound) {
		return FailWith(CodeNotFound, "The account does not exist.")
	}
	if err != nil {
		return Wrap(CodeInternalError, err)
	}

	hash, err := bcrypt.GenerateFromPassword([]byte(request.NewPassword), bcrypt.DefaultCost)
	if err != nil {
		return Wrap(CodeInternalError, err)
	}

	if err := s.store.UpdateAccountPassword(account.AccountID, string(hash)); err != nil {
		return Wrap(CodeInternalError, err)
	}

	// 顺手清掉登录失败计数：用户刚刚证明了自己是邮箱的主人，
	// 不该因为之前输错几次密码而继续被限速。
	_ = s.store.ClearRateEvents("login", rateKey)

	revoked, err := s.store.RevokeSessionsForAccount(account.AccountID)
	if err != nil {
		// 密码已经改成功了。踢会话失败只记日志、不返回错误 ——
		// 报错会让用户以为"密码没改成"，然后再试一次（而码已经用掉了）。
		slog.Warn("failed to revoke client sessions after password reset", "account", account.AccountID, "error", err)
	}

	slog.Info("user reset their password via e-mail code",
		"account", account.AccountID, "ip", request.IP, "revokedSessions", revoked)

	return nil
}

// RevokedSessionCountText 是给界面看的一句说明。
func RevokedSessionCountText() string {
	return "出于安全考虑，该账号在所有客户端上的登录已失效，需要重新登录一次。"
}
