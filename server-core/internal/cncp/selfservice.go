package cncp

import (
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/cupzz/cncp-server/internal/store"
)

// ===========================================================================
// 用户自助页需要的业务方法
// ===========================================================================
// 这些方法与 `/api/v1/*` 的那些**共用同一套校验与限速**，不另起一套。
//
// 为什么强调这一点：网页端与客户端是同一个账号的两个入口。如果两边各写一套
// 「密码校验 + 限速 + 账号状态检查」，迟早会漂移 —— 比如客户端那边加了
// 「账号被禁用时拒绝登录」，网页端忘了加，于是被禁用的用户仍然能登录网页
// 看到自己的套餐（甚至可能顺着页面拿到些什么）。共用一套就不存在这个问题，
// 而且限速计数器也是同一个：攻击者不能"网页端试 4 次 + 客户端接口试 4 次"。

// RegisterAccountRequest 是网页端注册请求。
type RegisterAccountRequest struct {
	Email    string
	Password string
	QQ       string
	IP       string
	// InviteCode 是别人给用户的邀请码，可空。
	InviteCode string
	// EmailCode 是邮箱验证码。站长打开「注册需要邮箱验证码」时必填。
	//
	// 放在**同一个请求**里而不是"注册前先单独校验一次"：
	// 那样会多出一个"验证通过但还没注册"的中间态，而验证码是一次性的 ——
	// 用户中途关掉页面，那个码就白费了，还得重新要一个。
	EmailCode string
}

