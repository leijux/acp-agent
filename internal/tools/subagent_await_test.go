package tools

import (
	"context"
	"strings"
	"testing"
	"time"
)

// 宿主能唤醒时，wait=exit 不再阻塞：返回当前快照 + 一个 Await。
// 这是「子代理跑几分钟也不占住整轮」的全部依据。
func TestSubagentOutputAwaitWhenRunning(t *testing.T) {
	mgr, release, _ := blockingRunner()
	tool := NewSubagentOutputTool(mgr, true)

	job, err := mgr.Start("worker", "慢慢干")
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	done := make(chan Result, 1)
	go func() {
		res, _ := tool.Execute(context.Background(), Args{"id": job.ID, "wait": "exit"})
		done <- res
	}()

	var res Result
	select {
	case res = <-done:
	case <-time.After(2 * time.Second):
		close(release)
		t.Fatal("wait=exit 不该阻塞：宿主能唤醒时就该立刻返回")
	}
	if res.Await == nil {
		close(release)
		t.Fatalf("应上抛 Await: %s", res.Text())
	}
	if res.Await.Kind != AwaitSubagent || res.Await.ID != job.ID {
		close(release)
		t.Fatalf("Await 不对: %+v", *res.Await)
	}
	if !strings.Contains(res.Text(), "已转入后台等待") {
		close(release)
		t.Errorf("应告诉模型已转后台: %q", res.Text())
	}
	d, _ := res.Details.(map[string]any)
	if d["awaiting"] != true || d["done"] != false {
		close(release)
		t.Errorf("Details 不对: %+v", d)
	}

	close(release)
	// 等它真结束，免得 -race 下把还在跑的 goroutine 算成问题。
	if _, _, err := mgr.Wait(context.Background(), job.ID, WaitExit, 2*time.Second); err != nil {
		t.Fatalf("Wait: %v", err)
	}
}

// 已结束的任务照旧一次给完，不折腾宿主（多一次唤醒 = 多一次模型请求）。
func TestSubagentOutputNoAwaitWhenDone(t *testing.T) {
	mgr := NewSubagentManager(func(ctx context.Context, role, task string) (string, error) {
		return "早就好了", nil
	})
	tool := NewSubagentOutputTool(mgr, true)
	job, err := mgr.Start("worker", "快活")
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if _, _, err := mgr.Wait(context.Background(), job.ID, WaitExit, 2*time.Second); err != nil {
		t.Fatalf("Wait: %v", err)
	}
	res, _ := tool.Execute(context.Background(), Args{"id": job.ID, "wait": "exit"})
	if res.Await != nil {
		t.Fatalf("已结束的任务不该返回 Await: %s", res.Text())
	}
	if !strings.Contains(res.Text(), "早就好了") {
		t.Fatalf("应给出结论: %q", res.Text())
	}
}

// 能力开关必须一路传到工具，且描述跟着变（模型在两种宿主下读到不同的话）。
func TestRegistrySubagentAwaitFollowsOption(t *testing.T) {
	for _, want := range []bool{false, true} {
		reg, _ := DefaultRegistry(Options{Policy: testPolicy(t), AwaitWakeUp: want})
		tool, ok := reg.Get("subagent_output")
		if !ok {
			t.Fatal("没有注册 subagent_output")
		}
		out, ok := tool.(*SubagentOutputTool)
		if !ok {
			t.Fatalf("subagent_output 类型不对: %T", tool)
		}
		if out.AwaitWakeUp != want {
			t.Fatalf("AwaitWakeUp=%v 时工具拿到 AwaitWakeUp=%v", want, out.AwaitWakeUp)
		}
		desc := out.Description()
		if want && !strings.Contains(desc, "不会阻塞") {
			t.Errorf("开启唤醒时描述应说明不阻塞: %q", desc)
		}
		if !want && !strings.Contains(desc, "阻塞到") {
			t.Errorf("关闭唤醒时描述应说明会阻塞: %q", desc)
		}
		// 宿主拿 manager 只能靠这个入口：拿到的必须是工具在用的那一个。
		if got := Subagents(reg); got != out.Manager {
			t.Errorf("Subagents(reg) 与工具的管理器不一致")
		}
	}
}

// 子代理工具没注册时不该返回一个假的 manager（否则 supervisor 会去等一个
// 永远查不到的任务）。
func TestSubagentsHelperNilWhenDisabled(t *testing.T) {
	reg, _ := DefaultRegistry(Options{Policy: testPolicy(t), Disable: []string{"delegate"}})
	if got := Subagents(reg); got != nil {
		t.Fatalf("禁用 delegate 时应为 nil，得到 %v", got)
	}
	if got := Subagents(nil); got != nil {
		t.Fatalf("nil registry 应返回 nil，得到 %v", got)
	}
}
