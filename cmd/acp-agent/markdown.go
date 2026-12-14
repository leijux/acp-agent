package main

import (
	"strings"

	"github.com/charmbracelet/x/ansi"
)

// mdRenderer 把流式 Markdown 增量渲染成终端输出。
//
// 设计要点：
//   - 按行渲染：只有遇到 '\n' 的完整行才做行内解析，所以 `**粗体**`、行内代码
//     即使被 chunk 从中间切开也能正确渲染；
//   - 代码围栏（``` ）用状态机跨行跟踪，围栏内的内容原样保留（仅缩进 + 变暗），
//     不误判里面的 `*` 或 `_`；
//   - 超长无换行段落（模型偶尔整段一行）超过阈值时原样输出，避免一直不显示。
type mdRenderer struct {
	t   *terminal
	buf strings.Builder

	inFence   bool
	fenceLang string

	// tableRows 是攒起来待排版的表格行。表格必须先拿到整块才能算列宽，
	// 所以不能像其它块级元素那样逐行输出。
	tableRows []string
	// tableBlank 记录「表格中间出现过的空行」：GFM 里空行就是表格结束，
	// 但模型的输出经常多空一行，严格处理会让表格下半截丢掉边框。
	tableBlank bool

	// wrotePartial 表示当前逻辑行已经吐出了一部分（超长段落提前刷出）。
	wrotePartial bool
}

const mdPartialFlush = 400

func newMDRenderer(t *terminal) *mdRenderer { return &mdRenderer{t: t} }

// Write 追加流式片段，遇到换行就渲染整行。
func (m *mdRenderer) Write(delta string) {
	if delta == "" {
		return
	}
	m.buf.WriteString(delta)
	for {
		s := m.buf.String()
		i := strings.IndexByte(s, '\n')
		if i < 0 {
			break
		}
		line := s[:i]
		m.buf.Reset()
		m.buf.WriteString(s[i+1:])
		m.renderLine(line)
		m.wrotePartial = false
	}
	// 无换行的长段落：先原样吐出来，避免看起来卡住。
	// 表格行例外：提前吐出半张表会打乱后续排版。
	if !m.inFence && m.buf.Len() > mdPartialFlush &&
		!strings.HasPrefix(strings.TrimSpace(m.buf.String()), "|") {
		m.t.writeRaw(m.buf.String())
		m.buf.Reset()
		m.wrotePartial = true
	}
}

// Flush 输出尚未换行的残余（turn 结束时调用）。
func (m *mdRenderer) Flush() {
	// 表格块不靠换行结束，靠“不再是表格行”结束，所以这里也要落盘。
	m.flushTable()
	if m.buf.Len() == 0 {
		return
	}
	line := m.buf.String()
	m.buf.Reset()
	if m.inFence {
		m.t.writeRaw(m.codeLine(line))
		return
	}
	if m.wrotePartial {
		// 前半段已经原样输出过，剩下的直接接上（不再做行内解析）。
		m.t.writeRaw(line)
	} else {
		m.t.writeRaw(m.inline(line))
	}
	m.wrotePartial = false
}

// pending 报告是否还有「未以换行结尾」的残余。
// 围栏内的残余不在此列：Flush 会用 codeLine 给它补上换行。
func (m *mdRenderer) pending() bool { return !m.inFence && m.buf.Len() > 0 }

// Reset 为下一轮对话清状态。
func (m *mdRenderer) Reset() {
	m.buf.Reset()
	m.inFence = false
	m.fenceLang = ""
	m.wrotePartial = false
	m.tableRows = nil
	m.tableBlank = false
}

func (m *mdRenderer) emit(s string) { m.t.writeRaw(s) }

// codeLine 渲染代码块里的一行：缩进两格 + 变暗，不做任何行内解析。
func (m *mdRenderer) codeLine(line string) string {
	return m.t.paint(cDim, "  "+line) + "\n"
}

