package main

import (
	"testing"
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
}
