package main

// ACP 会话级资源：每个 session/new 都带着自己的 cwd 进来，工作目录必须跟着
// 会话走，而不是进程启动目录。
//
// 背景：acp-chat 这类客户端一个 agent 进程服务多个项目，切项目只发新的
// session/new（带新的 cwd），不会重启进程。如果工具集仍然用进程级 registry，
// read/write/glob/grep 的相对路径、bash 的默认 cwd、系统 prompt 里的
// 「当前工作目录」就会永远停在进程启动目录 —— 模型看到的工作区是错的。
//
// 这里为每个会话按 cwd 重建：工具集（Policy.Root）、上下文文件、持久化目录、
// 子代理工作目录。Provider / MCP 连接仍是进程级共享。

import (
	"context"
	"path/filepath"
	"strings"

	"github.com/leijux/acp-agent/internal/acp"
	"github.com/leijux/acp-agent/internal/agent"
	"github.com/leijux/acp-agent/internal/history"
	"github.com/leijux/acp-agent/internal/skills"
	"github.com/leijux/acp-agent/internal/tools"
)

// newACPSession 为 ACP 会话按其工作目录构造独立的工具集与上下文。
func (a *app) newACPSession(cwd string) (acp.SessionConfig, error) {
	root := normalizeSessionRoot(cwd, a.cfg.Root)

	allowOutside := a.guard != nil && a.guard.mode == modeAuto
	// 技能按会话 cwd 重新发现：一个进程服务多个项目时，技能集也得跟着走。
	skillSet := skills.Discover(skills.Options{
		Root:       root,
		ExtraPaths: a.cfg.Skills,
		Files:      a.cfg.SkillFiles,
		Disabled:   a.cfg.DisableSkills,
		NoPiDirs:   a.cfg.NoPiSkills,
		NoBuiltin:  a.cfg.NoBuiltinSkills,
	})
	reg, _ := tools.DefaultRegistry(tools.Options{
		Policy: tools.Policy{
			Root: root, MaxReadBytes: 2 << 20,
			AllowNetworkWrite: allowOutside, // 与 auto 同步：只有全放行模式才能写网络
			AllowScriptWrite:  allowOutside, // 同上
		},
		AllowOutside: allowOutside,
		MaxParallel:  8,
		Disable:      registryDisable(a.cfg, a.webUsable),
		Subagent:     a.sessionSubagentRunner(root),
		SubagentEx:   a.sessionSubagentRunnerEx(root),
		MaxSubagents: a.cfg.MaxSubagents,
		Search:       a.search,
		Fetch:        a.fetch,
		Skills:       skillSet.Skills,
		// 记忆是进程级的：切项目不换库（跨项目复用同一条决策才是记忆的意义）。
		Memory: a.mem,
	})
	// 每个 ACP 会话有自己的 Manager：审计日志也要挂上（parent 用会话 id，
	// 拿不到时留空 —— 至少能按项目看到这批子任务）。
	if m := tools.Subagents(reg); m != nil {
		m.OnFinish = recordSubagentJob("", root)
	}

	a.inheritMCPTools(reg)

	// 历史会话检索：ACP 会话的工具集是**独立构造**的（不走 newApp 里那份
	// Config.Tools），漏了这里就会表现成「编排器连上来的会话没有这个工具」。
	//
	// Exclude 传空：ACP 会话 id 由 internal/acp 在 SessionFor 之后分配，这里拿不到。
	// 代价极低——最坏是自己搜到自己的上一轮（照样有信息量）。
	if !isDisabledTool(a.cfg, "history_search") {
		ht := history.NewTool(history.Options{
			IndexPath:    searchIndexPath(),
			SessionsRoot: sessionsRoot(),
			DefaultRoot:  root,
		})
		reg.MustRegister(ht)
		reg.MustRegister(history.NewReadTool(ht))
		reg.AddCleanup(func() { _ = ht.Close() })
	}

	return acp.SessionConfig{
		Registry: reg,
		Executor: tools.NewExecutor(reg, 8),
		Context: agent.ContextOptions{
			WorkingDir:   root,
			ContextFiles: agent.DiscoverContextFiles(root),
			Skills:       skillSet.Skills,
			// 子代理的「角色」在这里生效：主进程用 --role 传名字，这里把它换成
			// 行为边界（能做什么/不能做什么/产出格式）。主会话没人传 --role，
			// 所以这段永远为空，对普通用户零影响。
			ExtraInstructions: agent.RolePrompt(a.cfg.Role),
		},
		Dir: acpSessionDir(root),
		// 会话独占的后台资源（bash 进程 + 后台子代理）跟着会话一起回收。
		// 具体清单在 tools.DefaultRegistry 里交给 Registry.AddCleanup 登记。
		Close: reg.Close,
	}, nil
}

// sessionSubagentRunner 让 delegate 子代理跑在会话自己的工作目录里。
func (a *app) sessionSubagentRunner(root string) tools.SubagentRunner {
	return func(ctx context.Context, role, task string) (string, error) {
		return a.runSubagentIn(ctx, root, role, task)
	}
}

// sessionSubagentRunnerEx 同上，但支持 worktree 与结构化结果。
func (a *app) sessionSubagentRunnerEx(root string) tools.SubagentRunnerEx {
	return func(ctx context.Context, spec tools.SubagentRunSpec) (tools.SubagentOutcome, error) {
		return a.runSubagentSpec(ctx, root, spec)
	}
}

// inheritMCPTools 把进程级 MCP 工具复制进会话 registry。
//
// MCP 连接是进程级成本（子进程 + 握手），不适合每个会话重连；工具对象本身
// 无状态（每次调用发一条 JSON-RPC），多个 registry 共享同一实例是安全的。
//
// 只复制 mcp__ 前缀的名字：进程级 rawReg 里还有 newApp 通过 Config.Tools
// 注册的 history_search / history_read（以及技能工具）——它们已经是按进程根
// 构造的，会话级要按本会话 cwd 重建。曾经这里无差别复制，接着
// newACPSession 又用 MustRegister 注册会话级 history_search → 每个 session/new
// 都 panic「工具重复注册」。
func (a *app) inheritMCPTools(reg *tools.Registry) {
	if a.rawReg == nil || reg == nil {
		return
	}
	for _, name := range a.rawReg.Names() {
		if !strings.HasPrefix(name, "mcp__") {
			continue
		}
		if _, ok := reg.Get(name); ok {
			continue
		}
		if t, ok := a.rawReg.Get(name); ok {
			_ = reg.Register(t)
		}
	}
}

// normalizeSessionRoot 把客户端给的 cwd 规整成绝对路径；空值回退进程根。
func normalizeSessionRoot(cwd, fallback string) string {
	root := strings.TrimSpace(cwd)
	if root == "" {
		root = fallback
	}
	if abs, err := filepath.Abs(root); err == nil {
		root = abs
	}
	return filepath.Clean(root)
}

// acpSessionDir 是 ACP 会话的持久化目录：按工作目录分区，并且和 CLI 的
// 会话库隔开放 —— 否则 -c（继续最近一次）会把 ACP 会话当成「最近一次」
// 接着聊，那是两份不同的历史。两边各是一个 SQLite 库（sessions.db）。
func acpSessionDir(root string) string {
	return filepath.Join(newSessionStore(root).dir(), "acp")
}
