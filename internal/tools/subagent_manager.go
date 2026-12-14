package tools

// 后台子代理任务管理器：并发闸门 + 依赖编排（DAG）+ 失败重试。
//
// 设计对齐 BashManager：delegate 不阻塞主代理的 turn —— 它在后台起任务，
// 立刻返回 jobId；主代理继续干活，需要结果时再用 subagent_output 取
// （wait=exit 可以等到结束，比反复轮询省 token），用 subagent_kill 终止。
//
// 三个关键点：
//  1. **生命周期与 turn 解耦**。任务跑在独立 ctx 上（context.WithCancel(
//     context.Background())），所以「这一轮结束」不会连带杀掉子代理；
//     只有 Kill、KillAll（用户中断 / 会话关闭）或进程退出才回收。
//  2. **结果不丢**。任务结束后结论文本留在 job 里，主代理任意后续轮次都能
//     取到；结论文本只在渲染时截断，不进上下文就不会污染。
//  3. **全局并发闸门**（默认 4）。单次 delegate 最多提交 4 个任务，但模型可以
//     连发多次 —— 没有闸门时那就是 12 个 acp-agent 进程同时跑。超限的任务进
//     队列（status=queued），有空槽自动启动，不报错（报错只会让模型自己拆批重试）。
//
// 状态机：
//
//	queued ──槽位空────────▶ running ──▶ done | failed | cancelled
//	   │                         │
//	   └──依赖失败/被 kill──▶ skipped（不占槽）
//
// 依赖：dependsOn 里全部 done 才启动；任一 failed/cancelled/skipped → skipped。
// 失败重试沿用同一个对外 id（下游 dependsOn 不用改写），Attempts 记录次数。

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

// ErrSubagentNotFound 表示没有该 id 的后台子代理任务。
var ErrSubagentNotFound = errors.New("tools: 找不到该子代理任务（id 可能已过期或被回收）")

// 依赖相关的错误：都发生在 StartTask 的参数校验期（一个任务都不启动）。
var (
	ErrSubagentDuplicate = errors.New("tools: 子代理任务 id 重复")
	ErrSubagentNoDep     = errors.New("tools: 依赖的子代理任务不存在")
)

// ErrSubagentFatal 标记「重试也没用」的失败（子进程起不来：找不到 exe、权限不足、
// ACP 握手失败）。Runner 用 %w 包裹它，Manager 就不再重试。
//
// 为什么要区分：任务本身的失败（模型报错、改到一半撞墙）重试有意义；
// 但 exe 路径错了、权限被拒，重试只会白再花一次启动成本与一次权限询问。
var ErrSubagentFatal = errors.New("tools: 子代理无法启动（重试无意义）")

// SubagentStatus 是任务的生命周期状态。
type SubagentStatus string

const (
	// SubagentQueued 在等并发槽或等依赖完成。
	SubagentQueued SubagentStatus = "queued"
	// SubagentRunning 正在跑。
	SubagentRunning SubagentStatus = "running"
	// SubagentDone 正常结束（有结论）。
	SubagentDone SubagentStatus = "done"
	// SubagentFailed 失败（含重试后仍失败）。
	SubagentFailed SubagentStatus = "failed"
	// SubagentCancelled 被 kill 或宿主中断。
	SubagentCancelled SubagentStatus = "cancelled"
	// SubagentSkipped 依赖失败，根本没跑。
	SubagentSkipped SubagentStatus = "skipped"
)

// Terminal 报告该状态是否终态（不会再有变化）。
func (s SubagentStatus) Terminal() bool {
	switch s {
	case SubagentDone, SubagentFailed, SubagentCancelled, SubagentSkipped:
		return true
	}
	return false
}

// SubagentRunSpec 是一次任务的实际执行参数（含隔离工作区）。
//
// 单独定义而不是给 SubagentRunner 加参数：SubagentRunner 是对外 API
// （pkg/agent.Config 也用它），改签名会破坏使用者；Manager 优先用 RunnerEx，
// 没有就退回旧签名（此时 worktree 不可用，StartTask 会直接拒绝）。
type SubagentRunSpec struct {
	Role string
	Task string
	// Worktree 非空表示子代理应在这个目录里工作（git worktree 隔离）。
	Worktree string
	Branch   string
}

