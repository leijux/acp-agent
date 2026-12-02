package main

// 持久记忆的进程级装配。
//
// 一个进程共享一份 Store（SQLite 单写者 + connection pool 上限 1）：ACP 模式下
// 每个会话都重建工具集，但重建出来的 memory 工具必须落在同一个库、同一条连接上；
// 子代理走的是另一个进程（delegate 通过 ACP 拉起自身），那是第二次 Open ——
// WAL 允许，写入会串行化。

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/leijux/acp-agent/internal/agent"
	"github.com/leijux/acp-agent/internal/memory"
)

// openMemory 打开持久记忆库，返回 nil 表示本进程不启用记忆。
//
// 三种情况返回 nil：
//   - 工具被禁（--disable-tools memory，或 --no-builtin-tools 的 "*"）；
//   - 显式关闭（ACP_AGENT_MEMORY=off，给「我就不要这功能」一个干净出口）；
//   - 打开失败（目录不可写、库文件损坏）。
//
// 打开失败只打一行 warning，不阻断启动：记忆是辅助能力，坏了不该让整个 agent
// 起不来 —— 但也不能静默降级，否则模型会一直调一个不存在的工具。
func openMemory(cfg Config, out io.Writer) *memory.Store {
	for _, name := range cfg.DisableTools {
		if name == "*" || name == "memory" {
			return nil
		}
	}
	switch os.Getenv("ACP_AGENT_MEMORY") {
	case "off", "0", "false":
		return nil
	}
	st, err := memory.Open("")
	if err != nil {
		if out != nil {
			fmt.Fprintf(out, "warning: 持久记忆不可用，memory 工具已关闭: %v\n", err)
		}
		return nil
	}
	return st
}

// ---------------------------------------------------------------------------
// 自动召回
//
// 与 memory 工具的关系：工具是「模型自己决定去查」，自动召回是「嬿主代它
// 查一次，拼进 system prompt」。两者共用一个库，因此关掉自动召回不影响工具。

// autoRecallLimit 是自动召回取回的条数（对齐上游 mnemon 的 --limit 5）。
// 条数不多：宁可漏，也不要把一堆不相干的旧结论塞给模型。
const autoRecallLimit = 5

// autoRecallEnabled 读 ACP_AGENT_AUTO_RECALL：off / 0 / false 关闭，默认开启。
//
// 默认开是因为记忆不主动召回就等于不存在（模型不会无缘无故调 recall）；
// 但它确实每轮多一次 SQLite 查询与一小段 prompt，所以留一个干净出口。
func autoRecallEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("ACP_AGENT_AUTO_RECALL"))) {
	case "off", "0", "false":
		return false
	}
	return true
}

// newAutoRecall 把记忆库包成 agent 的自动召回回调；nil 表示不启用。
//
// 输出刻意短：每条一行、单条截断，整体再由 agent 侧截到 1500 字符。
// 召回是「可能相关」的参考，模型仍应以当前代码为准（写进 prompt 也这么说）。
func newAutoRecall(st *memory.Store) agent.RecallFunc {
	if st == nil || !autoRecallEnabled() {
		return nil
	}
	return func(ctx context.Context, query string) (string, error) {
		resp, err := st.Recall(ctx, query, autoRecallLimit, "")
		if err != nil {
			return "", err
		}
		var b strings.Builder
		for _, r := range resp.Results {
			if r.Insight == nil {
				continue
			}
			mark := ""
			if r.Superseded {
				mark = " [已被更新的记忆取代]"
			}
			fmt.Fprintf(&b, "- [%s/重要性%d]%s %s\n",
				r.Insight.Category, r.Insight.Importance, mark, oneLineRecall(r.Insight.Content, 200))
		}
		if b.Len() == 0 {
			return "", nil
		}
		return "<memory_context>\n以下是与本轮输入可能相关的历史记忆（仅供参考；与当前代码冲突时以代码为准）：\n" +
			b.String() + "</memory_context>", nil
	}
}

// oneLineRecall 把一条记忆压成一行：换行会把「一条事实」在 prompt 里拆成多条。
func oneLineRecall(s string, max int) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > max {
		return string(r[:max]) + "…"
	}
	return s
}
