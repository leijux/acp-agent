package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	coreagent "github.com/leijux/acp-agent/internal/agent"
	"github.com/leijux/acp-agent/internal/skills"
	"github.com/leijux/acp-agent/internal/tools"
	"github.com/leijux/acp-agent/internal/web"
	"github.com/leijux/acp-agent/pkg/provider"
)

// Chat 是一个装配好的 agent。同一 *Chat 上的 Run 串行（Pi 语义）；
// 不同 Chat 之间可并发。
type Chat struct {
	agent *coreagent.Agent
	// reg 是被权限层包过的 Registry（Executor 与 agent 用的就是它）。
	reg *tools.Registry
	// base 是未包装的 Registry：MCP 之类需要动态增删工具的宿主往这里注册，
	// 包装视图会立刻看到（UseBase 是视图不是快照）。
	base    *tools.Registry
	bash    *tools.BashManager
	prov    coreagent.Provider
	model   coreagent.Model
	workDir string

	// off 卸载本包注册的事件 handler（Nil 表示没注册）。
	offs []func()

	closeOnce sync.Once
	closeErr  error
}

// New 装配一个 Chat。不碰网络：只有第一次 Run 才会请求模型。
func New(cfg Config) (*Chat, error) {
	if err := cfg.normalize(); err != nil {
		return nil, err
	}
	logf := cfg.Logf
	if logf == nil {
		logf = func(string, ...any) {}
	}

	prov, model, err := resolveProvider(&cfg)
	if err != nil {
		return nil, err
	}

	// ── 技能 ──
	skillRes := skills.Discover(skills.Options{
		Root:       cfg.WorkDir,
		ExtraPaths: cfg.Skills.ExtraPaths,
		Files:      cfg.Skills.Files,
		Disabled:   cfg.Skills.Disable,
		NoPiDirs:   cfg.Skills.NoPiDirs,
		NoBuiltin:  cfg.Skills.NoBuiltin,
	})
	for _, w := range skillRes.Warnings {
		logf("技能: %s\n", w)
	}

	// ── 工具集 ──
	webSearch, webFetch := webProviders(cfg.Web, logf)
	base, bashMgr, err := buildRegistry(&cfg, skillRes.Skills, webSearch, webFetch)
	if err != nil {
		return nil, err
	}
	for _, t := range cfg.Tools {
		if err := base.Register(t); err != nil {
			base.Close()
			return nil, err
		}
		// 带资源的工具（例如 history_search 持有索引库句柄）随 registry 一起回收：
		// 不关的话 Windows 上文件会被占住，进程退出也留不住句柄。
		if closer, ok := t.(interface{ Close() error }); ok {
			base.AddCleanup(func() { _ = closer.Close() })
		}
	}

	// ── 权限层 ──
	guarded := wrapForPermission(&cfg, base)

	// ── agent ──
	ctxOpts := coreagent.ContextOptions{
		BasePrompt:        cfg.BasePrompt,
		ContextFiles:      contextFiles(cfg, logf),
		Skills:            skillRes.Skills,
		WorkingDir:        cfg.WorkDir,
		ExtraInstructions: cfg.ExtraPrompt,
	}
	a, err := coreagent.New(coreagent.Options{
		Provider:            prov,
		Model:               model,
		Session:             cfg.Session,
		Registry:            guarded,
		Executor:            tools.NewExecutor(guarded, 8),
		Context:             ctxOpts,
		MaxTurns:            cfg.MaxTurns,
		ContextWindow:       cfg.ContextWindow,
		ThinkingLevel:       cfg.Thinking,
		Temperature:         cfg.Temperature,
		DisableAutoCompact:  cfg.Compact.Disable,
		DisableContextTools: cfg.Compact.Disable,
		AutoRecall:          cfg.AutoRecall,
		SummarizeModel:      cfg.Compact.Model,
	})
	if err != nil {
		base.Close()
		return nil, err
	}
	if cfg.Rewind {
		a.SetStreamRewind(true)
	}

	c := &Chat{
		agent: a, reg: guarded, base: base,
		prov: prov, model: model, workDir: cfg.WorkDir, bash: bashMgr,
	}
	if cfg.OnEvent != nil {
		c.offs = append(c.offs, a.On(cfg.OnEvent))
	}
	if h := cfg.Hub; !h.isEmpty() {
		c.offs = append(c.offs, a.On(hubHandler(h)))
	}
	return c, nil
}

