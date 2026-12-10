// Package apidoc 是「接口文档」的唯一来源。
//
// ===========================================================================
// 为什么要有这个包
// ===========================================================================
// 同一份接口文档现在有两个展示面：
//
//   - 用户站 /docs/api（不需要登录，给要对接的人看）
//   - 后台 {admin_path}/api-docs（站长自己看）
//
// 两份页面各有各的样式与骨架，但**正文必须只有一份**。以前 api.md
// 是 embed 在 internal/web 里的，后台要展示就只能复制一份 —— 复制过的
// 文档迟早会分叉，而且是那种"用户照着后台的文档调，接口报错"的分叉。
//
// 所以正文搬到这里：谁要渲染都从这拿。改文档只改 api.md 一个文件。
//
// 顺带解决了另一个问题：后台的 CSP 是 script-src 'none'，页内目录不能靠
// 脚本生成（用户站那边是 docs.js 扫 DOM 拼的）。这里把章节标题解析出来，
// 后台直接用服务端生成的目录。
package apidoc

import (
	"embed"
	"html/template"
	"regexp"
	"strings"
	texttemplate "text/template"

	"github.com/cupzz/cncp-server/internal/markdown"
)

//go:embed api.md
var files embed.FS

// docTitle 是正文第一行的 H1。
//
// 两个展示面都自己画页面标题，所以渲染时要把这一行去掉 ——
// 留着的话页面上会出现"接口文档"两遍。
const docTitle = "# 接口文档\n"

var (
	// source 是未经模板替换的 Markdown 原文。
	source string
	// parsed 是把它当 text/template 解析出来的结果：文档里有 {{.BaseURL}}，
	// 这样 curl 示例永远是当前站点的真实地址。
	parsed *texttemplate.Template
)

// h2Pattern 匹配渲染后的二级标题，用来注入锚点 id。
var h2Pattern = regexp.MustCompile(`(?s)<h2>(.*?)</h2>`)

// htmlTagPattern 用来把标题里的标签去掉再算锚点。
var htmlTagPattern = regexp.MustCompile(`<[^>]*>`)

func init() {
	raw, err := files.ReadFile("api.md")
	if err != nil {
		panic("apidoc: 读取 api.md 失败：" + err.Error())
	}

	source = string(raw)

	parsed, err = texttemplate.New("api.md").Parse(source)
	if err != nil {
		panic("apidoc: 解析 api.md 失败：" + err.Error())
	}
}

// Data 是文档里可被替换的占位符。
type Data struct {
	// BaseURL 是站点对外地址，文档里的 curl 示例要用它。
	BaseURL string
	// MinClientVersion 是「适用客户端 ≥ x」那一行用的版本号。
	MinClientVersion string
}

// Section 是页内目录的一项。
type Section struct {
	// ID 是锚点（已经 slug 化，可以直接放进 id="" 与 href="#..."）。
	ID string
	// Text 是标题纯文本。
	Text string
}

// Markdown 返回替换过占位符的 Markdown 正文（供下载用）。
func Markdown(data Data) (string, error) {
	var body strings.Builder

	if err := parsed.Execute(&body, data); err != nil {
		return "", err
	}

	return body.String(), nil
}

// Source 返回未经替换的 Markdown 原文。
//
// 只给测试用：用来断言文档里确实提到了某些端点，而不受 baseURL 影响。
func Source() string { return source }

// Sections 返回二级标题组成的目录。
//
// 只收 `## `：三级标题（`### GET /api/v1/meta` 那种）太多太细，
// 放进侧边目录会变成一屏几十项的噪音。正文里它们照常有锚点。
func Sections() []Section {
	sections := make([]Section, 0, 12)

	for _, line := range strings.Split(source, "\n") {
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, "## ") {
			continue
		}

		text := strings.TrimSpace(strings.TrimPrefix(trimmed, "## "))
		if text == "" {
			continue
		}

		sections = append(sections, Section{ID: slugify(text), Text: text})
	}

	return sections
}

// HTML 把文档渲染成正文 HTML。
//
// 做三件事：
//  1. 去掉首个 H1（页面自己已经有标题）
//  2. 给每个 H2 注入 id，供页内目录跳转
//  3. 放行表格里的 `<br>`（作者手写的换行，渲染器会转义掉）
func HTML(data Data) template.HTML {
	text, err := Markdown(data)
	if err != nil {
		return template.HTML("<p>文档暂时无法显示。</p>")
	}

	text = strings.TrimPrefix(text, docTitle)

	rendered := markdown.Render(text)

	// 按顺序给 H2 补 id。顺序与 Sections() 一致 —— 两边都从 Markdown
	// 源里按行扫，所以第 i 个 <h2> 对应第 i 个 Section。
	sections := Sections()
	index := 0

	rendered = h2Pattern.ReplaceAllStringFunc(rendered, func(match string) string {
		if index >= len(sections) {
			return match
		}

		id := sections[index].ID
		index++

		return `<h2 id="` + template.HTMLEscapeString(id) + `">` +
			strings.TrimSuffix(strings.TrimPrefix(match, "<h2>"), "</h2>") + `</h2>`
	})

	// 只放行 <br>：文档是我们自己的，别的标签继续保持转义。
	rendered = strings.ReplaceAll(rendered, "&lt;br&gt;", "<br>")

	return template.HTML(rendered)
}

// slugify 把标题转成锚点。
//
// 规则与用户站 assets/.../docs.js 的 slugOf() 保持一致，这样同一份文档
// 在两个页面上的锚点相同 —— 从后台复制的 `#客户端协议-api-v1` 贴到
// 用户站也能跳。中文原样保留（浏览器会自己编码），只把空白和标点归一。
func slugify(text string) string {
	text = htmlTagPattern.ReplaceAllString(text, "")
	text = strings.ToLower(strings.TrimSpace(text))

	var builder strings.Builder

	lastDash := false

	for _, r := range text {
		switch {
		case r == ' ' || r == '\t' || r == '\n' || r == '\r':
			if !lastDash && builder.Len() > 0 {
				builder.WriteByte('-')
				lastDash = true
			}
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			builder.WriteRune(r)
			lastDash = false
		case r > 0x7f:
			// 中文、全角标点：保留原样
			builder.WriteRune(r)
			lastDash = false
		default:
			// 其余 ASCII 标点（/ : . , 等）统一成一个短横线
			if !lastDash && builder.Len() > 0 {
				builder.WriteByte('-')
				lastDash = true
			}
		}
	}

	return strings.Trim(builder.String(), "-")
}
