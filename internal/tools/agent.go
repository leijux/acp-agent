package tools

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/leijux/acp-agent/internal/memory"
	"github.com/leijux/acp-agent/internal/skills"
	"github.com/leijux/acp-agent/internal/snip"
)

// SubagentRunner 由宿实现：在一个干净的上下文里跑子任务，返回结果文本。
//
// 与主 Agent 共享的文件系统操作仍受 Policy 约束；实现方通常把 worker/oracle
// 等角色映射到不同模型与工具子集。
type SubagentRunner func(ctx context.Context, agent, task string) (string, error)

// SubagentTool 把子任务委派给独立 agent。
type SubagentTool struct {
	Runner SubagentRunner
	// Manager 是后台任务管理器（为 nil 时由 Runner 自动构造）。
	Manager *SubagentManager
	// Agents 是可用角色名（用于生成描述与参数校验）。
	Agents []string
	// MaxParallel 控制**同一批次**内提交的任务数上限（全局并发由 Manager 卡）。
	MaxParallel int
	// RepoRoot 是仓库根：worktree 隔离的锚点（通常是 Policy.Root）。
	// 不由模型传 —— 它写错一个字符就会把工作区建到别处去。
	RepoRoot string
}

// DefaultAgentRoles 是 delegate 可用的默认角色名。
//
// 单一来源：internal/agent 的 RolePrompt 按这些名字给子代理注入行为边界
// （`--role` → ContextOptions.ExtraInstructions），所以改名要两边一起看。
var DefaultAgentRoles = []string{"worker", "researcher", "reviewer", "oracle", "planner"}

// NewSubagentTool 创建委派工具。
func NewSubagentTool(r SubagentRunner, agents ...string) *SubagentTool {
	if len(agents) == 0 {
		agents = DefaultAgentRoles
	}
	return &SubagentTool{Runner: r, Manager: NewSubagentManager(r), Agents: agents, MaxParallel: 4}
}

func (*SubagentTool) Name() string { return "delegate" }
func (t *SubagentTool) Description() string {
	return "把自包含的子任务交给独立 agent 在后台执行，立即返回 jobId（不阻塞本轮，也不污染当前上下文）。" +
		"子代理看不到本会话历史，任务描述必须写全（路径、目标、约束）。" +
		"默认不等结果：继续干其它事，需要结论时用 subagent_output（wait=exit 可等到结束），" +
		"不要反复轮询；不再需要的任务用 subagent_kill 终止。" +
		"多个互不依赖的子任务用 tasks 数组一次提交；有先后依赖时用 dependsOn 指向前置任务的 id，" +
		"依赖完成才启动、前置失败则本任务自动跳过。" +
		"全局并发有上限，超出的会排队（不是失败）。" +
		"多个任务会改同一批文件时用 worktree=true 给每个任务一份独立 git 工作区（branch 可选，" +
		"不传则 detached）；结果里会回传工作区路径与改动文件，合并由你决定。" +
		"可用角色：" + strings.Join(t.Agents, ", ")
}
func (t *SubagentTool) Parameters() map[string]any {
	deps := map[string]any{
		"type":        "array",
		"description": "前置任务 id（全部成功才启动；任一失败/取消/跳过则本任务跳过）",
		"items":       map[string]any{"type": "string"},
	}
	return Schema(map[string]any{
		"agent":     PropEnum("string", "子代理角色", t.Agents...),
		"task":      Prop("string", "完整、自包含的任务描述"),
		"id":        Prop("string", "任务 id（可选，默认自动生成 sub-N；供 dependsOn 引用，跨调用唯一）"),
		"dependsOn": deps,
		"retries":   PropInt("失败后额外重试次数（默认 1；重试沿用同一个 id）", 0),
		"priority":  PropInt("越大越先启动（默认 0；并发槽满时用，重试总是插队首）", 0),
		"worktree":  Prop("boolean", "true = 给这个任务建独立 git 工作区（多任务会改文件时用）"),
		"branch":    Prop("string", "worktree 的新分支名（可选；不传就 detached，不占分支名）"),
		"base":      Prop("string", "worktree 的起点 commit/tag（可选，默认 HEAD）"),
		"tasks": map[string]any{
			"type":        "array",
			"description": "并行提交的多个任务（与 task 二选一）",
			"items": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"id":        Prop("string", "任务 id（可选；被 dependsOn 引用时必须给）"),
					"agent":     PropEnum("string", "角色", t.Agents...),
					"task":      Prop("string", "任务描述"),
					"dependsOn": deps,
					"retries":   PropInt("失败后额外重试次数（默认 1）", 0),
					"priority":  PropInt("越大越先启动（默认 0）", 0),
					"worktree":  Prop("boolean", "true = 给这个任务建独立 git 工作区"),
					"branch":    Prop("string", "worktree 的新分支名（可选，不传则 detached）"),
					"base":      Prop("string", "worktree 的起点（可选，默认 HEAD）"),
				},
				"required":             []string{"task"},
				"additionalProperties": false,
			},
		},
		"wait":      Prop("boolean", "true = 阻塞到全部结束并返回结论（默认 false = 后台跑）"),
		"timeoutMs": PropInt("wait=true 时的等待上限毫秒（默认 300000）", 0),
	})
}

