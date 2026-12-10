package cncp

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cupzz/cncp-server/internal/store"
	"github.com/cupzz/cncp-server/internal/upstream"
)

// 强制弹窗的判定逻辑测试。
//
// ===========================================================================
// 为什么这一组测试特别重要
// ===========================================================================
// 弹窗盖在界面上、倒计时期间还关不掉，所以它配错的后果是**所有用户被卡住**，
// 而站长自己通常看不到（他早就点过"不再提示"）。
//
// 最危险的两类错：
//   1. 作用域搞反 —— 把"生效时间段"写成"只在时间段内不弹"，
//      表现是"一到晚上八点全员被拦"或"设了限时却一直在弹"。
//   2. 兜底值选错 —— 解析失败时当成"要弹"而不是"不弹"。
// 下面每一条都盯着一个具体的、真会出错的地方。
//
// 这些用例都在**内包**（package cncp）里：要直接调 popupShowMode /
// popupWindowActive 这些小写函数。外部的 cncp_test 用不到它们。

// popupTestService 造一个最小的业务层：只要一个真库 + Service。
//
// 不复用 api_test.go 的 setupEnv：那个在 cncp_test 包里，本包看不见；
// 而且它会起 HTTP 桩、建账号、建设备，对这里只需要读写设置的用例来说太重。
func popupTestService(t *testing.T) (*Service, *store.Store) {
	t.Helper()

	data, err := store.Open(filepath.Join(t.TempDir(), "cncp.db"))
	if err != nil {
		t.Fatalf("打开数据库失败：%v", err)
	}
	t.Cleanup(func() { _ = data.Close() })

	service := NewService(data, upstream.New(upstream.Options{AllowPrivateAddresses: true}), true)

	return service, data
}

// setPopup 写一条设置。可见性固定 public：弹窗配置本来就要下发到客户端 meta，
// 标成 secret 会让它在 meta 里消失。
func setPopup(t *testing.T, data *store.Store, key, value string) {
	t.Helper()

	if err := data.SetSetting(key, value, "public"); err != nil {
		t.Fatalf("写入设置 %s 失败：%v", key, err)
	}
}

func TestPopupDisabledOrEmpty(t *testing.T) {
	service, data := popupTestService(t)

	// 默认（没有任何设置）：不弹
	if got := service.Meta("").Popup.Active; got {
		t.Errorf("默认不应弹窗，实际 active=%v", got)
	}

	// 开了开关但正文为空：不弹（只填了标题还没写正文是常态）
	setPopup(t, data, "popup_enabled", "1")

	if got := service.Meta("").Popup.Active; got {
		t.Errorf("正文为空时不应弹窗，实际 active=%v", got)
	}

	// 正文只有空白也算空
	setPopup(t, data, "popup_text", "   \n  ")

	if got := service.Meta("").Popup.Active; got {
		t.Errorf("正文只有空白时不应弹窗，实际 active=%v", got)
	}

	// 内容齐了：弹
	setPopup(t, data, "popup_text", "今晚 23 点维护，预计 30 分钟")

	if got := service.Meta("").Popup.Active; !got {
		t.Errorf("开关打开且正文非空时应当弹窗，实际 active=%v", got)
	}
}

func TestPopupTitleFallsBackToSiteName(t *testing.T) {
	service, data := popupTestService(t)

	setPopup(t, data, "popup_enabled", "1")
	setPopup(t, data, "popup_text", "维护通知")
	setPopup(t, data, "site_name", "示例机场")

	if title := service.Meta("").Popup.Title; title != "示例机场" {
		t.Errorf("没填标题时应当用站点名，实际 %q", title)
	}

	setPopup(t, data, "popup_title", "紧急通知")

	if title := service.Meta("").Popup.Title; title != "紧急通知" {
		t.Errorf("填了标题时应当用它，实际 %q", title)
	}
}

func TestPopupShowModeNormalization(t *testing.T) {
	cases := []struct {
		raw  string
		want string
	}{
		{"", DefaultPopupShowMode},
		{"  ", DefaultPopupShowMode},
		{"every_launch", PopupShowEveryLaunch},
		{"EVERY_LAUNCH", PopupShowEveryLaunch},
		{"once_ever", PopupShowOnceEver},
		{"once_per_version", PopupShowOncePerVersion},
		// 填错时**不能**退化成"每次都弹"：那会让所有用户每次开客户端都被拦
		{"随便写的", DefaultPopupShowMode},
		{"every", DefaultPopupShowMode},
	}

	for _, c := range cases {
		if got := popupShowMode(c.raw); got != c.want {
			t.Errorf("popupShowMode(%q) = %q，期望 %q", c.raw, got, c.want)
		}
	}
}

