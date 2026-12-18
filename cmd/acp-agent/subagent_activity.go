package main

// 子代理的「执行过程」不进主对话流。
//
// 以前每一条子代理的工具调用都在主视图里打一行 `⚙ <title>`：worker 跑 40 步
// 就是 40 行齿轮，主对话被刷没，而且 subagentLine 还会 setKind/endPendingLine，
// 把主代理正在流式输出的正文切断成两块。
//
// 现在拆成三处承载：
//   - **活动栏**（`tui.UI.SetActivity`）：一行原地刷新的固定行，汇总所有正在跑的
//     子代理（步数 / 耗时 / 最近一个会改动的工具）。长 0 行，不占滚动历史。
//   - **/subagents**：逐次运行的明细（步数、失败、每步工具），按需查看。
//   - **subagentLine**：只剩「启动 / 结束 / 失败」这几条必须让人看见的行。
//
// 逐条 `⚙` 仍保留，但默认关闭（`--verbose-subagents` / config `subagent.verbose`
// / `/subagents verbose on` 才打开）。

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// subagentKeepRuns 是本进程保留的最近几次运行（/subagents 看明细用）。
	subagentKeepRuns = 32
	// subagentDetailMaxLines 是单次运行在内存里留的明细行上限。
	// 子代理偶尔会跑几百步；不设上限就是长会话里的无界内存。
	subagentDetailMaxLines = 400
	// subagentActivityThrottle 是活动栏的刷新节流：一次 delegate 可能并发四个子
	// 代理，每步都推一次消息只是白重绘（bubbletea 合帧也救不了 CPU）。
	subagentActivityThrottle = 150 * time.Millisecond
)

// subagentRun 是一次子代理运行的可见状态。
type subagentRun struct {
	mu      sync.Mutex
	seq     int // app 内递增编号（/subagents 的 #n）
	role    string
	started time.Time
	ended   time.Time
	done    bool
	outcome string // done | error（结束后才有意义）
	steps   int
	last    string          // 最近一个「会改动」的工具标题（活动栏用）
	lines   []string        // 明细：时间 / 工具 / 标题
	failed  map[string]bool // 已经报过的失败标题（同一处重复失败只报一行）
	logPath string
	logFile *os.File
}

// subagentRunView 是一条运行的只读快照。
type subagentRunView struct {
	seq     int
	role    string
	started time.Time
	elapsed time.Duration
	done    bool
	outcome string
	steps   int
	last    string
	lines   []string
	logPath string
}

// subagentActivity 是 app 上的聚合状态：运行清单 + 活动栏节流 + verbose 覆盖。
type subagentActivity struct {
	mu      sync.Mutex
	seq     int
	runs    []*subagentRun // 按启动顺序
	last    time.Time      // 上次推活动栏的时刻
	verbose *bool          // nil = 跟配置走（/subagents verbose on|off 覆盖）
}

// beginSubagentRun 登记一次运行，并让活动栏立刻显示它（步数 0 也算「在跑」）。
func (a *app) beginSubagentRun(role string) *subagentRun {
	r := &subagentRun{role: role, started: time.Now(), failed: map[string]bool{}}
	a.subAct.mu.Lock()
	a.subAct.seq++
	r.seq = a.subAct.seq
	a.subAct.runs = append(a.subAct.runs, r)
	if n := len(a.subAct.runs); n > subagentKeepRuns {
		// 只丢最旧的引用；已经结束的运行连日志文件一起由 Close 收尾。
		a.subAct.runs = append([]*subagentRun{}, a.subAct.runs[n-subagentKeepRuns:]...)
	}
	a.subAct.mu.Unlock()
	a.refreshSubagentActivity(true)
	return r
}

// endSubagentRun 结束一次运行：关日志、从活动栏摘掉、必要时清空活动行。
func (a *app) endSubagentRun(r *subagentRun, outcome string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.done = true
	r.outcome = outcome
	r.ended = time.Now()
	if r.logFile != nil {
		_ = r.logFile.Close()
		r.logFile = nil
	}
	r.mu.Unlock()
	a.refreshSubagentActivity(true)
}

