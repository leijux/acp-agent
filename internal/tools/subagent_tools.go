package tools

// subagent_output / subagent_kill：后台子代理任务的读取与终止。
//
// 与 bash_output / bash_kill 一一对应 —— 模型已经熟悉这套「后台任务 + 轮询/等待」
// 的用法，子代理沿用同一形状，不用重新学。

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// SubagentOutputTool 读取后台子代理任务的结论。
type SubagentOutputTool struct {
	Manager *SubagentManager
	// AwaitWakeUp 表示宿主能接管「等子代理结束」（Result.Await）：
	// 为 true 时 wait=exit 不再阻塞（子代理常常跑几分钟，阻塞会把整轮卡住），
	// 而是把等待上抛给宿主，由它在结束后唤醒。
	AwaitWakeUp bool
}

func NewSubagentOutputTool(m *SubagentManager, awaitWakeUp bool) *SubagentOutputTool {
	return &SubagentOutputTool{Manager: m, AwaitWakeUp: awaitWakeUp}
}

// Subagents 返回注册表里子代理工具所用的管理器（没注册子代理工具时为 nil）。
//
// 宿主要接管「等子代理结束」（Result.Await 的 AwaitSubagent）时用它：必须是
// 工具真正在用的那个管理器，否则 Wait 只会报「找不到任务」。
func Subagents(r *Registry) *SubagentManager {
	if r == nil {
		return nil
	}
	t, ok := r.Get("subagent_output")
	if !ok {
		return nil
	}
	s, ok := t.(*SubagentOutputTool)
	if !ok {
		return nil
	}
	return s.Manager
}

func (*SubagentOutputTool) Name() string { return "subagent_output" }
func (t *SubagentOutputTool) Description() string {
	if t.AwaitWakeUp {
		return "读取 delegate 起的后台子代理任务。不给 id 时列出全部任务。" +
			"wait=exit 不会阻塞：工具立刻返回当前快照并转入后台等待，" +
			"任务结束时宿主自动叫醒你（无需反复轮询）；" +
			"结论只有第一次读时会完整返回，之后仍可反复读（文本不会被消费）。"
	}
	return "读取 delegate 起的后台子代理任务。不给 id 时列出全部任务。" +
		"wait=exit 会阻塞到任务结束（比反复轮询省 token），默认立即返回当前状态。" +
		"任务结束后结论只有第一次读时会完整返回，之后仍可反复读（文本不会被消费）。"
}
func (t *SubagentOutputTool) Parameters() map[string]any {
	timeoutHint := "等待超时毫秒（exit 默认 120000，上限 300000）"
	if t.AwaitWakeUp {
		timeoutHint = "阻塞等待的超时毫秒（转后台等待时由宿主控制：默认 10 分钟后唤醒；上限 300000）"
	}
	return Schema(map[string]any{
		"id":        Prop("string", "delegate 返回的 jobId（如 sub-1）；留空列出全部任务"),
		"wait":      Prop("string", "none（默认，立即返回）| exit（等到任务结束）"),
		"timeoutMs": PropInt(timeoutHint, 0),
		"cleanup":   Prop("boolean", "true = 删除该任务的 git 工作区（确认已合并/已丢弃后用）"),
	})
}

// ConcurrencySafe 为 true：只读任务状态，多个子任务可以同时等。
func (*SubagentOutputTool) ConcurrencySafe() bool { return true }
func (*SubagentOutputTool) Mutates() bool         { return false }

