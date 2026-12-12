package cncp

import (
	"errors"
	"log/slog"
	"strconv"
	"strings"

	"github.com/cupzz/cncp-server/internal/markdown"
	"github.com/cupzz/cncp-server/internal/store"
)

// ===========================================================================
// 邀请码
// ===========================================================================
// 运营参数全部走 settings，站长在后台改，客户端与网页面板都只读不写。
//
// 奖励分成**被邀请者**与**邀请人**两套，因为这两侧的动机不一样：
// 拉新的人在意"我能得到什么"，新人本人在意"我注册就能多拿什么"。
// 只配一侧会让另一侧完全没有动力，而哪一侧更重要是站长的判断。

// InviteRewardOptions 是一侧（被邀请者或邀请人）的奖励配置。
type InviteRewardOptions struct {
	TrafficBytes    int64
	DeviceCount     int
	DurationDays    int
	DiscountPercent int
}

// Empty 表示这一侧什么都没配。
func (o InviteRewardOptions) Empty() bool {
	return o.TrafficBytes <= 0 && o.DeviceCount <= 0 && o.DurationDays <= 0 && o.DiscountPercent <= 0
}

// InviteOptions 是整套邀请码配置。
type InviteOptions struct {
	Enabled bool
	// Invitee 是给新注册的人的奖励，Inviter 是给发码人的奖励。
	Invitee InviteRewardOptions
	Inviter InviteRewardOptions
	// Notice 是站长写的那段"醒目提示"（Markdown 原文），显示在用户面板上。
	Notice string
}

// invitesEnabled 是否开放邀请码。
//
// 默认**开启**：功能上线就该能用，站长把奖励配成 0 就等价于关闭。
// 真想在注册页上完全不出现邀请码输入框，把这一项设成 0。
func (s *Service) invitesEnabled() bool {
	return s.settingBool("invite_enabled", true)
}

// singleAccountPerDevice 是否禁止"一台设备登录多个账号"。
//
// ===========================================================================
// 为什么默认**关闭**
// ===========================================================================
// 打开它之后，凡是"同一份客户端装在设备上、先后登录过两个账号"的用户
// 都会被直接拒绝登录。这个改动一旦默认生效，可能把已经在用的用户
// 当场挡在门外 —— 而他们什么都没做错。
//
// 所以默认保持原有行为（设备跟着最后一次登录走），由站长在后台
// 明确打开。宁可晚一步生效，也不要在升级那一刻批量踢人。
func (s *Service) singleAccountPerDevice() bool {
	return s.settingBool("device_single_account", false)
}

// InviteOptions 返回当前生效的邀请配置。
func (s *Service) InviteOptions() InviteOptions {
	toBytes := func(key string) int64 {
		value, err := strconv.ParseFloat(strings.TrimSpace(s.setting(key, "0")), 64)
		if err != nil || value <= 0 {
			return 0
		}

		return int64(value * 1024 * 1024 * 1024)
	}
	toInt := func(key string) int {
		value, err := strconv.Atoi(strings.TrimSpace(s.setting(key, "0")))
		if err != nil || value < 0 {
			return 0
		}

		return value
	}

	return InviteOptions{
		Enabled: s.invitesEnabled(),
		Invitee: InviteRewardOptions{
			TrafficBytes:    toBytes("invite_reward_invitee_traffic_gb"),
			DeviceCount:     toInt("invite_reward_invitee_devices"),
			DurationDays:    toInt("invite_reward_invitee_days"),
			DiscountPercent: clampDiscount(toInt("invite_reward_invitee_discount")),
		},
		Inviter: InviteRewardOptions{
			TrafficBytes:    toBytes("invite_reward_inviter_traffic_gb"),
			DeviceCount:     toInt("invite_reward_inviter_devices"),
			DurationDays:    toInt("invite_reward_inviter_days"),
			DiscountPercent: clampDiscount(toInt("invite_reward_inviter_discount")),
		},
		Notice: strings.TrimSpace(s.setting("invite_notice", DefaultInviteNotice)),
	}
}

// clampDiscount 把折扣限制在 0–95。
//
// 95 是上限而不是 99：留一点余量，免得"100% off"变成 0 元套餐
// 而这种值一旦写进库里会一路传到分配表单上。
// 100 及以上直接当 0（没配），因为那多半是站长把"打几折"填成了"减多少"。
func clampDiscount(percent int) int {
	if percent <= 0 || percent >= 100 {
		return 0
	}
	if percent > 95 {
		return 95
	}

	return percent
}

// redeemInvite 建立邀请关系并发放两侧奖励。
//
// **只记日志、不返回错误**：调用它的地方是注册流程的末尾，
// 那时账号已经建好了。返回错误会让注册"看起来失败"，而邮箱已被占用 ——
// 用户重新注册只会撞"该邮箱已注册"。
func (s *Service) redeemInvite(code, inviteeAccountID string) {
	options := s.InviteOptions()

	inviteeReward := rewardFromOptions(inviteeAccountID, "invitee", code, options.Invitee)
	inviterReward := s.inviterReward(code, inviteeAccountID, options.Inviter)

	redemption, err := s.store.RedeemInviteCode(code, inviteeAccountID, inviteeReward, inviterReward)
	if err != nil {
		switch {
		case errors.Is(err, store.ErrAlreadyInvited):
			// 不该发生（新账号），但并发下注册两个相同账号时可能撞上。
			slog.Warn("invite: this account was already invited; skipped", "account", inviteeAccountID)
		case errors.Is(err, store.ErrInviteCodeNotFound):
			slog.Warn("invite: code not found", "account", inviteeAccountID)
		default:
			slog.Error("invite: redemption failed", "account", inviteeAccountID, "error", err)
		}

		return
	}

	slog.Info("invite code redeemed",
		"invitee", redemption.InviteeID,
		"inviter", redemption.InviterID,
		"invitee_reward", describeReward(options.Invitee),
		"inviter_reward", describeReward(options.Inviter))
}

