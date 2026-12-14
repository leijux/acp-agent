package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"
)

func renderMD(t *testing.T, chunks ...string) string {
	t.Helper()
	var buf bytes.Buffer
	term := &terminal{out: &buf, errOut: &buf, raw: true} // 非 TTY：正文原样输出
	md := newMDRenderer(term)
	for _, c := range chunks {
		md.Write(c)
	}
	md.Flush()
	return buf.String()
}

func TestMDHeading(t *testing.T) {
	got := renderMD(t, "# 标题\n### 三级 (带说明)\n")
	if got != "标题\n三级 (带说明)\n" {
		t.Fatalf("got %q", got)
	}
}

func TestMDBulletAndOrdered(t *testing.T) {
	got := renderMD(t, "- 一\n  - 二\n1. 第一\n  2) 第二\n")
	want := "• 一\n  • 二\n1. 第一\n  2. 第二\n"
	if got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}

func TestMDInlineMarkersStrippedWithoutColor(t *testing.T) {
	got := renderMD(t, "这是 **粗体** 与 `code` 还有 [链接](https://x.y) 和 ~~删~~\n")
	want := "这是 粗体 与 code 还有 链接 (https://x.y) 和 删\n"
	if got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}

func TestMDFenceKeepsContentVerbatim(t *testing.T) {
	src := "说明\n```go\nfunc f(*int) { /* a_b_ */ }\n```\n结尾\n"
	got := renderMD(t, src)
	if !strings.Contains(got, "  func f(*int) { /* a_b_ */ }\n") {
		t.Fatalf("代码块内容被改写: %q", got)
	}
	if strings.Contains(got, "```") {
		t.Fatalf("围栏没有被吃掉: %q", got)
	}
	// 代码块里的 * 不能被当成斜体
	if strings.Contains(got, "func f(") == false || !strings.Contains(got, "*int") {
		t.Fatalf("代码块内容丢失: %q", got)
	}
}

func TestMDFenceSurvivesChunkBoundary(t *testing.T) {
	// 逐字节喂入，围栏状态必须跨 chunk 正确。
	got := renderMD(t, "```\n", "*a*\n", "```\n", "**b**\n")
	if !strings.Contains(got, "  *a*") {
		t.Fatalf("围栏内被解析: %q", got)
	}
	if !strings.Contains(got, "b\n") || strings.Contains(got, "**b**") {
		t.Fatalf("围栏外没有解析: %q", got)
	}
}

// 流式分片不能改变最终文本。
func TestMDStreamingEquivalence(t *testing.T) {
	src := "# 标题\n\n段落有 **粗体**、`代码` 和 [链接](u)。\n\n- 项目 a\n- 项目 b\n\n```sh\necho hi\n```\n"
	whole := renderMD(t, src)

	for _, step := range []int{1, 2, 3, 7, 16} {
		var chunks []string
		for i := 0; i < len(src); i += step {
			end := i + step
			if end > len(src) {
				end = len(src)
			}
			chunks = append(chunks, src[i:end])
		}
		if got := renderMD(t, chunks...); got != whole {
			t.Fatalf("step=%d 流式结果与整块不一致\nwhole=%q\ngot  =%q", step, whole, got)
		}
	}
}

func TestMDLongParagraphFlushes(t *testing.T) {
	long := strings.Repeat("字", mdPartialFlush+50)
	got := renderMD(t, long) // 没有换行
	if len([]rune(got)) < mdPartialFlush {
		t.Fatalf("长段落没有提前刷出，获得 %d 字", len([]rune(got)))
	}
	if !strings.Contains(got, long) {
		t.Fatal("长段落内容被截断")
	}
}

func TestMDQuoteAndTable(t *testing.T) {
	got := renderMD(t, "> 引用内容\n| a | b |\n")
	if !strings.Contains(got, "引用内容") || !strings.Contains(got, "| a | b |") {
		t.Fatalf("got %q", got)
	}
	if !strings.HasPrefix(got, "│ ") {
		t.Fatalf("引用缺少提示符: %q", got)
	}
}

