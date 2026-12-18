// Command acp-agent 是一个完整的终端编码 agent：
//
//	acp-agent                    交互式界面（Bubble Tea TUI）
//	acp-agent -r                 列出本项目的历史会话，选一个继续
//	acp-agent -p "修复 TestFoo"   非交互，流式输出到 stdout
//	acp-agent --acp              作为 ACP agent 服务（供 Zed 等编辑器调用）
//
// 配置优先级：命令行 flag > 环境变量 > ~/.config/acp-agent/config.json。
package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"
	"syscall"
	"time"

	xterm "golang.org/x/term"

	"github.com/leijux/acp-agent/internal/acp"
	"github.com/leijux/acp-agent/internal/agent"
	"github.com/leijux/acp-agent/internal/history"
	"github.com/leijux/acp-agent/internal/mcp"
	"github.com/leijux/acp-agent/internal/memory"
	"github.com/leijux/acp-agent/internal/provider"
	"github.com/leijux/acp-agent/internal/tools"
	"github.com/leijux/acp-agent/internal/tui"
	// 对外包名就是 agent；这里用别名避开 internal/agent。
	pkgagent "github.com/leijux/acp-agent/pkg/agent"
)

// errFlagsReported 表示解析失败已经打印过一行提示，main 不要再重复。
var errFlagsReported = errors.New("flag 解析失败（已报告）")

// defaultVersion 是未被 -X 注入时的值，同时充当「是否已注入」的哨兵。
//
// 版本串不只是给人看的：编排器（Multica 的 pi backend）会把它当 semver 解析
// （`v?(\d+)\.(\d+)\.(\d+)`）并套两道能力门：
//
//   - ≥ 0.99.0：才允许向 Pi 协议族下发受管 MCP（低于此会报
//     "pi MCP requires a newer version" 并让任务失败）；
//   - ≥ 1.4.0：才协商 task supplement（steering），argv 换成 `--mode rpc`。
//     我们已经实现了那条面（prompt / steer / agent_settled），所以可以越过。
//
// 不能再往上拍了：再高的门槛对应的是我们没实现的能力（比如 extension 弹窗、
// 压缩通知），1.4.x 是当前上限。改它之前先看 version_test.go 的
// TestDefaultVersionSatisfiesRuntimeGates。
const defaultVersion = "1.4.2"

// version 由构建时注入（-X main.version=...），这里是 go run/源码直用的默认值。
var version = defaultVersion

// resolveVersion 返回展示用版本号。task build / goreleaser 之类会注入 version;
// `go install ...@vX.Y.Z` 没有 -ldflags，此时回退到 build info 里的模块版本。
func resolveVersion() string {
	if version != defaultVersion {
		return version
	}
	if bi, ok := debug.ReadBuildInfo(); ok {
		if v := bi.Main.Version; v != "" && v != "(devel)" {
			return v
		}
	}
	return version
}

func main() {
	if err := run(); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return
		}
		if errors.Is(err, errFlagsReported) {
			os.Exit(1)
		}
		fmt.Fprintf(os.Stderr, "错误: %v\n", err)
		os.Exit(1)
	}
}

type flags struct {
	print          string
	provider       string
	model          string
	apiKey         string
	baseURL        string
	permissions    string
	root           string
	session        string
	cont           bool
	resume         string // -r 的选择器：编号（1 = 最近）或路径；空 = 列出本项目会话后选
	resumeSet      bool   // -r 是否被给出（裸 -r 与「没给」的值都是空串，靠它区分）
	maxTurns       int
	maxTurnsSet    bool // --max-turns 被显式给出（含 0 / 负数 = 不限制）
	thinking       string
	temperature    float64
	temperatureSet bool
	// mode 是输出模式："" 是人类交互，"json" 是 Pi 兼容的事件流（供编排器）。
	mode            string
	noSession       bool
	noContextFiles  bool
	noMentions      bool
	noSkills        bool
	noPiSkills      bool
	noBuiltinSkills bool
	// filterOutput 打开 bash 输出的压缩（见 internal/snip）。
	filterOutput bool
	// skillFiles 是 Pi 的 --skill（可重复）：调用方显式点名的 SKILL.md。
	// Multica MUL-8421 起用它下发 per-agent 技能（不再依赖项目目录里的 .pi/skills）。
	skillFiles []string
	// Pi 的 no-* 系列：我们没有这些资源可关，但编排器（Multica 等）会按 Pi 的
	// 参数原样传进来。不认的后果很严重 —— flag 解析失败会打印整段 usage，
	// 而调用方在 stdout 为空时会拿 stderr 当模型目录，于是 usage 的每一行都被
	// 切成 "acp-agent/[flags]" 这样的假模型（真实故障，见 #multica）。
	noPromptTemplates bool
	noThemes          bool
	noExtensions      bool
	noApprove         bool
	noTools           bool // 关闭全部工具（含 MCP）
	noBuiltinTools    bool // 关闭内建工具，保留 MCP
	// extensions 是 --extension/-e 给出的 Pi 扩展文件。我们不执行扩展 JS，只从
	// 文件里提取 mcpServers（某些编排器用它下发受管 MCP 配置）。
	extensions    []string
	acpMode       bool
	listEndpoints bool
	mcpStatus     bool
	showVersion   bool
	noColor       bool
	mcpConfig     string
	mcpJSON       string
	disableTools  string
	noSubagent    bool
	subagentCmd   string
	// role 是子代理角色（只由主进程传给子代理，不进 config.json）。
	role            string
	maxSubagents    int
	keepSubagents   bool
	// verboseSubagents 逐条回显子代理的工具调用（默认只在活动栏 / /subagents 里）。
	verboseSubagents bool
	// --search / --reindex：历史会话检索（见 docs/history.md）
	search        string
	searchSince   string
	searchRole    string
	searchTools   bool
	searchLimit   int
	searchHits    int
	searchSort    string
	searchJSON    bool
	searchRebuild bool
	reindex       bool
	noMCP         bool
	webSearch     string
	webSearchKey  string
	noWeb         bool
}

