# 历史会话：检索（`--search`）与做梦（`--dream`）

> **状态：P0（检索）已实现，P1–P4 仍是设计稿。** 实现记录见 §11；开发顺序见 §9。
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
acp-agent --search "关键词" [--root <项目>] [--since 7d] [--search-role user] \
                          [--include-tools] [--search-limit N] [--search-hits N] \
                          [--search-sort time] [--search-json] [--search-rebuild]
acp-agent --reindex                 # 只同步索引后退出
acp-agent --dream [--since 24h|7d|--all] [--max-sessions N] [--max-tokens N] \
                  [--dry-run] [--dry-run] [--json] [--purge]
acp-agent --dream install [--at 02:00] [--root <项目>]
acp-agent --dream uninstall
acp-agent --dream status
```

实现位置：`cmd/acp-agent/searchcli.go`（已实现）/ `dreamcli.go`（待实现）。

命名上与设计稿的差异：`--role` 已被子代理占用（`--role worker`），所以过滤角色改叫
`--search-role`；`--limit` / `--hits` / `--json` / `--rebuild` 同理加 `search-` 前缀，
免得和将来的子命令抢名字。`--search` 在 `LoadConfig()` **之前**截获 —— 没配 API key 也能查历史。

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

| 期 | 内容 | 估量 | 状态 |
|---|---|---|---|
| **P0** | `internal/sessionindex`（schema/增量重建/查询）；`--search` / `--reindex`；索引与 CLI 测试 | ~500–600 行 | **已完成**（§11） |
**P1** | `--dream`（水位/预算/日志/提炼 prompt/`Remember`）；`--dry-run` | ~400 行 | 待做 |
**P2** | `--dream install/uninstall/status`（PowerShell + VBS 隐藏 + 启动补做） | ~250 行 | 待做 |
**P3** | TUI `/find`、`/dream`；命中片段 `↑↓` 选择并载入会话 | ~300 行 | 待做 |
**P4** | gse 预分词 FTS 列；Pi 原生 jsonl 纳入；语义检索（`memory/embed` 混合排序） | ~500 行 | 待做 |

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

---

## 11. 实现记录（P0，2026-12-14）

### 文件

| 文件 | 内容 |
|---|---|
`internal/sessionindex/sessionindex.go` | 索引库 schema、增量同步、查询、片段截取 |
`internal/sessionindex/sessionindex_test.go` | 7 个用例：主路径、增量、跳过、清理、工具输出、过滤、重建、FTS 元字符注入 |
`cmd/acp-agent/searchcli.go` | `--search` / `--reindex` 的解析、同步、打印、`--since` 解析 |
`cmd/acp-agent/searchcli_test.go` | `parseSince`、空结果提示、命中渲染（含工具结果标签与 `--session` 续聊提示） |
`cmd/acp-agent/main.go` | 新增 flag 与早退分支（在 `LoadConfig()` 之前） |

### 与设计稿的差异（6 处）

1. **root 迁移不写代码，用一次性脚本跑过了**：扫 333 个库、68 个分组就地改小写
   （`UPDATE sessions SET root=lower(root)`），0 条需要跨库搬迁 —— 因为目录名本来就是按
   归一化后的 root 算的（`sha1("e:\go\acp-agent")` = `c12325c3260e`，与现存分区目录一致）。
   代码里因此**没有**任何迁移/兼容逻辑。
2. **索引多了两列/一张表**：`sessions.lib`（分区目录名，用于按库做差集清理）、
   `libs(lib, fp)`（库级文件指纹）。
3. **库级指纹跳过**：只 stat `sessions.db` + `sessions.db-wal` 的 (size, mtime) 拼成指纹；
   没变就整库跳过。不这么做每次 `--search` 要 4.7 s（333 个库逐个打开），加了之后 **291 ms**。
   不能只看主库文件：WAL 模式下写入先落 `-wal`，主库在 checkpoint 前不动。
4. **FTS 召回要二次校验**：trigram 的 phrase 语义是「这些 3 字符窗口都出现」，**不要求连续**
   —— 实测查「共同关键字」会召回「共同关键字节流」。所以 FTS 粗筛后用
   `strings.Contains(lower(text), lower(query))` 再过一遍（`containsFold`）。
5. **`dropAll` 不能 `DELETE FROM msgs_fts`**：external content 表直接 DELETE 会报
   `cannot DELETE from contentless/external content fts5 table`，硬删还会把索引弄成
   `database disk image is malformed`。正确做法：只 `DELETE FROM msgs`（触发器连带删 fts），
   最后 `INSERT INTO msgs_fts(msgs_fts) VALUES('rebuild')` 兜底。
6. **flag 名字加 `search-` 前缀**：`--role` 已被子代理占用，所以是 `--search-role`；
   `--limit/--hits/--json/--rebuild` 同理（见 §4）。

### 实测（本机，333 个库 / 313 条会话）

```
首次全量建索引（--reindex）  36 s（解码 298 条会话）
增量同步（全部指纹命中）      291 ms
FTS 查询（3 字以上）          3–5 ms
LIKE 查询（2 字兜底）         51 ms
索引体积                     38.6 MB
```

### 已知限制

1. **工具输出默认不参与匹配**：索引里有（`kind='tool'`，截断 2 KB），但要 `--include-tools`
   或 `--search-role tool` 才匹配。想搜报错原文时必须显式打开。
2. **assistant 正文截断 8 KB**：超长回复的后半段搜不到（索引体积的折中）。
3. **2 字词走 LIKE 全表扫**（51 ms，可接受但不走索引）；P4 的 gse 预分词列才彻底解决。
4. **`--since` 用的是会话的 `updated_at`**，不是消息时间：一个老会话今天被续聊过，就会被
   算进 `--since 7d`。
5. **Pi 原生 jsonl（285 MB）未纳入**，见 P4。

---

## 12. 提供给模型的工具（`history_search` / `history_read`）

`acp-agent --search` 是给人用的；给模型的是同一份索引上的工具，实现在
`internal/history/tool.go`（单独成包：放 `internal/tools` 会形成
`tools → sessionindex → agent → tools` 的 import 环）。

### 12.1 语义与 CLI 的四处差异

| 维度 | CLI `--search` | 工具 `history_search` |
|---|---|---|
默认范围 | 所有项目 | **当前项目**（`scope=all` 才跨项目） |
当前会话 | 会命中 | **排除**（搜到自己的话既浪费 token 又容易自我循环） |
输出量 | 会话 + 3 条片段，无上限 | 会话 ≤5、片段 ≤2，总量压到 6 KB |
首次使用 | `--reindex` 同步建（36 s） | **后台建**，先回一句「索引还没建好」，下一次就能用 |

`Exclude` 是 `func() string` 而不是值：`/new` 之后会话 id 会变。`-p` / ACP 一次性
会话的 id 为空（没落盘），此时不排除任何东西 —— 你搜到的「上一轮已落盘的自己」
仍然有用。

### 12.2 接线

```
cmd/acp-agent/main.go  →  pkgagent.Config.Tools = []tools.Tool{ history.NewTool(...) }
                         （--disable-tools history_search / --no-builtin-tools 时为空）
