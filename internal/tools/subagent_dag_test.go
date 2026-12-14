package tools

// 子代理调度的测试：全局并发闸门、依赖编排（DAG）、失败重试、取消传播。
//
// 与 subagent_background_test.go 的分工：那边钉「后台化 + 不阻塞 turn」，
// 这边钉「多个任务之间怎么排队、怎么等、怎么失败」。

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// gatedRunner 让每个任务自己决定何时返回；calls 记录每个 role/task 的调用次数。
type gatedRunner struct {
	mu      sync.Mutex
	seen    map[string]bool
	started chan string
	release map[string]chan struct{}
	calls   map[string]*int32
}

func newGatedRunner() *gatedRunner {
	return &gatedRunner{
		seen:    map[string]bool{},
		started: make(chan string, 64),
		release: map[string]chan struct{}{},
		calls:   map[string]*int32{},
	}
}

func (g *gatedRunner) gate(key string) chan struct{} {
	// 多个子代理 goroutine 会同时进来：map 必须加锁（否则 concurrent map writes）。
	g.mu.Lock()
	defer g.mu.Unlock()
	if ch, ok := g.release[key]; ok {
		return ch
	}
	ch := make(chan struct{})
	g.release[key] = ch
	return ch
}

func (g *gatedRunner) counter(key string) *int32 {
	g.mu.Lock()
	defer g.mu.Unlock()
	if c, ok := g.calls[key]; ok {
		return c
	}
	var n int32
	g.calls[key] = &n
	return &n
}

