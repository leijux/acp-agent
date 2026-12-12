# 历史会话：检索（`--search`）与做梦（`--dream`）—— 设计稿

> **状态：设计稿，未实现。** 开发顺序见 §9；实现完成后在文末追加「实现记录」，写法同
> [pkg.md](pkg.md) 的 §14。
>
> 目标一句话：**能搜到过去任何一次对话里的东西，并让 agent 隔夜把其中值得长期记住的部分
> 沉淀进 memory** —— 前者靠索引，后者靠凌晨批处理，调度只负责把执行体按时拉起来。

---

## 1. 为什么现在做不到

现有能力止步于「按项目列出会话」：

| 已有 | 限制 |
|---|---|
`-r` / `-c` / `--session <id>` | 只在**本项目分区**里找，且 `-r` 要交互终端 |
`/session`、`/save` | 当前会话、或导出某一个会话 |
`context_search` / `context_decompress` | 只搜**当前会话的压缩块** |
memory 的 `recall` / `search` | 只搜已经沉淀成 insight 的东西，与会话正文无关 |

而会话正文本身不可检索：`sessions` 表只有元数据列
（`id, root, title, messages, bytes, created_at, updated_at`），正文是 `data` 列里
**整份 JSONL BLOB**（`agent.Session.Encode()`）。任何搜索都得先解码。

### 实测数据（本机，2026-12-11）

```
acp-agent 会话库   %APPDATA%\acp-agent\sessions\<sha1(root)[:12]>\sessions.db
  库文件 237 个，其中有会话的 211 个 → 会话 298 条 / 161 MB
  按体积前几名：c:\users\maxwell 15 条 52.6MB；E:\go\mygo-react 7 条 47.1MB；
                e:\go\acp-agent 49 条 27.3MB
Pi 原生会话        ~/.pi/agent/sessions/<编码后的 cwd>/*.jsonl
  33 个 cwd 目录 / 261 个文件 / 285 MB（最大单文件 28MB，另有 .acp.json 侧车）
ACP 会话库         <分区>/acp/sessions.db：1 个，0.0 MB（可忽略）
解码成本          2 条会话 / 720 条消息 = 81 ms ≈ 40 ms/MB
                  → 161 MB 全量解码约 1.5-3 s（做一次性兜底可以，做每次查询不行）
```

技术上够用的两个前提，都已实测：

1. `modernc.org/sqlite` 是 **3.54.1**，编译选项含 `ENABLE_FTS5`；
   `CREATE VIRTUAL TABLE t USING fts5(x, tokenize='trigram')` 建表成功 —— **不需要新依赖、
   不需要中文分词就能做 ≥3 字的子串检索**。
2. `memory.Store.Remember`（`internal/memory/memory.go:141-170`）已经具备做梦需要的全部语义：
   去重（`Action: added|skipped`）、supersedes 替换、embedding、四类边、自动裁剪。
   **不需要为做梦新写 memory schema。**

---

## 2. 三层职责：索引 / 提炼 / 调度

把三件事绑在一个凌晨任务里是错的 —— 索引是纯机械活，等它到 2 点，白天就搜不到昨天下午的会话。

| 层 | 触发时机 | 需要模型 | 量级 |
|---|---|---|---|
**索引** | run 结束后增量更新；`--search` 前惰性补建 | 否 | 单条会话 <50 ms |
**提炼（做梦）** | 凌晨批处理，或手动 `--dream` | 是 | 单条会话 2–8k token |
**调度** | Windows 计划任务 + 启动补做 | 否 | — |

`--dream` 的价值有一半依赖索引：搜到"上次那个坑"，才能验证提炼得对不对。所以**先做索引**。

---

## 3. 索引层

### 3.1 存储：独立的 `session-index.db`

放 `DataDir()/session-index.db`，跨所有分区库集中索引（不往每个分区库里塞 FTS 表 —— 那会让
`-r` / 正常写会话的那条路径背上索引维护成本）。

