# 子代理调度：并发闸门、依赖编排、worktree 隔离 —— 设计稿

> **状态：设计稿，未实现。** 开发顺序见 §10。
>
> 目标：主 agent 只做「拆分 / 派活 / 汇总」，具体任务交给多个子代理并行执行；
> 有依赖的按 DAG 顺序推进；会改文件的各自在独立 git worktree 里干活，互不覆盖。

---

## 1. 已定决策

| # | 决策 | 说明 |
|---|---|---|
D1 | **全局并发默认 4** | 超过则排队（不报错），`--max-subagents N` 可调 |
D2 | **支持依赖（DAG）** | `tasks[].dependsOn`，就绪队列推进，失败向上下游传播 |
D3 | **写冲突用 git worktree 隔离** | 每个会改文件的任务一个独立工作区 + 独立分支，主 agent 决定是否合并 |
D4 | **中断要连带终止子任务** | Esc / Ctrl-C 默认 `KillAll()`；留 `--keep-subagents-on-interrupt` 逃生口 |
D5 | **不做进程内子代理** | 保持进程隔离（崩溃/工具集/权限面隔离），不为省启动成本牺牲这些 |
D6 | **`-r` 要能区分子任务** | 会话打 `kind/parent_id/role` 标记，列表默认隐藏子任务并标注 |

---

## 2. 现状（已具备，不用重做）

| 能力 | 实现 | 位置 |
|---|---|---|
单次批量并行 | `delegate(tasks:[{agent,task}...])`，上限 4 | `internal/tools/agent.go:28,119-125` |
后台化 | `Manager.Start` 起 goroutine，独立 `context.Background()` 派生 ctx | `subagent_manager.go:83-128` |
并发安全声明 | `ConcurrencySafe()=true`、`Mutates()=false` → 与同批只读工具并行 | `agent.go:73-74` |
等待/唤醒 | `subagent_output(wait=exit)`；TUI 走 `AwaitSubagent` 上抛，结束自动叫醒 | `await.go:113-172` |
取消 | `subagent_kill`（独占）/ `KillAll`（当前只在会话关闭时） | `subagent_tools.go:160-197` |
进程隔离 | `--acp --no-session --no-mcp --disable-tools delegate`、`ACP_AGENT_SEGMENTER=rune` | `cmd/acp-agent/subagent.go:98-128` |
结果保留 | job 快照 4 MB、渲染 24 KB、`maxKeep=32` | `subagent_manager.go:71-79,120` |
权限 | 子代理 `--permissions ask`，改动上报主进程裁决 | `subagent.go:109-113` |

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

### 4.3 结果顺序

`delegate` 的同步返回（`wait=true`）按**提交顺序**输出，不按完成顺序 —— 与 Executor
"结果顺序与输入一致"的既有约定一致，便于模型对齐。

---

## 5. worktree 隔离（D3）

### 5.1 何时建

- `delegate(worktree=true)`：本批全部任务各自一个 worktree；
- config `subagent.worktree = "auto"`：只给 `worker` 类角色（会改文件的）建，
  `researcher` / `oracle` / `reviewer` 这类只读角色不建（省磁盘与启动时间）。

### 5.2 位置与分支

```
目录  %APPDATA%\acp-agent\worktrees\<sha1(root)[:8]>\<job-id>       （默认，仓库外）
      可用 --worktree-dir 或 config subagent.worktreeDir 覆盖
分支  acp/<job-id>            基于当前 HEAD
```

放仓库外的理由：不污染用户 `git status`、不需要改用户 `.gitignore`、不会误提交。
代价：路径可能在另一个盘（git 允许，但要测）。若用户显式把 `worktreeDir` 设成仓库内，
启动时提示"该目录应加入 .gitignore"。

### 5.3 创建与清理

- 创建：`git -C <root> worktree add -b acp/<job-id> <dir> HEAD`；
- **串行化**：`.git/worktrees` 有锁，Manager 内用一把 mutex 保护 worktree 的增删；
- 子代理 spec：`Dir = <worktree>`、`--root <worktree>`（`--no-session` 下不影响会话分区）；
- 清理：任务 `done` 且主 agent 确认合并/丢弃后 `git worktree remove --force` +
  `git branch -D acp/<job-id>`；**失败或未合并的保留**，并在 `subagent_output` 列表里列出
  残留路径（提示手动清理），避免"删了才发现要 diff"。

### 5.4 结果回传

不靠模型自报，从 git 采集：

```
worktree  : <path>
branch    : acp/sub-3
base      : <HEAD sha>
ahead     : <commit 数>
dirty     : <git status --porcelain 的行数>
files     : <前 20 个改动文件>            ← 采集，不问模型
```

### 5.5 合并

**工具只报告，不自动合并。** 主 agent 看完 `files`/diff 自己决定：