func (m *mdRenderer) renderLine(line string) {
	trimmed := strings.TrimSpace(line)

	if m.inFence {
		if strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~") {
			m.inFence = false
			m.fenceLang = ""
			return
		}
		m.emit(m.codeLine(line))
		return
	}
	// 表格行：连续含 | 的行属于同一张表，先攒起来，
	// 等块结束（遇到非表格行或 Flush）再一次性排版。
	//
	// 不能只认「以 | 开头」：GFM 允许**省略首尾的管道符**，两者混写也合法，
	// 而模型（包括我们自己）经常这么写：
	//
	//	| 每行宽度 | conhost |        ← 有前导 |
	//	|---|---|                    ← 分隔行
	//	80 | 6 行 | 12 行             ← 没有前导 |
	//
	// 只认前导 | 的话，后两行会被当普通段落：表格只剩表头 + 空表体，
	// 数据行全部掉出边框（“后面的每一项就不在表格里”）。
	// 是否真是表格由 flushTable 判定（必须有分隔行），所以这里宽松一点不会误判。
	if isTableRowCandidate(trimmed) {
		m.tableRows = append(m.tableRows, trimmed)
		return
	}
	// 空行且正在攒表格：先忍着，不 flush（flush 会把表格断开成两张）。
	// 必须在下面那句「遇到非表格行就 flush」之前判断。
	if trimmed == "" && len(m.tableRows) > 0 {
		m.tableBlank = true
		return
	}
	if len(m.tableRows) > 0 {
		m.flushTable()
	}

	if strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~") {
		m.inFence = true
		m.fenceLang = strings.TrimSpace(strings.TrimLeft(trimmed, "`~"))
		if m.fenceLang != "" {
			m.emit(m.t.paint(cDim, "  ── "+m.fenceLang+" ──") + "\n")
		}
		return
	}

	// 空行
	if trimmed == "" {
		// 表格中间的空行不打断表格：模型经常在行与行之间多空一行，
		// 按 GFM 严格语法那就是「表格结束 + 新表格」，屏上会变成半张表格
		// 下半截没边框。先忍着，等表格真正结束（遇到非表格行或 Flush）再把
		// 那个空行补在后面。
		if len(m.tableRows) > 0 {
			m.tableBlank = true
			return
		}
		m.emit("\n")
		return
	}

	// 标题 # ~ ######
	if level, text, ok := markdownHeading(trimmed); ok {
		code := cBold + cCyan
		if level >= 3 {
			code = cBold
		}
		m.emit(m.t.paint(code, text) + "\n")
		return
	}

	// 分隔线 --- / *** / ___
	if isThematicBreak(trimmed) {
		m.emit(m.t.paint(cDim, strings.Repeat("─", 48)) + "\n")
		return
	}

	// 引用 >
	if rest, ok := cutPrefix(trimmed, ">"); ok {
		rest = strings.TrimSpace(rest)
		m.emit(m.t.paint(cDim, "│ ") + m.t.paint(cDim, m.inline(rest)) + "\n")
		return
	}

	// 列表项 - * +（保留缩进层级）
	if indent, rest, ok := markdownBullet(line); ok {
		m.emit(indent + m.t.paint(cCyan, "•") + " " + m.inline(rest) + "\n")
		return
	}
	if indent, num, rest, ok := markdownOrdered(line); ok {
		m.emit(indent + m.t.paint(cCyan, num+".") + " " + m.inline(rest) + "\n")
		return
	}

	// 缩进代码块（4 空格或 tab）
	if strings.HasPrefix(line, "    ") || strings.HasPrefix(line, "\t") {
		m.emit(m.codeLine(line))
		return
	}

	m.emit(m.inline(line) + "\n")
}

