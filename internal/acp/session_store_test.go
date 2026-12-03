package acp

import (
	"testing"

	"github.com/leijux/acp-agent/internal/agent"
	"github.com/leijux/acp-agent/internal/sessiondb"
)

// ACP 会话落库时必须带标题：会话库的 title 列是列表页标题，之前恒传空串，
// 将来想把 CLI 与 ACP 的会话列在一起时，ACP 那半边就全是空白行。
func TestSaveSessionInWritesTitle(t *testing.T) {
	dir := t.TempDir()
	s := agent.NewSession()
	if _, err := s.Append(agent.TextMessage("\n  第一行问题\n细节略")); err != nil {
		t.Fatal(err)
	}
	if err := saveSessionIn(dir, "s1", s); err != nil {
		t.Fatalf("saveSessionIn: %v", err)
	}

	db, err := sessiondb.Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()
	infos, err := db.List(dir, 5)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(infos) != 1 {
		t.Fatalf("应有 1 条会话，实际 %d", len(infos))
	}
	if infos[0].Title != "第一行问题" {
		t.Fatalf("title = %q, want 第一行问题", infos[0].Title)
	}
}