// RegisterAccount 创建一个新账号。
//
// 注册后账号**立即可用**（status=active），不需要站长审核 ——
// 这是产品决定：审核会把"用户想用"变成"用户要等"，而节点分发本身
// 没有需要人工把关的东西。站长仍然可以事后禁用。
//
// 但"账号可用"不代表"有节点"：套餐仍然必须由站长分配。
// 这个区分很重要 —— 用户注册完登录客户端会看到"暂无套餐，请联系站长"，
// 而不是一个空白界面。
func (s *Service) RegisterAccount(request RegisterAccountRequest) (string, error) {
	accountID, err := normalizeAccountID(request.Email)
	if err != nil {
		return "", err
	}

	// 注册只接受邮箱形态。历史数字账号是兼容用的，不该成为新的注册入口 ——
	// 数字 ID 无法用来找回密码、也无法联系用户。
	if isDigits(accountID) {
		return "", FailWith(CodeInvalidRequest, "Please register with an e-mail address.")
	}

	if len(request.Password) < 8 {
		return "", FailWith(CodeInvalidRequest, "The password must be at least 8 characters.")
	}
	if len(request.Password) > 200 {
		return "", FailWith(CodeInvalidRequest, "The password is too long.")
	}

	qq := strings.TrimSpace(request.QQ)
	if len(qq) < 5 || len(qq) > 12 || !isDigits(qq) {
		return "", FailWith(CodeInvalidRequest, "Please enter a 5–12 digit QQ number — it is used to reach you and uniquely identifies your account.")
	}

	// 邮箱唯一性检查。
	//
	// ⚠️ 这里返回的文案**故意与"注册成功"无法区分**吗？不，这里可以区分 ——
	// 注册接口本来就必然暴露"这个邮箱是否已注册"（否则用户无法完成注册）。
	// 能防的是**批量探测**：靠 IP 限速（在 web 层）而不是靠模糊文案。
	if existing, err := s.store.FindAccountByEmail(accountID); err == nil && existing != nil {
		return "", FailWith(CodeInvalidRequest, "This e-mail is already registered. Please sign in or reset your password.")
	} else if err != nil && !errors.Is(err, store.ErrNotFound) {
		return "", Wrap(CodeInternalError, err)
	}

	// QQ 唯一性。这条不变式以前只写在应用代码里，现在由 UNIQUE 索引兜底，
	// 但这里仍要显式检查 —— 否则用户看到的是数据库约束错误，
	// 而那句话对用户毫无意义。
	taken, err := s.store.CountAccountsByQQ(qq, "")
	if err != nil {
		return "", Wrap(CodeInternalError, err)
	}
	if taken > 0 {
		return "", FailWith(CodeInvalidRequest, "This QQ number is already bound to another account.")
	}

	// ===========================================================================
	// 邀请码：**先校验，再建账号**
	// ===========================================================================
	// 顺序很重要。如果先建账号再兑换，用户填错码时账号已经存在了 ——
	// 我们再报"邀请码不存在"，他重新注册只会撞"该邮箱已注册"，
	// 和"注册送套餐失败"是同一个自己把自己卡住的死循环。
	//
	// 校验通过之后，兑换本身失败就只记日志（账号已经建好，不该回滚）。
	//
	// ⚠️ 这一步还必须排在**邮箱验证码之前**（见下面的说明）：
	// 邀请码填错是一个"不需要消耗任何东西就能发现"的错误，而验证码是一次性的。
	// 先验码再验邀请码的话，用户邀请码打错一个字 → 验证码被用掉 →
	// 他得重新要一个码，而新码 60 秒内还发不出来。
	inviteCode := store.NormalizeInviteCode(request.InviteCode)
	if inviteCode != "" {
		if !s.invitesEnabled() {
			return "", FailWith(CodeInvalidRequest, "Invite codes are not enabled on this site.")
		}

		if _, err := s.store.InviteCodeOwner(inviteCode); err != nil {
			if errors.Is(err, store.ErrInviteCodeNotFound) {
				return "", FailWith(CodeInvalidRequest, "This invite code does not exist. Please double-check it (it is case-sensitive, but case does not affect usage).")
			}

			return "", Wrap(CodeInternalError, err)
		}
	}

	// ===========================================================================
	// 邮箱验证码（站长可要求）——**放在最后**，因为它是唯一"一次性"的一步
	// ===========================================================================
	// 上面每一步失败都不消耗任何东西，用户改一下就能重试；
	// 只有验证码这一步一旦通过就被消费掉了。所以前面所有"免费"的检查
	// 都要排在它前面，否则用户会因为一个与验证码无关的小错（邀请码打错、
	// QQ 被占用）白白损失一个验证码，还得等 60 秒冷却才能再要一个。
	if s.RegistrationRequiresEmailCode() {
		if strings.TrimSpace(request.EmailCode) == "" {
			return "", FailWith(CodeInvalidRequest, "Please request and enter an e-mail verification code first.")
		}

		if err := s.verifyRegisterCode(accountID, request.EmailCode, request.IP); err != nil {
			return "", err
		}
	} else if s.MailSwitchOn() && s.registrationEmailCodeRequested() {
		// 站长**打开了邮件总开关**、也要求注册验证邮箱，但配置不全。
		//
		// 这才是"你要求了、但没配好"的情况，必须**明确拒绝**而不是放行 ——
		// 理由见 RegistrationRequiresEmailCode 的说明：悄悄放进来一批
		// 没验证邮箱的账号，事后完全查不出是谁。
		//
		// ⚠️ 判据是 `MailSwitchOn()`（只看总开关）而**不是** `MailConfigured()`：
		// 后者在"总开关关着"时也是 false，会把"主动下架邮件功能"误判成
		// "配置写错了"，于是注册被连带拒掉 —— 那个坑实测踩过。
		slog.Error("registration requires e-mail verification but mail config is incomplete; registration rejected")

		return "", FailWith(CodeForbidden,
			"本站要求邮箱验证后才能注册，但邮件服务当前不可用。"+
				"请稍后再试，或联系站点管理员。")
	}

	hash, err := bcrypt.GenerateFromPassword([]byte(request.Password), bcrypt.DefaultCost)
	if err != nil {
		return "", Wrap(CodeInternalError, err)
	}

	now := time.Now().Unix()

	if err := s.store.UpsertAccount(store.Account{
		AccountID:    accountID,
		Email:        accountID,
		QQ:           qq,
		PasswordHash: string(hash),
		Status:       "active",
		RegisteredIP: request.IP,
		CreatedAt:    now,
		UpdatedAt:    now,
	}); err != nil {
		return "", Wrap(CodeInternalError, err)
	}

	slog.Info("account created", "account", accountID, "ip", request.IP, "invited", inviteCode != "")

	s.grantFreePlan(accountID)

	// 邀请奖励同理：账号已经建好，兑换失败只记日志。
	if inviteCode != "" {
		s.redeemInvite(inviteCode, accountID)
	}

	return accountID, nil
}

