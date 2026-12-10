// Package markdown 是一个**自己写的** Markdown 渲染器。
//
// ===========================================================================
// 为什么不引第三方库
// ===========================================================================
// 这里渲染的是**站长自己写的公告**，会被塞进网页、Windows 客户端与安卓客户端。
// 两个理由让我们自己写：
//
//  1. **安全面**。完整的 Markdown 实现支持内联 HTML、脚注、图片 data URI、
//     自定义协议链接等等 —— 每一项都是注入面。公告是站长写的（可信），
//     但"可信的内容"仍然可能被复制粘贴进来的东西带上脚本，
//     而公告会显示给**所有用户**。这个实现一开始就把 HTML 全部转义，
//     链接只允许 http/https，从结构上就没有注入面。
//
//  2. **依赖面**。整个服务端目前只依赖 stdlib + x/crypto + 纯 Go 的 sqlite
//     驱动，交叉编译成静态单文件二进制是这个项目的一条硬约束。
//     为了几行公告引一个 Markdown 库不值得。
//
// ===========================================================================
// 支持的语法
// ===========================================================================
//
//	# 一级标题 … ###### 六级标题        一级标题下面一行 ===  （Setext）
//	**粗体**  *斜体*  `行内代码`  ~~删除线~~
//	[文字](https://链接)  [文字](https://链接 "标题")
//	![图片说明](https://图片地址)
//	<https://自动链接>
//	- 无序列表   1. 有序列表   缩进两级以上 = 嵌套
//	- [ ] 任务项   - [x] 已完成的任务项
//	> 引用（> > 可以嵌套）
//	---            分隔线
//	```语言 代码块```   围栏后面写语言，网页端会带上高亮用的 class
//	| 表头 | 表头 |     表格（第二行 |---|:--:| 决定对齐）
//	| 单元格 | 单元格 |
//	\* 反斜杠转义
//
// 空行分段。段内的单个换行按 Markdown 惯例**当作空格**（软换行），
// 想强制换行就在行尾留两个空格 —— 这一点和标准 Markdown 一致。
//
// ⚠️ **不支持的**（有意）：
//   - 内联 HTML。所有 HTML 都被转义，写 `<div>` 只会看到字面的 `<div>`。
//   - 脚注、定义列表、数学公式、mermaid 之类。
//   - 四空格缩进代码块。缩进已经被"嵌套列表"占用了，围栏代码块是更明确的写法。
//
// ===========================================================================
// 关于图片
// ===========================================================================
// 只允许 http/https 的图片地址，**不认** data: 与本地文件路径 ——
// 前者能把任意二进制塞进公告，后者会去读用户机器上的文件。
//
// ⚠️ 放图会让用户的 IP 暴露给那个图床。这是"公告里能贴图"必然的代价，
// 站长贴图时应该用自己控制的地址。网页端还多一层：CSP 只放开了
// img-src，脚本与其它外部资源仍然一律禁止。
//
// ===========================================================================
// 任务项为什么用 ☐ / ☑ 而不是 <input type="checkbox">
// ===========================================================================
// 公告会同时显示在网页、Windows 客户端和安卓客户端上。安卓那边用的是
// 系统自带的 `Html.fromHtml`，它的标签白名单里**没有 input** —— 发过去的
// 话复选框会直接消失，只剩一个空格。用两个字符代替，三端都能正常显示，
// 而且少一个标签就少一分注入面。
package markdown

import (
	"fmt"
	"html"
	"regexp"
	"strings"
)

// Render 把 Markdown 渲染成 HTML。
//
// 输出**只包含**下面这些标签，且所有文本都经过转义：
//
//	p h1-h6 strong em code pre del ul ol li blockquote hr a img br
//	table thead tbody tr th td
//
// 调用方仍然应该把它放进一个受控容器里（网页端的 CSP 已经禁掉了除图片
// 以外的全部外链资源）。
func Render(source string) string {
	return string(RenderBytes(source))
}

// RenderBytes 与 Render 相同，返回字节切片（方便直接塞进模板或 JSON）。
func RenderBytes(source string) []byte {
	var out strings.Builder

	renderBlocks(&out, normalizeLines(source))

	return []byte(out.String())
}

