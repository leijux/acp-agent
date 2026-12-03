package main

import (
	"bufio"
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/leijux/acp-agent/internal/agent"
	"github.com/leijux/acp-agent/internal/sessiondb"
)

// useTempData 把 DataDir 指向临时目录，避免污染真实会话。
func useTempData(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("ACP_AGENT_DATA", dir)
	return dir
}

func TestSessionStoreIsolatesByRoot(t *testing.T) {
	useTempData(t)
	a := newSessionStore(filepath.Join(t.TempDir(), "projA"))
	b := newSessionStore(filepath.Join(t.TempDir(), "projB"))

	if a.key() == b.key() {
		t.Fatalf("不同目录得到相同 key: %s", a.key())
	}
	if a.key() == newSessionStore("/definitely/other").key() {
		t.Fatal("key 冲突")
	}
	if a.dir() == b.dir() {
		t.Fatalf("两个项目写进了同一个目录: %s", a.dir())
	}
	// 库文件固定在会话目录里。
	if got := filepath.Join(a.dir(), sessiondb.FileName); !strings.HasSuffix(got, sessiondb.FileName) {
		t.Fatalf("库路径不对: %s", got)
	}
}

func TestSessionStoreWritesCwdMarker(t *testing.T) {
	useTempData(t)
	root := filepath.Join(t.TempDir(), "myproject")
	s := newSessionStore(root)
	d, err := s.db()
	if err != nil {
		t.Fatalf("打开库: %v", err)
	}
	_ = d.Close()

	b, err := os.ReadFile(filepath.Join(s.dir(), ".cwd"))
	if err != nil {
		t.Fatalf("读 .cwd: %v", err)
	}
	if strings.TrimSpace(string(b)) != s.root {
		t.Fatalf(".cwd = %q, 期望 %q", strings.TrimSpace(string(b)), s.root)
	}
}

func TestSessionStoreNormalizesTrailingSeparator(t *testing.T) {
	useTempData(t)
	dir := t.TempDir()
	a := newSessionStore(dir)
	b := newSessionStore(dir + string(filepath.Separator))
	if a.key() != b.key() {
		t.Fatalf("尾部分隔符未归一: %s vs %s", a.key(), b.key())
	}
}

func TestSessionStoreKeyCaseFoldedOnWindows(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("仅 Windows 大小写不敏感")
	}
	useTempData(t)
	if newSessionStore(`D:\Proj`).key() != newSessionStore(`d:\proj`).key() {
		t.Fatal("Windows 上大小写不同应视为同一目录")
	}
}

// latest 只能看到本项目的会话，不能被别的目录「串味」。
func TestSessionStoreLatestIsScoped(t *testing.T) {
	useTempData(t)
	dirA, dirB := filepath.Join(t.TempDir(), "a"), filepath.Join(t.TempDir(), "b")
	a, b := newSessionStore(dirA), newSessionStore(dirB)

	idA := a.newID()
	if err := a.save(idA, sessionWith("hi")); err != nil {
		t.Fatal(err)
	}
	idB := b.newID()
	if err := b.save(idB, sessionWith("hello")); err != nil {
		t.Fatal(err)
	}

	if got := a.latest(); got != idA {
		t.Fatalf("a.latest() = %q, 期望 %q", got, idA)
	}
	if got := b.latest(); got != idB {
		t.Fatalf("b.latest() = %q, 期望 %q", got, idB)
	}
	// 第三个目录从没建过会话，也不该看到别人的
	if got := newSessionStore(filepath.Join(t.TempDir(), "c")).latest(); got != "" {
		t.Fatalf("空项目 latest() = %q, 期望空", got)
	}
}

// list 必须最近更新在前，并带上「几条消息 / 首条提问」，否则选择菜单没用。
func TestSessionStoreListNewestFirst(t *testing.T) {
	useTempData(t)
	s := newSessionStore(filepath.Join(t.TempDir(), "proj"))
	newest, older := twoSessions(t, s)

	infos := s.list()
	if len(infos) != 2 {
		t.Fatalf("list 返回 %d 条，期望 2", len(infos))
	}
	if infos[0].ID != newest || infos[1].ID != older {
		t.Fatalf("排序不是最近优先: %q, %q", infos[0].ID, infos[1].ID)
	}
	if infos[0].Messages != 1 || infos[1].Messages != 2 {
		t.Fatalf("消息数不对: %d, %d", infos[0].Messages, infos[1].Messages)
	}
	if got := infos[0].First; got != "先看看 go.mod" {
		t.Fatalf("首条提问 = %q", got)
	}
}

