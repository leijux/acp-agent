package main

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/leijux/acp-agent/internal/acp"
	"github.com/leijux/acp-agent/internal/tools"
	"github.com/leijux/acp-agent/internal/tui"
	coreagent "github.com/leijux/acp-agent/internal/agent"
)

// 子代理通过 ACP 协议驱动本程序自身：
//
//	主进程(acp-agent REPL)  ──spawn──▶  acp-agent --acp（stdio JSON-RPC）
//	     │  client 侧                          │  agent 侧
//	     └──── session/prompt ────────────────▶│
//	     ◀──── session/update 通知 ────────────┘
//	     ◀──── session/request_permission ─────┘   （子代理的工具确认回传到主进程）
//
// 走 ACP 而不是进程内直接调 agent 的好处：
//   - 上下文、kernel 会话、工具状态天然隔离，子代理看不到主会话历史
//   - 子代理崩了不会带走主进程
//   - 同一套协议可以换成任意第三方 ACP agent（改 Command 即可）
//
// 代价是每次 delegate 要起一个进程（kernel 首次 NewSession 要编译 400KB bundle，约 100ms；之后 ~1–3ms），
// 相对一次 LLM 往返可以忽略。

// SubagentConfig 描述如何启动子代理。为零值时用「自身 + --acp」。
type SubagentConfig struct {
	// Command 是可执行文件。留空或 "self" 表示用当前可执行文件。
	Command string `json:"command,omitempty"`
	// Args 追加在自动生成的参数之后。
	Args []string `json:"args,omitempty"`
	// Model 非空时用 -m 覆盖子代理模型（角色差异化最省事的做法）。
	Model string `json:"model,omitempty"`
	// Permissions 是子代理自己的权限档位，缺省继承主进程。
	//
	// 无论取什么值，子进程都会以 ask 启动，从而把改动型工具上报回主进程，
	// 由主进程的权限守卫最终裁决（否则 delegate 就成了绕过确认的后门）。
	Permissions string `json:"permissions,omitempty"`
	// Env 追加环境变量，格式 KEY=VALUE。
	Env []string `json:"env,omitempty"`
	// KeepOnInterrupt 为 true 时，用户按 Esc / Ctrl-C 只停当前 turn，
	// 不连带终止后台子代理（默认会全部终止：用户以为停了，
	// 但子代理还在改文件是最坏的预期）。
	KeepOnInterrupt bool `json:"keepOnInterrupt,omitempty"`
	// Verbose 为 true 时逐条回显子代理的工具调用（主视图一行一个 ⚙）。
	//
	// 默认关：worker 跑 40 步就是 40 行齿轮，主对话会被刷没。默认只给活动栏
	// （一行原地刷新）+ `/subagents` 明细；这里只是排查时的开关。
	Verbose bool `json:"verbose,omitempty"`
}

// isSelf 报告是否要启动自身。
func (c SubagentConfig) isSelf() bool {
	return c.Command == "" || c.Command == "self" || c.Command == "self:"+execSelfName()
}

func execSelfName() string {
	if exe, err := os.Executable(); err == nil {
		return exe
	}
	return "acp-agent"
}

// buildSpec 组装子代理启动参数。
//
// 关键约束：
//   - --acp：以 ACP agent 模式运行（stdio JSON-RPC）
//   - --permissions ask：改动型工具必须上报回主进程裁决
//   - --disable-tools delegate：禁止子代理再委派，防无限递归
//   - --root：与主进程同一个工作目录根，避免子代理在别处动手
func (a *app) buildSpec(role string) (acp.SubagentSpec, error) {
	return a.buildSpecIn(a.cfg.Root, role)
}

