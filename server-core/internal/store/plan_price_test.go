package store_test

import (
	"strings"
	"testing"

	"github.com/cupzz/cncp-server/internal/store"
)

// ===========================================================================
// 价格（元 → 分）的换算
// ===========================================================================
// 契约（docs/套餐页-服务端套餐目录.md）：管理端填**元**（最多两位小数），
// 落库与下发给客户端的是**分**。
//
// 这里必须逐个钉死，因为换算错了**不会报错**：
//   · 少乘 100 → 站长填 9.9 元，客户端显示 9 分（¥0.09）
//   · 用了浮点乘法 → 9.9 * 100 = 989.999…，取整后是 989 分（¥9.89，少一分）
//   · 非法输入静默取 0 → 0 分的语义是"不标价"，站长以为存上了

func TestParsePriceYuanAcceptsTheDocumentedForms(t *testing.T) {
	cases := map[string]int64{
		"9.9":   990, // 一位小数要补成两位：9.9 元 = 990 分，不是 99 分
		"9.90":  990,
		"0.01":  1, // 最小可标价
		"0":     0, // 不标价
		"0.00":  0,
		"10":    1000, // 整数元
		" .5 ":  50,   // 首尾空白要容忍（粘贴时常带空格），没有整数部分按 0 算
		"100.5": 10050,
		"1999":  199900,
	}

	for raw, want := range cases {
		got, err := store.ParsePriceYuan(raw)
		if err != nil {
			t.Errorf("ParsePriceYuan(%q) 不该报错：%v", raw, err)

			continue
		}
		if got != want {
			t.Errorf("ParsePriceYuan(%q) = %d 分，期望 %d 分", raw, got, want)
		}
	}
}

func TestParsePriceYuanRejectsInvalidInput(t *testing.T) {
	// 每一条都必须**报错**，不能退化成 0。
	for _, raw := range []string{
		"",       // 空：没有价格这个意思，但也不能当成"不标价"悄悄存 0
		"   ",    // 只有空白
		"abc",    // 非数字
		"9.999",  // 超过两位小数（分以下没有单位）
		"9.",     // 小数点后没有数字
		"-1",     // 负价格
		"-0.01",  // 负价格
		"1e3",    // 科学计数法：看起来像 1000 元，但没人会这么填
		"9,9",    // 中文输入法常见的逗号
		"￥9.9",   // 带货币符号
		"9.9.9",  // 两个小数点
		"1 000",  // 中间带空格
		"１",      // 全角数字
		"999999999999999999999999999999", // 溢出/超长
	} {
		if _, err := store.ParsePriceYuan(raw); err == nil {
			t.Errorf("ParsePriceYuan(%q) 应当报错，但它静默接受了（会被当成价格或 0）", raw)
		}
	}
}

func TestFormatPriceYuanUsesTheShortestForm(t *testing.T) {
	cases := map[int64]string{
		990:  "9.9",
		1:    "0.01",
		0:    "0",
		100:  "1",
		1234: "12.34",
		1000: "10",
		50:   "0.5",
		105:  "1.05",
	}

	for cents, want := range cases {
		if got := store.FormatPriceYuan(cents); got != want {
			t.Errorf("FormatPriceYuan(%d) = %q，期望 %q", cents, got, want)
		}
	}
}

// TestPriceRoundTrip 保证"后台回填 → 原样保存"不会悄悄改价。
//
// 这一条对应一个真实的使用路径：站长点开编辑页（回填的是 FormatPriceYuan
// 的结果），什么都没改就点保存。如果格式化带上了多余的小数位
// （9.9 显示成 9.90、或更糟的 9.900000000000001），
// 站长一保存价格就变了。
func TestPriceRoundTrip(t *testing.T) {
	for _, cents := range []int64{0, 1, 9, 10, 50, 99, 100, 990, 999, 1234, 199900, 100000000} {
		text := store.FormatPriceYuan(cents)
		if strings.HasPrefix(text, "-") {
			t.Fatalf("%d 分格式化出了负数：%q", cents, text)
		}

		back, err := store.ParsePriceYuan(text)
		if err != nil {
			t.Fatalf("%d 分格式化成的 %q 无法再解析：%v", cents, text, err)
		}
		if back != cents {
			t.Errorf("%d 分 → %q → %d 分，回填后价格变了", cents, text, back)
		}
	}
}
