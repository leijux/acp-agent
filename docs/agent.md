# internal/agent —— Pi agent loop 的 Go 移植

对照 Pi 的三份核心文档实现：`how-pi-works.md`（agent loop / 会话 / 上下文）、
`message-types.md`（消息与内容块）、`compaction.md`（压缩触发/切点/摘要格式）。
```go
prov := myProvider()          // 实现 agent.Provider 即可
reg, mgr := tools.DefaultRegistry(tools.Options{Policy: tools.Policy{Root: "."}})
defer mgr.List()

a, _ := agent.New(agent.Options{
    Provider: prov,
    Model:    agent.Model{Provider: "openai", ID: "gpt-5", ContextWindow: 400_000},
    Registry: reg,
    Executor: tools.NewExecutor(reg, 8),
    Context:  agent.ContextOptions{WorkingDir: ".", ContextFiles: agent.DiscoverContextFiles(".")},
})
a.On(func(ev agent.Event) { render(ev) })

res, err := a.Run(ctx, "把 internal/tools 里的 TODO 都处理掉")
```

## 复刻了 Pi 的哪些语义

| Pi 语义 | 这里 |
|---|---|
| 一轮 = 模型响应 + 其中所有工具执行 + 结果记录 | `Run` 的 turn loop，`TurnEndEvent` 携带该轮的 `ToolResults` |
| 有 tool result 就要再请求一次，否则 run 结束 | `agent.go` 第 4 步：`len(calls)==0` 且无 follow-up 才 break |
| 会话是 entry 树，active branch 提供历史 | `session.go` 的 `Entry{ID, ParentID}` + `ActiveBranch()` |
| `steering` 插在当前 assistant turn 之后 | `Steer()`，在 turn 结束后立即进入下一轮上下文 |
| `follow-up` 等 agent 手上工作做完 | `FollowUp()`，只在没有工具调用时进入 |
| abort 停止 run，排队消息退回 | `Abort()` → `RunResult.Abandoned` |
| 压缩在「工具结果追加后、下一次响应前」检查 | `agent.go` 第 5 步，且仅当这批工具会继续下一轮 |
| 压缩区间由 kernel 划定（不在 toolResult 上切） | `kernel.go` + `Compact`，kernel 自带 protectedRanges |
| 压缩后原文 entry 仍保留 | `AppendCompactionBlock` 只追加 entry，不删旧 entry |
| 消息类型 / content block / usage / stopReason | `message.go`，`stopReason` 含 `pending`/`toolUse`/`length`/`aborted` |
| 摘要结构（Goal/Constraints/Progress/Decisions/Next Steps/Critical Context） | `compact.go` 的 `SummaryPrompt` |
| 摘要输入用角色标签序列化，tool result 截断 2000 字符 | `serializeConversation()` |

## 事件

```
agent_start → turn_start → message_start → message_update* → message_end
            → tool_execution_start → tool_execution_end
            → turn_end → … → agent_end
                                   session_before_compact → session_compact（需要时）
```

网络中断重连时，`message_update*` 中间会插一条 `message_rewind`：表示这条消息
已渲染的内容被整体丢弃（provider 正在重发同一个请求），消费者应擦掉它，之后会
重新收到 `message_start` 与增量。它只在宿主声明了能撤销时出现
（`Agent.SetStreamRewind(true)`，见 `cmd/acp-agent` 的终端界面）。

事件在调用 goroutine 上同步分发，handler 必须自己保证非阻塞（要写 UI 就丢进 channel）。

## Provider

```go
type Provider interface {
    Stream(ctx context.Context, req Request, sink Sink) (*AssistantMessage, error)
}
```

- `Stream` 必须尊重 `ctx` 取消，返回的 `StopReason` 必须是终态（不能是 `pending`）。
- 增量通过 `Sink` 上报（`Text`/`Thinking`/`ToolCall`），上层可据此渲染流式输出。
  传 `nil` sink 表示不需要流式。