// newFlagSet 注册全部 flag。
//
// 单独抽出来是为了让 normalizePiArgs 能查「下一个 token 是不是已知 flag」：
// 只有已知 flag 才说明那个 -p 是无值开关，否则它就是被当成了 prompt 的值。
func newFlagSet(f *flags) *flag.FlagSet {
	fs := flag.NewFlagSet("acp-agent", flag.ContinueOnError)
	// 解析出错时 flag 包默认会往 stderr 打「flag provided but not defined」**并调用
	// Usage 打印整段用法**。这里的 stderr 会被编排器当成数据（Multica 的模型目录
	// 探测在 stdout 为空时回退去读 stderr），usage 的每一行都会被切成
	// "acp-agent/[flags]" 这样的假模型。所以整个输出通道关掉，只留下面的 UseUsage。
	fs.SetOutput(io.Discard)
	fs.StringVar(&f.print, "p", "", "非交互模式：执行一次 prompt 后退出（值为 - 时从 stdin 读）")
	fs.StringVar(&f.print, "print", "", "非交互模式（同 -p）")
	fs.StringVar(&f.provider, "provider", "", "模型服务商（deepseek/openai/ollama/...）")
	fs.StringVar(&f.model, "m", "", "模型 ID")
	fs.StringVar(&f.model, "model", "", "模型 ID（同 -m）")
	fs.StringVar(&f.apiKey, "api-key", "", "API key（默认读环境变量）")
	fs.StringVar(&f.baseURL, "base-url", "", "覆盖服务端点 URL")
	fs.StringVar(&f.permissions, "permissions", "", "工具权限：ask/auto/readonly")
	fs.StringVar(&f.root, "root", "", "工作目录（工具可访问范围的根）")
	fs.StringVar(&f.session, "session", "", "会话文件路径（JSONL）")
	fs.BoolVar(&f.cont, "c", false, "继续最近一次会话")
	fs.BoolVar(&f.cont, "continue", false, "继续最近一次会话（同 -c）")
	fs.StringVar(&f.resume, "r", "", "选择要继续的会话：编号（1 = 最近）或文件路径；省略值 = 列出本项目会话后选")
	fs.StringVar(&f.resume, "resume", "", "选择要继续的会话（同 -r）")
	fs.IntVar(&f.maxTurns, "max-turns", 0, "单次运行的最大轮数；0 或负数 = 不限制（默认 500）")
	fs.StringVar(&f.thinking, "thinking", "", "思考等级：off/minimal/low/medium/high/max（默认 medium）")
	fs.Float64Var(&f.temperature, "temperature", 0, "采样温度（推理模型自动忽略）")
	fs.BoolVar(&f.acpMode, "acp", false, "以 ACP agent 模式运行（stdio JSON-RPC）")
	fs.StringVar(&f.mode, "mode", "", "输出模式：json（逐行 JSON 事件流，供 Multica 等编排器）；rpc（探测：get_state / get_available_models）")
	fs.BoolVar(&f.noSession, "no-session", false, "不落盘会话文件（Pi 兼容）")
	fs.BoolVar(&f.noContextFiles, "no-context-files", false, "不注入 AGENTS.md/CLAUDE.md 等上下文文件（Pi 兼容）")
	// @ 文件展开默认开；贴邮件/贴含 @ 的代码时需要不误伤的出口。
	fs.BoolVar(&f.noMentions, "no-mentions", false, "不展开提示词里的 @文件 / @文件夹")
	// --no-skills / --no-prompt-templates：Pi 探测目录时会带。no-skills 现在是
	// 真的（关掉 .agents/skills 发现）；prompt 模板仍未实现。
	fs.BoolVar(&f.noSkills, "no-skills", false, "不加载技能（Pi 兼容）")
	// 输出压缩：白名单命令（go test/build/vet、git status）成功时只留摘要，
	// 失败给原文，原文落临时目录。默认关：它可能改变实际执行的命令。
	fs.BoolVar(&f.filterOutput, "filter-output", false, "压缩 bash 输出（go test/build/vet、git status）；失败时仍给原文")
	// 默认读 Pi 私有布局（<root>/.pi/skills、~/.pi/agent/skills）：那是编排器
	// （Multica 等）下发 per-agent 技能的唯一天道；万一仓库里恰好有 .pi/skills
	// 不想被读，用这个 flag 关掉。
	fs.BoolVar(&f.noPiSkills, "no-pi-skills", false, "不读 Pi 私有技能目录（.pi/skills、~/.pi/agent/skills）")
	// 内嵌技能（builtin/<name>/SKILL.md，//go:embed）是二进制自带的说明书。
	// 想自己写一份同名技能时用不着关它（磁盘同名技能本来就压过内置），
	// 这个 flag 是给「完全不想要这些工具说明、怕它影响输出风格」的场景。
	fs.BoolVar(&f.noBuiltinSkills, "no-builtin-skills", false, "不加载编译进二进制的内嵌技能")
	// Pi 的 --skill <path>（可重复）：显式加载这几份 SKILL.md，不靠目录发现。
	// 编排器（Multica 等）按这个形状下发 per-agent 技能，不认会直接解析失败。
	fs.Func("skill", "显式加载的技能文件或目录（Pi 兼容，可重复）", func(v string) error {
		f.skillFiles = append(f.skillFiles, v)
		return nil
	})
	for _, name := range []string{"extension", "e"} {
		fs.Func(name, "Pi 扩展文件；只提取其中的 mcpServers 作为 MCP 配置（不执行扩展 JS），可重复", func(v string) error {
			f.extensions = append(f.extensions, v)
			return nil
		})
	}
	fs.BoolVar(&f.listEndpoints, "endpoints", false, "列出内置服务端点后退出")
	fs.BoolVar(&f.mcpStatus, "mcp-status", false, "连接 MCP server 并打印状态后退出")
	fs.BoolVar(&f.showVersion, "version", false, "打印版本后退出")
	fs.BoolVar(&f.noColor, "no-color", false, "禁用 ANSI 颜色")
	fs.StringVar(&f.mcpConfig, "mcp-config", "", "MCP server 配置文件路径；也可直接传 JSON 字符串（默认查 <工作目录>/.mcp.json 与 <配置目录>/.mcp.json）")
	fs.StringVar(&f.mcpJSON, "mcp-json", "", "内联 MCP 配置 JSON，叠加在配置文件之上（同名 server 覆盖），用于临时注入")
	fs.StringVar(&f.disableTools, "disable-tools", "", "不注册的工具名（逗号分隔）")
	fs.BoolVar(&f.noSubagent, "no-subagent", false, "禁用 delegate（不启动 ACP 子代理）")
	fs.StringVar(&f.subagentCmd, "subagent", "", "子代理可执行文件（默认 self：自身以 --acp 模式启动）")
	fs.StringVar(&f.role, "role", "", "子代理角色：worker/researcher/reviewer/oracle/planner（只由主进程传给子代理）")
	fs.IntVar(&f.maxSubagents, "max-subagents", 0, "全局并发子代理上限（默认 4，超出的排队）")
	fs.BoolVar(&f.keepSubagents, "keep-subagents-on-interrupt", false, "Esc/Ctrl-C 只停当前轮，不终止后台子代理")
	fs.BoolVar(&f.verboseSubagents, "verbose-subagents", false, "逐条回显子代理的工具调用（默认只汇总在活动栏与 /subagents 明细里）")
	fs.StringVar(&f.search, "search", "", "检索历史会话（跨项目全文搜索）后退出")
	fs.StringVar(&f.searchSince, "since", "", "--search 只看这段时间之后更新过的会话：7d / 24h / 2w / 2026-12-01")
	fs.StringVar(&f.searchRole, "search-role", "", "--search 只看某类消息：user / assistant / tool")
	fs.BoolVar(&f.searchTools, "include-tools", false, "--search 让工具输出也参与匹配（默认不参与）")
	fs.IntVar(&f.searchLimit, "search-limit", 10, "--search 最多返回多少个会话")
	fs.IntVar(&f.searchHits, "search-hits", 3, "--search 每个会话最多显示几条命中")
	fs.StringVar(&f.searchSort, "search-sort", "", "--search 排序：relevance（默认）/ time")
	fs.BoolVar(&f.searchJSON, "search-json", false, "--search 输出 JSON（给脚本用）")
	fs.BoolVar(&f.searchRebuild, "search-rebuild", false, "--search 前全量重建索引")
	fs.BoolVar(&f.reindex, "reindex", false, "只同步索引后退出（不查询）")
	fs.BoolVar(&f.noMCP, "no-mcp", false, "不连接任何 MCP server")
	fs.StringVar(&f.webSearch, "web-search", "", "web_search 后端：duckduckgo/searxng/tavily/brave/exa/off")
	fs.StringVar(&f.webSearchKey, "web-search-key", "", "web_search 后端的 API key（searxng/duckduckgo 不需要）")
	fs.BoolVar(&f.noWeb, "no-web", false, "关闭 web_search/web_fetch")

	// Pi 的 no-* 系列：我们没有对应资源可关的接受并忽略；no-tools / no-builtin-tools
	// 是真语义（走 DisableTools 的 "*"）。必须认全：解析失败会打印整段 usage，
	// 而编排器（Multica 的模型目录探测）在 stdout 为空时会拿 stderr 当目录解析，
	// usage 的每一行都会被切成 "acp-agent/[flags]" 这样的假模型。
	fs.BoolVar(&f.noPromptTemplates, "no-prompt-templates", false, "（兼容 Pi）本实现没有 prompt templates，忽略")
	fs.BoolVar(&f.noPromptTemplates, "np", false, "（兼容 Pi）同 --no-prompt-templates")
	fs.BoolVar(&f.noThemes, "no-themes", false, "（兼容 Pi）本实现没有主题，忽略")
	fs.BoolVar(&f.noExtensions, "no-extensions", false, "（兼容 Pi）忽略（扩展只用来提取 MCP 配置）")
	fs.BoolVar(&f.noExtensions, "ne", false, "（兼容 Pi）同 --no-extensions")
	fs.BoolVar(&f.noApprove, "no-approve", false, "（兼容 Pi）忽略")
	fs.BoolVar(&f.noApprove, "na", false, "（兼容 Pi）同 --no-approve")
	fs.BoolVar(&f.noTools, "no-tools", false, "不注册任何工具（含 MCP）")
	fs.BoolVar(&f.noTools, "nt", false, "同 --no-tools")
	fs.BoolVar(&f.noBuiltinTools, "no-builtin-tools", false, "不注册内建工具，保留 MCP 工具")
	fs.BoolVar(&f.noBuiltinTools, "nbt", false, "同 --no-builtin-tools")

	// Usage 默认丢弃：解析失败时 flag 包会调它，而那段文本会被编排器当成数据。
	// 只有 --help（flag.ErrHelp）时 run 才显式打到 stderr。
	fs.Usage = func() { printUsage(io.Discard, fs) }
	return fs
}

