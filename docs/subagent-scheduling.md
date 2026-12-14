# 子代理调度：并发闸门、依赖编排、worktree 隔离 —— 设计稿

> **状态：设计稿 v2，未实现。** 开发顺序见 §10。
>
> v2 变更（2026-12-11 定）：worktree 放**仓库内**（用 `.git/info/exclude` 排除，不动
> `.gitignore`）；**分支名由主 agent 决定**（工具不预设，不传就 detached）；依赖失败
> **自动重试**（仅 `failed`，默认 1 次）；`-r` 的子任务会话**底部成组展示**。
>
> 目标：主 agent 只做「拆分 / 派活 / 汇总」，具体任务交给多个子代理并行执行；
> 有依赖的按 DAG 顺序推进；会改文件的各自在独立 git worktree 里干活，互不覆盖。

---

## 1. 已定决策

| # | 决策 | 说明 |
|---|---|---|
| D1 | **全局并发默认 4** | 超过则排队（不报错），`--max-subagents N` 可调 |
| D2 | **支持依赖（DAG）** | `tasks[].dependsOn`，就绪队列推进，失败向上下游传播；**失败自动重试 1 次** |
| D3 | **写冲突用 git worktree 隔离** | 每任务一个独立工作区，**目录在仓库内**（`.git/info/exclude` 排除） |
| D4 | **中断要连带终止子任务** | Esc / Ctrl-C 默认 `KillAll()`；留 `--keep-subagents-on-interrupt` 逃生口 |
| D5 | **不做进程内子代理** | 保持进程隔离（崩溃/工具集/权限面隔离），不为省启动成本牺牲这些 |
| D6 | **`-r` 要能区分子任务** | 会话打 `kind/parent_id/role` 标记，子任务**底部成组展示** + `[sub]` 前缀 |
| D7 | **分支名由主 agent 决定** | 工具不预设分支；`branch` 参数可选，不传则 detached HEAD（不占分支名） |
D8 | **worktree 建不建由主 agent 决定** | 显式 `worktree` > 角色默认（`worker`=建）> config 模式；**子代理不得自建**（它启动前就得建好，且没有全局视图） |

---

## 2. 现状（已具备，不用重做）

| 能力 | 实现 | 位置 |
|---|---|---|
| 单次批量并行 | `delegate(tasks:[{agent,task}...])`，上限 4 | `internal/tools/agent.go:28,119-125` |
| 后台化 | `Manager.Start` 起 goroutine，独立 `context.Background()` 派生 ctx | `subagent_manager.go:83-128` |
| 并发安全声明 | `ConcurrencySafe()=true`、`Mutates()=false` → 与同批只读工具并行 | `agent.go:73-74` |
| 等待/唤醒 | `subagent_output(wait=exit)`；TUI 走 `AwaitSubagent` 上抛，结束自动叫醒 | `await.go:113-172` |
| 取消 | `subagent_kill`（独占）/ `KillAll`（当前只在会话关闭时） | `subagent_tools.go:160-197` |
| 进程隔离 | `--acp --no-session --no-mcp --disable-tools delegate`、`ACP_AGENT_SEGMENTER=rune` | `cmd/acp-agent/subagent.go:98-128` |
| 结果保留 | job 快照 4 MB、渲染 24 KB、`maxKeep=32` | `subagent_manager.go:71-79,120` |
| 权限 | 子代理 `--permissions ask`，改动上报主进程裁决 | `subagent.go:109-113` |

**并行度现状**：单次 ≤4；但 `Manager` 无全局上限 —— 模型连发 3 次 `delegate` 就是 12 个
`acp-agent` 进程同时跑，每个还有自己的 shell/MCP 子进程。`Executor.MaxParallel` 只管
"同一批工具调用"，管不到这个。

---

## 3. 全局并发闸门（D1）

### 3.1 语义

- `SubagentManager` 新增 `maxRunning`（默认 4）+ FIFO 等待队列；
- `Start` **不再阻塞、也不再因超限报错**：进队列即返回 jobId，状态 `queued`，
  有空槽时自动转 `running`；
- 单次 `tasks` 上限仍是 4（防模型一次塞 50 个），跨调用的累积由闸门兜住；
- `subagent_output` 列表显示 `[queued]`，人侧与模型都能看见"还没轮到"。

### 3.2 状态机