// resolveProvider 决定这次用什么 Provider + Model。
func resolveProvider(cfg *Config) (coreagent.Provider, coreagent.Model, error) {
	if cfg.Provider != nil {
		m := cfg.Model
		if m.ID == "" {
			return nil, coreagent.Model{}, &configError{"给了 Provider 就必须给 Model（至少要 ID 和 ContextWindow）"}
		}
		if cfg.ContextWindow > 0 {
			m.ContextWindow = cfg.ContextWindow
		}
		return cfg.Provider, m, nil
	}
	cl, err := provider.New(provider.Options{
		Name:    cfg.Name,
		APIKey:  cfg.APIKey,
		BaseURL: cfg.BaseURL,
		Model:   cfg.ModelID,
	})
	if err != nil {
		return nil, coreagent.Model{}, err
	}
	m := cl.Model()
	if cfg.ContextWindow > 0 {
		m.ContextWindow = cfg.ContextWindow
	}
	return cl.Provider(), m, nil
}

// buildRegistry 组装内建工具集，同时返回 bash Manager（宿主等后台命令要用）。
//
// 权限相关的字段（Policy 的三个开关、AllowOutside）**总是**由 Permission 推出，
// 不让调用方随手推翻：那些开关就是权限档位的实现。要换语义就自己包
// WrapRegistry 或自己建 registry。
//
// ToolOptions 非 nil 时其余字段（Memory / Subagent / Search / Fetch / AwaitWakeUp /
// FilterOutput / FilterDirs / Disable / Agents）原样使用，pkg 只补齐零值字段
// （Policy.Root / MaxReadBytes / MaxParallel / Skills）。
func buildRegistry(cfg *Config, list []skills.Skill, search tools.SearchProvider, fetch tools.FetchProvider) (*tools.Registry, *tools.BashManager, error) {
	auto := cfg.Permission == PermAuto

	var opts tools.Options
	if o := cfg.ToolOptions; o != nil {
		opts = *o
	} else {
		opts.Search = search
		opts.Fetch = fetch
		opts.Disable = append(opts.Disable, cfg.DisableTools...)
	}

	// 权限对应的三个开关：无条件覆盖（见上）。
	if opts.Policy.Root == "" {
		opts.Policy.Root = cfg.WorkDir
	}
	if opts.Policy.MaxReadBytes <= 0 {
		opts.Policy.MaxReadBytes = 2 << 20
	}
	opts.Policy.AllowNetworkWrite = auto
	opts.Policy.AllowScriptWrite = auto
	opts.AllowOutside = auto
	if opts.MaxParallel <= 0 {
		opts.MaxParallel = 8
	}
	if len(opts.Skills) == 0 {
		opts.Skills = list
	}
	// delegate 需要宿主提供「怎么起子代理」的 runner。没给就摘掉：
	// 注册一个调用必失败的工具只会诱发无效重试。
	if opts.Subagent == nil {
		opts.Disable = append(opts.Disable, "delegate")
	}

	reg, bash := tools.DefaultRegistry(opts)
	return reg, bash, nil
}

// contextFiles 决定注入哪些上下文文件。
func contextFiles(cfg Config, logf func(string, ...any)) []coreagent.ContextFile {
	if cfg.NoContextFile {
		return nil
	}
	if len(cfg.ContextFiles) == 0 {
		return coreagent.DiscoverContextFiles(cfg.WorkDir)
	}
	out := make([]coreagent.ContextFile, 0, len(cfg.ContextFiles))
	for _, p := range cfg.ContextFiles {
		if !filepath.IsAbs(p) {
			p = filepath.Join(cfg.WorkDir, p)
		}
		data, err := os.ReadFile(p)
		if err != nil {
			logf("上下文文件 %s 读不了：%v\n", p, err)
			continue
		}
		out = append(out, coreagent.ContextFile{Path: p, Content: string(data)})
	}
	return out
}

// webProviders 把 WebConfig 装成两个回调；关掉时返回 nil（工具不注册）。
func webProviders(cfg *WebConfig, logf func(string, ...any)) (tools.SearchProvider, tools.FetchProvider) {
	if cfg == nil {
		return nil, nil
	}
	c, err := web.New(*cfg)
	if err != nil {
		logf("web 能力已关闭：%v\n", err)
		return nil, nil
	}
	return func(ctx context.Context, query string, max int) ([]tools.SearchHit, error) {
			hits, err := c.Search(ctx, query, max)
			if err != nil {
				return nil, err
			}
			out := make([]tools.SearchHit, 0, len(hits))
			for _, h := range hits {
				out = append(out, tools.SearchHit{Title: h.Title, URL: h.URL, Snippet: h.Snippet})
			}
			return out, nil
		}, func(ctx context.Context, url string) (string, error) {
			return c.Fetch(ctx, url)
		}
}

// ---------- 运行 ----------