- `git merge --no-ff acp/sub-3` 或 `cherry-pick`；
- 冲突 → 主 agent 处理（它能看到完整上下文）；
- P2 可选加 `subagent_merge(id, mode)` 便利工具（只做快进/无冲突合并）。

---

## 6. 中断语义（D4）

现在 `subagent_manager.go:10-12` 明确写着"这一轮结束 / 用户按 Esc 不会连带杀掉子代理"。
这条要改：

| 触发 | 现状 | 改为 |
|---|---|---|
Esc / Ctrl-C（turn 中断） | 只取消 turn ctx，子代理继续 | **取消 turn + `KillAll()`**，输出"已终止 N 个后台子代理任务" |
`/new`、会话关闭 | `KillAll` | 不变 |
turn 正常结束 | 子代理继续（后台任务） | **不变**（这是 delegate 后台化的核心价值） |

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

`-r` 列表：

```
  1  session-20261211-140447  e:\go\acp-agent        606 msgs  12-11 19:54
  2  [sub] worker: 修 TUI 表格  e:\go\acp-agent         24 msgs  12-11 20:31
```

- `kind=subagent` 的行加 `[sub] <role>: ` 前缀，缩进在父会话下面；
- **默认隐藏**（`-r` 只看主会话），`-r --show-subagents` 才列；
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
1 | `git worktree add` 并发对同一仓库 → `.git/worktrees` 锁冲突 | Manager 内 mutex 串行化增删 |
2 | worktree 里跑的 `go build` 共享 GOCACHE，磁盘暴涨 | `GOCACHE` 不动（共享是对的），只在 `status` 里显示总占用 |
3 | 残留 worktree 占满磁盘 | `subagent_output` 列残留 + `--cleanup-worktrees`；失败任务默认保留 24h |
4 | Windows 路径长度 | worktree 目录用短 id（`sub-N`），不走 task 标题 |
5 | 依赖环 / 未知 id | 校验期报错，一个任务都不启动 |
6 | `skipped` 被误当成失败上报 | `Status` 区分 `failed` 与 `skipped`，`delegate` 汇总里分开计数 |
7 | `maxKeep=32` 回收与 DAG 的交互 | 未完成的任务不回收；被回收的任务 id 再次被 `dependsOn` 引用 → 明确报错"id 已过期" |
8 | 中断杀子代理 vs TUI 的 `AwaitWakeUp` 竞态 | `KillAll` 先置状态再 `cancel()`，await 侧按 `cancelled` 收尾，不重复唤醒 |
9 | `--no-session` 的子代理没有会话 id | 结果里回传 `jobId` 与 `worktree`，不依赖会话 id 追踪 |
10 | worktree 模式下子代理的 `--root` 变了 | `--no-session` 下不影响会话分区；但要确认 skill/context 文件从 worktree 读（任务描述里给出绝对路径） |

---

## 10. 分期与验收

| 期 | 内容 | 估量 | 验收 |
|---|---|---|---|
**P0** | 全局闸门（4 + FIFO 队列 + 状态机）、中断 `KillAll`、`--max-subagents` | ~200 行 | 一次派 10 个 → 同时最多 4 个 running，其余 `queued`；Esc 后全部终止并有提示 |
**P1** | `id` / `dependsOn` / 就绪队列 / 失败与取消传播 / 环检测 | ~450 行 | `[a, b(dep:a), c]` → a、c 先跑，b 等 a；a 失败 → b `skipped`；跨两次 delegate 的依赖生效；环报错 |
**P2** | worktree 隔离（创建/采集/清理）+ `subagent_merge` | ~350 行 | `worktree=true` 起 2 个 worker → 各自目录与分支，互不影响；结果含 files；主 agent 能 merge |
**P3** | `JobResult` 结构化 + 进度 `LastActivity` + `-r` 标记迁移与 `[sub]` 显示 | ~250 行 | `subagent_output --json` 全字段；`-r` 默认隐藏子任务、`--show-subagents` 可见 |

**先做 P0+P1**（闸门与 DAG），这是"调度能力"的骨架；P2 的 worktree 只在
"多个 worker 会同时改文件"时才必要。

---

## 11. 待确认

1. worktree 默认放 `%APPDATA%\acp-agent\worktrees\...`（仓库外）还是仓库内
   `.acp-worktrees/`（要改 `.gitignore`）？
2. 分支命名 `acp/<job-id>` 可接受吗（合并后是否自动删分支）？
3. `subagent.worktree=auto` 只给 worker 建 —— `researcher` 是否需要（它会写调研笔记文件）？
4. 依赖失败的 `skipped` 要不要**自动重试一次**相关上游，还是直接失败？
5. P3 的 `-r` 子任务会话：默认隐藏，还是默认显示但在最底部成组？