```
queued ──槽位空──> running ──> done | failed | cancelled
   │
   └──依赖失败/被 kill──> skipped
```

`SubagentJob` 新增 `Status string`（现在只有 `Running bool` + `Err/Cancelled` 两个字段，
DAG 需要区分 `queued` 与 `skipped`），保留旧字段做兼容。

### 3.3 配置

```
--max-subagents N        默认 4（config: subagent.maxRunning）
--max-subagents 0        不限制（不推荐，仅排障用）
```

---

## 4. 依赖编排（D2）

### 4.1 参数

```jsonc
delegate({
  "worktree": true,
  "tasks": [
    {"id": "a", "agent": "researcher", "task": "调研 X"},
    {"id": "b", "agent": "worker",     "task": "按 a 的结论改 Y", "dependsOn": ["a"]},
    {"id": "c", "agent": "reviewer",   "task": "审 b 的改动",     "dependsOn": ["b"], "timeoutMs": 600000}
  ]
})
```

- `id` 可选，缺省 `sub-<seq>`；**id 全局唯一**（跨多次 `delegate` 调用），
  所以"第一轮派 a，第二轮派 `b(dependsOn:["sub-1"])`"也成立 —— 模型不必一次想全。
- `dependsOn` 引用不存在的 id 或形成环 → **参数校验期直接报错，一个任务都不启动**。

### 4.2 调度规则

1. 就绪 = 所有依赖 `done`（成功）；
2. 任一依赖为 `failed / cancelled / skipped` → 本任务 `skipped`（`Err` 写"依赖 a 失败"），
   不再占用并发槽；
3. 就绪任务按提交顺序入队，受 `maxRunning` 限制并发；
4. `subagent_kill` 一个任务 → 其下游全部 `skipped`（取消传播）；
5. 中途可以继续 `delegate` 追加任务（id 不会冲突）。
6. **失败重试（D2）**：任务 `failed` 时自动重试，默认 `retries: 1`（任务级可覆盖，总上限 2）。
   - 只重试 `failed`，`cancelled` / `skipped` 不重试；
   - 重试生成新内部 job（`sub-3.1`）并**沿用同一个对外 id**——下游的 `dependsOn` 不用改，
     Manager 把 id 解析到该 id 的最新实例；
   - 重试重建 worktree（旧的一并保留到任务最终结束，便于对比两次尝试）；
   - 最终仍失败 → 下游 `skipped`，`ExitReason` 写"a 重试 1 次后仍失败"；
   - 重试的 token 计入预算（§8.1 的 `Tokens` 累加），所以默认只 1 次。

### 4.3 结果顺序

`delegate` 的同步返回（`wait=true`）按**提交顺序**输出，不按完成顺序 —— 与 Executor
"结果顺序与输入一致"的既有约定一致，便于模型对齐。

---

## 5. worktree 隔离（D3）

### 5.1 谁决定（D8：主 agent 决定，子代理不自建）

三级优先，逐层降级：

```
1. 主 agent 显式传（最终决定权，覆盖一切）
   delegate(worktree: true|false, branch: "...", base: "...")
2. 没传 → Manager 按角色默认
   worker → true；researcher / reviewer / oracle / planner → false
3. 全局模式兜底（config subagent.worktree = auto | always | never）
   auto=第 2 条；always=一律建（安全优先）；never=一律不建
```

为什么这样分：

- **子代理不能自建**（不在它职责里，也做不到）：worktree 必须在它**启动前**建好（`--root`
  决定它的 cwd、工具路径、读到的文件），启动后再 `git worktree add` 等于前面的读写全在错的
  地方；而且它没有全局视图（不知有几个兄弟任务），会撞目录/分支，Manager 也拿不到路径，
  结果回传、清理、合并全部失效；建 worktree 还要 `git` 权限，在 `--permissions ask`
  下会弹回主进程询问，把后台任务变成一串交互。
- **主 agent 有全局视图、也承担后果**：隔离的代价（磁盘、合并冲突）落在它的合并环节，
  所以决定权在它；但允许它漏传时不影响安全（角色默认兵底）。
- 子代理只**读**：启动时把「你在 `<path>`，分支 `<branch|detached>`，基版 `<base>`」
  写进任务描述（它不能自己猜路径），结论里说明改了什么。**不建、不切、不删。**