// save 用 upsert：同一个 id 再存一次只更新那一行，不会多出一条。
func TestSessionStoreSaveIsUpsert(t *testing.T) {
	useTempData(t)
	s := newSessionStore(filepath.Join(t.TempDir(), "proj"))
	id := s.newID()
	if err := s.save(id, sessionWith("第一轮")); err != nil {
		t.Fatal(err)
	}
	if err := s.save(id, sessionWith("第一轮", "第二轮")); err != nil {
		t.Fatal(err)
	}
	if infos := s.list(); len(infos) != 1 || infos[0].Messages != 2 {
		t.Fatalf("upsert 后列表 = %+v，期望 1 条 2 消息", infos)
	}
	loaded, err := s.load(id)
	if err != nil {
		t.Fatal(err)
	}
	if got := len(loaded.Messages()); got != 2 {
		t.Fatalf("回读消息数 = %d，期望 2", got)
	}
}

func TestResolveResumeByIndex(t *testing.T) {
	useTempData(t)
	s := newSessionStore(filepath.Join(t.TempDir(), "proj"))
	newest, older := twoSessions(t, s)

	if got, err := resolveResume("1", s, nil, &bytes.Buffer{}); err != nil || got != newest {
		t.Fatalf("-r 1 = %q, %v；期望 %q", got, err, newest)
	}
	if got, err := resolveResume(" 2 ", s, nil, &bytes.Buffer{}); err != nil || got != older {
		t.Fatalf("-r 2 = %q, %v；期望 %q", got, err, older)
	}
}

func TestResolveResumeOutOfRange(t *testing.T) {
	useTempData(t)
	s := newSessionStore(filepath.Join(t.TempDir(), "proj"))
	twoSessions(t, s)
	for _, sel := range []string{"0", "3", "-1"} {
		if _, err := resolveResume(sel, s, nil, &bytes.Buffer{}); err == nil {
			t.Fatalf("-r %s 应该报错", sel)
		}
	}
}

// 非数字的选择器原样当 id 传：与 --session 走同一条加载逻辑。
func TestResolveResumeIDPassthrough(t *testing.T) {
	useTempData(t)
	s := newSessionStore(filepath.Join(t.TempDir(), "proj"))
	if got, err := resolveResume("session-abc", s, nil, &bytes.Buffer{}); err != nil || got != "session-abc" {
		t.Fatalf("id 直传 = %q, %v", got, err)
	}
}

// 裸 -r 没有交互通道时只能报错：绝不能去抢 stdin。
func TestResolveResumeBareNeedsTerminal(t *testing.T) {
	useTempData(t)
	s := newSessionStore(filepath.Join(t.TempDir(), "proj"))
	twoSessions(t, s)
	if _, err := resolveResume("", s, nil, &bytes.Buffer{}); err == nil {
		t.Fatal("裸 -r 在无交互通道时应该报错")
	}
}

func TestResolveResumePicker(t *testing.T) {
	useTempData(t)
	s := newSessionStore(filepath.Join(t.TempDir(), "proj"))
	newest, older := twoSessions(t, s)

	cases := []struct {
		input string
		want  string
	}{
		{"\n", newest}, // 直接回车 = 最近一条
		{"2\n", older},
		{"q\n", ""}, // 取消 = 新会话
	}
	for _, c := range cases {
		var out bytes.Buffer
		got, err := resolveResume("", s, bufio.NewReader(strings.NewReader(c.input)), &out)
		if err != nil {
			t.Fatalf("输入 %q: %v", c.input, err)
		}
		if got != c.want {
			t.Fatalf("输入 %q 得到 %q，期望 %q", c.input, got, c.want)
		}
		if !strings.Contains(out.String(), "历史会话") {
			t.Fatalf("没有打印列表: %q", out.String())
		}
	}

	if _, err := resolveResume("", s, bufio.NewReader(strings.NewReader("9\n")), &bytes.Buffer{}); err == nil {
		t.Fatal("无效编号应该报错")
	}
}