func TestMDResetClearsFence(t *testing.T) {
	var buf bytes.Buffer
	term := &terminal{out: &buf, errOut: &buf, color: true} // 走渲染分支
	md := newMDRenderer(term)
	md.Write("```\ncode\n") // 围栏未闭合
	md.Reset()
	md.Write("**b**\n") // 重置后应正常解析
	if got := buf.String(); strings.Contains(got, "**b**") {
		t.Fatalf("Reset 后仍处于围栏状态: %q", got)
	}
}

// renderMDColor 用带颜色的终端渲染，才能看到表格排版。
func renderMDColor(t *testing.T, chunks ...string) string {
	t.Helper()
	var buf bytes.Buffer
	term := &terminal{out: &buf, errOut: &buf, color: true}
	md := newMDRenderer(term)
	for _, c := range chunks {
		md.Write(c)
	}
	md.Flush()
	return buf.String()
}

func renderMDColorCols(t *testing.T, cols int, chunks ...string) string {
	t.Helper()
	var buf bytes.Buffer
	term := &terminal{out: &buf, errOut: &buf, color: true}
	term.setCols(cols)
	md := newMDRenderer(term)
	for _, c := range chunks {
		md.Write(c)
	}
	md.Flush()
	return buf.String()
}

func stripANSI(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); {
		if s[i] == 0x1b && i+1 < len(s) && s[i+1] == '[' {
			j := i + 2
			for j < len(s) && (s[j] < 'A' || s[j] > 'Z') && s[j] != 'm' {
				j++
			}
			i = j + 1
			continue
		}
		b.WriteByte(s[i])
		i++
	}
	return b.String()
}

func TestMDTableRenders(t *testing.T) {
	src := "| 工具 | 状态 |\n|---|---|\n| read | ✅ |\n| bash_kill | ❌ |\n后记\n"
	got := stripANSI(renderMDColor(t, src))
	want := "┌───────────┬──────┐\n" +
		"│ 工具      │ 状态 │\n" +
		"├───────────┼──────┤\n" +
		"│ read      │ ✅   │\n" +
		"│ bash_kill │ ❌   │\n" +
		"└───────────┴──────┘\n" +
		"后记\n"
	if got != want {
		t.Fatalf("表格排版不对\ngot:\n%s\nwant:\n%s", got, want)
	}
	if strings.Contains(got, "---|") {
		t.Fatalf("分隔行没有被吃掉: %q", got)
	}
}

func TestMDTableCellInline(t *testing.T) {
	got := stripANSI(renderMDColor(t, "| a | b |\n|---|---|\n| `code` | **粗** |\n"))
	if strings.Contains(got, "`") || strings.Contains(got, "**") {
		t.Fatalf("单元格内行内标记没渲染: %q", got)
	}
	if !strings.Contains(got, "code") || !strings.Contains(got, "粗") {
		t.Fatalf("单元格内容丢失: %q", got)
	}
}

func TestMDTableAlignRight(t *testing.T) {
	got := stripANSI(renderMDColor(t, "| l | r |\n|:--|--:|\n| a | 1 |\n| bb | 22 |\n"))
	lines := strings.Split(strings.TrimRight(got, "\n"), "\n")
	// 右对齐：'1' 要贴在右边界，和 '22' 的个位对齐
	// 右对齐：个位要贴在同一列上，所以 "1" 后面只应有一个空格（再加边界空格）。
	// lines[0]=┌边框 lines[1]=表头 lines[2]=├分隔 lines[3..]=数据行
	if !strings.HasSuffix(lines[3], " 1 │") {
		t.Fatalf("右对齐列未靠右: %q", lines[3])
	}
	if !strings.HasSuffix(lines[4], "22 │") {
		t.Fatalf("右对齐列未靠右: %q", lines[4])
	}
}

func TestMDTableNonTTYPassesThrough(t *testing.T) {
	// 非 TTY：原样输出，方便管道消费。
	got := renderMD(t, "| a | b |\n|---|---|\n| 1 | 2 |\n")
	want := "| a | b |\n|---|---|\n| 1 | 2 |\n"
	if got != want {
		t.Fatalf("非 TTY 不应排版\ngot %q\nwant %q", got, want)
	}
}