// printUsage 打印完整用法。只在 --help 时调用：解析失败只给一行错误
// （见 run），避免整段 usage 落进 stderr 被编排器当成数据。
func printUsage(w io.Writer, fs *flag.FlagSet) {
	fmt.Fprintf(w, "acp-agent %s — 终端编码 agent\n\n", resolveVersion())
	fmt.Fprintf(w, "用法:\n  acp-agent [flags]            交互式界面\n")
	fmt.Fprintf(w, "  acp-agent -p \"任务\" [flags]   执行一次后退出\n")
	fmt.Fprintf(w, "  acp-agent \"任务\" [flags]      同上（位置参数等价于 -p）\n")
	fmt.Fprintf(w, "  acp-agent --acp [flags]      作为 ACP agent 服务\n")
	fmt.Fprintf(w, "  acp-agent -p --mode json     Pi 兼容：prompt 读 stdin，stdout 逐行 JSON 事件\n\n")
	fmt.Fprintf(w, "示例:\n")
	fmt.Fprintf(w, "  export DEEPSEEK_API_KEY=sk-...\n")
	fmt.Fprintf(w, "  acp-agent -p \"列出 internal/ 下所有包的用途\"\n")
	fmt.Fprintf(w, "  acp-agent -c \"接着上次的继续改\"\n")
	fmt.Fprintf(w, "  acp-agent -r                列出本项目的会话，选一个继续\n")
	fmt.Fprintf(w, "  acp-agent --provider ollama --model qwen3-coder\n")
	fmt.Fprintf(w, "  acp-agent --web-search tavily --web-search-key tvly-... -p \"最新 Go 1.28 有什么变化\"\n")
	fmt.Fprintf(w, "  acp-agent --no-web -p \"离线看一下代码\"\n")
	fmt.Fprintf(w, "  echo \"任务\" | acp-agent -p --mode json --session /tmp/s.jsonl\n\n")
	fmt.Fprintf(w, "flags:\n")
	fs.SetOutput(w)
	fs.PrintDefaults()
	fs.SetOutput(io.Discard)
}

// resumePicker 返回裸 -r（没给选择器值）时能读的那条输入通道。
//
// 只有「真终端 + 非 ACP / 非 -p / 非 rpc / 非 -mcp-status」才有得选：其它形态下
// stdin 是协议帧或被管道灌进来的 prompt，抢读会把调用方的字节吃掉。
// 没得选时返回 nil，由 resolveResume 报一个说得清的错误。
func resumePicker(f *flags, cfg Config) *bufio.Reader {
	if f.resume != "" { // 有选择器值（编号/路径）就不用问
		return nil
	}
	if f.acpMode || cfg.RPCMode || f.mcpStatus || f.print != "" {
		return nil
	}
	if !xterm.IsTerminal(int(os.Stdin.Fd())) {
		return nil
	}
	return bufio.NewReader(os.Stdin)
}