// grantFreePlan 给新注册的账号发一份"免费套餐"。
//
// ===========================================================================
// 为什么要做成可配置，而且默认关闭
// ===========================================================================
// 两种运营方式都合法：
//
//	· 体验制：注册就送几天/几 GB，用户先试再买（提高转化）；
//	· 纯付费：注册只拿到账号，想用得先买（避免被白嫖带宽）。
//
// 哪种更好取决于站长的成本结构，所以做成设置项，默认**不发**（空值）。
//
// 配的模板名如果不存在（站长改名或删了模板），这里只警告不报错：
// 送套餐是"附加福利"，配置错了不该连注册都做不了。
func (s *Service) grantFreePlan(accountID string) {
	name := strings.TrimSpace(s.setting("free_plan", ""))
	if name == "" {
		return
	}

	plan, err := s.store.PlanByName(name)
	if err != nil {
		slog.Warn("signup-plan: plan template not found; plan not granted",
			"plan", name, "account", accountID,
			"hint", "在「站点设置 → 注册送套餐」里改成现有的模板名，或留空关闭")

		return
	}

	// 用模板自带的时长/流量/设备上限，不做覆盖 —— 这样站长想调试用条件
	// 只要改模板，不用回来改这个设置。上游也会自动选第一个可用的。
	grant, err := s.store.GrantPlanFromTemplate(accountID, *plan, store.GrantOptions{})
	if err != nil {
		slog.Error("signup-plan: write failed; plan not granted",
			"plan", name, "account", accountID, "error", err)

		return
	}

	slog.Info("granted the free plan to a newly registered account",
		"account", accountID, "plan", plan.Name, "grant", grant.GrantID, "expiresAt", grant.ExpiresAt)
}

// FreePlan 返回当前配置的"注册送套餐"模板，没配或模板不存在时返回 nil。
//
// 给注册页用：有免费套餐时页面上要写一句"注册即送 XXX"，
// 否则用户看不出注册能拿到什么。
func (s *Service) FreePlan() *store.Plan {
	name := strings.TrimSpace(s.setting("free_plan", ""))
	if name == "" {
		return nil
	}

	plan, err := s.store.PlanByName(name)
	if err != nil {
		return nil
	}

	return plan
}

// RegisterAccountResult 是注册接口的响应。
//
// 字段名是**既有客户端的契约**（Windows WPF 的 `RegisterResult`、
// 早期 Node 客户端的注册流程都读这些名字），不能改。
type RegisterAccountResult struct {
	AccountID  string `json:"accountId"`
	Email      string `json:"email"`
	QQ         string `json:"qq"`
	Status     string `json:"status"`
	Plans      []any  `json:"plans"`
	Message    string `json:"message"`
	ServerTime int64  `json:"serverTime"`
}

