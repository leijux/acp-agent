package main

// 后台等待 → 自动唤醒（只给 TUI 用）。
//
// 链路（与 tools.Result.Await 配套）：
//  1. 工具不再在内部阻塞等后台任务，而是把「等什么」上抛成 Result.Await
//     （见 internal/tools/bash.go 的 BashOutputTool.awaitResult 与
//     internal/tools/subagent_tools.go 的 SubagentOutputTool.awaitResult）；
//  2. agent 收进 RunResult.Awaiting，本轮正常结束 —— 用户与界面立刻拿回控制权；
//  3. 本文件的 supervisor 在后台接着等那个 bash 会话 / 子代理任务，结束后把结果
//     包成一条 <task_notification> 消息推进 channel；
//  4. TUI 的提交循环收到它就像收到一条输入：起一轮新对话。
//
// 为什么只有 TUI：ACP 没有 server-initiated turn，--mode json/rpc 由调用方驱动，
// 一次性 -p 跑完就该退出 —— 它们都无处安放这次唤醒，所以那边维持工具内阻塞的老
// 语义（tools.Options.AwaitWakeUp 为 false，工具压根不会返回 Await）。
//
// 不变量：
//   - 唤醒消息是**新的 user 消息**，绝不去改写已经发出去的 tool_result
//     （消息不可变 + 前缀缓存 + tool-pair 折叠都依赖这一点）；
//   - 同一个外部资源只挂一个 watcher（重复 Submit 直接忽略）；
//   - 等待用的 ctx 是界面级的，不是那一轮 turn 的 —— turn 结束会 cancel；
//     每条等待再挂一个子 ctx，好让 /await cancel 只停这一条、不影响别的。

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/leijux/acp-agent/internal/tools"
)

const (
	// awaitTimeout 是单次等待的上限：到点也唤醒（告诉模型「还在跑」），
	// 免得一条卡死的命令/子代理让会话永远停在等待态。
	awaitTimeout = 10 * time.Minute
	// awaitMaxPerSession 是一次会话里允许的等待次数：防「等 → 醒 → 又等」无底洞，
	// 每醒一次都是一次完整的模型请求（真金白银）。
	awaitMaxPerSession = 20
	// awaitNotifyMaxChars 是唤醒消息里最多带多少内容（按 rune 计）。
	awaitNotifyMaxChars = 4000
)

// bashReader 是 supervisor 需要的最小能力（真实实现是 *tools.BashManager）。
// 抽成接口只为了能测：dedupe / 预算 / 超时文案不该靠真起进程验证。
type bashReader interface {
	Read(ctx context.Context, id string, cursor int, filter string, until tools.WaitUntil, timeout time.Duration) (tools.ReadResult, error)
}

// subagentWaiter 是等子代理结束的最小能力（真实实现是 *tools.SubagentManager）。
type subagentWaiter interface {
	Wait(ctx context.Context, id string, until tools.WaitUntil, timeout time.Duration) (tools.SubagentJob, bool, error)
}

// awaitOutcome 是一次等待的结局，交给 taskNotification 拼消息。
//
// 两种来源（bash / 子代理）的「结局」形状完全不同：bash 有退出码和游标，
// 子代理只有结论和失败原因。所以这里只留共性字段，差异塞进 Attrs。
type awaitOutcome struct {
	Status string // exit | timeout | canceled | error
	Attrs  string // 开始标签里的附加属性：exitCode=0 cursor=29 / role=worker
	Text   string // 等待期间的新输出 / 子代理结论
	Note   string // 结局说明；留空按 status 与来源用默认句
}

// awaitWatch 是一条正在进行的等待。
type awaitWatch struct {
	aw     *tools.Await
	since  time.Time
	cancel context.CancelFunc // /await cancel 只停这一条
}

// awaitInfo 是 /await 展示用的一条记录。
type awaitInfo struct {
	ID    string
	Label string
	Kind  tools.AwaitKind
	Since time.Time
}

// awaitSupervisor 在后台等一个外部任务结束，然后把通知交给界面。
type awaitSupervisor struct {
	bash bashReader
	sub  subagentWaiter // nil = 本宿主不支持等子代理

	wake chan string

	mu   sync.Mutex
	seen map[string]*awaitWatch // 外部资源 id → 正在等的；同一资源只挂一个
	n    int                    // 本会话已用掉的等待次数
}

func newAwaitSupervisor(bash bashReader, sub subagentWaiter) *awaitSupervisor {
	return &awaitSupervisor{
		bash: bash,
		sub:  sub,
		// 容量给满 20：wake 的读者只有提交循环一个，但等待项可能一次来好几个
		// （parallel 里并发读多个后台会话），别让它们互相阻塞。
		wake: make(chan string, awaitMaxPerSession),
		seen: make(map[string]*awaitWatch, 4),
	}
}

// Wake 是唤醒消息的出口。TUI 的提交循环从这个 channel 起新的一轮。
func (s *awaitSupervisor) Wake() <-chan string { return s.wake }