// Ask 跑一轮并返回最后一条 assistant 的文本（问答式调用最省事）。
func (c *Chat) Ask(ctx context.Context, prompt string) (string, error) {
	res, err := c.Run(ctx, prompt)
	if err != nil {
		return "", err
	}
	if m := res.LastAssistant(); m != nil {
		return m.Text(), nil
	}
	return "", nil
}

// Run 跑一轮 agent loop（含工具执行与自动压缩）。
func (c *Chat) Run(ctx context.Context, prompt string) (*RunResult, error) {
	return c.agent.Run(ctx, prompt)
}

// RunMessages 用一条现成的消息（可带图片/自定义块）跑一轮。
func (c *Chat) RunMessages(ctx context.Context, input Message) (*RunResult, error) {
	return c.agent.RunMessages(ctx, input)
}

// On 注册原始事件 handler，返回卸载函数。
func (c *Chat) On(h EventHandler) func() { return c.agent.On(h) }

// Steer 在本次 run 内插话（下一轮 assistant 结束后进入上下文）。
func (c *Chat) Steer(text string) { c.agent.Steer(text) }

// FollowUp 在当前 run 结束后追加一轮。
func (c *Chat) FollowUp(text string) { c.agent.FollowUp(text) }

// Abort 中断当前 run。
func (c *Chat) Abort() { c.agent.Abort() }

// Running 报告是否有 run 正在进行。
func (c *Chat) Running() bool { return c.agent.Running() }

// ---------- 状态 ----------

// Messages 返回当前会话的模型可见消息。
func (c *Chat) Messages() []Message { return c.agent.Session().Messages() }

// Usage 返回跨轮累计用量（含缓存读写）。
func (c *Chat) Usage() Usage { return c.agent.TotalUsage() }

// Turns 返回已完成的轮数。
func (c *Chat) Turns() int { return c.agent.Turns() }

// Model 返回当前模型描述。
func (c *Chat) Model() Model { return c.agent.Model() }

// WorkDir 返回工具的工作根目录。
func (c *Chat) WorkDir() string { return c.workDir }

// Reset 开一个新会话（/new）：保留配置、工具与技能，清空历史。
func (c *Chat) Reset() error {
	return c.agent.SetSession(coreagent.NewSession())
}

// SetModel 热切模型（窗口变化会重建压缩引擎，见 internal/agent）。
func (c *Chat) SetModel(m Model) error { return c.agent.SetModel(m) }

// SetSkills 替换技能名单（/reload 用）。
func (c *Chat) SetSkills(list []Skill) { c.agent.SetSkills(list) }

// Close 回收后台资源（bash 子进程、后台子代理、MCP 连接由调用方自己管）。
// 幂等。
func (c *Chat) Close() error {
	c.closeOnce.Do(func() {
		for _, off := range c.offs {
			if off != nil {
				off()
			}
		}
		// 卸载事件要先做：Registry.Close 会杀后台进程，那些收尾也可能发事件。
		if c.base != nil {
			c.base.Close()
		}
	})
	return c.closeErr
}

// ---------- 逃生口 ----------

// Agent 返回底层 agent（别名类型，可直接用）。
func (c *Chat) Agent() *Agent { return c.agent }

// Session 返回底层会话树。
func (c *Chat) Session() *Session { return c.agent.Session() }

// Registry 返回被权限层包过的 Registry —— 与 Executor 持有的是同一个。
func (c *Chat) Registry() *ToolRegistry { return c.reg }

// BaseRegistry 返回未包装的 Registry：MCP 等动态工具注册到它上面，
// 包装视图会立刻看到（并且在 ask/readonly 档同样受门禁约束）。
func (c *Chat) BaseRegistry() *ToolRegistry { return c.base }

// BashManager 是 bash 工具的后台命令管理器（宿主「等后台任务」要用它）。
// 它的回收已经登记在 Registry.Close 上，Close 之后不要再持有。
func (c *Chat) BashManager() *tools.BashManager { return c.bash }

// Provider 返回这次使用的 Provider（已带重试）。
func (c *Chat) Provider() Provider { return c.prov }

// Compact 手动压缩一次（等价 /compact）。instructions 是可选侧重。
func (c *Chat) Compact(ctx context.Context, instructions string) (before, after int, err error) {
	res, err := c.agent.Compact(ctx, instructions, "manual")
	if err != nil {
		return 0, 0, err
	}
	return res.TokensBefore, res.TokensAfter, nil
}

// ErrNoHistory 表示会话里没有可压缩的历史。
var ErrNoHistory = errors.New("agent: 会话为空，没有可压缩的内容")

// String 便于日志。
func (c *Chat) String() string {
	return fmt.Sprintf("agent.Chat{model=%s/%s, workdir=%s, msgs=%d}",
		c.model.Provider, c.model.ID, c.workDir, len(c.Messages()))
}
