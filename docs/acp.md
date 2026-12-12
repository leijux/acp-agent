# internal/acp — Agent Client Protocol（Agent 侧）

ACP v1 的 **Agent 侧**实现：newline-delimited JSON-RPC 2.0 over stdio，
外加一个把 `internal/agent` 与 `internal/tools` 接进来的参考后端。

```
浏览器/编辑器 (ACP client)
        │  initialize → session/new → session/prompt
        ▼
   ┌──────────────┐   session/update (notification)   ┌──────────────┐
   │ acp.Server   │ ─────────────────────────────────► │   Client     │
   │  (Handler)   │ ◄─── session/request_permission ── │  (Zed 等)    │
   └──────┬───────┘          fs/*, terminal/*          └──────────────┘
          │
   ┌──────▼───────┐   ┌──────────────┐
   │ internal/    │──►│ internal/    │
   │    agent     │   │    tools     │
   └──────────────┘   └──────────────┘
```

## 快速开始

```go
conn := acp.NewConn(os.Stdin, os.Stdout, nil)
handler, _ := acp.NewAgentHandler(acp.AgentConfig{
    Provider:   myProvider,
    Model:      agent.Model{Provider: "openai", ID: "gpt-5", ContextWindow: 200_000},
    Registry:   registry,
    Executor:   tools.NewExecutor(registry, 0),
    Permission: acp.PermissionAsk,           // 走 session/request_permission
    AutoApprove: []string{"read", "glob", "grep"},
})
srv, _ := acp.NewServer(conn, acp.ServerOptions{
    Handler: handler,
    Info:    acp.Implementation{Name: "my-agent", Version: "0.1.0"},
})
srv.Serve() // 阻塞到连接关闭
```

跑一遍自检（`cmd/acp-agent-demo` 已被移除；用库自带的 httptest 假模型验证）：

```bash
go test ./internal/acp/ -v      # net.Pipe 全链路，不需要 API key
```

作为真实 agent 进程启动（stdout 只走协议，日志进 stderr）：

```bash
go run ./cmd/acp-agent --acp -root . -permissions ask
```

## 文件分工

| 文件 | 职责 |
|---|---|
| `jsonrpc.go` | JSON-RPC 2.0 连接：读循环、pending 请求表、并发写、双向调用 |
| `schema.go` | 协议类型与常量（content block、session/update 变体、方法名） |
| `server.go` | 方法注册与分发、会话表、取消、错误码映射 |
| `session.go` | `internal/agent` 参考后端：会话生命周期、prompt、stopReason 映射 |
| `update.go` | `agent.Event` → `session/update` 翻译 + toolCallId 登记 |
| `client.go` | Agent 主动调用客户端（permission / fs / terminal） |
| `permission.go` | 把权限请求接进 `tools.Executor` 的调度 |
| `subagent.go` | **Client 侧**：拉起 ACP 子代理（`SpawnSubagent` / `Prompt`），用于 `delegate` 工具 |

## 三个容易踩的设计点

### 1. 权限门禁必须包到 Executor 用的那个 Registry

`tools.Executor` 自己持有 `Registry` 指针。如果门禁包了一个新 Registry、
却把 Executor 留在旧 Registry 上，工具会**照常执行**，客户端一条
`request_permission` 都收不到 —— 静默失效，且测试里若只断言「turn 成功」
就完全看不出来。

`AgentHandler.executorFor` 因此会在包装后重建/重绑 Executor。对应回归测试：
`TestToolCallEmitsUpdatesAndAsksPermission`、`TestGuardBlocksExecution`。

### 2. 包装工具必须继续实现 `tools.Mutation`

`Executor` 用 `Mutation.Mutates()` 决定能否并行。`guardedTool` 若不转发这个
接口，`write` / `edit` / `bash` 会被当成只读工具排进同一并发批次。
回归测试：`TestWrapRegistryPreservesMutation`。

但 `bash` 是个特例：它**故意**没有 `Mutation`（只读命令并行是保留能力），
只实现 `tools.PermissionMutation.PermissionMutates() == true`。
`DenyMutating` 三个条件都要查（ConcurrencySafe / Mutates / PermissionMutates），
只看前两个会让只读审查模式放行 shell。回归测试：`TestDenyMutatingDeniesBash`。

### 3. 通知必须串行处理

`session/update` 的到达顺序就是客户端渲染顺序。早期实现给每条通知起
goroutine，实测 `tool_call_update(completed)` 会晚于 `agent_message_chunk`
到达，UI 出现错序流式输出。现在 `Conn.serveNotification` 同步执行，
代价是通知 handler 不得阻塞。回归测试：`TestNotificationOrderPreserved`。