// buildSpecIn 用指定的工作目录构造子代理启动参数。
//
// ACP 模式下会话的 cwd 不一定是进程启动目录（多项目客户端会切项目），
// 子代理必须落在「这个会话」的目录里，否则它会在另一个项目里动手。
func (a *app) buildSpecIn(root, role string) (acp.SubagentSpec, error) {
	if strings.TrimSpace(root) == "" {
		root = a.cfg.Root
	}
	cfg := SubagentConfig{}
	if a.cfg.Subagent != nil {
		cfg = *a.cfg.Subagent
	}
	self := cfg.isSelf()

	command := cfg.Command
	if self {
		exe, err := os.Executable()
		if err != nil {
			return acp.SubagentSpec{}, fmt.Errorf("无法定位自身可执行文件: %w", err)
		}
		command = exe
	}

	// --no-session：子代理只用 kernel 的压缩与 provider，不落任何会话。
	// 光“不传 --session”不够：子进程继承父进程环境（internal/acp 里是
	// append(os.Environ(), …)），父进程的 ACP_AGENT_SESSION 会漏进来，
	// 于是子代理跑完会把父会话的 transcript 覆盖成自己的（--session 是活文件，
	// 每轮会回写）。
	args := []string{"--acp", "--no-color", "--no-session", "--root", root}
	if a.cfg.Provider != "" {
		args = append(args, "--provider", a.cfg.Provider)
	}
	model := cfg.Model
	if model == "" {
		model = a.resolveModelID()
	}
	if model != "" {
		args = append(args, "-m", model)
	}
	perm := cfg.Permissions
	if perm == "" {
		perm = permAsk // 必须 ask：让子代理把改动上报回来
	}
	args = append(args, "--permissions", perm)
	args = append(args, "--disable-tools", "delegate")
	// 角色：名字不仅要出现在日志里，还得让子代理知道自己的行为边界。
	// 主进程把名字传下去，子进程把它拼进 system prompt
	// （internal/agent.RolePrompt → ContextOptions.ExtraInstructions）。
	// 未知角色直接拒绝：静默忽略会变成「叫 worker 但行为跟主 agent 一样」的怪状态。
	if role != "" {
		if !coreagent.KnownRole(role) {
			return acp.SubagentSpec{}, fmt.Errorf("未知子代理角色 %q（可用：%s）",
				role, strings.Join(coreagent.Roles(), ", "))
		}
		args = append(args, "--role", role)
	}
	// 子代理不加载中文分词词典：它只负责干活，不做 BM25 检索（压缩决策由
	// 主进程的 kernel 做），而词典要占 ~30MB 内存 + ~50ms 启动。
	// 分词器已经没有命令行开关，所以用环境变量关：优先级是 flag > env > 配置文件，
	// 所以即使是子代理自己的 config.json 写了 segmenter=gse，也会被这里盖掉。
	// 子进程会继承主进程环境，重复的 key 以追加在后面的为准（os/exec 语义）。
	env := append(append([]string{}, cfg.Env...), "ACP_AGENT_SEGMENTER=rune")
	// 子代理不背主进程的 MCP server 集合：启动更快、工具表更小、
	// 权限面更窄。需要时给 SubagentConfig.Args 传 --mcp-config 单独开。
	args = append(args, "--no-mcp")
	// 子代理不继承主进程的会话文件，但共享配置目录（API key 在那里）。
	if cc := os.Getenv("ACP_AGENT_CONFIG"); cc != "" {
		args = append(args, "--config", cc)
	}
	args = append(args, cfg.Args...)

	return acp.SubagentSpec{
		Command: command,
		Args:    args,
		Env:     env,
		Dir:     root,
	}, nil
}

// resolveModelID 返回子代理默认模型：优先 Subagent.Model，其次当前会话模型。
// agent 为 nil 时（纯配置场景、测试）回退到 cfg.Model。
func (a *app) resolveModelID() string {
	if a.agent != nil {
		return a.agent.Model().ID
	}
	return a.cfg.Model
}

// runSubagent 实现 tools.SubagentRunner：起一个 ACP 子代理，跑一轮，返回文本。
func (a *app) runSubagent(ctx context.Context, role, task string) (string, error) {
	out, err := a.runSubagentOutcome(ctx, a.cfg.Root, role, task)
	return out.Text, err
}

// runSubagentIn 让子代理在指定工作目录里跑（ACP 会话用会话自己的 cwd）。
func (a *app) runSubagentIn(ctx context.Context, root, role, task string) (string, error) {
	out, err := a.runSubagentOutcome(ctx, root, role, task)
	return out.Text, err
}

