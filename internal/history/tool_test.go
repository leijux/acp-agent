package history

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/leijux/acp-agent/internal/agent"
	"github.com/leijux/acp-agent/internal/sessiondb"
	"github.com/leijux/acp-agent/internal/sessionindex"
	"github.com/leijux/acp-agent/internal/tools"
)

// seedSession 在 <sessionsRoot>/<lib>/sessions.db 里写一个会话，返回会话 id。
func seedSession(t *testing.T, sessionsRoot, root, id string, turns [][2]string, toolErr string) {
	t.Helper()
	lib := libKey(root)
	db, err := sessiondb.Open(sessionsRoot + "/" + lib)
	if err != nil {
		t.Fatalf("open 主库: %v", err)
	}
	defer db.Close()
	sess := agent.NewSession()
	for _, tp := range turns {
		if _, err := sess.Append(&agent.UserMessage{Content: textBlocks(tp[0]), At: time.Now().UnixMilli()}); err != nil {
			t.Fatalf("append user: %v", err)
		}
		if _, err := sess.Append(&agent.AssistantMessage{Content: textBlocks(tp[1]), At: time.Now().UnixMilli()}); err != nil {
			t.Fatalf("append assistant: %v", err)
		}
	}
	if toolErr != "" {
		// 工具结果必须有一条配对的 toolCall，否则 Messages() 会把它丢掉。
		if _, err := sess.Append(&agent.AssistantMessage{
			Content: []agent.Block{agent.ToolCallBlock{ID: "t1", Name: "bash", Arguments: map[string]any{"command": "go test"}}},
			At:      time.Now().UnixMilli(),
		}); err != nil {
			t.Fatalf("append assistant(toolCall): %v", err)
		}
		if _, err := sess.Append(&agent.ToolResultMessage{
			ToolCallID: "t1", ToolName: "bash", Content: textBlocks(toolErr), IsError: true,
			At: time.Now().UnixMilli(),
		}); err != nil {
			t.Fatalf("append tool: %v", err)
		}
	}
	title := ""
	if len(turns) > 0 {
		title = turns[0][0]
	}
	if err := db.SaveSession(id, root, title, sess); err != nil {
		t.Fatalf("save: %v", err)
	}
}

func textBlocks(s string) []agent.Block { return []agent.Block{agent.TextBlock{Text: s}} }

// libKey 与生产一致：sha1(normRoot(root))[:12]；测试只需要「同 root 同 key」。
func libKey(root string) string {
	sum := 0
	for _, r := range strings.ToLower(root) {
		sum = sum*131 + int(r)
	}
	if sum < 0 {
		sum = -sum
	}
	return fmt.Sprintf("%012x", sum%0xffffffffffff)
}

// newTool 造一个索引已建好的工具。
func newTool(t *testing.T, sessionsRoot string, opts ...func(*Options)) *Tool {
	t.Helper()
	idxPath := t.TempDir() + "/index.db"
	idx, err := sessionindex.Open(idxPath)
	if err != nil {
		t.Fatalf("open index: %v", err)
	}
	if _, err := idx.Sync(sessionsRoot); err != nil {
		t.Fatalf("sync: %v", err)
	}
	idx.Close()

	o := Options{IndexPath: idxPath, SessionsRoot: sessionsRoot, DefaultRoot: `E:\proj\one`}
	for _, f := range opts {
		f(&o)
	}
	tool := NewTool(o)
	t.Cleanup(func() { tool.Close() })
	return tool
}

func TestToolFindsAcrossSessions(t *testing.T) {
	sessions := t.TempDir()
	seedSession(t, sessions, `E:\proj\one`, "session-a", [][2]string{
		{"排查一下 tui 表格渲染显示有问题", "找到两个确定性 bug"},
	}, "")
	seedSession(t, sessions, `E:\proj\two`, "session-b", [][2]string{
		{"另一个项目的表格渲染也歪", "那是宽度少算了一列"},
	}, "")

	tool := newTool(t, sessions)
	// 默认只搜当前项目
	res, err := tool.Execute(context.Background(), tools.Args{"query": "表格渲染"})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	text := res.Text()
	if !strings.Contains(text, "session-a") || strings.Contains(text, "session-b") {
		t.Fatalf("默认应只搜当前项目:\n%s", text)
	}
	if !strings.Contains(text, "tui 表格渲染") {
		t.Fatalf("缺少命中片段:\n%s", text)
	}
	if !strings.Contains(text, "1 个会话") {
		t.Fatalf("缺少会话计数:\n%s", text)
	}

	// scope=all 才跨项目
	res, _ = tool.Execute(context.Background(), tools.Args{"query": "表格渲染", "scope": "all"})
	text = res.Text()
	if !strings.Contains(text, "session-a") || !strings.Contains(text, "session-b") {
		t.Fatalf("scope=all 应命中两个项目:\n%s", text)
	}
}