// ConcurrencySafe=true：后台委派只是起任务，不等结果也不独占文件；
// 与同一批里的只读工具并行无副作用（旧实现会阻塞到结论，所以当时特意独占）。
func (*SubagentTool) ConcurrencySafe() bool { return true }
func (*SubagentTool) Mutates() bool         { return false }

// taskSpec 是从参数里解析出来的一个待提交任务。
type taskSpec struct {
	ID        string
	Role      string
	Task      string
	DependsOn []string
	Retries   int
	Priority  int
	Worktree  *WorktreeSpec
}

func (t *SubagentTool) Execute(ctx context.Context, a Args) (Result, error) {
	if t.Manager == nil {
		if t.Runner == nil {
			return ErrorResult("delegate 未配置 Runner（宿主需注入 tools.SubagentRunner）"), nil
		}
		t.Manager = NewSubagentManager(t.Runner)
	}

	parseOne := func(aa Args) (taskSpec, error) {
		task, err := aa.Required("task")
		if err != nil {
			return taskSpec{}, err
		}
		spec := taskSpec{
			ID:      strings.TrimSpace(aa.Str("id", "")),
			Role:    aa.Str("agent", "worker"),
			Task:    task,
			Retries:  int(aa.Int("retries", 1)),
			Priority: int(aa.Int("priority", 0)),
		}
		if raw, ok := aa["dependsOn"].([]any); ok {
			for _, v := range raw {
				s, _ := v.(string)
				if s = strings.TrimSpace(s); s != "" {
					spec.DependsOn = append(spec.DependsOn, s)
				}
			}
		}
		// worktree：默认不建（D8 —— 建不建由主 agent 显式决定）。
		if v, ok := aa["worktree"].(bool); ok && v {
			spec.Worktree = &WorktreeSpec{
				Enabled: true,
				Branch:  strings.TrimSpace(aa.Str("branch", "")),
				Base:    strings.TrimSpace(aa.Str("base", "")),
			}
		}
		return spec, nil
	}

	var specs []taskSpec
	if raw, ok := a["tasks"].([]any); ok && len(raw) > 0 {
		for i, item := range raw {
			m, ok := item.(map[string]any)
			if !ok {
				return ErrorResult("tasks[%d] 必须是对象", i), nil
			}
			spec, err := parseOne(Args(m))
			if err != nil {
				return ErrorResult("tasks[%d]: %v", i, err), nil
			}
			specs = append(specs, spec)
		}
	} else {
		spec, err := parseOne(a)
		if err != nil {
			return ErrorResult("需要 task 或 tasks: %v", err), nil
		}
		specs = append(specs, spec)
	}

	for _, s := range specs {
		if !t.validAgent(s.Role) {
			return ErrorResult("未知子代理角色 %q（可用：%s）", s.Role, strings.Join(t.Agents, ", ")), nil
		}
	}

	maxP := t.MaxParallel
	if maxP <= 0 {
		maxP = 4
	}
	if len(specs) > maxP {
		return ErrorResult("一次最多提交 %d 个任务（收到 %d）；有依赖的用 dependsOn，或分几轮提交（全局并发会自动排队）", maxP, len(specs)), nil
	}

	// 参数期就把「id 重复 / 依赖不存在 / 成环」挡掉：一个任务都不启动，
	// 否则会留下半张图（跑了 a，b 因为依赖写错永远不启动）。
	if err := validateTaskGraph(specs, t.Manager.Has); err != nil {
		return ErrorResult("%v", err), nil
	}

	started := make([]SubagentJob, len(specs))
	startErrs := make([]error, len(specs))
	for i, s := range specs {
		started[i], startErrs[i] = t.Manager.StartTask(SubagentTask{
			ID: s.ID, Role: s.Role, Task: s.Task, DependsOn: s.DependsOn, Retries: s.Retries,
			Priority: s.Priority, Worktree: s.Worktree, RepoRoot: t.RepoRoot,
		})
	}

	if !a.Bool("wait", false) {
		var b strings.Builder
		fmt.Fprintf(&b, "已转入后台（本轮不等结果，主代理可继续干活；全局并发上限 %d，超出的排队）。\n", t.Manager.MaxRunning())
		failed := 0
		for i, s := range started {
			if startErrs[i] != nil {
				failed++
				fmt.Fprintf(&b, "- [%s] %s 启动失败: %v\n", specs[i].Role, clip(specs[i].Task, 80), startErrs[i])
				continue
			}
			fmt.Fprintf(&b, "- %s [%s] %s  (%s)", s.ID, s.Role, clip(specs[i].Task, 120), statusText(s))
			if len(s.DependsOn) > 0 {
				fmt.Fprintf(&b, " 依赖 %s", strings.Join(s.DependsOn, ", "))
			}
			b.WriteString("\n")
		}
		b.WriteString("用 subagent_output 取结论（wait=exit 等到结束，比反复轮询省 token），")
		b.WriteString("不需要了用 subagent_kill 终止。\n")
		ids := make([]string, 0, len(started))
		for i, s := range started {
			if startErrs[i] == nil {
				ids = append(ids, s.ID)
			}
		}
		return Result{
			Content: []Block{{Kind: KindText, Text: b.String()}},
			Details: map[string]any{
				"jobs": len(specs), "ids": ids, "background": true, "failed": failed,
				"queued": t.Manager.Queued(), "running": t.Manager.Running(),
			},
			IsError: failed == len(specs),
		}, nil
	}

	// wait=true：按**提交顺序**输出（不按完成顺序），便于和模型消息对齐。
	timeoutMs := a.Int("timeoutMs", 0)
	if timeoutMs <= 0 {
		timeoutMs = 300000
	}
	if timeoutMs > maxWaitTimeoutMs {
		timeoutMs = maxWaitTimeoutMs
	}
	deadline := time.Now().Add(time.Duration(timeoutMs) * time.Millisecond)

	var b strings.Builder
	failed := 0
	pending := 0
	for i, s := range started {
		if i > 0 {
			b.WriteString("\n")
		}
		if startErrs[i] != nil {
			failed++
			fmt.Fprintf(&b, "=== [%d] %s (error) ===\ntask: %s\n失败: %v\n", i, specs[i].Role, clip(specs[i].Task, 200), startErrs[i])
			continue
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			remaining = time.Millisecond
		}
		got, finished, err := t.Manager.Wait(ctx, s.ID, WaitExit, remaining)
		if err != nil || !finished {
			pending++
			fmt.Fprintf(&b, "=== [%d] %s (%s) ===\njob: %s\ntask: %s\n"+
				"仍在后台（%s），用 subagent_output id=%s wait=exit 继续等。\n",
				i, specs[i].Role, statusText(got), s.ID, clip(specs[i].Task, 200), statusText(got), s.ID)
			continue
		}
		status := "ok"
		switch got.Status {
		case SubagentDone:
			// ok
		case SubagentCancelled:
			status = "cancelled"
			failed++
		case SubagentSkipped:
			status = "skipped"
			failed++
		default:
			status = "error"
			failed++
		}
		fmt.Fprintf(&b, "=== [%d] %s (%s) ===\ntask: %s\n", i, specs[i].Role, status, clip(specs[i].Task, 200))
		switch got.Status {
		case SubagentCancelled:
			b.WriteString("已终止\n")
		case SubagentSkipped:
			fmt.Fprintf(&b, "已跳过: %s\n", got.Err)
		default:
			if got.Err != "" {
				if got.Attempts > 1 {
					fmt.Fprintf(&b, "失败（重试 %d 次后）: %s\n", got.Attempts-1, got.Err)
				} else {
					fmt.Fprintf(&b, "失败: %s\n", got.Err)
				}
				continue
			}
			body, _ := Truncate(strings.TrimSpace(got.Result), 0, 24<<10)
			b.WriteString(strings.TrimRight(body, "\n"))
			b.WriteString("\n")
		}
	}
	return Result{
		Content: []Block{{Kind: KindText, Text: b.String()}},
		Details: map[string]any{"jobs": len(specs), "failed": failed, "pending": pending},
		IsError: failed == len(specs),
	}, nil
}