// RegisterAccountViaAPI 是客户端自助注册入口（`POST /api/v1/auth/register`）。
//
// 与网页注册**共用** `RegisterAccount` 的校验和同一个限速计数器
// （rate_events 里 key='register'，按 IP）。两边各写一套的话，
// 攻击者可以"网页端试 4 次 + 客户端接口试 4 次"绕过限制。
//
// 注册出来的账号**可用但没有套餐**：能登录、能看到"暂无套餐"，
// 取配置时以 `no_plan` 被拒。节点资源仍然完全掌握在站长手里 ——
// 所以这个匿名接口本身不构成资源泄露。
func (s *Service) RegisterAccountViaAPI(request RegisterAccountRequest) (RegisterAccountResult, error) {
	if !s.registrationAllowed() {
		return RegisterAccountResult{}, Fail(CodeRegistrationDisabled)
	}

	// 限速检查与计数分开：格式错误不该消耗配额，
	// 否则用户打错一次邮箱就被限流一小时。
	if s.registrationRateLimited(request.IP) {
		return RegisterAccountResult{}, FailWith(CodeRateLimited, "Too many registrations. Please try again later.")
	}

	accountID, err := s.RegisterAccount(request)
	if err != nil {
		return RegisterAccountResult{}, err
	}

	s.recordRegistration(request.IP)

	// 重新读一次：返回**实际**状态而不是我们期望的状态。
	// 激活策略以后若改成需要审核，这里不用跟着改。
	status := "active"
	if record, err := s.store.FindAccount(accountID); err == nil {
		status = record.Status
	}

	return RegisterAccountResult{
		AccountID: accountID,
		Email:     accountID,
		QQ:        strings.TrimSpace(request.QQ),
		Status:    status,
		Plans:     []any{},
		Message: "注册成功，账号已可直接登录。" +
			"购买套餐后即可连接节点。",
		ServerTime: time.Now().Unix(),
	}, nil
}

// registrationRateLimited 检查注册限速（每小时最多 registrationHourlyLimit 次成功注册）。
func (s *Service) registrationRateLimited(ip string) bool {
	since := time.Now().Add(-time.Hour).Unix()

	count, err := s.store.CountRateEvents("register", ip, since)
	if err != nil {
		// 限速查询失败时**放行**：拒绝会让限速表出问题变成"所有人都注册不了"，
		// 比暂时不限速严重得多。
		slog.Warn("registration rate-limit lookup failed; allowing this request", "error", err)

		return false
	}

	return count >= registrationHourlyLimit
}

func (s *Service) recordRegistration(ip string) {
	if err := s.store.RecordRateEvent("register", ip, time.Now().Unix()); err != nil {
		slog.Warn("failed to record a registration rate event", "error", err)
	}
}

// registrationHourlyLimit 与 PHP 面板的 `REGISTER_LIMIT` 一致。
const registrationHourlyLimit = 5

