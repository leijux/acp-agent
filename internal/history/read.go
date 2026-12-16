package history

import (
	"context"
	"fmt"
	"strings"

	"github.com/leijux/acp-agent/internal/sessionindex"
	"github.com/leijux/acp-agent/internal/tools"
)

// ReadTool 是 history_read：按 session_id 取某个历史会话的原文。
//
// 为什么和 history_search 分开成两个工具：
//   - 搜索的产物是「片段」，模型要的是「那句话/那段结论」时只能看原文；
//   - 原文一条就能有 4KB，混进搜索里会把正常检索的上下文灌爆，所以必须显式按区间取。
//
// 两者共用同一个 *Tool（同一份索引句柄、同一套增量同步），这里只做参数与渲染。
type ReadTool struct {
	t *Tool
}

// NewReadTool 用 history_search 的实例造出配套的 history_read。
func NewReadTool(t *Tool) *ReadTool { return &ReadTool{t: t} }

func (*ReadTool) Name() string { return "history_read" }

func (*ReadTool) Description() string {
	return "读取某个历史会话的原文（history_search 只给 200 字片段，结论/上下文要看这里）。" +
		"先用 history_search 拿到 session= 里的 id，再 history_read(session_id, tail=2) 取最后几条总结。" +
		"默认最多 20 条、每条正文最多 4KB；按 idx 升序输出（tail 取到的也按升序给）。"
}

func (*ReadTool) Parameters() map[string]any {
	return tools.Schema(map[string]any{
		"session_id": tools.Prop("string", "会话 id（history_search 结果里的 session=）"),
		"role":       tools.PropEnum("string", "只看某类消息：user / assistant / tool", "user", "assistant", "tool"),
		"from":       tools.PropInt("起始消息序号 idx（含），默认从 0 开始", 0),
		"to":         tools.PropInt("结束消息序号 idx（含）；-1 = 不限", -1),
		"tail":       tools.PropInt("只取最后 N 条（忽略 from/to/limit，上限 100）", 0),
		"limit":      tools.PropInt("最多返回几条（默认 20，上限 100）", 0),
	}, "session_id")
}

// 只读：索引是独立文件，不改工作区。
func (*ReadTool) Mutates() bool         { return false }
func (*ReadTool) ConcurrencySafe() bool { return true }

// Close 只关共享的索引句柄（*Tool.Close 幂等），两个工具注册两次也不会重复关闭。
func (r *ReadTool) Close() error { return r.t.Close() }

func (r *ReadTool) Execute(ctx context.Context, a tools.Args) (tools.Result, error) {
	id, err := a.Required("session_id")
	if err != nil {
		return tools.ErrorResult("%v", err), nil
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return tools.ErrorResult("session_id 不能为空"), nil
	}

	idx, ready, err := r.t.index()
	if err != nil {
		return tools.ErrorResult("历史索引不可用: %v", err), nil
	}
	if !ready {
		return tools.Result{Content: []tools.Block{{Kind: tools.KindText, Text: r.t.buildingHint()}}}, nil
	}

	msgs, err := idx.Read(sessionindex.ReadQuery{
		SessionID: id,
		Role:      a.Str("role", ""),
		From:      int(a.Int("from", 0)),
		To:        int(a.Int("to", -1)),
		Tail:      int(a.Int("tail", 0)),
		Limit:     int(a.Int("limit", 0)),
	})
	if err != nil {
		return tools.ErrorResult("%v", err), nil
	}
	if len(msgs) == 0 {
		return tools.Result{Content: []tools.Block{{Kind: tools.KindText, Text: "（该会话没有符合条件的消息）"}}}, nil
	}
	return tools.Result{
		Content: []tools.Block{{Kind: tools.KindText, Text: renderRead(id, msgs)}},
		Details: map[string]any{"session": id, "msgs": len(msgs)},
	}, nil
}

// renderRead 把消息渲染成纯文本。总量上限 8KB：超了从**开头**丢（tail 模式要的正是
// 末尾的结论），并写明丢了几条，别静默截断。
func renderRead(id string, msgs []sessionindex.Message) string {
	const maxBytes = 8 << 10
	blocks := make([]string, len(msgs))
	for i, m := range msgs {
		label := "助手"
		switch {
		case m.Kind == "tool":
			label = "工具结果"
		case m.Role == "user":
			label = "用户"
		}
		blocks[i] = fmt.Sprintf("#%d [%s]\n%s\n", m.Index, label, m.Text)
	}

	used := 0
	start := len(blocks)
	for i := len(blocks) - 1; i >= 0; i-- {
		if used+len(blocks[i]) > maxBytes && start < len(blocks) {
			break
		}
		used += len(blocks[i])
		start = i
	}
	var b strings.Builder
	fmt.Fprintf(&b, "会话 %s：%d 条消息（idx %d–%d）\n", id, len(msgs), msgs[0].Index, msgs[len(msgs)-1].Index)
	if start > 0 {
		fmt.Fprintf(&b, "（前面还有 %d 条未显示，用 from/to 或更小的 tail 缩小范围）\n", start)
	}
	for _, blk := range blocks[start:] {
		b.WriteString("\n")
		b.WriteString(blk)
	}
	return b.String()
}