// SubagentOutcome 是子代理执行的结构化结果。
type SubagentOutcome struct {
	Text       string
	Tokens     int
	ToolCalls  int
	Turns      int
	StopReason string
}

// SubagentRunnerEx 是带结构化出入参的 runner；Manager 优先用它。
type SubagentRunnerEx func(ctx context.Context, spec SubagentRunSpec) (SubagentOutcome, error)

// SubagentTask 是一次委派任务的描述。
type SubagentTask struct {
	// ID 可选：空则自动生成 sub-<seq>。**全局唯一**（跨多次 delegate），
	// 因为 dependsOn 可能引用上一轮派出去的任务。
	ID   string
	Role string
	Task string
	// DependsOn 是前置任务 id：全部 done 才启动；任一失败/取消/跳过则本任务 skipped。
	DependsOn []string
	// Retries 是失败后的**额外**重试次数（0 = 不重试；delegate 传 1）。
	// 重试沿用同一个对外 id，Attempts 记录实际尝试次数。
	// `ErrSubagentFatal` 的失败不重试（启动失败重试只会白花成本）。
	Retries int
	// Priority 越大越先启动（默认 0；重试始终排到队首）。
	//
	// 用于主 agent 标明「这个先做」：比如它已经知道下游在等某个任务。
	Priority int
	// Worktree 非空时给这个任务建独立 git 工作区（写冲突隔离）。
	// 需要宿主的 runner 支持 SubagentRunnerEx（否则 StartTask 直接报错）。
	Worktree *WorktreeSpec
	// RepoRoot 是仓库根（worktree 的锚点）；空则退化成「不能用 worktree」。
	RepoRoot string
}

// SubagentJob 是一个后台子代理任务的快照。
type SubagentJob struct {
	ID   string `json:"id"`
	Role string `json:"role"`
	Task string `json:"task"`
	// Status 是生命周期状态（queued/running/done/failed/cancelled/skipped）。
	Status SubagentStatus `json:"status"`
	// DependsOn 是前置任务（展示用，也让模型知道自己在等谁）。
	DependsOn []string `json:"depends_on,omitempty"`
	// Attempts 已尝试次数（>1 说明重试过）。
	Attempts int `json:"attempts,omitempty"`
	// Priority 越大越先启动（展示用）。
	Priority int `json:"priority,omitempty"`
	// Tokens/ToolCalls/Turns 是这次执行的用量（RunnerEx 回传；旧 runner 为 0）。
	Tokens    int `json:"tokens,omitempty"`
	ToolCalls int `json:"tool_calls,omitempty"`
	Turns     int `json:"turns,omitempty"`
	// StopReason 是子代理的结束原因（end_turn / max_tokens / …）。
	StopReason string `json:"stop_reason,omitempty"`
	// Worktree/Branch 是隔离工作区（没启用时为空）。
	Worktree string `json:"worktree,omitempty"`
	Branch   string `json:"branch,omitempty"`
	// Files 是工作区里的改动文件（git status 采集，不问模型；最多 50 个）。
	Files []string `json:"files,omitempty"`
	// Running 为 true 表示正在跑（等价 Status==SubagentRunning，保留给旧调用方）。
	Running bool `json:"running"`
	// Err 是失败原因（空串表示成功）；skipped 时写「依赖 X 失败」。
	Err string `json:"err,omitempty"`
	// Cancelled 表示是被 kill 主动终止的。
	Cancelled bool `json:"cancelled,omitempty"`
	// Result 是子代理的结论文本（成功时有意义）。
	Result string `json:"result,omitempty"`
	// Started 是**真正开始运行**的时刻（排队期间为零值）。
	Started time.Time `json:"started"`
	// Finished 是进入终态的时刻。
	Finished time.Time `json:"finished,omitempty"`
}

// Elapsed 返回已耗时（运行中按当前时间算；排队中返回 0）。
func (j SubagentJob) Elapsed() time.Duration {
	if j.Started.IsZero() {
		return 0
	}
	if j.Finished.IsZero() {
		return time.Since(j.Started)
	}
	return j.Finished.Sub(j.Started)
}