// normalizeLines 统一换行并切行。
func normalizeLines(source string) []string {
	normalized := strings.ReplaceAll(source, "\r\n", "\n")
	normalized = strings.ReplaceAll(normalized, "\r", "\n")

	return strings.Split(normalized, "\n")
}

/* ------------------------------------------------------------------ 块级 */

func renderBlocks(out *strings.Builder, lines []string) {
	index := 0

	for index < len(lines) {
		trimmed := strings.TrimSpace(lines[index])

		// ---- 空行 ----
		if trimmed == "" {
			index++

			continue
		}

		// ---- 围栏代码块 ----
		if fence, ok := parseFence(trimmed); ok {
			index++

			var code []string
			for index < len(lines) && !strings.HasPrefix(strings.TrimSpace(lines[index]), "```") {
				code = append(code, lines[index])
				index++
			}
			index++ // 跳过收尾的 ```

			writeCodeBlock(out, fence, code)

			continue
		}

		// ---- 分隔线 ----
		//
		// 必须在列表之前：`- - -` 与 `* * *` 既是"分隔线"也长得像列表项。
		if isHorizontalRule(trimmed) {
			out.WriteString("<hr>\n")
			index++

			continue
		}

		// ---- ATX 标题 ----
		if level, text, ok := parseHeading(trimmed); ok {
			fmt.Fprintf(out, "<h%d>%s</h%d>\n", level, renderInline(text), level)
			index++

			continue
		}

		// ---- 表格 ----
		if isTableStart(lines, index) {
			index = renderTable(out, lines, index)

			continue
		}

		// ---- 引用 ----
		if strings.HasPrefix(trimmed, ">") {
			var quoted []string
			for index < len(lines) {
				candidate := strings.TrimSpace(lines[index])
				if !strings.HasPrefix(candidate, ">") {
					break
				}
				quoted = append(quoted, strings.TrimSpace(strings.TrimPrefix(candidate, ">")))
				index++
			}

			out.WriteString("<blockquote>")
			// 引用内部再整体渲染一次：多段引用、嵌套 `> >` 都由此自然支持。
			out.WriteString(Render(strings.Join(quoted, "\n\n")))
			out.WriteString("</blockquote>\n")

			continue
		}

		// ---- 列表（含嵌套与任务项）----
		if _, ok := parseListItem(lines[index]); ok {
			items, next := collectListItems(lines, index)
			writeListNodes(out, buildListTree(items))
			index = next

			continue
		}

		// ---- 段落 ----
		index = renderParagraph(out, lines, index)
	}
}

// writeCodeBlock 输出围栏代码块。
//
// 语言标识只作为 class 发出（`language-go`），**不做语法高亮** ——
// 高亮是纯展示，各端自己决定要不要用；而 class 名经过转义，
// 拼不出别的属性来。
func writeCodeBlock(out *strings.Builder, language string, code []string) {
	out.WriteString("<pre><code")
	if language != "" {
		out.WriteString(` class="language-` + html.EscapeString(language) + `"`)
	}
	out.WriteString(">")
	out.WriteString(html.EscapeString(strings.Join(code, "\n")))
	out.WriteString("</code></pre>\n")
}

// parseFence 解析围栏开始行，返回语言标识（可能为空）。
func parseFence(trimmed string) (string, bool) {
	if !strings.HasPrefix(trimmed, "```") {
		return "", false
	}

	language := strings.TrimSpace(strings.TrimPrefix(trimmed, "```"))
	// 只取第一个词，防止有人写 ```go foo bar 拼出奇怪的东西
	if fields := strings.Fields(language); len(fields) > 0 {
		language = fields[0]
	} else {
		language = ""
	}

	// 语言里只允许字母数字和 # + - . _（C++ / C# / objective-c 之类）
	for _, char := range language {
		switch {
		case char >= 'a' && char <= 'z',
			char >= 'A' && char <= 'Z',
			char >= '0' && char <= '9',
			char == '#', char == '+', char == '-', char == '.', char == '_':
		default:
			return "", true
		}
	}

	return language, true
}

