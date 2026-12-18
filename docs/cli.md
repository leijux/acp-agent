# cmd/acp-agent

一个可执行的终端编码 agent。三种入口共享同一套 `internal/agent` 会话与工具：

```
acp-agent                     交互式界面（Bubble Tea：流式渲染 + 斜杠命令）
acp-agent -p "任务"            非交互，stdout 只输出结果
acp-agent -p --mode json      Pi 兼容：stdout 逐行 JSON 事件（编排器驱动）
acp-agent --acp               ACP agent 服务（stdio JSON-RPC）
```

## 配置

优先级：**命令行 flag > 环境变量 > `config.json`**。

```bash
acp-agent -endpoints          # 列出内置端点与默认模型
```

配置文件位置（`ConfigPath()`）：`$XDG_CONFIG_HOME/acp-agent/config.json`，
Windows 为 `%AppData%\acp-agent\config.json`；`ACP_AGENT_CONFIG` 可指定其它路径。

```json
{
  "provider": "deepseek",
  "model": "deepseek-flash",
  "permissions": "ask",
  "maxTurns": 500,
  "temperature": 0.7,
  "thinkingLevel": "medium",
  "root": "D:/golang/acp-agent",
  "disableTools": ["web_search"]
}
```

| 配置项 | 环境变量 | 说明 |
|---|---|---|
| `provider` | `ACP_AGENT_PROVIDER` | 默认 `deepseek` |
| `model` | `ACP_AGENT_MODEL` | 缺省用端点默认模型 |
| `apiKey` | `DEEPSEEK_API_KEY` / `OPENAI_API_KEY` / … | 也可 `--api-key`；本地端点（localhost）允许为空 |
| `baseURL` | `ACP_AGENT_BASE_URL` | 覆盖端点 |
| `permissions` | `ACP_AGENT_PERMISSIONS` | `ask` / `auto` / `readonly` |
| `mcpConfig` | — | MCP 配置文件路径，或直接一段 JSON；不设则按默认位置查找（见 [mcp.md](mcp.md)） |
| `mcpJSON` | `ACP_AGENT_MCP_JSON` | 内联 MCP 配置，叠加在 `mcpConfig` 之上（同名 server 覆盖），便于临时注入 |
| `segmenter` | `ACP_AGENT_SEGMENTER` | 中文分词器：空/`gse`（默认，自带简体词表）/ `rune`（降级）；轻量构建里只有 `rune` |
| `segmenterExpand` | `ACP_AGENT_SEGMENTER_EXPAND` | gse 是否额外输出 CJK bigram，`on`（默认）/ `off`；关掉会丢跨词边界召回 |
| `root` | `ACP_AGENT_ROOT` | 工具可访问范围，默认 cwd，启动时转绝对路径；`permissions=auto` 下不生效（无边界） |
| `session` | `ACP_AGENT_SESSION` | 显式指定会话：会话 id 或旧版 `.jsonl` 路径；不设则按项目目录自动分配（见下） |
| `maxTurns` | `ACP_AGENT_MAX_TURNS` | 单次 `Run` 的 assistant 轮数上限，默认 500；写 `0` / 负数（或 `--max-turns -1`）= **不限制**（与上游 Pi 一致：它的 agent loop 本来就没有轮数上限） |
| `temperature` | `ACP_AGENT_TEMPERATURE` | 非法值静默忽略 |
| `thinkingLevel` | `ACP_AGENT_THINKING` | `off` / `minimal` / `low` / `medium`（默认）/ `high` / `max`；DeepSeek 侧 `off`→`thinking.type=disabled`、`minimal|low`→`effort=low`、`medium|high`→`effort=high`、`max`→`effort=max`；其他端点不注入该字段 |
| `disableTools` | — | 不注册的工具名数组 |
| `filterOutput` / `filterDirs` | — | 压缩 bash 输出（白名单命令 + 只在成功时）；`filterDirs` 是额外的 YAML 过滤器目录，同名覆盖内置。见 [tools.md](tools.md) |
| `noMCP` | — | `true` 时不连接任何 MCP server（子代理默认开启） |
| `subagent` | — | 子代理启动方式，见下表；缺省用自身 + `--acp` |
| `web` | `ACP_AGENT_WEB_SEARCH_PROVIDER` 等 | `web_search` / `web_fetch` 后端，见下 |
| — | `ACP_AGENT_DATA` | 数据目录（sessions 的父目录），默认同 `DataDir()` |
| — | `ACP_AGENT_API_KEY` | 兜底密钥，优先于端点自己的 `EnvKey` |

> 环境变量只在**对应 flag 未指定**时生效，它本身又会覆盖 `config.json` 里的值。

> `permissions=ask` 只在**交互式终端**里才会真的弹问句。ACP 模式（stdin 是
> JSON-RPC）和非 TTY 场景下不会去读 stdin：内置工具改为向客户端发
> `session/request_permission`，子代理的改动请求同样转给客户端，拿不到
> 交互通道时直接拒绝。

### web 后端

默认 DuckDuckGo，**不需要任何 key**：