func TestMDTableStreamingEquivalence(t *testing.T) {
	src := "前言\n\n| 列一 | 列二 |\n|:--|--:|\n| 中文 | 1 |\n| x | 22 |\n\n结尾 **粗**\n"
	whole := renderMDColor(t, src)
	for _, step := range []int{1, 3, 8, 64} {
		var chunks []string
		for i := 0; i < len(src); i += step {
			end := i + step
			if end > len(src) {
				end = len(src)
			}
			chunks = append(chunks, src[i:end])
		}
		if got := renderMDColor(t, chunks...); got != whole {
			t.Fatalf("step=%d 流式表格与整块不一致\ngot  %q\nwant %q", step, got, whole)
		}
	}
}

func TestDisplayWidthCJK(t *testing.T) {
	cases := map[string]int{"abc": 3, "中文": 4, "a中": 3, "✅": 2, "": 0}
	for s, want := range cases {
		if got := displayWidth(s); got != want {
			t.Errorf("displayWidth(%q) = %d, 期望 %d", s, got, want)
		}
	}
}

// TestMDTableFitsTerminalWidth 表格不能超过终端宽度（否则边框折行全乱）。
func TestMDTableFitsTerminalWidth(t *testing.T) {
	src := "| 工具 | 说明 | 何时用 |\n|---|---|---|\n" +
		"| `grep` | Go 正则搜文件内容，输出 文件:行号，支持 context 上下文行与 glob 限定文件类型 | 按内容找代码 |\n" +
		"| `glob` | 按通配模式找文件，按修改时间倒序 | 按名字找文件 |\n"
	for _, cols := range []int{120, 100, 80, 60, 40} {
		out := stripANSI(renderMDColorCols(t, cols, src))
		for _, ln := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
			if w := displayWidth(ln); w > cols {
				t.Fatalf("cols=%d 时表格宽 %d 溢出:\n%s", cols, w, out)
			}
		}
		if !strings.Contains(out, "┌") {
			t.Fatalf("cols=%d 应正常排版", cols)
		}
	}
}

// TestMDTableTruncatesLongCell 超宽列用省略号截断，且截断后不残留行内标记。
func TestMDTableTruncatesLongCell(t *testing.T) {
	long := strings.Repeat("很长的说明文字", 12)
	src := "| 列 | 说明 |\n|---|---|\n| a | " + long + " |\n"
	out := stripANSI(renderMDColorCols(t, 60, src))
	if !strings.Contains(out, "…") {
		t.Fatalf("超宽内容应被截断: %s", out)
	}
	if strings.Contains(out, long) {
		t.Fatalf("长内容没有被截断: %s", out)
	}
	for _, ln := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
		if w := displayWidth(ln); w > 60 {
			t.Fatalf("截断后仍溢出(%d): %q", w, ln)
		}
	}
}

// TestMDTableTooNarrowFallsBack 窄到摆不下时退回原样，而不是画折行的表。
func TestMDTableTooNarrowFallsBack(t *testing.T) {
	src := "| 工具 | 说明 | 何时用 |\n|---|---|---|\n| grep | 搜内容 | 找代码 |\n"
	got := stripANSI(renderMDColorCols(t, 12, src))
	if strings.Contains(got, "┌") {
		t.Fatalf("太窄时不应画表: %q", got)
	}
	if !strings.Contains(got, "| grep | 搜内容 | 找代码 |") {
		t.Fatalf("应原样输出: %q", got)
	}
}

// TestFitTableWidth 收窄策略：削最宽列，直到放下或全部到下限。
func TestFitTableWidth(t *testing.T) {
	got := fitTableWidth([]int{4, 40, 4}, 40)
	if tableTotalWidth(got) > 40 {
		t.Fatalf("没有收窄到 40 以内: %v (总宽 %d)", got, tableTotalWidth(got))
	}
	if got[0] != 4 || got[2] != 4 {
		t.Errorf("不该削窄列: %v", got)
	}
	if got[1] >= 40 {
		t.Errorf("宽列没有被削: %v", got)
	}
	// 每条都到下限就停手
	all := fitTableWidth([]int{tableMinCol, tableMinCol}, 5)
	if tableTotalWidth(all) <= 5 {
		t.Fatalf("不该无限削下去: %v", all)
	}
	// limit<=0 用兜底上限
	if w := fitTableWidth([]int{10}, 0); w[0] != 10 {
		t.Errorf("limit=0 时不应削窄: %v", w)
	}
}

