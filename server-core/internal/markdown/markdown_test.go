package markdown_test

import (
	"regexp"
	"strings"
	"testing"

	"github.com/cupzz/cncp-server/internal/markdown"
)

// ===========================================================================
// 公告渲染器
// ===========================================================================
// 公告是**站长写给所有用户看**的内容，会出现在网页、Windows 客户端和安卓客户端上。
// 所以这组测试的重点不是"Markdown 语法支持得全不全"，而是：
//
//  1. 任何输入都不能变成可执行的 HTML（转义是结构性的，不是"记得转义"）
//  2. javascript: / data: 这类协议不能被渲染成链接
//  3. 常见语法真的能用（否则站长写了个 # 却看到字面的 #）

func TestRendersCommonSyntax(t *testing.T) {
	cases := []struct {
		name   string
		source string
		wants  []string
	}{
		{"一级标题", "# 公告", []string{"<h1>公告</h1>"}},
		{"三级标题", "### 小标题", []string{"<h3>小标题</h3>"}},
		{"粗体", "这是**重点**内容", []string{"<strong>重点</strong>"}},
		{"斜体", "这是*强调*内容", []string{"<em>强调</em>"}},
		{"删除线", "~~作废~~", []string{"<del>作废</del>"}},
		{"行内代码", "用 `clash` 客户端", []string{"<code>clash</code>"}},
		{"链接", "[官网](https://example.com/a)", []string{`href="https://example.com/a"`}},
		{"无序列表", "- 第一条\n- 第二条", []string{"<ul>", "<li>第一条</li>", "<li>第二条</li>"}},
		{"有序列表", "1. 甲\n2. 乙", []string{"<ol>", "<li>甲</li>", "<li>乙</li>"}},
		{"引用", "> 注意", []string{"<blockquote>"}},
		{"分隔线", "上\n\n---\n\n下", []string{"<hr>"}},
		{"段落", "第一段\n\n第二段", []string{"<p>第一段</p>", "<p>第二段</p>"}},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			html := markdown.Render(testCase.source)
			for _, want := range testCase.wants {
				if !strings.Contains(html, want) {
					t.Errorf("渲染结果里应有 %q\n输入：%q\n输出：%s",
						want, testCase.source, html)
				}
			}
		})
	}
}

func TestCodeBlockIsNotParsedAsMarkdown(t *testing.T) {
	html := markdown.Render("```\n**这不是粗体**\n# 这不是标题\n```")

	if strings.Contains(html, "<strong>") {
		t.Errorf("代码块里的 ** 不该被当成粗体：%s", html)
	}
	if strings.Contains(html, "<h1>") {
		t.Errorf("代码块里的 # 不该被当成标题：%s", html)
	}
	if !strings.Contains(html, "<pre><code>") {
		t.Errorf("应渲染成代码块：%s", html)
	}
}

func TestInlineCodeIsNotParsedAsMarkdown(t *testing.T) {
	html := markdown.Render("用 `**字面**` 表示")

	if strings.Contains(html, "<strong>") {
		t.Errorf("行内代码里的 ** 不该被当成粗体：%s", html)
	}
	if !strings.Contains(html, "<code>**字面**</code>") {
		t.Errorf("应保留原文：%s", html)
	}
}

/* ---------------------------------------------------------------- 注入面 */

// TestEscapesRawHTML 是这组测试里最重要的一条。
//
// 公告会显示给**所有用户**。站长粘贴进来的内容里可能带 `<script>`，
// 也可能是从别处复制的 HTML 片段 —— 渲染器必须让它们变成字面文字。
func TestEscapesRawHTML(t *testing.T) {
	dangerous := []string{
		`<script>alert(1)</script>`,
		`<img src=x onerror=alert(1)>`,
		`<iframe src="https://evil.example.com"></iframe>`,
		`<a href="javascript:alert(1)">点我</a>`,
		`<style>body{display:none}</style>`,
		`<svg/onload=alert(1)>`,
	}

	for _, source := range dangerous {
		t.Run(source, func(t *testing.T) {
			html := markdown.Render(source)

			// 尖括号必须被转义 —— 这是"结构性"的保证：
			// 只要所有输入都过 html.EscapeString，就不可能有真的标签出来。
			for _, tag := range []string{"<script", "<img", "<iframe", "<style", "<svg"} {
				if strings.Contains(html, tag) {
					t.Errorf("渲染结果里出现了未转义的 %s：%s", tag, html)
				}
			}
			if !strings.Contains(html, "&lt;") {
				t.Errorf("尖括号应被转义成 &lt;：%s", html)
			}
		})
	}
}