// inline 渲染行内标记：`代码`、**粗体**、__粗体__、*斜体*、~~删除线~~、[文本](url)。
func (m *mdRenderer) inline(s string) string {
	if !m.t.color {
		return stripInlineMarkers(s)
	}
	var b strings.Builder
	for i := 0; i < len(s); {
		// 行内代码：分隔符可以是 n 个反引号（``…`` 用来包住含 ` 的内容）
		if s[i] == '`' {
			if inner, next, ok := scanCodeSpan(s, i); ok {
				b.WriteString(m.t.paint(cYellow, inner))
				i = next
				continue
			}
		}
		// 粗体 **text** / __text__
		for _, mark := range []string{"**", "__"} {
			if strings.HasPrefix(s[i:], mark) {
				if j := strings.Index(s[i+2:], mark); j > 0 {
					b.WriteString(m.t.paint(cBold, s[i+2:i+2+j]))
					i += j + 4
					goto next
				}
			}
		}
		// 删除线 ~~text~~
		if strings.HasPrefix(s[i:], "~~") {
			if j := strings.Index(s[i+2:], "~~"); j > 0 {
				b.WriteString(m.t.paint(cStrike, s[i+2:i+2+j]))
				i += j + 4
				continue
			}
		}
		// 斜体 *text*
		if s[i] == '*' && !strings.HasPrefix(s[i:], "**") {
			if j := strings.IndexByte(s[i+1:], '*'); j > 0 {
				b.WriteString(m.t.paint(cItalic, s[i+1:i+1+j]))
				i += j + 2
				continue
			}
		}
		// 链接 [文本](url)
		if s[i] == '[' {
			close := strings.IndexByte(s[i:], ']')
			if close > 0 && i+close+1 < len(s) && s[i+close+1] == '(' {
				if end := strings.IndexByte(s[i+close+2:], ')'); end > 0 {
					text := s[i+1 : i+close]
					url := s[i+close+2 : i+close+2+end]
					b.WriteString(m.t.paint(cBlue, text))
					b.WriteString(m.t.paint(cDim, " ("+url+")"))
					i += close + 2 + end + 1
					continue
				}
			}
		}
		b.WriteByte(s[i])
		i++
	next:
	}
	return b.String()
}

// scanCodeSpan 从 s[i] 处的一串反引号开始解析一个行内代码 span。
//
// 分隔符是「n 个反引号」，必须由**同样长度**的 n 个反引号收尾（CommonMark）：
// 只认单个反引号的话，像 “x`y“ 这种「内容里自带反引号」的写法会被拆成一堆
// 裸露的反引号——而模型输出里带反引号的代码片段（markdown 示例、Go 的 raw
// string）并不罕见。
//
// 另按规范去掉内容首尾各一个空格（全空格的内容不动，否则「`  `」会变成空串）。
// 返回内容（不含分隔符）、下一个未消费的下标、是否匹配；不匹配时 next 原样返回 i。
func scanCodeSpan(s string, i int) (inner string, next int, ok bool) {
	n := 0
	for i+n < len(s) && s[i+n] == '`' {
		n++
	}
	if n == 0 {
		return "", i, false
	}
	for j := i + n; j < len(s); {
		if s[j] != '`' {
			j++
			continue
		}
		m := 0
		for j+m < len(s) && s[j+m] == '`' {
			m++
		}
		if m == n {
			inner = s[i+n : j]
			if strings.HasPrefix(inner, " ") && strings.HasSuffix(inner, " ") &&
				strings.TrimSpace(inner) != "" {
				inner = inner[1 : len(inner)-1]
			}
			return inner, j + m, true
		}
		j += m // 长度不等，继续往后找（它可能是内容里的一段反引号）
	}
	return "", i, false
}

