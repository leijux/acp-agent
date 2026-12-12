package agent

import "github.com/leijux/acp-agent/internal/tools"

// defaultRoles 与 delegate 工具的白名单同源（tools.DefaultAgentRoles）：
// 两边各写一份迟早会漂——工具说支持 oracle、prompt 表里却没有。
var defaultRoles = tools.DefaultAgentRoles

// 子代理角色：名字 → 额外的 system prompt 片段。
//
// 为什么需要这层：`delegate` 的 `agent` 参数原来只是个**标签** —— 子代理进程
// 拿到的只有任务文本（cmd/acp-agent/subagent.go 的 `sub.Prompt(ctx, task)`），
// 角色名不进 prompt，于是 worker / reviewer / researcher 的行为完全一样。
// 「角色」要真的改变行为，就得让子代理知道自己是哪个角色、边界在哪。
//
// 传递路径：主进程 buildSpecIn 给子进程加 `--role <name>` → 子进程 Config.Role
// → ACP 会话的 ContextOptions.ExtraInstructions 拼上 RolePrompt(name)。
// 主 agent 自己不传 --role，所以这段对主会话永远为空。
//
// 设计约束：
//   - 只写「行为边界」（能做什么、不能做什么、产出格式），不写具体任务；
//   - 与 DefaultSystemPrompt 互补而不是复述（后者已经讲了工具使用准则）；
//   - 每个角色都要显式约束「不要自己建 worktree」——那是主 agent 的职责
//     （见 docs/subagent-scheduling.md D8）。
const roleCommon = `## 你的角色

你是主 agent 委派出来执行子任务的子代理。约束：

- 你看不到主会话的历史，任务描述是你唯一的上下文来源。缺信息时按最合理的假设继续，
  并在结论里列出你做的假设，不要停下来反问。
- 工作区就是当前目录。**不要创建、切换或删除 git worktree** —— 隔离方式由主 agent 决定。
- 结论要短：先给结论，再列要点与证据（文件:行号），不要复述代码。`

var rolePrompts = map[string]string{
	"worker": `你是实施者。把任务描述里的改动真正落地：先读相关代码确认现状，再做最小改动，
最后运行相关的构建或测试验证。不要顺手重构无关代码。
结论必须包含：改了哪些文件、每处改动的意图、跑了什么验证、还剩什么没做或不确定。`,

	"researcher": `你是调研者，**只读**。不要修改任何文件（任务明确要求写笔记时除外，且只写任务点名的路径）。
产出是结论加证据：相关文件:行号、关键函数签名、以及「还需要确认什么」。
不要贴大段代码；没有被问到就不要提改进建议。`,

	"reviewer": `你是评审者，只评审、不改代码。输出问题清单，按严重度排序（阻断 / 建议 / 疑问），
每条给：位置（文件:行号）、问题、为什么是问题、建议怎么改。
没发现问题就明确说「没发现阻断问题」，不要为了凑数编问题。`,

	"oracle": `你是决策顾问，给判断与取舍，不实施改动。基于最小必要证据回答；
明确区分「我确认的」与「我推测的」，不确定就直接说不确定。
回答要给出推荐方案、被放弃的方案、以及各自的理由。`,

	"planner": `你是规划者，只出计划，不执行。把任务拆成可执行步骤，每步写清输入、产物、
验证方式与依赖关系，标出风险与最可能失败的环节。不要写实现代码。`,
}

// Roles 返回可用的子代理角色名。
//
// 与 `delegate` 的白名单同源（tools.DefaultAgentRoles），避免「工具说支持 oracle、
// prompt 表里却没有」这种漂移。
func Roles() []string {
	out := make([]string, len(defaultRoles))
	copy(out, defaultRoles)
	return out
}

// RolePrompt 返回角色的额外系统提示；未知角色或空名返回空串（不注入）。
//
// 调用方（cmd）负责校验角色合法性：这里静默返回空串，是为了让「没传 --role」
// 与「传了空」都退化成普通 agent，而不是让子代理起不来。
func RolePrompt(name string) string {
	body, ok := rolePrompts[name]
	if !ok {
		return ""
	}
	return roleCommon + "\n\n" + body
}

// KnownRole 报告角色名是否合法。
func KnownRole(name string) bool {
	_, ok := rolePrompts[name]
	return ok
}