```json
{
  "web": {
    "search": {
      "provider": "duckduckgo",
      "apiKey": "",
      "baseURL": "",
      "numResults": 5
    },
    "fetch": {
      "timeoutMs": 20000,
      "maxBytes": 5242880,
      "maxChars": 40000
    }
  }
}
```

| `search.provider` | 额外要求 |
|---|---|
| `duckduckgo`（默认） | 无。但国内网络需 `HTTPS_PROXY`，且易被限流 |
| `searxng` | `baseURL` 指向自建实例，且已开 `format=json` |
| `tavily` / `brave` / `exa` | `apiKey`（或 `TAVILY_API_KEY` / `BRAVE_API_KEY` / `EXA_API_KEY`） |
| `off` | 彻底关闭：两个工具会从注册表里摘掉（模型看不到） |

```bash
acp-agent --web-search tavily --web-search-key tvly-xxx -p "最新 Go 1.28 有什么变化"
acp-agent --no-web -p "离线看代码"                # 关掉 web
ACP_AGENT_WEB_SEARCH_PROVIDER=searxng \
  ACP_AGENT_WEB_SEARCH_BASE_URL=https://sx.example acp-agent
```

`--web-search` 只换 provider 名；`baseURL` 用 `web.search.baseURL`
或 `ACP_AGENT_WEB_SEARCH_BASE_URL` 配。代理走环境变量（Go 的默认 Transport
自动读 `HTTPS_PROXY`/`HTTP_PROXY`）。

### 子代理（`delegate` 工具）

`delegate` 默认**用 ACP 把本程序当作子代理拉起**（不是进程内调用），
而且**默认在后台跑**：工具立即返回 `jobId`，不阻塞这一轮；需要结论时用
`subagent_output` 取（`wait=exit` 等到结束），不要的用 `subagent_kill` 终止。
后台任务的生命周期不挂在某一轮上 —— Esc / 本轮结束不会杀掉它，只有
`subagent_kill`、会话关闭（`Registry.Close`）或进程退出才回收。

```json
{
  "subagent": {
    "command": "self",
    "model": "deepseek-flash",
    "permissions": "ask",
    "args": [],
    "env": []
  }
}
```

| 字段 | 说明 |
|---|---|
| `command` | `self`（默认）或任意 ACP agent 可执行文件，例如 `claude-code-acp` |
| `model` | 子代理模型；缺省用主会话模型 |
| `permissions` | 子代理权限档位；缺省 `ask`，让改动型工具上报回主进程裁决 |
| `args` | 追加在自动生成参数之后 |
| `env` | 追加环境变量 `KEY=VALUE` |
| `verbose` | `true` 时逐条回显子代理的工具调用（一行一个 `⚙`）；缺省只在活动栏与 `/subagents` 里看 |

自动附加的参数：`--acp --no-color --root <主 root> --permissions ask --disable-tools delegate --no-mcp`。
最后两项是关键：禁用 delegate 防无限递归，禁用 MCP 避免子代理背着主进程的远程工具。

```bash
acp-agent --no-subagent -p "..."        # 关掉 delegate（连带 subagent_output/kill）
acp-agent --subagent claude-code-acp    # 换成第三方 ACP agent
acp-agent --no-mcp -p "..."             # 自己不连 MCP
```

三个工具的参数：

| 工具 | 参数 | 行为 |
|---|---|---|
| `delegate` | `agent` / `task` / `tasks[]` / `wait` / `timeoutMs` | 默认后台起任务、立即返回 `jobId`；`wait=true` 退化成阻塞到全部结束 |
| `subagent_output` | `id` / `wait` / `timeoutMs` | 不给 `id` 列出全部任务；`wait=exit` 阻塞到结束（默认上限 120s，上限 300s）；**TUI 下改为转后台等待、结束时自动唤醒**（见 docs/tools.md 的 AwaitWakeUp）|
| `subagent_kill` | `id` / `all` | 终止任务（已结束的不会抱错）|

运行时它在工具块里的样子（交互界面与 `-p` 一致）：

```
→ delegate agent=worker task="用 read 看 README.md 前两行"
✓ delegate (1 块, 0.003s)        # 立刻返回：jobId=sub-1，本轮继续
  ↳ 子代理 worker 启动              # 下面这些行来自后台任务，随时可能插进来
    ! [worker] 警告文本（子代理 stderr，最多回显 24 行 / 单行 160 字符）
  ↳ 子代理 worker 完成 · 1 次工具 · 2.4s
    ⋯ README.md 的前两行只是一个一级标题…（结论预览，只取第一行）
```

底部还有一条**活动栏**（固定一行、原地刷新、不进滚动历史）：

```
⚙ 2 个子代理运行中 · sub-2 worker 12 步 3m20s（最近 edit internal/foo.go）· researcher 4 步 40s
```

顶部 `→`/`✓` 是主进程记的工具调用（后台模式下耗时只有几毫秒），`↳` 是子代理的
启动/结束/失败，`!` 是它的 stderr，随时出现（包括主代理已经空闲、等你输入的时候）。
子代理自己的完整回复不会往主视图里灌（那是给主模型看的），只保留一行结论预览；
完整结论存在任务里，用 `subagent_output` 取（不会因为“错过”而丢）。
交互界面下这些行进工具块（可滚动、可拖选复制）；`-p` / `--acp` 下走 stderr，因为
stdout 是“结果” —— 但那里只打启动/结束/失败，子代理的**每一次工具调用不再逐条打行**。