// stripInlineMarkers 在无色环境下把行内标记去掉，保留文字（便于重定向到文件后仍可读）。
func stripInlineMarkers(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); {
		if s[i] == '`' {
			if inner, next, ok := scanCodeSpan(s, i); ok {
				b.WriteString(inner)
				i = next
				continue
			}
		}
		matched := false
		for _, mark := range []string{"**", "__", "~~"} {
			if strings.HasPrefix(s[i:], mark) {
				if j := strings.Index(s[i+2:], mark); j > 0 {
					b.WriteString(s[i+2 : i+2+j])
					i += j + 4
					matched = true
					break
				}
			}
		}
		if matched {
			continue
		}
		// 单个 *斜体*：必须和 inline() 一样处理，否则表格的「量宽」与
		// 「渲染」会差两个星号的宽度，整列错位。
		if s[i] == '*' && !strings.HasPrefix(s[i:], "**") {
			if j := strings.IndexByte(s[i+1:], '*'); j > 0 {
				b.WriteString(s[i+1 : i+1+j])
				i += j + 2
				continue
			}
		}
		if s[i] == '[' {
			close := strings.IndexByte(s[i:], ']')
			if close > 0 && i+close+1 < len(s) && s[i+close+1] == '(' {
				if end := strings.IndexByte(s[i+close+2:], ')'); end > 0 {
					b.WriteString(s[i+1 : i+close])
					b.WriteString(" (")
					b.WriteString(s[i+close+2 : i+close+2+end])
					b.WriteString(")")
					i += close + 2 + end + 1
					continue
				}
			}
		}
		b.WriteByte(s[i])
		i++
	}
	return b.String()
}

// ---------- 块级识别 ----------

func markdownHeading(s string) (level int, text string, ok bool) {
	n := 0
	for n < len(s) && s[n] == '#' {
		n++
	}
	if n == 0 || n > 6 {
		return 0, "", false
	}
	rest := s[n:]
	if rest == "" || (rest[0] != ' ' && rest[0] != '\t') {
		return 0, "", false
	}
	return n, strings.TrimSpace(strings.TrimRight(strings.TrimSpace(rest), "#")), true
}

func isThematicBreak(s string) bool {
	if len(s) < 3 {
		return false
	}
	c := s[0]
	if c != '-' && c != '*' && c != '_' {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] != c && s[i] != ' ' && s[i] != '\t' {
			return false
		}
	}
	return true
}

func markdownBullet(line string) (indent, rest string, ok bool) {
	trimmed := strings.TrimLeft(line, " \t")
	if trimmed == "" {
		return "", "", false
	}
	indent = line[:len(line)-len(trimmed)]
	if len(trimmed) < 2 {
		return "", "", false
	}
	switch trimmed[0] {
	case '-', '*', '+':
	default:
		return "", "", false
	}
	if trimmed[1] != ' ' && trimmed[1] != '\t' {
		return "", "", false
	}
	return indent, strings.TrimSpace(trimmed[2:]), true
}

func markdownOrdered(line string) (indent, num, rest string, ok bool) {
	trimmed := strings.TrimLeft(line, " \t")
	if trimmed == "" {
		return "", "", "", false
	}
	indent = line[:len(line)-len(trimmed)]
	i := 0
	for i < len(trimmed) && trimmed[i] >= '0' && trimmed[i] <= '9' {
		i++
	}
	if i == 0 || i >= len(trimmed)-1 {
		return "", "", "", false
	}
	if (trimmed[i] != '.' && trimmed[i] != ')') || trimmed[i+1] != ' ' {
		return "", "", "", false
	}
	return indent, trimmed[:i], strings.TrimSpace(trimmed[i+2:]), true
}

func cutPrefix(s, prefix string) (string, bool) {
	if strings.HasPrefix(s, prefix) {
		return s[len(prefix):], true
	}
	return s, false
}

// ---------- 表格 ----------

// mdAlign 是一列的对齐方式（由分隔行的 :---: 语法决定）。
type mdAlign int

const (
	alignLeft mdAlign = iota
	alignRight
	alignCenter
)

// 表格排版的尺寸约束。
const (
	// tableMinCol 是单列被压缩时的下限（含省略号）。
	tableMinCol = 6
	// tableDefaultWidth 是拿不到终端宽度时的兜底上限。
	tableDefaultWidth = 120
)

