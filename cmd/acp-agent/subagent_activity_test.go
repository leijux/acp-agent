package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/leijux/acp-agent/internal/acp"
	"github.com/leijux/acp-agent/internal/tui"
)

// toolCallUpdate 造一条 tool_call 的 session/update。
func toolCallUpdate(title, kind string) acp.SubagentUpdate {
	return acp.SubagentUpdate{
		Kind:     acp.SessionUpdateToolCall,
		ToolCall: &acp.ToolCallUpdate{Title: title, Kind: kind, Status: "in_progress"},
	}
}

// 默认（非 verbose）：子代理的每一步工具调用都不能再往主视图塞行 ——
// worker 跑 40 步就是 40 行 ⚙，主对话被刷没。
func TestSubagentUpdateStaysOutOfTranscript(t *testing.T) {
	ui := tui.New(tui.Options{Header: "h"})
	term := &terminal{out: ui.Sink(), errOut: &bytes.Buffer{}}
	a := &app{ui: ui, term: term}

	run := a.beginSubagentRun("worker")
	upd := a.subagentUpdate(run)
	for i := 0; i < 5; i++ {
		upd(toolCallUpdate("edit internal/foo.go", "edit"))
	}

	var lines int
	for _, msg := range ui.Pending() {
		if _, ok := msg.(tui.LineMsg); ok {
			lines++
		}
	}
	if lines != 0 {
		t.Fatalf("默认不该产生主视图行，实际 %d 行", lines)
	}

	// 进度改由活动栏承载：步数与最近一个改动型工具都要能看到。
	line := subagentActivityLine([]*subagentRun{run})
	for _, want := range []string{"worker", "5 步", "edit internal/foo.go"} {
		if !strings.Contains(line, want) {
			t.Fatalf("活动栏缺少 %q: %q", want, line)
		}
	}
}

// verbose 打开后恢复逐条回显（排查用）。
func TestSubagentUpdateVerboseRestoresGearLines(t *testing.T) {
	ui := tui.New(tui.Options{Header: "h"})
	term := &terminal{out: ui.Sink(), errOut: &bytes.Buffer{}}
	on := true
	a := &app{ui: ui, term: term}
	a.subAct.verbose = &on

	run := a.beginSubagentRun("worker")
	a.subagentUpdate(run)(toolCallUpdate("read README.md", "read"))

	var gear int
	for _, msg := range ui.Pending() {
		if lm, ok := msg.(tui.LineMsg); ok && strings.Contains(lm.Text, "read README.md") {
			gear++
		}
	}
	if gear != 1 {
		t.Fatalf("verbose 下应回显 1 行 ⚙，实际 %d", gear)
	}
}

// 失败的工具调用仍要单独报一行（那可能要授权/改参数），但同一处重复失败只报一次。
func TestSubagentUpdateFailureLineOnce(t *testing.T) {
	ui := tui.New(tui.Options{Header: "h"})
	term := &terminal{out: ui.Sink(), errOut: &bytes.Buffer{}}
	a := &app{ui: ui, term: term}

	run := a.beginSubagentRun("worker")
	upd := a.subagentUpdate(run)
	fail := acp.SubagentUpdate{
		Kind:     acp.SessionUpdateToolCallUpdate,
		ToolCall: &acp.ToolCallUpdate{Title: "bash go test ./...", Status: "failed"},
	}
	upd(fail)
	upd(fail)
	upd(fail)

	var fails int
	for _, msg := range ui.Pending() {
		if lm, ok := msg.(tui.LineMsg); ok && strings.Contains(lm.Text, "go test") {
			fails++
		}
	}
	if fails != 1 {
		t.Fatalf("同一处失败应只报 1 行，实际 %d", fails)
	}
}

