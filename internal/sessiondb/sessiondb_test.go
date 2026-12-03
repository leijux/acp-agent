package sessiondb

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/leijux/acp-agent/internal/agent"
)

func openTest(t *testing.T) *DB {
	t.Helper()
	d, err := Open(filepath.Join(t.TempDir(), "sessions"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return d
}

func sessionWith(texts ...string) *agent.Session {
	s := agent.NewSession()
	for _, txt := range texts {
		_, _ = s.Append(agent.TextMessage(txt))
	}
	return s
}

func TestSaveLoadRoundtrip(t *testing.T) {
	d := openTest(t)
	sess := sessionWith("你好", "第二轮")
	sess.SetKernelState([]byte(`{"blocks":[]}`))

	if err := d.SaveSession("s1", "/proj", "你好", sess); err != nil {
		t.Fatalf("SaveSession: %v", err)
	}
	got, err := d.LoadSession("s1")
	if err != nil {
		t.Fatalf("LoadSession: %v", err)
	}
	if n := len(got.Messages()); n != 2 {
		t.Fatalf("消息数 = %d, want 2", n)
	}
	if string(got.KernelState()) != `{"blocks":[]}` {
		t.Fatalf("kernel state 没恢复: %q", got.KernelState())
	}
	// 落盘后 UUID 与 leaf 也要在：接着写一条必须挂在原 leaf 下。
	if got.LeafID() == "" {
		t.Fatal("leaf 没恢复")
	}
}

// 同一 id 再存一次是更新，不是新增；列表里不该出现两行。
func TestSaveIsUpsert(t *testing.T) {
	d := openTest(t)
	if err := d.SaveSession("s1", "/proj", "一", sessionWith("一")); err != nil {
		t.Fatal(err)
	}
	if err := d.SaveSession("s1", "/proj", "一", sessionWith("一", "二")); err != nil {
		t.Fatal(err)
	}
	list, err := d.List("/proj", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].Messages != 2 {
		t.Fatalf("list = %+v, want 1 条 2 消息", list)
	}
}

// 列表按 root 分区、按更新时间倒序：-c 接错项目是最难受的 bug。
func TestListScopedAndOrdered(t *testing.T) {
	d := openTest(t)
	for _, c := range []struct{ id, root, title string }{
		{"a1", "/a", "A 的第一个"},
		{"a2", "/a", "A 的第二个"},
		{"b1", "/b", "B 的"},
	} {
		if err := d.SaveSession(c.id, c.root, c.title, sessionWith(c.title)); err != nil {
			t.Fatal(err)
		}
	}
	list, err := d.List("/a", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 {
		t.Fatalf("A 项目 list = %d 条, want 2", len(list))
	}
	if list[0].ID != "a2" {
		t.Fatalf("最近更新的应在前: %+v", list)
	}
	if list[0].Title != "A 的第二个" {
		t.Fatalf("title = %q", list[0].Title)
	}
	// 限制条数生效。
	if list, err := d.List("/a", 1); err != nil || len(list) != 1 {
		t.Fatalf("limit=1 → %d 条, err=%v", len(list), err)
	}
	if id, ok, err := d.Latest("/a"); err != nil || !ok || id != "a2" {
		t.Fatalf("Latest = %q, %v, %v", id, ok, err)
	}
	if _, ok, err := d.Latest("/nope"); err != nil || ok {
		t.Fatalf("空项目 Latest 应为 false: ok=%v err=%v", ok, err)
	}
}

func TestLoadMissing(t *testing.T) {
	d := openTest(t)
	if _, err := d.Load("nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
	if ok, err := d.Has("nope"); err != nil || ok {
		t.Fatalf("Has 对不存在的会话应为 false: ok=%v err=%v", ok, err)
	}
}

func TestDeleteAndMeta(t *testing.T) {
	d := openTest(t)
	if err := d.SaveSession("s1", "/p", "t", sessionWith("x")); err != nil {
		t.Fatal(err)
	}
	if err := d.Delete("s1"); err != nil {
		t.Fatal(err)
	}
	if ok, _ := d.Has("s1"); ok {
		t.Fatal("删除后 Has 应为 false")
	}
	// 删除不存在的会话不算错（重试友好）。
	if err := d.Delete("s1"); err != nil {
		t.Fatalf("重复删除应幂等: %v", err)
	}

	if _, ok, err := d.Meta("k"); err != nil || ok {
		t.Fatalf("缺失的 meta: ok=%v err=%v", ok, err)
	}
	if err := d.SetMeta("k", "v"); err != nil {
		t.Fatal(err)
	}
	if v, ok, err := d.Meta("k"); err != nil || !ok || v != "v" {
		t.Fatalf("Meta = %q, %v, %v", v, ok, err)
	}
}

// 关掉再开（进程重启）后数据还在：这是换 SQLite 的核心收益。
func TestReopenKeepsData(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "sessions")
	d, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.SaveSession("s1", "/p", "t", sessionWith("持久化")); err != nil {
		t.Fatal(err)
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}

	d2, err := Open(dir)
	if err != nil {
		t.Fatalf("重新打开: %v", err)
	}
	defer d2.Close()
	if ok, err := d2.Has("s1"); err != nil || !ok {
		t.Fatalf("重开后会话丢了: ok=%v err=%v", ok, err)
	}
	if s, err := d2.LoadSession("s1"); err != nil || len(s.Messages()) != 1 {
		t.Fatalf("重开后读取: %v, %d 条", err, len(s.Messages()))
	}
}

// 空 id 直接拒绝：否则会写出一个谁也召回不了的行。
func TestSaveRejectsEmptyID(t *testing.T) {
	d := openTest(t)
	if err := d.Save("", "/p", "t", 0, []byte("{}")); err == nil {
		t.Fatal("空 id 应报错")
	}
}

// 同一个工作目录的不同写法必须能互相查回来：root 是分区键，写法不一致就会
// 「库在、会话也在，-c 却报没有历史」。尾斜杠与 `.` 段靠 filepath.Clean 归一，
// 两个平台都能测。
func TestRootSpellingIsNormalized(t *testing.T) {
	d := openTest(t)
	sep := string(os.PathSeparator)
	base := filepath.Join(t.TempDir(), "proj")

	if err := d.SaveSession("s1", base+sep+".", "标题", sessionWith("hi")); err != nil {
		t.Fatalf("SaveSession: %v", err)
	}
	for _, q := range []string{base, base + sep, base + sep + "." + sep} {
		if id, ok, err := d.Latest(q); err != nil || !ok || id != "s1" {
			t.Fatalf("Latest(%q) = %q, %v, %v；期望 s1", q, id, ok, err)
		}
		if got, err := d.List(q, 10); err != nil || len(got) != 1 || got[0].ID != "s1" {
			t.Fatalf("List(%q) = %v, %v；期望只有 s1", q, got, err)
		}
	}
}

// Windows 上大小写折叠：cwd 的 `E:\Proj` 与用户手写的 `--root e:\proj`
// 是同一个项目（Linux 上则是两个目录，不归一）。
func TestRootCaseFoldedOnWindows(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("只有 Windows 的路径大小写不敏感")
	}
	d := openTest(t)
	if err := d.SaveSession("s1", `D:\Proj`, "t", sessionWith("hi")); err != nil {
		t.Fatalf("SaveSession: %v", err)
	}
	if id, ok, err := d.Latest(`d:\proj`); err != nil || !ok || id != "s1" {
		t.Fatalf("Latest = %q, %v, %v；大小写不同的同一目录应命中", id, ok, err)
	}
}
