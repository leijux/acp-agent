package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/leijux/acp-agent/internal/tools"
)

// fakeReader 是一个可控的 bashReader：Read 挂到 release 被关闭为止。
type fakeReader struct {
	started chan string
	release chan struct{}
	res     tools.ReadResult
	err     error
}

func newFakeReader() *fakeReader {
	return &fakeReader{started: make(chan string, 8), release: make(chan struct{})}
}

func (f *fakeReader) Read(ctx context.Context, id string, _ int, _ string, _ tools.WaitUntil, _ time.Duration) (tools.ReadResult, error) {
	select {
	case f.started <- id:
	default:
	}
	select {
	case <-f.release:
		return f.res, f.err
	case <-ctx.Done():
		return tools.ReadResult{}, ctx.Err()
	}
}

// 同一个会话只该挂一个 watcher：模型在 parallel 里调两次 bash_output，
// 不该换来两条唤醒消息、两次模型请求。
func TestAwaitSupervisorDedupesByID(t *testing.T) {
	r := newFakeReader()
	r.res = tools.ReadResult{Text: "done", Done: true, Next: 10}
	sup := newAwaitSupervisor(r, nil)
	ctx := context.Background()

	aw := &tools.Await{Kind: tools.AwaitBashExit, ID: "bash-1", Label: "bash-1"}
	first := sup.Submit(ctx, []*tools.Await{aw})
	second := sup.Submit(ctx, []*tools.Await{aw})
	if len(first) != 1 {
		t.Fatalf("首次 Submit 应接管 1 个，得到 %v", first)
	}
	if len(second) != 0 {
		t.Fatalf("重复 Submit 应被忽略，得到 %v", second)
	}

	<-r.started
	close(r.release)
	select {
	case got := <-sup.Wake():
		if !strings.Contains(got, `id="bash-1"`) || !strings.Contains(got, "done") {
			t.Fatalf("唤醒消息不对: %q", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("没有收到唤醒消息")
	}
	// 摘掉之后同一个会话还能再被等（重新起了命令另算）
	if again := sup.Submit(ctx, []*tools.Await{aw}); len(again) != 1 {
		t.Fatalf("结束后应允许重新等待，得到 %v", again)
	}
}

// 等待次数有上限：用完立刻回一条 budget_exhausted，而不是静默丢。
func TestAwaitSupervisorBudget(t *testing.T) {
	r := newFakeReader()
	sup := newAwaitSupervisor(r, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var accepted int
	for i := 0; i <= awaitMaxPerSession; i++ {
		aw := &tools.Await{Kind: tools.AwaitBashExit, ID: "bash-" + itoaTest(i), Label: "x"}
		if len(sup.Submit(ctx, []*tools.Await{aw})) == 1 {
			accepted++
		}
	}
	if accepted != awaitMaxPerSession {
		t.Fatalf("接管的等待数 = %d，期望 %d", accepted, awaitMaxPerSession)
	}
	close(r.release) // 放掉所有 watcher，免得它们挂在 ctx 上

	deadline := time.After(2 * time.Second)
	for {
		select {
		case msg := <-sup.Wake():
			if strings.Contains(msg, "budget_exhausted") {
				return
			}
		case <-deadline:
			t.Fatal("预算用完时没有回通知")
		}
	}
}

func itoaTest(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}

// 唤醒消息的措辞：必须写明「这是宿主通知、不是用户输入」，并带上状态。
func TestTaskNotification(t *testing.T) {
	aw := &tools.Await{Kind: tools.AwaitBashExit, ID: "bash-7", Label: "bash-7"}

	t.Run("正常退出", func(t *testing.T) {
		got := taskNotification(aw, awaitOutcome{Status: "exit", Attrs: "exitCode=0 cursor=3", Text: "ok\n"})
		for _, want := range []string{`status="exit"`, `exitCode=0`, "ok", "不是用户输入", "不要重复执行"} {
			if !strings.Contains(got, want) {
				t.Errorf("缺少 %q:\n%s", want, got)
			}
		}
	})

	t.Run("超时", func(t *testing.T) {
		got := taskNotification(aw, awaitOutcome{Status: "timeout", Attrs: "cursor=7", Text: "partial"})
		if !strings.Contains(got, `status="timeout"`) || !strings.Contains(got, "还在跑") {
			t.Errorf("超时文案不对:\n%s", got)
		}
		if !strings.Contains(got, "bash_output") || !strings.Contains(got, "bash_kill") {
			t.Errorf("超时应告诉模型怎么继续/终止:\n%s", got)
		}
	})

	t.Run("取消", func(t *testing.T) {
		got := taskNotification(aw, awaitOutcome{Status: "canceled"})
		if !strings.Contains(got, `status="canceled"`) {
			t.Errorf("取消文案不对:\n%s", got)
		}
	})

	t.Run("错误", func(t *testing.T) {
		got := taskNotification(aw, awaitOutcome{Status: "error", Text: "未知 sessionId"})
		if !strings.Contains(got, `status="error"`) || !strings.Contains(got, "未知 sessionId") {
			t.Errorf("错误文案不对:\n%s", got)
		}
	})

	t.Run("输出截断", func(t *testing.T) {
		big := strings.Repeat("字", awaitNotifyMaxChars+50)
		got := taskNotification(aw, awaitOutcome{Status: "exit", Text: big})
		if !strings.Contains(got, "输出已截断") {
			t.Error("超长输出应标注截断")
		}
		if len([]rune(got)) > awaitNotifyMaxChars+400 {
			t.Errorf("截断后仍然过大: %d rune", len([]rune(got)))
		}
	})
}

// 唤醒能力只给 TUI：ACP / 一次性 -p / --mode json|rpc 都必须为 false，
// 否则后台结果无处可去（ACP 没有 server-initiated turn）。
func TestTUIModeGating(t *testing.T) {
	cases := []struct {
		name string
		f    *flags
		cfg  Config
		want bool
	}{
		{"ACP", &flags{acpMode: true}, Config{}, false},
		{"一次性 -p", &flags{print: "x"}, Config{}, false},
		{"json 事件流", &flags{}, Config{JSONMode: true}, false},
		{"rpc", &flags{}, Config{RPCMode: true}, false},
		// 非交互（stdin/stdout 被重定向）也走不到 TUI
		{"非交互", &flags{}, Config{}, false},
	}
	for _, c := range cases {
		if got := tuiMode(c.f, c.cfg, c.name != "非交互"); got != c.want {
			t.Errorf("%s: tuiMode = %v, want %v", c.name, got, c.want)
		}
	}
}

// 真起一个后台命令，验证 supervisor + tools.BashManager 这一段真接得上：
// 等完 → 唤醒消息里带输出与退出码。（前面的单测用的是 fake reader。）
func TestAwaitSupervisorRealBash(t *testing.T) {
	reg, mgr := tools.DefaultRegistry(tools.Options{Policy: tools.DefaultPolicy()})
	tool, ok := reg.Get("bash")
	if !ok {
		t.Skip("没有 bash 工具")
	}
	res, err := tool.Execute(context.Background(), tools.Args{
		"command": "echo wake-me", "background": true,
	})
	if err != nil {
		t.Fatalf("bash: %v", err)
	}
	d, _ := res.Details.(map[string]any)
	id, _ := d["sessionId"].(string)
	if id == "" {
		t.Fatalf("缺少 sessionId: %s", res.Text())
	}

	sup := newAwaitSupervisor(mgr, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if got := sup.Submit(ctx, []*tools.Await{{Kind: tools.AwaitBashExit, ID: id, Label: id}}); len(got) != 1 {
		t.Fatalf("Submit 接管数 = %v", got)
	}
	select {
	case msg := <-sup.Wake():
		if !strings.Contains(msg, "wake-me") {
			t.Errorf("唤醒消息没带输出:\n%s", msg)
		}
		if !strings.Contains(msg, `status="exit"`) {
			t.Errorf("唤醒消息没带状态:\n%s", msg)
		}
		if !strings.Contains(msg, "不是用户输入") {
			t.Errorf("唤醒消息缺「不是用户输入」的限定:\n%s", msg)
		}
	case <-ctx.Done():
		t.Fatal("等不到唤醒消息")
	}
}

// fakeWaiter 是一个可控的 subagentWaiter：Wait 挂到 release 被关闭为止。
type fakeWaiter struct {
	started  chan string
	release  chan struct{}
	job      tools.SubagentJob
	finished bool
	err      error
}

func newFakeWaiter() *fakeWaiter {
	return &fakeWaiter{started: make(chan string, 4), release: make(chan struct{})}
}

func (f *fakeWaiter) Wait(ctx context.Context, id string, _ tools.WaitUntil, _ time.Duration) (tools.SubagentJob, bool, error) {
	select {
	case f.started <- id:
	default:
	}
	select {
	case <-f.release:
		return f.job, f.finished, f.err
	case <-ctx.Done():
		return f.job, false, ctx.Err()
	}
}

// 子代理的唤醒文案必须换成它自己能干的事（subagent_output / subagent_kill），
// 不能说成 bash —— 否则模型会去调一个跟 sub-1 无关的工具。
func TestAwaitSupervisorSubagentWording(t *testing.T) {
	w := newFakeWaiter()
	w.job = tools.SubagentJob{ID: "sub-1", Role: "worker", Result: "结论-X", Finished: time.Now()}
	w.finished = true
	sup := newAwaitSupervisor(nil, w)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	aw := &tools.Await{Kind: tools.AwaitSubagent, ID: "sub-1", Label: "sub-1"}
	if got := sup.Submit(ctx, []*tools.Await{aw}); len(got) != 1 {
		t.Fatalf("Submit 接管数 = %v", got)
	}
	<-w.started
	close(w.release)

	select {
	case msg := <-sup.Wake():
		for _, want := range []string{`id="sub-1"`, `status="exit"`, "role=worker", "结论-X", "子代理已结束", "不是用户输入"} {
			if !strings.Contains(msg, want) {
				t.Errorf("缺少 %q:\n%s", want, msg)
			}
		}
	case <-time.After(2 * time.Second):
		t.Fatal("没有收到唤醒消息")
	}
}

// 子代理超时的文案：指向 subagent_output / subagent_kill，而不是 bash_*。
func TestSubagentTimeoutNote(t *testing.T) {
	got := taskNotification(
		&tools.Await{Kind: tools.AwaitSubagent, ID: "sub-2"},
		awaitOutcome{Status: "timeout", Attrs: "role=researcher", Text: "(任务仍在运行，暂无结论)"},
	)
	for _, want := range []string{`status="timeout"`, "还在跑", "subagent_output", "subagent_kill"} {
		if !strings.Contains(got, want) {
			t.Errorf("缺少 %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "bash_kill") {
		t.Errorf("子代理的通知不该提 bash_kill:\n%s", got)
	}
}

// /await cancel 只停唤醒，不注入历史：取消之后既不该有唤醒消息，
// 列表里也该把它摘掉。
func TestAwaitCancelStopsWake(t *testing.T) {
	r := newFakeReader()
	sup := newAwaitSupervisor(r, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if got := sup.Submit(ctx, []*tools.Await{
		{Kind: tools.AwaitBashExit, ID: "bash-1", Label: "bash-1"},
	}); len(got) != 1 {
		t.Fatalf("Submit 接管数 = %v", got)
	}
	<-r.started

	if !sup.Cancel("bash-1") {
		t.Fatal("Cancel 应返回 true")
	}
	if sup.Cancel("bash-404") {
		t.Fatal("不存在的 id 应返回 false")
	}

	// watcher 退出并把自己从列表里摘掉
	deadline := time.Now().Add(2 * time.Second)
	for len(sup.Pending()) != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("取消后列表没清空: %v", sup.Pending())
		}
		time.Sleep(10 * time.Millisecond)
	}
	select {
	case msg := <-sup.Wake():
		t.Fatalf("取消后不该再唤醒，收到:\n%s", msg)
	case <-time.After(100 * time.Millisecond):
	}
}

// /await 列表与预算：Pending 给出 id/来源，Used 随接管递增。
func TestAwaitPendingAndUsed(t *testing.T) {
	r := newFakeReader()
	w := newFakeWaiter()
	sup := newAwaitSupervisor(r, w)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sup.Submit(ctx, []*tools.Await{
		{Kind: tools.AwaitBashExit, ID: "bash-2", Label: "bash-2"},
		{Kind: tools.AwaitSubagent, ID: "sub-1", Label: "sub-1"},
	})
	<-r.started
	<-w.started

	items := sup.Pending()
	if len(items) != 2 {
		t.Fatalf("Pending = %d，期望 2: %+v", len(items), items)
	}
	if items[0].ID != "bash-2" || items[1].ID != "sub-1" {
		t.Fatalf("Pending 应按 id 升序: %+v", items)
	}
	if used, max := sup.Used(); used != 2 || max != awaitMaxPerSession {
		t.Fatalf("Used = %d/%d", used, max)
	}
	if n := sup.CancelAll(); n != 2 {
		t.Fatalf("CancelAll = %d，期望 2", n)
	}
}

// 真起一个后台子代理，验证 supervisor + tools.SubagentManager 这段接得上。
func TestAwaitSupervisorRealSubagent(t *testing.T) {
	mgr := tools.NewSubagentManager(func(ctx context.Context, role, task string) (string, error) {
		time.Sleep(30 * time.Millisecond)
		return "子代理结论-Z", nil
	})
	job, err := mgr.Start("worker", "随便干点活")
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	sup := newAwaitSupervisor(nil, mgr)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if got := sup.Submit(ctx, []*tools.Await{
		{Kind: tools.AwaitSubagent, ID: job.ID, Label: job.ID},
	}); len(got) != 1 {
		t.Fatalf("Submit 接管数 = %v", got)
	}
	select {
	case msg := <-sup.Wake():
		for _, want := range []string{job.ID, `status="exit"`, "子代理结论-Z", "不是用户输入"} {
			if !strings.Contains(msg, want) {
				t.Fatalf("缺少 %q:\n%s", want, msg)
			}
		}
	case <-ctx.Done():
		t.Fatal("等不到唤醒消息")
	}
}

// /await 是给人用的入口：列表要说清「在等谁、等多久、还剩多少预算」，
// cancel 必须区分「停唤醒」与「杀任务」（否则用户会以为命令被终止了）。
func TestPrintAwait(t *testing.T) {
	var buf strings.Builder
	a := &app{term: &terminal{out: &buf}}

	// 非 TUI（-p / --acp / --mode json|rpc）没有 supervisor：解释一句，别报错。
	if err := a.printAwait(""); err != nil {
		t.Fatalf("非 TUI 下不该报错: %v", err)
	}
	if !strings.Contains(buf.String(), "只在交互界面") {
		t.Fatalf("应说明只在交互界面有效: %q", buf.String())
	}

	r := newFakeReader()
	w := newFakeWaiter()
	sup := newAwaitSupervisor(r, w)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	a.await = sup

	sup.Submit(ctx, []*tools.Await{
		{Kind: tools.AwaitBashExit, ID: "bash-2", Label: "bash-2"},
		{Kind: tools.AwaitSubagent, ID: "sub-1", Label: "sub-1"},
	})
	<-r.started
	<-w.started

	buf.Reset()
	if err := a.printAwait(""); err != nil {
		t.Fatalf("printAwait: %v", err)
	}
	for _, want := range []string{"bash-2", "sub-1", "后台命令", "子代理", "已等", "本会话已用 2/20"} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("列表缺少 %q:\n%s", want, buf.String())
		}
	}

	buf.Reset()
	if err := a.printAwait("cancel bash-2"); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if !strings.Contains(buf.String(), "还在跑") {
		t.Errorf("取消提示应说明任务没被杀:\n%s", buf.String())
	}
	if err := a.printAwait("cancel bash-404"); err == nil {
		t.Error("取消不存在的 id 应报错")
	}
	if err := a.printAwait("cancel"); err == nil {
		t.Error("cancel 不带参数应报用法")
	}

	buf.Reset()
	if err := a.printAwait("cancel all"); err != nil {
		t.Fatalf("cancel all: %v", err)
	}
	if !strings.Contains(buf.String(), "已取消 1 条") {
		t.Errorf("bash-2 已取消，应只剩 1 条:\n%s", buf.String())
	}
}