// Submit 接管一批等待项。ctx 必须是界面/进程级的（不是单轮 turn 的）。
//
// 返回被真正接管（会唤醒）的标签，供界面先打一行「在等谁」。
func (s *awaitSupervisor) Submit(ctx context.Context, list []*tools.Await) []string {
	var accepted []string
	for _, aw := range list {
		if aw == nil || aw.ID == "" {
			continue
		}
		s.mu.Lock()
		if _, ok := s.seen[aw.ID]; ok {
			s.mu.Unlock()
			continue
		}
		if s.n >= awaitMaxPerSession {
			s.mu.Unlock()
			// 预算用完：立刻回一条，让模型知道别再等了（而不是静默丢掉）。
			s.push(ctx, fmt.Sprintf(
				"<task_notification id=%q status=\"budget_exhausted\">\n"+
					"本次会话的后台等待次数已用完（上限 %d）。请改用主动查询（bash_output / subagent_output 的 wait=\"none\"），或直接终止它。\n"+
					"</task_notification>\n这是宿主的自动通知，不是用户输入。", aw.ID, awaitMaxPerSession))
			continue
		}
		wctx, cancel := context.WithCancel(ctx)
		s.seen[aw.ID] = &awaitWatch{aw: aw, since: time.Now(), cancel: cancel}
		s.n++
		s.mu.Unlock()

		accepted = append(accepted, awaitTitle(aw))
		go s.watch(ctx, wctx, aw)
	}
	return accepted
}

// watch 等一条，结束后把通知推进 channel。
//
// parent 是界面级 ctx（只用于投递），wctx 是这条等待自己的 ctx（取消用）：
// 两者不能混 —— 投递时 wctx 刚被取消是**正常**结局，拿它当「没人听」会把
// 所有唤醒都丢掉。
func (s *awaitSupervisor) watch(parent, wctx context.Context, aw *tools.Await) {
	out := s.wait(wctx, aw)
	// 必须在 cancel 之前看：这是「用户 /await cancel」与「界面退出」的唯一区分。
	canceled := wctx.Err() != nil

	s.mu.Lock()
	if w, ok := s.seen[aw.ID]; ok && w.aw == aw {
		delete(s.seen, aw.ID) // 结束就摘掉，之后同一个资源还能再被等
		s.mu.Unlock()
		w.cancel()
	} else {
		s.mu.Unlock()
	}

	if canceled {
		// 用户取消 / 界面退出：没人听这次唤醒，也不再往历史里注入消息
		// （否则 /await cancel 就成了「取消不掉」）。
		return
	}
	s.push(parent, taskNotification(aw, out))
}

// wait 按 Await 的类型分派到对应的来源。
func (s *awaitSupervisor) wait(ctx context.Context, aw *tools.Await) awaitOutcome {
	if aw.Kind == tools.AwaitSubagent {
		return s.waitSubagent(ctx, aw)
	}
	return s.waitBash(ctx, aw)
}

func (s *awaitSupervisor) waitBash(ctx context.Context, aw *tools.Await) awaitOutcome {
	res, err := s.bash.Read(ctx, aw.ID, aw.Cursor, aw.Filter, tools.WaitExit, awaitTimeout)
	if err != nil {
		return awaitOutcome{
			Status: "error",
			Text:   err.Error(),
			Note:   "这条通知来自宿主（自动），不是用户输入：该后台会话可能已被清理（或已结束）。",
		}
	}
	status := "exit"
	switch {
	case res.Canceled:
		status = "canceled"
	case res.TimedOut:
		status = "timeout"
	}
	return awaitOutcome{
		Status: status,
		Attrs:  fmt.Sprintf("exitCode=%d cursor=%d", res.Exit, res.Next),
		Text:   res.Text,
	}
}

func (s *awaitSupervisor) waitSubagent(ctx context.Context, aw *tools.Await) awaitOutcome {
	if s.sub == nil {
		return awaitOutcome{
			Status: "error",
			Text:   "宿主没有接管子代理等待（AwaitWakeUp 未开启）",
			Note:   "这条通知来自宿主（自动），不是用户输入：请用 subagent_output(wait=\"exit\") 复查。",
		}
	}
	job, finished, err := s.sub.Wait(ctx, aw.ID, tools.WaitExit, awaitTimeout)
	if err != nil && job.ID == "" {
		// 不是「等超时/被取消」，而是这条任务压根不存在（已被回收）。
		return awaitOutcome{
			Status: "error",
			Text:   err.Error(),
			Note:   "这条通知来自宿主（自动），不是用户输入：任务可能已被回收（已结束的任务不会一直留着）。",
		}
	}
	status := "exit"
	switch {
	case job.Cancelled:
		status = "canceled"
	case job.Err != "":
		status = "error"
	case !finished:
		status = "timeout"
	}
	text := job.Result
	if job.Err != "" {
		text = job.Err
		if job.Result != "" {
			text += "\n\n" + job.Result
		}
	}
	if text == "" && !finished {
		text = "(任务仍在运行，暂无结论)"
	}
	return awaitOutcome{
		Status: status,
		Attrs:  fmt.Sprintf("role=%s", job.Role),
		Text:   text,
	}
}

