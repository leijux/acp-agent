// Package agent 是给模块外 Go 程序用的 agent 门面（SDK）。
//
// 目标：三行拿到一个能读写文件、能跑命令、会自动压缩上下文的 AI。
//
//	c, err := agent.New(agent.Config{Name: "deepseek", WorkDir: "."}) // API key 取 DEEPSEEK_API_KEY
//	if err != nil { return err }
//	defer c.Close()                                             // 必调：回收后台 bash / 子代理
//	out, err := c.Ask(ctx, "这个仓库的压缩是怎么触发的？")
//
// # 判据：接线 → pkg，机制 → internal
//
// 本包里不出现算法，只出现「谁按什么顺序装配、默认值是什么、生命周期归谁」。
// agent loop、工具实现、压缩引擎都在 internal/，需要下钻时用 Agent() / Session() /
// Registry() 这些逃生口。
//
// # 默认值（与 cmd/acp-agent 的差异是有意的）
//
//   - Permission 默认 readonly：SDK 不能假设有 TTY 有人回答「允许执行吗」。
//     CLI 默认 ask 因为那边真的坐着一个人。
//   - MaxTurns 默认 0 = 不限制（Pi 语义，靠模型不再调工具自然终止）。
//   - 自动压缩默认开启，含 context_* 主动压缩。
//   - delegate（子代理）默认关闭：它需要拉起一个 ACP 子进程，SDK 不替你决定。
//     要开就传 ToolOptions.Subagent。
//
// # 生命周期
//
// New 之后必须 Close：后台 bash 进程与后台子代理的回收登记在 Registry 上
// （internal/tools/agent.go 的 AddCleanup），漏掉就是孤儿进程。Close 幂等。
package agent
