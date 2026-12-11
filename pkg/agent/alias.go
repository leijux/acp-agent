package agent

import (
	coreagent "github.com/leijux/acp-agent/internal/agent"
	"github.com/leijux/acp-agent/internal/skills"
	"github.com/leijux/acp-agent/internal/tools"
)

// 别名白名单。这一层要克制：只给「必须互相传递的值/接口 + 逃生口」。
//
// 代价：godoc 会显示 internal/... 类型，等于把内部分支变成事实上的公共契约。
// 缓解三条（review 时只审这张表）：
//  1. 别名只写在本文件，一行一个；
//  2. 非别名类型（Config / Chat / Permission / Hub / ToolOption）都是 pkg 自有，
//     内部改字段漏不出来；
//  3. internal 里被别名的类型只许加字段，不许改语义。

// 消息与内容块。
type (
	Message       = coreagent.Message
	SystemMessage = coreagent.SystemMessage
	UserMessage   = coreagent.UserMessage
	// AssistantMessage / ToolResultMessage / BashExecutionMessage 见下。
	Block         = coreagent.Block
	TextBlock     = coreagent.TextBlock
	ThinkingBlock = coreagent.ThinkingBlock
	ToolCallBlock = coreagent.ToolCallBlock
	ImageBlock    = coreagent.ImageBlock
	Usage         = coreagent.Usage
	Model         = coreagent.Model
	ToolSpec      = coreagent.ToolSpec
	RecallFunc    = coreagent.RecallFunc
	// Request / Sink 给「自己调 Provider」的场景（pkg/provider 用的就是它们）。
	Request = coreagent.Request
	Sink    = coreagent.Sink
)

type (
	AssistantMessage     = coreagent.AssistantMessage
	ToolResultMessage    = coreagent.ToolResultMessage
	BashExecutionMessage = coreagent.BashExecutionMessage
	Session              = coreagent.Session
	Agent                = coreagent.Agent
	RunResult            = coreagent.RunResult
	Provider             = coreagent.Provider
	Skill                = skills.Skill
)

// 事件：需要逐事件转发的宿主（ACP / JSON 事件流）用 On 拿原始事件。
type (
	Event                   = coreagent.Event
	EventHandler            = coreagent.EventHandler
	AgentStartEvent         = coreagent.AgentStartEvent
	AgentEndEvent           = coreagent.AgentEndEvent
	TurnStartEvent          = coreagent.TurnStartEvent
	TurnEndEvent            = coreagent.TurnEndEvent
	MessageUpdateEvent      = coreagent.MessageUpdateEvent
	MessageStartEvent       = coreagent.MessageStartEvent
	MessageEndEvent         = coreagent.MessageEndEvent
	MessageRewindEvent      = coreagent.MessageRewindEvent
	ToolExecutionStartEvent = coreagent.ToolExecutionStartEvent
	ToolExecutionEndEvent   = coreagent.ToolExecutionEndEvent
	CompactionStartEvent    = coreagent.CompactionStartEvent
	CompactionEndEvent      = coreagent.CompactionEndEvent
	CompactionAbortEvent    = coreagent.CompactionAbortEvent
	CompactionSkipEvent     = coreagent.CompactionSkipEvent
	ErrorEvent              = coreagent.ErrorEvent
)

// 工具：用户要能实现 Tool、拿到 Result。
type (
	Tool       = tools.Tool
	Args       = tools.Args
	ToolResult = tools.Result
	// ToolBlock 是工具结果里的内容块（与 coreagent.Block 是两套类型，别混）。
	ToolBlock    = tools.Block
	ToolRegistry = tools.Registry
	Policy       = tools.Policy
	ToolOptions  = tools.Options
)