func TestPopupCloseDelay(t *testing.T) {
	cases := []struct {
		raw  string
		want int
	}{
		{"", 0},
		{"0", 0},
		{"5", 5},
		{" 5 ", 5},
		// 负数/非数字一律 0：宁可放用户走，也不要误锁
		{"-1", 0},
		{"abc", 0},
		{"3.5", 0},
		// 上限挡住"填成 3600 把所有人卡一小时"
		{"3600", popupMaxCloseDelaySeconds},
		{"601", popupMaxCloseDelaySeconds},
		{"600", 600},
	}

	for _, c := range cases {
		if got := popupCloseDelaySeconds(c.raw); got != c.want {
			t.Errorf("popupCloseDelaySeconds(%q) = %d，期望 %d", c.raw, got, c.want)
		}
	}
}

func TestPopupWindow(t *testing.T) {
	// 服务器本地时间：后台填的、服务器显示的、这里判定的必须是同一个时刻体系
	now := time.Date(2026, 9, 21, 20, 0, 0, 0, time.Local)

	cases := []struct {
		name       string
		start, end string
		want       bool
	}{
		{"两边都空 = 立刻生效且永不结束", "", "", true},
		{"只填开始且还没到", "2026-09-22 00:00", "", false},
		{"只填开始且已过", "2026-09-20 00:00", "", true},
		{"刚好等于开始时间 = 生效", "2026-09-21 20:00", "", true},
		{"只填结束且还没到", "", "2026-09-22 00:00", true},
		{"只填结束且已过", "", "2026-09-20 00:00", false},
		{"刚好等于结束时间 = 仍生效", "", "2026-09-21 20:00", true},
		{"区间内", "2026-09-21 19:00", "2026-09-21 21:00", true},
		{"区间外（太早）", "2026-09-21 21:00", "2026-09-21 23:00", false},
		{"区间外（太晚）", "2026-09-21 08:00", "2026-09-21 09:00", false},
		// datetime-local 控件提交的格式
		{"T 分隔也能认", "2026-09-21T19:00", "2026-09-21T21:00", true},
		// 只写日期：开始按当天 00:00，结束按当天 23:59:59（不是 00:00）
		{"只写日期的开始（今天）= 已生效", "2026-09-21", "", true},
		{"只写日期的结束（今天）= 今天一整天都生效", "", "2026-09-21", true},
		{"只写日期的结束（昨天）= 已过期", "", "2026-09-20", false},
		// 解析不了的当"不限"，绝不因为一个手滑格式就把弹窗永久卡住或永久消失
		{"开始写错 = 不限开始", "不是时间", "", true},
		{"结束写错 = 不限结束", "", "2026/09/20", true},
		{"两边都写错 = 不限", "x", "y", true},
	}

	for _, c := range cases {
		if got := popupWindowActive(c.start, c.end, now); got != c.want {
			t.Errorf("%s：popupWindowActive(%q, %q) = %v，期望 %v", c.name, c.start, c.end, got, c.want)
		}
	}
}

func TestPopupFingerprintChangesWithContent(t *testing.T) {
	base := popupFingerprint("通知", "今晚维护")

	if base == "" {
		t.Fatal("指纹不能为空")
	}
	if base != popupFingerprint("通知", "今晚维护") {
		t.Error("同样的内容必须得到同样的指纹（否则每次拉 meta 都会重弹）")
	}
	if base == popupFingerprint("通知", "明晚维护") {
		t.Error("正文改了，指纹必须变（否则改完公告老用户永远看不到）")
	}
	if base == popupFingerprint("紧急通知", "今晚维护") {
		t.Error("标题改了，指纹也必须变")
	}
	// 标题与正文之间要有分隔：不然 ("ab","c") 与 ("a","bc") 会撞成同一个指纹
	if popupFingerprint("ab", "c") == popupFingerprint("a", "bc") {
		t.Error("标题与正文的拼接必须无歧义，否则不同内容会互相顶掉")
	}
}

func TestPopupMetaCarriesRenderedHTML(t *testing.T) {
	service, data := popupTestService(t)

	setPopup(t, data, "popup_enabled", "1")
	setPopup(t, data, "popup_title", "维护通知")
	setPopup(t, data, "popup_text", "**今晚 23 点**维护\n\n- 预计 30 分钟")

	popup := service.Meta("").Popup

	if !popup.Active {
		t.Fatal("应当处于生效状态")
	}
	// 原文要给能自己渲染的客户端（Windows 用）
	if !strings.Contains(popup.Markdown, "**今晚 23 点**") {
		t.Errorf("markdown 原文没下发：%q", popup.Markdown)
	}
	// HTML 给只能吃 HTML 的客户端（安卓用 Html.fromHtml）
	if !strings.Contains(popup.HTML, "<strong>今晚 23 点</strong>") {
		t.Errorf("HTML 里应当有渲染后的粗体，实际 %q", popup.HTML)
	}
	if !strings.Contains(popup.HTML, "<li>") {
		t.Errorf("HTML 里应当有渲染后的列表项，实际 %q", popup.HTML)
	}
	// 默认时机与关闭延迟
	if popup.ShowMode != DefaultPopupShowMode {
		t.Errorf("默认时机应当是 %q，实际 %q", DefaultPopupShowMode, popup.ShowMode)
	}
	if popup.CloseDelaySeconds != 0 {
		t.Errorf("默认应当是立即可关，实际 %d 秒", popup.CloseDelaySeconds)
	}
}
