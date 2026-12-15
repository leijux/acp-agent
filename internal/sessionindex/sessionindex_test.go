package sessionindex

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/leijux/acp-agent/internal/agent"
	"github.com/leijux/acp-agent/internal/sessiondb"
)

// newMainLib 造一个分区库并写入一个会话（消息成对：user/assistant）。
// 返回 (sessionsRoot, lib 目录名, 会话 id)。
func newMainLib(t *testing.T, root string, turns [][2]string) (string, string, string) {
	t.Helper()
	sessionsRoot := t.TempDir()
	lib := sessionIndexKey(root)
	dir := filepath.Join(sessionsRoot, lib)
	db, err := sessiondb.Open(dir)
	if err != nil {
		t.Fatalf("open 主库: %v", err)
	}
	defer db.Close()

	sess := agent.NewSession()
	for _, tp := range turns {
		if _, err := sess.Append(&agent.UserMessage{Content: []agent.Block{agent.TextBlock{Text: tp[0]}}, At: time.Now().UnixMilli()}); err != nil {
			t.Fatalf("append user: %v", err)
		}
		if _, err := sess.Append(&agent.AssistantMessage{Content: []agent.Block{agent.TextBlock{Text: tp[1]}}, At: time.Now().UnixMilli()}); err != nil {
			t.Fatalf("append assistant: %v", err)
		}
	}
	id := fmt.Sprintf("session-test-%d", time.Now().UnixNano())
	if err := db.SaveSession(id, root, turns[0][0], sess); err != nil {
		t.Fatalf("save: %v", err)
	}
	return sessionsRoot, lib, id
}

func sessionIndexKey(root string) string {
	// 与 cmd 层一致：sha1(normRoot(root))[:12]。测试里只需「同 root 同 key」，
	// 所以直接用 normRoot 的十六进制前缀（不必与生产完全同算法）。
	h := normRoot(root)
	sum := 0
	for _, r := range h {
		sum = sum*131 + int(r)
	}
	if sum < 0 {
		sum = -sum
	}
	return fmt.Sprintf("%012x", sum%0xffffffffffff)
}

func newIndex(t *testing.T) *Index {
	t.Helper()
	x, err := Open(filepath.Join(t.TempDir(), "index.db"))
	if err != nil {
		t.Fatalf("open index: %v", err)
	}
	t.Cleanup(func() { x.Close() })
	return x
}

// TestSyncAndSearch 是主路径：索引 → 中文 3 字命中 → 会话聚合 → 片段。
func TestSyncAndSearch(t *testing.T) {
	sessionsRoot, _, id := newMainLib(t, `E:\proj\demo`, [][2]string{
		{"排查一下 tui 表格渲染显示有问题", "找到两个确定性 bug：宽度算法与终端不一致"},
		{"那把它修掉", "已经改成委托 ansi.StringWidth，并加了回归测试"},
	})
	x := newIndex(t)
	st, err := x.Sync(sessionsRoot)
	if err != nil {
		t.Fatalf("sync: %v", err)
	}
	if st.Sessions != 1 || st.Reindexed != 1 || st.Libs != 1 {
		t.Fatalf("统计不对: %+v", st)
	}

	res, err := x.Search(Query{Text: "表格渲染", Root: `E:\proj\demo`})
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if res.Mode != "fts" {
		t.Fatalf("3 个字应走 FTS，实际 %q", res.Mode)
	}
	if len(res.Sessions) != 1 {
		t.Fatalf("应命中 1 个会话: %+v", res.Sessions)
	}
	s := res.Sessions[0]
	if s.SessionID != id || s.Root != normRoot(`E:\proj\demo`) {
		t.Fatalf("会话元数据不对: %+v", s)
	}
	if len(s.Hits) == 0 || !strings.Contains(s.Hits[0].Snippet, "表格渲染") {
		t.Fatalf("片段应包含关键词: %+v", s.Hits)
	}
	if s.Hits[0].Role != "user" {
		t.Fatalf("首条命中应是 user: %+v", s.Hits[0])
	}

	// 2 个字走 LIKE 兜底
	res2, err := x.Search(Query{Text: "表格"})
	if err != nil {
		t.Fatalf("search 2 字: %v", err)
	}
	if res2.Mode != "like" || len(res2.Sessions) != 1 {
		t.Fatalf("2 字应走 LIKE 并命中: %+v", res2)
	}

	// 不存在的词
	res3, _ := x.Search(Query{Text: "绝对不存在的词汇"})
	if len(res3.Sessions) != 0 {
		t.Fatalf("不该命中: %+v", res3)
	}
}