## toolCallId 的配对

权限请求要求带上与 `tool_call` 更新一致的 `toolCallId`：

```
agent.MessageEndEvent(assistant)      → 为每个 ToolCallBlock 发 tool_call(pending)
                                        并登记 name → [toolCallId]
agent.ToolExecutionStartEvent         → tool_call_update(in_progress)
   └─ tools.Execute → guard.Authorize → session/request_permission(toolCallId)
agent.ToolExecutionEndEvent           → tool_call_update(completed|failed)
```

`updates.takeToolID(name)` 按工具名弹出队首 ID，因此同一响应里重复调用同一
工具（两个 `read`）也能各自拿到正确的 ID。

## compaction_update 的终态

压缩实体（`compaction_update`）同样要配对：客户端拿到 `in_progress` 后，**必须有**
一个终态把它关掉，否则界面永远停在“压缩中”。协议里 `Status` 支持
`in_progress | completed | failed | cancelled`（`schema.go`）。

```
CompactionStartEvent → compaction_update(in_progress), 记下 compactID
CompactionEndEvent   → compaction_update(completed, summary)   ——同一个 id
CompactionAbortEvent → compaction_update(failed, error)         ——同一个 id
```

要点：

- **id 存下来，不从序号反推**（`updates.compactID`）。旧实现用 `compactSeq` 反推，
  一旦出现失败终态就会把 `completed` 配到另一个实体上。
- **`CompactionAbortEvent` 是“开了头但没走完”的唯一出口**：摘要模型报错、kernel 拒经、
  镜像块失败、区间已被现有块覆盖（noop）都会发它，`Phase` 说明卡在哪一步。
  没有它，那四条路径就是永久 `in_progress`。
- **部分成功发 `completed` + `ErrorEvent`，不发 `failed`**：一次压缩可能分多段（可压
  区间之间有空洞），前面的段落块后历史已经变了，终态只能是 `completed`；没压成的段
  另外发一条错误提示。报 `failed` 会让客户端以为上下文没动。只有一段都没压成才发
  `failed`。
- **没有在飞的实体就不发 failed**：`abort` 时 `compactID` 为空则降级成 notice，
  避免客户端看到一个从未开始过的压缩；`CompactionSkipEvent`（没东西可压）同理——
  它在 Start **之前**发生，本来就没有实体。
- 客户端不支持 `compaction` 能力时全程走 notice，不发实体。

## 权限拒绝 ≠ turn 失败

`Guard` 返回错误时，`guardedTool` 把它变成**工具结果**（`IsError`），
模型能看到「用户拒绝」并换策略；只有 `ErrPermissionCancelled`（turn 被取消）
才真正中断。这样客户端点「拒绝」不会让整个会话崩掉。

## 子代理：用 ACP 调自己

`delegate` 工具不跑在进程内，而是把本程序以 `--acp` 再拉起一个进程，用 ACP 协议驱动：

```
主进程 (TUI)  ──spawn──▶  acp-agent --acp（stdio JSON-RPC）
     │ client 侧                     │ agent 侧
     ├──── initialize / session/new ─▶│
     ├──── session/prompt ───────────▶│
     │◀─── session/update ────────────┤
     │◀─── session/request_permission ┤  ← 子代理的改动上报回主进程
```

为什么走进程而不是进程内：

- **上下文天然隔离**：子代理看不到主会话历史，不会被长对话污染；
- **崩溃隔离**：子代理 panic / 被杀不会带走主进程；
- **可换实现**：`SubagentSpec.Command` 指向任何 ACP agent 都行。

代价是每次 delegate 起一个进程（kernel 首次 `NewSession` 要编译 400KB bundle，约 100ms；之后每次 ~1–3ms），相对一次
LLM 往返可以忽略；实测本地假 provider 下 delegate 往返 **19ms**。

安全约束（缺一不可）：

1. 子进程固定 `--permissions ask`，把 `edit/delete/move/execute` 上报回主进程，
   由主进程的 `guard` 按自己的模式（auto/ask/readonly）最终裁决 —— 否则
   delegate 就是绕过确认的后门；
2. 子进程固定 `--disable-tools delegate`，防无限递归；
3. 子进程固定 `--no-mcp`，不背主进程的 MCP 工具表；
4. 子进程 `--root` 继承主 root，不能在任意目录动手。

「主进程的 guard」具体是谁取决于运行方式：

| 主进程模式 | 子代理授权由谁裁决 |
|---|---|
| 本地交互界面（stdin 是 TTY） | 终端里问 `[y]/a/n/d` |
| ACP 模式（stdin 是 JSON-RPC） | 转成 `session/request_permission` 发给客户端弹窗 |
| stdin 非 TTY 且非 ACP | 直接拒绝（不会去读 stdin） |

