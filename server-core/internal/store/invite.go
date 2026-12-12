package store

import (
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"
)

// ===========================================================================
// 邀请码
// ===========================================================================
// 一人一码。码在**第一次需要时**才生成（用户打开面板看到自己的邀请码、
// 或有人用 ?invite= 校验通过时），而不是注册时统一生成 ——
// 这样存量账号不用做数据迁移，也不会因为"注册送码"失败而让注册失败。

// InviteCode 是一个用户专属邀请码。
type InviteCode struct {
	Code      string
	OwnerID   string
	CreatedAt int64
}

// InviteUse 是一条"谁用了谁的码"的记录。
type InviteUse struct {
	Code      string
	InviterID string
	InviteeID string
	CreatedAt int64
}

// InviteReward 是一笔独立于套餐的额外奖励。
//
// 实际额度 = 套餐 + Σ 本结构（见 AccountEntitlements）。
type InviteReward struct {
	ID              int64
	AccountID       string
	Reason          string // invitee / inviter / manual
	Code            string
	Counterparty    string
	TrafficBytes    int64
	DeviceCount     int
	DurationDays    int
	DiscountPercent int
	Note            string
	CreatedAt       int64
}

// ErrInviteCodeNotFound 表示邀请码不存在（或已被删除）。
var ErrInviteCodeNotFound = errors.New("store: 邀请码不存在")

// ErrAlreadyInvited 表示这个账号已经被别人邀请过了。
//
// 必须拦住：允许重复填码的话，用户注册后再填一次别人的码，
// 就能无限给对方刷奖励。
var ErrAlreadyInvited = errors.New("store: 该账号已经被邀请过")

// inviteAlphabet 是生成邀请码用的字符集。
//
// **刻意去掉了 0/O/1/I/L** —— 邀请码是要用户手打或者口头念给朋友的，
// 这几个字符在手机上抄错一次就要重来，而错了的提示是"邀请码不存在"，
// 用户根本不知道该改哪个字符。
const inviteAlphabet = "23456789ABCDEFGHJKMNPQRSTUVWXYZ"

const inviteCodeLength = 8

// EnsureInviteCode 返回账号的邀请码，没有就生成一个。
func (s *Store) EnsureInviteCode(accountID string) (string, error) {
	if strings.TrimSpace(accountID) == "" {
		return "", errors.New("store: 账号为空，无法生成邀请码")
	}

	var existing string
	err := s.db.QueryRow(
		`SELECT code FROM invite_codes WHERE owner_account_id = ?`, accountID,
	).Scan(&existing)
	if err == nil {
		return existing, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("store: 查询邀请码失败：%w", err)
	}

	// 撞码的概率极低（31^8 ≈ 8.5e11），但 UNIQUE 约束在，
	// 真的撞了就换一个再试，不能让用户看到"生成邀请码失败"。
	for attempt := 0; attempt < 8; attempt++ {
		code, err := newInviteCode()
		if err != nil {
			return "", err
		}

		_, err = s.db.Exec(
			`INSERT INTO invite_codes (code, owner_account_id, created_at) VALUES (?, ?, ?)`,
			code, accountID, time.Now().Unix(),
		)
		if err == nil {
			return code, nil
		}

		// 唯一冲突：要么是并发下另一个请求刚给这个账号建了码（那就直接取回来），
		// 要么是这个码撞了别人（换一个重试）。
		if isUniqueViolation(err) {
			var winner string
			if err := s.db.QueryRow(
				`SELECT code FROM invite_codes WHERE owner_account_id = ?`, accountID,
			).Scan(&winner); err == nil {
				return winner, nil
			}

			continue
		}

		return "", fmt.Errorf("store: 写入邀请码失败：%w", err)
	}

	return "", errors.New("store: 连续 8 次都没能生成不冲突的邀请码")
}