func (g *gatedRunner) runner(ctx context.Context, role, task string) (string, error) {
	atomic.AddInt32(g.counter(task), 1)
	g.started <- task
	select {
	case <-g.gate(task):
		return "done:" + task, nil
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// waitStart 等某个任务真的开始跑（最多 2s），避免靠 sleep 猜时序。
//
// 启动顺序不是确定的（两个 goroutine 同时就绪），所以不能“读到不匹配就丢掉”：
// 已经出现过的任务记在 seen 里，后面的 waitStart 直接命中。
func (g *gatedRunner) waitStart(t *testing.T, want string) {
	t.Helper()
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	for {
		g.mu.Lock()
		ok := g.seen[want]
		g.mu.Unlock()
		if ok {
			return
		}
		select {
		case got := <-g.started:
			g.mu.Lock()
			g.seen[got] = true
			g.mu.Unlock()
		case <-timer.C:
			t.Fatalf("任务 %q 没有开始（等 2s）", want)
		}
	}
}

// waitStatus 等任务到达某个状态。
func waitStatus(t *testing.T, m *SubagentManager, id string, want SubagentStatus) SubagentJob {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if j, ok := m.Get(id); ok && j.Status == want {
			return j
		}
		time.Sleep(5 * time.Millisecond)
	}
	j, _ := m.Get(id)
	t.Fatalf("任务 %s 状态 = %q，期望 %q", id, j.Status, want)
	return j
}

// TestSubagentConcurrencyGate：全局并发上限生效，超出的排队而不是报错。
func TestSubagentConcurrencyGate(t *testing.T) {
	g := newGatedRunner()
	m := NewSubagentManager(g.runner)
	m.SetMaxRunning(2)

	ids := make([]string, 5)
	for i := range ids {
		j, err := m.StartTask(SubagentTask{Role: "worker", Task: "t" + string(rune('a'+i))})
		if err != nil {
			t.Fatalf("StartTask: %v", err)
		}
		ids[i] = j.ID
	}
	// 前两个立刻跑，后三个排队。
	g.waitStart(t, "ta")
	g.waitStart(t, "tb")
	if got := m.Running(); got != 2 {
		t.Fatalf("Running = %d，期望 2", got)
	}
	if got := m.Queued(); got != 3 {
		t.Fatalf("Queued = %d，期望 3", got)
	}
	if j, _ := m.Get(ids[4]); j.Status != SubagentQueued {
		t.Fatalf("第 5 个任务应为 queued，实际 %q", j.Status)
	}

	// 放行一个：槽位空出来，排队的一个补位。
	close(g.gate("ta"))
	waitStatus(t, m, ids[0], SubagentDone)
	g.waitStart(t, "tc")
	if got := m.Running(); got != 2 {
		t.Fatalf("补位后 Running = %d，期望 2", got)
	}

	// 全部放行，最终都 done。
	close(g.gate("tb"))
	close(g.gate("tc"))
	close(g.gate("td"))
	close(g.gate("te"))
	for i, id := range ids {
		waitStatus(t, m, id, SubagentDone)
		if _, ok := m.Get(id); !ok {
			t.Fatalf("第 %d 个任务丢了", i)
		}
	}
	if m.Running() != 0 || m.Queued() != 0 {
		t.Fatalf("收尾后应为 0/0，实际 %d/%d", m.Running(), m.Queued())
	}
}

// TestSubagentDependsOn：依赖完成前不启动，完成后再启动。
func TestSubagentDependsOn(t *testing.T) {
	g := newGatedRunner()
	m := NewSubagentManager(g.runner)

	a, err := m.StartTask(SubagentTask{ID: "a", Role: "worker", Task: "a"})
	if err != nil {
		t.Fatal(err)
	}
	if a.Status != SubagentRunning {
		t.Fatalf("a 应立即 running，实际 %q", a.Status)
	}
	b, err := m.StartTask(SubagentTask{ID: "b", Role: "worker", Task: "b", DependsOn: []string{"a"}})
	if err != nil {
		t.Fatal(err)
	}
	if b.Status != SubagentQueued {
		t.Fatalf("b 应排队等 a，实际 %q", b.Status)
	}

	g.waitStart(t, "a")
	close(g.gate("a"))
	waitStatus(t, m, "a", SubagentDone)
	g.waitStart(t, "b")
	close(g.gate("b"))
	waitStatus(t, m, "b", SubagentDone)

	// 顺序证据：b 的 runner 是在 a 结束之后才被调用的。
	if n := atomic.LoadInt32(g.counter("b")); n != 1 {
		t.Fatalf("b 被调用 %d 次，期望 1", n)
	}
}

// TestSubagentDepFailedSkips：依赖失败 → 下游 skipped，且根本不会跑。
func TestSubagentDepFailedSkips(t *testing.T) {
	var bRuns int32
	m := NewSubagentManager(func(ctx context.Context, role, task string) (string, error) {
		if task == "a" {
			return "", errors.New("上游炸了")
		}
		atomic.AddInt32(&bRuns, 1)
		return "b ok", nil
	})
	if _, err := m.StartTask(SubagentTask{ID: "a", Role: "worker", Task: "a"}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.StartTask(SubagentTask{ID: "b", Role: "worker", Task: "b", DependsOn: []string{"a"}}); err != nil {
		t.Fatal(err)
	}
	waitStatus(t, m, "a", SubagentFailed)
	jb := waitStatus(t, m, "b", SubagentSkipped)
	if !strings.Contains(jb.Err, "a") {
		t.Fatalf("skipped 原因要写明依赖: %q", jb.Err)
	}
	if n := atomic.LoadInt32(&bRuns); n != 0 {
		t.Fatalf("依赖失败的下游不该被执行，实际跑了 %d 次", n)
	}
}

// TestSubagentKillPropagates：kill 一个任务，它的下游被跳过。
func TestSubagentKillPropagates(t *testing.T) {
	g := newGatedRunner()
	m := NewSubagentManager(g.runner)
	if _, err := m.StartTask(SubagentTask{ID: "a", Role: "worker", Task: "a"}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.StartTask(SubagentTask{ID: "b", Role: "worker", Task: "b", DependsOn: []string{"a"}}); err != nil {
		t.Fatal(err)
	}
	g.waitStart(t, "a")
	if err := m.Kill("a"); err != nil {
		t.Fatal(err)
	}
	waitStatus(t, m, "a", SubagentCancelled)
	waitStatus(t, m, "b", SubagentSkipped)
}

// TestSubagentRetrySucceeds：失败重试一次后成功，Attempts=2，对外 id 不变。
func TestSubagentRetrySucceeds(t *testing.T) {
	var n int32
	m := NewSubagentManager(func(ctx context.Context, role, task string) (string, error) {
		if atomic.AddInt32(&n, 1) == 1 {
			return "", errors.New("第一次失败")
		}
		return "第二次成功", nil
	})
	if _, err := m.StartTask(SubagentTask{ID: "a", Role: "worker", Task: "a", Retries: 1}); err != nil {
		t.Fatal(err)
	}
	j := waitStatus(t, m, "a", SubagentDone)
	if j.Attempts != 2 {
		t.Fatalf("Attempts = %d，期望 2", j.Attempts)
	}
	if j.Result != "第二次成功" {
		t.Fatalf("结论 = %q", j.Result)
	}
	if got := atomic.LoadInt32(&n); got != 2 {
		t.Fatalf("runner 被调用 %d 次，期望 2", got)
	}
}

// TestSubagentRetryExhausted：重试次数用尽后 failed。
func TestSubagentRetryExhausted(t *testing.T) {
	var n int32
	m := NewSubagentManager(func(ctx context.Context, role, task string) (string, error) {
		atomic.AddInt32(&n, 1)
		return "", errors.New("一直失败")
	})
	if _, err := m.StartTask(SubagentTask{ID: "a", Role: "worker", Task: "a", Retries: 1}); err != nil {
		t.Fatal(err)
	}
	j := waitStatus(t, m, "a", SubagentFailed)
	if j.Attempts != 2 {
		t.Fatalf("Attempts = %d，期望 2", j.Attempts)
	}
	if got := atomic.LoadInt32(&n); got != 2 {
		t.Fatalf("runner 被调用 %d 次，期望 2", got)
	}
}

// TestSubagentRetryDisabled：Retries=0（Start 的旧行为）失败即终止。
func TestSubagentRetryDisabled(t *testing.T) {
	var n int32
	m := NewSubagentManager(func(ctx context.Context, role, task string) (string, error) {
		atomic.AddInt32(&n, 1)
		return "", errors.New("失败")
	})
	if _, err := m.Start("worker", "a"); err != nil {
		t.Fatal(err)
	}
	waitStatus(t, m, "sub-1", SubagentFailed)
	if got := atomic.LoadInt32(&n); got != 1 {
		t.Fatalf("不重试时应只跑 1 次，实际 %d", got)
	}
}

// TestSubagentKillAll：清空队列并取消所有运行中的任务。
func TestSubagentKillAll(t *testing.T) {
	g := newGatedRunner()
	m := NewSubagentManager(g.runner)
	m.SetMaxRunning(1)
	for _, id := range []string{"a", "b", "c"} {
		if _, err := m.StartTask(SubagentTask{ID: id, Role: "worker", Task: id}); err != nil {
			t.Fatal(err)
		}
	}
	g.waitStart(t, "a")
	m.KillAll()
	for _, id := range []string{"a", "b", "c"} {
		waitStatus(t, m, id, SubagentCancelled)
	}
	if m.Running() != 0 || m.Queued() != 0 {
		t.Fatalf("KillAll 后应为 0/0，实际 %d/%d", m.Running(), m.Queued())
	}
}

// TestValidateTaskGraph 参数期就该挡住：重复 id / 未知依赖 / 自依赖 / 成环。
func TestValidateTaskGraph(t *testing.T) {
	known := func(id string) bool { return id == "sub-1" } // 上一轮派出去的
	cases := []struct {
		name  string
		tasks []taskSpec
		want  string
	}{
		{"ok", []taskSpec{{ID: "a"}, {ID: "b", DependsOn: []string{"a"}}}, ""},
		{"ok-跨批", []taskSpec{{ID: "a", DependsOn: []string{"sub-1"}}}, ""},
		{"重复 id", []taskSpec{{ID: "a"}, {ID: "a"}}, "id 重复"},
		{"未知依赖", []taskSpec{{ID: "a", DependsOn: []string{"nope"}}}, "不存在"},
		{"自依赖", []taskSpec{{ID: "a", DependsOn: []string{"a"}}}, "不能依赖自己"},
		{"成环", []taskSpec{
			{ID: "a", DependsOn: []string{"b"}},
			{ID: "b", DependsOn: []string{"a"}},
		}, "成环"},
	}
	for _, c := range cases {
		err := validateTaskGraph(c.tasks, known)
		if c.want == "" {
			if err != nil {
				t.Errorf("%s: 不该报错，得到 %v", c.name, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: 错误信息应含 %q，得到 %v", c.name, c.want, err)
		}
	}
}

// TestDelegateRejectsBadGraph：坏图一个任务都不启动（不能留半张图）。
func TestDelegateRejectsBadGraph(t *testing.T) {
	g := newGatedRunner()
	m := NewSubagentManager(g.runner)
	tool := &SubagentTool{Manager: m, Agents: DefaultAgentRoles}
	res, err := tool.Execute(ctx_(), Args{"tasks": []any{
		map[string]any{"id": "a", "agent": "worker", "task": "a"},
		map[string]any{"id": "b", "agent": "worker", "task": "b", "dependsOn": []any{"a"}},
		map[string]any{"id": "c", "agent": "worker", "task": "c", "dependsOn": []any{"c"}},
	}})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !res.IsError {
		t.Fatalf("坏图应报错: %s", res.Text())
	}
	if got := m.Running() + m.Queued(); got != 0 {
		t.Fatalf("参数校验失败时不该启动任何任务，实际起了 %d 个", got)
	}
}

// TestDelegateDependsOnOutput：后台模式要告诉模型「在等谁」，否则它只会干等。
func TestDelegateDependsOnOutput(t *testing.T) {
	g := newGatedRunner()
	m := NewSubagentManager(g.runner)
	tool := &SubagentTool{Manager: m, Agents: DefaultAgentRoles}
	res, err := tool.Execute(ctx_(), Args{"tasks": []any{
		map[string]any{"id": "a", "agent": "worker", "task": "a"},
		map[string]any{"id": "b", "agent": "worker", "task": "b", "dependsOn": []any{"a"}},
	}})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	text := res.Text()
	if !strings.Contains(text, "依赖 a") {
		t.Fatalf("输出里没有依赖说明: %s", text)
	}
	if !strings.Contains(text, "queued") {
		t.Fatalf("b 应显示 queued: %s", text)
	}
	close(g.gate("a"))
	close(g.gate("b"))
}

// TestDelegateMaxParallel：一次提交太多要报错（引导用 dependsOn 或分轮）。
func TestDelegateMaxParallel(t *testing.T) {
	g := newGatedRunner()
	m := NewSubagentManager(g.runner)
	tool := &SubagentTool{Manager: m, Agents: DefaultAgentRoles, MaxParallel: 2}
	tasks := []any{
		map[string]any{"agent": "worker", "task": "a"},
		map[string]any{"agent": "worker", "task": "b"},
		map[string]any{"agent": "worker", "task": "c"},
	}
	res, _ := tool.Execute(ctx_(), Args{"tasks": tasks})
	if !res.IsError || !strings.Contains(res.Text(), "最多提交") {
		t.Fatalf("超过 MaxParallel 应报错: %s", res.Text())
	}
}

// TestSubagentFatalNotRetried：启动失败（exe 不存在/权限/握手）重试没有意义，
// 不该再花一次启动成本与一次权限询问。
func TestSubagentFatalNotRetried(t *testing.T) {
	var n int32
	m := NewSubagentManager(func(ctx context.Context, role, task string) (string, error) {
		atomic.AddInt32(&n, 1)
		return "", fmt.Errorf("%w: 找不到 exe", ErrSubagentFatal)
	})
	if _, err := m.StartTask(SubagentTask{ID: "a", Role: "worker", Task: "a", Retries: 2}); err != nil {
		t.Fatal(err)
	}
	j := waitStatus(t, m, "a", SubagentFailed)
	if j.Attempts != 1 {
		t.Fatalf("fatal 错误不该重试，Attempts = %d", j.Attempts)
	}
	if got := atomic.LoadInt32(&n); got != 1 {
		t.Fatalf("runner 被调用 %d 次，期望 1", got)
	}
}

// TestSubagentPriority：Priority 大的先启动；同级保持 FIFO。
func TestSubagentPriority(t *testing.T) {
	g := newGatedRunner()
	m := NewSubagentManager(g.runner)
	m.SetMaxRunning(1)

	// 第一个占住唯一的槽。
	if _, err := m.StartTask(SubagentTask{ID: "first", Role: "worker", Task: "first"}); err != nil {
		t.Fatal(err)
	}
	g.waitStart(t, "first")

	// 依次提交：low（0）、high（5）、mid（1）→ 出队顺序应为 high、mid、low。
	for _, spec := range []SubagentTask{
		{ID: "low", Role: "worker", Task: "low", Priority: 0},
		{ID: "high", Role: "worker", Task: "high", Priority: 5},
		{ID: "mid", Role: "worker", Task: "mid", Priority: 1},
	} {
		if _, err := m.StartTask(spec); err != nil {
			t.Fatal(err)
		}
	}

	close(g.gate("first"))
	waitStatus(t, m, "first", SubagentDone)
	g.waitStart(t, "high")
	close(g.gate("high"))
	waitStatus(t, m, "high", SubagentDone)
	g.waitStart(t, "mid")
	close(g.gate("mid"))
	waitStatus(t, m, "mid", SubagentDone)
	g.waitStart(t, "low")
	close(g.gate("low"))
	waitStatus(t, m, "low", SubagentDone)
}

// sleepMS 是测试里的短等待（避免每个文件重复 time.Sleep 调用）。
func sleepMS(ms int) { time.Sleep(time.Duration(ms) * time.Millisecond) }

// TestDefaultRegistrySharesSubagentManager 钉住一个真实事故：delegate 与
// subagent_output 各自 new 一个 Manager，模型派完任务后一律查到「找不到该任务」。
//
// 这条只能从 registry 这一层测：各工具单测都手工注入同一个 Manager，看不见这个接缝。
func TestDefaultRegistrySharesSubagentManager(t *testing.T) {
	reg, _ := DefaultRegistry(Options{
		Policy:   DefaultPolicy(),
		Subagent: func(ctx context.Context, role, task string) (string, error) { return "ok:" + task, nil },
	})

	m := Subagents(reg)
	if m == nil {
		t.Fatal("registry 里没有子代理 Manager")
	}
	d, ok := reg.Get("delegate")
	if !ok {
		t.Fatal("registry 里没有 delegate")
	}
	dt, ok := d.(*SubagentTool)
	if !ok {
		t.Fatalf("delegate 类型不对: %T", d)
	}
	if dt.Manager != m {
		t.Fatal("delegate 与 subagent_output 没共用 Manager（派任务等于丢任务）")
	}

	// 行为级验证：派一个任务，用 registry 里的 output 工具必须能查到。
	res, err := dt.Execute(ctx_(), Args{"agent": "worker", "task": "干活"})
	if err != nil || res.IsError {
		t.Fatalf("delegate: %v %s", err, res.Text())
	}
	ids, _ := res.Details.(map[string]any)["ids"].([]string)
	if len(ids) != 1 {
		t.Fatalf("没拿到 jobId: %+v", res.Details)
	}
	o, _ := reg.Get("subagent_output")
	out, _ := o.(*SubagentOutputTool)
	ores, err := out.Execute(ctx_(), Args{"id": ids[0], "wait": "exit", "timeoutMs": 5000})
	if err != nil {
		t.Fatalf("subagent_output: %v", err)
	}
	if strings.Contains(ores.Text(), "找不到") {
		t.Fatalf("output 查不到 delegate 派的任务: %s", ores.Text())
	}
	if !strings.Contains(ores.Text(), "ok:干活") {
		t.Fatalf("没拿到结论: %s", ores.Text())
	}
}