- `Sink` 可选实现 `Resetter`（`Reset()`）声明「能不能撤销已渲染的增量」。实现了，
  `provider.Retry` 才会在已经吐过增量之后仍然重发（网络中断）；没实现就只能报错，
  否则用户会看到两遍半截回复。`agent.ResetSink` 用来给任意 sink 补上这个能力。
- `req.Purpose == agent.PurposeSummarize` 时是压缩请求：**不要携带工具**，
  并应关闭 prompt-cache write（这类一次性 prompt 基本不会被复用）。
- `agent.ScriptedProvider` 用于测试与回放，`TestRun*` 全靠它做到确定性。

## 上下文组装

`BuildSystemPrompt` 的顺序固定：基础指令 → 工作目录 → 具名 section（按 key 排序，
保证 prompt 稳定命中缓存）→ 项目上下文文件 → 附加说明。

`DiscoverContextFiles` 从工作目录向上找 `AGENTS.md` / `CLAUDE.md` / `PI.md`，
每个名字取最近的一份，遇到 `.git` 停止。内容带 `<file path="…">` 标注，让模型知道来源。

`ProjectMessages` 是第一层转换（Pi 的 `convertToLlm`）：
`BashExecutionMessage` 与 `CustomMessage` 转成 user 文本，
`ExcludeFromContext` 的直接丢弃。

## 压缩：模型自主（主动模式）

压缩的**决策权交给模型**，对齐上游 billion-context 的主动模式：宿主把四个
`context_*` 工具注册进 Registry，模型自己决定何时压、压哪一段、摘要写什么。

| 工具 | 并发安全 | 作用 |
|---|:--:|---|
| `context_check` | ✅ | 看占用比例与 kernel 推荐的可压区间（带 `mNNNNN` 引用） |
| `context_apply` | ❌ | 提交压缩；摘要由**模型自己写** |
| `context_search` | ✅ | 在已压缩块里做 BM25 检索 |
| `context_decompress` | ✅ | 查看块详情（摘要 + 被折叠的消息 id） |

宿主只剩三层触发（`compact.go`）：

| 水位 | 行为 |
|---|---|
| < 45%（`SoftCompactUsage`） | 不干预 |
| ≥ 45% | 注入一条 `context-nudge`（`Display=false`），告知模型可压区间；是否注入最终由 kernel 的 `ShouldInject`（增长量/tier 阈值）决定，压缩后 `resetNudge` 重置 |
| ≥ `compactTarget()`（窗口 − 输出预留） | 模型迟迟不动手时强行 `Compact`（安全网） |
| `/compact`（手动） | 一律执行，不走阈值判断 |

`compactTarget` 是「输入吃掉为输出留的那块」，对齐上游 billion-context 的
preflight（先把窗口按 `max_tokens` 下调，再用 `payload ≥ 有效窗口` 触发）：
1M/384k 窗口是 **87.5%**，128k/8k 是 **93.7%**。旧实现用的是
`outputAllowance < preferredOutputTokens`，还把 1.15 的安全系数灌进了水位，
实际 0.65–0.75（估算）就压 —— 再叠上估算偏高，真实占用约 50% 就开始压，
比上游早一整档。

读数的优先级：**provider 报回的 usage（input + cacheRead + cacheWrite）> 本地估算**。
估算只在还没有计费级读数时兜底（对齐上游 `effectiveTokenCount`）；历史被改写
（压缩落块）后旧读数立即作废，下次响应重新给出真数。

### preflight：发请求前先判「装不装得下」

`Run` 的每一次模型请求之前都会跑 `preflightCompact`（对齐上游的
`preflightCompressIfNeeded()`）。after-step 检查盖不到三种情况：

- 恢复一个本来就很长的会话，第一轮请求之前一次检查都没跑过；
- 用户粘贴一大段内容（或 steering / follow-up 消息）直接把上下文顶过窗口；
- 上一轮被 abort / 是纯对话轮，`maybeAutoCompact` 没机会跑到。

判据是双读数的上沿：`inputPressure = max(usage 基线, payload 估算)`（与上游
`decisionTrigger = Math.max(baselineFloor - imageTokens, textChannel)` 同构），
闸口是 **`窗口 − 最小输出`**：过了这条线，请求要么被上游 400，要么 `max_tokens`
被挤到 `minOutput` 以下、回复无缘无故截断。