// noteStep 记一步工具调用，返回累计步数。
func (r *subagentRun) noteStep(kind, title string) {
	if r == nil {
		return
	}
	now := time.Now()
	kind = strings.TrimSpace(kind)
	if kind == "" {
		kind = "tool"
	}
	r.mu.Lock()
	r.steps++
	// 「最近」只记会改动的工具：read/grep 每步都在变，活动栏会闪得没法读。
	if subagentKindMutates(kind) {
		r.last = clipText(title, 60)
	}
	if len(r.lines) < subagentDetailMaxLines {
		r.lines = append(r.lines, fmt.Sprintf("%s  %-7s %s",
			now.Format("15:04:05"), kind, clipText(title, 200)))
	}
	r.appendLogLocked(fmt.Sprintf("%s  %-7s %s", now.Format("2006-01-02T15:04:05"), kind, clipText(title, 200)))
	r.mu.Unlock()
}

// noteFailure 记一次工具调用失败；同一标题已经报过就返回 false（不重复打行）。
func (r *subagentRun) noteFailure(title string) bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failed[title] {
		return false
	}
	r.failed[title] = true
	r.lines = append(r.lines, fmt.Sprintf("%s  %-7s %s  FAILED", time.Now().Format("15:04:05"), "fail", clipText(title, 200)))
	r.appendLogLocked(fmt.Sprintf("%s  %-7s %s  FAILED", time.Now().Format("2006-01-02T15:04:05"), "fail", clipText(title, 200)))
	return true
}

// appendLogLocked 把一行明细追加到落盘文件（懒创建）。调用方须持 r.mu。
//
// 落盘的意义：进程退出后 `/subagents` 的清单就没了，而「刚才那个子代理到底
// 跑了什么」这种追查往往发生在之后 —— 文件在 DataDir/subagent-logs 下。
func (r *subagentRun) appendLogLocked(line string) {
	if r.logFile == nil {
		dir := DataDir()
		if dir == "" {
			return
		}
		d := filepath.Join(dir, "subagent-logs")
		if err := os.MkdirAll(d, 0o755); err != nil {
			return
		}
		name := fmt.Sprintf("%03d-%s-%s.log", r.seq, sanitizeFilePart(r.role), r.started.Format("20060102-150405"))
		path := filepath.Join(d, name)
		f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		if err != nil {
			return
		}
		r.logFile, r.logPath = f, path
	}
	fmt.Fprintln(r.logFile, line)
}

// sanitizeFilePart 把角色名收敛成文件名安全的形式（第三方角色名可能是任意串）。
func sanitizeFilePart(s string) string {
	if s == "" {
		return "sub"
	}
	var b strings.Builder
	for _, c := range s {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '-', c == '_':
			b.WriteRune(c)
		default:
			b.WriteByte('_')
		}
	}
	return b.String()
}

// snapshot 取一条运行的只读快照。
func (r *subagentRun) snapshot() subagentRunView {
	r.mu.Lock()
	defer r.mu.Unlock()
	end := r.ended
	if end.IsZero() {
		end = time.Now()
	}
	return subagentRunView{
		seq: r.seq, role: r.role, started: r.started,
		elapsed: end.Sub(r.started), done: r.done, outcome: r.outcome,
		steps: r.steps, last: r.last,
		lines: append([]string{}, r.lines...), logPath: r.logPath,
	}
}

// refreshSubagentActivity 把「正在跑的子代理」推成一行活动栏文案。
//
// force=false 时节流；结束时必须 force=true —— 否则最后一步的变更会被节流吞掉，
// 活动行会一直留在屏幕上。
func (a *app) refreshSubagentActivity(force bool) {
	if a.ui == nil {
		return
	}
	now := time.Now()
	a.subAct.mu.Lock()
	if !force && now.Sub(a.subAct.last) < subagentActivityThrottle {
		a.subAct.mu.Unlock()
		return
	}
	a.subAct.last = now
	runs := append([]*subagentRun{}, a.subAct.runs...)
	a.subAct.mu.Unlock()
	// ui 侧对同文案有去重，重复 SetActivity 不会重绘。
	a.ui.SetActivity(subagentActivityLine(runs))
}

// subagentActivityLine 把正在跑的子代理渲染成一行（没有则在跑返回空串 = 清行）。
func subagentActivityLine(runs []*subagentRun) string {
	var live []subagentRunView
	for _, r := range runs {
		if v := r.snapshot(); !v.done {
			live = append(live, v)
		}
	}
	if len(live) == 0 {
		return ""
	}
	var b strings.Builder
	if len(live) == 1 {
		b.WriteString("⚙ 子代理 ")
	} else {
		fmt.Fprintf(&b, "⚙ %d 个子代理运行中 · ", len(live))
	}
	for i, v := range live {
		if i > 0 {
			b.WriteString(" · ")
		}
		fmt.Fprintf(&b, "%s %d 步 %s", v.role, v.steps, fmtDuration(v.elapsed))
		if v.last != "" {
			fmt.Fprintf(&b, "（最近 %s）", v.last)
		}
	}
	return b.String()
}

