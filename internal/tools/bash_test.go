package tools

import (
	"context"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"
)

// sleepCmd 返回一个跨平台的「睡 ms 毫秒」命令。
func sleepCmd(ms int) string {
	if runtime.GOOS != "windows" {
		return "sleep " + fmtSeconds(ms)
	}
	// 默认引擎是 mvdan/sh 内置解释器：sleep 不是内建命令，必须真的存在于 PATH。
	// 只看 bash 是否存在会误判（Windows 自带 WSL 的 bash.exe 在 PATH 里，sleep 却不在）。
	if _, err := exec.LookPath("sleep"); err == nil {
		return "sleep " + fmtSeconds(ms)
	}
	// 没有 sleep 时用 ping 近似（-n 次数受网络栈影响，粗粒度够用）
	n := ms/1000 + 2
	return "ping -n " + itoa(n) + " 127.0.0.1 > NUL"
}

func fmtSeconds(ms int) string {
	return itoa(ms/1000) + "." + itoa(ms%1000/100) + "0"
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [8]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}

func newBash(t *testing.T) (*BashTool, func()) {
	t.Helper()
	p := testPolicy(t)
	bt := NewBashTool(p)
	return bt, func() {}
}

func TestBashEcho(t *testing.T) {
	bt, cleanup := newBash(t)
	defer cleanup()
	res, err := bt.Execute(ctx_(), Args{"command": "echo hello-world"})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if res.IsError {
		t.Fatalf("命令失败: %s", res.Text())
	}
	text := res.Text()
	if !strings.Contains(text, "hello-world") {
		t.Fatalf("缺少输出: %q", text)
	}
	if !strings.Contains(text, "[exit 0") {
		t.Fatalf("缺少退出码标注: %q", text)
	}
}

func TestBashExitCode(t *testing.T) {
	bt, _ := newBash(t)
	res, err := bt.Execute(ctx_(), Args{"command": "exit 3"})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !strings.Contains(res.Text(), "[exit 3") {
		t.Fatalf("退出码未捕获: %q", res.Text())
	}
	if d, ok := res.Details.(map[string]any); ok {
		if code, ok := d["exitCode"].(int); ok && code != 3 {
			t.Fatalf("details exitCode = %d, want 3", code)
		}
	}
}

func TestBashRejectsDangerous(t *testing.T) {
	bt, _ := newBash(t)
	res, _ := bt.Execute(ctx_(), Args{"command": "rm -rf /"})
	if !res.IsError {
		t.Fatal("危险命令应被拒绝")
	}
}

func TestBashWorkingDir(t *testing.T) {
	p := testPolicy(t)
	bt := NewBashTool(p)
	res, err := bt.Execute(ctx_(), Args{"command": "pwd", "cwd": "."})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if res.IsError {
		// Windows cmd 没有 pwd，跳过
		t.Skipf("跳过：%s", res.Text())
	}
}

// TestBashTimeoutGoesBackground 前台超时后转后台，输出可在 bash_output 取回。
func TestBashTimeoutGoesBackground(t *testing.T) {
	bt, _ := newBash(t)
	cmd := "echo start && " + sleepCmd(1500) + " && echo end"
	res, err := bt.Execute(ctx_(), Args{"command": cmd, "timeout": 300})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if res.IsError {
		t.Fatalf("超时不应算错误: %s", res.Text())
	}
	if !strings.Contains(res.Text(), "已接管为后台") {
		t.Fatalf("未接管为后台: %q", res.Text())
	}
	d, _ := res.Details.(map[string]any)
	id, _ := d["sessionId"].(string)
	if id == "" {
		t.Fatal("缺少 sessionId")
	}
	out := NewBashOutputTool(bt.Manager, false)
	// 轮询直到结束
	deadline := time.Now().Add(10 * time.Second)
	var last Result
	for time.Now().Before(deadline) {
		last, _ = out.Execute(ctx_(), Args{"sessionId": id})
		if strings.Contains(last.Text(), "done(exit 0)") {
			break
		}
		time.Sleep(150 * time.Millisecond)
	}
	text := last.Text()
	if !strings.Contains(text, "start") {
		t.Fatalf("后台输出缺失前段: %q", text)
	}
	if !strings.Contains(text, "end") {
		t.Fatalf("后台输出缺失后段: %q", text)
	}
	if !strings.Contains(text, "done(exit 0)") {
		t.Fatalf("未观察到进程结束: %q", text)
	}
}

