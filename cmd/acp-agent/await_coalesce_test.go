package main

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/leijux/acp-agent/internal/tools"
)

// withCoalesceWindow 把合并窗口调小，免得每个用例白等 800ms。
func withCoalesceWindow(t *testing.T, d time.Duration) {
	t.Helper()
	old := awaitCoalesceWindow
	awaitCoalesceWindow = d
	t.Cleanup(func() { awaitCoalesceWindow = old })
}

// 同窗口内结束的多个后台任务必须合成**一条**唤醒消息、只起一轮模型请求。
// 以前是每条一次 push：4 个并行子代理 = 4 条通知 = 4 次全量上下文请求，
// 而且前几轮只看到半份结果。
func TestWakeCoalescesWithinWindow(t *testing.T) {
	withCoalesceWindow(t, 200*time.Millisecond)

	r := newFakeReader()
	r.res = tools.ReadResult{Text: "done", Done: true, Next: 10}
	sup := newAwaitSupervisor(r, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var list []*tools.Await
	for i := 1; i <= 4; i++ {
		list = append(list, &tools.Await{Kind: tools.AwaitBashExit, ID: "bash-" + itoaTest(i), Label: "b"})
	}
	if got := sup.Submit(ctx, list); len(got) != 4 {
		t.Fatalf("Submit 接管 = %v，期望 4 个", got)
	}
	for i := 0; i < 4; i++ {
		<-r.started
	}
	close(r.release) // 四个同时在等的一起放掉

	var msg string
	select {
	case msg = <-sup.Wake():
	case <-time.After(3 * time.Second):
		t.Fatal("没有收到唤醒消息")
	}
	for i := 1; i <= 4; i++ {
		if !strings.Contains(msg, fmt.Sprintf(`id="bash-%d"`, i)) {
			t.Fatalf("合并消息缺少 bash-%d:\n%s", i, msg)
		}
	}
	// 必须以 <task_notification 开头：internal/agent 的 isHostInjected 靠这个
	// 前缀跳过自动记忆召回，前面加标题行就会把它变成「用户输入」。
	if !strings.HasPrefix(msg, "<task_notification") {
		t.Fatalf("合并消息必须仍以 <task_notification 开头:\n%.120s", msg)
	}
	// 窗口只推一条：再等一个窗口不该冒出第二条。
	select {
	case extra := <-sup.Wake():
		t.Fatalf("同窗口应只合并成一条，又多收到:\n%s", extra)
	case <-time.After(3 * awaitCoalesceWindow):
	}
}

// 只有一条时措辞完全不变（既有的文案与截断逻辑都依赖它）。
func TestWakeSingleIsUnchanged(t *testing.T) {
	withCoalesceWindow(t, 30*time.Millisecond)

	r := newFakeReader()
	r.res = tools.ReadResult{Text: "ok", Done: true, Next: 7}
	sup := newAwaitSupervisor(r, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sup.Submit(ctx, []*tools.Await{{Kind: tools.AwaitBashExit, ID: "bash-1", Label: "bash-1"}})
	<-r.started
	close(r.release)

	select {
	case msg := <-sup.Wake():
		want := taskNotification(&tools.Await{Kind: tools.AwaitBashExit, ID: "bash-1", Label: "bash-1"},
			awaitOutcome{Status: "exit", Attrs: "exitCode=0 cursor=7", Text: "ok"})
		if msg != want {
			t.Fatalf("单条唤醒应原样输出:\n got=%q\nwant=%q", msg, want)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("没有收到唤醒消息")
	}
}

// 窗口是固定的（不是 debounce）：后到的事件不能把前一条的唤醒一直往后拖。
func TestWakeWindowIsFixedNotDebounced(t *testing.T) {
	withCoalesceWindow(t, 100*time.Millisecond)

	sup := newAwaitSupervisor(newFakeReader(), nil)
	ctx := context.Background()

	sup.enqueue(ctx, `<task_notification id="bash-1" status="exit">`+"\n"+"A\n</task_notification>")
	if first := waitWake(t, sup, 2*time.Second); !strings.Contains(first, `id="bash-1"`) {
		t.Fatalf("第一窗口应立刻推出第一条: %q", first)
	}
	// 第一个事件在窗口到点时就推了，说明没有被后来的事件推迟。
	sup.enqueue(ctx, `<task_notification id="bash-2" status="exit">`+"\n"+"B\n</task_notification>")
	second := waitWake(t, sup, 2*time.Second)
	if !strings.Contains(second, `id="bash-2"`) {
		t.Fatalf("第二窗口应拿到后来的那条: %q", second)
	}
	if strings.Contains(second, `id="bash-1"`) {
		t.Fatalf("第一条已在上一个窗口推过，不该重复: %q", second)
	}
}

// 合并后的总长度受 awaitCoalesceMaxChars 约束，且每条都露头（按条均分预算，
// 否则第一条 4KB 就能吃光，后面的任务等于没通知到）。
func TestJoinAwakenNotesBudgets(t *testing.T) {
	if got := joinAwakenNotes([]string{"only"}); got != "only" {
		t.Fatalf("单条应原样返回: %q", got)
	}

	big := strings.Repeat("字", awaitNotifyMaxChars)
	var notes []string
	for i := 1; i <= 4; i++ {
		notes = append(notes, fmt.Sprintf("<task_notification id=\"bash-%d\" status=\"exit\">\n%s\n</task_notification>", i, big))
	}
	got := joinAwakenNotes(notes)
	if !strings.HasPrefix(got, "<task_notification") {
		t.Fatalf("合并消息必须以 <task_notification 开头")
	}
	if n := len([]rune(got)); n > awaitCoalesceMaxChars+400 {
		t.Fatalf("合并后 %d rune，超出预算 %d", n, awaitCoalesceMaxChars)
	}
	for i := 1; i <= 4; i++ {
		if !strings.Contains(got, fmt.Sprintf(`id="bash-%d"`, i)) {
			t.Fatalf("第 %d 条被挤没了:\n%.200s", i, got)
		}
	}
	if !strings.Contains(got, "本条已截断") {
		t.Fatal("超预算的条目应标注截断")
	}
}

// waitWake 读一条唤醒消息（带超时）；读不到就让用例失败。
func waitWake(t *testing.T, sup *awaitSupervisor, d time.Duration) string {
	t.Helper()
	select {
	case msg := <-sup.Wake():
		return msg
	case <-time.After(d):
		t.Fatal("没有收到唤醒消息")
		return ""
	}
}