// flushTable 把攒下的表格行一次性排版输出。
//
// 为什么不逐行输出：列宽要靠整块才能算出来。终端里没有浏览器的自动布局，
// 只能自己量宽度（CJK 按 2 列）、自己补空格、自己决定要不要截断。
//
// 样式：完整边框（┌┬┐ ├┼┤ └┴┘）、`│` 分列、表头加粗、超宽列按需截断。
// 非 TTY（`-p` 模式、重定向、管道）时原样输出，避免给下游程序塞满对齐空格。
func (m *mdRenderer) flushTable() {
	rows := m.tableRows
	m.tableRows = nil
	if len(rows) == 0 {
		return
	}
	defer func() {
		if m.tableBlank {
			m.tableBlank = false
			m.t.writeRaw("\n")
		}
	}()
	if m.t.raw {
		// 非终端（管道/重定向）：原样输出，不给下游程序塞对齐空格。
		for _, r := range rows {
			m.t.writeRaw(r + "\n")
		}
		return
	}

	type row struct {
		cells  []string // 原始单元格（带行内标记）
		plain  []string // 去标记后的可见文本
		header bool
	}
	var (
		parsed []row
		aligns []mdAlign
	)
	for idx, raw := range rows {
		cells := splitTableRow(raw)
		// 分隔行只可能是**第二行**（GFM 语法），这是区分它与「数据行恰好是 -」
		// 的唯一可靠依据：`| - | - |` 作为表头分隔合法，作为数据行（值为空）也常见。
		// 早先只按「每格都是 -/ colon」判定，于是表格里 `| - | - |` 那行会整行消失，
		// 还顺手把上一行误标成表头。
		if idx == 1 {
			if a, ok := parseTableAligns(cells); ok {
				aligns = a
				if n := len(parsed); n > 0 {
					parsed[n-1].header = true
				}
				continue
			}
		}
		plain := make([]string, len(cells))
		for i, c := range cells {
			plain[i] = stripInlineMarkers(c)
		}
		parsed = append(parsed, row{cells: cells, plain: plain})
	}
	if len(parsed) == 0 {
		return
	}
	// 没有分隔行 → 按 GFM 这根本不是表格：原样输出（仍走行内渲染，
	// 否则 `a | b` 这种普通段落里的管道会被框成一张单行表格）。
	if aligns == nil {
		for _, r := range rows {
			m.emit(m.inline(r) + "\n")
		}
		return
	}

	cols := len(aligns)
	for _, r := range parsed {
		if len(r.cells) > cols {
			cols = len(r.cells)
		}
	}
	for len(aligns) < cols {
		aligns = append(aligns, alignLeft)
	}

	// 列宽按「去掉行内标记后的可见宽度」算，否则 `**粗体**` 会多占 4 列。
	widths := make([]int, cols)
	for _, r := range parsed {
		for i := 0; i < cols; i++ {
			if i >= len(r.plain) {
				continue
			}
			if w := displayWidth(r.plain[i]); w > widths[i] {
				widths[i] = w
			}
		}
	}
	// 给终端留 1 列：写在最后一列会触发终端自动换行（DECAWM），
	// 一行的内容就变成两行 —— 表格边框正好贴右边缘时尤其明显（边框被挤到下一行，
	// 看起来像「表格错位/行高翻倍」）。fitTableWidth 是「削到刚好放下」的策略，
	// 所以宽表几乎总会恰好等于终端宽度，必须主动留一列。
	limit := m.t.width()
	if limit <= 0 {
		limit = tableDefaultWidth
	} else if limit > 1 {
		limit--
	}
	widths = fitTableWidth(widths, limit)
	if tableTotalWidth(widths) > limit {
		// 终端窄到连最小列宽都摆不下：原样输出，别画一张会折行的破表。
		for _, r := range rows {
			m.t.writeRaw(r + "\n")
		}
		return
	}
	// 截断后列宽可能比内容窄：逐行标记哪些单元格要退化成纯文本。
	shrunk := make([]bool, cols)
	for i, w := range widths {
		for _, r := range parsed {
			if i < len(r.plain) && displayWidth(r.plain[i]) > w {
				shrunk[i] = true
				break
			}
		}
	}

	rule := func(left, mid, right string) string {
		var b strings.Builder
		b.WriteString(m.t.paint(cDim, left))
		for i, w := range widths {
			b.WriteString(m.t.paint(cDim, strings.Repeat("─", w+2)))
			if i < len(widths)-1 {
				b.WriteString(m.t.paint(cDim, mid))
			}
		}
		b.WriteString(m.t.paint(cDim, right))
		return b.String()
	}

	m.t.writeRaw(rule("┌", "┬", "┐") + "\n")
	for _, r := range parsed {
		var b strings.Builder
		b.WriteString(m.t.paint(cDim, "│"))
		for i := 0; i < cols; i++ {
			var text string
			if i < len(r.plain) {
				text = r.plain[i]
			}
			if displayWidth(text) > widths[i] {
				text = truncDisplay(text, widths[i])
			}
			pad := widths[i] - displayWidth(text)
			if pad < 0 {
				pad = 0
			}
			left, right := 0, pad
			switch aligns[i] {
			case alignRight:
				left, right = pad, 0
			case alignCenter:
				left = pad / 2
				right = pad - left
			}
			var cell string
			switch {
			case r.header:
				// 表头加粗：走纯文本，避免 inline() 的 reset 序列把粗体打断。
				cell = m.t.paint(cBold, strings.Repeat(" ", left)+text+strings.Repeat(" ", right))
			case shrunk[i] && i < len(r.cells):
				// 这一列被压缩过：截断会切碎行内标记，直接输出纯文本。
				cell = strings.Repeat(" ", left) + text + strings.Repeat(" ", right)
			case i < len(r.cells):
				cell = strings.Repeat(" ", left) + m.inline(r.cells[i]) + strings.Repeat(" ", right)
			default:
				cell = strings.Repeat(" ", left) + text + strings.Repeat(" ", right)
			}
			b.WriteString(" ")
			b.WriteString(cell)
			b.WriteString(" ")
			b.WriteString(m.t.paint(cDim, "│"))
		}
		m.t.writeRaw(b.String() + "\n")
		if r.header {
			m.t.writeRaw(rule("├", "┼", "┤") + "\n")
		}
	}
	m.t.writeRaw(rule("└", "┴", "┘") + "\n")
}