// runSubagentSpec 是 tools.SubagentRunnerEx 的实现：把 worktree 当 --root。
//
// worktree 由 Manager 建好（它管任务生命周期），这里只负责「在哪个目录起进程」。
// 子代理的 --root 跟着变，所以它读写文件、跑 git 都落在自己那份工作区里。
func (a *app) runSubagentSpec(ctx context.Context, root string, spec tools.SubagentRunSpec) (tools.SubagentOutcome, error) {
	dir := root
	if spec.Worktree != "" {
		dir = spec.Worktree
	}
	out, err := a.runSubagentOutcome(ctx, dir, spec.Role, spec.Task)
	if spec.Worktree != "" && out.Text != "" {
		// 让主 agent 一眼知道结论来自哪份工作区（它要按这个路径去 merge/apply）。
		out.Text = fmt.Sprintf("[worktree %s]\n%s", spec.Worktree, out.Text)
	}
	return out, err
}

// runSubagentOutcome 是真正拉起子代理进程的地方，返回结构化结果。
func (a *app) runSubagentOutcome(ctx context.Context, root, role, task string) (tools.SubagentOutcome, error) {
	spec, err := a.buildSpecIn(root, role)
	if err != nil {
		return tools.SubagentOutcome{}, err
	}

	started := time.Now()
	// 这次运行的可见状态：活动栏（一行）+ /subagents 明细。结束（包括启动失败、
	// 取消、报错）都要摘掉，否则活动行会永远挂在屏幕上。
	run := a.beginSubagentRun(role)
	outcome := "error"
	defer func() { a.endSubagentRun(run, outcome) }()
	if a.term != nil {
		// 不再重复 task：上面那行「→ delegate agent=… task=…」已经打过了。
		line := "启动"
		if hint := subagentCmdHint(spec); hint != "" {
			line += " · " + hint
		}
		a.subagentLine("%s %s %s",
			a.term.paint(cDim, "↳ 子代理"), a.term.paint(cBold, role),
			a.term.paint(cDim, line))
	}

	stderr := a.subagentStderr(role)
	// 子代理退出时把最后一行（可能没有换行）刷出来。
	defer stderr.Flush()
	sub, err := acp.SpawnSubagent(ctx, acp.SubagentOptions{
		Spec:         spec,
		ClientInfo:   acp.Implementation{Name: "acp-agent", Version: version},
		OnPermission: a.subagentPermission(role),
		OnUpdate:     a.subagentUpdate(run),
		Stderr:       stderr,
	})
	if err != nil {
		a.subagentDone(role, started, 0, "", fmt.Errorf("启动失败: %w", err))
		// 标成 fatal：exe 找不到 / 权限不足 / ACP 握手失败，重试只会白再花一次
		// 启动成本与权限询问（Manager 看到 ErrSubagentFatal 就不再重试）。
		return tools.SubagentOutcome{}, fmt.Errorf("%w: %v", tools.ErrSubagentFatal, err)
	}
	defer sub.Close()

	res, err := sub.Prompt(ctx, task)
	if err != nil {
		a.subagentDone(role, started, 0, "", err)
		return tools.SubagentOutcome{}, err
	}
	outcome = "done"
	a.subagentDone(role, started, res.ToolCalls, res.Text, nil)

	out := tools.SubagentOutcome{
		Text:       formatSubagentResult(role, res),
		ToolCalls:  res.ToolCalls,
		StopReason: res.StopReason,
		Turns:      1, // 一次 Prompt = 一轮；子代理不接续对话
	}
	if res.Usage != nil {
		out.Tokens = res.Usage.Total
	}
	return out, nil
}

// subagentDone 收尾一行：成功报工具次数/耗时并预览结论，失败报原因。
func (a *app) subagentDone(role string, started time.Time, tools int, text string, err error) {
	if a.term == nil {
		return
	}
	took := time.Since(started).Round(100 * time.Millisecond)
	if err != nil {
		a.subagentLine("%s %s %s", a.term.paint(cRed, "↳ 子代理"),
			a.term.paint(cBold, role), a.term.paint(cRed, err.Error()))
		return
	}
	a.subagentLine("%s %s %s", a.term.paint(cDim, "↳ 子代理"),
		a.term.paint(cBold, role),
		a.term.paint(cDim, fmt.Sprintf("完成 · %d 次工具 · %s", tools, fmtDuration(took))))
	// 结论文本会作为工具结果交给主模型，这里只给一眼预览，
	// 否则用户要等主模型复述才知道子代理干了什么。
	if p := firstLine(strings.TrimSpace(text), 96); p != "" {
		a.subagentLine("    %s %s", a.term.paint(cDim, "⋯"), a.term.paint(cDim, p))
	}
}

