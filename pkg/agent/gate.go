package agent

import (
	"context"
	"fmt"
	"sync"

	"github.com/leijux/acp-agent/internal/tools"
)

// 本文件是「默认权限层」：把 Permission + OnPermission 接进工具执行链路。
//
// 语义与 internal/tools 的 Policy 是两件事，别混：
//   - Policy 管路径边界与 js 的写能力（buildRegistry 里按权限档位设定）；
//   - 这里管「这次调用要不要拦」（改动型工具的授权）。
//
// 同一份实现也在 cmd/acp-agent/permission.go（那边是终端 y/a/n/d 四档 + TUI
// 询问），差异在于交互方式；判定规则（mutates / permMutates / ConcurrencySafe
// 的转发）必须一致，否则 CLI 与 SDK 会出现「同一个工具两种行为」。

// gate 是默认权限门禁。
type gate struct {
	perm Permission
	on   func(context.Context, PermissionRequest) Decision

	mu     sync.Mutex
	always map[string]bool
}

// wrapForPermission 返回被门禁包过的 Registry 视图。
//
// 用视图而不是拷贝：MCP server 会通过 tools/list_changed 动态增删工具，
// 拷贝快照会让新增的工具模型看不到、撑回的同名工具还留着。
//
// 注意 Executor 与 agent 必须拿这同一个视图（见 New），否则工具会绕过权限。
func wrapForPermission(cfg *Config, base *tools.Registry) *tools.Registry {
	if cfg.WrapRegistry != nil {
		return cfg.WrapRegistry(base)
	}
	g := &gate{perm: cfg.Permission, on: cfg.OnPermission, always: map[string]bool{}}
	out := tools.NewRegistry()
	out.UseBase(base, func(t tools.Tool) tools.Tool { return wrapTool(t, g) })
	return out
}

// allow 决定这次调用是否可以执行。
func (g *gate) allow(ctx context.Context, name string, args Args, permissionMutates bool) error {
	switch g.perm {
	case PermAuto:
		return nil
	case PermReadOnly:
		if permissionMutates {
			return denied{name}
		}
		return nil
	}
	// ask：只拦改动型工具。
	if !permissionMutates {
		return nil
	}
	g.mu.Lock()
	ok := g.always[name]
	g.mu.Unlock()
	if ok {
		return nil
	}
	if g.on == nil {
		// 没给回调 = 没人能答 = 一律拒绝。默认安全。
		return denied{name}
	}
	switch g.on(ctx, PermissionRequest{Tool: name, Args: args, Mutates: permissionMutates}) {
	case DecisionAllow:
		return nil
	case DecisionAlways:
		g.mu.Lock()
		g.always[name] = true
		g.mu.Unlock()
		return nil
	default:
		return denied{name}
	}
}

// denied 表示调用被拒；它变成一条工具结果（不中断 turn）。
type denied struct{ tool string }

func (d denied) Error() string { return fmt.Sprintf("用户拒绝执行 %s", d.tool) }

// guardedTool 在原工具外面加一层授权检查。
//
// 三个必须转发的东西（偷懒任何一个都会让权限出现缺口）：
//   - Mutation.Mutates：Executor 靠它决定能否并行；
//   - PermissionMutation.PermissionMutates：权限层单独判断
//     （bash 是典型：调度上可并行，但只读档必须拦）；
//   - ConcurrencySafe：被拦下的写工具不该参与并发批次。
type guardedTool struct {
	inner       tools.Tool
	g           *gate
	mutates     bool
	permMutates bool
}

func wrapTool(t tools.Tool, g *gate) tools.Tool {
	mutates := false
	if m, ok := t.(tools.Mutation); ok {
		mutates = m.Mutates()
	}
	permMutates := mutates
	if pm, ok := t.(tools.PermissionMutation); ok {
		permMutates = pm.PermissionMutates()
	}
	return &guardedTool{inner: t, g: g, mutates: mutates, permMutates: permMutates}
}

func (t *guardedTool) Name() string               { return t.inner.Name() }
func (t *guardedTool) Description() string        { return t.inner.Description() }
func (t *guardedTool) Parameters() map[string]any { return t.inner.Parameters() }
func (t *guardedTool) Mutates() bool              { return t.mutates }

func (t *guardedTool) ConcurrencySafe() bool {
	if t.mutates && !tools.IsPathScoped(t.inner) {
		return false
	}
	return t.inner.ConcurrencySafe()
}

func (t *guardedTool) PathScoped() bool { return tools.IsPathScoped(t.inner) }

func (t *guardedTool) Execute(ctx context.Context, args tools.Args) (tools.Result, error) {
	if err := t.g.allow(ctx, t.inner.Name(), args, t.permMutates); err != nil {
		// 拒绝是「工具结果」，让模型自己换个办法；只有 ctx 取消才向上抛。
		if ctx.Err() != nil {
			return tools.Result{}, ctx.Err()
		}
		return tools.Result{
			Content: []tools.Block{{
				Kind: tools.KindText,
				Text: err.Error() + "。请改用其它方式，或先询问用户。",
			}},
			IsError: true,
		}, nil
	}
	return t.inner.Execute(ctx, args)
}