// DegenerateInviteCode 判断一个邀请码是不是"生成器写坏时产生的那种"。
//
// ===========================================================================
// 为什么要专门认这个
// ===========================================================================
// 早先的 newInviteCode 读的是一个**从没被填充过的零值 buffer**，
// 于是每个字符都取到字母表第 0 个 '2'，生成的码恒等于 "22222222"。
//
// 这种码有两个致命问题：
//  1. 全系统只能存在一个（第二个账号生成时必然撞主键唯一约束）；
//  2. 八个字符完全一样，等于没有随机性 —— 任何人都能猜到并拿去刷邀请奖励。
//
// 判据取"所有字符相同"：真正随机的 8 位码出现这种形态的概率约
// 31^7 分之一（约 2.7e10），可以当成"一定是坏的"。
func DegenerateInviteCode(code string) bool {
	runes := []rune(code)
	if len(runes) < 2 {
		return false
	}

	for _, char := range runes[1:] {
		if char != runes[0] {
			return false
		}
	}

	return true
}

// RepairDegenerateInviteCodes 把坏掉的那批邀请码换成新的，返回换掉的个数。
//
// 在服务启动时跑一次（幂等）。它不是"顺手清理"—— 这批码可被人猜到，
// 留着等于把邀请奖励敞开给任何人。
//
// ⚠️ **已经有使用记录的码不换**：换了会让 invite_uses 里那条记录指向一个
// 不存在的码，等于抹掉"是谁邀请了他"这段历史。这种情况只在日志里点名，
// 由站长自己决定怎么处理（现实中不该出现：坏码根本不可能被正常发出去）。
func (s *Store) RepairDegenerateInviteCodes() (int, error) {
	rows, err := s.db.Query(`SELECT code, owner_account_id FROM invite_codes`)
	if err != nil {
		return 0, fmt.Errorf("store: 读取邀请码失败：%w", err)
	}

	type target struct {
		code      string
		accountID string
	}

	var targets []target

	for rows.Next() {
		var item target
		if err := rows.Scan(&item.code, &item.accountID); err != nil {
			rows.Close()

			return 0, fmt.Errorf("store: 读取邀请码失败：%w", err)
		}

		if DegenerateInviteCode(item.code) {
			targets = append(targets, item)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()

		return 0, fmt.Errorf("store: 读取邀请码失败：%w", err)
	}
	rows.Close()

	repaired := 0

	for _, item := range targets {
		var uses int
		if err := s.db.QueryRow(
			`SELECT COUNT(*) FROM invite_uses WHERE code = ?`, item.code,
		).Scan(&uses); err != nil {
			return repaired, fmt.Errorf("store: 统计邀请码使用记录失败：%w", err)
		}

		if uses > 0 {
			slog.Warn("invite code is malformed but already has usage records; not auto-replaced",
				"code", item.code, "account", item.accountID, "uses", uses)

			continue
		}

		// 生成一个新码并就地替换。撞码时重试几次 —— 与 EnsureInviteCode
		// 同样的处理，概率极低但约束在。
		replaced := false

		for attempt := 0; attempt < 8 && !replaced; attempt++ {
			fresh, err := newInviteCode()
			if err != nil {
				return repaired, err
			}

			if _, err := s.db.Exec(
				`UPDATE invite_codes SET code = ? WHERE code = ?`, fresh, item.code,
			); err == nil {
				replaced = true

				slog.Info("replaced a malformed invite code",
					"account", item.accountID, "old", item.code, "new", fresh)
			} else if !isUniqueViolation(err) {
				return repaired, fmt.Errorf("store: 替换邀请码失败：%w", err)
			}
		}

		if replaced {
			repaired++
		}
	}

	return repaired, nil
}

// InviteCodeOwner 查邀请码属于谁。找不到返回 ErrInviteCodeNotFound。
//
// 大小写不敏感、并去掉首尾空格：用户手打时几乎一定会输入小写或带空格，
// 而"邀请码不存在"这种提示帮不了他。
func (s *Store) InviteCodeOwner(code string) (string, error) {
	normalized := NormalizeInviteCode(code)
	if normalized == "" {
		return "", ErrInviteCodeNotFound
	}

	var owner string
	err := s.db.QueryRow(
		`SELECT owner_account_id FROM invite_codes WHERE code = ?`, normalized,
	).Scan(&owner)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrInviteCodeNotFound
	}
	if err != nil {
		return "", fmt.Errorf("store: 查询邀请码失败：%w", err)
	}

	return owner, nil
}

