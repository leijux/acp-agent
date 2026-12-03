package agent

import (
	"strings"
)

// 本文件负责「把会话导出成人能读的 Markdown」：FormatMarkdown 渲染正文
// （/save 用）。会话标题见 title.go。
//
// 与 transcript（internal/agent/kernel.go）的区别：transcript 是喂给摘要模型的
// 平铺文本，按 [role] ref 前缀排列；这里是给人看的，按消息类型分节、工具输出
// 用代码块围起来。

// FormatMarkdown 把消息渲染成 Markdown 正文（不含文件首部的元信息）。
//
// 收录 user / assistant / 工具结果 / shell 执行 / 压缩摘要 / 分支摘要；
// SystemMessage 与 CustomMessage 是宿主注入的内部上下文（system prompt、
// 记忆召回、压缩提示），不进存档 —— 它们既不是用户写的，也不是模型答的。
func FormatMarkdown(msgs []Message) string {
	var b strings.Builder
	// section 追加一节：标题 + 正文；正文为空时整节省略，避免满屏空标题。
	section := func(heading, body string) {
		body = strings.TrimRight(body, "\n")
		if strings.TrimSpace(body) == "" {
			return
		}
		if b.Len() > 0 {
			b.WriteString("\n")
		}
		b.WriteString(heading)
		b.WriteString("\n\n")
		b.WriteString(body)
		b.WriteString("\n")
	}
	fenced := func(body string) string {
		body = strings.TrimRight(body, "\n")
		if strings.TrimSpace(body) == "" {
			return "" // 空内容不围栏：否则会留下一个空的 ``` 块，section 也就拦不住它
		}
		f := mdFence(body)
		return f + "text\n" + body + "\n" + f
	}

	for _, m := range msgs {
		switch v := m.(type) {
		case *UserMessage:
			section("## 用户", TextOf(v))
		case *AssistantMessage:
			section("## 助手", v.Text())
		case *ToolResultMessage:
			heading := "### 工具结果：" + v.ToolName
			if v.IsError {
				heading += "（失败）"
			}
			section(heading, fenced(v.Text()))
		case *BashExecutionMessage:
			section("### shell", fenced("$ "+v.Command+"\n"+v.Output))
		case *CompactionSummaryMessage:
			section("## 压缩摘要", v.Summary)
		case *BranchSummaryMessage:
			section("## 分支摘要", v.Summary)
		}
	}
	return b.String()
}

// mdFence 返回一段足够长的围栏：正文里出现 ``` 时不能把代码块提前截断。
func mdFence(body string) string {
	longest, cur := 0, 0
	for i := 0; i < len(body); i++ {
		if body[i] == '`' {
			cur++
			if cur > longest {
				longest = cur
			}
		} else {
			cur = 0
		}
	}
	n := 3
	if longest >= n {
		n = longest + 1
	}
	return strings.Repeat("`", n)
}
