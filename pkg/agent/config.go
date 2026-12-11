package agent

import (
	"context"
	"os"
	"strings"
	"time"

	coreagent "github.com/leijux/acp-agent/internal/agent"
	"github.com/leijux/acp-agent/internal/tools"
	"github.com/leijux/acp-agent/internal/web"
)

// Permission 决定工具调用是否需要人来点头。
//
// 三个档位与 CLI 完全一致（internal/tools/safety.go 的 Policy 语义）：
//
//	readonly  锁 WorkDir，拒绝一切改动型工具
//	ask       锁 WorkDir，改动型工具问 OnPermission；没给回调 = 一律拒绝
//	auto      全放行（AllowOutside），js 的写盘/网络写也打开
type Permission string

const (
	PermReadOnly Permission = "readonly"
	PermAsk      Permission = "ask"
	PermAuto     Permission = "auto"
)

// Decision 是 OnPermission 的回答。
type Decision int

const (
	// DecisionDeny 拒绝这次调用（模型会收到一个工具错误结果，可换个办法）。
	DecisionDeny Decision = iota
	// DecisionAllow 只允许这一次。
	DecisionAllow
	// DecisionAlways 本 Chat 生命周期内同类工具一律放行。
	DecisionAlways
)

// PermissionRequest 是一次授权询问。
type PermissionRequest struct {
	Tool string
	Args Args
	// Mutates 表示这次调用会改文件/起进程（readonly 档在本回调之前就拒掉了）。
	Mutates bool
}

// SkillOptions 控制技能发现（internal/skills 的 Options 的可导入投影）。
type SkillOptions struct {
	// Disable 一个技能都不加载（--no-skills）。
	Disable bool
	// ExtraPaths 是额外的发现目录（相对 WorkDir）。
	ExtraPaths []string
	// Files 是显式点名的 SKILL.md 或目录；非空时不再扫 .pi/skills。
	Files []string
	// NoPiDirs 不读 Pi 私有布局（<WorkDir>/.pi/skills、~/.pi/agent/skills）。
	NoPiDirs bool
	// NoBuiltin 不加载编译进二进制的内嵌技能。
	NoBuiltin bool
}

// CompactOptions 控制上下文压缩。
type CompactOptions struct {
	// Disable 关掉整套自动压缩（宿主兜底 + context_* 主动模式）。
	Disable bool
	// Model 是生成摘要用的模型；零值用主模型。
	Model Model
}

// WebConfig 是 web_search / web_fetch 的配置（internal/web 的别名）。
type WebConfig = web.Config

// Hub 是归一化后的回调集合：90% 的宿主不需要自己 type switch agent 事件。
//
// 所有回调都在 agent 的调用 goroutine 上同步执行，**必须自己保证非阻塞**
// （要做耗时处理就丢进 buffered channel）。
type Hub struct {
	OnText      func(delta string)
	OnThinking  func(delta string)
	OnToolStart func(call ToolCallBlock)
	OnToolEnd   func(call ToolCallBlock, res *ToolResultMessage, d time.Duration)
	OnUsage     func(Usage)
	// OnCompact 在压缩完成时回调（before/after 是 token 数）。
	OnCompact func(before, after int)
	// OnError 拿非致命错误（压缩失败、provider 重连之类）。
	OnError func(error)
	// OnRewind 表示已渲染的增量被整体撤回（只有 Config.Rewind 打开时才会来）。
	OnRewind func()
}

// isEmpty 报告 Hub 是否一个回调都没给（Hub 含函数字段，不能直接比较）。
func (h Hub) isEmpty() bool {
	return h.OnText == nil && h.OnThinking == nil && h.OnToolStart == nil &&
		h.OnToolEnd == nil && h.OnUsage == nil && h.OnCompact == nil &&
		h.OnError == nil && h.OnRewind == nil
}

