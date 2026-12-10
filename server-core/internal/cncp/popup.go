package cncp

import (
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"strings"
	"time"

	"github.com/cupzz/cncp-server/internal/markdown"
)

/*
强制弹窗（服务端可配）。

与公告栏的区别：公告栏是首页里的一张卡片，用户可以不看；
强制弹窗是**盖在界面上的**，倒计时结束前连关闭按钮都点不了。
所以它只该用于"必须让所有人立刻知道"的事（停服维护、换域名、重大安全提醒），
不应该拿来日常发通知 —— 那种事公告栏更合适。

设计上分成三段，各自独立、互不牵连：

	1. 开关与内容    popup_enabled / popup_title / popup_text
	2. 弹出时机      popup_show_mode / popup_start_at / popup_end_at
	3. 能不能关      popup_close_delay_seconds

为什么时机判定放在**服务端**：时间段要判断"现在"。放客户端做的话，
每台手机的时区与系统时间都不一样，站长设的"今晚 22 点开始"会变成
"有人现在就弹、有人明天才弹"，而且这类问题没人能复现。
服务端算好一个 active 布尔值发下去，客户端只管显不显示。
*/

// PopupShowMode 的三档取值。
//
// 为什么是这三档而不是"是否每次弹"一个开关：
// "每次都弹"用于正在进行的紧急通知（弹到事情结束为止）；
// "每个版本弹一次"用于版本更新提示；
// "只弹一次"用于一次性告知（比如"我们换域名了"）。
// 这三种是站长实际会做的三件事，硬塞进一个开关会逼他手动去开关总闸。
const (
	// PopupShowEveryLaunch 每次打开客户端都弹。
	PopupShowEveryLaunch = "every_launch"
	// PopupShowOncePerVersion 同一客户端版本只弹一次。
	PopupShowOncePerVersion = "once_per_version"
	// PopupShowOnceEver 每台设备只弹一次，之后永远不再弹。
	PopupShowOnceEver = "once_ever"
)

// DefaultPopupShowMode 是没配或填错时的兜底。
//
// 选 once_per_version 而不是 every_launch：填错一个下拉框就让所有用户
// 每次开客户端都被拦住，代价太大；而"每个版本一次"最坏也只是少弹几次。
const DefaultPopupShowMode = PopupShowOncePerVersion

// popupMaxCloseDelaySeconds 是"几秒后可关"的上限。
//
// 上限存在的意义：这一项填错（比如填成 3600）会让**所有用户**被卡住一小时，
// 而站长自己往往已经点过"我知道了、不再弹"，完全感知不到。
// 10 分钟足够长，再长一定是填错了。
const popupMaxCloseDelaySeconds = 600

// 时间栏能接受的三种写法。
//
//	2026-09-21 22:00   空格分隔（直接手打最省事）
//	2026-09-21T22:00   HTML5 datetime-local 控件提交的格式
//	2026-09-21         只写日期
const (
	popupTimeLayouts = "2006-01-02 15:04|2006-01-02T15:04|2006-01-02"
	popupDateLayout  = "2006-01-02"
)

// MetaPopup 是下发给客户端的弹窗配置。
//
// ⚠️ 全部用**小写开头的 JSON 键**并保持扁平：两端客户端都用各自的
// JSON 解析器逐字段读，嵌套对象在安卓端要多写一层 try，没有必要。
type MetaPopup struct {
	// Active 表示"现在应该弹"。由服务端算好（含时间段判断）。
	//
	// 客户端**不要**自己再判一次时间段：两边的时区/时钟不一致时，
	// 会出现"服务端说弹、客户端说不弹"这种谁也不信的故障。
	Active bool `json:"active"`

	// ID 是内容指纹。站长改了标题或正文，它就会变。
	//
	// 为什么需要它：`once_per_version` / `once_ever` 这两种模式下，
	// 客户端会记住"我已经看过这一版了"。如果站长改了公告内容而指纹不变，
	// 已经看过的用户永远不会看到新内容 —— 表现是"我明明改了，怎么没人收到"。
	// 有了指纹，改内容就等于发了一版新的弹窗。
	ID string `json:"id"`

	// Title 是弹窗标题。站长没填就用站点名。
	Title string `json:"title"`

	// Markdown 是正文原文，HTML 是渲染好的。
	//
	// 两份都发，和公告栏同一个理由：能自己渲染 Markdown 的客户端用原文
	// （排版更贴平台），只能吃 HTML 的用渲染结果。
	Markdown string `json:"markdown"`
	HTML     string `json:"html"`

	// CloseDelaySeconds 是"弹出后多少秒关闭按钮才可点"。
	// 0 表示立刻可关（此时它其实已经不是强制弹窗了，只是一个普通弹窗）。
	CloseDelaySeconds int `json:"closeDelaySeconds"`

	// ShowMode 见上面三档常量。客户端不认识的值要按默认档处理。
	ShowMode string `json:"showMode"`
}