// renderParagraph 渲染一个段落，返回下一行的下标。
//
// Setext 标题（下一行是 === 或 ---）也在这里处理：它长得就是一个段落
// 接一行下划线，放在段落逻辑里判断最自然。
func renderParagraph(out *strings.Builder, lines []string, index int) int {
	var paragraph []string

	for index < len(lines) {
		candidate := lines[index]
		candidateTrimmed := strings.TrimSpace(candidate)

		// Setext 标题：段落只有一行，且下一行整行都是 = 或 -
		if len(paragraph) == 1 {
			if level, ok := parseSetext(candidateTrimmed); ok {
				fmt.Fprintf(out, "<h%d>%s</h%d>\n", level, renderInline(paragraph[0]), level)

				return index + 1
			}
		}

		if candidateTrimmed == "" || isBlockStart(candidateTrimmed) {
			break
		}

		// 行尾两个空格 = 强制换行（Markdown 的约定）。
		if strings.HasSuffix(candidate, "  ") && len(paragraph) > 0 {
			paragraph[len(paragraph)-1] += "<br>"
		}

		paragraph = append(paragraph, strings.TrimSpace(candidate))
		index++
	}

	if len(paragraph) == 0 {
		// 理论上到不了这里（调用方已经排除了空行与块起始行），
		// 但真到了也必须往前走，否则外层循环会原地死转。
		return index + 1
	}

	out.WriteString("<p>")
	out.WriteString(renderInline(strings.Join(paragraph, " ")))
	out.WriteString("</p>\n")

	return index
}

// parseSetext 识别 `===` / `---` 形态的标题下划线。
func parseSetext(trimmed string) (int, bool) {
	if trimmed == "" {
		return 0, false
	}

	first := trimmed[0]
	if first != '=' && first != '-' {
		return 0, false
	}

	for _, char := range trimmed {
		if byte(char) != first {
			return 0, false
		}
	}

	if first == '=' {
		return 1, true
	}

	return 2, true
}

/* ------------------------------------------------------------------ 列表 */

// listItem 是一个列表项。
type listItem struct {
	indent  int
	ordered bool
	text    string
	// task: 0 = 普通项，1 = 未完成，2 = 已完成
	task int
}

// listNode 是列表树上的一个节点（children 是缩进更深的子列表）。
type listNode struct {
	item     listItem
	children []*listNode
}

// parseListItem 解析一行，判断它是不是列表项。
//
// 缩进用空格数衡量，Tab 记作 4 个空格（与常见编辑器一致）。
func parseListItem(line string) (listItem, bool) {
	indent := indentWidth(line)
	trimmed := strings.TrimSpace(line)

	if trimmed == "" {
		return listItem{}, false
	}

	item := listItem{indent: indent}

	// 无序
	for _, marker := range []string{"- ", "* ", "+ "} {
		if strings.HasPrefix(trimmed, marker) {
			item.text = strings.TrimSpace(trimmed[len(marker):])

			return withTask(item), true
		}
	}

	// 有序
	if matches := orderedPattern.FindStringSubmatch(trimmed); matches != nil {
		item.ordered = true
		item.text = strings.TrimSpace(matches[2])

		return withTask(item), true
	}

	return listItem{}, false
}

// withTask 识别并剥掉任务项的 `[ ]` / `[x]` 标记。
func withTask(item listItem) listItem {
	switch {
	case strings.HasPrefix(item.text, "[ ] "):
		item.task = 1
		item.text = strings.TrimSpace(item.text[len("[ ] "):])
	case strings.HasPrefix(item.text, "[ ]"):
		item.task = 1
		item.text = strings.TrimSpace(item.text[len("[ ]"):])
	}

	lower := strings.ToLower(item.text)
	for _, done := range []string{"[x] ", "[x]"} {
		if strings.HasPrefix(lower, done) {
			item.task = 2
			item.text = strings.TrimSpace(item.text[len(done):])

			break
		}
	}

	return item
}