func parseFlags(args []string) (*flags, error) {
	f := &flags{}
	fs := newFlagSet(f)
	// Pi 那边把 -p 当无值开关用（prompt 走 stdin），先把这种形状归一化。
	args = normalizePiArgs(args, fs)

	// Go 的 flag 解析遇到第一个非 flag 参数就停止，`acp-agent -c "任务" --provider openai"
	// 会让后面的 flag 全部被静默丢弃。这里循环解析：每轮把首个位置参数收走，
	// 剩下的部分重新交给 Parse，直到没有位置参数为止。
	var positional []string
	rest := args
	for {
		if err := fs.Parse(rest); err != nil {
			return nil, err
		}
		if fs.NArg() == 0 {
			break
		}
		positional = append(positional, fs.Arg(0))
		rest = fs.Args()[1:]
	}
	if len(positional) > 0 {
		// 位置参数不再被丢弃：当作 prompt（等价 -p），与 -p 同时给则报错。
		if f.print != "" {
			return nil, fmt.Errorf("参数冲突：-p 已给定，位置参数 %q 无处安放", strings.Join(positional, " "))
		}
		f.print = strings.Join(positional, " ")
	}

	f.temperatureSet = false
	f.maxTurnsSet = false
	fs.Visit(func(fl *flag.Flag) {
		switch fl.Name {
		case "temperature":
			f.temperatureSet = true
		case "max-turns":
			// 只看值区分不了「没给」与「显式不限」：两者都是 0 附近的值，
			// 而语义相反（一个用默认兜底、一个完全不管）。必须问 flag 包。
			f.maxTurnsSet = true
		case "r", "resume":
			// 同理：裸 -r（弹列表）与没给 -r 的值都是空串。
			f.resumeSet = true
		}
	})
	return f, nil
}

func run() error {
	// 模型目录是纯查询命令，不跑 agent，也不用先解析 flag（Pi 兼容）。
	if handled, err := handlePiCatalog(os.Args[1:], os.Stdout); handled {
		return err
	}
	f, err := parseFlags(os.Args[1:])
	switch {
	case errors.Is(err, flag.ErrHelp):
		// 显式 --help：flag 包已经把 Usage 调到了 Discard，这里补打到 stderr。
		printUsage(os.Stderr, newFlagSet(&flags{}))
		return nil
	case err != nil:
		// 解析失败只给一行：整段 usage 一旦落进 stderr，编排器（如 Multica 的模型
		// 目录探测）会把它当数据，usage 的每一行都被切成 "acp-agent/[flags]" 这样的假模型。
		fmt.Fprintf(os.Stderr, "acp-agent: %v\n（--help 查看完整用法）\n", err)
		return errFlagsReported
	}
	if f.showVersion {
		fmt.Println(resolveVersion())
		return nil
	}
	if f.listEndpoints {
		printEndpoints()
		return nil
	}
	// 检索不需要 provider/配置：放在 LoadConfig 之前，也就能在没有 API key
	// （或用错配置）的环境里查历史。
	if f.search != "" || f.reindex {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		return runSearch(ctx, os.Stdout, os.Stderr, searchOpts{
			Text:         f.search,
			Root:         f.root,
			Since:        f.searchSince,
			Role:         f.searchRole,
			IncludeTools: f.searchTools,
			Limit:        f.searchLimit,
			Hits:         f.searchHits,
			Sort:         f.searchSort,
			JSON:         f.searchJSON,
			Rebuild:      f.searchRebuild,
			Quiet:        f.reindex && f.search == "",
		})
	}

	cfg, err := LoadConfig()
	if err != nil {
		return err
	}
	// 环境变量覆盖配置文件（flag 在后面覆盖它俩）
	cfg.applyEnv()
	// 记忆向量：配置文件里的 memory.embedding 桥接成 MNEMON_EMBED_*（env 优先）
	cfg.applyMemoryEnv()
	// flag 覆盖配置（优先级最高）
	cfg.applyFlags(f)

	// --role 是内部 flag（主进程传给子代理），拼错就静默无效、排查起来很久；
	// 与 buildSpecIn 的校验保持一致，在入口就拒掉。
	if cfg.Role != "" && !agent.KnownRole(cfg.Role) {
		return fmt.Errorf("未知角色 %q（可用：%s）", cfg.Role, strings.Join(agent.Roles(), ", "))
	}

	// 在补默认值之前处理 --model 的 "provider/id" 前缀，这样能分清
	// 「provider 是用户指定的」和「provider 只是 applyDefaults 填的」。
	applyModelSelector(&cfg)
	cfg.applyDefaults()

	// Pi 兼容模式（编排器驱动）。
	if err := applyRunMode(f, &cfg); err != nil {
		return err
	}

	// --extension 里带的是调用方下发的 MCP 配置，叠加到已经读到的配置上。
	mergePiExtensions(&cfg, f.extensions)

	if abs, err := filepath.Abs(cfg.Root); err == nil {
		cfg.Root = abs
	}

	// -r 选会话：解析成具体文件后与 --session 走同一条加载路径。
	// 放在这里是因为①会话分区靠 cfg.Root（得先绝对化）；②裸 -r 要读一行选择，
	// 那时 stdin 还不能被界面 / JSON-RPC 接管。
	if f.resumeSet {
		if cfg.Session != "" {
			return errors.New("参数冲突：--session 已指定会话文件，与 -r 二选一")
		}
		id, err := resolveResume(f.resume, newSessionStore(cfg.Root), resumePicker(f, cfg), os.Stderr)
		if err != nil {
			return err
		}
		cfg.Session = id // 空 = 用户取消 / 没有历史 → 新会话
	}

	in := bufio.NewReader(os.Stdin)

	// Pi 的常驻 JSON-RPC 面：探测（不需要 key）与任务执行 + steering 共用
	// 同一条通道，所以放在 MCP 配置合并之后、buildProvider 之前。
	if cfg.RPCMode {
		return runPiRPC(os.Stdin, os.Stdout, os.Stderr, f.provider, f.apiKey, cfg)
	}

	if f.mcpStatus {
		// 不需要 provider，纯诊断 MCP 配置。
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		return runMCPStatus(ctx, cfg)
	}

	apiKey := resolveAPIKey(cfg, f.apiKey)
	prov, model, err := buildProvider(cfg, apiKey)
	if err != nil {
		return err
	}

	termOut := newTerminal(os.Stdout, f.noColor || os.Getenv("NO_COLOR") != "")
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// 只有「真终端 + 非 ACP + 非 -p」才能用 stdin 问权限。
	// ACP 模式下 stdin 属于 JSON-RPC，拿它问 y/n 会卡死并搞乱协议流；
	// -p 模式是一次性非交互运行，同样不该停下来等人。
	interactive := !f.acpMode && f.print == "" && xterm.IsTerminal(int(os.Stdin.Fd()))

	// quiet 必须在 newApp 之前置位：guard、web 后端这些拿到的 writer 在
	// 构造时就固化了，晚了它们还会往 stdout 写人读内容（污染管道/事件流）。
	// -p 模式：正文只在结束时打印一次（stdout 是结果），工具/用量日志走 stderr。
	if f.print != "" {
		termOut.quiet = true
	}

	// 分词器必须在 kernel 首次初始化前装上（进程级共享，选项只生效一次）。
	installSegmenter(cfg)

	app, err := newApp(ctx, cfg, prov, model, in, termOut, f.cont, interactive, tuiMode(f, cfg, interactive))
	if err != nil {
		return err
	}
	defer app.close()
	if f.cont {
		app.reportContinue()
	}

	switch {
	case f.acpMode:
		return app.serveACP(ctx)
	case f.print != "":
		// -p 的正文只在结束时统一打印（term.quiet），重发不会让谁看到重复内容；
		// --mode json 不同：message_update 已经流给调用方了，没法撤回。
		if !cfg.JSONMode {
			app.agent.SetStreamRewind(true)
		}
		prompt := f.print
		if prompt == "-" {
			b, err := io.ReadAll(os.Stdin)
			if err != nil {
				return fmt.Errorf("读取 stdin: %w", err)
			}
			prompt = string(b)
		}
		runErr := app.runOnce(ctx, prompt)
		// 事件流没写完（磁盘满、stdout 出错）时调用方只看到半截流，
		// 不能还给它们一个 0。管道被对面关掉不算错，已在 emit 里滤掉。
		if serr := app.eventStreamErr(); serr != nil {
			if runErr != nil {
				return fmt.Errorf("事件流写入失败: %w（run 同时失败: %v）", serr, runErr)
			}
			return fmt.Errorf("事件流写入失败: %w", serr)
		}
		return runErr
	default:
		// 只剩 Bubble Tea 界面了（行式 REPL 已删）：它需要真终端。
		// stdin/stdout 任一被重定向时没有可用的交互通道，直接报错而不是
		// 退化成「人看不见的界面」或去抢 stdin（那可能是别人的管道）。
		if !interactive || !xterm.IsTerminal(int(os.Stdout.Fd())) {
			return errors.New("交互界面需要终端（stdin 与 stdout 都是 TTY）；非交互请用 -p \"任务\"")
		}
		return app.tuiRepl(ctx, f.cont)
	}
}