// metaPopup 组装下发给客户端的弹窗配置。
//
// siteName 用于标题兜底。
func (s *Service) metaPopup(siteName string, now time.Time) MetaPopup {
	text := strings.TrimSpace(s.setting("popup_text", ""))

	// 正文为空就直接算未启用：一个只有标题的空弹窗对用户毫无意义，
	// 而站长很可能是"填了标题还没写正文"就先保存了。
	if !s.settingBool("popup_enabled", false) || text == "" {
		return MetaPopup{Active: false}
	}

	title := strings.TrimSpace(s.setting("popup_title", ""))
	if title == "" {
		title = siteName
	}
	if title == "" {
		title = DefaultClientTitle
	}

	return MetaPopup{
		Active:            popupWindowActive(s.setting("popup_start_at", ""), s.setting("popup_end_at", ""), now),
		ID:                popupFingerprint(title, text),
		Title:             title,
		Markdown:          text,
		HTML:              string(markdown.Render(text)),
		CloseDelaySeconds: popupCloseDelaySeconds(s.setting("popup_close_delay_seconds", "")),
		ShowMode:          popupShowMode(s.setting("popup_show_mode", "")),
	}
}

// popupShowMode 把设置值收敛到三档之一。
func popupShowMode(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case PopupShowEveryLaunch:
		return PopupShowEveryLaunch
	case PopupShowOnceEver:
		return PopupShowOnceEver
	case PopupShowOncePerVersion:
		return PopupShowOncePerVersion
	default:
		return DefaultPopupShowMode
	}
}

// popupCloseDelaySeconds 解析"几秒后可关"。
//
// 填错（空、负数、非数字）一律当 0：**宁可放用户走，也不要误锁**。
// 这一项配错的方向性后果不对称 —— 少锁几秒没人投诉，多锁一小时是事故。
func popupCloseDelaySeconds(raw string) int {
	value, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || value <= 0 {
		return 0
	}
	if value > popupMaxCloseDelaySeconds {
		return popupMaxCloseDelaySeconds
	}

	return value
}

// popupWindowActive 判断"现在"是否落在生效时间段内。
//
// 空值表示不限：开始为空 = 立即生效，结束为空 = 永不结束。
// 解析不了的值也当"不限"，把错误吃掉 —— 后台那一栏旁边已经写了格式，
// 因为一个手滑的时间格式就让弹窗永远不出现（或永远出现），
// 是比"格式不生效"更难查的故障。
//
// 时间按**服务器本地时间**解释：后台显示的、站长填的都是这台机器的时间，
// 引入 UTC 只会让"我明明设的 22 点"变成一道算术题。
func popupWindowActive(startRaw, endRaw string, now time.Time) bool {
	if start, hasStart := parsePopupTime(startRaw, false); hasStart && now.Before(start) {
		return false
	}

	// 只写日期的结束时间按**当天 23:59:59** 算。
	// 反过来的话（当成当天 00:00），站长填"活动到 9 月 30 日"会发现
	// 30 日一整天都不弹 —— 这种直觉性错误一定会踩。
	if end, hasEnd := parsePopupTime(endRaw, true); hasEnd && now.After(end) {
		return false
	}

	return true
}

// parsePopupTime 解析时间栏。第二个返回值表示"这一栏是否有效"。
func parsePopupTime(raw string, endOfDay bool) (time.Time, bool) {
	value := strings.TrimSpace(raw)
	if value == "" {
		return time.Time{}, false
	}

	for _, layout := range strings.Split(popupTimeLayouts, "|") {
		parsed, err := time.ParseInLocation(layout, value, time.Local)
		if err != nil {
			continue
		}
		if endOfDay && layout == popupDateLayout {
			return parsed.Add(24*time.Hour - time.Second), true
		}

		return parsed, true
	}

	return time.Time{}, false
}

// popupFingerprint 是标题+正文的短指纹。
//
// 用哈希而不是"时间戳版本号"：站长把正文改回上一次的内容时，
// 时间戳会让它被当成新弹窗再弹一遍，而哈希不会 —— 后者才是符合直觉的行为。
func popupFingerprint(title, text string) string {
	sum := sha256.Sum256([]byte(title + "\x00" + text))

	return hex.EncodeToString(sum[:])[:12]
}