// inviterReward 构造给邀请人的那笔奖励。
//
// 邀请人必须是个**真实存在的账号**才能记账（外键约束），
// 所以先确认一下 —— 码的主人理论上一定存在，但码是人删账号时
// 级联掉的，mid-flight 删除会让这里撞外键。
func (s *Service) inviterReward(code, inviteeAccountID string, options InviteRewardOptions) *store.InviteReward {
	if options.Empty() {
		return nil
	}

	owner, err := s.store.InviteCodeOwner(code)
	if err != nil {
		slog.Warn("invite: owner of the code not found; skipping the inviter reward", "code", code)

		return nil
	}

	return rewardFromOptions(owner, "inviter", code, options)
}

// rewardFromOptions 把配置转成一条奖励记录；没配任何东西时返回 nil。
//
// 返回 nil 而不是"一条全 0 的记录"：没配奖励时不该在用户面板上
// 多出一行"+0 GB"，那只会让人以为系统坏了。
func rewardFromOptions(accountID, reason, code string, options InviteRewardOptions) *store.InviteReward {
	if options.Empty() {
		return nil
	}

	return &store.InviteReward{
		AccountID:       accountID,
		Reason:          reason,
		Code:            code,
		TrafficBytes:    options.TrafficBytes,
		DeviceCount:     options.DeviceCount,
		DurationDays:    options.DurationDays,
		DiscountPercent: options.DiscountPercent,
	}
}

// describeReward 给日志用的可读描述。
func describeReward(options InviteRewardOptions) string {
	if options.Empty() {
		return "(无)"
	}

	parts := make([]string, 0, 4)
	if options.TrafficBytes > 0 {
		parts = append(parts, formatBytes(options.TrafficBytes))
	}
	if options.DeviceCount > 0 {
		parts = append(parts, strconv.Itoa(options.DeviceCount)+" 台设备")
	}
	if options.DurationDays > 0 {
		parts = append(parts, strconv.Itoa(options.DurationDays)+" 天")
	}
	if options.DiscountPercent > 0 {
		parts = append(parts, store.DiscountLabel(options.DiscountPercent))
	}

	return strings.Join(parts, " / ")
}

// ===========================================================================
// 用户的邀请信息（面板与客户端展示用）
// ===========================================================================

// InviteSummary 是"我的邀请码"这一块要显示的全部内容。
type InviteSummary struct {
	Enabled bool   `json:"enabled"`
	Code    string `json:"code"`
	// Link 是拼好的注册直链，带 ?invite= 参数。用户直接复制发给朋友。
	Link string `json:"link"`
	// InvitedCount 是已经用这个码成功注册的人数。
	InvitedCount int `json:"invitedCount"`
	// Notice 是站长写的那段醒目提示（Markdown 原文）。
	Notice string `json:"notice"`
	// NoticeHTML 是同一段话渲染好的 HTML。
	NoticeHTML string `json:"noticeHtml"`
	// Reward 是"别人用了我的码，我能得到什么"的说明，用于展示。
	InviterReward string `json:"inviterReward"`
	// InviteeReward 是"我填别人的码，我能得到什么"。
	InviteeReward string `json:"inviteeReward"`
}

// InviteSummaryFor 组装某账号的邀请信息。
//
// 会顺手为该账号生成邀请码（懒生成）—— 用户打开面板看到这一块时，
// 码就已经存在了，不需要另做一次数据迁移。
func (s *Service) InviteSummaryFor(accountID, baseURL string) InviteSummary {
	options := s.InviteOptions()

	summary := InviteSummary{
		Enabled:       options.Enabled,
		Notice:        options.Notice,
		NoticeHTML:    string(markdown.Render(options.Notice)),
		InviterReward: describeReward(options.Inviter),
		InviteeReward: describeReward(options.Invitee),
	}

	if !options.Enabled {
		return summary
	}

	code, err := s.store.EnsureInviteCode(accountID)
	if err != nil {
		slog.Error("invite: generation failed", "account", accountID, "error", err)

		return summary
	}

	summary.Code = code
	summary.Link = inviteLink(baseURL, code)

	if count, err := s.store.CountInvitees(accountID); err == nil {
		summary.InvitedCount = count
	}

	return summary
}

// inviteLink 拼注册直链。
//
// 用 /register?... 而不是 /user/register?...：前者是当前的主入口，
// 后者只是兼容老客户端的别名。分享出去的链接应当指向主入口。
func inviteLink(baseURL, code string) string {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		base = "https://panel.example.com"
	}

	return base + "/register?invite=" + code
}