// subagentJob 是内部状态：快照 + 唤醒信号 + 取消 + 重试额度。
type subagentJob struct {
	SubagentJob
	done     chan struct{}
	cancel   context.CancelFunc
	retries  int
	wtSpec   WorktreeSpec
	repoRoot string
}

// SubagentManager 管理后台子代理任务。并发安全。
type SubagentManager struct {
	runner   SubagentRunner
	runnerEx SubagentRunnerEx
	// wtMu 串行化 worktree 的增删（.git/worktrees 有锁，并发会撞）。
	wtMu sync.Mutex
	// OnFinish 在每个任务进入终态时调用一次（锁外调用，回调里可以安全读 Manager）。
	// 宿主用它做审计日志（`-r` 的子任务区靠它）。只能在开始派任务前设置。
	OnFinish func(SubagentJob)

	mu         sync.Mutex
	seq        int
	jobs       map[string]*subagentJob
	queue      []*subagentJob // 等待启动（FIFO：先提交先跑）
	maxKeep    int
	maxRunning int
	running    int
}

// maxSubagentResult 是单个任务保留的结论文本上限。
//
// 4MB 和 bash 的后台缓冲一个量级：子代理偶尔会把整份文件贴回来，
// 不设上限就是无界内存；渲染给模型时还会再截到 24KB。
const maxSubagentResult = 4 << 20

// defaultMaxRunning 是全局并发上限（与单次 delegate 的 tasks 上限一致）。
//
// 为什么是 4：每个子代理是一个独立进程（还有自己的 shell 子进程），
// token 成本也是 N 倍。4 是「能明显并行」与「不把机器和账单打爆」的折中。
const defaultMaxRunning = 4

// NewSubagentManager 创建管理器。runner 为 nil 时 Start 会直接报错。
func NewSubagentManager(r SubagentRunner) *SubagentManager {
	return &SubagentManager{
		runner:     r,
		jobs:       make(map[string]*subagentJob),
		maxKeep:    32,
		maxRunning: defaultMaxRunning,
	}
}

// NewSubagentManagerEx 用结构化 runner 创建管理器（支持 worktree 与用量回传）。
func NewSubagentManagerEx(r SubagentRunnerEx) *SubagentManager {
	m := NewSubagentManager(nil)
	m.runnerEx = r
	return m
}

// SetMaxRunning 设置全局并发上限（<=0 恢复默认 4）。已排队任务会立刻补位。
func (m *SubagentManager) SetMaxRunning(n int) {
	if m == nil {
		return
	}
	if n <= 0 {
		n = defaultMaxRunning
	}
	m.mu.Lock()
	m.maxRunning = n
	m.pumpLocked()
	m.mu.Unlock()
}