func indentWidth(line string) int {
	width := 0

	for _, char := range line {
		switch char {
		case ' ':
			width++
		case '\t':
			width += 4
		default:
			return width
		}
	}

	return width
}

// collectListItems 从 index 起收集一个列表块，返回各项与下一行的下标。
//
// 项与项之间的空行**不结束列表**（紧/松列表都支持）；遇到空行时会往后
// 看一行，只有下一行不再是列表项时才收尾。
func collectListItems(lines []string, index int) ([]listItem, int) {
	var items []listItem

	for index < len(lines) {
		line := lines[index]

		if item, ok := parseListItem(line); ok {
			items = append(items, item)
			index++

			continue
		}

		if strings.TrimSpace(line) == "" {
			// 空行：看下一行还是不是列表项
			next := index + 1
			if next < len(lines) {
				if _, ok := parseListItem(lines[next]); ok {
					index = next

					continue
				}
			}

			break
		}

		// 非列表行：当作上一项的续行（懒续行），除非它开启了别的块。
		trimmed := strings.TrimSpace(line)
		if isBlockStart(trimmed) || len(items) == 0 {
			break
		}

		items[len(items)-1].text += " " + trimmed
		index++
	}

	return items, index
}

// buildListTree 把扁平的列表项按缩进组织成树。
func buildListTree(items []listItem) []*listNode {
	if len(items) == 0 {
		return nil
	}

	base := items[0].indent
	for _, item := range items {
		if item.indent < base {
			base = item.indent
		}
	}

	nodes, _ := buildListLevel(items, 0, base)

	return nodes
}

func buildListLevel(items []listItem, start, baseIndent int) ([]*listNode, int) {
	var nodes []*listNode

	index := start
	for index < len(items) && items[index].indent >= baseIndent {
		node := &listNode{item: items[index]}
		index++

		// 缩进更深 → 是这个项的子列表
		if index < len(items) && items[index].indent > node.item.indent {
			node.children, index = buildListLevel(items, index, items[index].indent)
		}

		nodes = append(nodes, node)
	}

	return nodes, index
}

// writeListNodes 输出列表树。
//
// 同一层里连续的同类型项合成一个 <ul>/<ol>；类型变了就另起一个 ——
// 这与 CommonMark 的行为一致。
func writeListNodes(out *strings.Builder, nodes []*listNode) {
	index := 0

	for index < len(nodes) {
		ordered := nodes[index].item.ordered

		tag := "ul"
		if ordered {
			tag = "ol"
		}

		out.WriteString("<" + tag + ">\n")

		for index < len(nodes) && nodes[index].item.ordered == ordered {
			node := nodes[index]

			out.WriteString("<li>")

			text := renderInline(node.item.text)
			switch node.item.task {
			case 1:
				// 用字符而不是 <input>：安卓的 Html.fromHtml 白名单里没有 input
				text = "☐ " + text
			case 2:
				text = "☑ " + text
			}
			out.WriteString(text)

			if len(node.children) > 0 {
				out.WriteString("\n")
				writeListNodes(out, node.children)
			}

			out.WriteString("</li>\n")
			index++
		}

		out.WriteString("</" + tag + ">\n")
	}
}

/* ------------------------------------------------------------------ 表格 */

// isTableStart 判断 index 处是不是一个表格的开始。
//
// 判据：本行含 `|`，下一行是分隔行（|---|---|）。只靠分隔行不行 ——
// 单独一行 `---` 是分隔线或 Setext 标题。
func isTableStart(lines []string, index int) bool {
	if index+1 >= len(lines) {
		return false
	}

	if !strings.Contains(lines[index], "|") {
		return false
	}

	return isTableDelimiter(lines[index+1])
}

func isTableDelimiter(line string) bool {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" || !strings.Contains(trimmed, "-") {
		return false
	}

	cells := splitTableRow(trimmed)
	if len(cells) == 0 {
		return false
	}

	for _, cell := range cells {
		body := strings.Trim(cell, ":")
		if body == "" {
			return false
		}
		for _, char := range body {
			if char != '-' {
				return false
			}
		}
	}

	return true
}

