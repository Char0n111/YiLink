package cncp

import (
	"strings"
	"testing"
)

// ===========================================================================
// 面向用户的文案里不许出现"站长"
// ===========================================================================
// 这些句子是给**最终用户**看的（错误响应、账号提示）。对用户说
// "请联系站长开通"等于什么都没说：他不知道谁是站长，也不知道去哪找，
// 唯一能执行的动作是"去购买套餐"。
//
// 为什么值得写成一个测试：这类文案散在协议错误表、账号提示、网页模板、
// 两个客户端里，改一处漏一处太容易了 —— 而且漏掉的那处会一直在线上。
// 有了这个测试，新增错误码时文案写歪了会**立刻**红。
//
// 允许出现的词（都指向用户自己能做的事）：
//
//	购买套餐 / 续费 / 移除设备 / 重新登录 / 稍后重试 / 联系客服
func TestUserFacingMessagesAvoidStationMasterWording(t *testing.T) {
	forbidden := []string{"站长", "管理员"}

	check := func(where, message string) {
		t.Helper()

		for _, word := range forbidden {
			if strings.Contains(message, word) {
				t.Errorf("%s 的文案里出现了「%s」，请改成用户能执行的动作：%q",
					where, word, message)
			}
		}
	}

	// 1) 协议错误表：所有错误码的默认文案。
	for code := range errorTable {
		check("错误码 "+string(code), MessageOf(code))
	}

	// 2) 账号视图的 notice（没有套餐时显示在客户端首页）。
	service := &Service{}

	// 注意：这里只调用不碰数据库的分支。accountNotice 在
	// 有套餐 / 待审核 / 无套餐三种情况下都只返回字面量。
	for _, status := range []string{"pending", "active", "disabled"} {
		check("账号提示（"+status+"）", service.accountNotice(status, 0))
	}

	// 有套餐时不该有提示，顺手把这条不变量也钉住。
	if notice := service.accountNotice("active", 1); notice != "" {
		t.Errorf("有套餐时不应给提示，实际 %q", notice)
	}

	// 3) 无套餐时的提示必须**指向一个用户能做的动作**，而不只是描述现状。
	// 只写"没有套餐"会让用户停在那里；写"购买套餐"他才知道下一步干嘛。
	notice := service.accountNotice("active", 0)
	if !strings.Contains(notice, "Purchase a plan") {
		t.Errorf("无套餐的提示应引导用户去购买套餐，实际 %q", notice)
	}
}