为什么要这样：worker 跑 40 步就是 40 行 `⚙`，主对话会被刷没（而且每插一行还会
把主代理正在流式输出的正文切成两块）。逐条明细改看两处：

| 看什么 | 怎么用 |
|---|---|
| 运行清单 | `/subagents`（运行中也能立即执行） |
| 某次运行的逐条明细 | `/subagents 3`（或 `#3`；落盘在同目录 `subagent-logs/`，进程退出后仍可翻） |
| 恢复逐条 `⚙` 回显 | `--verbose-subagents` / config `subagent.verbose` / `/subagents verbose on` |

交互模式下要留意一点：后台子代理的**权限请求**也会在主代理空闲时弹出
（它仍由主进程守卫裁决）——这是后台化的代价，否则子代理一旦需要确认就只能报错。
本轮取消（Esc）**不会**杀掉后台子代理：那是独立的生命周期，要停就用
`subagent_kill`（或关会话，会话关闭时统一 `KillAll`）。

## 会话存储（按项目目录分区，SQLite）

会话不是平铺的：`-c` 只接**当前项目**的会话，不会把 A 项目的对话接到 B 项目上。

存储已从「一会话一个 JSONL 文件」换成**一会话一行的 SQLite 库**（与上游
billion-context 的 `sessions/index.db` 同构）：

```
<DataDir>/sessions/
  0ecc49192a0b/                 # sha1(绝对工作目录)[:12]
    .cwd                        # 原始路径（给人看的反查表）
    sessions.db                 # 本项目所有会话（WAL）
  7683b2fedb4a/
    .cwd
    sessions.db
```

表 `sessions(id, root, title, messages, bytes, data, created_at, updated_at)`：
`data` 是会话的 JSONL 字节流（与文件格式完全一致，`agent.Session.Encode()`），
`title`/`messages`/`bytes` 是列表页要显示的物化列 —— 列 20 条会话不再需要
读 20 个文件并逐个解析。

- 分区键是 `root`（`--root` / `ACP_AGENT_ROOT` / 配置的 `root`，默认 cwd）的绝对路径；
  Windows 上大小写折叠，尾部斜杠会被归一。
- 用哈希而非路径本身做目录名：Windows 路径可能超 260 字符，也避免泄漏用户名。
- 升级兼容：老目录里的 `*.jsonl` 在第一次打开库时自动导入（导完改名为
  `*.migrated`）；升级前平铺在 `sessions/` 下的旧文件只在本项目还没有会话时接上。
- `--session <ref>` 显式指定时绕过上面的自动分配：`ref` 是会话 id（如
  `session-20261203-…`）或 `.jsonl` 路径（Pi 契约里的**活 transcript**：
  存在就先读进来（非 Pi 模式还会导一份到库里），跑完再把整份会话写回该文件 —— 编排器下一轮
  只认这个文件）。

```bash
acp-agent -c                   # 接本项目最近一次会话（交互界面与 -p 行为一致）
acp-agent -r                   # 列出本项目会话，敲编号选一个
acp-agent -r 2                 # 直接选第 2 条（1 = 最近）
acp-agent -r session-2026…     # 非数字 = 会话 id，等价 --session
acp-agent --session ./x.jsonl  # 文件即 transcript：读它，跑完也写回它
```

`-r` 与 `--session` 互斥（同时给报错）；给 `-r` 时 `-c` 被忽略（`-r` 更具体）。
列表最多 20 条（最近的），每条带时间、消息数、首条提问（都是表的列，不用解析会话体）；
库里的会话解不出来时就地提示并当作新会话跑，不会把整轮钉死在坏数据上。
裸 `-r` 需要交互终端（要从 stdin 读编号），`-p` / `--acp` / `--mode rpc` 下
只能给编号或 id。

## 四个模式

### 1. 交互界面（Bubble Tea）

只要 stdin 与 stdout 都是真终端，就进 Bubble Tea 块视图；任一被重定向时直接报错退出
—— 行式 REPL 已删，没有「看不见的界面」这个降级目标，脚本请用 `-p`。

界面布局：顶部固定行（模型/上下文/权限/工作目录）、中间视口、输入行、状态行。

- **块视图**：提问、回答、思考、工具调用各自成块，提问带 `▌ 你` 标签，块间空行分隔。
- **历史回放**：`-c` / `-r` / `--session` 接着旧会话时，启动就把已有对话重新画进界面
  （提问/思考/正文/工具调用/压缩标记/换模型），历史里的思考默认收起。
  只画最近 160 段（单块最多 24 行 / 4000 字），更早的用 `/session` 看文件；
  回放的是**完整活动分支**，被压缩掉的内容也会显示（压缩处有一行标记）。
- **`/reload`**：不退出进程重新加载 MCP 与技能（两者一起，不分开关）。MCP 会断开旧连接、
  按启动时同一套来源（`--mcp-config` / `--mcp-json` / 默认文件链 / `--extension`）重读配置并重连，
  旧工具先摘掉再注册（不留幽灵工具）；技能会重新发现 `.agents/skills`，系统提示里的名单
  下一次请求即生效，`skill` 工具跟着增删。