// splitTableRow 把 `| a | b |` 切成 ["a", "b"]。
func splitTableRow(line string) []string {
	trimmed := strings.TrimSpace(line)
	trimmed = strings.TrimPrefix(trimmed, "|")
	trimmed = strings.TrimSuffix(trimmed, "|")

	if strings.TrimSpace(trimmed) == "" {
		return nil
	}

	parts := strings.Split(trimmed, "|")
	cells := make([]string, 0, len(parts))

	for _, part := range parts {
		cells = append(cells, strings.TrimSpace(part))
	}

	return cells
}

// tableAlignments 从分隔行解析每一列的对齐方式。
func tableAlignments(line string) []string {
	cells := splitTableRow(strings.TrimSpace(line))
	aligns := make([]string, 0, len(cells))

	for _, cell := range cells {
		trimmed := strings.TrimSpace(cell)
		left := strings.HasPrefix(trimmed, ":")
		right := strings.HasSuffix(trimmed, ":")

		switch {
		case left && right:
			aligns = append(aligns, "center")
		case right:
			aligns = append(aligns, "right")
		default:
			aligns = append(aligns, "")
		}
	}

	return aligns
}

func alignAttribute(aligns []string, column int) string {
	if column >= len(aligns) || aligns[column] == "" {
		return ""
	}

	return ` style="text-align:` + aligns[column] + `"`
}

func renderTable(out *strings.Builder, lines []string, index int) int {
	header := splitTableRow(lines[index])
	aligns := tableAlignments(lines[index+1])
	index += 2

	out.WriteString("<table>\n<thead>\n<tr>")
	for column, cell := range header {
		out.WriteString("<th" + alignAttribute(aligns, column) + ">")
		out.WriteString(renderInline(cell))
		out.WriteString("</th>")
	}
	out.WriteString("</tr>\n</thead>\n")

	var body [][]string
	for index < len(lines) {
		trimmed := strings.TrimSpace(lines[index])
		if trimmed == "" || !strings.Contains(trimmed, "|") || isBlockStart(trimmed) {
			break
		}

		body = append(body, splitTableRow(lines[index]))
		index++
	}

	if len(body) > 0 {
		out.WriteString("<tbody>\n")
		for _, row := range body {
			out.WriteString("<tr>")
			for column := range header {
				cell := ""
				if column < len(row) {
					cell = row[column]
				}

				out.WriteString("<td" + alignAttribute(aligns, column) + ">")
				out.WriteString(renderInline(cell))
				out.WriteString("</td>")
			}
			out.WriteString("</tr>\n")
		}
		out.WriteString("</tbody>\n")
	}

	out.WriteString("</table>\n")

	return index
}

/* ------------------------------------------------------------------ 行内 */

var (
	// 行内代码先处理，免得它里面的 * 和 _ 被当成强调。
	inlineCodePattern = regexp.MustCompile("`([^`]+)`")
	boldPattern       = regexp.MustCompile(`\*\*([^*]+)\*\*`)
	italicPattern     = regexp.MustCompile(`\*([^*]+)\*`)
	strikePattern     = regexp.MustCompile(`~~([^~]+)~~`)
	// 链接：只认 http/https，其他协议（javascript: data: 等）一律当普通文字。
	//
	// 链接标题 `[文字](https://地址 "标题")` 会被识别但**不输出 title 属性** ——
	// 它对用户没有可见价值，少一个属性少一处要转义的地方。
	//
	// ⚠️ 标题里的引号匹配的是 `&#34;` 而不是 `"`：renderInline 是**先转义再替换**，
	// 双引号到这一步已经变成实体了。按字面 `"` 写的话，带标题的链接会被
	// 整个当成普通文字，用户看到的是原样的 `[官网](https://… "某站")`。
	linkPattern = regexp.MustCompile(`\[([^\]]+)\]\((https?://[^\s)]+)(?:\s+&#34;[^)]*&#34;)?\)`)
	// 图片：`![替代文字](https://地址)`。同样是 http/https。
	//
	// ⚠️ 图片必须在链接**之前**替换。`![a](b)` 里含着一个完整的 `[a](b)`，
	// 先跑链接规则的话，`[a](b)` 会先变成 `<a …>`，剩下一个孤零零的 `!`：
	// 结果是公告里出现一个字面量感叹号加一条链接，而图片永远不显示。
	imagePattern = regexp.MustCompile(`!\[([^\]]*)\]\((https?://[^\s)]+)\)`)
	// 自动链接 `<https://地址>`。
	//
	// 匹配的是**转义之后**的形态（`&lt;` / `&gt;`），因为 renderInline 是先转义再替换的。
	// 中间不允许出现尖括号，避免把后面的正文一起吞掉。
	autoLinkPattern = regexp.MustCompile(`&lt;(https?://[^<>\s]+)&gt;`)
	// 反斜杠转义：\* \_ \` \[ \] \( \) \# \+ \- \. \! \| \~ \> \\
	escapePattern = regexp.MustCompile(`\\([\\` + "`" + `*_{}\[\]()#+\-.!|~>])`)
)