// subagentVerbose 报告是否逐条回显子代理的工具调用。
//
// 优先级：`/subagents verbose on|off`（运行时）> config `subagent.verbose`
// / flag `--verbose-subagents`。
func (a *app) subagentVerbose() bool {
	a.subAct.mu.Lock()
	v := a.subAct.verbose
	a.subAct.mu.Unlock()
	if v != nil {
		return *v
	}
	return a.cfg.Subagent != nil && a.cfg.Subagent.Verbose
}

// subagentRuns 返回运行清单的快照（按启动顺序）。
func (a *app) subagentRuns() []subagentRunView {
	a.subAct.mu.Lock()
	runs := append([]*subagentRun{}, a.subAct.runs...)
	a.subAct.mu.Unlock()
	out := make([]subagentRunView, 0, len(runs))
	for _, r := range runs {
		out = append(out, r.snapshot())
	}
	return out
}

// printSubagents 实现 /subagents：
//
//	/subagents            列出本进程跑过的子代理（最近在前）
//	/subagents 3 | #3     打印第 3 次运行的逐条明细
//	/subagents verbose on|off  运行中切换「逐条回显 ⚙」
func (a *app) printSubagents(arg string) error {
	arg = strings.TrimSpace(arg)
	switch strings.ToLower(arg) {
	case "verbose":
		a.printSubagentsVerbose()
		return nil
	case "verbose on", "verbose off":
		on := strings.HasSuffix(strings.ToLower(arg), "on")
		a.subAct.mu.Lock()
		a.subAct.verbose = &on
		a.subAct.mu.Unlock()
		a.printSubagentsVerbose()
		return nil
	}

	runs := a.subagentRuns()
	if len(runs) == 0 {
		a.term.printf("%s\n", a.term.paint(cDim, "（本进程还没有跑过子代理）"))
		return nil
	}
	if arg == "" {
		a.term.printf("%s\n", a.term.paint(cDim, "子代理运行（最近在前）："))
		for i := len(runs) - 1; i >= 0; i-- {
			v := runs[i]
			state := "运行中"
			if v.done {
				state = v.outcome
			}
			line := fmt.Sprintf("  #%-3d %-10s %-7s %3d 步  %7s  %s",
				v.seq, v.role, state, v.steps, fmtDuration(v.elapsed),
				v.started.Format("15:04:05"))
			a.term.printf("%s\n", a.term.paint(cDim, line))
		}
		a.term.printf("%s\n", a.term.paint(cDim,
			"明细：/subagents <#编号>；逐条回显工具调用：/subagents verbose on"))
		return nil
	}

	seq, err := strconv.Atoi(strings.TrimPrefix(arg, "#"))
	if err != nil {
		return fmt.Errorf("/subagents 的参数应为编号（如 3 或 #3）或 verbose on|off，收到 %q", arg)
	}
	for _, v := range runs {
		if v.seq != seq {
			continue
		}
		state := "运行中"
		if v.done {
			state = v.outcome
		}
		a.term.printf("%s\n", a.term.paint(cDim,
			fmt.Sprintf("#%d %s %s · %d 步 · %s · 起于 %s",
				v.seq, v.role, state, v.steps, fmtDuration(v.elapsed), v.started.Format("15:04:05"))))
		if len(v.lines) == 0 {
			a.term.printf("%s\n", a.term.paint(cDim, "  （还没有工具调用）"))
		}
		for _, ln := range v.lines {
			a.term.printf("%s\n", a.term.paint(cDim, "  "+ln))
		}
		if v.logPath != "" {
			a.term.printf("%s\n", a.term.paint(cDim, "  落盘："+v.logPath))
		}
		return nil
	}
	return fmt.Errorf("没有编号为 %d 的子代理运行（/subagents 看清单）", seq)
}

func (a *app) printSubagentsVerbose() {
	state := "关"
	if a.subagentVerbose() {
		state = "开"
	}
	a.term.printf("%s\n", a.term.paint(cDim,
		fmt.Sprintf("子代理逐条回显：%s（/subagents verbose on|off 切换；默认只在活动栏与 /subagents 里看）", state)))
}