// InviteCodeByOwner 返回账号的邀请码；没生成过返回空串。
func (s *Store) InviteCodeByOwner(accountID string) (string, error) {
	var code string
	err := s.db.QueryRow(
		`SELECT code FROM invite_codes WHERE owner_account_id = ?`, accountID,
	).Scan(&code)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("store: 查询邀请码失败：%w", err)
	}

	return code, nil
}

// InviteUsesForInvitee 返回"是谁邀请了这个账号"。没被邀请过就是空。
//
// 一个账号只能被邀请一次（UNIQUE 约束），所以最多一条；
// 仍然返回切片是为了调用方不用区分"没有"和"一条"。
func (s *Store) InviteUsesForInvitee(inviteeAccountID string) ([]InviteUse, error) {
	rows, err := s.db.Query(
		`SELECT code, inviter_account_id, invitee_account_id, created_at
		   FROM invite_uses
		  WHERE invitee_account_id = ?
		  ORDER BY id DESC`, inviteeAccountID,
	)
	if err != nil {
		return nil, fmt.Errorf("store: 查询邀请记录失败：%w", err)
	}
	defer rows.Close()

	var uses []InviteUse
	for rows.Next() {
		var use InviteUse
		if err := rows.Scan(&use.Code, &use.InviterID, &use.InviteeID, &use.CreatedAt); err != nil {
			return nil, fmt.Errorf("store: 读取邀请记录失败：%w", err)
		}

		uses = append(uses, use)
	}

	return uses, rows.Err()
}

// CountInvitees 返回某账号邀请成功的人数。
func (s *Store) CountInvitees(inviterAccountID string) (int, error) {
	var count int
	err := s.db.QueryRow(
		`SELECT COUNT(*) FROM invite_uses WHERE inviter_account_id = ?`, inviterAccountID,
	).Scan(&count)

	return count, err
}

// ===========================================================================
// 兑换邀请码
// ===========================================================================

// InviteRedemption 是一次成功兑换的结果：该给谁发什么奖励。
//
// store 只负责"关系是否成立、奖励记录是否落库"，**发多少**由调用方决定
// （那是运营策略，存在 settings 里，不该写死在存储层）。
type InviteRedemption struct {
	Code      string
	InviterID string
	InviteeID string
}