func TestBashBackgroundAndKill(t *testing.T) {
	bt, _ := newBash(t)
	res, err := bt.Execute(ctx_(), Args{"command": "echo bg && " + sleepCmd(5000), "background": true})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	d, _ := res.Details.(map[string]any)
	id, _ := d["sessionId"].(string)
	if id == "" {
		t.Fatalf("缺少 sessionId: %s", res.Text())
	}
	time.Sleep(400 * time.Millisecond)
	out, _ := NewBashOutputTool(bt.Manager, false).Execute(ctx_(), Args{"sessionId": id})
	if !strings.Contains(out.Text(), "bg") {
		t.Fatalf("未取到后台输出: %q", out.Text())
	}
	kill, err := NewBashKillTool(bt.Manager).Execute(ctx_(), Args{"sessionId": id})
	if err != nil || kill.IsError {
		t.Fatalf("kill 失败: %v %s", err, kill.Text())
	}
	// 杀掉后应最终变为 done
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		out, _ = NewBashOutputTool(bt.Manager, false).Execute(ctx_(), Args{"sessionId": id})
		if strings.Contains(out.Text(), "done(") {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("kill 后进程未结束: %q", out.Text())
}

// TestBashBackgroundHugeLine 单行超过 scanner 的 1MB 上限时，读端必须记录中断
// 而不是静默当读完：否则后半段输出丢失，且管道没人消费会把进程卡死（会话永远 running）。
func TestBashBackgroundHugeLine(t *testing.T) {
	bt, _ := newBash(t)
	// 一个 1.1MB 的单行（超上限）后面再跟一行标记，验证会话能结束。
	cmd := "i=0; while [ $i -lt 1100 ]; do printf '%01000d' 0; i=$((i+1)); done; echo; echo AFTER-OK"
	res, err := bt.Execute(ctx_(), Args{"command": cmd, "background": true})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	d, _ := res.Details.(map[string]any)
	id, _ := d["sessionId"].(string)
	if id == "" {
		t.Fatalf("缺少 sessionId: %s", res.Text())
	}
	out := NewBashOutputTool(bt.Manager, false)
	deadline := time.Now().Add(20 * time.Second)
	var last Result
	for time.Now().Before(deadline) {
		last, _ = out.Execute(ctx_(), Args{"sessionId": id})
		if strings.Contains(last.Text(), "done(") {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	text := last.Text()
	short, _ := Truncate(text, 0, 400)
	if !strings.Contains(text, "读取输出中断") {
		t.Fatalf("超长行未报告读取中断: %q", short)
	}
	if !strings.Contains(text, "done(") {
		t.Fatalf("超长行后会话未结束（管道很可能无人消费）: %q", short)
	}
}

func TestBashOutputFilter(t *testing.T) {
	bt, _ := newBash(t)
	res, _ := bt.Execute(ctx_(), Args{
		"command":    "echo keep-me && echo drop-me && echo keep-also",
		"background": false,
	})
	if !strings.Contains(res.Text(), "keep-me") {
		t.Fatalf("前台输出异常: %q", res.Text())
	}
	// 后台 + filter
	bg, _ := bt.Execute(ctx_(), Args{"command": "echo keep-me && echo drop-me", "background": true})
	d, _ := bg.Details.(map[string]any)
	id, _ := d["sessionId"].(string)
	time.Sleep(400 * time.Millisecond)
	out, _ := NewBashOutputTool(bt.Manager, false).Execute(ctx_(), Args{"sessionId": id, "filter": "keep"})
	text := out.Text()
	if !strings.Contains(text, "keep-me") || strings.Contains(text, "drop-me") {
		t.Fatalf("filter 未生效: %q", text)
	}
}

// TestBashConcurrent 多个只读 bash 调用并发执行（Executor 层面验证）。
func TestBashConcurrent(t *testing.T) {
	p := testPolicy(t)
	r, _ := DefaultRegistry(Options{Policy: p, MaxParallel: 8})
	ex := NewExecutor(r, 8)
	sleep := sleepCmd(400)

	var calls []Call
	for i := 0; i < 4; i++ {
		calls = append(calls, Call{
			ID:   itoa(i),
			Name: "bash",
			Args: map[string]any{"command": "echo job" + itoa(i) + " && " + sleep},
		})
	}
	start := time.Now()
	results := ex.Execute(context.Background(), calls)
	elapsed := time.Since(start)

	for i, res := range results {
		if res.Err != nil || res.Result.IsError {
			t.Fatalf("job%d 失败: %v %s", i, res.Err, res.Result.Text())
		}
		if !strings.Contains(res.Result.Text(), "job"+itoa(i)) {
			t.Fatalf("job%d 输出错误: %q", i, res.Result.Text())
		}
	}

	// 串行基线现场测，不用写死的绝对阈值：早先写死 1.3s，而 Windows 上
	// 一次 sleep 400ms 的命令实际耗时 1.25~1.30s（进程启动 + 内置 shell），
	// 整套测试并行跑时很容易越过阈值 —— 报「未并发」但代码没问题。
	// MaxParallel=1 跑同一批调用，把机器负载/进程启动开销都吸收进基线。
	serialStart := time.Now()
	if res := NewExecutor(r, 1).Execute(context.Background(), calls); len(res) != len(calls) {
		t.Fatalf("串行基线返回 %d 个结果", len(res))
	}
	serial := time.Since(serialStart)

	if elapsed > serial*3/5 {
		t.Fatalf("4 个 bash 调用耗时 %v，串行基线 %v，未并发", elapsed, serial)
	}
	t.Logf("4 个 bash 并发耗时 %v（串行基线 %v）", elapsed, serial)
}

func TestBashUnknownSession(t *testing.T) {
	bt, _ := newBash(t)
	res, _ := NewBashOutputTool(bt.Manager, false).Execute(ctx_(), Args{"sessionId": "nope"})
	if !res.IsError {
		t.Fatal("未知 session 应报错")
	}
}

// 前台输出的行数预算：几千行必须被拦住（字节上限 4MB 挡不住 token 爆炸）。
func TestBashOutputLineBudget(t *testing.T) {
	bt, _ := newBash(t)
	// 内建解释器没有 seq/yes，用 shell 自己的 while + 算术。
	script := `i=1; while [ $i -le 5000 ]; do echo "line$i"; i=$((i+1)); done`
	res, err := bt.Execute(ctx_(), Args{"command": script})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	text := res.Text()
	lines := strings.Count(text, "\n") + 1
	if lines > maxForegroundLines+5 {
		t.Fatalf("输出 %d 行，超过行数预算 %d", lines, maxForegroundLines)
	}
	if !strings.Contains(text, "输出超过") || !strings.Contains(text, "bash_output") {
		t.Fatalf("缺少截断提示:\n%s", text[max(0, len(text)-200):])
	}
	if !res.Truncated {
		t.Fatal("应标记 Truncated")
	}
}

// 宿主声明了唤醒能力（AwaitWakeUp）时，wait=exit 必须**立刻**返回：
// 结果里带当前快照 + Await，由宿主在后台等、完成后再叫醒 agent。
// 这条是「不占 turn」的全部意义所在，退化成阻塞就等于功能没了。
func TestBashOutputAwaitReturnsImmediately(t *testing.T) {
	bt, _ := newBash(t)
	res, err := bt.Execute(ctx_(), Args{"command": "echo first && " + sleepCmd(1200), "background": true})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	d, _ := res.Details.(map[string]any)
	id, _ := d["sessionId"].(string)
	if id == "" {
		t.Fatalf("缺少 sessionId: %s", res.Text())
	}
	time.Sleep(200 * time.Millisecond)

	out := NewBashOutputTool(bt.Manager, true)
	start := time.Now()
	got, err := out.Execute(ctx_(), Args{"sessionId": id, "wait": "exit"})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if waited := time.Since(start); waited > 500*time.Millisecond {
		t.Fatalf("wait=exit 不该阻塞，实际等了 %v", waited)
	}
	if got.Await == nil {
		t.Fatalf("应返回 Await，实际没有: %s", got.Text())
	}
	if got.Await.ID != id || got.Await.Kind != AwaitBashExit {
		t.Fatalf("Await 字段不对: %+v", got.Await)
	}
	// 文本要让模型知道「不用再轮询」
	text := got.Text()
	if !strings.Contains(text, "已转入后台等待") || !strings.Contains(text, "bash_output") {
		t.Fatalf("提示文案不对: %q", text)
	}
	if !strings.Contains(text, "first") {
		t.Fatalf("应带上当前快照: %q", text)
	}

	// 宿主拿 Await 去等：应当能等到进程结束（这条替 supervisor 走路）
	fin, err := bt.Manager.Read(context.Background(), got.Await.ID, got.Await.Cursor,
		got.Await.Filter, WaitExit, 10*time.Second)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if !fin.Done {
		t.Fatalf("没等到结束: %+v", fin)
	}
}

// 已经结束的会话不必转后台：AwaitWakeUp 下也要一次把全文和状态交出去。
func TestBashOutputAwaitPassesThroughFinished(t *testing.T) {
	bt, _ := newBash(t)
	res, _ := bt.Execute(ctx_(), Args{"command": "echo done-now", "background": true})
	d, _ := res.Details.(map[string]any)
	id, _ := d["sessionId"].(string)
	if id == "" {
		t.Fatalf("缺少 sessionId: %s", res.Text())
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		out, _ := NewBashOutputTool(bt.Manager, false).Execute(ctx_(), Args{"sessionId": id})
		if strings.Contains(out.Text(), "done(exit 0)") {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	out, _ := NewBashOutputTool(bt.Manager, true).Execute(ctx_(), Args{"sessionId": id, "wait": "exit"})
	if out.Await != nil {
		t.Fatalf("已结束的会话不该返回 Await: %s", out.Text())
	}
	if !strings.Contains(out.Text(), "done(exit 0)") {
		t.Fatalf("应直接给出结束状态: %q", out.Text())
	}
}

// 等待/唤醒是宿主能力：没声明（ACP、--mode json/rpc、-p）就必须保持阻塞的老语义。
// 这条守的是「策略不能悄悄扩散」——一旦哪个调用方漏传，行为就变成「丢结果」。
func TestRegistryAwaitWakeUpFollowsOption(t *testing.T) {
	for _, want := range []bool{false, true} {
		reg, _ := DefaultRegistry(Options{Policy: testPolicy(t), AwaitWakeUp: want})
		tool, ok := reg.Get("bash_output")
		if !ok {
			t.Fatal("没有注册 bash_output")
		}
		out, ok := tool.(*BashOutputTool)
		if !ok {
			t.Fatalf("bash_output 类型不对: %T", tool)
		}
		if out.AwaitWakeUp != want {
			t.Fatalf("AwaitWakeUp=%v 时工具拿到 AwaitWakeUp=%v", want, out.AwaitWakeUp)
		}
		// 描述必须跟着能力变：模型在两种宿主下不该读到同一句话。
		desc := out.Description()
		if want && !strings.Contains(desc, "不会阻塞") {
			t.Errorf("开启唤醒时描述应说明不阻塞: %q", desc)
		}
		if !want && !strings.Contains(desc, "阻塞到") {
			t.Errorf("关闭唤醒时描述应说明会阻塞: %q", desc)
		}
	}
}