```sql
-- 会话级元数据（与主库 sessions 表的列对齐，便于结果直接展示）
CREATE TABLE IF NOT EXISTS sessions(
  id         TEXT PRIMARY KEY,
  root       TEXT NOT NULL,
  title      TEXT,
  msgs       INTEGER,
  bytes      INTEGER,
  updated_at INTEGER,        -- 主库写入时的纳秒时间戳，用于增量比对
  indexed_at INTEGER
);
CREATE INDEX IF NOT EXISTS sessions_root ON sessions(root, updated_at DESC);

-- 消息级正文（rowid 供 FTS5 external content 引用）
CREATE TABLE IF NOT EXISTS msgs(
  rid        INTEGER PRIMARY KEY,
  session_id TEXT NOT NULL,
  idx        INTEGER NOT NULL,   -- 会话内第几条（用于取上下文）
  role       TEXT NOT NULL,      -- user / assistant
  kind       TEXT NOT NULL,      -- text / tool
  ts         INTEGER,
  text       TEXT NOT NULL,
  UNIQUE(session_id, idx)
);
CREATE INDEX IF NOT EXISTS msgs_sid ON msgs(session_id);

-- 全文索引：external content，省一半空间
CREATE VIRTUAL TABLE IF NOT EXISTS msgs_fts USING fts5(
  text,
  content='msgs', content_rowid='rid',
  tokenize='trigram'
);
```

### 3.2 索引什么（体积与召回率的折中）

| 内容 | 索引 | 理由 |
|---|---|---|
user 提问 | 是，全文 | 搜索命中率最高 |
assistant 回复 | 是，单条截断 8 KB | 结论与解释在这里 |
工具结果 `toolResult` / `bash` 输出 | **默认不入 FTS，单独存 `kind='tool'`** | 体积大头、噪音最大；但"上次那个报错"常藏在里面 → `--include-tools` 打开匹配 |
system prompt / 压缩摘要 | 否 | 无检索价值；压缩掉的原文仍在 `data` 里，需要时从主库读 |

抽样一条 84 条消息的会话：`assistant:37 / toolResult:45 / user:2` —— 工具结果条数与正文相当，
但字节数远超正文。只索引 user+assistant 能把参与索引的文本从 161 MB 降到 ~40 MB 量级。

### 3.3 中文与 2 字词

FTS5 `trigram` 至少要 3 个字符才能匹配，**"压缩""并发""表格"这类 2 字词会搜不到**。两档方案：

- **P0**：接受 ≥3 字；2 字查询退回 `LIKE '%词%'`（全扫 msgs 表，161 MB 量级约几百 ms，可接受，
  但要在结果里标注"降级匹配"）。
- **P1**：再加一列 `text_seg`（用 `internal/segmenter` 的 gse 预分词，空格分隔）配一个
  `tokenize='unicode61'` 的 FTS 表，2 字词走它，3 字以上走 trigram，取并集按 BM25 排序。
  `internal/segmenter` 已是现成依赖（kernel 的 BM25 用它）。

### 3.4 增量与水位

- 主库每个分区逐个打开（`sessiondb.Open`），比对 `(id, updated_at, bytes)`：
  只有变化的会话才重新解码 → 重建它的 `msgs` 行与 `msgs_fts` 行（整条会话替换，不做行级 diff：
  会话是 append-only，整条重建最省心，单条 <50 ms）。
- 主库里已删除的会话 → 索引里同 id 一并删（否则 `--search` 出幽灵结果）。
- 索引自身带 `meta(key,value)` 记 `last_full_build`、`schema_version`，版本不符时自动重建。
- **并发**：索引库是独立文件，与主库写入互不阻塞；两个进程同时索引时用
  `internal/tools/filelock.go` 的同一套文件锁（索引文件旁 `.lock`）。

### 3.5 查询到结果的形态

```
$ acp-agent --search "表格 错位" --since 7d
e:\go\acp-agent · 2026-12-11 20:31 · 命中 3 条 · 12 条消息
  首条提问：tui 表格渲染显示有问题
  ↳ #14 [user] 排查一下 tui 表格渲染显示有问题
  ↳ #20 [assistant] 找到两个确定性 bug：宽度算法与终端不一致……
  ↳ #22 [assistant] TestMDTableRowsSameWidth 钉住「每行宽度一致」……
```

- 默认**会话级聚合 + 命中消息片段**（取该会话命中的前 3 条，各截 160 字）。
- `--json` 给脚本用：`{query, total, sessions:[{id,root,updated_at,title,hits:[{idx,role,kind,snippet,score}]}]}`。
- `--role user|assistant|tool`、`--root <项目>`、`--since 7d|2026-12-01`、`--limit N`（默认 10 条会话）、
  `--include-tools`。