// replaceGroups 做带捕获组的安全替换。
//
// 不用 `ReplaceAllString` 的 `$1`/`$2` 写法：那种写法会把**捕获内容里的 `$`**
// 当成反向引用。公告里写 `![价格 $5 起](…)` 或者链接文字里带 `$` 时，
// `$5` 会被展开成"第 5 个捕获组"（不存在 → 空串），内容凭空少一截，
// 而且没有任何报错。用函数形式就没有这个坑。
func replaceGroups(pattern *regexp.Regexp, text string, build func(groups []string) string) string {
	return pattern.ReplaceAllStringFunc(text, func(match string) string {
		return build(pattern.FindStringSubmatch(match))
	})
}

// renderInline 处理行内标记。**先转义再替换** ——
// 顺序反了就等于把用户输入当 HTML 解析。
func renderInline(text string) string {
	escaped := html.EscapeString(text)

	// 转义符先抽出来占位：它们要保护的是"后面那几个字符别被当成语法"，
	// 所以必须排在其它规则**之前**处理。
	var protected []string
	escaped = escapePattern.ReplaceAllStringFunc(escaped, func(match string) string {
		protected = append(protected, html.EscapeString(match[1:]))

		return fmt.Sprintf("\x00ESC%d\x00", len(protected)-1)
	})

	// 行内代码：先把内容抽出来占位，免得后续规则动它。
	var codes []string
	escaped = inlineCodePattern.ReplaceAllStringFunc(escaped, func(match string) string {
		inner := strings.TrimSuffix(strings.TrimPrefix(match, "`"), "`")
		codes = append(codes, "<code>"+inner+"</code>")

		return fmt.Sprintf("\x00CODE%d\x00", len(codes)-1)
	})

	escaped = replaceGroups(autoLinkPattern, escaped, func(groups []string) string {
		return `<a href="` + groups[1] + `" target="_blank" rel="noopener noreferrer nofollow">` +
			groups[1] + `</a>`
	})
	escaped = replaceGroups(imagePattern, escaped, func(groups []string) string {
		// alt 与 src 都已经过 html.EscapeString，所以引号和 & 是安全的。
		return `<img src="` + groups[2] + `" alt="` + groups[1] + `" loading="lazy">`
	})
	escaped = replaceGroups(linkPattern, escaped, func(groups []string) string {
		return `<a href="` + groups[2] + `" target="_blank" rel="noopener noreferrer nofollow">` +
			groups[1] + `</a>`
	})
	escaped = boldPattern.ReplaceAllString(escaped, "<strong>$1</strong>")
	escaped = italicPattern.ReplaceAllString(escaped, "<em>$1</em>")
	escaped = strikePattern.ReplaceAllString(escaped, "<del>$1</del>")

	for index, code := range codes {
		escaped = strings.ReplaceAll(escaped, fmt.Sprintf("\x00CODE%d\x00", index), code)
	}
	for index, char := range protected {
		escaped = strings.ReplaceAll(escaped, fmt.Sprintf("\x00ESC%d\x00", index), char)
	}

	return escaped
}