// MaxRunning 返回当前并发上限。
func (m *SubagentManager) MaxRunning() int {
	if m == nil {
		return 0
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.maxRunning
}

// Running 返回正在跑的任务数。
func (m *SubagentManager) Running() int {
	if m == nil {
		return 0
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.running
}

// Queued 返回排队中的任务数。
func (m *SubagentManager) Queued() int {
	if m == nil {
		return 0
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.queue)
}

// Has 报告某个 id 是否已存在（delegate 校验靠它支持跨批次的 dependsOn）。
func (m *SubagentManager) Has(id string) bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.jobs[id]
	return ok
}

// Start 起一个后台子代理任务（不带依赖、不重试）。
//
// 保留给旧调用方；delegate 走 StartTask。
func (m *SubagentManager) Start(role, task string) (SubagentJob, error) {
	return m.StartTask(SubagentTask{Role: role, Task: task})
}

// StartTask 提交一个任务：校验 → 入队 → 有槽位就立刻启动。
//
// 返回的是**当时**的快照：可能已经是 running，也可能还在 queued。
func (m *SubagentManager) StartTask(t SubagentTask) (SubagentJob, error) {
	if m == nil || (m.runner == nil && m.runnerEx == nil) {
		return SubagentJob{}, errors.New("子代理未配置 Runner（宿主需注入 tools.SubagentRunner）")
	}
	if t.Worktree != nil && t.Worktree.Enabled {
		if m.runnerEx == nil {
			return SubagentJob{}, fmt.Errorf("%w: worktree 需要宿主提供 SubagentRunnerEx", ErrSubagentFatal)
		}
		if strings.TrimSpace(t.RepoRoot) == "" && strings.TrimSpace(t.Worktree.Dir) == "" {
			return SubagentJob{}, fmt.Errorf("%w: worktree 需要 RepoRoot 或显式 Dir", ErrSubagentFatal)
		}
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	id := strings.TrimSpace(t.ID)
	if id == "" {
		m.seq++
		id = fmt.Sprintf("sub-%d", m.seq)
	}
	if _, dup := m.jobs[id]; dup {
		return SubagentJob{}, fmt.Errorf("%w: %s", ErrSubagentDuplicate, id)
	}
	for _, dep := range t.DependsOn {
		if dep == id {
			return SubagentJob{}, fmt.Errorf("%w: 不能依赖自己（%s）", ErrSubagentNoDep, id)
		}
		if _, ok := m.jobs[dep]; !ok {
			return SubagentJob{}, fmt.Errorf("%w: %s", ErrSubagentNoDep, dep)
		}
	}

	retries := t.Retries
	if retries < 0 {
		retries = 0
	}
	var wt WorktreeSpec
	if t.Worktree != nil {
		wt = *t.Worktree
	}
	j := &subagentJob{
		SubagentJob: SubagentJob{
			ID:        id,
			Role:      t.Role,
			Task:      t.Task,
			Status:    SubagentQueued,
			DependsOn: append([]string(nil), t.DependsOn...),
			Priority:  t.Priority,
		},
		done:     make(chan struct{}),
		retries:  retries,
		wtSpec:   wt,
		repoRoot: t.RepoRoot,
	}
	m.jobs[id] = j
	m.enqueueLocked(j)
	m.pruneLocked()
	m.pumpLocked()
	return j.SubagentJob, nil
}

// enqueueLocked 把任务放进等待队列：按 Priority 降序，同级 FIFO。
func (m *SubagentManager) enqueueLocked(j *subagentJob) {
	pos := len(m.queue)
	for i, q := range m.queue {
		if j.Priority > q.Priority {
			pos = i
			break
		}
	}
	m.queue = append(m.queue, nil)
	copy(m.queue[pos+1:], m.queue[pos:])
	m.queue[pos] = j
}

// requeueFrontLocked 把任务插到队首（重试用）：它已经在关键路径上了，
// 不该排在新任务后面。
func (m *SubagentManager) requeueFrontLocked(j *subagentJob) {
	m.queue = append([]*subagentJob{j}, m.queue...)
}

// pumpLocked 把队列往前推：跳过依赖失败的、启动依赖就绪且有空槽的。
//
// 循环到没有进展为止：一次 skip 会让它的下游也变成可判定，必须再扫一遍。
// 调用方必须持锁。
func (m *SubagentManager) pumpLocked() {
	for {
		progress := false
		for i := 0; i < len(m.queue); {
			j := m.queue[i]
			ready, skipReason := m.depsReadyLocked(j)
			if skipReason != "" {
				m.queue = append(m.queue[:i], m.queue[i+1:]...)
				m.finishLocked(j, SubagentSkipped, skipReason, "")
				progress = true
				continue
			}
			if ready && m.running < m.maxRunning {
				m.queue = append(m.queue[:i], m.queue[i+1:]...)
				m.launchLocked(j)
				progress = true
				continue
			}
			i++
		}
		if !progress {
			return
		}
	}
}

// depsReadyLocked 判断任务的依赖是否都完成。
//
// 第二个返回值非空表示「永远等不到了」（依赖失败/取消/跳过/被回收），
// 调用方据此把任务标成 skipped —— 而不是让它永远挂在队列里。
func (m *SubagentManager) depsReadyLocked(j *subagentJob) (bool, string) {
	for _, dep := range j.DependsOn {
		d, ok := m.jobs[dep]
		if !ok {
			return false, fmt.Sprintf("依赖任务 %s 已被回收", dep)
		}
		switch d.Status {
		case SubagentDone:
			// 只有成功才算满足
		case SubagentFailed, SubagentCancelled, SubagentSkipped:
			reason := d.Err
			if reason == "" {
				reason = string(d.Status)
			}
			return false, fmt.Sprintf("依赖 %s %s（%s）", dep, d.Status, reason)
		default:
			return false, "" // 还在排队/运行
		}
	}
	return true, ""
}

// launchLocked 真正启动任务：拿槽位、建 ctx、起 goroutine。调用方须持锁。
func (m *SubagentManager) launchLocked(j *subagentJob) {
	// 关键：不要用调用方的 ctx —— 那是「这一轮」的 ctx，turn 结束就取消，
	// 子代理会被连坐杀掉。后台任务的回收只能靠 Kill / KillAll。
	ctx, cancel := context.WithCancel(context.Background())
	j.cancel = cancel
	j.Status = SubagentRunning
	j.Running = true
	j.Started = time.Now()
	j.Attempts++
	m.running++
	go m.runJob(ctx, j)
}

// runJob 跑一次尝试，按结果重试或收尾。
func (m *SubagentManager) runJob(ctx context.Context, j *subagentJob) {
	outcome, err := m.execute(ctx, j)

	m.mu.Lock()
	m.running--

	// 用量回传：即使这次要重试也先记下（重试会覆盖，但至少能看到最后一次的）。
	j.Tokens = outcome.Tokens
	j.ToolCalls = outcome.ToolCalls
	j.Turns = outcome.Turns
	j.StopReason = outcome.StopReason

	cancelled := ctx.Err() != nil
	if err != nil && !cancelled && !errors.Is(err, ErrSubagentFatal) && j.Attempts <= j.retries {
		// 重试：沿用同一个 job / 同一个对外 id（下游的 dependsOn 不必改写）。
		// 放回队首，让重试优先于新任务（它已经在关键路径上了）。
		if j.cancel != nil {
			j.cancel()
		}
		j.Status = SubagentQueued
		j.Running = false
		j.Started = time.Time{}
		j.Err = ""
		m.requeueFrontLocked(j)
		m.pumpLocked()
		m.mu.Unlock()
		return
	}

	switch {
	case cancelled:
		m.finishLocked(j, SubagentCancelled, "", outcome.Text)
	case err != nil:
		m.finishLocked(j, SubagentFailed, err.Error(), outcome.Text)
	default:
		m.finishLocked(j, SubagentDone, "", outcome.Text)
	}
	snap := j.SubagentJob
	onFinish := m.OnFinish
	m.mu.Unlock()

	// 锁外回调：外面通常要读 Manager/写文件，持锁调会死锁。
	if onFinish != nil {
		onFinish(snap)
	}
}

// execute 跑一次尝试：先备工作区，再调 runner，最后采集改动。
//
// worktree 的创建/采集都在锁外做（git 子进程阻塞，持锁会卡住整个调度器）。
func (m *SubagentManager) execute(ctx context.Context, j *subagentJob) (SubagentOutcome, error) {
	if !j.wtSpec.Enabled {
		return m.invoke(ctx, j, "", "")
	}

	dir, err := m.prepareWorktree(ctx, j.ID, j.repoRoot, j.wtSpec)
	if err != nil {
		return SubagentOutcome{}, err
	}
	m.mu.Lock()
	j.Worktree = dir
	j.Branch = j.wtSpec.Branch
	m.mu.Unlock()

	out, runErr := m.invoke(ctx, j, dir, j.wtSpec.Branch)

	// 改动清单即使失败也采集：排查时最想知道「它到底动了什么」。
	files := collectWorktreeFiles(ctx, dir)
	m.mu.Lock()
	j.Files = files
	m.mu.Unlock()
	return out, runErr
}

// invoke 调宿主注入的 runner（优先 RunnerEx，没有则退回旧签名）。
func (m *SubagentManager) invoke(ctx context.Context, j *subagentJob, worktree, branch string) (SubagentOutcome, error) {
	if m.runnerEx != nil {
		return m.runnerEx(ctx, SubagentRunSpec{
			Role: j.Role, Task: j.Task, Worktree: worktree, Branch: branch,
		})
	}
	if m.runner == nil {
		return SubagentOutcome{}, errors.New("子代理未配置 Runner（宿主需注入 tools.SubagentRunner）")
	}
	text, err := m.runner(ctx, j.Role, j.Task)
	return SubagentOutcome{Text: text}, err
}

// finishLocked 把任务置为终态并唤醒等待者；然后推进队列（下游可能就绪）。调用方须持锁。
func (m *SubagentManager) finishLocked(j *subagentJob, st SubagentStatus, errText, text string) {
	if j.Status.Terminal() {
		return
	}
	j.Status = st
	j.Running = false
	j.Cancelled = st == SubagentCancelled
	j.Err = errText
	if len(text) > maxSubagentResult {
		text = text[:maxSubagentResult] + "\n…（子代理结论过长，已截断）"
	}
	j.Result = text
	j.Finished = time.Now()
	if j.cancel != nil {
		j.cancel()
	}
	close(j.done)
	m.pumpLocked()
}

// Get 返回快照。
func (m *SubagentManager) Get(id string) (SubagentJob, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	j, ok := m.jobs[id]
	if !ok {
		return SubagentJob{}, false
	}
	return j.SubagentJob, true
}

// List 返回全部任务（按 id 升序，便于稳定展示）。
//
// 排序用「数字后缀优先」：sub-2 要排在 sub-10 前面，否则输出顺序看着像乱序。
func (m *SubagentManager) List() []SubagentJob {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]SubagentJob, 0, len(m.jobs))
	for _, j := range m.jobs {
		out = append(out, j.SubagentJob)
	}
	sort.Slice(out, func(a, b int) bool { return lessJobID(out[a].ID, out[b].ID) })
	return out
}