- 排序：BM25（FTS5 `rank`）× 时间衰减，`--sort time|relevance`（默认 relevance）。

---

## 4. 命令面

```bash
acp-agent --search "关键词" [--root <项目>] [--since 7d] [--role user] \
                          [--include-tools] [--limit N] [--json] [--rebuild]
acp-agent --dream [--since 24h|7d|--all] [--max-sessions N] [--max-tokens N] \
                  [--dry-run] [--dry-run] [--json] [--purge]
acp-agent --dream install [--at 02:00] [--root <项目>]
acp-agent --dream uninstall
acp-agent --dream status
```

实现位置：`cmd/acp-agent/searchcli.go` / `dreamcli.go`，解析方式照 `handlePiCatalog`
（`pimode.go:194`）的既有模式 —— **第一个非 flag 参数是子命令，且必须在 `-p` 之前截获**，
否则 prompt 里出现 `--search` 会被吃成命令。

TUI（P3）：`/find <词>` 复用同一份查询，结果可 `↑↓` 选、回车等价 `--session <id>`；
`/dream` 显示上次做梦的时间/条数/写入记忆数。

---

## 5. 做梦（提炼进 memory）

### 5.1 输入与判定

- 范围：**自上次水位以来 `updated_at` 有变化的会话**（`--all` 才全量，`--since` 覆盖窗口）。
- 每个会话取 `sessiondb.LoadSession(id).Messages()`，按顺序拼成"带角色标注的对话文本"，
  工具结果只保留**失败**的那些（错误原文是坑的来源，成功的大多是噪音），单条截断 2 KB。
- 单会话文本上限 60 KB（超了按"前 20 KB + 后 20 KB + 中间省略"切），避免一次吃掉整个窗口。

### 5.2 提炼 prompt（要点）

- 只输出**跨会话仍然成立**的东西：决策与理由、踩过的坑与修法、用户明确的偏好/约束、环境事实
  （路径/版本/端点）；**不记**过程（"我先 grep 再 read"）。
- 每条必须带 `category`（preference/decision/fact/insight/context）、`importance`(1-5)、
  `tags`、`entities`、以及 `source=dream:<session-id>:<YYYY-MM-DD>`（便于 `forget` 追溯）。
- 默认 `importance=3`；只有用户当轮明确说过"记住/以后都这样"才允许 4–5 —— 否则自动召回会被
  自动生成的低价值条目淹没。
- 输出严格 JSON 数组，解析失败不写库（宁可少记，不可记错）。

### 5.3 写入

逐条 `Store.Remember(ctx, RememberInput{...})`：

- `Action=skipped` 说明已有等价条目 → 计数，不报错；
- `Embedded=false`（离线/嵌入端点不可用）也照写，下次做梦补嵌入（`HasEmbeddings()` 可判断）；
- 单条失败只记日志，继续下一条。

### 5.4 水位、预算、日志

- `%APPDATA%\acp-agent\dream-state.json`：`{lastRun, processed:{sessionID: updatedAt}, failures:[{id,err,at}]}`。
  重跑跳过 `processed` 里 `updatedAt` 未变的会话。
- `--max-sessions`（默认 20）、`--max-tokens`（默认 200k）、单会话超时 120 s。
- 日志：`%APPDATA%\acp-agent\logs\dream-YYYYMMDD.log`（后台任务没人看 stdout）。
- `--dry-run`：只打印"将处理哪些会话 + 估算 token + 已处理水位"，不调模型、不写库、不改水位。

---

## 6. 调度（Windows 计划任务）

### 6.1 安装（`--dream install`）

用 PowerShell（不用 `schtasks /TR` —— 路径带空格时引号地狱）：

```powershell
$action   = New-ScheduledTaskAction -Execute '<acp-agent 绝对路径>' `
             -Argument '--dream' -WorkingDirectory '<项目根>'
$trigger  = New-ScheduledTaskTrigger -Daily -At 02:00
$settings = New-ScheduledTaskSettingsSet -StartWhenAvailable -Hidden `
             -ExecutionTimeLimit (New-TimeSpan -Hours 2) `
             -MultipleInstances IgnoreNew
