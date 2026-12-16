package sessionindex

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/leijux/acp-agent/internal/agent"
	"github.com/leijux/acp-agent/internal/sessiondb"
)

// seedOne 往 <sessionsRoot>/<lib(root)> 里写一个指定 id 的会话（消息成对 user/assistant）。
func seedOne(t *testing.T, sessionsRoot, root, id string, turns [][2]string) {
	t.Helper()
	db, err := sessiondb.Open(filepath.Join(sessionsRoot, sessionIndexKey(root)))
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
	if err := db.SaveSession(id, root, turns[0][0], sess); err != nil {
		t.Fatalf("save: %v", err)
	}
}

// TestListRecentSessions：query 留空走 List —— 只读 sessions 表，按最近更新倒序，
// 支持 root / since 过滤，Limit 只限条数、Total 仍是全量。
func TestListRecentSessions(t *testing.T) {
	sessionsRoot := t.TempDir()
	seedOne(t, sessionsRoot, `E:\proj\one`, "s-old", [][2]string{{"旧会话", "好"}})
	seedOne(t, sessionsRoot, `E:\proj\one`, "s-new", [][2]string{{"新会话", "好"}})
	seedOne(t, sessionsRoot, `E:\proj\two`, "s-other", [][2]string{{"别的项目", "好"}})

	x := newIndex(t)
	if _, err := x.Sync(sessionsRoot); err != nil {
		t.Fatalf("sync: %v", err)
	}
	// 排序断言不该依赖几次 SaveSession 之间那点时间差：把 updated_at 钉死。
	base := time.Now().Add(-3 * time.Hour)
	for id, at := range map[string]time.Time{
		"s-old":   base,
		"s-other": base.Add(time.Hour),
		"s-new":   base.Add(2 * time.Hour),
	} {
		if _, err := x.db.Exec(`UPDATE sessions SET updated_at=? WHERE id=?`, at.UnixNano(), id); err != nil {
			t.Fatalf("钉 updated_at: %v", err)
		}
	}

	res, err := x.List(Query{Root: `E:\proj\one`})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if res.Mode != "list" || res.Total != 2 || len(res.Sessions) != 2 {
		t.Fatalf("应列出本项目 2 个会话: %+v", res)
	}
	if res.Sessions[0].SessionID != "s-new" || res.Sessions[1].SessionID != "s-old" {
		t.Fatalf("应按最近更新倒序: %+v", res.Sessions)
	}
	if res.Sessions[0].Title != "新会话" || res.Sessions[0].Msgs != 2 {
		t.Fatalf("会话元数据不对: %+v", res.Sessions[0])
	}

	all, _ := x.List(Query{})
	if all.Total != 3 || len(all.Sessions) != 3 || all.Sessions[0].SessionID != "s-new" {
		t.Fatalf("不传 Root 应列全部项目: %+v", all)
	}

	lim, _ := x.List(Query{Limit: 1})
	if len(lim.Sessions) != 1 || lim.Total != 3 {
		t.Fatalf("Limit 只限条数，Total 仍是全量: %+v", lim)
	}

	since, _ := x.List(Query{Since: base.Add(90 * time.Minute)})
	if since.Total != 1 || len(since.Sessions) != 1 || since.Sessions[0].SessionID != "s-new" {
		t.Fatalf("since 过滤不对: %+v", since)
	}
}

// TestReadTailRangeAndRole：history_read 的底层 —— tail / from-to / role / limit /
// 截断 / 空结果与未知会话的区别。
func TestReadTailRangeAndRole(t *testing.T) {
	sessionsRoot := t.TempDir()
	seedOne(t, sessionsRoot, `E:\proj\one`, "s-r", [][2]string{
		{"第一问", "第一答"},
		{"第二问", "第二答"},
	})
	x := newIndex(t)
	if _, err := x.Sync(sessionsRoot); err != nil {
		t.Fatalf("sync: %v", err)
	}
	// idx：0 user 第一问 / 1 assistant 第一答 / 2 user 第二问 / 3 assistant 第二答

	msgs, err := x.Read(ReadQuery{SessionID: "s-r", Tail: 2})
	if err != nil {
		t.Fatalf("read tail: %v", err)
	}
	if len(msgs) != 2 || msgs[0].Index != 2 || msgs[1].Index != 3 {
		t.Fatalf("tail=2 应是最后两条且按 idx 升序: %+v", msgs)
	}
	if msgs[0].Role != "user" || msgs[1].Role != "assistant" || msgs[1].Text != "第二答" {
		t.Fatalf("tail 内容不对: %+v", msgs)
	}

	msgs, _ = x.Read(ReadQuery{SessionID: "s-r", From: 1, To: 2})
	if len(msgs) != 2 || msgs[0].Index != 1 || msgs[1].Index != 2 {
		t.Fatalf("from/to 闭区间不对: %+v", msgs)
	}

	msgs, _ = x.Read(ReadQuery{SessionID: "s-r", Role: "user"})
	if len(msgs) != 2 || msgs[0].Text != "第一问" || msgs[1].Text != "第二问" {
		t.Fatalf("role=user 过滤不对: %+v", msgs)
	}

	msgs, _ = x.Read(ReadQuery{SessionID: "s-r", Limit: 1})
	if len(msgs) != 1 || msgs[0].Index != 0 {
		t.Fatalf("limit=1 应只给第一条: %+v", msgs)
	}

	msgs, _ = x.Read(ReadQuery{SessionID: "s-r", Tail: 1, MaxBytes: 4})
	if len(msgs) != 1 || !msgs[0].Truncated || !strings.Contains(msgs[0].Text, "已截断") {
		t.Fatalf("超过 MaxBytes 应截断并标记: %+v", msgs)
	}

	if _, err := x.Read(ReadQuery{SessionID: "nope"}); err == nil {
		t.Fatal("索引里没有的会话应报错（否则会被当成空会话）")
	}
	if _, err := x.Read(ReadQuery{SessionID: "s-r", Role: "x"}); err == nil {
		t.Fatal("未知 role 应报错")
	}
	if _, err := x.Read(ReadQuery{SessionID: "  "}); err == nil {
		t.Fatal("空 session_id 应报错")
	}
	// 会话存在、区间内没消息：空结果不是错误
	if msgs, err := x.Read(ReadQuery{SessionID: "s-r", From: 99}); err != nil || len(msgs) != 0 {
		t.Fatalf("空区间应返回 (nil, nil): %v %+v", err, msgs)
	}
}
