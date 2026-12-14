package tui

import (
	"fmt"
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"
)

// TestTableStaysInsideViewport 是「表格在 TUI 里被顶歪」的回归测试。
//
// 链路：sink → LineMsg → Block → wrapLine → viewport → viewString。
// 关键点：bubbles 的 viewport.View() 会用 lipgloss.NewStyle().Width(w) 把**每行
// 右补空格到视口宽度**。视口宽度若等于终端宽度，每行就恰好写满最后一列 ——
// 传统 conhost（立即换行）会因此多换一行，表格后半截被顶出边框；
// VS Code 的 xterm.js 是延迟换行，所以同一份输出在 VS Code 里看起来是好的。
// 修法是视口宽度也取 contentWidth（终端宽度 - 1），单靠 mdRenderer 留一列没用
// （留下的那一列会被 viewport 填回去）。
func TestTableStaysInsideViewport(t *testing.T) {
	// 与 mdRenderer 在 80 列终端下的输出同格式（最宽 79）
	table := []string{
		"┌──────┬───────────────────────────────────────────────────────┬──────────────┐",
		"│ 工具 │ 说明                                                  │ 何时用       │",
		"├──────┼───────────────────────────────────────────────────────┼──────────────┤",
		"│ grep │ Go 正则搜文件内容，输出 文件:行号，支持 context 上下… │ 按内容找代码 │",
		"│ glob │ ✓ 按通配模式找文件                                    │ 按名字找文件 │",
		"└──────┴───────────────────────────────────────────────────────┴──────────────┘",
	}
	for _, w := range []int{80, 120} {
		m, ui := newTestModel(w, 30)
		sink := ui.Sink()
		for _, ln := range table {
			fmt.Fprintln(sink, ln)
		}
		ui.FlushLine() // 让行缓冲落成块
		// 测试里没有 tea 事件循环：把 sink 攒下的消息手动喂给 model。
		for _, p := range ui.pending {
			m.Update(p)
		}
		ui.pending = nil
		m.needRebuild = true
		lines := viewLines(m)
		// 视口区域里找表格行
		var got []string
		for _, ln := range lines {
			if strings.ContainsAny(ln, "┌│├└") {
				got = append(got, ln)
			}
		}
		if len(got) != len(table) {
			t.Fatalf("w=%d 表格被折行/吞掉：期望 %d 行，实际 %d\n%s", w, len(table), len(got), strings.Join(lines, "\n"))
		}
		want := ansi.StringWidth(got[0])
		for i, ln := range got {
			if ansi.StringWidth(ln) != want {
				t.Fatalf("w=%d 第 %d 行宽 %d，其余 %d\n%s", w, i+1, ansi.StringWidth(ln), want, strings.Join(got, "\n"))
			}
		}
		if want >= w {
			t.Fatalf("w=%d 表格宽 %d 占满视口\n%s", w, want, strings.Join(got, "\n"))
		}
		t.Logf("w=%d OK：%d 行，每行 %d 列", w, len(got), want)
	}
}