为什么不把估算也用在日常水位上：估算系统性偏高（非 CJK 按 3 字符/token +
system prompt + 工具定义），拿它主导水位就会把折叠频率拉回“每轮都压”。所以分工是：

| 闸口 | 读数 | 位置 | 作用 |
|---|---|---|---|
| `compactTarget`（窗口 − 理想输出） | usage 优先 | 每个 step 结束后 | 日常水位，把上下文压回健康区间 |
| `payloadOverflowsWindow`（窗口 − 最小输出） | max(usage, 估算) | **每次请求前** | 硬闸，只挡「这一次真的装不下」 |

失败不阻断：`ErrNothingToCompact` 静默放过（每步报一次没意义），其余错误只发一条
`ErrorEvent`；真正超限还有「压一次 + 更小 max_tokens 重发」的 overflow 重试兜底。

```
模型看到 nudge ──context_check──▶ kernel.Turn → nudge.CompressibleRanges
   区间 refs ──context_apply（模型写 summary）──▶ kernel.ApplyCompression
   Blocks ──mirrorBlocks──▶ compaction entry（BlockID + BlockedIDs）
```

`Compact`（宿主自动摘要）仍然保留，但它现在只是兜底路径：手动 `/compact` 或
输入吃掉输出预留时才会走到「调模型生成摘要」那条老路。

### 一次折到水位以下

`Compact` 不再只取 `CompressibleRanges[0]`。上游 kernel 的推荐区间是**从老到新**
排列的、每块刚好过 `minCompressRange`（5000 字符 ≈ 1.2k token）的小块；只压第一块
就是「最老最小的一块」，一次回收 1–2k token，而超水位往往超好几 k —— 于是变成
「压完还在水位上 → 下一步再压」的连环小折。

现在按需求规划（`planCompaction`）：把**引用相邻**的区间合并成一个 span，累计到
`usedTokens − compactTarget` 就停手（最多 `maxCompactSpans` 段；非相邻区间不能合并，
跨过保护区/活跃块会被 kernel 整批拒绝）。这样通常一次摘要调用、一次落块就回到水位以下。

### kernel 仍然负责「压哪一段」

无论谁触发，区间都由 `internal/kernel` 划定（`nudge.CompressibleRanges`），
宿主和模型都不自己算切点。对齐方式：喂给 kernel 的 `Message.ID` 直接用 entry ID，
所以 kernel 返回的 `Block.DirectMessageIDs` 可以原样当作 `Entry.BlockedIDs`。

kernel 的 **state 快照跟着会话一起落盘**（`Session.Encode` 的 `{"type":"kernel_state"}`
行，存在 SQLite 的 `sessions.data` 里），重开会话后压缩块仍然有效，不会重复压同一段历史。

本包不再自己算切点：`KeepRecentTokens` / `findCutPoint` / `validCutMessage` 已删除。

### 计数来源与空操作回执

**发给 kernel 的 tokenCount 优先是 provider 报回的 usage**（input + cacheRead + cacheWrite），
没有计费级读数时才退回本地估算（`TokenCounter` + system prompt + 工具定义），
并据实声明来源（`TurnSource` / `TurnMetaSource` 的 `TokenCountUsage` / `TokenCountEstimate`）。

为什么要据实声明：上游 0.0.184+ 的幻压守卫只允许 usage 级读数立即走压力档
（使用率 ≥ 75% 的 OVER-LIMIT / EMERGENCY）。它最多只押**同一会话的前
`nudge.maxEstimateHoldRounds`（默认 2）次 estimate 调用**，超过就退化为旧行为
（#5865 的防饿死设计）—— 也就是说：一直报 estimate 的宿主几乎得不到保护，
而拿估值冒充 `TokenCountUsage` 更坏（那会让 kernel 在不该改写上下文的时候改写）。
现在有了真读数，守卫与压力档都能按它本来的意图工作。

