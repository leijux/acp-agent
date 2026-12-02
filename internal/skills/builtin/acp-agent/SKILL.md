---
name: acp-agent
description: 本智能体（acp-agent）的自身说明：工具清单与取舍、权限三档、config.json 位置与常用键、改模型/工具开关/技能的正确入口。问"你能做什么""怎么配置""为什么被拦"时看这里。
---

# acp-agent（这个智能体本身）

单 Go 二进制：Pi 风格 agent loop + 内置 sh/JS 运行时（moejs，无 Node）+ 进程内上下文压缩（与上游 acp-kernel 逐字节对齐）+ ACP 服务端。无 cgo。

## 工具

| 工具 | 干什么 |
|---|---|
| `read` `write` `edit` | 读（带行号）/ 新建或覆盖 / 精确替换。改代码用 `edit`，别整文件重写 |
| `ls` `glob` `grep` | 找代码用这三个，不用 bash 的 grep/find |
| `bash` `bash_output` `bash_kill` | 跑 shell（自带 POSIX 解释器）；长任务转后台再读/杀 |
| `js` | 计算、JSON、正则、日期；`fs` 只读，`permissions=auto` 才可写 |
| `web_search` `web_fetch` | 联网；默认后端免 key；抓取拒私网（防提示注入） |
| `delegate` `subagent_output` `subagent_kill` | 子任务丢给独立 agent 后台跑，结论可反复读 |
| `todo` | 多步任务进度（内存态） |
| `skill` `memory` | 按需加载技能正文 / 跨会话记忆（见 memory 技能） |
| `parallel` | 一次发多个只读调用，省往返 |
| `context_check` `context_apply` `context_search` `context_decompress` | 压缩：先 check 再 apply，压掉的可 search/decompress 找回 |

工具缺失不是坏了：被 `--disable-tools` 关了、`delegate` 关闭连带两个子代理工具、没技能/没记忆库时 `skill`/`memory` 不注册。

## 权限三档

`ask`（默认，改动型要确认）/ `auto` / `readonly`。被拦先想到这个：`write`/`edit` 受 `root` 约束，`bash` 的命令不受。

## 配置

**flag > 环境变量 > 配置文件 > 默认**。配置目录：Windows `%AppData%\acp-agent`，Linux/macOS `~/.config/acp-agent`（`ACP_AGENT_CONFIG_DIR` 可换；`ACP_AGENT_CONFIG` 直接指文件）。同目录还有会话、`.mcp.json`、`memory/mnemon.db`。

改自己的行为就 `edit` 那个 `config.json`（下次启动生效），别造自己的状态文件。常用键：

```jsonc
{ "provider": "deepseek", "model": "...", "baseURL": "", "apiKey": "",
  "permissions": "ask", "root": "<cwd>", "maxTurns": 500,   // 0/负数=不限
  "thinkingLevel": "medium",                                // off|minimal|low|medium|high|max
  "temperature": 0.3, "disableTools": ["web_search"],        // "*"=只留 MCP
  "web": { "search": { "provider": "duckduckgo" } },         // searxng|tavily|brave|exa|off
  "mcpConfig": "", "segmenter": "gse",                       // rune=单字+bigram 回退
  "skills": [], "disableSkills": false, "noPiSkills": false, "noBuiltinSkills": false }
```

环境变量同名的加 `ACP_AGENT_` 前缀（`MODEL` `PERMISSIONS` `MAX_TURNS` `THINKING` `WEB_SEARCH_PROVIDER` `MCP_CONFIG` …）；记忆另有 `ACP_AGENT_MEMORY=off`、`ACP_AGENT_AUTO_RECALL=off`、`ACP_AGENT_MEMORY_DIR`。

## 技能从哪来

`--skill` 点名 → `.pi/skills` 与 `.agents/skills`（从 cwd 逐层到 `.git`）→ `~/.pi/agent/skills`、`~/.agents/skills` → 配置 `skills` → 内嵌的 `builtin:<name>`。**磁盘同名压过内置**；想改内置技能就写一份同名的进 `.agents/skills`。

## 运行形态

`acp-agent`（交互）/ `-p "任务"`（一次性）/ `--acp`（被 Zed 等客户端启动）/ `--mode json|rpc`（编排器）。
