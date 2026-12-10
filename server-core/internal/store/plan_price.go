package store

// ===========================================================================
// 价格（元）与价格（分）之间的换算
// ===========================================================================
// 契约（docs/套餐页-服务端套餐目录.md）规定：
//
//	管理员在后台/命令行填的是**元**，支持两位小数（`9.9`、`0.01`）
//	落库与下发给客户端的是**分**（`price_cents`）
//
// ===========================================================================
// 为什么不用 float64 做这件事
// ===========================================================================
// `9.9 * 100` 在 float64 里是 989.9999999999999，`int64()` 之后变成
// **989 分** —— 于是站长填 ¥9.90，用户看到 ¥9.89、站长收到少一分钱，
// 而且后台回显出来又是 9.89，谁也看不出是哪一步错的。
//
// 所以解析与格式化都走**整数**：把字符串按小数点切开，小数部分补足两位后
// 拼到分的整数上。格式化同理（除/余），不经过任何浮点运算。
//
// 另一个要求是"非法输入要报错，不能静默取 0"：`--price abc` 若静默变成 0，
// 语义恰好是"不标价"，站长会以为价格存上了，而客户端显示「联系客服询价」。

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// maxPriceCents 是价格上限（分）：1000 万元。
//
// 不是业务规则，是防溢出的护栏：再大就会在 `元 * 100` 时把 int64 撑爆
// （或者前端显示成一长串没人能读的数字）。超过它直接报错，
// 而不是存一个看起来正常、算起来溢出的值。
const maxPriceCents int64 = 10_000_000_000

// ParsePriceYuan 把"元"的字符串转成"分"。
//
// 接受的写法：`0`、`9.9`、`9.90`、`0.01`、`1234`（整数元）。
// 拒绝：空串、负数、超过两位小数、非数字、科学计数法（`1e3` ——
// 它看起来像价格但不是，静默接受会让 `--price 1e3` 变成 ¥1000）。
//
// 返回值是分；出错时调用方必须把错误报给用户（**不能**退化成 0）。
func ParsePriceYuan(raw string) (int64, error) {
	text := strings.TrimSpace(raw)
	if text == "" {
		return 0, errors.New("价格不能为空（元，最多两位小数，如 9.9）")
	}

	// 负价格没有业务含义，而且往下走会被拼成一个奇怪的大数。
	if strings.HasPrefix(text, "-") {
		return 0, fmt.Errorf("价格不能为负：%q", raw)
	}

	// 先限长再解析：`strconv.ParseInt` 在超长数字上会报错，
	// 但错误信息对用户没用；这里给一句人话。
	if len(text) > 32 {
		return 0, fmt.Errorf("价格格式不正确：%q（元，最多两位小数，如 9.9）", raw)
	}

	yuanPart := text
	centsPart := ""

	if dot := strings.IndexByte(text, '.'); dot >= 0 {
		yuanPart = text[:dot]
		centsPart = text[dot+1:]

		if centsPart == "" {
			return 0, fmt.Errorf("价格格式不正确：%q（小数点后要有数字）", raw)
		}
		if len(centsPart) > 2 {
			return 0, fmt.Errorf("价格最多两位小数（分），收到 %q", raw)
		}

		for _, char := range centsPart {
			if char < '0' || char > '9' {
				return 0, fmt.Errorf("价格格式不正确：%q（只能是数字与一个小数点）", raw)
			}
		}

		// `9.9` 元是 90 分，不是 9 分 —— 少补这一位就是十倍的错。
		if len(centsPart) == 1 {
			centsPart += "0"
		}
	}

	// `.5` 这种写法（没有整数部分）当成 0.5，别让用户为了省事被拒。
	if yuanPart == "" {
		yuanPart = "0"
	}

	yuan, err := strconv.ParseInt(yuanPart, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("价格格式不正确：%q（只能是数字与一个小数点，如 9.9）", raw)
	}
	if yuan < 0 {
		return 0, fmt.Errorf("价格不能为负：%q", raw)
	}

	// 溢出检查放在乘法之前：乘完再看就晚了。
	if yuan > maxPriceCents/100 {
		return 0, fmt.Errorf("价格太大：%q（上限 %d 元）", raw, maxPriceCents/100)
	}

	cents := 0
	if centsPart != "" {
		parsed, err := strconv.ParseInt(centsPart, 10, 64)
		if err != nil {
			return 0, fmt.Errorf("价格格式不正确：%q", raw)
		}
		cents = int(parsed)
	}

	total := yuan*100 + int64(cents)
	if total > maxPriceCents {
		return 0, fmt.Errorf("价格太大：%q（上限 %d 元）", raw, maxPriceCents/100)
	}

	return total, nil
}

// FormatPriceYuan 把"分"格式化成"元"的字符串（给后台表单回填用）。
//
// 走整数除/余，不经过浮点：`990` → `9.9`、`1` → `0.01`、`0` → `0`。
// 保留能表达的最短形式（`9.90` 显示成 `9.9`），这样站长在输入框里
// 看到的与他当初填的是同一个数，而不是"我填 9.9，回显 9.90"那种疑惑。
func FormatPriceYuan(cents int64) string {
	if cents < 0 {
		// 理论上不会发生（写入前都校验过非负）。真出现了也按 0 显示，
		// 别把负号带进表单再被提交回来。
		return "0"
	}

	yuan := cents / 100
	remain := cents % 100

	switch {
	case remain == 0:
		return strconv.FormatInt(yuan, 10)
	case remain%10 == 0:
		return fmt.Sprintf("%d.%d", yuan, remain/10)
	default:
		return fmt.Sprintf("%d.%02d", yuan, remain)
	}
}
