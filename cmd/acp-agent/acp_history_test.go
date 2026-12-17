package main

import (
	"testing"

	"github.com/leijux/acp-agent/internal/tools"
)

// TestNewACPSessionHasHistorySearch 是「pi 兼容/编排器连上来的会话没有 history_search」
// 的回归：ACP 会话的工具集由 newACPSession 单独构造（不走 newApp 的 Config.Tools），
// 那边漏注册就会表现成「TUI/一次性模式有、ACP 里没有」。
func TestNewACPSessionHasHistorySearch(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("ACP_AGENT_DATA", dir)
	a := &app{cfg: Config{Root: dir}}
	sc, err := a.newACPSession(dir)
	if err != nil {
		t.Fatalf("newACPSession: %v", err)
	}
	defer sc.Close()
	if _, ok := sc.Registry.Get("history_search"); !ok {
		t.Fatalf("ACP 会话缺少 history_search；现有工具: %v", sc.Registry.Names())
	}
	// 只读工具：不能因为它把整套只读权限破了。
	if tool, ok := sc.Registry.Get("history_search"); ok && !tool.ConcurrencySafe() {
		t.Fatal("history_search 应声明为并发安全（只读）")
	}
	// 同一份索引的原文读取工具（搜索只给片段，结论要看原文）。
	if _, ok := sc.Registry.Get("history_read"); !ok {
		t.Fatalf("ACP 会话缺少 history_read；现有工具: %v", sc.Registry.Names())
	}
}

// TestNewACPSessionWithProcessRegistry 回归：ACP 模式下 a.rawReg 带着 newApp
// 通过 Config.Tools 注册的 history_search / history_read，inheritMCPTools 若
// 无差别复制，接着 newACPSession 用 MustRegister 再注册一次就会 panic
// 「工具 "history_search" 重复注册」—— 每个 session/new 都起不来。
func TestNewACPSessionWithProcessRegistry(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("ACP_AGENT_DATA", dir)
	raw := tools.NewRegistry()
	if err := raw.Register(historyTools(Config{Root: dir}, func() string { return "" })...); err != nil {
		t.Fatalf("register history tools: %v", err)
	}
	// 远端 MCP 工具仍然要继承进会话。
	if err := raw.Register(fakeTool{name: "mcp__demo__ping"}); err != nil {
		t.Fatalf("register mcp tool: %v", err)
	}
	a := &app{cfg: Config{Root: dir}, rawReg: raw}
	sc, err := a.newACPSession(dir)
	if err != nil {
		t.Fatalf("newACPSession: %v", err)
	}
	defer sc.Close()
	for _, name := range []string{"history_search", "history_read", "mcp__demo__ping"} {
		if _, ok := sc.Registry.Get(name); !ok {
			t.Fatalf("会话缺少 %q；现有工具: %v", name, sc.Registry.Names())
		}
	}
}

// TestNewACPSessionRespectsDisableTools：--disable-tools 对它同样生效。
func TestNewACPSessionRespectsDisableTools(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("ACP_AGENT_DATA", dir)
	a := &app{cfg: Config{Root: dir, DisableTools: []string{"history_search"}}}
	sc, err := a.newACPSession(dir)
	if err != nil {
		t.Fatalf("newACPSession: %v", err)
	}
	defer sc.Close()
	if _, ok := sc.Registry.Get("history_search"); ok {
		t.Fatal("--disable-tools history_search 应让 ACP 会话里也不出现")
	}
	if _, ok := sc.Registry.Get("history_read"); ok {
		t.Fatal("--disable-tools history_search 应连带关掉共用索引的 history_read")
	}
}