宿主的硬兜底是 `compactTarget`（窗口 − 输出预留），它不看 kernel nudge，
但两者的读数口径已经统一。

**重复压缩同一段是空操作，不是失败**（上游 #4521）：kernel 返回
`blocksCreated=0 && errors=[] && noop=true`，`context_apply` 会把这个回执渲染成
「压缩完成（空操作）… 不要重试同一个区间」，`Compact` 则把它归入
`ErrNothingToCompact`（不发 `CompactionEndEvent`）。

**压缩事件的终态不变量**：一旦发了 `CompactionStartEvent`，就一定会在同一个函数里
发 `CompactionEndEvent` 或 `CompactionAbortEvent`（`Phase` 为 summarize / apply /
save / mirror / noop）。订阅方（ACP 的 `compaction_update`、TUI 的「压缩中」提示）
只靠终态收尾，漏一条就是永久 in_progress —— 这条不变量由
`internal/agent/compact_abort_test.go` 钉住。

**部分成功算成功**：`planCompaction` 一次可能切出多段（可压区间之间有空洞时），
每段一次摘要调用。某段失败不会回滚前面已经落下的块（历史真的变了），所以：

- 至少压成一段 → 终态发 `CompactionEndEvent`，没压成的段另发一条 `ErrorEvent`，
  `Compact` 返回 `nil` 错误。不能报 Abort/failed（客户端会以为上下文没动），
  也不能返回错误（`agent.go` 只有在 `cerr == nil` 时才做 overflow 重试）。
- 一段都没压成 → 才是真失败，发 `CompactionAbortEvent` 并返回错误。
- `save` / `mirror` 失败直接停掉循环（kernel 状态已改但没落盘/投影，继续压只会
  让两边更分叉），已压成的段照上面的规则收尾。

## 关键实现细节（踩过的坑）

**`DisableAutoCompact` / `DisableContextTools` 而不是肯定式命名。** 布尔零值必须
是「功能开启」，否则忘记设置字段就会静默失去能力 —— `AutoCompact` 默认为 false 的
问题在测试里真实出现过一次（上下文 139 条消息时没压缩）。

**`ShouldInject` 不是「该不该压」。** 上游的 `Nudge.ShouldInject` 是「是否把提示
文本注入对话」的节流开关（受 `frequency` / `iterationThreshold` / `growthFloor`
控制）。用它当压缩门禁，会在上下文已经很高、区间也够的时候因为节流窗口没到而
整轮跳过。判断依据必须是 `len(nudge.CompressibleRanges) == 0`。

**kernel 复合操作要自己加锁。** `Turn` + `ApplyCompression` 不是原子的，而
`context_check`（并发安全）可能与 `context_apply`（独占）同时运行。
`Agent.ctxMu` 串行化这一整段，不依赖 `kernel.Session` 内部的细粒度锁。

**`context_*` 工具不走权限门禁。** 它们在 `wrapRegistry` 之后由 `agent.New` 注册，
所以绕过了 `guard`。这是有意的：它们只读写会话历史，不动文件/进程，每次弹确认
只会碍事。要人工介入就用 `/compact`，要不想要就设 `DisableContextTools`。

**kernel 对摘要长度有硬下限（50 字符）。** 太短的摘要会让**整批**区间被拒：
`Summary too short (12 chars, min 50)`。`padSummary` 会在摘要过短时追加区间概要兵底。

**kernel 可以压中间段。** 旧投影规则「以最后一个 compaction entry 为界」在 kernel 下
不再成立（压缩块可以覆盖中段而保留两头）。投影改成块感知：
`compactionBlocksLocked` 把每块的摘要插在它首个被吃 entry 的位置
（`Entry.BlockedIDs` 非空时生效），旧格式仍走原逻辑当兵底。

**压缩后 tool 结果会变成孤儿 → HTTP 400。** 真实事故：45 万 token 的会话触发自动
压缩，kernel 的 `DirectMessageIDs` 只含 user/assistant，assistant 那两个 bash 调用的
**结果**留在上下文里。投影后模型收到一串没有父的 `role=tool` 消息，OpenAI 兼容接口
硬性要求 `tool` 必须紧跟带 `tool_calls` 的 assistant，于是下一次请求直接：

    Messages with role 'tool' must be a response to a preceding message with 'tool_calls'