// validateTaskGraph 校验一批任务：id 不重复、依赖存在、无环。
//
// 依赖可以指向前几轮派出去的任务（known 查 Manager），所以只有**本批内部**
// 才可能成环 —— 环检测只在本批的 id 上跑 DFS。
func validateTaskGraph(tasks []taskSpec, known func(string) bool) error {
	idx := make(map[string]int, len(tasks))
	for i, t := range tasks {
		if t.ID == "" {
			continue // 自动 id 无法被引用，也就不可能参与成环
		}
		if _, dup := idx[t.ID]; dup {
			return fmt.Errorf("%w: %s", ErrSubagentDuplicate, t.ID)
		}
		idx[t.ID] = i
	}
	for _, t := range tasks {
		for _, dep := range t.DependsOn {
			if dep == t.ID {
				return fmt.Errorf("delegate: 任务 %s 不能依赖自己", t.ID)
			}
			if _, ok := idx[dep]; !ok && (known == nil || !known(dep)) {
				return fmt.Errorf("%w: %s（应指向本批 id 或已存在的 jobId）", ErrSubagentNoDep, dep)
			}
		}
	}
	const (
		unvisited = 0
		visiting  = 1
		done      = 2
	)
	state := make([]int, len(tasks))
	var visit func(i int) error
	visit = func(i int) error {
		switch state[i] {
		case visiting:
			return fmt.Errorf("delegate: 依赖成环（任务 %s）", tasks[i].ID)
		case done:
			return nil
		}
		state[i] = visiting
		for _, dep := range tasks[i].DependsOn {
			if j, ok := idx[dep]; ok {
				if err := visit(j); err != nil {
					return err
				}
			}
		}
		state[i] = done
		return nil
	}
	for i := range tasks {
		if err := visit(i); err != nil {
			return err
		}
	}
	return nil
}

