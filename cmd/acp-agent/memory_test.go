package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/leijux/acp-agent/internal/agent"
	"github.com/leijux/acp-agent/internal/memory"
)

// 记忆是默认开的：注册表里要有 memory 工具，system prompt 里要带上内嵌的
// memory 技能（否则工具在那儿、模型不知道什么时候用）。
func TestMemoryToolAndBuiltinSkill(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer srv.Close()

	dir := t.TempDir()
	a, _ := newTestApp(t, Config{
		Provider: "deepseek", Model: "deepseek-chat", Root: dir,
		Permissions: permAuto, MaxTurns: 3,
	}, srv.URL)

	if _, ok := a.reg.Get("memory"); !ok {
		t.Fatal("默认应注册 memory 工具")
	}
	if a.mem == nil {
		t.Fatal("进程级记忆库未打开")
	}

	prompt := agent.BuildSystemPrompt(agent.ContextOptions{Skills: a.agent.Skills()})
	if !strings.Contains(prompt, "<name>memory</name>") {
		t.Fatalf("system prompt 缺少内嵌 memory 技能:\n%s", prompt)
	}
	if !strings.Contains(prompt, "builtin:memory") {
		t.Error("prompt 里应当用 builtin:<name> 标注内嵌技能位置")
	}
}

// 关掉记忆时不能留一个每次报错的工具；关掉内嵌技能时 prompt 不该再列它。
func TestMemoryAndBuiltinSkillsDisabled(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer srv.Close()

	a, _ := newTestApp(t, Config{
		Provider: "deepseek", Model: "deepseek-chat", Root: t.TempDir(),
		Permissions: permAuto, MaxTurns: 3,
		DisableTools:    []string{"memory"},
		NoBuiltinSkills: true,
	}, srv.URL)

	if _, ok := a.reg.Get("memory"); ok {
		t.Fatal("--disable-tools memory 时不该注册 memory 工具")
	}
	if a.mem != nil {
		t.Error("工具被禁用时不该打开记忆库")
	}
	prompt := agent.BuildSystemPrompt(agent.ContextOptions{Skills: a.agent.Skills()})
	if strings.Contains(prompt, "<name>memory</name>") {
		t.Error("--no-builtin-skills 时 prompt 里不该有内嵌技能")
	}
}

// 自动召回把「可能相关的历史记忆」包成 <memory_context> 段；空库 / 关闭开关
// 都返回空，让 agent 侧干脆不查库、也不在 prompt 里留空段。
func TestAutoRecall(t *testing.T) {
	st, err := memory.Open(t.TempDir())
	if err != nil {
		t.Fatalf("memory.Open: %v", err)
	}
	defer st.Close()

	fn := newAutoRecall(st)
	if fn == nil {
		t.Fatal("默认应启用自动召回")
	}
	ctx := context.Background()

	if got, err := fn(ctx, "错误处理约定"); err != nil || got != "" {
		t.Fatalf("空库应返回空文本，得到 %q（err=%v）", got, err)
	}

	if _, err := st.Remember(ctx, memory.RememberInput{
		Content:    "所有 Go 错误必须用 %w 包装后再返回",
		Category:   "preference",
		Importance: 4,
	}); err != nil {
		t.Fatalf("remember: %v", err)
	}

	out, err := fn(ctx, "错误处理约定")
	if err != nil {
		t.Fatalf("autoRecall: %v", err)
	}
	if !strings.Contains(out, "<memory_context>") || !strings.Contains(out, "</memory_context>") {
		t.Fatalf("召回文本缺少标记段: %q", out)
	}
	if !strings.Contains(out, "%w 包装") {
		t.Fatalf("召回没带上记忆内容: %q", out)
	}

	// 开关与空库：都返回 nil，agent 不会调它。
	t.Setenv("ACP_AGENT_AUTO_RECALL", "off")
	if newAutoRecall(st) != nil {
		t.Error("ACP_AGENT_AUTO_RECALL=off 时不该启用自动召回")
	}
	if newAutoRecall(nil) != nil {
		t.Error("没有记忆库时不该启用自动召回")
	}
}
