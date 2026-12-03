package agent

import (
	"strings"
	"testing"
)

// 导出正文按消息类型分节；宿主注入的内部上下文（system / custom）不进去。
func TestFormatMarkdownSections(t *testing.T) {
	msgs := []Message{
		&SystemMessage{Content: []Block{TextBlock{Text: "你是助手"}}},
		TextMessage("帮我看下 go.mod"),
		&AssistantMessage{Content: []Block{TextBlock{Text: "好的，先读一下。"}}},
		&ToolResultMessage{ToolName: "read", Content: []Block{TextBlock{Text: "module acp-agent"}}},
		&ToolResultMessage{ToolName: "bash", IsError: true, Content: []Block{TextBlock{Text: "exit 1"}}},
		&BashExecutionMessage{Command: "go test ./...", Output: "ok"},
		&CompactionSummaryMessage{Summary: "前面聊了依赖"},
		&BranchSummaryMessage{Summary: "另一条分支"},
		&CustomMessage{CustomType: "context-nudge", Content: []Block{TextBlock{Text: "可以压缩了"}}},
	}
	got := FormatMarkdown(msgs)

	for _, want := range []string{
		"## 用户\n\n帮我看下 go.mod",
		"## 助手\n\n好的，先读一下。",
		"### 工具结果：read",
		"module acp-agent",
		"### 工具结果：bash（失败）",
		"### shell",
		"$ go test ./...",
		"## 压缩摘要\n\n前面聊了依赖",
		"## 分支摘要\n\n另一条分支",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("导出内容缺少 %q\n----\n%s", want, got)
		}
	}
	for _, unwanted := range []string{"你是助手", "可以压缩了"} {
		if strings.Contains(got, unwanted) {
			t.Fatalf("内部上下文 %q 不该进导出\n----\n%s", unwanted, got)
		}
	}
}

// 正文里出现 ``` 时围栏必须加长，否则代码块会被提前截断。
func TestFormatMarkdownFenceEscalates(t *testing.T) {
	body := "看这段：\n```go\nfmt.Println(1)\n```\n结束"
	got := FormatMarkdown([]Message{
		&ToolResultMessage{ToolName: "read", Content: []Block{TextBlock{Text: body}}},
	})
	if !strings.Contains(got, "````text") {
		t.Fatalf("围栏应加长到 4 个反引号\n----\n%s", got)
	}
	if !strings.Contains(got, body) {
		t.Fatalf("原文应原样保留\n----\n%s", got)
	}
}

// 空消息不产出空标题。
func TestFormatMarkdownSkipsEmpty(t *testing.T) {
	got := FormatMarkdown([]Message{
		&AssistantMessage{},
		&ToolResultMessage{ToolName: "bash"},
	})
	if strings.TrimSpace(got) != "" {
		t.Fatalf("空消息不该产出内容，实际：%q", got)
	}
}

// Title 取首条**用户**消息的首行（不是 system / 注入上下文），并按字符截断。
func TestSessionTitle(t *testing.T) {
	s := NewSession()
	if got := s.Title(60); got != "" {
		t.Fatalf("空会话标题应为空，实际 %q", got)
	}
	if _, err := s.Append(&SystemMessage{Content: []Block{TextBlock{Text: "系统提示"}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Append(TextMessage("\n\n  第一行问题\n第二行")); err != nil {
		t.Fatal(err)
	}
	if got := s.Title(60); got != "第一行问题" {
		t.Fatalf("Title = %q, want 第一行问题", got)
	}
	// limit 按字符算：4 个汉字 + 省略号。
	if got := s.Title(4); got != "第一行问…" {
		t.Fatalf("Title(4) = %q", got)
	}
}