- **思考折叠**：思考块标题为 `▾ 思考 · N 行 · 1.2s`（折叠后箭头变 `▸`）；点击或 `Ctrl-T` 折叠/展开。
  思考一结束（正文或工具调用开始）就自动收起，只留标题行 —— 长轮次里思考常常
  几千字，等 turn 结束再收会把正文顶出屏幕。本轮内手动展开过的块，下一次思考
  结束时会重新收起（收的是「本轮 + 未折叠」的块，历史里的旧块不动）。
- **鼠标**：默认开启（`?1002h`/`?1006h`）。左键点块 = 折叠展开（仅思考块），
  滚轮 = 滚动 3 行。开着鼠标会抢终端拖选，复制要按 Shift；`/mouse off` 可关。
- **跳转**：`Ctrl-↑/↓` 在「上一条/下一条」提问或回答的锚点间跳，高亮 `◆` 标出目标
  并把视口定位到该条开头；到头不回绕。
- **滚动**：`PgUp/PgDn` 翻页，`↑/↓` 单行；贴底时新内容自动跟随，手动向上滚后
  不再抢滚动位置。
- **不用 alt-screen**：内容画在自维护视口里，退出后最后一屏仍在终端；
  `/freeze` 把全文一次性写进终端 scrollback（之后可用终端原生滚动/搜索，代价是
  那些行不再可折叠）。
- 输入行自绘：CJK/emoji 按**显示列**算，退格不会留半格残影；长行横向滚动保持
  光标可见；支持 `←/→ Home/End Delete Ctrl-A/E/U/K` 与括号粘贴。
- **多行 / 超长粘贴自动折叠**：输入框是单行，所以带换行的粘贴（含 Windows 的
  `\r\n`）会缩成 `[txt×12行]`、单行超过 300 字缩成 `[txt×800字]`，光标/退格/
  Delete/←→ 都把它当一个整体；提交时展开成原文。两个行数相同的粘贴会依次得到
  `[txt×2行]`、`[txt×2行·2]`，不会串。`Alt-Enter` / `Ctrl-Enter` 手打的换行在框里显示为 `⏎`，
  提交时仍然是真换行（多行提示）。终端不支持括号粘贴时，整段粘贴会变成
  一串「字符 + 回车」事件：界面按「几毫秒内连续到达」识别为同一次粘贴，
  换行先攒着（`\r\n` 只算一个），停止输入约 80ms 后同样折成 `[txt×N行]`，
  一条粘贴仍然只发一条消息。
- **拖选复制**：左键拖过文字反显高亮，松开即写剪贴板。
- **运行中也能发消息**：turn 跑到一半时提交的普通输入不进队列，而是作为
  steering 插话 —— 当前这轮工具调用结束后、下一次模型请求前进入上下文，界面会
  打一行「↳ 已插话」。想立刻停下仍然按 `Esc`。斜杠命令不能插话（它改的是会话/
  工具/模型状态），会攒到这一轮结束后执行，并提示「命令将在当前任务结束后执行」。
  例外是 `/await`：它只看/停宿主侧的唤醒，运行中反而最需要，所以立即执行。

- `Esc` 中断当前 turn（空闲时清空输入）；`Ctrl-C` 先清输入、空输入时退出；
  `Ctrl-D` 退出；`Alt-Enter` 插入换行。

  `Ctrl-Enter` 也能换行。用的是 bubbletea v2 的修饰位（`Key{Code, Text, Mod}`）：
  支持增强键盘的终端会直接上报 `Enter + Ctrl`；不支持的老终端把 Ctrl-Enter 与
  Enter 发成同一个 `\r`，这时退化成 `Ctrl-J`（LF）也能换行。若两者都不行
  （终端既不报修饰键、也不发 LF），**用 `Alt-Enter`**，它在所有平台都能区分。
- 权限询问（`ask` 模式）在输入行上方以 `允许执行 xxx？[y/a/n/d]` 出现，
  Esc 等于「否」，与 turn 循环在同一界面里，不会丢按。

#### Markdown 渲染

渲染器在 `cmd/acp-agent/markdown.go`，**不是**先收完再渲，而是每个 chunk 追加到行缓冲，
遇到 `\n` 就渲染整行——因此 `**粗` / `体**` 被拆到两个 chunk 也能正确出粗体。

| Markdown | 终端效果 |
|---|---|
| `# 标题` / `### 标题` | 粗体（H1/H2 青色） |
| `**粗体**` `*斜体*` `~~删除~~` | 加粗 / 斜体 / 删除线 |
| `` `code` `` | 黄色；外层反引号去掉 |
| `[文本](url)` | 文本蓝色 + 暗色 `(url)` |
| `- item` / `1. item` | `• item` / `1. item`，保留缩进层级 |
| `> 引用` | 暗色 `│ ` 前缀 |
| ```` ```go ```` 围栏 | 内容缩进 2 格变暗，顶部标 `── go ──`；围栏内**不再解析** `*`/`_` |
| `---` | 暗色横线 |
| `\| a \| b \|` 表格 | 完整边框（`┌┬┐ ├┼┤ └┴┘`）＋ `│` 分列、表头加粗、自动列宽（CJK/emoji 算 2 列）、超宽按终端宽度截断为 `…`、`---` 分隔行不输出 |

细节：

- 代码围栏是**跨 chunk 状态机**，`` ``` `` 本身不输出；围栏内 `func f(*int)` 里的 `*` 不会被当成斜体。
- 超过 400 字符仍未遇到换行的段落会先原样刷出，避免「整段一行」的模型输出看起来卡住（表格行除外，
  半张表提前吐出会打乱排版）。