// TestSyncIncremental 只重建变化的会话，未变的跳过。
func TestSyncIncremental(t *testing.T) {
	sessionsRoot, lib, _ := newMainLib(t, `E:\proj\inc`, [][2]string{{"第一轮问", "第一轮答"}})
	x := newIndex(t)
	if st, _ := x.Sync(sessionsRoot); st.Reindexed != 1 {
		t.Fatalf("首次应索引 1 个: %+v", st)
	}
	st, err := x.Sync(sessionsRoot)
	if err != nil {
		t.Fatalf("二次 sync: %v", err)
	}
	if st.Reindexed != 0 {
		t.Fatalf("没变化不该重建（会白烧 CPU）: %+v", st)
	}

	// 追加一轮 → 只重建这一个会话
	dir := filepath.Join(sessionsRoot, lib)
	db, err := sessiondb.Open(dir)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	rows, err := db.List(`E:\proj\inc`, 10)
	if err != nil || len(rows) != 1 {
		t.Fatalf("list: %v %+v", err, rows)
	}
	sess, err := db.LoadSession(rows[0].ID)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if _, err := sess.Append(&agent.UserMessage{Content: []agent.Block{agent.TextBlock{Text: "第二轮问"}}, At: time.Now().UnixMilli()}); err != nil {
		t.Fatalf("append: %v", err)
	}
	if err := db.SaveSession(rows[0].ID, `E:\proj\inc`, "第二轮问", sess); err != nil {
		t.Fatalf("save: %v", err)
	}
	db.Close()

	st, err = x.Sync(sessionsRoot)
	if err != nil {
		t.Fatalf("三次 sync: %v", err)
	}
	if st.Reindexed != 1 {
		t.Fatalf("变化的会话应重建 1 个: %+v", st)
	}
	res, _ := x.Search(Query{Text: "第二轮问"})
	if len(res.Sessions) != 1 {
		t.Fatalf("新内容应可搜: %+v", res)
	}
}

// TestSyncSkipsUnchangedLibs：库级指纹命中时整库跳过（333 个库全扫要 4-5 秒，
// 而 --search 每次都同步一次）。
func TestSyncSkipsUnchangedLibs(t *testing.T) {
	sessionsRoot, _, _ := newMainLib(t, `E:\proj\skip`, [][2]string{{"跳过测试内容", "回答"}})
	x := newIndex(t)
	st1, err := x.Sync(sessionsRoot)
	if err != nil {
		t.Fatalf("sync1: %v", err)
	}
	if st1.Reindexed != 1 || st1.Skipped != 0 {
		t.Fatalf("首次应索引 1: %+v", st1)
	}
	st2, err := x.Sync(sessionsRoot)
	if err != nil {
		t.Fatalf("sync2: %v", err)
	}
	if st2.Skipped != 1 || st2.Reindexed != 0 {
		t.Fatalf("指纹没变应整库跳过: %+v", st2)
	}
	if st2.Sessions != 1 {
		t.Fatalf("跳过的库也要算进会话总数: %d", st2.Sessions)
	}
	if res, _ := x.Search(Query{Text: "跳过测试内容"}); len(res.Sessions) != 1 {
		t.Fatalf("跳过后仍应可搜: %+v", res)
	}
}

// TestSyncRemovesDeleted：主库删了会话，索引也要删（否则 --search 出幽灵结果）。
func TestSyncRemovesDeleted(t *testing.T) {
	sessionsRoot, lib, id := newMainLib(t, `E:\proj\del`, [][2]string{{"要删掉的会话", "回答"}})
	x := newIndex(t)
	if _, err := x.Sync(sessionsRoot); err != nil {
		t.Fatalf("sync: %v", err)
	}
	db, err := sessiondb.Open(filepath.Join(sessionsRoot, lib))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if err := db.Delete(id); err != nil {
		t.Fatalf("delete: %v", err)
	}
	db.Close()

	st, err := x.Sync(sessionsRoot)
	if err != nil {
		t.Fatalf("sync2: %v", err)
	}
	if st.Removed != 1 {
		t.Fatalf("应清理 1 个: %+v", st)
	}
	if res, _ := x.Search(Query{Text: "要删掉的会话"}); len(res.Sessions) != 0 {
		t.Fatalf("删掉的会话不该还能搜到: %+v", res)
	}
}

