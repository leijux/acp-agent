package main

// 后台等待 → 自动唤醒（只给 TUI 用）。
//
// 链路（与 tools.Result.Await 配套）：
//  1. 工具不再在内部阻塞等后台命令，而是把「等什么」上抛成 Result.Await
//     （见 internal/tools/bash.go 的 BashOutputTool.awaitResult）；
//  2. agent 收进 RunResult.Awaiting，本轮正常结束 —— 用户与界面立刻拿回控制权；
//  3. 本文件的 supervisor 在后台接着等那个 bash 会话，结束后把结果包成一条
//     <task_notification> 消息推进 channel；
//  4. TUI 的提交循环收到它就像收到一条输入：起一轮新对话。
//
// 为什么只有 TUI：ACP 没有 server-initiated turn，--mode json/rpc 由调用方驱动，
// 一次性 -p 跑完就该退出 —— 它们都无处安放这次唤醒，所以那边维持工具内阻塞的老
// 语义（tools.Options.AwaitWakeUp 为 false，工具压根不会返回 Await）。
//
// 不变量：
//   - 唤醒消息是**新的 user 消息**，绝不去改写已经发出去的 tool_result
//     （消息不可变 + 前缀缓存 + tool-pair 折叠都依赖这一点）；
//   - 同一个 bash 会话只挂一个 watcher（重复 Submit 直接忽略）；
//   - 等待用的 ctx 是界面级的，不是那一轮 turn 的 —— turn 结束会 cancel。

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/leijux/acp-agent/internal/tools"
)

const (
	// awaitTimeout 是单次等待的上限：到点也唤醒（告诉模型「还在跑」），
	// 免得一条卡死的命令让会话永远停在等待态。
	awaitTimeout = 10 * time.Minute
	// awaitMaxPerSession 是一次会话里允许的等待次数：防「等 → 醒 → 又等」无底洞，
	// 每醒一次都是一次完整的模型请求（真金白银）。
	awaitMaxPerSession = 20
	// awaitNotifyMaxChars 是唤醒消息里最多带多少输出（按 rune 计）。
	awaitNotifyMaxChars = 4000
)

// bashReader 是 supervisor 需要的最小能力（真实实现是 *tools.BashManager）。
// 抽成接口只为了能测：dedupe / 预算 / 超时文案不该靠真起进程验证。
type bashReader interface {
	Read(ctx context.Context, id string, cursor int, filter string, until tools.WaitUntil, timeout time.Duration) (tools.ReadResult, error)
}

// awaitSupervisor 在后台等一个 bash 会话结束，然后把通知交给界面。
type awaitSupervisor struct {
	bash bashReader
	wake chan string

	mu   sync.Mutex
	seen map[string]bool // 已在等的 sessionId：同一会话只挂一个 watcher
	n    int             // 本会话已用掉的等待次数
}

func newAwaitSupervisor(bash bashReader) *awaitSupervisor {
	return &awaitSupervisor{
		bash: bash,
		// 容量给满 20：wake 的读者只有提交循环一个，但等待项可能一次来好几个
		// （parallel 里并发读多个后台会话），别让它们互相阻塞。
		wake: make(chan string, awaitMaxPerSession),
		seen: make(map[string]bool, 4),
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
		if s.seen[aw.ID] {
			s.mu.Unlock()
			continue
		}
		if s.n >= awaitMaxPerSession {
			s.mu.Unlock()
			// 预算用完：立刻回一条，让模型知道别再等了（而不是静默丢掉）。
			s.push(ctx, fmt.Sprintf(
				"<task_notification id=%q status=\"budget_exhausted\">\n"+
					"本次会话的后台等待次数已用完（上限 %d）。请改用 bash_output(wait=\"none\") 主动查，或 bash_kill 终止。\n"+
					"</task_notification>\n这是宿主的自动通知，不是用户输入。", aw.ID, awaitMaxPerSession))
			continue
		}
		s.seen[aw.ID] = true
		s.n++
		s.mu.Unlock()

		accepted = append(accepted, aw.Label)
		go s.watch(ctx, aw)
	}
	return accepted
}

func (s *awaitSupervisor) watch(ctx context.Context, aw *tools.Await) {
	res, err := s.bash.Read(ctx, aw.ID, aw.Cursor, aw.Filter, tools.WaitExit, awaitTimeout)

	s.mu.Lock()
	delete(s.seen, aw.ID) // 结束就摘掉，之后同一个会话还能再被等（重新起命令另算）
	s.mu.Unlock()

	if ctx.Err() != nil {
		return // 界面已退出：没人听这次唤醒，也不再注入历史
	}
	s.push(ctx, taskNotification(aw, res, err))
}

// push 非阻塞地投递一条唤醒消息（界面退出后丢弃）。
func (s *awaitSupervisor) push(ctx context.Context, text string) {
	select {
	case s.wake <- text:
	case <-ctx.Done():
	}
}

// taskNotification 把一次等待的结果拼成给模型看的消息。
//
// 措辞要点：说明「这是宿主通知、不是用户输入」，否则模型会把它当成新指令；
// 同时给出退出码/状态，省得模型再去 bash_output 复查一遍。
func taskNotification(aw *tools.Await, res tools.ReadResult, err error) string {
	if err != nil {
		return fmt.Sprintf(
			"<task_notification id=%q status=\"error\">\n%v\n</task_notification>\n"+
				"这是宿主的自动通知，不是用户输入。该后台会话可能已被清理（或已结束）。",
			aw.ID, err)
	}
	status, exit := "exit", res.Exit
	switch {
	case res.Canceled:
		status = "canceled"
	case res.TimedOut:
		status = "timeout"
	}
	out := strings.TrimRight(res.Text, "\n")
	if r := []rune(out); len(r) > awaitNotifyMaxChars {
		out = string(r[:awaitNotifyMaxChars]) + "\n…（输出已截断）"
	}
	if out == "" {
		out = "(等待期间没有新输出)"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "<task_notification id=%q status=%q exitCode=%d cursor=%d>\n", aw.ID, status, exit, res.Next)
	b.WriteString(out)
	b.WriteString("\n</task_notification>\n")
	switch status {
	case "timeout":
		fmt.Fprintf(&b, "这条通知来自宿主（自动），不是用户输入：后台命令还在跑（已等满 %s），"+
			"上面的输出是这段时间的全部新内容。要继续等就再调 bash_output(wait=\"exit\")，"+
			"要停就 bash_kill。", awaitTimeout)
	case "canceled":
		b.WriteString("这条通知来自宿主（自动），不是用户输入：等待被中断了，命令可能还在跑，用 bash_output 查当前状态。")
	default:
		b.WriteString("这条通知来自宿主（自动），不是用户输入：后台命令已结束，直接基于上面的输出继续，不要重复执行它。")
	}
	return b.String()
}