- 表格是**块级缓冲**：连续以 `|` 开头的行先攒着，遇到非表格行或 turn 结束才排版。
  列宽靠 `displayWidth`（CJK/全角/emoji 算 2 列）自己算，单元格走行内解析（`` `code` ``、`**粗**`）。
  `:--` / `:--:` / `--:` 控制左/中/右对齐；没有分隔行时把首行当表头。
- 表格不会被终端折行打断：宽度取自 `x/term.GetSize`，放不下就削最宽列（下限 6 列，内容超长补 `…`）；
  窄到连最小列宽都摆不下时退回原样输出（不画一张会折行的破表）。
- 每轮 turn 结束 `resetMarkdown()` 清掉未闭合的围栏与未落盘的表格，不会污染下一轮。
- 非 TTY（管道/重定向）或 `--no-color` 时自动退化为去标记的纯文本，仍保留 `•`、缩进和 `(url)`；
  表格也**不做排版重排**，原样输出——否则 `-p` 的 stdout 会被对齐空格塞满，不好被别的程序消费。
- `-p` 模式不渲染 Markdown：stdout 是给程序读的。

命令：`/help`、`/new`、`/compact`、`/context`、`/await [cancel]`、`/model [id]`、
`/tools`、`/cost`、`/save [path]`、`/session`、`/init`、`/mouse [on|off]`、`/freeze`、
`/reload`、`/exit`。

### `/save`：导出成 Markdown

`/save` 把**当前会话**写成一份 Markdown 存档（不是存库 —— 会话每轮已经自动落库，
这个命令是给人看的导出）：

```bash
/save                     # 写到 <工作目录>/session-<id>.md
/save notes.md            # 相对路径按工作目录解析，没有后缀自动补 .md
/save D:\share\会话.md     # 绝对路径原样用
```

文件首部是元信息（会话 id、导出时间、工作目录、模型、消息条数），正文按消息类型
分节：`## 用户` / `## 助手` / `### 工具结果：<name>`（失败会标「（失败）」）/
`### shell`（含命令与输出）/ `## 压缩摘要` / `## 分支摘要`。工具输出用代码块包，
内容里带 ``` 时围栏会自动加长。宿主注入的内部上下文（system prompt、记忆召回、
压缩提示）不进导出。

### 2. `-p` 模式（脚本/管道）

```bash
acp-agent -p "跑测试并修好失败的那两个" > result.txt
echo "解释这段代码" | acp-agent -p -   # 从 stdin 读 prompt
```

**stdout 只放最终结果**，工具调用与用量统计全部走 stderr。这样
`$(acp-agent -p …)` 拿到的就是干净的答案。实现上 `terminal.quiet` 关掉了
流式正文的重复输出（`runOnce` 结束时统一打印一次）。

### 3. `--acp` 模式

stdout 只走协议帧。permissions 映射到 `acp.PermissionAllowAll / Ask / ReadOnly`。
工具执行复用同一个 `tools.Registry`，因此 concurrency-safe 的工具仍然并行。

### 4. Pi 兼容模式（编排器驱动）

有些编排器（例如 Multica 的自托管守护进程）不实现自己的运行时协议，而是按 Pi CLI
的既有契约驱动本机工具。我们用同一套 argv 伪装成 `pi`：

```bash
# 编排器实际发的形状：-p 是无值开关，prompt 走 stdin
echo "把 go.mod 的 Go 版本升到 1.28" \
  | acp-agent -p --mode json --session /tmp/s.jsonl \
              --model deepseek/deepseek-flash --thinking high