// tableTotalWidth 返回给定列宽下整张表的显示宽度（含边框与格内留白）。
func tableTotalWidth(widths []int) int {
	n := 1 // 最右边那根 │
	for _, w := range widths {
		n += w + 3 // "│" + " " + cell + " "
	}
	return n
}

// fitTableWidth 在终端放不下时按「削最宽列」的策略收窄，返回新列宽。
//
// limit<=0 表示拿不到终端宽度（非 *os.File、CI、测试缓冲），用兜底上限。
// 削到 tableMinCol 仍放不下时原样返回（调用方会退回不排版）。
func fitTableWidth(widths []int, limit int) []int {
	if limit <= 0 {
		limit = tableDefaultWidth
	}
	out := append([]int(nil), widths...)
	total := func() int { return tableTotalWidth(out) }
	for total() > limit {
		// 找当前最宽且还能削的列。
		idx, best := -1, tableMinCol
		for i, w := range out {
			if w > best {
				idx, best = i, w
			}
		}
		if idx < 0 {
			break // 每列都到下限了，再削也没意义
		}
		out[idx]--
	}
	return out
}

// truncDisplay 按显示宽度截断，末尾补省略号。
//
// 走 ansi.Truncate：宽字符不会被切成半个（半个汉字在终端里会把后续列全顶歪），
// 零宽字符（ZWJ / 变体选择符）也不会被当成 1 列算进去。
func truncDisplay(s string, max int) string {
	if max <= 0 {
		return ""
	}
	if displayWidth(s) <= max {
		return s
	}
	if max == 1 {
		return "…"
	}
	return ansi.Truncate(s, max, "…")
}