决策指引：

| 场景 | 怎么做 |
|---|---|
两个 worker 会改同一文件 | `dependsOn` 串行，或各自 worktree 让主 agent 合并；**绝不共享同一个 worktree** |
只读调研（researcher） | 不建；要写笔记就在那个任务上显式 `"worktree": true` |
主 agent 忘了传但会冲突 | P2：`delegate` 返回里提示「检测到 N 个 worker 在同一目录并行，建议 worktree」 |

> 已实现（2026-12-11）：`--role` 传入子进程 → `internal/agent.RolePrompt` 拼进
> `ContextOptions.ExtraInstructions`（见 [acp.md](acp.md#角色--行为边界--role)）。
> 角色现在真是行为边界，而非只是日志标签。

### 5.2 位置与分支

```
目录   <repo>/.acp-worktrees/<job-id>          ← 仓库内（D3），--worktree-dir 可覆盖
排除   <repo>/.git/info/exclude 追加 ".acp-worktrees/"
       不用 .gitignore：那是版本控制的一部分，改它就是动用户仓库
分支   branch 参数由主 agent 传（D7）；不传则 --detach，不占分支名
基版   HEAD（可用 base 指定 commit/tag）
```

### 5.3 创建与清理

- 创建：
  - 有分支：`git -C <root> worktree add -b <branch> <dir> <base>`
  - 无分支：`git -C <root> worktree add --detach <dir> <base>`
- 首次创建前确保 `.git/info/exclude` 含 `.acp-worktrees/`（幂等追加；`--worktree-dir`
  指向仓库外时跳过）；
- **串行化**：`.git/worktrees` 有锁，Manager 内用一把 mutex 保护 worktree 的增删；
- 子代理 spec：`Dir = <worktree>`、`--root <worktree>`（`--no-session` 下不影响会话分区）；
  任务描述开头注入「你的工作区：`<path>`，分支 `<branch|detached>`，基版 `<base>`」——
  子代理不得自己 `git worktree add`；
- 清理：任务**最终** `done` 且主 agent 确认合并/丢弃后 `git worktree remove --force`；
  **失败或未合并的保留**，并在 `subagent_output` 列表里列出残留路径（提示手动清理），
  避免"删了才发现要 diff"。分支是否删除由主 agent 决定（工具不自动删）。

### 5.4 结果回传

不靠模型自报，从 git 采集：

```
worktree  : <path>
branch    : <主 agent 传的名字；detached 时为空>
base      : <HEAD sha>
ahead     : <commit 数>
dirty     : <git status --porcelain 的行数>
files     : <前 20 个改动文件>            ← 采集，不问模型
patch     : <worktree 内 git diff 的导出路径>   ← detached 时给主 agent apply 用
```

### 5.5 合并

**工具只报告，不自动合并。** 主 agent 看完 `files`/diff 自己决定（D7：分支名与合并方式都由它定）：

- 有分支：`git merge --no-ff <branch>` 或 `cherry-pick`；
- `detached`（未传 branch）：`git apply <patch>`；
- 冲突 → 主 agent 处理（它能看到完整上下文）；
- P2 可选加 `subagent_merge(id, mode)` 便利工具（只做快进/无冲突合并）。

---

## 6. 中断语义（D4）

现在 `subagent_manager.go:10-12` 明确写着"这一轮结束 / 用户按 Esc 不会连带杀掉子代理"。
这条要改：

| 触发 | 现状 | 改为 |
|---|---|---|
| Esc / Ctrl-C（turn 中断） | 只取消 turn ctx，子代理继续 | **取消 turn + `KillAll()`**，输出"已终止 N 个后台子代理任务" |
| `/new`、会话关闭 | `KillAll` | 不变 |
| turn 正常结束 | 子代理继续（后台任务） | **不变**（这是 delegate 后台化的核心价值） |

逃生口：`--keep-subagents-on-interrupt` / config `subagent.killOnInterrupt=false`。

注意区别：**turn 正常结束**不杀（否则后台委派毫无意义），**用户主动中断**才杀。

---

## 7. `-r` 区分子任务（D6）

### 7.1 现状核实

子代理启动参数含 `--no-session`（`subagent.go:98`），`main.go:857` 直接跳过会话写入
（`pimode_test.go:828` 有"不能偷偷落盘"的测试）。实测某个分区 6 条会话全是主会话 ——
**现在 `-r` 里不会有子任务**。

### 7.2 要加的标记

给"将来/异常"留出可辨识的位：

```sql
ALTER TABLE sessions ADD COLUMN kind      TEXT NOT NULL DEFAULT 'main';  -- main | subagent
ALTER TABLE sessions ADD COLUMN parent_id TEXT;    -- 子任务所属主会话
ALTER TABLE sessions ADD COLUMN role      TEXT;    -- worker / researcher / …
```

迁移：`PRAGMA table_info(sessions)` 检测缺列后 `ALTER TABLE`（幂等，老库自动补）。

### 7.3 展示

`-r` 列表：主会话按现有顺序在前，子任务**底部成组**（D6）：

```
  1  session-20261211-140447  e:\go\acp-agent        606 msgs  12-11 19:54
  2  session-20261210-165139  e:\go\acp-agent         84 msgs  12-10 17:36
  …
  -- 子任务（2）---------------------------------------------
     [sub] worker     修 TUI 表格        24 msgs  12-11 20:31  ← 父 1
     [sub] researcher 调研 FTS5         18 msgs  12-11 20:35  ← 父 1
```

- 子任务行带 `[sub] <role>` 与父会话序号（`← 父 N`）；
- **不参与编号**：主会话的 `-r <n>` 编号不变，避免脚本与肌肉记忆失效；
- `--session <id>` 仍可直接续聊子任务会话（审计/救火用）。

---

## 8. 结果契约与可观测（P3）

### 8.1 `JobResult`

```go
type JobResult struct {
    ID, Role, Task, Status string   // done|failed|cancelled|skipped
    ExitReason  string              // 为什么结束（含 skipped 的依赖原因）
    Text        string              // 子代理结论（现状字段）
    Worktree, Branch, Base string   // worktree 模式才有
    Files       []string            // git 采集
    Turns, ToolCalls int
    Tokens      Usage               // 从 ACP 的 usage 事件累计
    Elapsed     time.Duration
}
```

`subagent_output --json` 输出它；文本渲染保持现状（人读）。

### 8.2 进度

`cmd/acp-agent/subagent.go` 的 `subagentUpdate(role)` 已经在收 ACP 的流式事件（用于人读回显）。
P3 把它同时写进 job 的 `LastActivity`（最近一次工具名 + 起始时间），
`subagent_output` 列表显示 `正在 bash(3s)` —— 模型才知道子代理是否卡住。

---

## 9. 坑

| # | 坑 | 对策 |
|---|---|---|
| 1 | `git worktree add` 并发对同一仓库 → `.git/worktrees` 锁冲突 | Manager 内 mutex 串行化增删 |
| 2 | worktree 在仓库内 → 用户 `git status` / `git add -A` 看到一堆临时文件 | 写 `.git/info/exclude`（本地，不进版本控制），**不动 `.gitignore`** |
| 3 | 残留 worktree 占满磁盘 | `subagent_output` 列残留 + `--cleanup-worktrees`；失败任务默认保留 24h |
| 4 | Windows 路径长度 | worktree 目录用短 id（`sub-N`），不走 task 标题 |
| 5 | 依赖环 / 未知 id | 校验期报错，一个任务都不启动 |
| 6 | `skipped` 被误当成失败上报 | `Status` 区分 `failed` 与 `skipped`，`delegate` 汇总里分开计数 |
| 7 | `maxKeep=32` 回收与 DAG 的交互 | 未完成的任务不回收；被回收的任务 id 再次被 `dependsOn` 引用 → 明确报错"id 已过期" |
| 8 | 中断杀子代理 vs TUI 的 `AwaitWakeUp` 竞态 | `KillAll` 先置状态再 `cancel()`，await 侧按 `cancelled` 收尾，不重复唤醒 |
| 9 | `--no-session` 的子代理没有会话 id | 结果里回传 `jobId` 与 `worktree`，不依赖会话 id 追踪 |
| 10 | worktree 模式下子代理的 `--root` 变了 | `--no-session` 下不影响会话分区；但要确认 skill/context 文件从 worktree 读（任务描述里给出绝对路径） |
| 11 | 子代理自己建 worktree（或 `cd` 到主工作区） | 任务描述里明确「你的工作区是 X，不要去别处建/切 worktree」；主 agent 需在合并时校验 `files` 都在预期目录内 |

---

## 10. 分期与验收

> **P0–P3 已实现**（2026-12-11），差异见 §12。

| 期 | 内容 | 估量 | 验收 |
|---|---|---|---|
| **P0** | 全局闸门（4 + FIFO 队列 + 状态机）、中断 `KillAll`、`--max-subagents` | ~200 行 | 一次派 10 个 → 同时最多 4 个 running，其余 `queued`；Esc 后全部终止并有提示 |
| **P1** | `id` / `dependsOn` / 就绪队列 / 失败与取消传播 / 环检测 | ~450 行 | `[a, b(dep:a), c]` → a、c 先跑，b 等 a；a 失败 → b `skipped`；跨两次 delegate 的依赖生效；环报错 |
| **P2** | worktree 隔离（创建/采集/patch/清理）+ `subagent_merge` | ~380 行 | `worktree=true` 起 2 个 worker → 各自目录互不影响；`.acp-worktrees/` 不出现在 `git status`；结果含 files/patch；主 agent 能 merge 或 apply |
| **P3** | `JobResult` 结构化 + 进度 `LastActivity` + `-r` 标记迁移与 `[sub]` 显示 | ~250 行 | `subagent_output --json` 全字段；`-r` 子任务底部成组、带 `[sub] <role>` 与父序号，且不占 `-r <n>` 编号 |

**先做 P0+P1**（闸门与 DAG），这是"调度能力"的骨架；P2 的 worktree 只在
"多个 worker 会同时改文件"时才必要。

---

## 11. 待确认
1. `subagent.worktree=auto` 只给 `worker` 建（默认方案），`researcher` 要不要也建？
   （它通常只回文本；要写笔记时在那个任务上显式 `"worktree": true`）
2. 重试默认 1 次、总上限 2 —— 够吗？（重试照样花 token）
3. worktree 目录名用 `<job-id>`（`sub-3`）还是 `<job-id>-<slug>`（`sub-3-fix-tui`，好认但路径长）？
4. 依赖失败自动重试时，下游**等重试结果**（默认）还是立刻 skip 让人看？

---

## 12. 实现记录（P0 + P1，2026-12-11）

实现落在（未提交，待验收）：

| 文件 | 改动 |
|---|---|
`internal/tools/subagent_manager.go` | 重写：状态机 + 队列 + DAG + 重试 + `SetMaxRunning`/`Running`/`Queued`/`Has` |
`internal/tools/agent.go` | `SubagentTask` 解析（`id`/`dependsOn`/`retries`）、`validateTaskGraph`、输出按状态渲染、`Options.MaxSubagents` |
`internal/tools/subagent_tools.go` | `awaitResult` 不再硬编码 `[running]`（排队任务也要如实说） |
`cmd/acp-agent/{main,config,subagent,acp_sessions,tui_repl}.go` | `--max-subagents` / `--keep-subagents-on-interrupt` / 中断 `KillAll` / `Options.MaxSubagents` 两处接线 |

### 与设计稿的差异

1. **状态用 `SubagentJob.Status`（字符串）**，不是设计稿里的 `Running bool` 单一字段；
   `Running` 保留（`Status==running` 的等价值），避免旧调用方与 UI 全改。
2. **重试沿用同一个 job 对象与对外 id**（内部 `Attempts` 累加），下游 `dependsOn` 无需改写；
   重试任务插**队首**（它在关键路径上），而不是队尾重新排队。
3. **`pruneLocked` 新增 pin**：仍被排队任务依赖的任务不回收 —— 否则回收后下游会被
   误判成 `skipped`（凭空的失败）。
4. **`Start` 语义**：保留为 `StartTask{Retries:0}` 的包装（旧行为不重试）；
   `delegate` 才传 `Retries:1`。
5. **中断用 `turnCtl.onStop` 注入**（而不是在 `set()` 里），因为 cancel 是每轮的、
   onStop 是会话级的；默认 `KillAll`，`--keep-subagents-on-interrupt` 关掉。
6. **未知依赖在参数期就拒**（本批 id 或 `Manager.Has`），一个任务都不启动 —— 否则会
   留下半张图（a 跑了，b 因为依赖写错永远不启动）。

### 验收要点（已由测试钉住）

- `TestSubagentConcurrencyGate`：5 个任务 + 上限 2 → `Running=2/Queued=3`；
  放行一个后排队者补位；收尾 `0/0`。
- `TestSubagentDependsOn` / `DepFailedSkips` / `KillPropagates`：依赖顺序、
  失败下游不执行、取消向上游传播。
- `TestSubagentRetrySucceeds` / `RetryExhausted` / `RetryDisabled`：
  `Attempts=2` 且对外 id 不变；`Retries=0` 时只跑一次。
- `TestValidateTaskGraph`：重复 id / 未知依赖 / 自依赖 / 成环，六种情形。
- `TestDelegateRejectsBadGraph`：坏图零启动；`TestDelegateDependsOnOutput`：
  后台输出写明「依赖 a」「queued」。
- `TestFlagsSubagentGate`：`--max-subagents` / `--keep-subagents-on-interrupt` 落到 Config。

### 已知未做

- 依赖失败**重试**只重试失败任务本身（设计稿 D2 的语义），不重试上游链条；
- 队列没有优先级（除重试插队首），
- 进度只有 `status`，没有「最近一次工具」（P3）。

### P2 + P3 实现记录（2026-12-11）

| 文件 | 改动 |
|---|---|
`internal/tools/subagent_worktree.go`（新） | `WorktreeSpec`、`prepareWorktree`、`collectWorktreeFiles`、`CleanupWorktree`、`.git/info/exclude` 幂等写入、`git worktree` 串行化（`wtMu`） |
`internal/tools/subagent_manager.go` | `SubagentRunnerEx`/`SubagentRunSpec`/`SubagentOutcome`、`execute()`（建工作区 → 跑 → 采集）、`OnFinish` 回调（锁外调用）、`Priority` 队列、`ErrSubagentFatal` 不重试 |
`internal/tools/agent.go` | `delegate` 的 `worktree`/`branch`/`base`/`priority`、`SubagentTool.RepoRoot`、`Options.SubagentEx` |
`internal/tools/subagent_tools.go` | `subagent_output(cleanup=true)` 删除工作区 |
`cmd/acp-agent/subagent_log.go`（新） | 子任务审计日志（`subagent-jobs.jsonl`，append-only，超 2 MB 压缩到最近 500 条） |
`cmd/acp-agent/{main,acp_sessions,sessions,subagent}.go` | `SubagentRunnerEx` 实现（worktree 当 `--root`、回传 tokens/toolCalls/stopReason）、`OnFinish` 接线、`-r` 底部子任务区 |

#### 与设计稿的差异（P2/P3）

1. **`SubagentRunner` 签名没改**：新增 `SubagentRunnerEx`（带 spec/outcome），Manager 优先用它。
   理由：`pkg/agent.Config.SubagentRunner` 是对外 API，改签名会破坏使用者。
   代价：pkg 用户（只给旧 runner）用不了 worktree —— `StartTask` 会明确报错，不会静默退化。
2. **`-r` 的子任务区来自审计日志，不是会话库**：子代理仍以 `--no-session` 跑（这是有意的：
   它们不该在主库/ACP 库里留几十条一次性短会话）。日志只记元数据
   （角色/任务/状态/耗时/tokens/worktree/files/parent），不记对话正文。
   因此子任务行**不可续聊**，只用于「刚才那些 sub-* 干了什么」。
3. **设计稿的三列（`kind`/`parent_id`/`role`）没有加**：既然子任务不进会话库，加列只会是
   空列。等将来真要让子代理落会话（审计升级）时再加，迁移逻辑（`PRAGMA table_info` +
   `ALTER TABLE`）照原方案。
4. **worktree 目录冲突**：重试或同名残留时，`prepareWorktree` 会换 `-<n>` 后缀而不是删除
   上一份（现场可能还要对比）。
5. **分支不自动删**：`CleanupWorktree` 只 `worktree remove`，分支去留由主 agent 决定。
6. **`Turns` 固定为 1**：一次 `session/prompt` 就是一轮，子代理不接续对话；真要统计轮次得
   在 ACP 侧记 `agent_message_chunk` 分组，收益不值。

#### P2/P3 测试

- `TestSubagentWorktreeIsolation`（真实 git 仓库）：两个 worker 各自改同名文件互不影响、
  主工作区不被污染、`.git/info/exclude` 写入、`Files` 采集、`CleanupWorktree` 只删指定工作区。
- `TestSubagentWorktreeNeedsRunnerEx`：旧 runner 请求 worktree 当场拒绝且零启动。
- `TestSubagentFatalNotRetried`：`ErrSubagentFatal` 不重试（`Attempts=1`）。
- `TestSubagentPriority`：Priority 大的先出队，同级 FIFO。
- `TestSubagentLogRoundTrip` / `TestSubagentLogCompacts`：日志按项目过滤、倒序、压缩到 500 条
  且不丢最新一条。

#### 仍未做

- 进度可观测（`LastActivity`：最近一次工具名 + 耗时）—— ACP 的 `session/update` 已经在
  cmd 侧用于人读回显，挂到 job 上需要把事件回调透传进 Manager（P3 剩余部分）。
- `pkg/agent` 的 worktree 支持（需要给 `Config` 加 Ex runner）。

#### 实测发现并修复的问题（2026-12-12，真机跑 `bin/acp-agent.exe -p`）

用真实模型跑了 5 组：单任务取结论、`dependsOn` 顺序、并发闸门排队、worktree 隔离、
`cleanup`。抓到三类问题：

1. **`delegate` 与 `subagent_output` 各有一个 Manager（严重，功能全废）**
   `DefaultRegistry` 里 `delegate := NewSubagentTool(o.Subagent, …)` 会在内部自己 new 一个
   `SubagentManager`，而 `subagent_output`/`subagent_kill` 用的是另一个 `subagents`。
   表现：模型派完任务，`subagent_output id=sub-1` 一律返回
   `找不到该子代理任务（id 可能已过期或被回收）`。
   修法：`delegate.Manager = subagents`（三个工具必须共用）。
   回归：`TestDefaultRegistrySharesSubagentManager` —— 这条只能从 registry 层测，
   各工具单测都手工注入同一个 Manager，看不见这个接缝。
   注：这个 bug 与本轮的调度改造无关，是既有实现里就有的。

2. **Windows 上 `git worktree remove` 常删不干净**
   子代理进程刚退出时，杀毒/索引服务还在扫刚检出的几千个文件 →
   第一次 `remove` 报 `Permission denied`，但 git 的注册信息已经删了，
   重试又变成 `is not a working tree`；有时 `RemoveAll` 也报
   `unlinkat …: The process cannot access the file`。
   修法：分两步收尾（先 `git worktree remove --force`，再自己 `os.RemoveAll` 带重试），
   同步重试 8×400ms（3.2s）覆盖大多数情况，仍失败则转后台 goroutine 继续试 60s；
   只对 `<repo>/.acp-worktrees/` 下的路径做 `RemoveAll`（用户显式指定的 Dir 交给 git）。
   `CleanupWorktree` 因此返回 `(deleted bool, err error)`，工具层文案区分
   「已删除」/「正在后台清理」。

3. **worktree 目录重名**：重试或上次残留时用纳秒后缀换目录，不删旧现场。

实测结论（可复现的验收方式）：

```
delegate(researcher, 数 pkg/agent 的 Test 函数)      → 5.7s，结论 14
delegate(tasks: a, b(dependsOn:a), 数 .go 文件数)   → a=70、b=7，b 在 a 完成后才启动
delegate 4 个 + 再 delegate 2 个                     → 第二次返回 (queued)，闸门生效
delegate(worker, worktree=true, branch=test/sub-wt) → 文件只出现在 .acp-worktrees/wt，
                                                      主工作区干净、git status 看不到该目录、
                                                      审计日志含 worktree/branch/files
subagent_output(cleanup=true)                       → 同步删不掉时转后台，几秒内目录消失
```

#### 已知限制（实测确认）

- `-p` 一次性模式下 `cleanup` 常报「正在后台清理」：进程随即退出，后台重试来不及跑完；
  目录会在**下一次启动前**由人工/系统清理。长驻进程（TUI/ACP）里后台重试正常。
- `-p` 模式下子代理的 `--permissions ask` 会把改动型工具上报回主进程，主进程 stdin
  不是 TTY 时按「拒绝」处理 —— 所以 `-p` 里让 worker 写文件**可能**被拒（实测写入成功，
  与主进程权限档位有关，不要依赖它做自动化验收；验收用只读任务或用 TUI）。