func (t *SubagentTool) validAgent(name string) bool {
	for _, a := range t.Agents {
		if a == name {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// 默认工具集
// ---------------------------------------------------------------------------

// Options 控制默认工具集的内容。
type Options struct {
	Policy      Policy
	Search      SearchProvider
	Fetch       FetchProvider
	Subagent    SubagentRunner
	// SubagentEx 是带结构化出入参的 runner；非空时优先用它
	// （worktree 隔离、tokens/toolCalls 回传都靠它）。
	SubagentEx  SubagentRunnerEx
	Agents      []string
	MaxParallel int
	// MaxSubagents 是全局并发的子代理数量上限（<=0 用默认 4）。
	//
	// 它卡的是 Manager：超出的任务排队（status=queued）而不是报错。
	// 与 MaxParallel（单次 delegate 的 tasks 上限）是两层：前者防「连发多次」，
	// 后者防「一次塞太多」。
	MaxSubagents int
	// AllowOutside 让内置工具允许访问 Policy.Root 之外的路径（置位 Policy.AllowOutside）。
	//
	// 作用于 read/write/edit/ls/glob/grep/js 的路径解析，以及 bash 的 cwd。
	// 用途是 --permissions auto：那里连改动型工具都不用确认，守着 root 只会
	// 让模型绕道 bash（bash 的命令本身从来不受 Root 约束）。ask/readonly 保留边界。
	AllowOutside bool
	// Skills 是发现的技能清单。非空时注册 skill 工具；为空则不注册
	// （没东西可加载时，一段工具描述只是白占 prompt）。
	Skills []skills.Skill
	// Memory 非空时注册 memory 工具（跨会话持久记忆）。
	// 为 nil 表示记忆不可用（未启用或打开失败），此时不注册。
	Memory *memory.Store
	// AwaitWakeUp 表示宿主能「等一个后台任务完成后再自己开一轮」。
	//
	// 打开时 bash_output 的 wait=output/exit 不再阻塞：返回当前快照 +
	// Result.Await，宿主负责在后台等并注入 <task_notification>。
	// 当前只有 TUI 开（ACP / --mode json|rpc / 一次性 -p 都拿不到唤醒手段）。
	AwaitWakeUp bool
	// FilterOutput 打开 bash 输出的压缩（--filter-output / filterOutput）。
	//
	// 只对白名单命令生效（go test/build/vet、git status），而且必须同时满足
	// 「单个简单命令 + 退出码 0」，否则给原文：过滤器的成功摘要很好用，
	// 失败摘要会把要查的细节丢掉。见 internal/snip。
	FilterOutput bool
	// FilterDirs 是额外的过滤器目录（YAML），叠加在内置 132 条之上。
	FilterDirs []string
	// Disable 指定不注册的工具名。
	Disable []string
}

// DefaultRegistry 组装一套与 Pi 对齐的基础工具。
//
// 返回的 Registry 已注册：read/write/edit/ls/glob/grep/bash/bash_output/bash_kill/
// parallel/todo/web_search/web_fetch/delegate。
func DefaultRegistry(o Options) (*Registry, *BashManager) {
	if o.MaxParallel <= 0 {
		o.MaxParallel = 8
	}
	if o.Policy.Root == "" {
		o.Policy = DefaultPolicy()
	}
	if o.AllowOutside {
		o.Policy.AllowOutside = true
	}
	disable := make(map[string]bool, len(o.Disable))
	for _, d := range o.Disable {
		disable[d] = true
	}
	// "*" 表示「一个内建工具都不要」（Pi 的 --no-tools / --no-builtin-tools）。
	// MCP 工具不经过这里，由 connectMCP 单独注册 —— 所以 --no-builtin-tools
	// 自然只关内建、保留 MCP。
	disableAll := disable["*"]

	r := NewRegistry()
	bash := NewBashTool(o.Policy)
	// 输出压缩是可选能力：载入失败就不开（宁可丢功能，不能让 bash 起不来）。
	if o.FilterOutput {
		if f, err := snip.New(o.FilterDirs); err == nil {
			bash.Filter = f
		}
	}
	subagents := NewSubagentManagerEx(o.SubagentEx)
	if o.SubagentEx == nil {
		subagents = NewSubagentManager(o.Subagent)
	}
	subagents.SetMaxRunning(o.MaxSubagents)
	// 会话结束时回收后台资源：bash 进程 + 后台子代理。
	// 放在 Registry 上而不是让每个调用方自己拿 manager，是因为 ACP 一个进程
	// 服务多个会话，漏掉一个就会把子代理进程变成孤儿。
	r.AddCleanup(bash.Manager.KillAll)
	r.AddCleanup(subagents.KillAll)
	// delegate 需要知道仓库根（worktree 的锚点），所以单独构造。
	//
	// 必须与 subagent_output / subagent_kill **共用同一个 Manager**：
	// delegate 往里写任务，output/kill 从里读。各自 new 一个的话，模型永远
	// 看不到自己刚派出去的任务 —— 实测表现是 subagent_output 一律报
	// "找不到该子代理任务（id 可能已过期或被回收）"。
	delegate := NewSubagentTool(o.Subagent, o.Agents...)
	delegate.Manager = subagents
	delegate.RepoRoot = o.Policy.Root

	// parallel 依赖 Registry 已包含其它工具，最后注册。
	candidates := []Tool{
		NewReadTool(o.Policy),
		NewWriteTool(o.Policy),
		NewEditTool(o.Policy),
		NewLSTool(o.Policy),
		NewGlobTool(o.Policy),
		NewGrepTool(o.Policy),
		bash,
		NewBashOutputTool(bash.Manager, o.AwaitWakeUp),
		NewBashKillTool(bash.Manager),
		NewJSToolWithPolicy(o.Policy),
		NewTodoTool(),
		NewWebSearchTool(o.Search),
		NewWebFetchTool(o.Fetch),
		delegate,
	}
	// delegate 被禁用时（--disable-tools delegate / 子代理防递归）三个子代理
	// 工具一起关：只留 output/kill 会让模型看到一堆「找不到任务」的工具。
	if disableAll || disable["delegate"] {
		for i := range candidates {
			if candidates[i].Name() == "delegate" {
				candidates = append(candidates[:i], candidates[i+1:]...)
				break
			}
		}
	} else {
		candidates = append(candidates,
			NewSubagentOutputTool(subagents, o.AwaitWakeUp),
			NewSubagentKillTool(subagents),
		)
	}
	for _, t := range candidates {
		if disableAll || disable[t.Name()] {
			continue
		}
		if err := r.Register(t); err != nil {
			panic(err)
		}
	}
	// 没有任何技能时不注册 skill 工具：工具描述本身也占 prompt，
	// 一个只会回答「没有技能」的工具不值得。
	if len(o.Skills) > 0 && !disableAll && !disable["skill"] {
		r.MustRegister(NewSkillTool(o.Skills))
	}
	// 记忆库打开失败时调用方会传 nil，这时整个工具都不出现 ——
	// 一个每次调用都报错的 memory 工具只会让模型反复试。
	if o.Memory != nil && !disableAll && !disable["memory"] {
		r.MustRegister(NewMemoryTool(o.Memory))
	}
	if !disableAll && !disable["parallel"] {
		r.MustRegister(NewParallelTool(r, o.MaxParallel))
	}
	return r, bash.Manager
}

// SortedNames 便于稳定展示。
func SortedNames(r *Registry) []string {
	n := r.Names()
	sort.Strings(n)
	return n
}
