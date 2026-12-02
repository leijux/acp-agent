package main

import (
	"context"
	"errors"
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
	sup := newAwaitSupervisor(r)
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
	sup := newAwaitSupervisor(r)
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
		got := taskNotification(aw, tools.ReadResult{Text: "ok\n", Done: true, Exit: 0, Next: 3}, nil)
		for _, want := range []string{`status="exit"`, `exitCode=0`, "ok", "不是用户输入", "不要重复执行"} {
			if !strings.Contains(got, want) {
				t.Errorf("缺少 %q:\n%s", want, got)
			}
		}
	})

	t.Run("超时", func(t *testing.T) {
		got := taskNotification(aw, tools.ReadResult{Text: "partial", TimedOut: true, Next: 7}, nil)
		if !strings.Contains(got, `status="timeout"`) || !strings.Contains(got, "还在跑") {
			t.Errorf("超时文案不对:\n%s", got)
		}
		if !strings.Contains(got, "bash_output") || !strings.Contains(got, "bash_kill") {
			t.Errorf("超时应告诉模型怎么继续/终止:\n%s", got)
		}
	})

	t.Run("取消", func(t *testing.T) {
		got := taskNotification(aw, tools.ReadResult{Canceled: true}, nil)
		if !strings.Contains(got, `status="canceled"`) {
			t.Errorf("取消文案不对:\n%s", got)
		}
	})

	t.Run("错误", func(t *testing.T) {
		got := taskNotification(aw, tools.ReadResult{}, errors.New("未知 sessionId"))
		if !strings.Contains(got, `status="error"`) || !strings.Contains(got, "未知 sessionId") {
			t.Errorf("错误文案不对:\n%s", got)
		}
	})

	t.Run("输出截断", func(t *testing.T) {
		big := strings.Repeat("字", awaitNotifyMaxChars+50)
		got := taskNotification(aw, tools.ReadResult{Text: big, Done: true}, nil)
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

	sup := newAwaitSupervisor(mgr)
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