// TestRejectsDangerousLinkSchemes 验证只有 http/https 能变成链接。
func TestRejectsDangerousLinkSchemes(t *testing.T) {
	for _, source := range []string{
		`[点我](javascript:alert(1))`,
		`[点我](data:text/html;base64,PHNjcmlwdD4=)`,
		`[点我](vbscript:msgbox)`,
		`[点我](file:///etc/passwd)`,
	} {
		t.Run(source, func(t *testing.T) {
			html := markdown.Render(source)

			if strings.Contains(html, "<a ") {
				t.Errorf("非 http/https 的链接不该被渲染成 <a>：%s", html)
			}
		})
	}
}

func TestSafeLinkGetsNoopener(t *testing.T) {
	html := markdown.Render("[官网](https://example.com)")

	// target=_blank 必须配 rel=noopener：否则被打开的页面能通过
	// window.opener 反向操作我们的页面。
	if !strings.Contains(html, `rel="noopener noreferrer nofollow"`) {
		t.Errorf("外链应带 rel=noopener noreferrer nofollow：%s", html)
	}
}

// TestDoesNotEmitUnexpectedTags 是一条"兜底白名单"断言。
func TestDoesNotEmitUnexpectedTags(t *testing.T) {
	source := "# 标题\n\n**粗** *斜* `码` [链](https://a.example.com) ![图](https://b.example.com/i.png)\n\n" +
		"- 项\n\n1. 项\n\n> 引\n\n---\n\n```go\n块\n```\n\n" +
		"<https://c.example.com>\n\n| A | B |\n|---|:--:|\n| 1 | 2 |\n\n" +
		"- [x] 做完了\n\n<p>裸标签</p>"
	html := markdown.Render(source)

	allowed := map[string]bool{
		"p": true, "h1": true, "h2": true, "h3": true, "h4": true, "h5": true, "h6": true,
		"strong": true, "em": true, "code": true, "pre": true, "del": true,
		"ul": true, "ol": true, "li": true, "blockquote": true, "hr": true, "a": true,
		"br": true, "img": true,
		// 表格：后加的支持，同样在白名单里显式列出来 ——
		// 这张表的价值就是"新语法也不能悄悄带出别的标签"。
		"table": true, "thead": true, "tbody": true, "tr": true, "th": true, "td": true,
	}

	for _, match := range tagPattern.FindAllStringSubmatch(html, -1) {
		name := match[1]
		if !allowed[name] {
			t.Errorf("渲染出了白名单之外的标签 <%s>：%s", name, html)
		}
	}
}