func TestToolExcludesCurrentSession(t *testing.T) {
	sessions := t.TempDir()
	seedSession(t, sessions, `E:\proj\one`, "session-current", [][2]string{
		{"这次对话里也提到了历史会话检索", "对"},
	}, "")
	seedSession(t, sessions, `E:\proj\one`, "session-old", [][2]string{
		{"以前讨论过历史会话检索怎么做", "用 FTS5"},
	}, "")

	tool := newTool(t, sessions, func(o *Options) {
		o.Exclude = func() string { return "session-current" }
	})
	res, _ := tool.Execute(context.Background(), tools.Args{"query": "历史会话检索"})
	text := res.Text()
	if strings.Contains(text, "session-current") {
		t.Fatalf("不该把当前会话搜出来（浪费 token 且会自我循环）:\n%s", text)
	}
	if !strings.Contains(text, "session-old") {
		t.Fatalf("该命中旧会话:\n%s", text)
	}
}

// 只看当前会话、且它被排除时：要给出「没有」而不是空字符串。
func TestToolOnlyCurrentSessionExcluded(t *testing.T) {
	sessions := t.TempDir()
	seedSession(t, sessions, `E:\proj\one`, "session-current", [][2]string{
		{"只有这一次对话提到量子纠缠", "嗯"},
	}, "")
	tool := newTool(t, sessions, func(o *Options) {
		o.Exclude = func() string { return "session-current" }
	})
	res, _ := tool.Execute(context.Background(), tools.Args{"query": "量子纠缠"})
	if !strings.Contains(res.Text(), "没有匹配") {
		t.Fatalf("排除后应为空结果:\n%s", res.Text())
	}
}

// TestToolSkipsToolOutput：工具输出不入索引 —— 旧参数 include_tools 也不再能搜到它。
func TestToolSkipsToolOutput(t *testing.T) {
	sessions := t.TempDir()
	seedSession(t, sessions, `E:\proj\one`, "session-t", [][2]string{
		{"跑一下测试", "好"},
	}, "FAIL TestBundleDigest 摘要不匹配")

	tool := newTool(t, sessions)
	res, _ := tool.Execute(context.Background(), tools.Args{"query": "摘要不匹配"})
	if !strings.Contains(res.Text(), "没有匹配") {
		t.Fatalf("工具输出不该命中:\n%s", res.Text())
	}
	// 旧参数传了也没用（工具输出压根未入库）
	res, _ = tool.Execute(context.Background(), tools.Args{"query": "摘要不匹配", "include_tools": true})
	if !strings.Contains(res.Text(), "没有匹配") {
		t.Fatalf("工具输出已不入索引，include_tools 不该再命中:\n%s", res.Text())
	}
	// 正文仍可搜
	res, _ = tool.Execute(context.Background(), tools.Args{"query": "跑一下测试"})
	if !strings.Contains(res.Text(), "session-t") {
		t.Fatalf("正文应可搜:\n%s", res.Text())
	}
}

func TestToolArgsValidation(t *testing.T) {
	sessions := t.TempDir()
	seedSession(t, sessions, `E:\proj\one`, "session-v", [][2]string{{"随便什么内容", "好"}}, "")
	tool := newTool(t, sessions)

	res, _ := tool.Execute(context.Background(), tools.Args{})
	if !res.IsError {
		t.Fatal("缺 query 应报错")
	}
	res, _ = tool.Execute(context.Background(), tools.Args{"query": "  "})
	if !res.IsError {
		t.Fatal("空 query 应报错")
	}
	res, _ = tool.Execute(context.Background(), tools.Args{"query": "随便什么", "since": "上个月"})
	if !res.IsError {
		t.Fatal("看不懂的 since 应报错")
	}
	// 合法 but 无结果
	res, _ = tool.Execute(context.Background(), tools.Args{"query": "完全不存在的词汇组合"})
	if res.IsError {
		t.Fatalf("无结果不是错误: %s", res.Text())
	}
}

// 空索引：不要阻塞在 36 秒的全量建索引上，先给提示、后台建。
func TestToolEmptyIndexStartsBackgroundBuild(t *testing.T) {
	sessions := t.TempDir()
	seedSession(t, sessions, `E:\proj\one`, "session-b", [][2]string{{"背景建索引用例", "好"}}, "")
	idxPath := t.TempDir() + "/empty.db"
	tool := NewTool(Options{IndexPath: idxPath, SessionsRoot: sessions, DefaultRoot: `E:\proj\one`})
	t.Cleanup(func() { tool.Close() })

	res, _ := tool.Execute(context.Background(), tools.Args{"query": "背景建索引"})
	if !strings.Contains(res.Text(), "还没建好") {
		t.Fatalf("首次调用应提示索引在后台建:\n%s", res.Text())
	}
	// 等后台建完，第二次应能搜到
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		res, _ = tool.Execute(context.Background(), tools.Args{"query": "背景建索引"})
		if strings.Contains(res.Text(), "session-b") {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("后台建索引超时，最后输出:\n%s", res.Text())
}

func TestParseSince(t *testing.T) {
	now := time.Now()
	got, err := parseSince("7d")
	if err != nil {
		t.Fatalf("7d: %v", err)
	}
	if d := now.Sub(got); d < 6*24*time.Hour || d > 8*24*time.Hour {
		t.Fatalf("7d 解析错: %v", d)
	}
	if _, err := parseSince("上个月"); err == nil {
		t.Fatal("非法值应报错")
	}
	if v, err := parseSince(""); err != nil || !v.IsZero() {
		t.Fatalf("空值应为零值: %v %v", v, err)
	}
}
