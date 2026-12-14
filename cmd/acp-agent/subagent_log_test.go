package main

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/leijux/acp-agent/internal/tools"
)

// TestSubagentLogRoundTrip：记录 → 读回 → 按项目过滤。
func TestSubagentLogRoundTrip(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("ACP_AGENT_DATA", dir)

	rec := recordSubagentJob("session-1", `E:\proj`)
	rec(tools.SubagentJob{
		ID: "sub-1", Role: "worker", Task: "修表格",
		Status: tools.SubagentDone, Started: time.Now().Add(-time.Second),
		Tokens: 1234, ToolCalls: 7,
		Worktree: `E:\proj\.acp-worktrees\sub-1`, Branch: "feat/x",
		Files: []string{"a.go"},
	})
	recOther := recordSubagentJob("session-2", `E:\other`)
	recOther(tools.SubagentJob{
		ID: "sub-2", Role: "reviewer", Task: "别的项目",
		Status: tools.SubagentFailed, Err: "炸了", Started: time.Now(),
	})

	got := loadSubagentJobs(`E:\proj`, 10)
	if len(got) != 1 {
		t.Fatalf("按项目过滤后应 1 条，实际 %d: %+v", len(got), got)
	}
	if got[0].ID != "sub-1" || got[0].Role != "worker" || got[0].Status != "done" {
		t.Fatalf("记录不对: %+v", got[0])
	}
	if got[0].Tokens != 1234 || got[0].ToolCall != 7 || got[0].Branch != "feat/x" {
		t.Fatalf("结构化字段丢了: %+v", got[0])
	}
	if len(got[0].Files) != 1 || got[0].Files[0] != "a.go" {
		t.Fatalf("改动文件丢了: %+v", got[0].Files)
	}
	// 最近的在最前。
	all := loadSubagentJobs("", 10)
	if len(all) != 2 || all[0].ID != "sub-2" {
		t.Fatalf("应按时间倒序，实际 %+v", all)
	}

	// 渲染行：带角色/状态/任务摘要，不参与编号。
	line := subagentJobLine(got[0])
	for _, want := range []string{"[sub]", "worker", "done", "修表格", "父 session-1"} {
		if !strings.Contains(line, want) {
			t.Errorf("列表行缺 %q: %s", want, line)
		}
	}
	if strings.Contains(line, " 1 ") {
		t.Errorf("子任务不该带编号: %s", line)
	}
}

// TestSubagentLogCompacts：日志过大时就地压缩，不无限增长。
func TestSubagentLogCompacts(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("ACP_AGENT_DATA", dir)
	path := subagentLogPath()

	// 先造一个超过阈值的历史文件（真实场景是长期积累），再记一条触发压缩。
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	line := `{"id":"sub-a","role":"worker","status":"done","task":"` + strings.Repeat("x", 1000) + `"}`
	for i := 0; i < 3000; i++ {
		f.WriteString(line + "\n")
	}
	f.Close()
	if st, _ := os.Stat(path); st.Size() < subagentLogMaxBytes {
		t.Fatalf("前置造数据失败: %d 字节", st.Size())
	}

	recordSubagentJob("s", dir)(tools.SubagentJob{
		ID: "sub-new", Role: "worker", Status: tools.SubagentDone, Started: time.Now(),
	})

	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if st.Size() >= subagentLogMaxBytes {
		t.Fatalf("日志没压缩: %d 字节", st.Size())
	}
	got := readSubagentLog(path, "")
	if len(got) > subagentLogKeep+10 {
		t.Fatalf("压缩后仍保留 %d 条", len(got))
	}
	if got[0].ID != "sub-new" {
		t.Fatalf("压缩把最新一条丢了: %+v", got[0])
	}
}