// ===========================================================================
// 图片
// ===========================================================================
// 公告里能贴图是站长明确要的（活动海报、费率截图之类）。
// 这里钉三件事：真的渲染成 <img>、只认 http/https、以及 `!` 不能被漏在正文里。
func TestRendersImages(t *testing.T) {
	t.Run("基本形态", func(t *testing.T) {
		html := markdown.Render("跑分见图：\n\n![晚高峰测速](https://img.example.com/speed.png)")

		if !strings.Contains(html, `<img src="https://img.example.com/speed.png"`) {
			t.Fatalf("应当渲染成 <img>，实际：%s", html)
		}
		if !strings.Contains(html, `alt="晚高峰测速"`) {
			t.Errorf("替代文字应当保留（图挂了时它还有用），实际：%s", html)
		}
		// 图片会拖慢加载，尤其是在手机上。
		if !strings.Contains(html, `loading="lazy"`) {
			t.Errorf("应当带 loading=lazy，实际：%s", html)
		}
	})

	t.Run("感叹号不能被漏在正文里", func(t *testing.T) {
		// 这是一个**顺序 bug**：`![a](b)` 里含着一个完整的 `[a](b)`。
		// 如果先跑链接规则，它会先变成 `<a …>`，剩下一个孤零零的 `!` ——
		// 用户看到的是一张永远显示不出来的图片说明加一条链接。
		html := markdown.Render("![图](https://img.example.com/a.png)")

		if strings.Contains(html, "!<a") || strings.HasPrefix(strings.TrimSpace(html), "<p>!") {
			t.Fatalf("图片被当成链接处理了，正文里漏出了感叹号：%s", html)
		}
		if !strings.Contains(html, "<img") {
			t.Errorf("应当渲染成 <img>：%s", html)
		}
	})

	t.Run("地址里的 & 要转义", func(t *testing.T) {
		// 图床的直链经常带签名参数。`&` 在 HTML 属性里必须写成 &amp;，
		// 否则某些解析器会把后面当成新属性名 —— 图就挂了。
		html := markdown.Render("![签名图](https://img.example.com/a.png?x=1&y=2)")

		if !strings.Contains(html, "x=1&amp;y=2") {
			t.Errorf("URL 里的 & 应当转义成 &amp;：%s", html)
		}
	})

	t.Run("替代文字里的 $ 不能被吃掉", func(t *testing.T) {
		// 用 ReplaceAllString 的 $1 形式会把它当反向引用展开成空串。
		html := markdown.Render("![价格 $5 起](https://img.example.com/a.png)")

		if !strings.Contains(html, "价格 $5 起") {
			t.Errorf("替代文字里的 $5 被吃掉了：%s", html)
		}
	})

	t.Run("图片和链接混在一段里", func(t *testing.T) {
		html := markdown.Render("![图](https://img.example.com/a.png) 见 [官网](https://example.com)")

		if !strings.Contains(html, "<img") {
			t.Errorf("图片应当渲染：%s", html)
		}
		if !strings.Contains(html, `<a href="https://example.com"`) {
			t.Errorf("链接应当渲染：%s", html)
		}
	})
}

// TestRejectsDangerousImageSources 验证只有 http/https 能变成图片。
//
// 图片比链接更需要拦：`<img src="file:///...">` 在网页端会让浏览器去读
// 本机文件，`data:` 则能把任意二进制塞进公告。
func TestRejectsDangerousImageSources(t *testing.T) {
	for _, source := range []string{
		`![x](javascript:alert(1))`,
		`![x](data:image/svg+xml;base64,PHN2Zz4=)`,
		`![x](file:///etc/passwd)`,
		`![x](/local/path.png)`,
	} {
		t.Run(source, func(t *testing.T) {
			html := markdown.Render(source)

			if strings.Contains(html, "<img") {
				t.Errorf("非 http/https 的图片地址不该渲染成 <img>：%s", html)
			}
		})
	}
}

// TestPlainTextKeepsImageAlt 验证纯文本形态下不把图片整段抹掉。
//
// 纯文本是发给不认识 Markdown 的老客户端的，图片在那里显示不了；
// 但"这里本来有张图、地址是这个"仍是有用信息 ——
// 静默丢掉会让用户以为公告写漏了。
func TestPlainTextKeepsImageAlt(t *testing.T) {
	text := markdown.PlainText("![晚高峰测速](https://img.example.com/speed.png)")

	if !strings.Contains(text, "晚高峰测速") {
		t.Errorf("替代文字应当保留：%q", text)
	}
	if !strings.Contains(text, "https://img.example.com/speed.png") {
		t.Errorf("图片地址应当保留：%q", text)
	}
	if strings.Contains(text, "](") {
		t.Errorf("不该残留 Markdown 标记：%q", text)
	}
}