// lessJobID 按 sub-<n> 的数字比较；不同前缀退回字典序。
func lessJobID(a, b string) bool {
	na, oka := jobIDNum(a)
	nb, okb := jobIDNum(b)
	if oka && okb && na != nb {
		return na < nb
	}
	return a < b
}

func jobIDNum(id string) (int, bool) {
	var n int
	if _, err := fmt.Sscanf(id, "sub-%d", &n); err != nil {
		return 0, false
	}
	return n, true
}

// Wait 读取任务状态，until != WaitNone 时最多阻塞 timeout。
//
// 排队（queued）也算「没结束」：wait=exit 会一直等到出终态，
// 否则调用方拿到 queued 就以为跑完了。
func (m *SubagentManager) Wait(ctx context.Context, id string, until WaitUntil, timeout time.Duration) (SubagentJob, bool, error) {
	m.mu.Lock()
	j, ok := m.jobs[id]
	if !ok {
		m.mu.Unlock()
		return SubagentJob{}, false, fmt.Errorf("%w: %s", ErrSubagentNotFound, id)
	}
	snap := j.SubagentJob
	m.mu.Unlock()

	if until == WaitNone || snap.Status.Terminal() {
		return snap, snap.Status.Terminal(), nil
	}
	if timeout <= 0 {
		timeout = defaultSubagentWait
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case <-j.done:
		got, _ := m.Get(id)
		return got, true, nil
	case <-timer.C:
		got, _ := m.Get(id)
		return got, false, nil
	case <-ctx.Done():
		got, _ := m.Get(id)
		return got, false, ctx.Err()
	}
}