func printEndpoints() {
	fmt.Println("内置 OpenAI 兼容端点：")
	for _, e := range provider.Endpoints {
		key := e.EnvKey
		if key == "" {
			key = "(无需 key)"
		}
		fmt.Printf("  %-12s %-45s key: %s\n", e.Name, e.BaseURL, key)
		fmt.Printf("  %-12s 默认模型: %s\n", "", e.DefaultModel)
	}
	fmt.Println("\n模型（含上下文窗口 / 输出上限 / 定价）：")
	for _, id := range []string{
		"deepseek-flash", "deepseek-v4-pro", "gpt-5", "gpt-4.1", "claude-sonnet-4-5",
		"qwen3-coder-plus", "kimi-k2", "glm-4.6",
	} {
		info, ok := provider.LookupModel(id)
		if !ok {
			continue
		}
		cur := info.Currency
		if cur == "" {
			cur = "USD"
		}
		in, out := fmt.Sprintf("%g", info.Input), fmt.Sprintf("%g", info.Output)
		if info.InputOffPeak > 0 {
			// 浮动定价：峰/谷分开列，别让人误以为只有一档。
			in = fmt.Sprintf("%g~%g", info.InputOffPeak, info.Input)
			out = fmt.Sprintf("%g~%g", info.OutputOffPeak, info.Output)
		}
		fmt.Printf("  %-22s ctx=%-9d max_out=%-7d %s/M  in=%-10s out=%-10s\n",
			info.ID, info.ContextWindow, info.MaxOutput, cur, in, out)
	}
}

// ---------- app ----------

type app struct {
	cfg    Config
	prov   agent.Provider
	agent  *agent.Agent
	// chat 是 pkg/agent 装好的门面：技能/工具集/权限门禁/Executor/上下文
	// 都在它手里，close 时用它统一回收后台资源。
	chat   *pkgagent.Chat
	reg    *tools.Registry
	rawReg *tools.Registry // 未被本地 guard 包裹的原始 registry（ACP 模式用）
	mcp    *mcp.Manager
	guard  *guard
	// ACP 会话按 cwd 重建工具集时复用的进程级能力。
	search    tools.SearchProvider
	fetch     tools.FetchProvider
	webUsable bool
	// mem 是进程级持久记忆库（为 nil 表示本进程未启用记忆）。
	mem *memory.Store
	// bash 是进程级的后台命令管理器：awaitSupervisor 用它接着读等待中的会话。
	bash *tools.BashManager
	// subagents 是子代理管理器：awaitSupervisor 用它等后台子代理结束。
	// 没注册子代理工具（--disable-tools delegate 或子代理防递归）时为 nil。
	subagents *tools.SubagentManager
	// await 是当前 TUI 的等待管理器（非 TUI 模式恒为 nil）。
	// tuiTurn 收尾时用它把 RunResult.Awaiting 交出去。
	await   *awaitSupervisor
	sess    *agent.Session
	sessID  string
	// sessFile 是 --session 给出的 JSONL 路径（Pi 契约里的活 transcript）。
	// 非空时每轮结束都要把会话写回去：下一轮的唯一进口就是它。
	sessFile string
	store   sessionStore
	term    *terminal
	started time.Time

	// acpCur 是当前活动 ACP 会话。非 ACP 模式下恒为 nil。
	// 子代理的授权请求靠它转给客户端（session/request_permission）。
	acpMu  sync.RWMutex
	acpCur *acp.ServerSession

	// subPerm 记住子代理授权里的「总是允许/总是拒绝」。
	subPerm subagentPermCache

	// subAct 是子代理活动的聚合视图：活动栏（一行原地刷新）+ /subagents 明细。
	// 零值可用（非交互模式下静默：没有 ui 就不推活动栏）。
	subAct subagentActivity

	// Esc 由界面自己处理（行式 REPL 的按键层已随之删除）。

	// ui 是 Bubble Tea 界面句柄；只有交互模式才会被赋值，-p / ACP 下为 nil。
	ui *tui.UI

	// jsonSink 是 --mode json 的事件流出口；其它模式下为 nil。
	// run() 收尾时用它把「事件没写完」变成非 0 退出码。
	jsonSink *piEventSink
}

// tuiMode 判断本次运行会不会走 Bubble Tea 界面。
//
// 只有它能在「等后台任务」结束后自己开一轮（tools.Options.AwaitWakeUp）。
// ACP 协议没有 server-initiated turn，--mode json/rpc 是调用方驱动，一次性 -p
// 跑完就该退出 —— 这三个都不能开，否则后台结果无处可去。
func tuiMode(f *flags, cfg Config, interactive bool) bool {
	if f.acpMode || f.print != "" || cfg.JSONMode || cfg.RPCMode {
		return false
	}
	return interactive && xterm.IsTerminal(int(os.Stdout.Fd()))
}