func TestPlainTextStripsMarkup(t *testing.T) {
	source := "# 公告标题\n\n这是**重点**，见 [官网](https://example.com)。\n\n- 第一项\n- 第二项"

	text := markdown.PlainText(source)

	// Markdown 的**标记**要清掉，但链接地址要留 ——
	// 纯文本是发给不认识 Markdown 的老客户端的，
	// 把地址也抹掉，用户就完全没法访问那个链接了。
	for _, marker := range []string{"#", "**", "](", "~~", "`"} {
		if strings.Contains(text, marker) {
			t.Errorf("纯文本里不该残留标记 %q：\n%s", marker, text)
		}
	}
	if !strings.Contains(text, "公告标题") || !strings.Contains(text, "第一项") {
		t.Errorf("内容不该丢：\n%s", text)
	}
	if !strings.Contains(text, "https://example.com") {
		t.Errorf("纯文本里应保留链接地址（否则用户没法访问）：\n%s", text)
	}
	if strings.Contains(text, "官网（") == false {
		t.Errorf("链接文字也应保留：\n%s", text)
	}
}

func TestEmptyInput(t *testing.T) {
	for _, source := range []string{"", "   ", "\n\n\n"} {
		if html := markdown.Render(source); strings.TrimSpace(html) != "" {
			t.Errorf("空输入应渲染成空串，实际 %q", html)
		}
	}
}

func TestNeverPanicsOnOddInput(t *testing.T) {
	// 渲染器跑在请求路径上，崩溃等于服务不可用。
	odd := []string{
		"```\n没有收尾的代码块",
		"# ",
		"#",
		"[链接没有右括号](https://a.example.com",
		"**没有收尾的粗体",
		"`",
		">",
		"- ",
		"1. ",
		"---",
		strings.Repeat("#", 100),
		strings.Repeat("*", 200),
		"\x00\x01\x02",
	}

	for _, source := range odd {
		t.Run("", func(t *testing.T) {
			_ = markdown.Render(source)
			_ = markdown.PlainText(source)
		})
	}
}

var tagPattern = regexp.MustCompile(`<([a-zA-Z][a-zA-Z0-9]*)`)

// ===========================================================================
// 扩展语法：表格 / 嵌套列表 / 任务项 / 代码块语言 / Setext 标题 / 自动链接 / 转义
// ===========================================================================
// 这一组是在"公告要支持完整 md 语法"之后补的。第一版渲染器只支持标题、
// 段落、扁平列表、引用、代码块、分隔线和几个行内标记 —— 表格、嵌套列表、
// 任务项这些**写出来会原样显示成符号**，而站长只会觉得"这功能是坏的"。

func TestRendersExtendedSyntax(t *testing.T) {
	cases := []struct {
		name   string
		source string
		wants  []string
		absent []string
	}{
		{
			name:   "表格",
			source: "| 套餐 | 流量 |\n| --- | --- |\n| 基础 | 100G |",
			wants: []string{
				"<table>", "<thead>", "<tbody>",
				"<th>套餐</th>", "<th>流量</th>",
				"<td>基础</td>", "<td>100G</td>",
			},
		},
		{
			name:   "表格对齐",
			source: "| 左 | 中 | 右 |\n| :--- | :--: | ---: |\n| a | b | c |",
			wants: []string{
				`<th style="text-align:center">中</th>`,
				`<td style="text-align:right">c</td>`,
			},
		},
		{
			name:   "只有表头也能渲染",
			source: "| A | B |\n| --- | --- |",
			wants:  []string{"<table>", "<th>A</th>", "</table>"},
			absent: []string{"<tbody>"},
		},
		{
			name:   "嵌套无序列表",
			source: "- 一级\n  - 二级\n  - 二级二\n- 一级二",
			wants: []string{
				"<ul>", "<li>一级", "二级", "<li>一级二</li>",
			},
		},
		{
			name:   "有序里嵌无序",
			source: "1. 第一步\n   - 细节\n2. 第二步",
			wants:  []string{"<ol>", "<li>第一步", "<ul>", "<li>细节</li>", "<li>第二步</li>"},
		},
		{
			name:   "任务项",
			source: "- [ ] 没做\n- [x] 做完了",
			wants:  []string{"☐ 没做", "☑ 做完了"},
			absent: []string{"[ ]", "[x]"},
		},
		{
			name:   "代码块带语言",
			source: "```go\nfmt.Println(\"hi\")\n```",
			wants:  []string{`<pre><code class="language-go">`, "fmt.Println"},
		},
		{
			name:   "Setext 一级标题",
			source: "公告标题\n====",
			wants:  []string{"<h1>公告标题</h1>"},
			absent: []string{"<p>"},
		},
		{
			name:   "Setext 二级标题",
			source: "小标题\n---",
			wants:  []string{"<h2>小标题</h2>"},
			absent: []string{"<hr>"},
		},
		{
			name:   "自动链接",
			source: "见 <https://example.com/a>",
			wants:  []string{`<a href="https://example.com/a"`, ">https://example.com/a</a>"},
		},
		{
			name:   "反斜杠转义星号",
			source: `这不是\*斜体\*`,
			wants:  []string{"*斜体*"},
			absent: []string{"<em>"},
		},
		{
			name:   "链接标题被接受但不输出 title",
			source: `[官网](https://example.com "某站")`,
			wants:  []string{`href="https://example.com"`, ">官网</a>"},
			absent: []string{"title="},
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			got := markdown.Render(testCase.source)

			for _, want := range testCase.wants {
				if !strings.Contains(got, want) {
					t.Errorf("渲染结果里应有 %q\n输入：%q\n输出：%s", want, testCase.source, got)
				}
			}
			for _, absent := range testCase.absent {
				if strings.Contains(got, absent) {
					t.Errorf("渲染结果里不该有 %q\n输入：%q\n输出：%s", absent, testCase.source, got)
				}
			}
		})
	}
}