// subagentCmdHint 返回一行启动命令提示。
//
// 常见情形是「自身 + --acp」那一串，全是噪声，直接不显示；
// 只有配置了第三方 ACP agent（SubagentConfig.Command）时才值得看一眼。
func subagentCmdHint(spec acp.SubagentSpec) string {
	if exe, err := os.Executable(); err == nil && exe == spec.Command {
		return ""
	}
	return truncRunes(strings.Join(append([]string{spec.Command}, spec.Args...), " "), 60)
}

// subagentPermission 把子代理的授权请求交给主进程的权限守卫裁决。
//
// 语义与内置工具一致：readonly 拒绝改动、auto 放行、ask 询问用户。
// 工具名加 [role] 前缀，既让用户看清来源，也让「总是允许」只对这一类请求生效。
//
// ACP 模式下本地 guard 没有终端可问（stdin 是 JSON-RPC），所以直接转给
// 客户端（session/request_permission）；只有非 ACP 模式才落回本地 guard。
func (a *app) subagentPermission(role string) func(context.Context, acp.RequestPermissionParams) (string, error) {
	return func(ctx context.Context, p acp.RequestPermissionParams) (string, error) {
		name := p.ToolCall.Name
		if name == "" {
			name = p.ToolCall.Title
		}
		if name == "" {
			name = "未知工具"
		}
		label := fmt.Sprintf("%s: %s", role, name)
		mutates := subagentKindMutates(p.ToolCall.Kind)

		// 先按主进程自己的权限档位裁决：auto 全放行、readonly 拒改动。
		// 只有 ask 才需要麻烦用户 —— 否则 permissions=auto 的会话里
		// 子代理每动一下都要弹窗，甚至不弹（客户端不支持）就一直等到超时。
		if a.guard != nil {
			switch a.guard.mode {
			case modeAuto:
				return pickOption(p.Options, "allow_once", "allow"), nil
			case modeReadonly:
				if mutates {
					return pickOption(p.Options, "reject_once", "reject"), nil
				}
			}
		}

		allow, handled, err := a.acpAuthorize(ctx, label, mutates)
		if handled {
			if err != nil {
				return "", err
			}
			if allow {
				if id := pickOption(p.Options, "allow_once", "allow"); id != "" {
					return id, nil
				}
				return "", nil
			}
			// 拒绝：优先选 reject_once，找不到就直接 cancelled。
			if id := pickOption(p.Options, "reject_once", "reject"); id != "" {
				return id, nil
			}
			return "", nil
		}

		if err := a.guard.authorize(ctx, label, mutates); err != nil {
			// 拒绝：优先选 reject_once，找不到就直接 cancelled。
			if id := pickOption(p.Options, "reject_once", "reject"); id != "" {
				return id, nil
			}
			return "", nil
		}
		// 放行：allow_once 语义最窄，避免子代理在后续轮次悄悄改动。
		if id := pickOption(p.Options, "allow_once", "allow"); id != "" {
			return id, nil
		}
		return "", nil
	}
}

// subagentKindMutates 依据 ACP toolKind 判断是否会改动状态。
// 未知 kind 一律按「会改动」处理 —— 权限判断宁可多问一次。
func subagentKindMutates(kind string) bool {
	switch strings.ToLower(kind) {
	case "read", "search", "think", "fetch":
		return false
	default:
		return true
	}
}

// pickOption 按 kind 的优先级挑选选项；都匹配不到时用前缀兜底。
func pickOption(opts []acp.PermissionOption, kinds ...string) string {
	for _, want := range kinds {
		for _, o := range opts {
			if strings.EqualFold(o.Kind, want) {
				return o.OptionID
			}
		}
	}
	return ""
}

// subagentLine 输出一行子代理活动。
//
// 为什么不能直接写 stderr：TUI 下屏幕归 bubbletea 独占，往 stderr 写会
// 把正在重绘的界面搅成乱码（而且这些行不进块视图，滚一下就没了）。
// 所以交互界面里走 term.printf → 行缓冲 → 工具块；-p 仍走 stderr，
// 因为 -p 的 stdout 是「结果」，不能掺日志。
func (a *app) subagentLine(format string, args ...any) {
	if a.term == nil {
		return
	}
	if a.ui == nil {
		a.term.logf(format+"\n", args...)
		return
	}
	a.setKind(kindTool)
	a.endPendingLine() // 别粘到流式半行上
	a.term.printf(format+"\n", args...)
}