// AuthenticateWebLogin 校验网页端登录，返回账号标识。
//
// 与客户端 Login 共用同一套限速 key（`IP|账号`）与同样的错误文案。
func (s *Service) AuthenticateWebLogin(account, password, ip string) (string, error) {
	accountID, err := normalizeAccountID(account)
	if err != nil {
		// 网页端不暴露具体格式问题，统一成"账号或密码不正确"——
		// 与客户端一致：区分它们等于给了账号枚举的入口。
		return "", FailWith(CodeUnauthorized, "Incorrect account or password.")
	}

	if strings.TrimSpace(password) == "" || len(password) > 200 {
		return "", FailWith(CodeUnauthorized, "Incorrect account or password.")
	}

	rateKey := ip + "|" + accountID
	if err := s.checkLoginRate(rateKey); err != nil {
		return "", err
	}

	record, err := s.store.FindAccountByEmail(accountID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return "", Wrap(CodeInternalError, err)
	}

	// 账号不存在与密码错误返回**完全相同**的响应
	if record == nil {
		s.recordLoginFailure(rateKey)

		return "", FailWith(CodeUnauthorized, "Incorrect account or password.")
	}

	if err := bcrypt.CompareHashAndPassword([]byte(record.PasswordHash), []byte(password)); err != nil {
		s.recordLoginFailure(rateKey)

		return "", FailWith(CodeUnauthorized, "Incorrect account or password.")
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

// WebAccountView 是自助页上的账号概览。
//
// 与客户端的 AccountView 分开：那个是给客户端界面渲染的（字段名是协议的一部分，
// 不能动），而这个是给 HTML 模板用的，可以带上更适合网页的信息。
type WebAccountView struct {
	AccountID string
	Email     string
	QQ        string
	Status    string
	CreatedAt int64

	DeviceLimit int
	Devices     int

	Plans []WebPlanView
}

// WebPlanView 是自助页上的一条套餐。
//
// ⚠️ 这里的 TrafficLimitBytes / DeviceLimit / ExpiresAt 都是**已经加过
// 邀请奖励**的实际值（见 store.ApplyRewards）。Bonus* 三个字段是同一批
// 奖励的明细，只用于界面上分开显示"其中含邀请奖励多少" ——
// 判定可用性、算剩余流量用的都是上面那组实际值。
type WebPlanView struct {
	GrantID           string
	Title             string
	PlanName          string
	ServiceStatus     string
	ExpiresAt         int64
	RemainingDays     int
	TrafficLimitBytes int64
	UsedBytes         int64
	RemainingBytes    int64
	UsedPercent       float64
	DeviceLimit       int
	CanConnect        bool
	DenyReason        string

	// Bonus* 是邀请奖励的明细（0 表示没有）。界面单独显示，不参与计算。
	BonusTrafficBytes int64
	BonusDeviceCount  int
	BonusDays         int
}

// AccountForSession 构造自助页需要的账号概览。
func (s *Service) AccountForSession(accountID string) (WebAccountView, error) {
	record, err := s.store.FindAccount(accountID)
	if err != nil {
		return WebAccountView{}, err
	}

	storedPlans, err := s.store.AccountPlans(accountID)
	if err != nil {
		return WebAccountView{}, err
	}

	// 邀请奖励：**一次查询，之后所有判定都用这批已加总的值**。
	// 逐个套餐去查会把这里变成 N+1，而且更容易出现"某一处忘了加"。
	totals, err := s.store.RewardTotals(accountID)
	if err != nil {
		return WebAccountView{}, err
	}
	plans := store.ApplyRewardsAll(storedPlans, totals)

	devices, err := s.store.ActiveDeviceCount(accountID)
	if err != nil {
		return WebAccountView{}, err
	}

	now := time.Now().Unix()

	view := WebAccountView{
		AccountID:   record.AccountID,
		Email:       record.Email,
		QQ:          record.QQ,
		Status:      record.Status,
		CreatedAt:   record.CreatedAt,
		DeviceLimit: maxDeviceLimit(plans),
		Devices:     devices,
	}

	for _, plan := range plans {
		item := WebPlanView{
			GrantID:           plan.GrantID,
			Title:             plan.Title,
			PlanName:          plan.PlanName,
			ServiceStatus:     plan.ServiceStatus,
			ExpiresAt:         plan.ExpiresAt,
			TrafficLimitBytes: plan.TrafficLimitBytes,
			UsedBytes:         plan.LastUsedBytes,
			DeviceLimit:       plan.DeviceLimit,

			BonusTrafficBytes: totals.TrafficBytes,
			BonusDeviceCount:  totals.DeviceCount,
			BonusDays:         totals.Days,
		}

		if plan.ExpiresAt > 0 {
			item.RemainingDays = daysUntil(plan.ExpiresAt, now)
		}

		if plan.TrafficLimitBytes > 0 {
			item.RemainingBytes = plan.TrafficLimitBytes - plan.LastUsedBytes
			if item.RemainingBytes < 0 {
				item.RemainingBytes = 0
			}
			item.UsedPercent = float64(plan.LastUsedBytes) / float64(plan.TrafficLimitBytes) * 100
		} else {
			item.RemainingBytes = -1
		}

		// 网页上没有"当前设备"的概念（浏览器不是客户端设备），
		// 所以按"套餐本身是否可用"判断，设备状态不参与 ——
		// 用一个假的设备对象去问 denyReason 会得出误导结论。
		item.DenyReason = planOnlyDenyReason(plan, now)
		item.CanConnect = item.DenyReason == ""

		view.Plans = append(view.Plans, item)
	}

	return view, nil
}

// planDenyCode 只按套餐自身状态判断可用性（不看设备），返回**原因码**。
//
// 返回码而不是中文：同一份判断有两个消费者 —— 网页要一句人话
//（planOnlyDenyReason），外部 API 要一个协议错误码（denyToError）。
// 让两边各自 switch 一遍套餐字段，迟早会有一边漏掉新加的状态。
func planDenyCode(plan store.AccountPlan, now int64) string {
	switch plan.ServiceStatus {
	case "maintenance":
		return "maintenance"
	case "stopped":
		return "stopped"
	case "disabled":
		return "disabled"
	}

	if plan.ExpiresAt > 0 && plan.ExpiresAt < now {
		return "expired"
	}

	if plan.TrafficLimitBytes > 0 && plan.LastUsedBytes >= plan.TrafficLimitBytes {
		return "quota_exceeded"
	}

	return ""
}

// planOnlyDenyReason 只按套餐自身状态判断可用性（不看设备）。
//
// 自助页必须这样判断：用户可能在**没有登录任何客户端设备**的情况下
// 打开网页，此时"设备未激活"对他毫无意义，显示出来只会让人困惑。
func planOnlyDenyReason(plan store.AccountPlan, now int64) string {
	switch planDenyCode(plan, now) {
	case "maintenance":
		return "维护中"
	case "stopped":
		return "已停止服务"
	case "disabled":
		return "已停用"
	case "expired":
		return "已到期"
	case "quota_exceeded":
		return "流量已用完"
	default:
		return ""
	}
}

// DeviceLimitFor 返回账号的设备上限（0 表示不限）。
//
// **含邀请奖励**：奖励的"设备数"必须真的能多连一台，
// 否则界面上写着"含邀请奖励 2 台"而实际连第三台就被拒 —— 那比不给奖励更糟。
func (s *Service) DeviceLimitFor(accountID string) (int, error) {
	plans, err := s.store.AccountPlans(accountID)
	if err != nil {
		return 0, err
	}

	totals, err := s.store.RewardTotals(accountID)
	if err != nil {
		return 0, err
	}

	return maxDeviceLimit(store.ApplyRewardsAll(plans, totals)), nil
}

// RenameDevice 重命名一台属于该账号的设备。
//
// **必须校验归属**：不校验的话，任何登录用户都能改别人的设备名 ——
// 而设备名会显示在管理后台里，站长据此判断"这是谁的设备"。
func (s *Service) RenameDevice(accountID, deviceID, name string) error {
	device, err := s.store.FindDevice(deviceID)
	if errors.Is(err, store.ErrNotFound) {
		return FailWith(CodeNotFound, "The device does not exist.")
	}
	if err != nil {
		return Wrap(CodeInternalError, err)
	}

	if device.AccountID != accountID {
		// 刻意返回"设备不存在"而不是"无权操作"：
		// 后者等于确认了"这个 deviceId 是存在的、只是不属于你"，
		// 而 deviceId 是不该被探测的信息。
		return FailWith(CodeNotFound, "The device does not exist.")
	}

	cleaned := sanitizeDisplayName(name)
	if cleaned == "" {
		return FailWith(CodeInvalidRequest, "The device name cannot be empty.")
	}

	device.Name = cleaned
	if err := s.store.UpsertDevice(*device); err != nil {
		return Wrap(CodeInternalError, err)
	}

	slog.Info("device renamed", "account", accountID, "deviceId", deviceID, "name", cleaned)

	return nil
}

// RemoveDeviceForAccount 移除一台属于该账号的设备。
//
// 移除后**必须同时注销它的会话**：只删设备记录的话，那台设备手里的令牌
// 还在，而取配置时会因为"设备不存在"被拒 —— 用户看到的是
// "刚才还能用，突然连不上了"，而原因在网页上的操作。
func (s *Service) RemoveDeviceForAccount(accountID, deviceID string) error {
	device, err := s.store.FindDevice(deviceID)
	if errors.Is(err, store.ErrNotFound) {
		return FailWith(CodeNotFound, "The device does not exist.")
	}
	if err != nil {
		return Wrap(CodeInternalError, err)
	}

	if device.AccountID != accountID {
		return FailWith(CodeNotFound, "The device does not exist.")
	}

	if err := s.store.RevokeSessionsForDevice(deviceID); err != nil {
		return Wrap(CodeInternalError, fmt.Errorf("注销设备会话失败：%w", err))
	}

	if err := s.store.RemoveDevice(deviceID); err != nil {
		return Wrap(CodeInternalError, err)
	}

	slog.Info("device removed", "account", accountID, "deviceId", deviceID)

	return nil
}