// TestMDMeasureMatchesRender 量宽函数与渲染函数必须给出同样的可见宽度。
//
// 否则表格补空格会算错，整列错位（踩过：stripInlineMarkers 漏了 *斜体*，
// 比 inline() 多算两个星号）。
func TestMDMeasureMatchesRender(t *testing.T) {
	var buf bytes.Buffer
	term := &terminal{out: &buf, errOut: &buf, color: true}
	for _, s := range []string{
		"*斜体*", "**粗**", "__粗__", "`code`", "[文本](https://x.y)", "~~删~~", "普通",
		"a **粗** *斜* `c` 混排",
	} {
		measure := displayWidth(stripInlineMarkers(s))
		buf.Reset()
		md := newMDRenderer(term)
		md.Write(s + "\n")
		md.Flush()
		render := displayWidth(strings.TrimSuffix(stripANSI(buf.String()), "\n"))
		if measure != render {
			t.Errorf("%q 量宽 %d ≠ 渲染 %d", s, measure, render)
		}
	}
}

// 双反引号行内代码：“x`y“ 用来包住内容里自带的反引号（CommonMark）。
//
// 以前只认单反引号，这种写法会被拆成「一个裸反引号 + 染色的 x + 一个裸反引号」，
// 模型输出 markdown 片段或 Go raw string 时满屏反引号。
func TestMDInlineCodeDoubleBacktick(t *testing.T) {
	cases := []struct{ in, want string }{
		{"用 ``x`y`` 表示\n", "用 x`y 表示\n"},
		{"`a` 和 `b`\n", "a 和 b\n"},     // 单反引号不受影响
		{"``a`` ``b``\n", "a b\n"},     // 连续两个双反引号
		{"落单的 `` 保留\n", "落单的 `` 保留\n"}, // 没配对的原样留着
		{"`` 首尾空格 ``\n", "首尾空格\n"},     // 首尾各去一个空格
		{"`` ` ``\n", "`\n"},           // 反引号当内容（双反引号最典型的用法）
		{"`` ``\n", " \n"},             // 全空格内容按规范不裁剪，就渲染成一个空格
		{"`x``y`\n", "x``y\n"},         // 内容里长度不同的反引号串不算收尾
	}
	for _, c := range cases {
		if got := renderMD(t, c.in); got != c.want {
			t.Errorf("render(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// 有色终端下双反引号同样是「内容染色、分隔符消失」。
func TestMDInlineCodeDoubleBacktickColor(t *testing.T) {
	var buf bytes.Buffer
	term := &terminal{out: &buf, errOut: &buf, color: true}
	md := newMDRenderer(term)
	md.Write("``a`b`` 正常\n")
	md.Flush()
	want := cYellow + "a`b" + cReset + " 正常\n"
	if got := buf.String(); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

// 表格单元格里的双反引号：量宽与渲染必须同一套规则，否则整列错位。
// 用有色终端，表格才会真排版（无色/非 TTY 是原样透传，见 TestMDTableNonTTYPassesThrough）。
func TestMDTableWithDoubleBacktickCode(t *testing.T) {
	got := stripANSI(renderMDColor(t, "| 写法 | 含义 |\n|---|---|\n| ``a`b`` | 含反引号 |\n"))
	if strings.Contains(got, "``") {
		t.Fatalf("表格里残留反引号分隔符:\n%s", got)
	}
	if !strings.Contains(got, "a`b") {
		t.Fatalf("表格里丢了内容:\n%s", got)
	}
	// 列宽按去掉分隔符后的宽度算：两行内容列必须对齐到同一个右边框。
	lines := strings.Split(strings.TrimRight(got, "\n"), "\n")
	if len(lines) < 4 {
		t.Fatalf("表格行数不对:\n%s", got)
	}
	if w0, w2 := displayWidth(lines[1]), displayWidth(lines[3]); w0 != w2 {
		t.Fatalf("列宽不一致（量宽与渲染不同源）：%d vs %d\n%s", w0, w2, got)
	}
}

// TestMDTableRowsSameWidth 钉住「表格每行的终端显示宽度完全一致」。
//
// 表格是唯一靠自己算宽度画边框的地方，差 1 列就是肉眼可见的错位：
// 早先这里用自制 runeWidth 判宽（✓ ★ ⚠ 算 2 列但终端只有 1 列，🚀 算 1 列
// 但终端是 2 列），于是含这些字符的行一行短一列、一行长一列，右边框全歪，
// 超宽的那行还会被 TUI 的 wrapLine 硬折行 —— 右边框单独掉到下一行。
//
// 宽度断言特意用 ansi.StringWidth（TUI 折行用的同一标准），不用 displayWidth：
// 后者正是被测对象，拿它自证没有意义。
func TestMDTableRowsSameWidth(t *testing.T) {
	src := "| 状态 | 说明 |\n|---|---|\n" +
		"| ✓ 完成 | 跑通了编译 |\n" +
		"| ★ 收藏 | 只是备选 |\n" +
		"| 🚀 上线 | 发布到生产 |\n" +
		"| ⚠ 注意 | 需要回滚 |\n"
	out := stripANSI(renderMDColorCols(t, 120, src))
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	if len(lines) != 8 {
		t.Fatalf("表格应有 8 行（上下边框+表头+分隔+4 行数据），实际 %d:\n%s", len(lines), out)
	}
	want := ansi.StringWidth(lines[0])
	for i, ln := range lines {
		if got := ansi.StringWidth(ln); got != want {
			t.Fatalf("第 %d 行宽 %d，期望 %d（边框会歪）:\n%s", i+1, got, want, out)
		}
	}
}

// TestMDTableDashDataRowSurvives：`| - | - |` 这种「值为空」的数据行不能被
// 当成分隔行吞掉。分隔行只可能是表格第二行（GFM 语法），这也是它与数据行
// 唯一的可靠区别。
func TestMDTableDashDataRowSurvives(t *testing.T) {
	src := "| 键 | 值 |\n|---|---|\n| - | - |\n| timeout | - |\n"
	out := stripANSI(renderMDColorCols(t, 120, src))
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	// 上边框 + 表头 + 分隔 + 2 行数据 + 下边框
	if len(lines) != 6 {
		t.Fatalf("数据行被吞了（应 6 行，实际 %d）:\n%s", len(lines), out)
	}
	if !strings.Contains(out, "timeout") {
		t.Fatalf("timeout 行不见了:\n%s", out)
	}
	// 真正的分隔行仍然生效：表头下面那条 ├┼┤
	if !strings.Contains(out, "├") {
		t.Fatalf("分隔线没画出来:\n%s", out)
	}
}

// TestMDTableLeavesOneColumn：表格不能写满终端宽度。
//
// 在最后一列写字符会触发终端自动换行（DECAWM），一行内容在屏幕上占两行 ——
// 表格右边界贴住终端边缘时，看到的就是「右边框掉到下一行 / 行高翻倍」。
// fitTableWidth 是「削到刚好放下」的策略，宽表几乎总会恰好等于终端宽度，
// 所以必须主动留一列。
func TestMDTableLeavesOneColumn(t *testing.T) {
	src := "| 工具 | 说明 | 何时用 |\n|---|---|---|\n" +
		"| `grep` | Go 正则搜文件内容，输出 文件:行号，支持 context 上下文行与 glob 限定文件类型 | 按内容找代码 |\n" +
		"| `glob` | 按通配模式找文件，按修改时间倒序返回便于找最近改动 | 按名字找文件 |\n"
	for _, cols := range []int{120, 100, 80, 72, 60} {
		out := stripANSI(renderMDColorCols(t, cols, src))
		for _, ln := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
			if w := ansi.StringWidth(ln); w >= cols {
				t.Fatalf("cols=%d 时某行宽 %d（占满终端，会折行）:\n%s", cols, w, out)
			}
		}
	}
}

// TestMDTableRendersWithoutColor：--no-color / NO_COLOR 只该去掉颜色，
// 表格仍然要画。
//
// 以前「无色」和「非 TTY」共用一个判断（!t.color），于是无色终端里表格
// 直接退化成一堆 `| a | b |` —— 用户看到的就是「表格没渲染」。
func TestMDTableRendersWithoutColor(t *testing.T) {
	var buf bytes.Buffer
	term := &terminal{out: &buf, errOut: &buf, color: false} // raw=false：仍是终端
	md := newMDRenderer(term)
	md.Write("| a | b |\n|---|---|\n| 1 | 2 |\n")
	md.Flush()
	got := buf.String()
	if !strings.Contains(got, "┌") || !strings.Contains(got, "│") {
		t.Fatalf("无色终端也该画表格: %q", got)
	}
	if strings.Contains(got, "\x1b[") {
		t.Fatalf("无色模式不该有 ANSI 序列: %q", got)
	}
}

// TestMDTableBlankLineDoesNotSplit：表格中间的空行不能把表格切成两张。
//
// GFM 里空行 = 表格结束，但模型的输出经常在行与行之间多空一行；
// 严格处理的表现是「前半截有边框、后半截变成无边框的裸行」—— 用户看到的就是
// 「后面的每一项都不在表格里」。
func TestMDTableBlankLineDoesNotSplit(t *testing.T) {
	src := "| 项 | 结果 |\n|---|---|\n| a | ✓ |\n\n| b | ✓ |\n| c | ✓ |\n"
	out := stripANSI(renderMDColorCols(t, 80, src))
	if n := strings.Count(out, "┌"); n != 1 {
		t.Fatalf("空行把表格切成了 %d 张:\n%s", n, out)
	}
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	w0 := ansi.StringWidth(lines[0])
	for i, ln := range lines {
		if ln == "" {
			continue
		}
		if got := ansi.StringWidth(ln); got != w0 {
			t.Fatalf("第 %d 行宽 %d，其余 %d:\n%s", i+1, got, w0, out)
		}
	}
	if !strings.Contains(out, "│ b  │ ✓    │") {
		t.Fatalf("空行之后的行应该还在同一张表里:\n%s", out)
	}
}

// TestMDTableAllContentsSameWidth 是表格排版的矩阵回归：8 类内容 × 8 种终端宽度。
//
// 每张排好版的表格都必须满足三件事（任何一条不满足，屏幕上就是歪的）：
//  1. 每一行的显示宽度完全相同（边框才对得上）；
//  2. 宽度严格小于终端宽度 —— 写满最后一列会让「立即换行」的终端（传统 conhost）
//     多换一行，整张表被拉稀；VS Code 的 xterm.js 是延迟换行，所以同一份输出
//     在 VS Code 里看着是好的，换个终端就歪；
//  3. 首字符是左/中边框，末字符是右/中边框（没有被截断）。
func TestMDTableAllContentsSameWidth(t *testing.T) {
	cases := map[string]string{
		"emoji+中文": "| 状态 | 说明 |\n|---|---|\n| ✓ 完成 | 跑通了编译 |\n| 🚀 上线 | 发布到生产 |\n| ⚠ 注意 | 需要回滚 |\n| ★ 收藏 | 备选方案 |\n",
		"粗体代码":   "| 工具 | 说明 |\n|---|---|\n| `grep` | **正则**搜内容 |\n| `glob` | ~~旧的~~ 新的 |\n",
		"长URL":    "| 项 | 链接 |\n|---|---|\n| a | https://example.com/a/very/long/path/that/never/breaks/anywhere |\n",
		"对齐":      "| 左 | 中 | 右 |\n|:--|:--:|--:|\n| a | b | c |\n| 中文 | 长一点的内容 | 42 |\n",
		"空单元格":    "| a | b | c |\n|---|---|---|\n|  | 1 |  |\n",
		"单列":      "| 只有一列 |\n|---|\n| 内容 |\n",
		"表头比数据窄":  "| a | b |\n|---|---|\n| 很长的数据内容在这里 | 2 |\n",
		"表格内空行":   "| a | b |\n|---|---|\n| 1 | 2 |\n\n| 3 | 4 |\n",
	}
	for name, src := range cases {
		for _, cols := range []int{130, 120, 100, 80, 72, 60, 45, 30} {
			out := stripANSI(renderMDColorCols(t, cols, src))
			if !strings.Contains(out, "┌") {
				continue // 窄到放不下时按设计退回原样输出
			}
			lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
			w0 := ansi.StringWidth(lines[0])
			for i, ln := range lines {
				if got := ansi.StringWidth(ln); got != w0 {
					t.Fatalf("%s cols=%d 第 %d 行宽 %d，其余 %d:\n%s", name, cols, i+1, got, w0, out)
				}
				r := []rune(ln)
				if len(r) == 0 || !strings.ContainsAny(string(r[0]), "┌│├└") ||
					!strings.ContainsAny(string(r[len(r)-1]), "┐│┤┘") {
					t.Fatalf("%s cols=%d 第 %d 行边框缺失:\n%s", name, cols, i+1, out)
				}
			}
			if w0 >= cols {
				t.Fatalf("%s cols=%d 表格宽 %d（写满终端，conhost 会多换一行）:\n%s", name, cols, w0, out)
			}
		}
	}
}

// TestMDTablePipeOptional 是截图那个 bug 的回归：GFM 允许省略首尾管道符，
// 两种写法混着用也合法 —— 表头写成 `| a | b |`、数据行写成 `80 | 6 行 |`。
//
// 只认「以 | 开头」的话，数据行会被当普通段落：表格只剩表头 + 一个空表体，
// 用户看到的就是「前面的在表格里，后面的每一项就不在」。
func TestMDTablePipeOptional(t *testing.T) {
	src := "| 每行宽度 | VS Code（延迟换行） | 传统 conhost（立即换行） |\n" +
		"|---|---|---|\n" +
		"**80**（修复前：viewport 填满） | 6 行 ✓ | **12 行**（每行后面多一个空行）❌ |\n" +
		"**79**（修复后） | 6 行 ✓ | 6 行 ✓ |\n"
	out := stripANSI(renderMDColorCols(t, 100, src))
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	// 上边框 + 表头 + 分隔 + 2 行数据 + 下边框
	if len(lines) != 6 {
		t.Fatalf("表格应有 6 行，实际 %d（数据行掉出表格了）:\n%s", len(lines), out)
	}
	w0 := ansi.StringWidth(lines[0])
	for i, ln := range lines {
		if got := ansi.StringWidth(ln); got != w0 {
			t.Fatalf("第 %d 行宽 %d，其余 %d:\n%s", i+1, got, w0, out)
		}
	}
	if !strings.Contains(out, "6 行 ✓") {
		t.Fatalf("数据行内容丢失:\n%s", out)
	}
}

// TestMDTableNoEdges 是「完全没有首尾管道符」的表格，同样要排版。
func TestMDTableNoEdges(t *testing.T) {
	out := stripANSI(renderMDColorCols(t, 80, "a | b\n--- | ---\n1 | 2\n"))
	if !strings.Contains(out, "┌") || !strings.Contains(out, "│ 1 │ 2 │") {
		t.Fatalf("应排成表格:\n%s", out)
	}
}

// TestMDPipeInParagraphIsNotTable：没有分隔行就不是表格 —— `a | b` 这种段落
// 不能被框成单行表格（GFM 的硬性要求：表格必须有分隔行）。
func TestMDPipeInParagraphIsNotTable(t *testing.T) {
	out := stripANSI(renderMDColorCols(t, 80, "选项是 a | b 两者之一\n这句没有管道\n"))
	if strings.Contains(out, "┌") {
		t.Fatalf("普通段落被框成表格:\n%s", out)
	}
	if !strings.Contains(out, "选项是 a | b 两者之一") {
		t.Fatalf("段落内容被改写:\n%s", out)
	}
}