// push 非阻塞地投递一条唤醒消息（界面退出后丢弃）。
func (s *awaitSupervisor) push(ctx context.Context, text string) {
	select {
	case s.wake <- text:
	case <-ctx.Done():
	}
}

// Pending 返回正在等的任务（按 id 升序，便于稳定展示）。
func (s *awaitSupervisor) Pending() []awaitInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]awaitInfo, 0, len(s.seen))
	for _, w := range s.seen {
		out = append(out, awaitInfo{ID: w.aw.ID, Label: w.aw.Label, Kind: w.aw.Kind, Since: w.since})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// Cancel 取消一条等待，返回是否找到。
//
// 只停「唤醒」，不终止命令/子代理本身：等待是宿主的便利，杀进程得用
// bash_kill / subagent_kill（模型也可能还想看它的结果）。
//
// 从 seen 里同步删掉（而不是等 watcher goroutine 醒过来再删）：否则 /await
// 刚取消完还是列出来，/await cancel all 也会把已取消的再数一遍。
func (s *awaitSupervisor) Cancel(id string) bool {
	s.mu.Lock()
	w, ok := s.seen[id]
	if ok {
		delete(s.seen, id)
	}
	s.mu.Unlock()
	if !ok {
		return false
	}
	w.cancel()
	return true
}

// CancelAll 取消全部等待，返回取消了几条。
func (s *awaitSupervisor) CancelAll() int {
	s.mu.Lock()
	list := make([]*awaitWatch, 0, len(s.seen))
	for id, w := range s.seen {
		list = append(list, w)
		delete(s.seen, id)
	}
	s.mu.Unlock()
	for _, w := range list {
		w.cancel()
	}
	return len(list)
}

// Used 返回本会话已用掉的等待次数与上限。
func (s *awaitSupervisor) Used() (used, max int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.n, awaitMaxPerSession
}

// awaitTitle 是人读的一行描述（界面提示 + /await 列表）。
func awaitTitle(aw *tools.Await) string {
	if aw.Kind == tools.AwaitSubagent {
		return fmt.Sprintf("%s（子代理）", aw.ID)
	}
	return aw.Label
}

// taskNotification 把一次等待的结果拼成给模型看的消息。
//
// 措辞要点：说明「这是宿主通知、不是用户输入」，否则模型会把它当成新指令；
// 同时给出状态与退出码/结论，省得模型再去查一遍。
func taskNotification(aw *tools.Await, out awaitOutcome) string {
	text := strings.TrimRight(out.Text, "\n")
	if r := []rune(text); len(r) > awaitNotifyMaxChars {
		text = string(r[:awaitNotifyMaxChars]) + "\n…（输出已截断）"
	}
	if text == "" {
		text = "(等待期间没有新输出)"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "<task_notification id=%q status=%q", aw.ID, out.Status)
	if out.Attrs != "" {
		b.WriteString(" " + out.Attrs)
	}
	b.WriteString(">\n")
	b.WriteString(text)
	b.WriteString("\n</task_notification>\n")
	if out.Note != "" {
		b.WriteString(out.Note)
	} else {
		b.WriteString(defaultNote(aw.Kind, out.Status))
	}
	return b.String()
}

// defaultNote 是结局说明：两种来源用不同的「下一步能干什么」。
func defaultNote(kind tools.AwaitKind, status string) string {
	what, requery, kill := "后台命令", "bash_output", "bash_kill"
	if kind == tools.AwaitSubagent {
		what, requery, kill = "后台子代理", "subagent_output", "subagent_kill"
	}
	const lead = "这条通知来自宿主（自动），不是用户输入："
	switch status {
	case "timeout":
		return fmt.Sprintf("%s%s还在跑（已等满 %s），上面的内容是截至此刻的。要继续等就再调 %s(wait=\"exit\")，要停就 %s。",
			lead, what, awaitTimeout, requery, kill)
	case "canceled":
		return fmt.Sprintf("%s等待被中断了，%s可能还在跑，用 %s 查当前状态。", lead, what, requery)
	case "error":
		return fmt.Sprintf("%s%s出错了，原因见上。", lead, what)
	default:
		return fmt.Sprintf("%s%s已结束，直接基于上面的结果继续，不要重复执行它。", lead, what)
	}
}

// awaitElapsed 是 /await 列表里的「已等多久」。
func awaitElapsed(d time.Duration) string {
	if d < time.Second {
		return "0s"
	}
	d = d.Round(time.Second)
	if d < time.Minute {
		return fmt.Sprintf("%ds", int(d.Seconds()))
	}
	if d < time.Hour {
		return fmt.Sprintf("%dm%02ds", int(d/time.Minute), int((d%time.Minute)/time.Second))
	}
	return fmt.Sprintf("%dh%02dm", int(d/time.Hour), int((d%time.Hour)/time.Minute))
}