func (t *SubagentOutputTool) Execute(ctx context.Context, a Args) (Result, error) {
	if t.Manager == nil {
		return ErrorResult("subagent_output 未启用（宿主未注入子代理管理器）"), nil
	}
	if a.Bool("cleanup", false) {
		id := strings.TrimSpace(a.Str("id", ""))
		if id == "" {
			return ErrorResult("cleanup 需要 id"), nil
		}
		done, err := t.Manager.CleanupWorktree(id)
		if err != nil {
			return ErrorResult("%v", err), nil
		}
		if !done {
			// Windows 上很常见：杀毒/索引服务还在扫刚检出的文件。已转后台重试。
			return Result{Content: []Block{{Kind: KindText, Text: "目录仍被占用，正在后台继续清理（Windows 上杀毒/索引服务扫完就放，通常几秒内完成；分支未动）。"}}}, nil
		}
		return Result{Content: []Block{{Kind: KindText, Text: "已删除该任务的 git 工作区（分支未动，由你决定去留）。"}}}, nil
	}
	id := strings.TrimSpace(a.Str("id", ""))
	if id == "" {
		jobs := t.Manager.List()
		if len(jobs) == 0 {
			return Result{Content: []Block{{Kind: KindText, Text: "（没有后台子代理任务）"}}}, nil
		}
		var b strings.Builder
		b.WriteString("后台子代理任务：\n")
		for _, j := range jobs {
			fmt.Fprintf(&b, "- %s [%s] %s · %s · %s\n", j.ID, j.Role, statusText(j),
				fmtDuration(j.Elapsed()), clip(j.Task, 100))
		}
		return Result{
			Content: []Block{{Kind: KindText, Text: b.String()}},
			Details: map[string]any{"jobs": len(jobs)},
		}, nil
	}

	until, err := parseWaitUntil(a.Str("wait", ""))
	if err != nil {
		return ErrorResult("%v", err), nil
	}
	// 宿主能接管等待时，先把快照交回去、把「等什么」上抛：
	// 子代理经常跑几分钟，阻塞会占着 executor 槽位与整个 turn。
	// 已经结束的任务照旧一次给完（不折腾宿主）。
	if t.AwaitWakeUp && until != WaitNone {
		if job, finished, werr := t.Manager.Wait(ctx, id, WaitNone, 0); werr == nil && !finished {
			return t.awaitResult(job), nil
		}
	}
	timeoutMs := a.Int("timeoutMs", 0)
	if timeoutMs <= 0 {
		timeoutMs = int64(defaultSubagentWait / time.Millisecond)
	}
	if timeoutMs > maxWaitTimeoutMs {
		timeoutMs = maxWaitTimeoutMs
	}
	job, finished, werr := t.Manager.Wait(ctx, id, until, time.Duration(timeoutMs)*time.Millisecond)
	if werr != nil {
		if job.ID == "" {
			return ErrorResult("%v", werr), nil
		}
		// ctx 取消不算失败：把当前快照交回去。
		finished = false
	}
	// 结论给足一点（24KB，与 delegate wait=true 一致），别让模型为了补细节再等一轮。
	text := renderSubagentJob(job, 24<<10)
	if until != WaitNone && !finished {
		text += fmt.Sprintf("（等待超时 %s，任务仍 %s：可再调一次带 wait=exit）\n",
			time.Duration(timeoutMs)*time.Millisecond, statusText(job))
	}
	return Result{
		Content: []Block{{Kind: KindText, Text: text}},
		Details: map[string]any{
			"id": job.ID, "role": job.Role, "running": job.Running,
			"done": finished, "cancelled": job.Cancelled, "err": job.Err,
		},
	}, nil
}

// awaitResult 把「转后台等待」包成一个结果：先给出当前快照，再挂上 Await。
//
// 措辞与 bash_output 一致，但换掉能干的动作：子代理没有输出流可分页读，
// 所以提示的是 subagent_kill（而不是 subagent_output 反复轮询）。
func (t *SubagentOutputTool) awaitResult(job SubagentJob) Result {
	text := renderSubagentJob(job, 24<<10)
	text += fmt.Sprintf("\n\n[%s [%s] 已转入后台等待：任务结束、出错或被取消时会自动叫醒你，"+
		"不需要再调 subagent_output；想主动查/终止可以用 subagent_output(wait=\"none\") 或 subagent_kill]",
		job.ID, statusText(job))
	return Result{
		Content: []Block{{Kind: KindText, Text: text}},
		Details: map[string]any{
			"id": job.ID, "role": job.Role, "status": statusText(job),
			"running": job.Status == SubagentRunning, "queued": job.Status == SubagentQueued,
			"done": false, "awaiting": true,
		},
		Await: &Await{
			Kind:  AwaitSubagent,
			ID:    job.ID,
			Label: job.ID,
		},
	}
}

// SubagentKillTool 终止后台子代理任务。
type SubagentKillTool struct{ Manager *SubagentManager }

func NewSubagentKillTool(m *SubagentManager) *SubagentKillTool {
	return &SubagentKillTool{Manager: m}
}

func (*SubagentKillTool) Name() string { return "subagent_kill" }
func (*SubagentKillTool) Description() string {
	return "终止一个后台子代理任务（不给 id 时终止全部）。已结束的任务不受影响。"
}
func (*SubagentKillTool) Parameters() map[string]any {
	return Schema(map[string]any{
		"id":  Prop("string", "要终止的 jobId；留空终止全部"),
		"all": Prop("boolean", "true = 终止全部任务"),
	})
}

func (*SubagentKillTool) ConcurrencySafe() bool { return false }
func (*SubagentKillTool) Mutates() bool         { return true }

func (t *SubagentKillTool) Execute(_ context.Context, a Args) (Result, error) {
	if t.Manager == nil {
		return ErrorResult("subagent_kill 未启用（宿主未注入子代理管理器）"), nil
	}
	id := strings.TrimSpace(a.Str("id", ""))
	if id == "" || a.Bool("all", false) {
		t.Manager.KillAll()
		return Result{Content: []Block{{Kind: KindText, Text: "已终止全部后台子代理任务。"}}}, nil
	}
	if err := t.Manager.Kill(id); err != nil {
		return ErrorResult("%v", err), nil
	}
	return Result{
		Content: []Block{{Kind: KindText, Text: fmt.Sprintf("已终止 %s。", id)}},
		Details: map[string]any{"id": id},
	}, nil
}
