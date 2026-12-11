package agent

import coreagent "github.com/leijux/acp-agent/internal/agent"

// hubHandler 把 agent 事件归一化成 Hub 回调，省掉宿主的 type switch。
//
// 全是同步回调（在 agent 的调用 goroutine 上），要耗时就自己丢进缓冲 channel ——
// pkg 不替用户做 channel，否则要么丢事件、要么把 run 卡住。
func hubHandler(h Hub) coreagent.EventHandler {
	return func(ev coreagent.Event) {
		switch e := ev.(type) {
		case coreagent.MessageUpdateEvent:
			switch e.Kind {
			case "text":
				if h.OnText != nil && e.Delta != "" {
					h.OnText(e.Delta)
				}
			case "thinking":
				if h.OnThinking != nil && e.Delta != "" {
					h.OnThinking(e.Delta)
				}
			}

		case coreagent.ToolExecutionStartEvent:
			if h.OnToolStart != nil {
				h.OnToolStart(e.Call)
			}

		case coreagent.ToolExecutionEndEvent:
			if h.OnToolEnd != nil {
				h.OnToolEnd(e.Call, e.Result, e.Duration)
			}

		case coreagent.TurnEndEvent:
			if h.OnUsage != nil {
				if am, ok := e.Message.(*coreagent.AssistantMessage); ok {
					h.OnUsage(am.Usage)
				}
			}

		case coreagent.CompactionEndEvent:
			if h.OnCompact != nil {
				h.OnCompact(e.TokensBefore, e.TokensAfter)
			}

		case coreagent.MessageRewindEvent:
			if h.OnRewind != nil {
				h.OnRewind()
			}

		case coreagent.ErrorEvent:
			if h.OnError != nil && e.Err != nil {
				h.OnError(e.Err)
			}
		}
	}
}