func newApp(ctx context.Context, cfg Config, prov agent.Provider, model agent.Model, in *bufio.Reader, term *terminal, cont bool, interactive bool, tuiMode bool) (*app, error) {
	mode, err := parsePermMode(cfg.Permissions)
	if err != nil {
		return nil, err
	}
	if cfg.JSONMode {
		// 事件流占用 stdout，人读的渲染一律走 stderr。
		term.quiet = true
	}

	g := newGuard(mode, in, term.humanOut())
	g.interactive = interactive

	// delegate 通过 ACP 驱动另一个 acp-agent 进程（默认就是自身）。
	// ap 在下面才构造，故用闭包延迟取。
	var ap *app
	var runner tools.SubagentRunner = func(ctx context.Context, role, task string) (string, error) {
		if ap == nil {
			return "", fmt.Errorf("子代理尚未就绪")
		}
		return ap.runSubagent(ctx, role, task)
	}
	// 结构化版：worktree 隔离与用量回传靠它（Manager 优先用它）。
	var runnerEx tools.SubagentRunnerEx = func(ctx context.Context, spec tools.SubagentRunSpec) (tools.SubagentOutcome, error) {
		if ap == nil {
			return tools.SubagentOutcome{}, fmt.Errorf("子代理尚未就绪")
		}
		return ap.runSubagentSpec(ctx, cfg.Root, spec)
	}

	// web 能力（web_search / web_fetch）由 internal/web 提供；
	// 构造失败（如 tavily 缺 key）时降级为关闭，而不是拦住整个启动。
	searchProvider, fetchProvider, webUsable := buildWebProviders(cfg, term.humanOut())

	// 持久记忆：一个进程一份，ACP 会话重建工具集时复用。
	memStore := openMemory(cfg, term.humanOut())

	sess, sessID, err := loadOrNewSession(cfg, cont)
	if err != nil {
		return nil, err
	}

	// temperature 用指针表达「是否设置」：0 值不发送，避免覆盖服务端默认。
	var temperature *float64
	if cfg.Temperature != 0 {
		t := cfg.Temperature
		temperature = &t
	}

	// 技能发现 → 工具集 → 权限门禁 → Executor → 上下文文件 → agent 的整套
	// 装配交给 pkg/ai：顺序与默认值只在一处定义（SDK 与 CLI 不会两处漂移）。
	chat, err := pkgagent.New(pkgagent.Config{
		Provider:   prov,
		Model:      model,
		WorkDir:    cfg.Root,
		Permission: pkgagent.Permission(permName(mode)),
		// 终端 guard 有 y/a/n/d 四档 + TUI 询问，SDK 的 Decision 三档表达不了，
		// 所以用逃生口把 CLI 自己的门禁塞进去（判定规则与 pkg 一致）。
		WrapRegistry: func(base *tools.Registry) *tools.Registry { return wrapRegistry(base, g) },
		Skills: pkgagent.SkillOptions{
			ExtraPaths: cfg.Skills,
			Files:      cfg.SkillFiles,
			Disable:    cfg.DisableSkills,
			NoPiDirs:   cfg.NoPiSkills,
			NoBuiltin:  cfg.NoBuiltinSkills,
		},
		NoContextFile: cfg.NoContextFiles,
		// 历史会话检索：history_search 需要 DataDir 与「当前会话 id」，这两样
		// 只有 cmd 知道，所以在这里构造后作为普通工具交给 pkg 注册（pkg 会顺手
		// 对实现 Close 的工具挂 cleanup）。
		Tools: historyTools(cfg, func() string {
			if ap != nil {
				return ap.sessID
			}
			return ""
		}),
		ToolOptions: &tools.Options{
			Memory:       memStore,
			Subagent:     runner,
			SubagentEx:   runnerEx,
			MaxSubagents: cfg.MaxSubagents,
			Search:   searchProvider,
			Fetch:    fetchProvider,
			Disable:  registryDisable(cfg, webUsable),
			// 只有 TUI 能「自己开一轮」，所以只有它开启等待/唤醒：
			// ACP、--mode json|rpc、一次性 -p 都没有唤醒手段，开了就是丢结果。
			AwaitWakeUp: tuiMode,
			// 输出压缩：默认关，开了才载入过滤器（见 internal/snip）。
			FilterOutput: cfg.FilterOutput,
			FilterDirs:   cfg.FilterDirs,
		},
		MaxTurns:      cfg.MaxTurns,
		Thinking:      cfg.ThinkingLevel,
		Temperature:   temperature,
		Session:       sess,
		AutoRecall:    newAutoRecall(memStore),
		// 子代理角色（--role）：把角色名字换成行为边界，拼在 system prompt 末尾。
		// 主 agent 自己不传 --role，这里就是空串，对普通用户零影响。
		// ACP 模式另有一条路（acp_sessions.go 自己拼 ContextOptions），两处都要有：
		// 子代理既可能以 -p 跑（子代理调试），也可能以 --acp 跑（正常路径）。
		ExtraPrompt: agent.RolePrompt(cfg.Role),
	})
	if err != nil {
		return nil, err
	}
	// 从这行开始，任何失败都要回收 chat（后台 bash / 子代理已登记在 Registry）。
	setupOK := false
	defer func() {
		if !setupOK {
			_ = chat.Close()
		}
	}()

	reg := chat.BaseRegistry()
	if memStore != nil {
		// 库句柄挂在进程级 registry 上：进程退出时关一次。
		// 不要把这个 cleanup 搬到 ACP 的会话级 registry（newACPSession）——
		// 库是进程级共享的，一个会话关闭就会把其它会话正在用的库关掉。
		reg.AddCleanup(func() { _ = memStore.Close() })
	}

	// MCP 工具注册在**未包装**的 base 上：包装视图是视图不是快照，所以远程
	// 工具同样受同一套门禁约束（远程工具默认 mutating，必须确认）。
	//
	// 注意 context_* 四个工具由 agent.New 在门禁视图上注册，不过那层门禁 ——
	// 这是有意的：它们只读写会话历史，不碰文件/进程，压缩是模型自主行为。
	// 子代理任务的审计日志：`-r` 的子任务区数据源（子代理本身不落会话）。
	if m := tools.Subagents(reg); m != nil {
		m.OnFinish = recordSubagentJob(sessID, cfg.Root)
	}

	mgr, err := connectMCP(ctx, cfg, reg, term, false)
	if err != nil {
		return nil, err
	}

	a := chat.Agent()
	ap = &app{
		cfg:       cfg,
		prov:      prov,
		agent:     a,
		chat:      chat,
		reg:       chat.Registry(),
		rawReg:    reg,
		mcp:       mgr,
		guard:     g,
		search:    searchProvider,
		fetch:     fetchProvider,
		webUsable: webUsable,
		mem:       memStore,
		bash:      chat.BashManager(),
		// 注意必须是**未包装**的 registry：Subagents 对 *SubagentOutputTool
		// 做类型断言，门禁视图把它包成 guardedTool，判定会失败（拿到 nil，
		// TUI 的等到后台任务完成就全废了）。
		subagents: tools.Subagents(reg),
		sess:      chat.Session(),
		sessID:    sessID,
		sessFile:  sessionFile(cfg.Session),
		store:     newSessionStore(cfg.Root),
		term:      term,
		started:   time.Now(),
	}
	setupOK = true
	a.On(ap.renderHandler())
	if cfg.JSONMode {
		// stdout 只走事件流：人读的渲染仍由 renderHandler 写 stderr（term.quiet）。
		out := cfg.JSONOut
		if out == nil {
			out = os.Stdout
		}
		ap.jsonSink = newPiEventSink(out)
		a.On(piEventHandler(ap.jsonSink, term.errOut))
	}
	return ap, nil
}