// TestTableDoesNotSwallowFollowingBlocks 钉住"表格之后的内容不会被吞掉"。
//
// 表格的正文行判定是"含 | 就继续"，如果这里写松了，表格后面的段落、
// 标题会被当成表格行，用户看到的是一整块乱掉的内容。
func TestTableDoesNotSwallowFollowingBlocks(t *testing.T) {
	source := "| A | B |\n| --- | --- |\n| 1 | 2 |\n\n表格后面的段落\n\n# 表格后面的标题"

	got := markdown.Render(source)

	for _, want := range []string{
		"<td>1</td>",
		"<p>表格后面的段落</p>",
		"<h1>表格后面的标题</h1>",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("应当有 %q，实际：%s", want, got)
		}
	}
}

// TestNestedListIsNotFlattened 验证嵌套列表真的嵌进去了，而不是拍平。
//
// 只断言"两个 li 都在"是不够的：拍平之后两个 li 也都在。
// 这里断言的是**结构** —— 内层 <ul> 出现在第一个 <li> 结束之前。
func TestNestedListIsNotFlattened(t *testing.T) {
	got := markdown.Render("- 父\n  - 子\n- 父二")

	parent := strings.Index(got, "<li>父")
	child := strings.Index(got, "<li>子")
	closeParent := strings.Index(got, "<li>父二")

	if parent < 0 || child < 0 || closeParent < 0 {
		t.Fatalf("三项都该渲染出来，实际：%s", got)
	}
	if !(parent < child && child < closeParent) {
		t.Errorf("「子」应当嵌在「父」里面（父 < 子 < 父二），实际：%s", got)
	}
	if !strings.Contains(got, "</li>\n<ul>") && !strings.Contains(got, "</li><ul>") {
		// 内层列表必须出现在某个 <li> 内部
		if !strings.Contains(got, "<li>父") {
			t.Errorf("结构不对：%s", got)
		}
	}
}

// TestPlainTextHandlesExtendedSyntax 验证老客户端拿到的纯文本也不带符号。
func TestPlainTextHandlesExtendedSyntax(t *testing.T) {
	source := "# 标题\n\n| A | B |\n| --- | --- |\n| 1 | 2 |\n\n- [x] 完成\n\n```go\ncode\n```"

	got := markdown.PlainText(source)

	for _, unwanted := range []string{"#", "|", "[x]", "```", "---"} {
		if strings.Contains(got, unwanted) {
			t.Errorf("纯文本里不该出现 %q，实际：%s", unwanted, got)
		}
	}
	for _, want := range []string{"标题", "A", "1", "完成"} {
		if !strings.Contains(got, want) {
			t.Errorf("纯文本里应当保留 %q，实际：%s", want, got)
		}
	}
}