```

另有一条常驻的 `--mode rpc`（探测 + steering），见下表以及下面的「事件与 steering」。

| 行为 | 说明 |
|---|---|
| `-p` / `--print` | 无值开关：后面紧跟**已知 flag**（或没有参数）时按「从 stdin 读 prompt」处理，等价 `-p -`；手打 `-p "任务"`、以及以 `-` 开头的 prompt（如 markdown 列表）原样当值 |
| `--mode json` | stdout 只输出事件流（`terminal.quiet` 强制打开，人读日志全走 stderr）；**必须同时给 `-p`**，否则直接报错——不然会掉进交互界面，两种输出撞在同一个 stdout 上 |
| `--session <路径>` | 原样复用：文件已存在（哪怕是空文件，编排器冷启动会先建）就加载，运行完写回同一路径。**Pi 模式下它就是会话的唯一存储**：不再往 SQLite 库写副本（因此也不进 `-r` 列表）；TUI/CLI 显式 `--session` 仍然入库 |
| `--model <provider>/<id>` | 目录里的选择器，前缀是已知端点时自动拆成 provider + model；**但只在没指定 provider（或前缀就是当前 provider）时才拆** —— `openrouter` 的模型 ID 天生带斜杠（`openai/gpt-5`），无脑拆会静默换端点、换计费 |
| `--thinking <level>` | 同 `--thinking` |
| `--skill <path>` | 显式加载这几份技能（可重复；值可指 SKILL.md 或目录）。Multica MUL-8421 起就这么下发 per-agent 技能（Pi 1.x 不信任项目目录，所以不再靠 `.pi/skills` 目录发现）。**给了 `--skill` 后不再扫 `.pi/skills`**，`.agents/skills` 照旧 |
| `--extension <file>` | 从扩展文件里的 `JSON.parse("…")` 取 MCP server，叠加到已读到的 MCP 配置上。两种形状都收：`{"mcpServers":{…}}` 与**裸 map** `{"<name>":{…}}`（Multica MUL-7812 生成的 `mcp-extension.mjs` 是后者）；脚本里有多处 `JSON.parse` 会逐个试，取第一份能用的；找不到会打一行警告。坏条目逐个跳过，不拖垮运行 |
| `--no-session` / `--no-context-files` | 不读也不写会话（库） / 不注入 `AGENTS.md` 等上下文文件 |
| `--no-mentions` | 不展开提示词里的 `@文件` / `@文件夹`（默认展开；贴邮件或含 `@` 的代码时用）。语义与预算见 [mentions.md](mentions.md) |
| `--filter-output` | 压缩 `bash` 输出：`go test` 成功时只留 `260 passed, 0 failed`，`go build` 是 `ok (compiled)`，`git status` 用 porcelain + 状态计数。**只在退出码 0 时压缩**（失败给原文），原文落临时文件并给出路径。默认关：它可能改变实际执行的命令（`go test` → `go test -json`）。实现、白名单与坑见 [tools.md](tools.md) |
| `--no-skills` | 不加载 `.agents/skills`（技能发现见 [skills.md](skills.md)） |
| `--no-pi-skills` | 不读 Pi 私有技能目录（`<root>/.pi/skills`、`~/.pi/agent/skills`）。**默认读**：Multica 按这个布局给每个智能体下发不同技能，且同名时压过 `.agents/skills` |
| `--no-builtin-skills` | 不加载编译进二进制的内嵌技能（当前只有 `memory` 的用法说明）。磁盘技能照常发现，也照样能压过内置版本（见 [skills.md](skills.md) §12） |
| `--no-prompt-templates` | 接受但忽略（无 prompt 模板机制） |
| `--list-models` | 打印 `provider  model  context  max-output` 表格后退出 |
| `models [--json]` | 打印 `{"models":[{provider,id,selector,…}]}` 后退出 |
| `--mode rpc` | **常驻 JSON-RPC**（stdin 一行命令、stdout 一行 JSON），同一个模式承担两件事：① 探测：`get_state` / `get_available_models`（Multica 用它拿 `reasoning` / `thinkingLevelMap`，决定 UI 要不要显示思考档位）；② 任务执行 + steering：`prompt` 投递任务、`steer` 运行中插话、事件流与 `--mode json` 相同、收尾补一条 `agent_settled`。不需要 `-p`、探测路径也不需要 API key；未知命令回 `success:false`，stdin EOF 时探测直接退、任务则等这一轮跑完 |

事件流的类型与字段就是 Pi 的那一套（`internal/agent/events.go` 的事件名本来就是照它抄的）：

```jsonc
{"type":"agent_start"}
{"type":"turn_start","turn":0}
{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"改"}}
{"type":"message_update","assistantMessageEvent":{"type":"thinking_delta","delta":"先看"}}
{"type":"tool_execution_start","toolCallId":"c1","toolName":"read","args":{"path":"a.txt"}}
{"type":"tool_execution_end","toolCallId":"c1","toolName":"read","result":"…","isError":false}
{"type":"turn_end","message":{"role":"assistant","model":"deepseek-flash",\
  "usage":{"input":10,"output":5,"cacheRead":0,"cacheWrite":0,"totalTokens":15},\
  "stopReason":"toolUse"}}
{"type":"agent_end","messages":[…]}
```

约定：

- **最终结果靠拼 `text_delta`**，不另发一份全文；`turn_end` 的 `usage` 就是这一轮的 token 用量。
- `turn_end` / `agent_end` 里最后一条 assistant 的 `stopReason=error` 表示 provider 失败；
  进程退出码同时是非 0（除 `stopReason` 外还带 `errorMessage`）。失败轮次没有正常的
  `turn_end`（agent 直接跳到 `agent_end`），所以这里会**补发一条** `turn_end`；正常轮次不补，
  否则调用方会把 usage 算两遍。
- 事件流里的 `error` 只代表**致命失败**。非致命告警（自动压缩失败等）只写 stderr——
  它们会被调用方当成整轮失败，而 run 其实还会继续。
- 事件之间不插入任何非 JSON 行（web 后端降级、权限拒绝提示这类人读内容全部改走
  stderr）；写管道断了就静默丢弃，不打断 agent；除管道关闭外的写失败（磁盘满、
  stdout 出错）会记下首个错误并在收尾时变成**非 0 退出码**——否则调用方只看到半截
  事件流却以为成功。
- 权限：`--mode json` 下把默认的 `ask` 提成 `auto`（没人能回答询问，`ask` 会把所有改动型
  工具直接拒掉）；显式 `readonly` 保留。
- `--session` 指向的文件如果解析不了（半截写入、占位符、别家格式），会备份成
  `<path>.corrupt-<时间戳>` 后当新会话跑，结果写回同一路径——下一轮仍能 resume，
  不会因为一个坏文件把这个任务永久钉死。

#### 常驻 RPC（`--mode rpc`）与 steering

同一个模式承担两件事，靠「有没有收到 `prompt`」自然分流：

```jsonc
// 探测（不需要 API key）：
{"id":"multica-state","type":"get_state"}
{"id":"multica-models","type":"get_available_models"}