// Config 配置一个 Chat。除 Provider 之外全部有安全默认值。
type Config struct {
	// ── 模型：两条路，二选一 ──
	//
	// 给了 Provider 就用它（Model 也必须给），下面四项被忽略。
	Provider Provider
	Model    Model

	// Name 是内置端点名：deepseek / openai / moonshot / dashscope / zhipu /
	// minimax / openrouter / ollama。空 = deepseek。
	Name string
	// APIKey 空 → 读端点预设的环境变量（如 DEEPSEEK_API_KEY）。
	APIKey string
	// ModelID 是模型 ID；空 → 端点默认模型。
	ModelID string
	// BaseURL 覆盖端点地址（自建网关 / vLLM）。
	BaseURL string
	// ContextWindow 覆盖上下文窗口（0 = 用模型表里的值，未知时 128K）。
	ContextWindow int

	// ── 环境 ──
	// WorkDir 是工具的工作根目录（默认 cwd）。
	WorkDir string
	// Permission 默认 PermReadOnly（SDK 不假设有人盯着终端）。
	Permission Permission
	// OnPermission 在 Permission=ask 时被调用；nil 视为一律拒绝。
	OnPermission func(context.Context, PermissionRequest) Decision

	// ── 上下文 ──
	// BasePrompt 空 → coreagent.DefaultSystemPrompt。
	BasePrompt string
	// ExtraPrompt 追加在 system prompt 末尾。
	ExtraPrompt string
	// ContextFiles 是显式指定的上下文文件（AGENTS.md 之类）；空 → 自动发现。
	ContextFiles []string
	// NoContextFile 关掉上下文文件注入。
	NoContextFile bool

	// ── 能力 ──
	Skills SkillOptions
	// Tools 追加自定义工具（重名直接报错，不静默覆盖）。
	Tools []Tool
	// DisableTools 指定不注册的内建工具名；"*" = 一个内建工具都不要
	// （context_* 仍会注册，它们是压缩机制的一部分）。
	DisableTools []string
	// Web 非 nil 时启用 web_search / web_fetch。
	Web *WebConfig
	// ToolOptions 是逃生口：非 nil 时 pkg 不再推断工具集，只补
	// Policy.Root（空时）与 Skills（空时），其余字段原样使用。
	ToolOptions *tools.Options
	// WrapRegistry 是权限层的逃生口：非 nil 时 pkg 不再自己包门禁，
	// 改用这个函数（cmd/acp-agent 的终端 guard 有 y/a/n/d 四档 + TUI 询问，
	// SDK 的 Decision 三档表达不了）。
	//
	// 注意 Executor 与 agent 必须拿到**同一个**被包装后的 Registry，
	// 否则工具会绕过权限 —— pkg 已经保证这一点，替换实现时也别拆开。
	WrapRegistry func(base *tools.Registry) *tools.Registry

	// ── 行为 ──
	// MaxTurns 单次 Run 的轮数上限；0 = 不限制（Pi 语义）。
	MaxTurns int
	// Thinking 是思考强度：off/minimal/low/medium/high/max；空 = 不干预。
	Thinking string
	// Temperature nil = 用服务端默认。
	Temperature *float64
	Compact     CompactOptions
	// Rewind 让 provider 重连时能撤回已渲染的增量（宿主必须能撤销显示）。
	Rewind bool

	// ── 观测 ──
	// OnEvent 拿原始事件（要逐事件转发时用它）。
	OnEvent func(Event)
	// Hub 是分类回调，nil 也不要紧。
	Hub Hub
	// Logf 收装配期的告警（技能扫描警告等）；nil = 静默。
	Logf func(string, ...any)

	// Session 复用已有会话；nil → 新建。
	Session *Session

	// AutoRecall 在每个 run 入口查一次记忆库，把返回的文本拼到 system prompt
	// 末尾。nil = 关闭自动召回（模型仍可主动调 memory 工具）。
	AutoRecall RecallFunc
}

// normalize 填默认值并做最小校验。
func (c *Config) normalize() error {
	if c.Provider == nil {
		if strings.TrimSpace(c.Name) == "" {
			c.Name = "deepseek"
		}
	}
	if strings.TrimSpace(c.WorkDir) == "" {
		if wd, err := os.Getwd(); err == nil {
			c.WorkDir = wd
		}
	}
	if c.Permission == "" {
		c.Permission = PermReadOnly
	}
	switch c.Permission {
	case PermReadOnly, PermAsk, PermAuto:
	default:
		return &configError{"未知 Permission " + string(c.Permission) + "（可选 readonly/ask/auto）"}
	}
	c.MaxTurns = max(c.MaxTurns, 0)
	if c.Session == nil {
		c.Session = coreagent.NewSession()
	}
	return nil
}

// configError 是装配期的参数错误（不用 fmt.Errorf 是为了让调用方能用
// errors.As 区分「配置错了」和「运行期失败」）。
type configError struct{ msg string }

func (e *configError) Error() string { return "agent: " + e.msg }

// IsConfigError 报告 err 是不是装配期的配置错误。
func IsConfigError(err error) bool {
	_, ok := err.(*configError)
	return ok
}