步数越多的会话越容易撞上（工具结果占比高、被折叠的机会多）。两道防线
（`internal/agent/toolpair.go`）：

1. `expandBlockedToolResults`：压缩落地写 entry 之前，把「父 assistant 已折叠、
   自己没进列表」的 tool 结果补进 `BlockedIDs`（省 token，persisted 数据也自洽）；
2. `dropOrphanToolResults`：投影时兜底丢掉仍找不到父的 tool 消息 —— 不论 kernel
   返回什么形状、不论从 JSONL 恢复出什么，都不会把 400 发出去。

**工具事件 hook 是临时挂载的。** `Executor.OnStart/OnDone` 是单字段，多个 Agent 共享
一个 Executor 会打架。`runTools` 里先保存旧 hook、挂上自己的、`defer` 恢复，
这样串行 run 下正确；**并发 run 同一个 Executor 不安全**（每个 Agent 用独立 Executor 即可）。

**`RunMessages` 而不是只有 `Run`。** 带图片的输入必须是 `[]Block`，
只接受 string 的 `Run` 会逼调用方自己拼消息。

## 测试

```bash
go test ./internal/agent/ -count=1        # 0.25s
go test ./internal/agent/ -count=1 -race  # 1.3s
```

覆盖的语义（都是断言，不是「跑通就行」）：

- `TestRunToolLoop` —— 有工具结果必须再请求一轮；结果顺序与 calls 一致；第二轮上下文含工具结果。
- `TestSteeringEntersAfterCurrentTurn` —— steering 出现在第二轮请求的**最后**。
- `TestFollowUpWaitsForIdle` —— follow-up 只在没有工具调用时才触发新一轮。
- `TestAbortReturnsQueuedMessages` / `TestAbortMethodStopsRun` —— abort 语义与排队消息退回。
- `TestToolCallsRunConcurrently` —— 4 个只读调用的 `Parallel` 标记必须全为真。
- `TestCompactionReducesContext` —— token 必须下降、投影首条是摘要、原始 entry 计数不变。
- `TestAutoCompactionDuringToolLoop` —— 压缩发生在工具轮之后（第二轮上下文 139 → 6 条）。
- `TestContextToolsRegistered` —— 四个 `context_*` 工具默认自动注册；`DisableContextTools` 时不注册。
- `TestContextCheckReportsRanges` —— nudge 区间必须带合法的 `mNNNNN` 引用与非零消息数。
- `TestContextApplyFoldsHistory` —— 模型自写摘要压缩后投影首条为摘要、token 下降、`nudgedAt` 重置。
- `TestContextApplyAutoRange` / `TestContextApplyShortSummaryPadded` —— 只给 summary 也能压；<50 字符被补足而非整批失败。
- `TestContextSearchAndDecompress` —— 压缩后能检索到块、能取出块详情。
- `TestCompactThresholdSemantics` —— 45% 软提示、`compactTarget`（窗口 − 输出预留）硬兜底。
- `TestShouldCompactUsesInputBudget` —— 水位口径、usage 优先、估算作废时机。
- `TestPlanCompactionMergesAdjacent` —— 相邻区间合并成一段、不跨 gap 合并。
- `TestContextNudgeMessageThrottled` —— 提示带 `context_apply` 引导、不显示给用户、同水位不重复。
- `TestActiveCompactionThroughToolLoop` —— 端到端：模型在同一 run 内先 check 再 apply，压缩真正落地。
- `TestSessionSaveLoadRoundTrip` —— JSONL 往返保真（tool call、usage、leaf）。
- `TestBranchForkChangesProjection` —— fork 后旧分支消息不再进入上下文，但 entry 仍在。
- `TestProviderErrorRecordsAssistantMessage` —— provider 失败也留下一条 `stopReason=error` 的消息。
- `TestMaxTurnsLimit` —— 模型永远发工具调用时会被上限拦住。