// defaultSubagentWait 是 wait=exit 的默认等待上限。
const defaultSubagentWait = 120 * time.Second

// Kill 终止一个任务：排队中的直接出队置 cancelled，运行中的取消 ctx。
//
// 它的下游会在 pump 时被标成 skipped（取消向上下游传播）。
func (m *SubagentManager) Kill(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	j, ok := m.jobs[id]
	if !ok {
		return fmt.Errorf("%w: %s", ErrSubagentNotFound, id)
	}
	switch j.Status {
	case SubagentQueued:
		for i, q := range m.queue {
			if q == j {
				m.queue = append(m.queue[:i], m.queue[i+1:]...)
				break
			}
		}
		m.finishLocked(j, SubagentCancelled, "", "")
	case SubagentRunning:
		j.Cancelled = true
		if j.cancel != nil {
			j.cancel() // 状态的最终写入在 runJob 里
		}
	}
	return nil
}

// KillAll 终止所有任务（用户中断 / 会话关闭时调用）。
func (m *SubagentManager) KillAll() {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	queued := m.queue
	m.queue = nil
	for _, j := range queued {
		m.finishLocked(j, SubagentCancelled, "", "")
	}
	for _, j := range m.jobs {
		if j.Status == SubagentRunning {
			j.Cancelled = true
			if j.cancel != nil {
				j.cancel()
			}
		}
	}
}