// 本项目没有会话时，裸 -r 不该报错：直接开新会话。
func TestResolveResumePickerNoSessions(t *testing.T) {
	useTempData(t)
	s := newSessionStore(filepath.Join(t.TempDir(), "proj"))
	var out bytes.Buffer
	got, err := resolveResume("", s, bufio.NewReader(strings.NewReader("\n")), &out)
	if err != nil || got != "" {
		t.Fatalf("空项目 = %q, %v；期望空 id + 无错误", got, err)
	}
	if !strings.Contains(out.String(), "还没有历史会话") {
		t.Fatalf("提示不对: %q", out.String())
	}
}

// 同一时间戳（时钟粒度粗）分配两个 id 必须得到两个会话：以前直接拼时间戳，
// 第二个会覆盖第一个 —— 真机上表现成「只列得出 1 个会话」「-r 2 超出范围」。
func TestNewIDAvoidsTimestampCollision(t *testing.T) {
	useTempData(t)
	s := newSessionStore(filepath.Join(t.TempDir(), "proj"))
	now := time.Now()

	first := s.newIDAt(now)
	if err := s.save(first, sessionWith("a")); err != nil {
		t.Fatal(err)
	}
	second := s.newIDAt(now) // 关键：同一个 now
	if second == first {
		t.Fatalf("两次分配撞到同一个 id: %s", first)
	}
	if err := s.save(second, sessionWith("b")); err != nil {
		t.Fatal(err)
	}
	if infos := s.list(); len(infos) != 2 {
		t.Fatalf("list = %d 条，期望 2: %+v", len(infos), infos)
	}
}

// 升级兼容：旧版把会话写成 JSONL 文件，第一次打开库时要导进来。
func TestSessionStoreImportsLegacyJSONL(t *testing.T) {
	useTempData(t)
	s := newSessionStore(filepath.Join(t.TempDir(), "proj"))
	if err := os.MkdirAll(s.dir(), 0o755); err != nil {
		t.Fatal(err)
	}
	// 旧格式：<dir>/session-legacy.jsonl
	old := agent.NewSession()
	if _, err := old.Append(agent.TextMessage("老会话")); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(s.dir(), "session-legacy.jsonl")
	if err := old.Save(path); err != nil {
		t.Fatal(err)
	}

	if got := s.latest(); got != "session-legacy" {
		t.Fatalf("未迁移旧文件: latest = %q", got)
	}
	if infos := s.list(); len(infos) != 1 || infos[0].Messages != 1 {
		t.Fatalf("迁移后的列表不对: %+v", infos)
	}
	// 迁移过的文件改名，避免下次重复解析。
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("旧文件应已改名为 .migrated: %v", err)
	}
	if _, err := os.Stat(path + ".migrated"); err != nil {
		t.Fatalf("找不到 .migrated: %v", err)
	}
}

// 升级前的共享目录（sessions/*.jsonl）在本项目为空时也要接上。
func TestSessionStoreImportsLegacySharedDir(t *testing.T) {
	useTempData(t)
	legacy := legacyDir()
	if err := os.MkdirAll(legacy, 0o755); err != nil {
		t.Fatal(err)
	}
	old := agent.NewSession()
	if _, err := old.Append(agent.TextMessage("升级前的会话")); err != nil {
		t.Fatal(err)
	}
	if err := old.Save(filepath.Join(legacy, "session-old.jsonl")); err != nil {
		t.Fatal(err)
	}

	s := newSessionStore(filepath.Join(t.TempDir(), "newproj"))
	if got := s.latest(); got != "session-old" {
		t.Fatalf("未回退到旧共享目录: got %q", got)
	}
}

// ---------- 小工具 ----------

func sessionWith(texts ...string) *agent.Session {
	s := agent.NewSession()
	for _, txt := range texts {
		_, _ = s.Append(agent.TextMessage(txt))
	}
	return s
}

// twoSessions 在本项目库里放两个会话，返回 (更新的, 更旧的)。
func twoSessions(t *testing.T, s sessionStore) (newest, older string) {
	t.Helper()
	older = s.newIDAt(time.Now().Add(-time.Hour))
	if err := s.save(older, sessionWith("跑一下测试", "再修一下失败的那个")); err != nil {
		t.Fatal(err)
	}
	newest = s.newID()
	if err := s.save(newest, sessionWith("先看看 go.mod")); err != nil {
		t.Fatal(err)
	}
	return newest, older
}