// stripInline 去掉行内标记，留下纯文字。
func stripInline(text string) string {
	result := text
	result = escapePattern.ReplaceAllString(result, "$1")
	result = inlineCodePattern.ReplaceAllString(result, "$1")
	// 图片先处理：纯文本形态下让人知道"这里本来有张图"以及它在哪，
	// 而不是把整段静默抹掉。
	result = imagePattern.ReplaceAllString(result, "$1（$2）")
	result = linkPattern.ReplaceAllString(result, "$1（$2）")
	result = autoLinkPattern.ReplaceAllString(result, "$1")
	result = boldPattern.ReplaceAllString(result, "$1")
	result = italicPattern.ReplaceAllString(result, "$1")
	result = strikePattern.ReplaceAllString(result, "$1")

	return strings.TrimSpace(result)
}

/* ------------------------------------------------------------------ 判定 */

func isHorizontalRule(trimmed string) bool {
	if len(trimmed) < 3 {
		return false
	}

	for _, marker := range []string{"-", "*", "_"} {
		only := true
		count := 0

		for _, r := range trimmed {
			if string(r) == marker {
				count++

				continue
			}
			if r == ' ' || r == '\t' {
				continue
			}
			only = false

			break
		}
		if only && count >= 3 {
			return true
		}
	}

	return false
}

// isBlockStart 判断这一行是不是"新的块开始了"，用于结束当前段落。
func isBlockStart(trimmed string) bool {
	if strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, ">") {
		return true
	}
	if _, _, ok := parseHeading(trimmed); ok {
		return true
	}
	if isHorizontalRule(trimmed) {
		return true
	}
	if _, ok := parseListItem(trimmed); ok {
		return true
	}

	return false
}

func parseHeading(trimmed string) (int, string, bool) {
	level := 0
	for level < len(trimmed) && trimmed[level] == '#' {
		level++
	}
	if level == 0 || level > 6 {
		return 0, "", false
	}
	// "#标题" 不是标题（CommonMark 要求 # 后有空格或行尾）。
	if len(trimmed) > level && trimmed[level] != ' ' && trimmed[level] != '\t' {
		return 0, "", false
	}

	return level, strings.TrimSpace(trimmed[level:]), true
}

var orderedPattern = regexp.MustCompile(`^(\d{1,3})[.)]\s+(.*)$`)

/* ------------------------------------------------------------------ 纯文本 */

// PlainText 把 Markdown 去掉标记，返回纯文本。
//
// 给**不认识 Markdown 的老客户端**用：`meta.securityNotice` 仍然要发，
// 而发一堆 `**` `#` 过去，用户看到的是一串符号。
func PlainText(source string) string {
	lines := normalizeLines(source)

	var out []string

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)

		if strings.HasPrefix(trimmed, "```") {
			continue
		}
		if isHorizontalRule(trimmed) {
			out = append(out, strings.Repeat("-", 16))

			continue
		}
		if _, text, ok := parseHeading(trimmed); ok {
			out = append(out, stripInline(text))

			continue
		}
		// 表格分隔行（|---|---|）本身没有信息，整行丢掉
		if isTableDelimiter(trimmed) {
			continue
		}
		if item, ok := parseListItem(trimmed); ok {
			prefix := "· "
			if item.ordered {
				prefix = "- "
			}
			if item.task == 1 {
				prefix = "☐ "
			}
			if item.task == 2 {
				prefix = "☑ "
			}

			out = append(out, prefix+stripInline(item.text))

			continue
		}
		// 表格行：竖线换成空格，读起来还是一句话
		if strings.Contains(trimmed, "|") && strings.HasPrefix(trimmed, "|") {
			cells := splitTableRow(trimmed)
			out = append(out, stripInline(strings.Join(cells, "  ")))

			continue
		}

		out = append(out, stripInline(trimmed))
	}

	// 折叠连续空行。
	var collapsed []string

	previousBlank := false

	for _, line := range out {
		blank := strings.TrimSpace(line) == ""
		if blank && previousBlank {
			continue
		}
		collapsed = append(collapsed, line)
		previousBlank = blank
	}

	return strings.TrimSpace(strings.Join(collapsed, "\n"))
}
