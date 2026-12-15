package sessionindex

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writePi 造一个 pi 会话文件：首行 session 头 + n 条 message。
func writePi(t *testing.T, dir, slug, name, cwd string, lines ...string) string {
	t.Helper()
	sub := filepath.Join(dir, slug)
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(sub, name+".jsonl")
	// cwd 里的反斜杠必须转义，否则 json 解析失败（那会退化成从目录名反推）
	cwdJSON := strings.ReplaceAll(cwd, "\\", "\\\\")
	body := `{"type":"session","version":3,"id":"x","timestamp":"2026-09-16T04:34:50.442Z","cwd":"` + cwdJSON + `"}` + "\n"
	for _, l := range lines {
		body += l + "\n"
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func msg(role, text string) string {
	return `{"type":"message","id":"m1","timestamp":"2026-09-16T04:44:39.226Z","message":{"role":"` + role + `","content":[{"type":"text","text":"` + text + `"}]}}`
}

// TestSyncPiIndexesJSONL：pi 的 jsonl 要能被索引并搜到（root 取自 session 头的 cwd）。
func TestSyncPiIndexesJSONL(t *testing.T) {
	piDir := t.TempDir()
	writePi(t, piDir, "--E--go--proj--", "2026-09-16T04-34-50-442Z_aaa", `E:\go\proj`,
		msg("user", "帮我设计一个图标"), msg("assistant", "好的，用 SVG 画一个灯塔"))
	idx, err := Open(filepath.Join(t.TempDir(), "idx.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()
	st, err := idx.SyncPi(piDir)
	if err != nil {
		t.Fatalf("SyncPi: %v", err)
	}
	if st.Reindexed != 1 {
		t.Fatalf("应索引 1 个会话，实际 %d（errs=%v）", st.Reindexed, st.Errs)
	}
	res, err := idx.Search(Query{Text: "灯塔", Limit: 5, HitsPerSession: 2})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Sessions) != 1 {
		t.Fatalf("应命中 1 个会话，实际 %d", len(res.Sessions))
	}
	s := res.Sessions[0]
	if s.Root != `e:\go\proj` {
		t.Fatalf("root 应取自 session 头并归一化小写，实际 %q", s.Root)
	}
	if s.SessionID != "2026-09-16T04-34-50-442Z_aaa" {
		t.Fatalf("会话 id 应是文件名去后缀，实际 %q", s.SessionID)
	}
}

// TestSyncPiIncrementalAndCleanup：指纹命中时不重建；文件删掉后索引里也要删。
func TestSyncPiIncrementalAndCleanup(t *testing.T) {
	piDir := t.TempDir()
	p := writePi(t, piDir, "--E--go--proj--", "s1", `E:\go\proj`, msg("user", "第一次内容"))
	idx, err := Open(filepath.Join(t.TempDir(), "idx.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()
	if _, err := idx.SyncPi(piDir); err != nil {
		t.Fatal(err)
	}
	st, err := idx.SyncPi(piDir)
	if err != nil {
		t.Fatal(err)
	}
	if st.Reindexed != 0 || st.Skipped != 1 {
		t.Fatalf("第二次应整目录跳过，实际 reindexed=%d skipped=%d", st.Reindexed, st.Skipped)
	}
	// 删文件 → 再同步要清掉
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	st, err = idx.SyncPi(piDir)
	if err != nil {
		t.Fatal(err)
	}
	if st.Removed != 1 {
		t.Fatalf("删文件后应清理 1 条，实际 %d", st.Removed)
	}
	if res, _ := idx.Search(Query{Text: "第一次内容", Limit: 5}); len(res.Sessions) != 0 {
		t.Fatalf("清理后不该再命中: %+v", res.Sessions)
	}
}

// TestSyncDoesNotWipePi：主库 Sync 的「分区消失」清理不能把 pi 的 lib 当成分区删掉。
//
// 这是实测踩到的坑：每次 --search 都先把 pi 的 139 个会话清掉、再全量重建，
// 一次同步从 0.2s 变成 6 分半。
func TestSyncDoesNotWipePi(t *testing.T) {
	sessionsRoot := t.TempDir()
	piDir := t.TempDir()
	writePi(t, piDir, "--E--go--proj--", "s1", `E:\go\proj`, msg("user", "pi 会话内容"))
	idx, err := Open(filepath.Join(t.TempDir(), "idx.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()
	if _, err := idx.SyncPi(piDir); err != nil {
		t.Fatal(err)
	}
	// 主库同步（sessionsRoot 里没有 pi| 目录）
	if _, err := idx.Sync(sessionsRoot); err != nil {
		t.Fatal(err)
	}
	if res, _ := idx.Search(Query{Text: "pi 会话内容", Limit: 5}); len(res.Sessions) != 1 {
		t.Fatalf("主库同步把 pi 的会话清掉了: %+v", res.Sessions)
	}
}

// TestSyncPiSkipsToolMessages：pi 的 toolCall / toolResult 一律不入索引。
//
// 工具输出占体积的大头（实测 269MB 里绡大多数），搜出来的也多是命令回显；
// 现在只索引人说的话与模型正文，所以 include_tools 也搜不到它们。
func TestSyncPiSkipsToolMessages(t *testing.T) {
	piDir := t.TempDir()
	toolCall := `{"type":"message","timestamp":"2026-09-16T04:44:39.226Z","message":{"role":"assistant","content":[{"type":"toolCall","id":"c1","name":"bash","arguments":{"command":"go test ./pkg/..."}},{"type":"text","text":"跑一下测试"}]}}`
	toolResult := `{"type":"message","timestamp":"2026-09-16T04:44:40.226Z","message":{"role":"toolResult","toolCallId":"c1","toolName":"bash","content":[{"type":"text","text":"FAIL TestBundleDigest 摘要不匹配"}]}}`
	writePi(t, piDir, "--E--go--proj--", "s1", `E:\go\proj`,
		msg("user", "帮我看下测试为什么红"), toolCall, toolResult)

	idx, err := Open(filepath.Join(t.TempDir(), "idx.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()
	if _, err := idx.SyncPi(piDir); err != nil {
		t.Fatal(err)
	}

	// 1) 工具参数不入索引（include_tools 也不行）
	res, err := idx.Search(Query{Text: "go test ./pkg/...", Limit: 5, IncludeTools: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Sessions) != 0 {
		t.Fatalf("toolCall 参数不该进索引: %+v", res.Sessions)
	}
	// 2) 工具输出不入索引
	res, err = idx.Search(Query{Text: "TestBundleDigest", Limit: 5, IncludeTools: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Sessions) != 0 {
		t.Fatalf("toolResult 不该进索引: %+v", res.Sessions)
	}
	// 3) 同一 assistant 消息里的正文仍然可搜
	res, err = idx.Search(Query{Text: "跑一下测试", Limit: 5})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Sessions) != 1 {
		t.Fatalf("正文应可搜: %+v", res.Sessions)
	}
	// 4) 用户文本可搜
	res, err = idx.Search(Query{Text: "测试为什么红", Limit: 5})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Sessions) != 1 {
		t.Fatalf("用户文本应可搜: %+v", res.Sessions)
	}
}

// TestSyncPiEmptyFileClearsOldIndex：文件内容被清空（只剩 session 头）后，
// 旧索引里那一条必须被覆盖掉，不能永远留着旧文本。
func TestSyncPiEmptyFileClearsOldIndex(t *testing.T) {
	piDir := t.TempDir()
	p := writePi(t, piDir, "--E--go--proj--", "s1", `E:\go\proj`, msg("user", "旧内容马上会被清掉"))
	idx, err := Open(filepath.Join(t.TempDir(), "idx.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()
	if _, err := idx.SyncPi(piDir); err != nil {
		t.Fatal(err)
	}
	// 清空成只有 session 头
	if err := os.WriteFile(p, []byte(`{"type":"session","cwd":"E:\\go\\proj"}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := idx.SyncPi(piDir); err != nil {
		t.Fatal(err)
	}
	res, _ := idx.Search(Query{Text: "旧内容马上会被清掉", Limit: 5})
	if len(res.Sessions) != 0 {
		t.Fatalf("内容清空后旧索引仍残留: %+v", res.Sessions)
	}
}