// eventStreamErr 报告事件流有没有写完（只有 --mode json 会用到）。
func (a *app) eventStreamErr() error { return a.jsonSink.Err() }

// historyTools 返回历史会话检索工具（nil 表示不注册）。
//
// exclude 是「当前会话 id」的取值函数：搜到自己的话既浪费 token 又容易自我循环。
// 用函数而不是值，是因为 /new 之后 sessID 会变。
func historyTools(cfg Config, exclude func() string) []tools.Tool {
	if isDisabledTool(cfg, "history_search") {
		return nil
	}
	ht := history.NewTool(history.Options{
		IndexPath:    searchIndexPath(),
		SessionsRoot: sessionsRoot(),
		PiDir:        piSessionsDir(),
		DefaultRoot:  cfg.Root,
		Exclude:      exclude,
	})
	// history_read 与 history_search 共用同一个索引句柄（同一个 *Tool）：
	// 搜索给片段，读原文靠它，两者必须看同一份索引。
	return []tools.Tool{ht, history.NewReadTool(ht)}
}

// isDisabledTool 判断某个工具是否被 --disable-tools / --no-builtin-tools 关掉。
//
// tools.DefaultRegistry 内部只关它自己注册的工具；history_search 这类由 cmd
// 后注册的工具需要同一套判断，否则 --disable-tools 对它失效。
func isDisabledTool(cfg Config, name string) bool {
	for _, d := range cfg.DisableTools {
		if d == "*" || d == name {
			return true
		}
	}
	return false
}

// loadOrNewSession 决定本次启动用哪个会话：
//   - 显式指定的会话（--session：id 或旧版 JSONL 路径）优先；
//   - `-c` 接着本项目最近一次的会话（REPL 与 -p 行为一致）；
//   - 否则新建一个空会话，真正落盘要等到有消息时（见 app.close）。
func loadOrNewSession(cfg Config, cont bool) (*agent.Session, string, error) {
	store := newSessionStore(cfg.Root)
	if cfg.Session != "" {
		return loadOrResetSession(store, cfg.Session, !sessionFileOnly(cfg))
	}
	if cont {
		if id := store.latest(); id != "" {
			if s, err := store.load(id); err == nil {
				return s, id, nil
			}
		}
	}
	return agent.NewSession(), "", nil
}

// sessionFile 报告 --session 是否指向「活的 transcript 文件」。
//
// Pi 的契约里 --session 是一个 JSONL 文件：调用方预先建好，之后每轮用同一路径
// 恢复会话。所以它不只是导入源，也是我们的落盘目标（app.saveSession 里回写）；
// 判据与 loadOrResetSession 的分支保持一致。
func sessionFile(ref string) string {
	if strings.HasSuffix(ref, ".jsonl") {
		return ref
	}
	return ""
}

// sessionFileOnly 报告这次运行的历史**只由那个 JSONL 承载**：Pi 兼容模式
// （--mode json / rpc，编排器驱动）+ 显式给了 .jsonl 路径。
//
// 这种组合下会话库是纯冗余：下一轮的唯一入口是文件，库既不被读也不需要写，
// 写它只为了让会话出现在 `-r` 列表里（见 app.saveSession）。
// TUI/CLI 显式 --session 不算：那边 `-r` / `-c` 是真在用库。
func sessionFileOnly(cfg Config) bool {
	return (cfg.JSONMode || cfg.RPCMode) && sessionFile(cfg.Session) != ""
}

// loadOrResetSession 加载调用方指定的会话，把「数据坏了」降级成新会话。
//
// 编排列器每一轮都会把同一个引用拿回来。以前 LoadSession 一报错就让整个进程
// 起不来（exit 1），那个任务就永久钉死在这个坏文件上了；现在改为：备份坏数据、
// 当新会话跑、结果写回同一个 id，下一轮又能 resume。
//
// ref 有两种形态：
//   - 以 .jsonl 结尾：Pi 契约里的活 transcript（一个会话一个文件）。文件在就当场
//     读进来，并导入库里一份（`-r` 列表用）；之后**跑完还会写回这个文件**
//     （见 app.saveSession），因为下一轮唯一的入口就是它。
//   - 其他：会话 id。库里没有就当作新会话（写回同一个 id）。
//
// importToStore 为 false 时不把读到的文件导一份进库：Pi 兼容模式下由文件
// 单独承载历史（见 sessionFileOnly），库里不该出现一份迟早会旧掉的副本。
func loadOrResetSession(store sessionStore, ref string, importToStore bool) (*agent.Session, string, error) {
	if strings.HasSuffix(ref, ".jsonl") {
		id := strings.TrimSuffix(filepath.Base(ref), ".jsonl")
		info, err := os.Stat(ref)
		switch {
		case err == nil && !info.IsDir():
			s, lerr := agent.LoadSession(ref)
			if lerr == nil {
				// 空文件（编排器冷启动会先 touch 一个）没有可导入的东西：空会话的
				// Encode() 是 nil 字节流，写库会撞 NOT NULL 约束，别拿它去覆盖
				// 库里已有的同名会话。非空才导入。
				if importToStore && len(s.Messages()) > 0 {
					if serr := store.save(id, s); serr != nil {
						fmt.Fprintf(os.Stderr, "警告: 导入会话文件 %s 失败（本轮照旧用文件，下一轮再试）: %v\n", ref, serr)
					}
				}
				return s, id, nil
			}
			backup := fmt.Sprintf("%s.corrupt-%d", ref, time.Now().Unix())
			if rerr := os.Rename(ref, backup); rerr == nil {
				fmt.Fprintf(os.Stderr, "警告: 会话文件 %s 无法解析（%v），已备份为 %s，本次用新会话\n", ref, lerr, backup)
			} else {
				fmt.Fprintf(os.Stderr, "警告: 会话文件 %s 无法解析（%v），备份失败（%v），本次用新会话\n", ref, lerr, rerr)
			}
			return agent.NewSession(), id, nil
		case err != nil && !errors.Is(err, os.ErrNotExist):
			fmt.Fprintf(os.Stderr, "警告: 访问会话文件 %s 失败（%v），本次自动分配会话\n", ref, err)
			return agent.NewSession(), "", nil
		}
		// 文件还不存在：用文件名当 id 新建（Save 时写进库）。
		return agent.NewSession(), id, nil
	}

	if store.has(ref) {
		s, lerr := store.load(ref)
		if lerr == nil {
			return s, ref, nil
		}
		fmt.Fprintf(os.Stderr, "警告: 会话 %s 无法解析（%v），本次用新会话\n", ref, lerr)
		return agent.NewSession(), ref, nil
	}
	// 不存在的路径看着像目录：不能当 id 用（写进去只会变成一个叫路径的会话）。
	if info, err := os.Stat(ref); err == nil && info.IsDir() {
		fmt.Fprintf(os.Stderr, "警告: --session %s 是个目录，本次自动分配会话 id\n", ref)
		return agent.NewSession(), "", nil
	}
	return agent.NewSession(), ref, nil
}

