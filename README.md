# acp-agent

**单文件、无 cgo、无 Node 的终端编码 agent**：Pi 风格的 agent loop + 完整工具集 + 进程内上下文压缩 + OpenAI 兼容 Provider + ACP 协议服务。

真正的差别在依赖：**Windows 上不需要 bash、不需要 coreutils、不需要 Node/Python**。`sh` 用 mvdan/sh 的纯 Go 解释器（PATH 里没有 coreutils 时还有内建命令顶上），`JS` 用 [moejs](https://github.com/MoeForge/moejs)（纯 Go JS 引擎）内嵌执行，上下文压缩的引擎也是同一个 moejs —— 没有一个环节要 fork 出外部运行时。

## 特点

### 内置 shell（`bash` 工具）

- **默认走 mvdan/sh 纯 Go 解释器**：`for`/`if`/`case`/`$(…)`/管道/重定向/函数/heredoc 都在进程内执行，只把真正的外部程序交给 `os/exec`。Windows 上不需要装 bash，也没有每次 `fork/exec bash.exe` 的启动开销。
- **PATH 里没有 coreutils 时自动回退到内建实现**：`ls cat head tail sleep pwd mkdir rm grep`。`grep` 是完整实现（`-i -v -n -c -l -L -o -q -w -x -F -E -r/-R -e`，退出码与 GNU 一致，上下文行同样用 `-` 分隔）；装了 Git Bash/MSYS2 的用户行为不变 —— 真程序优先，找不到才回退。
- **内建 `moejs` 命令**（shell 里执行 JS）：可以在管道里跑 JS 做纯计算，`cat x | moejs -e 'fs.readStdin().split("\n").length'`；纯 Windows 环境没有 node/python 也照样能算。
- **后台任务不必轮询**：`bash_output` 支持 `wait:"exit"` 直接等到命令结束、`wait:"output"` 等到有新输出、`cursor` 只取上次之后的新字节。

### 内置 JavaScript（`js` 工具）

- moejs 执行，零外部依赖：算数、JSON 变换、字符串/正则、日期换算。
- **只读文件系统**（`fs.readFileSync/readDir/stat/glob`）+ **同步 `fetch`**：出网受超时、单脚本 16 次请求、累计 8MB 预算约束，JS 堆另有 64MB 上限（超限被中断，不会把进程吃到 OOM）；非 GET/HEAD 只在 `permissions=auto` 下放行（否则等于绕开 bash 那条确认路径）。
- 最后一个表达式的值就是结果；`console.*` 输出会被收集并限流，不会刷爆上下文。
- 边界也写清楚：逐字符 JS 循环比 Go 慢两个数量级（实测 0.84MB 文本 447ms vs ~1ms），大文本处理交给 `grep`/`read`。

### 上下文压缩在进程内完成

- 底座是 [`billion-context/kernel`](https://github.com/ranxianglei/billion-context/tree/master/kernel)：moejs 解释执行上游 JS，无 Node、无 cgo、可静态编译；tier 1/2/3 分块、`<acp>` 引用标签、BM25 检索都来自上游。
- 何时压、压哪一段由 kernel 的 nudge 给出，压缩事件实时上报；`context_check/apply/search/decompress` 让模型自己决定摘要与检索，而不是由外部脚本代办。

### 与 Pi 对齐，可直接顶替运行时

- agent loop、工具契约、会话 entry 树、`-p --mode json` 事件流、`--list-models` 都对得上 Pi，Multica 这类编排器按「Pi 协议族」接入即可，不需要改协议。
- **常驻 `--mode rpc`**：模型目录探测（`get_state` / `get_available_models`）+ 任务内的**插话（steering）**（`prompt` / `steer` / `queue_update` / `agent_settled`），版本自报 1.4.0 就为了过上游这道能力门。
- **按智能体下发的 skills 与 MCP 直接用**：`{workDir}/.pi/skills`、`--skill <SKILL.md>` 白名单、`--extension` 里的受管 MCP、`~/.pi/agent/mcp.json`、`{workDir}/.pi/mcp.json`，以及 custom_env 里的 `ACP_AGENT_MCP_CONFIG` / `ACP_AGENT_MCP_JSON`。
- 其余差异都写在 `docs/` 里，不藏在实现里。

### 跨会话的持久记忆

- **`memory` 工具**（`remember` / `recall` / `search` / `link` / `show` / `forget` / `status`）：SQLite 四图知识库（temporal / entity / causal / semantic）+ 意图自适应召回 + 重要性衰减 + 自动裁剪。引擎取自 [mnemon](https://github.com/mnemon-dev/mnemon)（Apache-2.0，来源与改动清单 + 许可正文见 [internal/memory/README.md](internal/memory/README.md)），**纯 Go 无 cgo**（`modernc.org/sqlite`）。
- 默认落地在 `%AppData%\acp-agent\memory\mnemon.db`，**不配嵌入端点就没有任何网络请求**；`ACP_AGENT_MEMORY=off` 整体关掉。
- **自动召回**：每次新输入时宿主代查一次库（最多 5 条、整体截到 1500 字符），包成 `<memory_context>` 拼进 system prompt 末尾；同一 run 的多轮工具调用复用这一次结果。`ACP_AGENT_AUTO_RECALL=off` 只关自动注入，`memory` 工具照旧可用（见 `internal/agent` 的 `Options.AutoRecall`）。
- 怎么用写在**内嵌技能**里（`internal/skills/builtin/memory/SKILL.md`、`builtin/acp-agent/SKILL.md`，`//go:embed` 编进二进制）：只在命中描述时才加载，不占常驻 prompt；同名磁盘技能自动压过它。后者是这个智能体自己的说明书（工具清单、权限三档、`config.json` 常用键、技能发现顺序）。

### 其它

- **权限三档**（`ask`/`auto`/`readonly`）+ 路径锁定 + 危险命令拦截；MCP 远程工具与内建工具共用同一套门禁。
- **ACP v1 服务端**（Zed 等）+ 子代理用 ACP 拉起自身，子代理的工具确认回传主进程裁决。
- **TUI**：块视图、思考折叠、粘贴折叠、输入历史、鼠标拖选即复制、不占 alt-screen。

## 快速开始

```bash
export DEEPSEEK_API_KEY=sk-...        # 或 OPENAI_API_KEY / MOONSHOT_API_KEY …
task build                            # → bin/acp-agent（轻量版，约 20MB）

acp-agent                             # 交互式界面（Bubble Tea）
acp-agent -p "把 go.mod 的 Go 版本升到 1.28 并跑测试"   # 一次性执行
acp-agent --acp                       # 作为 ACP agent 服务（stdio JSON-RPC，供 Zed 等）
acp-agent -p --mode json              # Pi 兼容：prompt 读 stdin，stdout 逐行 JSON 事件（供 Multica 等编排器）
acp-agent --list-models               # 模型目录（Pi 兼容，编排列出 --model 可选值）
acp-agent --provider ollama --model qwen3-coder
acp-agent -c                          # 续接当前目录最近一次会话
acp-agent -r                          # 列出本项目的会话，选一个继续
acp-agent -endpoints                  # 内置端点与定价
acp-agent -mcp-status                 # 连 MCP server 并列出工具
```

配置优先级 **flag > 环境变量 > `config.json` > 内置默认**；配置文件在 `%AppData%\acp-agent\config.json`（Linux/macOS：`~/.config/acp-agent/config.json`），字段与全部 flag 见 [docs/cli.md](docs/cli.md)。

## 交互界面

- 提/答分块；**思考块可折叠**（`Ctrl-T` 或点它），思考一结束（正文/工具开始）就自动收起 —— 长轮次里不让几千字思考把正文顶出屏幕。
- **多行/超长粘贴自动折叠**成 `[txt×12行]` / `[txt×800字]` 占位符（输入框保持单行），提交时展开成原文；`Alt-Enter`（或 `Ctrl-Enter`）手动换行显示为 `⏎`。
- **鼠标左键拖选，松开即复制**（纯文本，不含思考/工具）。
- `↑/↓` 翻输入历史（纯内存；敲了内容再按 ↑ 优先找同前缀的命令）；`Ctrl-↑/↓` 在问答间跳转；`PgUp/PgDn`/滚轮滚动。
- 顶部常驻「模型 / ctx 占用百分比 / 权限 / 工作目录」，右下角显示 `● 运行中 12s`。
- 不占 alt-screen：`/freeze` 把当前全文写进终端 scrollback，之后可用终端原生滚动/搜索回看。
- `-c` / `-r`（或 `--session <文件>`）启动即回放历史（最近 160 段，旧思考默认收起）；
  `-r` 不带值会列出本项目的会话（时间 / 消息数 / 首条提问），敲编号选。
- 正文边流边渲染 Markdown（代码围栏内不误判格式）；非 TTY / `--no-color` 退化为去标记纯文本。

斜杠命令：`/help /new /compact /context /model /tools /cost /save /session /init /mouse /freeze /exit`。

## 关键行为

- `-p` 模式：**stdout 只有最终结果**，工具调用与用量日志走 stderr，可直接管道。
- 权限三档：`ask`（默认，改动前问）、`auto`、`readonly`（拒绝一切改动）。
- 会话自动落盘为 SQLite（每项目一个 `sessions.db`，按工作目录分区 `sessions/<sha1(root)[:12]>/`，一会话一行）；`-c` 只接本项目最近一次，`-r` 从本项目的历史里挑。旧的 JSONL 会话会在首次打开时自动导入。
- 上下文压缩由 kernel 驱动（何时压、压哪一段由它的 nudge 给出），压缩事件实时上报。
- **MCP**：自动加载 `~/.pi/agent/mcp.json`、工作目录与配置目录下的 `.mcp.json`（后者覆盖同名 server）、工作目录的 `.pi/mcp.json`，也可 `--mcp-config <文件>`（或 `ACP_AGENT_MCP_CONFIG`）/ `--mcp-json <JSON>`（后者是叠加）；远程工具名为 `mcp__<server>__<tool>`，与内建工具共用一套权限门禁。
- **子代理**：`delegate` 用 ACP 拉起自身（自动加 `--permissions ask --disable-tools delegate --no-mcp`），子代理的工具确认回传主进程裁决；主视图只回显启动/失败/结束（一次运行两行），过程汇总在底部**活动栏**（一行原地刷新），逐条明细看 `/subagents`（默认不砸齿轮、不刷屏）。
- 工具集：`read` `write` `edit` `ls` `glob` `grep`、`bash`/`bash_output`/`bash_kill`、`js`、`skill`、`web_search`/`web_fetch`、`parallel`、`todo`、`delegate`，以及压缩用的 `context_check`/`context_apply`/`context_search`/`context_decompress`。`bash`/`js` 的内置引擎见上方「特点」。

## 作为库使用

模块外直接 import `pkg/agent`（门面：接线、默认值、生命周期）与 `pkg/provider`（多模型客户端）：

```go
import "github.com/leijux/acp-agent/pkg/agent"

c, err := agent.New(agent.Config{Name: "deepseek", WorkDir: "."}) // key 取 DEEPSEEK_API_KEY
if err != nil { return err }
defer c.Close()                                            // 必调：回收后台 bash/子代理
out, err := c.Ask(ctx, "解释 internal/kernel 的压缩算法")
```

要点：默认 `Permission=readonly`（SDK 不假设有人盯终端）、自动压缩开、`delegate` 关（要开就在
`ToolOptions.Subagent` 里给 runner）。自定义工具、自定义 Provider、流式回调（`Hub`）与逐事件转发
（`OnEvent`/`On`）都留了口子；`Agent() / Session() / Registry()` 是下钻逃生口。
`cmd/acp-agent` 自己也走 `pkg/agent`，两边只有一套接线。

只要多模型客户端：

```go
cl, err := provider.New(provider.Options{Name: "moonshot"})
msg, err := cl.Complete(ctx, agent.Request{ /* 复用同一套消息类型 */ })
```

内核可直接用（加载 400KB 的压缩引擎）：

```go
k, _ := kernel.New()
sess, _ := k.NewSession(kernel.Config{ModelContextLimit: 200_000})
res, _ := sess.Turn(history, promptTokens)   // → res.Messages（已打 <acp> 标签）、res.Nudge
r := res.Nudge.CompressibleRanges[0]         // 推荐的压缩区间（已排除活跃块/受保护内容）
sess.ApplyCompression([]kernel.Range{{StartRef: r.StartRef, EndRef: r.EndRef, Topic: "…", Summary: "…"}})
sess.Persist(ctx, store, "user-42")          // store: NewFileStore(dir) / NewMemoryStore() / 自写 4 个方法
```

## 验证

```bash
task check          # 格式 + vet + 全量测试
task test:race      # 竞态检测
task verify:kernel  # 全链路验证（内嵌 bundle 走一遍 Turn/Compress/Search，并打印与 Node 比对的 hash）
```

同一 workload 下 `messagesHash` / `blockNoTimeHash` 与 Node **逐字节一致**（`6a8561416f02cde1` / `0cbd1741d253e587`）。

## 已知限制

1. **中文分词精度依赖构建 tag**。引擎自带 `Intl.Segmenter`（UAX#29、无词典：汉字逐字成段），默认路径就用它。`task build:full`（`-tags "segmenter ne"`，发布矩阵用它）换成真词典 gse，中文 BM25 召回更准。`ne` 不能漏，否则 gse 自带的 31MB 词典会被链进来（20MB → 52MB）。只影响中文 BM25 召回，不影响压缩结果的正确性。
2. **`processTurn` 仍随消息数超线性增长**（上游算法要求全量历史）：实测 200 条约 16ms、800 条约 64ms（moejs，同一台机器；换引擎前分别是 68ms / 727ms）。对策不变：把活跃消息控制在 200–300 条并及时压缩。
3. **首次 `NewSession` 要 ~100ms**（编译 400KB bundle + 初始化；之后每个会话 ~1–3ms）。CLI 只在启动时付一次；长驻进程可按工作目录复用 `Kernel`。

细节见 [docs/kernel.md](docs/kernel.md)。

## 目录

```
internal/kernel/    moejs 里的上下文引擎（Turn / ApplyCompression / Search / persist）
internal/agent/     Pi agent loop：entry 树会话、turn loop、压缩编排、事件
internal/tools/     Go 版 Pi 工具集（bash 内置解释器、并发调度、路径与命令策略）
internal/skills/    Agent Skills（.agents/skills）：发现、frontmatter 校验、prompt 注入（+ `builtin/` 内嵌技能）
internal/memory/    持久记忆引擎（四图 SQLite，来自 mnemon）+ 进程内门面（许可正文与来源在同目录 README/LICENSE）
internal/acp/       ACP v1：Agent 侧（stdio JSON-RPC）+ Client 侧子代理
internal/tui/       Bubble Tea 块视图（行 sink、布局/视口、拖选、自绘输入行）
internal/provider/  OpenAI 兼容流式客户端、SSE、重试、模型注册表（含峰谷定价）
internal/mcp/       MCP 客户端（官方 go-sdk，只用 tools 子集）
internal/web/       web_search / web_fetch 后端（duckduckgo/searxng/tavily/brave/exa）
internal/proc/      跨平台子进程树回收（Unix 进程组 / Windows Job Object）
pkg/agent/             给模块外的 SDK 门面：Config/New/Chat、权限、别名、Hub
pkg/provider/       可独立使用的多模型客户端门面（端点/模型表、Complete/Stream）
cmd/acp-agent/      可执行程序（TUI / -p / --acp / 子代理自举；接线走 pkg/agent）
cmd/verify-kernel/  全链路验证（内嵌 bundle + 与 Node 的 hash 比对）
```

仓库里的 `.md` 只放 `docs/`：kernel · tools · agent（Pi 语义对照）· skills · acp · mcp · cli · pkg（SDK）· history（会话检索与做梦）· subagent-scheduling（子代理调度，设计稿）。