$principal = New-ScheduledTaskPrincipal -UserId $env:USERNAME -LogonType Interactive -RunLevel Limited
Register-ScheduledTask -TaskName 'acp-agent-dream' -Action $action -Trigger $trigger `
  -Settings $settings -Principal $principal -Force
```

要点（每条都对应一个坑）：

| 设置 | 为什么 |
|---|---|
`-WorkingDirectory` | 不给就落在 `C:\Windows\System32`，而会话库按 `sha1(root)` 分区 → **读不到任何历史** |
`-LogonType Interactive` + `-RunLevel Limited` | 用户级任务，**不需要管理员、不需要保存密码**；选"不管用户是否登录"会要求密码/提权，装不上 |
`-StartWhenAvailable` | 2 点机器在睡觉时不跑，登录/唤醒后补跑 |
`-MultipleInstances IgnoreNew` | 2 点用户正在用 agent 时不要并发写 memory |
`-Hidden` | 抑制任务计划程序里可见性；**控制台窗口仍可能闪一下** |
`-ExecutionTimeLimit 2h` | 卡死的做梦不要挂到天亮 |

**完全不闪窗**：用 `wscript.exe` 跑一个 3 行 VBS（`CreateObject("WScript.Shell").Run cmd, 0, False`），
把 `-Execute` 指到 VBS。建议 `install` 默认写这个包装，`--no-hide` 才直接用 exe。

### 6.2 启动补做

计划任务在"关机/休眠错过"时并不可靠（`StartWhenAvailable` 依赖任务计划服务，且只在登录后补）。
所以在正常启动路径上加一层（默认开，`dream.autoCatchUp=false` 可关）：

- 读 `dream-state.json.lastRun`；距现在 > `dream.every`（默认 24h）→ **后台异步**跑一次
  （绝不阻塞首屏；失败只记日志）。
- 只对 `-p` / TUI 启动生效，`--acp` / `--mode json|rpc` 不触发（编排器驱动的短命进程，补做只会重复）。

### 6.3 卸载与升级

- `--dream uninstall`：`Unregister-ScheduledTask -TaskName 'acp-agent-dream' -Confirm:$false`。
- `install` 前先按名字删旧任务（`-Force` 已覆盖），避免升级后指向旧 exe 路径。
- 非 Windows：`install` 返回"暂不支持"，文档留出 systemd timer / launchd 的对应位置（P4）。

---

## 7. 坑与对策

| # | 坑 | 影响 | 对策 |
|---|---|---|---|
1 | **root 大小写存量未迁移** | 同一库里 `E:\go\acp-agent` 47 条（25.7 MB）/ `e:\go\acp-agent` 2 条；`normRoot`（`sessiondb.go:57-66`）只查小写 → 按项目过滤漏 47 条 | 前置一次性迁移（仅 Windows）：`UPDATE sessions SET root=lower(root) WHERE root<>lower(root)`；或查询侧 `lower(root)=?` |
2 | 工具输出体积 | 全索引会把索引撑到 500 MB+ | 默认 `kind='tool'` 不入 FTS；`--include-tools` 打开 |
3 | 2 字中文词 | trigram 匹配不到"压缩/并发" | P0 退 `LIKE`；P1 加 gse 预分词 FTS 列 |
4 | 首次全量做梦很贵 | 298 条 × 2–8k token | 默认增量；`--all` 必配 `--dry-run` 先看清单与预算 |
5 | 计划任务 cwd | 读不到历史（见 §6.1） | `-WorkingDirectory` 必填 |
6 | 断电/休眠错过 | 做梦永远不跑 | `-StartWhenAvailable` + 启动补做（§6.2） |
7 | 升级/移动 exe | 每天跑旧二进制 | `install` 先删同名任务；`status` 显示任务指向的路径 |
8 | 与主进程抢 memory 写 | 2 点用户还在用 | WAL 单写者（写入串行）+ `IgnoreNew`；索引库独立文件 |
9 | 离线时 embedding 失败 | `Embedded=false` | 照写，下次做梦补嵌入 |
10 | 隐私 | 索引 + memory 都是明文长期副本 | `--rebuild` / `--purge` / `forget`；日志不落正文 |
11 | 压缩过的历史 | 视图里已折叠，但 `data` 里原文都在 → 搜得到 | 结果里标注"该段在当前视图已折叠"，避免点开找不到 |
12 | Pi 原生 285 MB | 格式不同（`{"type":"message","message":{…}}`） | P4 单独 parser，不混进 P0 |
13 | `/tree` fork 与 `Delete` | 索引不跟随 → 幽灵结果 | 整会话重建；`Delete` 时同步删索引 |