// 任务 + 插话（事件流与 --mode json 完全相同）：
{"id":"initial-prompt","type":"prompt","message":"把 README 改一下"}
{"id":"steer-1","type":"steer","message":"顺便跑一下测试"}
```

| 命令 | 我们的行为 |
|---|---|
| `get_state` | 回报当前 `provider/id` + `reasoning`/`thinkingLevelMap` + `thinkingLevel`（对应 `--version` 之外的另一个“默认模型”信号） |
| `get_available_models` | 与 `--list-models` 同源的目录，带 `reasoning`（取 `SupportsThinking`） |
| `prompt` | 开一轮；**回 `disposition:"queued"`**。回 `handled` 会被调用方当成「整轮已结束」，它会立刻关 stdin 并停掉 supplement（steering 就送不进来了） |
| `steer` | `agent.Steer()` 排进当前轮；回 `queued` + 一条 `queue_update` 快照 |
| 其它 | `success:false` + `error`，进程继续 |

steering 的**送达凭证**：插话在「本轮 assistant 结束、下一轮开始」时真正进入上下文，
所以我们在那一瞬（`turn_start`）补一条 `role=user`、正文完全一致的 `message_start`。
调用方就是拿「精确文本匹配」当收据的——只回 `queued` 不算数。收尾必须补
`agent_settled`，否则整轮会被判成 `pi RPC exited before agent_settled`。

> 因为版本自报 1.4.0，Multica 对**带 issue 的任务**会直接走 `--mode rpc`（不再是
> `-p --mode json`）；无 issue 的 chat 任务仍然走 json。两条路径共用同一个
> `app.runOnce`，所以工具/MCP/会话/压缩的行为一致。

Multica 侧接入（守护进程不认识新二进制名）：运行时页面 → 该电脑 → **添加自定义运行时** →
协议族选 **Pi**，命令填 `acp-agent` 的绝对路径；或直接 `MULTICA_PI_PATH=<路径>`。两种都能用，
区别只在版本门：

| 接入方式 | `BuiltinRuntime` | 上游的版本门 |
|---|---|---|
| 添加自定义运行时（协议族 Pi） | false | MCP / steering 的检查都不做（`--version` 只用于展示） |
| `MULTICA_PI_PATH=<路径>` | true | 按内置运行时处理：受管 MCP 要求 **≥0.99.0**；task supplement（steering）要求 **≥1.4.0**，过线后**每一次 issue 任务的 argv 都会换成 `--mode rpc`**（不再是 `-p --mode json`） |

所以我们的 `--version` 输出形如 `1.4.0+v1.4.0-3-gabc123-dirty`（源码里的
`defaultVersion` 是能力级别，后面跟 git 描述当构建标识；编排器的正则只吃到
第一个 semver）。这个数字是**能力声明**而不是发布号：

- ≥0.99.0 → 才能拿到受管 MCP（否则配了 MCP 的任务直接报 `pi MCP requires a newer version`）；
- ≥1.4.0 → 才会协商 steering；我们已经实现了那条 RPC 面（`prompt` / `steer` /
  `agent_settled`），所以可以把 issue 任务交给 `--mode rpc`；
- 再高就没意义了——更高的门槛对应我们没实现的能力。

对应的回归测试：`cmd/acp-agent/version_test.go` 的 `TestDefaultVersionSatisfiesRuntimeGates`。

两边能对齐的按 agent 下发面只有两个，正好都是 workDir 和 custom_env：

| 面 | Multica 的行为 | 我们 |
|---|---|---|
| skills | 把该智能体绑定的技能写进 `{workDir}/.pi/skills/`，**并用 `--skill <SKILL.md>` 逐个显式列出**（MUL-8421）；brief 写进 `{workDir}/AGENTS.md` | **直接用**：收到 `--skill` 就以这份名单为准并关掉 `.pi/skills` 目录扫描；没收到时 `.pi/skills` 默认读且压过仓库的 `.agents/skills`；`AGENTS.md` 照旧读 |
| MCP | pi 家族**不**下发（官方矩阵里 Pi/omp 的 Multica-managed MCP 就是 `—`）；`mcp_config` 到不了命令行 | 两条路：① 读 Pi 原生文件 `~/.pi/agent/mcp.json` / `{workDir}/.pi/mcp.json`；② per-agent 用 custom_env 指一份配置：`ACP_AGENT_MCP_CONFIG=<路径>`（语义同 `--mcp-config`）或 `ACP_AGENT_MCP_JSON={...}` |

`~/.pi/agent/mcp.json` 的格式与 `.mcp.json` 完全一致（`mcpServers` + `command`/`args`/`url`/`headers`/`timeout`），
所以和真 Pi 共用一份配置即可；见 [mcp.md](mcp.md)。

从 `--extension` 拿到的 server 还会过一遍我们自己的校验，两类会**跳过并警告**：
传输写 `type:"sse"`（我们只走 stdio / streamable-http），以及名字带 `.` `:` 之类字符的
（本程序只收 `[A-Za-z0-9_-]`）。其余条目照常接上。

## 权限模型

`internal/tools` 用 `Mutation` 接口区分「只读」与「改动型」工具，另用
`PermissionMutation` 区分「调度上可并行、但权限上算改动」的工具（`bash` 就是）：

| 模式 | 只读工具 | 改动工具（write/edit/bash/patch…） | `--root` 边界 |
|---|---|---|---|
| `ask`（默认） | 直接执行 | 先问：`y` 一次 / `a` 本会话内总是允许 / `N`（默认）/ `d` 本会话内永不 | 强制 |
| `auto` | 直接执行 | 直接执行 | **不限制**（可读写 root 外的绝对路径，也能把 bash 的 `cwd` 切出去） |
| `readonly` | 直接执行 | 立即拒绝——**不是**提示后继续，而是把拒绝作为 `IsError` 结果交给模型 | 强制 |

注意 `bash` 必须算改动型：它只声明了 `ConcurrencySafe()==true`（让只读命令能并行），
若门禁只看 `Mutation.Mutates()`，`readonly` 下 `bash: rm -rf` / `python -c 'open(...,"w")'`
就绕过了只读限制。所以它额外实现 `PermissionMutates() == true`：
调度层仍可并行，权限层按改动型拦。回归测试：`TestReadonlyModeDeniesBash`。

`ask` 的决策按工具名缓存，`a`/`d` 对本进程内后续所有同名调用生效。
非 TTY（管道、CI）下 `ask` 仍会读 stdin；自动化场景请显式给 `auto` 或 `readonly`。

`auto` 下内置工具不再受 `--root` 约束（`tools.Options.AllowOutside`）：read/write/edit/
ls/glob/grep/js 的路径解析与 bash 的 `cwd` 都可以指向 root 外。守着 root 意义不大——
`bash` 的命令本身从来不受 Root 约束，只会逼模型绕道 shell。回归测试
`TestAutoModeIgnoresRoot`、`TestAllowOutside`。

注意子代理不受影响：它固定以 `--permissions ask` 启动（`subagent.go`），所以子代理里
仍然守 root。

拒绝的面板里会展示参数的键值摘要（`content` 等长字段截断），让你在被问之前
就知道要写什么。

## 装配顺序

```
LoadConfig → applyDefaults → 解析 key → buildProvider → newApp
newApp:
  tools.DefaultRegistry          16 个内置工具（read/write/edit/ls/glob/grep/
                                 bash/bash_output/bash_kill/todo/web_search/
                                 web_fetch/delegate/subagent_output/
                                 subagent_kill/parallel）
  wrapRegistry(guard)            包一层权限闸门，保留 Mutates()/ConcurrencySafe()
  agent.New(...)                 Session + Provider + Registry + Executor(并发 8)
