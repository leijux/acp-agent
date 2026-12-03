package main

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/leijux/acp-agent/internal/agent"
)

// /save 的路径规则：空参数用 session-<id>.md，相对路径按工作目录，无后缀补 .md。
func TestResolveExportPath(t *testing.T) {
	root := filepath.Join(t.TempDir(), "proj")
	cases := []struct {
		name string
		id   string
		arg  string
		want string
	}{
		{"默认文件名", "session-1", "", filepath.Join(root, "session-1.md")},
		{"没有 id 时兜底", "", "", filepath.Join(root, "session.md")},
		{"相对路径", "session-1", "notes.md", filepath.Join(root, "notes.md")},
		{"相对路径补后缀", "session-1", "notes", filepath.Join(root, "notes.md")},
		{"子目录", "session-1", "out/notes.md", filepath.Join(root, "out", "notes.md")},
	}
	for _, c := range cases {
		if got := resolveExportPath(root, c.id, c.arg); got != c.want {
			t.Errorf("%s: resolveExportPath = %q, want %q", c.name, got, c.want)
		}
	}
	// 绝对路径原样保留（只做 Clean）。
	abs := filepath.Join(t.TempDir(), "x.md")
	if got := resolveExportPath(root, "session-1", abs); got != abs {
		t.Errorf("绝对路径应原样保留，得到 %q", got)
	}
}

// 导出文件 = 元信息首部 + 按消息分节的正文。
func TestSessionMarkdown(t *testing.T) {
	msgs := []agent.Message{
		agent.TextMessage("把 go.mod 升到 1.28"),
		&agent.AssistantMessage{Content: []agent.Block{agent.TextBlock{Text: "好的，我看下。"}}},
	}
	got := sessionMarkdown("session-1", `E:\proj`, "moonshot/kimi-k2", msgs)

	for _, want := range []string{
		"# 会话 session-1",
		"- 工作目录：E:\\proj",
		"- 模型：moonshot/kimi-k2",
		"- 消息：2 条",
		"## 用户\n\n把 go.mod 升到 1.28",
		"## 助手\n\n好的，我看下。",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("导出内容缺少 %q\n----\n%s", want, got)
		}
	}
	// 没有 id 时不能出现空标题。
	if got := sessionMarkdown("", "", "", msgs); !strings.Contains(got, "# 会话 (未分配)") {
		t.Fatalf("空 id 的标题不对：\n%s", got)
	}
}