---

## 8. 验收标准（每期可独立验收）

**P0（索引 + `--search`）**
- `--search "表格"` 能在 500 ms 内返回跨项目的会话级结果；
- 新增一条会话后**不需要** `--rebuild`，`--search` 就能搜到（惰性增量生效）；
- 删除会话后索引不再返回它；
- root 大小写迁移后 `-r` 能看到 49 条而不是 2 条（顺带修掉的存量问题）；
- `--json` 输出可被脚本消费；`mdbook`/`go vet`/`go test ./...` 绿。

**P1（`--dream` 手工）**
- `--dream --dry-run` 列出"将处理 N 条会话 + 估算 token"，不产生任何写入；
- `--dream` 跑完后：`dream-state.json` 推进水位，memory 里新增条目的 `source=dream:<session>:<date>`；
- 再跑一次 `--dream`：0 条会话被重复处理（水位生效）；
- 单条会话提炼失败不中断整体，失败项进 `failures`，下次重试。

**P2（调度）**
- `--dream install` 后 `Get-ScheduledTask acp-agent-dream` 可见，`-WorkingDirectory` 正确；
- 手动 `Start-ScheduledTask` 触发一次，日志文件与 `status` 都能反映这次运行；
- `--dream uninstall` 后任务消失；非 Windows 上 `install` 明确报"暂不支持"。

---

## 9. 分期

| 期 | 内容 | 估量 |
|---|---|---|
**P0** | root 大小写迁移；`internal/sessionindex`（schema/增量重建/查询）；`--search`；CLI 与索引测试 | ~500–600 行 |
**P1** | `--dream`（水位/预算/日志/提炼 prompt/`Remember`）；`--dry-run` | ~400 行 |
**P2** | `--dream install/uninstall/status`（PowerShell + VBS 隐藏 + 启动补做） | ~250 行 |
**P3** | TUI `/find`、`/dream`；命中片段 `↑↓` 选择并载入会话 | ~300 行 |
**P4** | gse 预分词 FTS 列；Pi 原生 jsonl 纳入；语义检索（`memory/embed` 混合排序） | ~500 行 |

**先做 P0 + P1**（手工跑一次做梦，看提炼质量），确认价值后再装计划任务 —— 否则是在
"每天 2 点跑一个还没调好的 prompt"上白烧 token。

---

## 10. 待拍板

1. **做梦范围**：只处理"有新增消息的会话"，还是也包含 ACP 会话（现在只有 1 个空库，可忽略）？
2. **提炼粒度**：只记「决策/偏好/踩坑」，还是连「项目技术栈/目录结构」也记？
3. **importance 默认值**：做梦写的默认 3、只有用户明说"记住"才 4–5 —— 同意吗？
4. **是否要 embedding**：要就得保证凌晨能联网；不要则纯关键词召回。
5. **是否产出"昨天日报"**（`%APPDATA%\acp-agent\dreams\YYYY-MM-DD.md`）：醒来先看一眼比翻 memory 直观，成本很低。

---

## 附：本文实测数据的复算方式

```bash
# 会话库规模（分区 = sha1(root)[:12]）
#   遍历 %APPDATA%\acp-agent\sessions\*\sessions.db，
#   对每个库执行 SELECT COUNT(*), SUM(bytes) FROM sessions
# 解码成本：sessiondb.Open(dir) → List(root, N) → LoadSession(id) 计时
# FTS5/trigram 探测：CREATE VIRTUAL TABLE t USING fts5(x, tokenize='trigram')
#   并读 PRAGMA compile_options 确认 ENABLE_FTS5
# root 大小写：SELECT root, COUNT(*), SUM(bytes) FROM sessions GROUP BY root
```

（探测脚本是一次性的，不在仓库里；`tmp/` 被 gitignore，且 `go test ./...` 会编译它，用完即删。）