第三行是硬约束：ACP 模式下 stdin 属于 JSON-RPC 帧流，从那里读一行 y/n
不但永远等不到，还会吃掉协议字节。所以 `guard.interactive=false` 时
`ask` 直接按「否」处理，delegate 拿到的是**快速拒绝**而不是挂死。

`subagentKindMutates` 把未知的 `toolKind` 一律当改动型处理（宁可多问一次）。

### 角色 → 行为边界（`--role`）

`delegate` 的 `agent` 参数（`worker` / `researcher` / `reviewer` / `oracle` / `planner`）
原来只是个**标签**：子进程拿到的只有任务文本，角色名不进 prompt，于是五个角色的
行为完全一样。现在多一条链路：

```
主进程 buildSpecIn   ──args: --role worker──▶  子进程 Config.Role
                                                  │
                                     internal/agent.RolePrompt(role)
                                                  │
                          ContextOptions.ExtraInstructions → system prompt 末尾
```

- `internal/agent/roles.go` 是唯一的角色表：`Roles()`（与 `tools.DefaultAgentRoles`
  同源，防漂移）、`RolePrompt(name)`、`KnownRole(name)`；
- 每个角色都带两条硬约束：**看不到主会话历史**（缺信息就按假设继续并列出假设）、
  **不许自己建/切 worktree**（隔离方式由主 agent 决定，见
  [subagent-scheduling.md](subagent-scheduling.md) D8）；
- 空角色（主 agent 自己）与未知角色都退化成「无额外指令」；
  但 `buildSpecIn` 对未知角色**报错**（静默忽略会变成「叫 worker 但行为和主 agent
  一样」的怪状态）。

改角色表时注意：`worker` 要能改文件、`researcher` 只读、`reviewer` 只评不改、
`oracle` 只判断、`planner` 只出计划 —— 这是 prompt 层的约束，**不是权限层的**
（子进程固定 `--permissions ask`，真要强制只读得另配）。

## 图片（两条入口）

图片从客户端进来和从工具返回，走的是两套规则：

| 来源 | 路径 | 请求里的位置 |
|---|---|---|
| 客户端 `session/prompt` 的 image 块（带 `data`） | `toAgentMessage` → `agent.ImageBlock` | `role:user` 的 parts 数组 |
| 工具结果（`read` 读 png/jpg、MCP `ImageContent`） | `tools.Result` → `ToolResultMessage` | DeepSeek：`role:tool` 的 parts；其余端点：紧随其后一条 `role:user` |

要点：

- **DeepSeek 可以内联在 tool 消息里**（《图像理解》明确「图片可以出现在 user、
system 和 tool 消息中」，assistant 带图才 400），所以 `cfg.Kind == "deepseek"` 时
  不走后置；通用 OpenAI 兼容端点的 tool content 只认字符串，必须后置。
- **后置必须整批**：一轮并行调多个工具会产生连续的 tool 消息，图片只能等这批
  全部发完后插一条 user，否则会打断 `tool_calls` → `tool` 的配对。
  实现在 `openAIMessages` 的 `flush()`（`internal/provider/openai.go`）。
- **一道闸门**（失败一律降级为正文后的一行说明，不报错、不中断本轮）：
  只发 JPEG/PNG/GIF/WebP（`image/bmp` 被拦）、单请求 ≤32 张、base64 总量
  ≤16MB（DeepSeek 40MB）；模型 `SupportsImages=false` 时一律不发 `image_url`。
  依据见 `agent.VisionMIMEType` 与 `imageGate`。
- **压缩视图留占位**：kernel 只吃文本，`blocksForKernel` 会把图片渲染成
  `[图片：image/png，约 12KB]`，否则压缩摘要里这件事彻底消失。
- 客户端只给 `uri` 不给 `data` 时降级为文本占位（`toAgentMessage`）。
- **未做**：DeepSeek Files API（`file_id`，可绕过 32MB 单图限制并跨请求复用）、
  外部 URL 直传、`detail: low`。

## 已知限制

- **MCP 服务器未接入**：`session/new` 的 `mcpServers` 会被记录在
  `ServerSession.MCPServers`，但没有拉起子进程。
- **`fs/*` 与 `terminal/*` 只做了客户端调用封装**，内置工具仍用本地文件系统；
  想走客户端能力需要在 `tools.Policy` 层做适配。
  - **未做**：DeepSeek Files API（`file_id`，可绕过 32MB 单图限制并跨请求复用）、
    外部 URL 直传、`detail: low`，需要时再按文档补。