pkg/agent/chat.go      →  base.Register + 对实现 Close() 的工具自动 AddCleanup
```

为什么由 cmd 构造：它需要 `DataDir()`（索引路径）与「当前会话 id」，这两样只有
cmd 知道；SDK 用户想用同一个工具，自己 `history.NewTool` 塞进 `Config.Tools` 即可。
`pkg/agent` 顺带加了一条通用规则：`Config.Tools` 里实现 `Close() error` 的工具会被
registry 的 cleanup 回收（索引库句柄、连接池都在这一类）。

### 12.3 无关键词：列会话与读原文（`history_read`）

单靠 `history_search` 做不了两件事，各补了一个口子：

| 缺口 | 口子 | 实现 |
|---|---|---|
| 不知道搜什么词，只想看看最近有哪些会话 | `history_search` 的 **`query` 留空** | `sessionindex.List(Query)`：只读 `sessions` 表，`ORDER BY updated_at DESC`，不走 FTS；`root`/`since`/`limit` 照旧，`Total` 是过滤后全量 |
| 片段不够，要看原文（尤其是会话最后一条总结） | 工具 **`history_read`** | `sessionindex.Read(ReadQuery)`：`msgs` 表走 `msgs_sid` 索引，`role` / `from`+`to`（闭区间，`to<=0` 不限）/ `tail`（最后 N 条，返回时翻回 idx 升序）/ `limit`（默认 20 上限 100）/ 每条截断 4KB |

`history_read` 与 `history_search` **共用同一个 `*Tool`**（同一份索引句柄 + 同一套增量同步），
所以 `--disable-tools history_search` 把两个一起关；两个工具都注册在同一处
（`cmd/acp-agent/main.go` 的 `historyTools` 与 `acp_sessions.go`）。
空结果与错 id 的区别：会话在索引里、只是区间内没消息 → 返回「没有符合条件的消息」；
会话根本不在索引里 → 报错（否则模型会以为这个会话是空的）。
输出上限：列表 6KB（与搜索一致）；读原文 8KB（超了从**开头**丢，tail 模式要的正是末尾）。

### 12.4 测试

`internal/history/tool_test.go`：跨会话命中、默认只用当前项目、`scope=all`
跨项目、排除当前会话、只剩被排除的会话时给「没有匹配」、工具输出不入索引（旧 `include_tools` 传了也不命中）、
参数校验（坏 since 两种模式都报；空 query = 列会话）、`sort=time` 按最近更新排、
空索引时后台建（不阻塞）并在第二轮可搜、`since` 解析、`history_read`（tail / role / 未知会话报错 / 缺 session_id）。
`internal/sessionindex/read_test.go`：`List`（时间倒序 / root / since / limit 与 Total）、
`Read`（tail 升序返回 / from-to 闭区间 / role / limit / 截断 / 空区间不报错 / 未知会话报错）。

真机验证（`-p` + `--permissions readonly`）：模型自主调用
`→ history_search query="worktree 隔离"` → `✓ 1.31s`，返回会话标题与命中数。