// subagentDetail 输出一行「过程细节」（子代理的每一次工具调用）。
//
// 与 subagentLine 的区别是**默认不打**：子代理跑 40 步就是 40 行 ⚙，主视图会
// 被刷没（而且 setKind/endPendingLine 还会把主流式正文切成两块）。过程改由
// 活动栏（一行原地刷新）+ /subagents 明细承载；--verbose-subagents / config
// subagent.verbose / `/subagents verbose on` 才恢复逐条回显。
func (a *app) subagentDetail(format string, args ...any) {
	if !a.subagentVerbose() {
		return
	}
	a.subagentLine(format, args...)
}

// subagentUpdate 把子代理的活动记入活动栏 / 明细，只把「必须让人看见」的
// 失败单独打一行。
//
// 成功步骤默认不进主对话流（见 subagent_activity.go 顶部说明）。
func (a *app) subagentUpdate(run *subagentRun) func(acp.SubagentUpdate) {
	return func(u acp.SubagentUpdate) {
		switch u.Kind {
		case acp.SessionUpdateToolCall:
			if u.ToolCall == nil {
				return
			}
			title := firstNonBlank(u.ToolCall.Title, u.ToolCall.Name)
			if strings.TrimSpace(title) == "" {
				title = u.ToolCall.Kind
			}
			title = firstLine(title, 200)
			run.noteStep(u.ToolCall.Kind, title)
			if a.term != nil {
				a.subagentDetail("    %s %s", a.term.paint(cDim, "⚙"),
					a.term.paint(cDim, truncRunes(firstLine(title, 78), 78)))
			}
			a.refreshSubagentActivity(false)
		case acp.SessionUpdateToolCallUpdate:
			// 失败的工具调用单独报一行：那是用户/模型都可能要处理的（授权、改参数）。
			// 同一处重复失败只报一次，否则重试会把主视图刷满。
			if u.ToolCall == nil || !isFailedStatus(u.ToolCall.Status) {
				return
			}
			title := truncRunes(firstLine(firstNonBlank(u.ToolCall.Title, u.ToolCall.Name), 78), 78)
			if !run.noteFailure(title) {
				return
			}
			if a.term == nil {
				return
			}
			a.subagentLine("    %s %s", a.term.paint(cRed, "✗"),
				a.term.paint(cRed, title))
		}
	}
}

// isFailedStatus 判断 ACP 工具状态是否是失败终态。
func isFailedStatus(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "failed", "error", "rejected", "cancelled":
		return true
	}
	return false
}

// subagentStderr 把子代理的 stderr 转发出来，便于定位它为什么失败。
//
// 不再直接写 os.Stderr：TUI 下那会把界面搅乱。交汇一行由 subagentLine 决定去向
// （界面块 or stderr）。上限两个：单行长度 + 总行数 —— 子代理吐一个超大 JSON 或
// panic 堆栈时，不兜住就会把主对话刷没。
func (a *app) subagentStderr(role string) *prefixWriter {
	return &prefixWriter{
		prefix:   "[" + role + "] ",
		maxLines: subagentStderrMaxLines,
		emit: func(line string) {
			a.subagentLine("    %s %s", a.term.paint(cYellow, "!"),
				a.term.paint(cDim, truncRunes(line, 160)))
		},
		emitDropped: func(n int) {
			a.subagentLine("    %s", a.term.paint(cDim,
				fmt.Sprintf("…（子代理还有 %d 行输出未显示）", n)))
		},
	}
}

// subagentStderrMaxLines 是单个子代理最多回显的 stderr 行数。
const subagentStderrMaxLines = 24

func firstNonBlank(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// fmtDuration 把耗时写成 3s / 1m05s（与状态行计时同一个口径）。
func fmtDuration(d time.Duration) string {
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%.1fs", d.Seconds())
	case d < time.Hour:
		return fmt.Sprintf("%dm%02ds", int(d.Minutes()), int(d.Seconds())%60)
	default:
		return fmt.Sprintf("%dh%02dm", int(d.Hours()), int(d.Minutes())%60)
	}
}