// pruneLocked 回收最旧的已完成任务，避免长会话越攒越多。
//
// 两类永不回收：未到终态的；仍被排队任务依赖的（回收了会让下游变 skipped，
// 那是凭空的失败）。
func (m *SubagentManager) pruneLocked() {
	if len(m.jobs) <= m.maxKeep {
		return
	}
	pinned := make(map[string]bool, len(m.queue))
	for _, q := range m.queue {
		for _, dep := range q.DependsOn {
			pinned[dep] = true
		}
	}
	finished := make([]*subagentJob, 0, len(m.jobs))
	for _, j := range m.jobs {
		if j.Status.Terminal() && !pinned[j.ID] {
			finished = append(finished, j)
		}
	}
	sort.Slice(finished, func(a, b int) bool { return finished[a].Finished.Before(finished[b].Finished) })
	for _, j := range finished {
		if len(m.jobs) <= m.maxKeep {
			return
		}
		delete(m.jobs, j.ID)
	}
}

// renderSubagentJob 把任务快照渲染成给模型看的文本。
func renderSubagentJob(j SubagentJob, maxChars int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s [%s] %s · %s\n", j.ID, j.Role, statusText(j), fmtDuration(j.Elapsed()))
	switch {
	case j.Status == SubagentQueued:
		if len(j.DependsOn) > 0 {
			fmt.Fprintf(&b, "（排队中：等依赖 %s 完成）\n", strings.Join(j.DependsOn, ", "))
		} else {
			b.WriteString("（排队中：等并发槽位，有空位会自动开始）\n")
		}
	case j.Status == SubagentRunning:
		b.WriteString("（仍在运行，用 subagent_output wait=exit 等待，或 subagent_kill 终止）\n")
	case j.Status == SubagentCancelled:
		b.WriteString("（已被终止）\n")
	case j.Status == SubagentSkipped:
		fmt.Fprintf(&b, "（已跳过：%s）\n", j.Err)
	case j.Err != "":
		if j.Attempts > 1 {
			fmt.Fprintf(&b, "失败（重试 %d 次后）: %s\n", j.Attempts-1, j.Err)
		} else {
			fmt.Fprintf(&b, "失败: %s\n", j.Err)
		}
	default:
		body := strings.TrimSpace(j.Result)
		if body == "" {
			body = "（子代理没有返回任何文本）"
		}
		body, _ = Truncate(body, 0, maxChars)
		b.WriteString(body)
		b.WriteString("\n")
	}
	return b.String()
}

// statusText 是状态短标签（与 bash_output 的风格一致）。
func statusText(j SubagentJob) string {
	if j.Status != "" {
		return string(j.Status)
	}
	// 兼容手工构造的零值快照（测试里常见）。
	switch {
	case j.Running:
		return "running"
	case j.Cancelled:
		return "killed"
	case j.Err != "":
		return "failed"
	default:
		return "done"
	}
}

// fmtDuration 把耗时写成 3s / 1m05s。
func fmtDuration(d time.Duration) string {
	d = d.Round(100 * time.Millisecond)
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%.1fs", d.Seconds())
	case d < time.Hour:
		return fmt.Sprintf("%dm%02ds", int(d.Minutes()), int(d.Seconds())%60)
	default:
		return fmt.Sprintf("%dh%02dm", int(d.Hours()), int(d.Minutes())%60)
	}
}