func (a *app) close() {
	// close 只在进程退出时调用一次；真正的内容落盘逻辑在 saveSession。
	a.saveSession()
	closeMCP(a.mcp)
	// 回收后台 bash / 后台子代理 / 记忆库句柄（cleanup 登记在 Registry 上）。
	// 必须放在事件与落盘之后：那些收尾还可能要发事件。
	if a.chat != nil {
		_ = a.chat.Close()
	}
}

// saveSession 在每轮之后落盘，保证异常退出不丢历史。
// 之前会话为空时直接 return，导致 -p 模式只有在进程正常退出时
// （close 里才分配 id）才写盘，中途被 kill 就丢历史。
func (a *app) saveSession() {
	if a.cfg.NoSession {
		return
	}
	if len(a.sess.Messages()) == 0 {
		return
	}
	if a.sessID == "" {
		a.sessID = a.store.newID()
	}
	// 先回写 --session 指向的 JSONL，再写库：下一轮的**唯一进口**是那个文件
	// （Pi 契约：调用方预先建好、每轮用同一路径恢复，也只认这个文件）。
	// 两份之间被 kill 时，宁可让库里少一轮（下一轮 save 会补），也不能让文件
	// 少一轮 —— 那等于真的丢一轮历史。
	if a.sessFile != "" {
		if err := a.sess.Save(a.sessFile); err != nil {
			fmt.Fprintf(os.Stderr, "警告: 回写会话文件 %s 失败: %v\n", a.sessFile, err)
		}
	}
	// Pi 兼容模式（--mode json / rpc）下，历史已经由那个文件完整承载：库里
	// 再存一份只会多占一份磁盘，还得维护两份真相 —— 直接不写。
	// 注意别把这种情况漏掉再去写：那段代码每轮会把整份会话重新编码 + upsert。
	if sessionFileOnly(a.cfg) {
		return
	}
	// 库是列表/续跑（-c、-r、TUI 历史）的数据源，也让 `.jsonl` 会话出现在列表里。
	// 与文件内容同源（同一个 Session 各 Encode 一次），不会分叉。
	if err := a.store.save(a.sessID, a.sess); err != nil {
		fmt.Fprintf(os.Stderr, "警告: 保存会话失败: %v\n", err)
	}
}

// reportContinue 明确告诉用户 -c 到底续上了没有。
// 以前找不到历史会话时是静默新建，看起来就像「-c 没生效」。
func (a *app) reportContinue() {
	switch n := len(a.sess.Messages()); {
	case a.sessID == "":
		a.term.logf("%s\n", a.term.paint(cDim, "没有可继续的历史会话，已新建"))
	case n == 0:
		a.term.logf("%s\n", a.term.paint(cDim, "继续会话 "+a.sessID+"（空）"))
	default:
		a.term.logf("%s\n", a.term.paint(cDim,
			fmt.Sprintf("继续会话 %s（%d 条消息）", a.sessID, n)))
	}
}

// runOnce 是非交互模式：只把模型文本写到 stdout，工具日志走 stderr。
func (a *app) runOnce(ctx context.Context, prompt string) error {
	if strings.TrimSpace(prompt) == "" {
		return errors.New("prompt 为空")
	}
	// @文件 / @文件夹 在进 agent 之前展开：历史里存展开后的文本，resume 不依赖磁盘。
	prompt = a.expandMentions(prompt)
	res, err := a.agent.Run(ctx, prompt)
	a.saveSession()
	if res != nil {
		// JSON 模式下文字已经通过 message_update 事件出去了，再打一遍会把
		// stdout 弄成非法 JSON 行（调用方虽会跳过，但没必要）。
		if !a.cfg.JSONMode {
			for _, m := range res.Messages {
				if am, ok := m.(*agent.AssistantMessage); ok {
					if t := am.Text(); t != "" {
						fmt.Fprintln(a.term.out, t)
					}
				}
			}
		}
		a.term.printUsage(res.Usage, time.Since(a.started))
	}
	if err != nil && !errors.Is(err, context.Canceled) {
		return err
	}
	if res != nil && res.Aborted {
		return context.Canceled
	}
	return nil
}

// serveACP 以 ACP agent 模式运行：stdout 只走协议帧。
func (a *app) serveACP(ctx context.Context) error {
	perm := acp.PermissionAllowAll
	switch a.cfg.Permissions {
	case permAsk:
		perm = acp.PermissionAsk
	case permReadonly:
		perm = acp.PermissionReadOnly
	}
	// 工具集必须按会话的 cwd 重建，不能用进程级 registry：工具在构造时就把
	// Policy.Root（相对路径解析 / bash 默认 cwd / js 的 fs 根）固化了，共享
	// 一份等于让所有会话都用进程启动目录（客户端切项目时 cwd 会变）。
	// 权限门禁仍由 ACP 层的 PermissionGuard 接管，不要再叠 cmd 层 guard：
	// 那会在 stdin 上问 y/n（ACP 模式下 stdin 是 JSON-RPC），请求永远挂住。
	handler, err := acp.NewAgentHandler(acp.AgentConfig{
		Provider:   a.prov,
		Model:      a.agent.Model(),
		SessionFor: a.newACPSession,
		MaxTurns:   a.cfg.MaxTurns,
		Permission: perm,
		// 记忆库是进程级的：ACP 每个会话都重建工具集与 agent，
		// 召回回调却应共用同一个库（跨会话复用结论正是记忆的意义）。
		AutoRecall: newAutoRecall(a.mem),
	})
	if err != nil {
		return err
	}
	conn := acp.NewConn(os.Stdin, os.Stdout, nil)
	srv, err := acp.NewServer(conn, acp.ServerOptions{
		// 包一层：把「当前会话」记在 app 上，供 delegate 子代理把
		// 授权请求转给客户端（否则子代理照样卡在本地 guard 上）。
		Handler: &acpSessionTracker{Handler: handler, onSession: a.setACPSession},
		Info:    acp.Implementation{Name: "acp-agent", Version: resolveVersion()},
	})
	if err != nil {
		return err
	}
	// 以 ACP 模式运行时，日志必须只进 stderr。
	return srv.Serve()
}