// formatSubagentResult 把子代理结论组装成给主模型看的文本。
// 异常终止原因必须显式说明，否则主模型会误以为任务已完成。
func formatSubagentResult(role string, res *acp.SubagentResult) string {
	var b strings.Builder
	if strings.TrimSpace(res.Text) == "" {
		b.WriteString(fmt.Sprintf("（子代理 %s 没有返回任何文本）\n", role))
	} else {
		b.WriteString(strings.TrimSpace(res.Text))
		b.WriteString("\n")
	}

	var notes []string
	switch res.StopReason {
	case acp.StopEndTurn, "":
	case acp.StopMaxTokens:
		notes = append(notes, "输出被 max_tokens 截断，结论可能不完整")
	case acp.StopMaxTurnReqs:
		notes = append(notes, "达到最大轮数上限，任务可能未完成")
	case acp.StopRefusal:
		notes = append(notes, "子代理拒绝了该任务")
	case acp.StopCancelled:
		notes = append(notes, "被取消")
	default:
		notes = append(notes, "异常结束: "+res.StopReason)
	}
	if res.Cancelled {
		notes = append(notes, "已中断")
	}
	if res.ToolCalls > 0 {
		notes = append(notes, fmt.Sprintf("工具调用 %d 次", res.ToolCalls))
	}
	if res.Usage != nil && res.Usage.Total > 0 {
		notes = append(notes, fmt.Sprintf("tokens %d", res.Usage.Total))
	}
	if len(notes) > 0 {
		b.WriteString("\n— 子代理 ")
		b.WriteString(role)
		b.WriteString("：")
		b.WriteString(strings.Join(notes, "，"))
		b.WriteString(" —\n")
	}
	return b.String()
}

// prefixWriter 给每行加前缀后交给 emit（子代理的 stderr 归并到主视图）。
type prefixWriter struct {
	prefix string
	emit   func(string)
	// emitDropped 在超过 maxLines 时被调一次，说明还有多少行没显示。
	emitDropped func(int)
	maxLines    int

	mu      sync.Mutex
	line    []byte // 按字节累积，不转 rune
	written int
	dropped int
}

// prefixMaxLine 是单行缓冲上限。子代理可能输出一整行超大 JSON；不设上限会无界增长。
// 超过后强制断行输出，保证后续内容仍可见。
const prefixMaxLine = 4 << 10

func (p *prefixWriter) Write(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	for _, c := range b {
		if c == '\n' {
			p.flushLocked()
			continue
		}
		// 关键：按**字节**累积。管道读取会在任意字节处切断多字节字符，
		// 早先的实现把它转成 string 再按 rune 遍历，边界的半个 UTF-8 序列
		// 会变成 U+FFFD —— 子代理的中文输出会零星变成 “�”。
		p.line = append(p.line, c)
		if len(p.line) >= prefixMaxLine {
			p.flushLocked()
		}
	}
	return len(b), nil
}

// flushLocked 输出当前行（调用方需持 p.mu）。
func (p *prefixWriter) flushLocked() {
	if len(p.line) == 0 {
		return
	}
	if p.maxLines > 0 && p.written >= p.maxLines {
		p.dropped++
		p.line = p.line[:0]
		return
	}
	p.written++
	p.emit(p.prefix + string(p.line))
	p.line = p.line[:0]
}

// Flush 输出尚未换行的尾部（子代理退出时调用）。
func (p *prefixWriter) Flush() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.flushLocked()
	if p.dropped > 0 && p.emitDropped != nil {
		n := p.dropped
		p.dropped = 0
		p.emitDropped(n)
	}
}

// killSubagentsOnInterrupt 返回 Esc/Ctrl-C 时的清理函数：终止全部后台子代理。
//
// 为什么默认要杀：用户按中断的意思是「停下」，而子代理仍然在改文件是最坏的预期
// （界面显示已中断、磁盘上却继续变动）。只想停当前轮的人用
// --keep-subagents-on-interrupt。turn **正常结束**不触发这里 —— 后台委派如果
// 一收尾就被杀，那 delegate 就退化成同步调用了。
func (a *app) killSubagentsOnInterrupt(ui *tui.UI) func() {
	if a.cfg.Subagent != nil && a.cfg.Subagent.KeepOnInterrupt {
		return nil
	}
	return func() {
		m := tools.Subagents(a.rawReg)
		if m == nil {
			return
		}
		n := m.Running() + m.Queued()
		if n == 0 {
			return
		}
		m.KillAll()
		if a.term != nil {
			a.term.printf("%s\n", a.term.paint(cDim, fmt.Sprintf("已终止 %d 个后台子代理任务", n)))
		}
	}
}