// splitTableRow 把 `| a | b |` 拆成 [a, b]。
// 单元格里的 `\|` 转义暂不支持（模型几乎不写，真遇到会多切一列）。
func splitTableRow(line string) []string {
	s := strings.TrimSpace(line)
	s = strings.TrimPrefix(s, "|")
	s = strings.TrimSuffix(s, "|")
	parts := strings.Split(s, "|")
	for i := range parts {
		parts[i] = strings.TrimSpace(parts[i])
	}
	return parts
}

// parseTableAligns 判断一行是不是分隔行（|---|:--:|--:|），是则返回各列对齐。
func parseTableAligns(cells []string) ([]mdAlign, bool) {
	if len(cells) == 0 {
		return nil, false
	}
	out := make([]mdAlign, len(cells))
	for i, c := range cells {
		left := strings.HasPrefix(c, ":")
		right := strings.HasSuffix(c, ":")
		body := strings.Trim(c, ":")
		if body == "" || strings.Trim(body, "-") != "" {
			return nil, false
		}
		switch {
		case left && right:
			out[i] = alignCenter
		case right:
			out[i] = alignRight
		default:
			out[i] = alignLeft
		}
	}
	return out, true
}

// displayWidth 返回终端显示宽度。
//
// 直接用 ansi.StringWidth（go-runewidth）：表格的宽度不仅要喂给要自己补空白的
// 这份代码，还要与 TUI 的折行（internal/tui 的 wrapLine 也走 ansi）一致。
// 早先这里自己写了一张区间表，结果两边不一致，表格直接歪：
//
//	✓ ✗ ★ ⚠ ⚙  自算 2、实际 1  → 该格多补 1 空格，右边框右移
//	🚀 🛠 🎬    自算 1、实际 2  → 该行超宽，TUI 硬折行，右边框掉到下一行
//
// 表格是唯一靠「算宽度」画边框的地方，差 1 列就是肉眼可见的错位。
func displayWidth(s string) int {
	return ansi.StringWidth(s)
}

// isTableRowCandidate 判断一行是不是「可能的表格行」。
//
// GFM 的表格允许省略首尾管道符，所以只要含 | 就算候选（两种写法混着用也合法，
// 模型常这么写）。真正的表格判定在 flushTable 里：**必须有分隔行**，
// 否则原样输出 —— 这样普通段落里出现一个 `a | b` 不会被框起来。
//
// 排除掉几类明明含 | 但不是表格的行：代码围栏、标题、引用、列表项。
// 它们就算被误收，也会因为「没有分隔行」而原样吐出，不会画错框。
func isTableRowCandidate(s string) bool {
	if s == "" || !strings.Contains(s, "|") {
		return false
	}
	if strings.HasPrefix(s, "```") || strings.HasPrefix(s, "~~~") {
		return false
	}
	if strings.HasPrefix(s, "#") || strings.HasPrefix(s, ">") {
		return false
	}
	// 列表项（- * + 1.）：`- a | b` 是列表里的文本，不是表格。
	if len(s) >= 2 {
		switch s[0] {
		case '-', '*', '+':
			if s[1] == ' ' || s[1] == '\t' {
				return false
			}
		}
	}
	if s[0] >= '0' && s[0] <= '9' {
		for i := 1; i < len(s) && i < 4; i++ {
			if s[i] == '.' || s[i] == ')' {
				return false
			}
			if s[i] < '0' || s[i] > '9' {
				break
			}
		}
	}
	return true
}