- **`parallel` 工具的嵌套调用绕过权限门禁**：它内部持有原始 Registry。
  需要严格门禁时把 `parallel` 放进 `AgentConfig.OnlyTools` 之外（或用
  `tools.Options.Disable` 关掉）。
- **客户端不实现权限 UI 时只能超时**：`PermissionAsk` 下每个改动型工具都要
  发 `session/request_permission`。客户端不渲染、不应答时，`PermissionGuard`
  会等 `DefaultPermissionTimeout`（60s，`AgentConfig.PermissionTimeout` 可调）
  后报 `ErrPermissionTimeout`；一旦超时过一次，本会话后续授权直接快速失败，
  不再逐个等 60s。delegate 子代理的授权走同一策略（`cmd/acp-agent/acp_perm.go`
  自己维护一份 `noUI` 标记）。这类客户端请用 `permissions=auto` 或 `readonly`。
- **单会话单 prompt**：并发 `session/prompt` 会被拒绝（`-32600`），
  而不是排队 —— 两个 turn 交错会写坏同一条消息历史。
- **交互界面里 Esc 打断权限询问不会遗留 stdin 读**：`ask` 在交互界面下走
  `askTUI`（界面自己的确认行），不读 stdin；只有无界面时的兜底分支才用 goroutine
  调 `bufio.Reader.ReadString`（阻塞读本身不可取消），那种情况下 `ctx` 取消只是让
  调用方先返回，goroutine 仍挂在 `os.Stdin` 上。非交互路径（ACP / `-p` / stdin 不是 TTY）
  根本不读 stdin，不受影响。

## 测试

```bash
go test ./internal/acp/ -race -v
```

用 `net.Pipe()` 拉真实客户端/服务端两个 `Conn`，覆盖：能力协商、版本拒绝、
流式 chunk、未知会话/方法、工具调用全链路（pending→in_progress→completed）、
权限允许/拒绝、`allow-always` 记忆、cancel、并发 prompt 拒绝、通知顺序。

## 子代理（delegate）

`delegate` 通过 ACP 协议驱动一个**独立进程**（默认是本程序自身 `--acp`），
所以子代理有独立的上下文、kernel 会话与工具状态，崩了也不会带走主进程。

### 后台执行（不阻塞主代理）

`delegate` 默认**不阻塞**：`tools.SubagentManager` 在 `context.Background()` 上起任务，
立即返回 `sub-1` 这类 jobId；主代理继续干活，用 `subagent_output` 取结论
（`wait=exit` 等价于等结束）、`subagent_kill` 终止。

- **与 turn 解耦**：调用方 ctx 只用于限额等待，**不传给子代理** —— 否则「本轮结束 /
  用户 Esc」会连坐杀掉子代理（这正是优化前的问题）；回收只靠 `subagent_kill`、
  会话关闭（`Registry.Close` → `KillAll`）或进程退出。
- **结果不丢**：结论文本存在 job 里（上限 4MB），任意后续轮次可反复读，
  渲染给模型时才截到 24KB。
- **工具集联动**：`--disable-tools delegate` 会把 `subagent_output` / `subagent_kill`
  一起拉黑，避免子代理看到一对永远没任务的工具。
- 进程与权限模型不变（仍然是 ACP 子进程，仍然过主进程的权限门禁），只是调用方
  从「同步等结论」换成「拿 jobId + 轮询或等」。

关键约束：

- 子代理固定以 `--permissions ask` 启动，改动型工具会上报回主进程，
  由主进程的权限守卫最终裁决 —— 否则 delegate 就是绕过确认的后门；
  ACP 模式下这条裁决会转成 `session/request_permission` 发给客户端
  （`cmd/acp-agent/acp_perm.go`），不会去读 stdin；
  客户端选「总是允许/总是拒绝」后，本会话内同一 `role: 工具名` 不再询问
  （记忆按角色隔离：放开 `worker: write` 不等于放开 `reviewer: write`）；
  客户端对授权请求完全无响应时，超时一次后本会话不再请求它（直接快速拒绝）；
- 启动参数里带 `--disable-tools delegate`，防止无限递归委派；
- 握手（`initialize` + `session/new`）受 `HandshakeTimeout`（默认 30s）约束，
  子代理不响应时报「子代理握手超时」而不是无限挂住；
- `Prompt` 取消后先发 `session/cancel`，等 `PromptGrace`（默认 5s），
  仍不结束就杀整棵进程树；
- 子代理 stderr 按**字节**转发并按行加 `[role] ` 前缀（单行上限 4KB），
  中文不会因为管道切分变成 `�`。