// RedeemInviteCode 建立邀请关系，并写入两笔奖励。
//
// 整个过程在一个事务里：关系与奖励必须同生同死 ——
// 只写了关系没写奖励，邀请人永远拿不到他那份；
// 只写了奖励没写关系，同一个人还能再填一次码。
//
// inviteeReward / inviterReward 传 nil 表示这一侧不发奖励（站长把奖励配成 0）。
func (s *Store) RedeemInviteCode(
	code, inviteeAccountID string,
	inviteeReward, inviterReward *InviteReward,
) (InviteRedemption, error) {
	var result InviteRedemption

	normalized := NormalizeInviteCode(code)
	if normalized == "" {
		return result, ErrInviteCodeNotFound
	}
	if strings.TrimSpace(inviteeAccountID) == "" {
		return result, errors.New("store: 账号为空，无法兑换邀请码")
	}

	tx, err := s.db.Begin()
	if err != nil {
		return result, fmt.Errorf("store: 开启事务失败：%w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var inviterID string
	err = tx.QueryRow(
		`SELECT owner_account_id FROM invite_codes WHERE code = ?`, normalized,
	).Scan(&inviterID)
	if errors.Is(err, sql.ErrNoRows) {
		return result, ErrInviteCodeNotFound
	}
	if err != nil {
		return result, fmt.Errorf("store: 查询邀请码失败：%w", err)
	}

	if inviterID == inviteeAccountID {
		return result, errors.New("store: 不能用自己的邀请码")
	}

	// 这个账号是否已经被邀请过。UNIQUE 约束也会拦，但先查一次能给出人话。
	var used int
	if err := tx.QueryRow(
		`SELECT COUNT(*) FROM invite_uses WHERE invitee_account_id = ?`, inviteeAccountID,
	).Scan(&used); err != nil {
		return result, fmt.Errorf("store: 查询邀请记录失败：%w", err)
	}
	if used > 0 {
		return result, ErrAlreadyInvited
	}

	now := time.Now().Unix()
	if _, err := tx.Exec(
		`INSERT INTO invite_uses (code, inviter_account_id, invitee_account_id, created_at)
		 VALUES (?, ?, ?, ?)`,
		normalized, inviterID, inviteeAccountID, now,
	); err != nil {
		if isUniqueViolation(err) {
			return result, ErrAlreadyInvited
		}

		return result, fmt.Errorf("store: 写入邀请记录失败：%w", err)
	}

	for _, reward := range []*InviteReward{inviteeReward, inviterReward} {
		if reward == nil {
			continue
		}

		reward.Code = normalized
		if reward.CreatedAt == 0 {
			reward.CreatedAt = now
		}

		if _, err := tx.Exec(
			`INSERT INTO invite_rewards
			   (account_id, reason, code, counterparty, traffic_bytes, device_count,
			    duration_days, discount_percent, note, created_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			reward.AccountID, reward.Reason, reward.Code, reward.Counterparty,
			reward.TrafficBytes, reward.DeviceCount, reward.DurationDays,
			reward.DiscountPercent, reward.Note, reward.CreatedAt,
		); err != nil {
			return result, fmt.Errorf("store: 写入邀请奖励失败：%w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		return result, fmt.Errorf("store: 提交事务失败：%w", err)
	}

	return InviteRedemption{
		Code:      normalized,
		InviterID: inviterID,
		InviteeID: inviteeAccountID,
	}, nil
}

// ===========================================================================
// 奖励记录
// ===========================================================================

// AddInviteReward 单独写一笔奖励（后台手工补发时用）。
func (s *Store) AddInviteReward(reward InviteReward) error {
	if reward.CreatedAt == 0 {
		reward.CreatedAt = time.Now().Unix()
	}
	if reward.Reason == "" {
		reward.Reason = "manual"
	}

	_, err := s.db.Exec(
		`INSERT INTO invite_rewards
		   (account_id, reason, code, counterparty, traffic_bytes, device_count,
		    duration_days, discount_percent, note, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		reward.AccountID, reward.Reason, reward.Code, reward.Counterparty,
		reward.TrafficBytes, reward.DeviceCount, reward.DurationDays,
		reward.DiscountPercent, reward.Note, reward.CreatedAt,
	)
	if err != nil {
		return fmt.Errorf("store: 写入邀请奖励失败：%w", err)
	}

	return nil
}

// InviteRewards 返回某账号的全部奖励，新的在前。
func (s *Store) InviteRewards(accountID string) ([]InviteReward, error) {
	rows, err := s.db.Query(
		`SELECT id, account_id, reason, code, counterparty, traffic_bytes,
		        device_count, duration_days, discount_percent, note, created_at
		   FROM invite_rewards
		  WHERE account_id = ?
		  ORDER BY id DESC`, accountID,
	)
	if err != nil {
		return nil, fmt.Errorf("store: 查询邀请奖励失败：%w", err)
	}
	defer rows.Close()

	var rewards []InviteReward
	for rows.Next() {
		var reward InviteReward
		if err := rows.Scan(
			&reward.ID, &reward.AccountID, &reward.Reason, &reward.Code,
			&reward.Counterparty, &reward.TrafficBytes, &reward.DeviceCount,
			&reward.DurationDays, &reward.DiscountPercent, &reward.Note,
			&reward.CreatedAt,
		); err != nil {
			return nil, fmt.Errorf("store: 读取邀请奖励失败：%w", err)
		}

		rewards = append(rewards, reward)
	}

	return rewards, rows.Err()
}

// DeleteInviteReward 撤销一笔奖励。
func (s *Store) DeleteInviteReward(accountID string, rewardID int64) error {
	result, err := s.db.Exec(
		`DELETE FROM invite_rewards WHERE id = ? AND account_id = ?`, rewardID, accountID,
	)
	if err != nil {
		return fmt.Errorf("store: 删除邀请奖励失败：%w", err)
	}

	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return errors.New("store: 找不到这笔奖励")
	}

	return nil
}

// ===========================================================================
// 实际额度 = 套餐 + 奖励
// ===========================================================================

// Entitlements 是"用户实际能用多少"，把套餐快照与邀请奖励加在一起。
//
// ⚠️ 这里是**唯一的**加总口径。客户端、网页面板、后台都必须用它，
// 各算各的迟早会出现"网页说还有 20G、客户端说没有了"这类问题，
// 而那种问题只能靠对着两边截图才查得出来。
type Entitlements struct {
	// 套餐本身的值（界面要分开显示，所以两组都留着）
	PlanTrafficBytes int64
	PlanDeviceLimit  int
	PlanExpiresAt    int64
	// 奖励累加值
	BonusTrafficBytes int64
	BonusDeviceCount  int
	BonusDays         int
	// 实际生效值
	TrafficLimitBytes int64
	DeviceLimit       int
	ExpiresAt         int64
	// 折扣（只用于后台分配套餐时预填，不影响上面任何数字）
	DiscountPercent int
}

// UnlimitedTraffic 表示套餐本身不限流量。
//
// 与奖励的加法有冲突：不限流量 + 奖励流量还是不限流量。
func (e Entitlements) UnlimitedTraffic() bool { return e.PlanTrafficBytes == 0 }

// UnlimitedDevices 表示套餐本身不限设备数。
func (e Entitlements) UnlimitedDevices() bool { return e.PlanDeviceLimit == 0 }

// RewardTotals 是某账号全部奖励的加总值。
//
// 单独抽出来是因为**调用方几乎总是先要这个总数**，而不是逐笔明细：
// 客户端账号页、网页面板、配置生成、设备上限判定都要它，
// 而逐个套餐去查一遍奖励会变成 N+1 查询。
type RewardTotals struct {
	TrafficBytes    int64
	DeviceCount     int
	Days            int
	DiscountPercent int
}

// Empty 表示这个账号没有任何奖励。
func (t RewardTotals) Empty() bool {
	return t.TrafficBytes == 0 && t.DeviceCount == 0 && t.Days == 0 && t.DiscountPercent == 0
}

// RewardTotals 用一条聚合查询算出某账号的奖励总数。
func (s *Store) RewardTotals(accountID string) (RewardTotals, error) {
	var totals RewardTotals

	// COALESCE：没有任何奖励时 SUM 返回 NULL，直接 Scan 会报错。
	err := s.db.QueryRow(
		`SELECT COALESCE(SUM(traffic_bytes), 0),
		        COALESCE(SUM(device_count), 0),
		        COALESCE(SUM(duration_days), 0),
		        COALESCE(MAX(discount_percent), 0)
		   FROM invite_rewards
		  WHERE account_id = ?`, accountID,
	).Scan(&totals.TrafficBytes, &totals.DeviceCount, &totals.Days, &totals.DiscountPercent)
	if err != nil {
		return RewardTotals{}, fmt.Errorf("store: 汇总邀请奖励失败：%w", err)
	}

	return totals, nil
}

// EntitlementsFor 计算某份已分配套餐的实际额度。
//
// 传 nil 表示账号还没有套餐 —— 那时只有奖励本身有效。
func (s *Store) EntitlementsFor(accountID string, plan *AccountPlan) (Entitlements, error) {
	totals, err := s.RewardTotals(accountID)
	if err != nil {
		return Entitlements{}, err
	}

	return EntitlementsFor(plan, totals), nil
}

// EntitlementsFor 把一份套餐与一组奖励加总成"实际能用多少"。
//
// 做成**纯函数**是有意的：调用方通常已经拿着 totals 了（一次查询要被
// 多个套餐复用），再让它去查一次库既浪费又容易在不同调用点算出不同结果。
func EntitlementsFor(plan *AccountPlan, totals RewardTotals) Entitlements {
	result := Entitlements{
		BonusTrafficBytes: totals.TrafficBytes,
		BonusDeviceCount:  totals.DeviceCount,
		BonusDays:         totals.Days,
		DiscountPercent:   totals.DiscountPercent,
	}

	if plan == nil {
		return result
	}

	result.PlanTrafficBytes = plan.TrafficLimitBytes
	result.PlanDeviceLimit = plan.DeviceLimit
	result.PlanExpiresAt = plan.ExpiresAt
	result.ExpiresAt = plan.ExpiresAt + int64(totals.Days)*86400

	// 套餐不限（0）时奖励加不上去，仍然是不限。
	// 否则"不限流量"会被一次邀请奖励悄悄改成"115G"。
	if result.PlanTrafficBytes > 0 {
		result.TrafficLimitBytes = result.PlanTrafficBytes + result.BonusTrafficBytes
	}
	if result.PlanDeviceLimit > 0 {
		result.DeviceLimit = result.PlanDeviceLimit + result.BonusDeviceCount
	}

	return result
}

// ApplyRewards 返回一份"把奖励算进去之后"的套餐副本。
//
// ===========================================================================
// 为什么返回副本而不是就地改
// ===========================================================================
// 原始套餐快照要**保持原样**：后台要能回答"当时到底给了什么"，
// 而且奖励是可撤销的 —— 就地改过之后，撤销奖励就算不回来了。
//
// 返回副本还有一个好处：所有已有的配额判定（剩余流量、设备上限、
// 配置生成）都不用改代码，只要在**读到套餐之后**过一遍这个函数，
// 它们比较的就是实际生效的值了。少改一处判断，就少一次"某一处漏加"
// 的机会 —— 那种 bug 的表现是"网页说还有 20G、客户端说没有了"。
func ApplyRewards(plan AccountPlan, totals RewardTotals) AccountPlan {
	if totals.Empty() {
		return plan
	}

	adjusted := plan

	if adjusted.ExpiresAt > 0 && totals.Days != 0 {
		adjusted.ExpiresAt += int64(totals.Days) * 86400
	}

	if adjusted.TrafficLimitBytes > 0 && totals.TrafficBytes > 0 {
		adjusted.TrafficLimitBytes += totals.TrafficBytes
	}

	if adjusted.DeviceLimit > 0 && totals.DeviceCount > 0 {
		adjusted.DeviceLimit += totals.DeviceCount
	}

	return adjusted
}

// ApplyRewards 批量版本。
func ApplyRewardsAll(plans []AccountPlan, totals RewardTotals) []AccountPlan {
	if totals.Empty() {
		return plans
	}

	adjusted := make([]AccountPlan, len(plans))
	for index, plan := range plans {
		adjusted[index] = ApplyRewards(plan, totals)
	}

	return adjusted
}

// ===========================================================================
// 小工具
// ===========================================================================

// DiscountLabel 把"减百分之几"写成中文折扣文案。
//
//	20 → "8 折"      减 20% = 付 80% = 八折
//	15 → "8.5 折"
//	0  → ""          （没有折扣）
//
// ⚠️ **不是 `100 - percent`**。中文的"折"是十分之几，八折 = 付 80%。
// 减 20% 写成 `100-20=80` 就成了"80 折"—— 一个不存在的说法，
// 而且它出现在用户面板上，用户只会以为系统坏了。
//
// 放在 store 里是因为 cncp 与 adminpanel 都要用，而两边都 import 了 store。
func DiscountLabel(percent int) string {
	if percent <= 0 || percent >= 100 {
		return ""
	}

	tenths := float64(100-percent) / 10
	if tenths == float64(int(tenths)) {
		return strconv.Itoa(int(tenths)) + " 折"
	}

	return strconv.FormatFloat(tenths, 'f', 1, 64) + " 折"
}

// NormalizeInviteCode 把用户输入规整成库里存的形态。
//
// 去首尾空格、转大写、去掉中间的连字符与空格 —— 用户会把邀请码抄成
// "abcd-2345" 或者带一个尾随空格，而这些都不该导致"邀请码不存在"。
func NormalizeInviteCode(code string) string {
	var out strings.Builder
	for _, r := range strings.ToUpper(strings.TrimSpace(code)) {
		if r == '-' || r == ' ' || r == '\t' {
			continue
		}
		out.WriteRune(r)
	}

	return out.String()
}

// IsValidInviteCodeFormat 只做**形态**校验（长度与字符集），不查库。
func IsValidInviteCodeFormat(code string) bool {
	normalized := NormalizeInviteCode(code)
	if len(normalized) != inviteCodeLength {
		return false
	}

	for _, r := range normalized {
		if !strings.ContainsRune(inviteAlphabet, r) {
			return false
		}
	}

	return true
}

// newInviteCode 生成一个随机邀请码。
//
// 用 crypto/rand + 拒绝采样，而不是 `random % len(alphabet)`：
// 取模会让字母表前几个字符出现得更频繁（31 不是 256 的约数），
// 而邀请码是**可以被枚举**的东西 —— 分布不均等于把搜索空间白白缩小。
func newInviteCode() (string, error) {
	out := make([]byte, inviteCodeLength)

	// 拒绝采样：31/32 的字节能直接用，剩下的丢弃。
	//
	// ⚠️⚠️ buffer **必须在第一次读之前就填满**。
	//
	// 原来这里把填充放在循环体里、靠 `index >= len(buffer)` 触发，
	// 而 index 从 0 开始、len(buffer) 是 16 —— 这个条件一开始就是**假**的，
	// 于是整个循环都在读 `make([]byte, ...)` 的零值：每个字节都是 0，
	// `inviteAlphabet[0%31]` 恒等于 '2'，生成的码**永远是 "22222222"**。
	//
	// 后果不是"偶尔撞码"，而是**整个系统只能存在一个邀请码**：
	// 第一个用户拿到 22222222，之后每个人的生成都会撞主键唯一约束，
	// 重试 8 次全是同一个值，最后报「连续 8 次都没能生成不冲突的邀请码」。
	// 而用户看到的是——邀请码和邀请链接都是**空白**，只有上面那句提示。
	// （线上就是这个表现，日志里一堆 `invite: generation failed`。）
	//
	// 单测 `TestInviteCodesAreDistinct` 专门钉这件事：它生成一批码并要求
	// 互不相同。只测"能生成一个非空码"是不够的 —— 恒定的码也能过。
	buffer := make([]byte, inviteCodeLength*2)
	if _, err := rand.Read(buffer); err != nil {
		return "", fmt.Errorf("store: 生成邀请码失败：%w", err)
	}

	limit := byte(256 - (256 % len(inviteAlphabet)))
	index := 0

	for filled := 0; filled < inviteCodeLength; {
		if index >= len(buffer) {
			if _, err := rand.Read(buffer); err != nil {
				return "", fmt.Errorf("store: 生成邀请码失败：%w", err)
			}
			index = 0
		}

		value := buffer[index]
		index++

		if value >= limit {
			continue
		}

		out[filled] = inviteAlphabet[int(value)%len(inviteAlphabet)]
		filled++
	}

	return string(out), nil
}