```

`wrapRegistry` 用局部类型（而非匿名 struct）实现 `Mutates()`，因为匿名 struct 的
方法集不会从被嵌入的接口「提升」上来——那会让 `write` 被误判为可并发。

## 渲染细节

- `truncRunes` 按 **rune** 截断，避免把中文切成半个字符（早先按字节截断会显示 `图�…`）。
- `summarizeArgs` 对 map 迭代结果排序，保证同一调用每次打印一致。
- 颜色仅在 stdout 是 TTY 时启用；`--no-color` 或 `NO_COLOR=1` 强制关闭。

## 测试

`main_test.go` 用带 `httptest` 的假模型驱动真实链路：

| 测试 | 覆盖 |
|---|---|
| `TestEndToEnd_ToolLoop` | 模型发起 `read` → 工具执行 → 第二轮出结论；会话落盘/恢复；累计 usage 与轮数 |
| `TestReadOnly_BlocksWriteTool` | `readonly` 下 `write` 被拒、文件未落盘、拒绝信息回传给模型并继续 turn |
| `TestGuard_AlwaysAndNever` | `ask` 的 a/d 记忆与只读直通 |
| `TestWrapRegistry_PreservesMutationAndOrder` | 包装后 `Mutates()/ConcurrencySafe()` 仍正确 |
| `TestBuildProvider_DeepSeekDefaults` | key 缺失报错、默认模型与上下文窗口、未知 provider 列出可选项 |

```bash
go test ./cmd/acp-agent/ -race -v
```

本地手工验证时可以用 `httptest` 以外的独立假端点（构造 `data: {...}\n\n` 的 SSE，
最后补 `data: [DONE]`），再用 `--base-url http://127.0.0.1:PORT` 指过去。