// 活动栏：单个子代理一行；多个并发时汇总成一条，且「最近」只记会改动的工具。
func TestSubagentActivityLine(t *testing.T) {
	a := &app{}
	r1 := a.beginSubagentRun("worker")
	r1.noteStep("read", "read main.go") // 只读：只涨步数，不刷「最近」
	r1.noteStep("edit", "edit main.go")

	if got := subagentActivityLine([]*subagentRun{r1}); !strings.Contains(got, "edit main.go") ||
		strings.Contains(got, "read main.go") {
		t.Fatalf("单条活动行 = %q，应只显示改动型「最近」", got)
	}

	r2 := a.beginSubagentRun("researcher")
	r2.noteStep("fetch", "web_search go 1.28") // fetch 也不算改动型
	r2.noteStep("bash", "bash curl https://go.dev")
	got := subagentActivityLine([]*subagentRun{r1, r2})
	for _, want := range []string{"2 个子代理运行中", "worker", "researcher", "bash curl https://go.dev"} {
		if !strings.Contains(got, want) {
			t.Fatalf("多条活动行缺少 %q: %q", want, got)
		}
	}

	// 全部结束 → 空串（界面据此清掉活动行）。
	a.endSubagentRun(r1, "done")
	a.endSubagentRun(r2, "done")
	if got := subagentActivityLine([]*subagentRun{r1, r2}); got != "" {
		t.Fatalf("全部结束后应返回空串，实际 %q", got)
	}
}

// /subagents：清单 + 某一次的逐条明细。
func TestPrintSubagents(t *testing.T) {
	var buf bytes.Buffer
	a := &app{term: &terminal{out: &buf, errOut: &buf}}

	if err := a.printSubagents(""); err != nil {
		t.Fatalf("空清单不该报错: %v", err)
	}
	if !strings.Contains(buf.String(), "还没有跑过子代理") {
		t.Fatalf("空清单提示缺失: %q", buf.String())
	}

	buf.Reset()
	run := a.beginSubagentRun("worker")
	run.noteStep("edit", "edit internal/tools/agent.go")
	run.noteStep("bash", "bash go test ./...")
	a.endSubagentRun(run, "done")

	if err := a.printSubagents(""); err != nil {
		t.Fatalf("清单: %v", err)
	}
	out := buf.String()
	for _, want := range []string{"#1", "worker", "done", "2 步"} {
		if !strings.Contains(out, want) {
			t.Fatalf("清单缺少 %q:\n%s", want, out)
		}
	}

	buf.Reset()
	if err := a.printSubagents("#1"); err != nil {
		t.Fatalf("明细: %v", err)
	}
	out = buf.String()
	for _, want := range []string{"edit internal/tools/agent.go", "bash go test ./..."} {
		if !strings.Contains(out, want) {
			t.Fatalf("明细缺少 %q:\n%s", want, out)
		}
	}

	if err := a.printSubagents("9"); err == nil {
		t.Fatal("不存在的编号应报错")
	}
}

// /subagents 与 /await 同属「运行中也立即执行」的只读命令。
func TestSubagentsIsInstantCommand(t *testing.T) {
	if !isAwaitCmd("/subagents") || !isAwaitCmd("/subagents 3") || !isAwaitCmd("/subagents verbose on") {
		t.Fatal("/subagents 应运行中立即执行")
	}
	if isAwaitCmd("/subagentsx") || isAwaitCmd("随便一句话") {
		t.Fatal("只匹配 /subagents 本身")
	}
}

// 结束运行必须清掉活动栏（否则活动行会永远挂在屏幕上）。
func TestEndSubagentRunClearsActivity(t *testing.T) {
	ui := tui.New(tui.Options{Header: "h"})
	term := &terminal{out: ui.Sink(), errOut: &bytes.Buffer{}}
	a := &app{ui: ui, term: term}

	run := a.beginSubagentRun("worker")
	a.endSubagentRun(run, "done")

	var last string
	var seen bool
	for _, msg := range ui.Pending() {
		if am, ok := msg.(tui.ActivityMsg); ok {
			last, seen = am.Text, true
		}
	}
	if !seen || last != "" {
		t.Fatalf("最后一次活动栏推送应为空串，实际 seen=%v text=%q", seen, last)
	}
}