// TestToolOutputHiddenByDefault：工具输出默认不参与匹配，--include-tools 才放行。
func TestToolOutputHiddenByDefault(t *testing.T) {
	sessionsRoot := t.TempDir()
	lib := sessionIndexKey(`E:\proj\tool`)
	db, err := sessiondb.Open(filepath.Join(sessionsRoot, lib))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer db.Close()
	sess := agent.NewSession()
	if _, err := sess.Append(&agent.UserMessage{Content: []agent.Block{agent.TextBlock{Text: "跑一下测试"}}, At: time.Now().UnixMilli()}); err != nil {
		t.Fatalf("append: %v", err)
	}
	// 必须先有一条带 toolCall 的 assistant：normalizeToolPairs 会把没有配对的
	// toolResult 丢掉（那是给 provider 的合法性保证），不配对就永远搜不到。
	if _, err := sess.Append(&agent.AssistantMessage{
		Content: []agent.Block{agent.ToolCallBlock{ID: "t1", Name: "bash", Arguments: map[string]any{"command": "go test ./..."}}},
		At:      time.Now().UnixMilli(),
	}); err != nil {
		t.Fatalf("append assistant: %v", err)
	}
	if _, err := sess.Append(&agent.ToolResultMessage{
		ToolCallID: "t1", ToolName: "bash",
		Content: []agent.Block{agent.TextBlock{Text: "FAIL TestBundleDigest 摘要不匹配"}},
		IsError: true, At: time.Now().UnixMilli(),
	}); err != nil {
		t.Fatalf("append tool: %v", err)
	}
	if err := db.SaveSession("session-tool-1", `E:\proj\tool`, "跑一下测试", sess); err != nil {
		t.Fatalf("save: %v", err)
	}

	x := newIndex(t)
	if _, err := x.Sync(sessionsRoot); err != nil {
		t.Fatalf("sync: %v", err)
	}
	// 只在工具输出里的词：工具输出**彻底不入索引**（不占体积、不出噪声），
	// 所以 include_tools 与 role=tool 一律搜不到。
	if res, _ := x.Search(Query{Text: "摘要不匹配"}); len(res.Sessions) != 0 {
		t.Fatalf("工具输出不该命中: %+v", res)
	}
	if res, _ := x.Search(Query{Text: "摘要不匹配", IncludeTools: true}); len(res.Sessions) != 0 {
		t.Fatalf("工具输出已不入索引，include_tools 不该再命中: %+v", res)
	}
	if res, _ := x.Search(Query{Text: "摘要不匹配", Role: "tool"}); len(res.Sessions) != 0 {
		t.Fatalf("role=tool 也不该命中: %+v", res)
	}
	// 人说的话仍然可搜
	if res, _ := x.Search(Query{Text: "跑一下测试"}); len(res.Sessions) != 1 {
		t.Fatalf("正文应可搜: %+v", res)
	}
}

// TestSearchRootAndSince 过滤条件。
func TestSearchRootAndSince(t *testing.T) {
	rootA := `E:\proj\a`
	rootB := `E:\proj\b`
	sessionsRootA, libA, _ := newMainLib(t, rootA, [][2]string{{"共同关键字节流", "A 的答"}})
	sessionsRootB, libB, _ := newMainLib(t, rootB, [][2]string{{"共同关键字节流", "B 的答"}})

	// 合并到同一个 sessionsRoot
	merged := t.TempDir()
	for _, item := range []struct{ src, lib string }{{sessionsRootA, libA}, {sessionsRootB, libB}} {
		if err := os.MkdirAll(filepath.Join(merged, item.lib), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := copyFile(filepath.Join(item.src, item.lib, "sessions.db"), filepath.Join(merged, item.lib, "sessions.db")); err != nil {
			t.Fatal(err)
		}
	}

	x := newIndex(t)
	if _, err := x.Sync(merged); err != nil {
		t.Fatalf("sync: %v", err)
	}
	all, _ := x.Search(Query{Text: "共同关键字流"})
	if len(all.Sessions) != 0 {
		t.Fatalf("这个词不该命中（词在正文里是「关键字节流」）: %+v", all)
	}
	both, _ := x.Search(Query{Text: "关键字节流"})
	if len(both.Sessions) != 2 {
		t.Fatalf("应命中 2 个项目: %+v", both)
	}
	onlyA, _ := x.Search(Query{Text: "关键字节流", Root: rootA})
	if len(onlyA.Sessions) != 1 || onlyA.Sessions[0].Root != normRoot(rootA) {
		t.Fatalf("限制项目应只命中 A: %+v", onlyA)
	}
	future, _ := x.Search(Query{Text: "关键字节流", Since: time.Now().Add(time.Hour)})
	if len(future.Sessions) != 0 {
		t.Fatalf("--since 未来不该命中: %+v", future)
	}
}

// TestRebuild 清空后重建仍可用。
func TestRebuild(t *testing.T) {
	sessionsRoot, _, _ := newMainLib(t, `E:\proj\rb`, [][2]string{{"重建测试内容", "回答"}})
	x := newIndex(t)
	if _, err := x.Sync(sessionsRoot); err != nil {
		t.Fatalf("sync: %v", err)
	}
	st, err := x.Rebuild(sessionsRoot)
	if err != nil {
		t.Fatalf("rebuild: %v", err)
	}
	if st.Reindexed != 1 {
		t.Fatalf("重建应索引 1 个: %+v", st)
	}
	if res, _ := x.Search(Query{Text: "重建测试内容"}); len(res.Sessions) != 1 {
		t.Fatalf("重建后应可搜: %+v", res)
	}
}

// TestSearchQuoteInjection：用户输入里的 FTS 元字符不能被当成语法。
func TestSearchQuoteInjection(t *testing.T) {
	sessionsRoot, _, _ := newMainLib(t, `E:\proj\q`, [][2]string{{`他写了 a - b AND "c" 这种怪文本`, "回答"}})
	x := newIndex(t)
	if _, err := x.Sync(sessionsRoot); err != nil {
		t.Fatalf("sync: %v", err)
	}
	for _, q := range []string{`a - b`, `"c"`, `a AND b`, `*`} {
		if _, err := x.Search(Query{Text: q}); err != nil {
			t.Fatalf("查询 %q 报错（元字符没转义）: %v", q, err)
		}
	}
}

func copyFile(src, dst string) error {
	data, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	return os.WriteFile(dst, data, 0o644)
}
