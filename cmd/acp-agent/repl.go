package main

import (
	"context"
	"errors"
	"fmt"
	"github.com/leijux/acp-agent/internal/skills"
	"github.com/leijux/acp-agent/internal/tools"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/leijux/acp-agent/internal/agent"
	"github.com/leijux/acp-agent/internal/provider"
	"golang.org/x/term"
)

// terminal 负责所有面向人的输出：颜色、流式渲染、工具调用提示。
//
// 设计约束：stdout 在 -p 模式下是「结果」，日志必须走 stderr；
// 交互界面（TUI）下两者都进界面的 sink。
type terminal struct {
	out    io.Writer
	errOut io.Writer
	color  bool
	// raw 表示输出目标不是终端（管道/重定向/测试 buffer）：正文 Markdown 里
	// 需要「排版」的东西（表格对齐空格）一律原样输出，方便下游程序消费。
	//
	// 与 color 分开：无色（NO_COLOR / --no-color）但仍在终端里看时，表格
	// 应该继续画（只是不带颜色），而不是退化成一堆 `| a | b |`。
	raw   bool
	quiet bool // -p 模式：正文不流式重复输出，日志走 stderr
	// cols 非 0 时直接当作终端列数（测试或已知宽度）。
	// 用 atomic：界面 goroutine 在 resize 时写，渲染侧算表格宽度时读，
	// 后者只在持 t.mu 时调用，所以不能靠 t.mu 保护（会自锁）。
	cols     atomic.Int64
	mu       sync.Mutex
	thinking bool        // 正在输出思考内容（用于换行收尾）
	inDelta  bool        // 正在流式输出正文
	md       *mdRenderer // 正文 Markdown 渲染器（惰性创建）
}

func newTerminal(out io.Writer, noColor bool) *terminal {
	tty := isTTY(out)
	color := !noColor && tty
	t := &terminal{out: out, errOut: os.Stderr, color: color, raw: !tty}
	t.md = newMDRenderer(t)
	return t
}

func isTTY(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	st, err := f.Stat()
	if err != nil {
		return false
	}
	return st.Mode()&os.ModeCharDevice != 0
}

// width 返回终端列数；拿不到时返回 0（调用方用兑底上限）。
//
// 表格要靠它决定要不要截断列：80 列的终端里一张 130 列的表格会折行，边框全乱。
func (t *terminal) width() int {
	if w := int(t.cols.Load()); w > 0 {
		return w
	}
	f, ok := t.out.(*os.File)
	if !ok {
		return 0
	}
	w, _, err := term.GetSize(int(f.Fd()))
	if err != nil || w <= 0 {
		return 0
	}
	return w
}

const (
	cReset  = "\033[0m"
	cDim    = "\033[2m"
	cBold   = "\033[1m"
	cRed    = "\033[31m"
	cGreen  = "\033[32m"
	cYellow = "\033[33m"
	cBlue   = "\033[34m"
	cCyan   = "\033[36m"
	cItalic = "\033[3m"
	cStrike = "\033[9m"
)

func (t *terminal) paint(code, s string) string {
	if !t.color {
		return s
	}
	return code + s + cReset
}

// writeRaw 直接写 stdout，不加锁（调用方须已持有 t.mu）。
func (t *terminal) writeRaw(s string) { fmt.Fprint(t.out, s) }

// setCols 记录终端列数（可由任意 goroutine 调用）。
func (t *terminal) setCols(w int) { t.cols.Store(int64(w)) }

// markdown 返回流式 Markdown 渲染器（调用方须已持有 t.mu）。
func (t *terminal) markdown() *mdRenderer {
	if t.md == nil { // 零值构造（测试里常见）
		t.md = newMDRenderer(t)
	}
	return t.md
}

// resetMarkdown 在每轮对话结束后清掉围栏等渲染状态。
func (t *terminal) resetMarkdown() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.md != nil {
		t.md.Reset()
	}
}

// rewindStream 复位流式渲染状态（正文 markdown 缓冲、思考/正文标记）。
//
// 网络中断重连时用：已经吐出的增量和已经 flush 的行不动 —— 能真正擦掉块的是
// TUI（a.ui.RewindStream），这里只保证重发的增量从干净状态重新渲染。
func (t *terminal) rewindStream() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.md != nil {
		t.md.Reset()
	}
	t.thinking = false
	t.inDelta = false
}

// humanOut 返回「人读输出」该去的 writer：正常是 stdout，安静模式（-p /
// --mode json，stdout 已经另有用途）改走 stderr。
// 以前各处直接写 t.out，一个 web 配置错误就能把中文塞进事件流。
func (t *terminal) humanOut() io.Writer {
	if t.quiet && t.errOut != nil {
		return t.errOut
	}
	return t.out
}

func (t *terminal) printf(format string, args ...any) {
	t.mu.Lock()
	defer t.mu.Unlock()
	fmt.Fprintf(t.humanOut(), format, args...)
}

func (t *terminal) logf(format string, args ...any) {
	t.mu.Lock()
	defer t.mu.Unlock()
	fmt.Fprintf(t.errOut, format, args...)
}

// closeDelta 结束流式行（如果还在行内）。
func (t *terminal) closeDelta() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.inDelta {
		if t.md != nil {
			t.md.Flush()
		}
		fmt.Fprintln(t.out)
		t.inDelta = false
	}
	if t.thinking {
		fmt.Fprintln(t.out)
		t.thinking = false
	}
}

// fmtTokens 把 token 数写成人类可读的短形式：567 / 1.2k / 12.3k / 123k / 1.2M。
// 原始数字位数多、秒级变化，看的人反而要多位数才能判断量级。
func fmtTokens(n int) string {
	switch {
	case n < 1000:
		return strconv.Itoa(n)
	case n < 999_500:
		if n < 100_000 {
			return trimZero(fmt.Sprintf("%.1f", float64(n)/1000)) + "k"
		}
		return fmt.Sprintf("%.0fk", float64(n)/1000)
	default:
		return trimZero(fmt.Sprintf("%.1f", float64(n)/1_000_000)) + "M"
	}
}

// trimZero 去掉 "1.0" 里的 ".0"，避免 "1.0k" 这种冗余写法。
func trimZero(s string) string { return strings.TrimSuffix(s, ".0") }

func (t *terminal) printUsage(u agent.Usage, elapsed time.Duration) {
	if u.TotalTokens == 0 && u.Input == 0 {
		return
	}
	t.closeDelta()
	// 数字都带人类可读单位（1.2k 而不是 1234），量级一眼看得出。
	parts := []string{
		fmt.Sprintf("tokens  in %s / out %s", fmtTokens(u.Input), fmtTokens(u.Output)),
	}
	if u.CacheRead > 0 {
		parts = append(parts, fmt.Sprintf("cache_read %s", fmtTokens(u.CacheRead)))
	}
	if u.Reasoning > 0 {
		parts = append(parts, fmt.Sprintf("reasoning %s", fmtTokens(u.Reasoning)))
	}
	if u.Cost.Total > 0 {
		sym := "$"
		if u.Cost.Currency == "CNY" {
			sym = "¥"
		} else if u.Cost.Currency != "" && u.Cost.Currency != "USD" {
			sym = u.Cost.Currency + " "
		}
		parts = append(parts, fmt.Sprintf("%s%.4f", sym, u.Cost.Total))
	}
	if elapsed > 0 {
		parts = append(parts, elapsed.Round(100*time.Millisecond).String())
	}
	line := t.paint(cDim, "· "+strings.Join(parts, "  "))
	if t.quiet {
		t.logf("%s\n", line)
		return
	}
	t.printf("%s\n", line)
}

// ---------- 事件渲染 ----------

// renderHandler 把 agent 事件翻成终端输出。
func (a *app) renderHandler() agent.EventHandler {
	t := a.term
	// -p 模式：正文由 runOnce 统一打印，这里只把工具体验写到 stderr。
	quiet := func(format string, args ...any) {
		if t.quiet {
			t.logf(format, args...)
			return
		}
		t.printf(format, args...)
	}
	return func(ev agent.Event) {
		switch e := ev.(type) {
		case agent.MessageUpdateEvent:
			if t.quiet {
				return
			}
			switch e.Kind {
			case "thinking":
				a.setKind(kindThinking)
				t.mu.Lock()
				if !t.thinking {
					if t.md != nil {
						t.md.Flush() // 收掉正文可能的半行
					}
					if a.ui != nil {
						// TUI 已有「▾ 思考」块标题，不要再打 [思考] 前缀。
						fmt.Fprint(t.out, t.paint(cDim, "\n"))
					} else {
						fmt.Fprint(t.out, t.paint(cDim, "\n[思考] "))
					}
					t.thinking = true
				}
				fmt.Fprint(t.out, t.paint(cDim, e.Delta))
				t.mu.Unlock()
			case "text":
				a.setKind(kindText)
				t.mu.Lock()
				if t.thinking {
					fmt.Fprintln(t.out, t.paint(cReset, ""))
					t.thinking = false
				}
				t.markdown().Write(e.Delta)
				t.inDelta = true
				t.mu.Unlock()
			}

		case agent.MessageStartEvent:
			// 记下这条消息从哪个块开始：重连回滚只能截到此处，否则会连
			// 上一条回复一起删掉。
			if a.ui != nil {
				a.ui.MarkStream()
			}

		case agent.MessageRewindEvent:
			// 网络中断重连：把已经流式渲染的半截内容擦掉，等重发的新内容。
			t.rewindStream()
			if a.ui != nil {
				a.ui.RewindStream()
			}

		case agent.ToolExecutionStartEvent:
			t.closeDelta()
			a.setKind(kindTool)
			arg := summarizeArgs(e.Call.Arguments)
			quiet("%s %s %s\n", t.paint(cCyan, "→"), t.paint(cBold, e.Call.Name), t.paint(cDim, arg))

		case agent.ToolExecutionEndEvent:
			status := t.paint(cGreen, "✓")
			detail := ""
			if e.Result != nil {
				if e.Result.IsError {
					status = t.paint(cRed, "✗")
					detail = " " + t.paint(cRed, firstLine(blocksToText(e.Result.Content), 120))
				} else {
					detail = " " + t.paint(cDim, fmt.Sprintf("(%d 块, %s)", len(e.Result.Content), e.Duration.Round(time.Millisecond)))
				}
			}
			if e.Parallel {
				detail += t.paint(cDim, " [并行]")
			}
			quiet("%s %s%s\n", status, t.paint(cBold, e.Call.Name), detail)

		case agent.CompactionEndEvent:
			a.setKind(kindSystem)
			quiet("%s\n", t.paint(cYellow,
				fmt.Sprintf("⚕ 上下文已压缩：%d → %d token", e.TokensBefore, e.TokensAfter)))

		case agent.CompactionAbortEvent:
			// 压缩开了头却没走完：不报就是静默失败（用户只看到模型又把活干了一遍）。
			a.setKind(kindSystem)
			reason := "未知原因"
			if e.Err != nil {
				reason = firstLine(e.Err.Error(), 160)
			}
			quiet("%s\n", t.paint(cDim, fmt.Sprintf("⚕ 上下文未压缩（%s）", reason)))

		case agent.AgentEndEvent:
			if e.Err != nil && !errors.Is(e.Err, context.Canceled) && !t.quiet {
				a.setKind(kindSystem)
				t.closeDelta()
				// 安静模式下不在这里打：-p / --mode json 的失败原因由 main 统一写一次
				// stderr（否则同一条错误会出现两次），stdout 也不能掺人读内容。
				t.printf("%s %v\n", t.paint(cRed, "错误:"), e.Err)
			}
		}
	}
}

func blocksToText(blocks []agent.Block) string {
	var b strings.Builder
	for _, blk := range blocks {
		if tb, ok := blk.(agent.TextBlock); ok {
			b.WriteString(tb.Text)
		}
	}
	return b.String()
}

func summarizeArgs(args map[string]any) string {
	if len(args) == 0 {
		return ""
	}
	var parts []string
	for k, v := range args {
		s := fmt.Sprint(v)
		s = truncRunes(s, 60)
		if strings.ContainsAny(s, " \t") {
			s = strconv.Quote(s)
		}
		parts = append(parts, k+"="+s)
	}
	// map 迭代无序，排序保证输出稳定。
	for i := 1; i < len(parts); i++ {
		for j := i; j > 0 && parts[j] < parts[j-1]; j-- {
			parts[j], parts[j-1] = parts[j-1], parts[j]
		}
	}
	return strings.Join(parts, " ")
}

func firstLine(s string, max int) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i] + " …"
	}
	return truncRunes(s, max)
}

// truncRunes 按字符（而非字节）截断，避免切碎 UTF-8 多字节字符。
func truncRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

// ---------- 斜杠命令 ----------

const replHelp = `
可用命令：
  /help            显示帮助
  /new             开一个新会话（清空上下文）
  /compact         立即压缩上下文
  /context         显示上下文占用
  /await [cancel]  查看/取消正在等的后台任务（结束后自动唤醒；cancel 只停唤醒，不停任务）
  /subagents [n]   查看子代理运行清单/第 n 次运行的逐条明细（verbose on|off 逐条回显工具调用）
  /model [id]      查看或切换模型
  /tools           列出可用工具
  /cost            本次会话累计用量
  /save [path]     把会话导出成 Markdown（默认 <工作目录>/session-<id>.md）
  /session         显示会话 id 与消息数
  /init            生成 AGENTS.md 模板
  /mouse [on|off]  开关鼠标（开着才能点折叠与拖选复制，但会抢终端原生拖选）
  /freeze          把当前内容写进终端 scrollback（之后可用终端滚动回看）
  /reload          重新加载 MCP 与技能（两者一起，不区分）
  /exit 或 Ctrl-D  退出
  其它输入        发送给模型
（运行中按 Esc 中断当前任务，Ctrl-C 退出）

键位：
  鼠标左键拖选     松开即复制选中文本（已带反显高亮）
  Ctrl-↑/Ctrl-↓   在上一条/下一条提问与回答之间跳转
  Ctrl-T          折叠/展开思考（也可鼠标点击思考块）
  PgUp/PgDn 滚轮  滚动查看历史
`

// command 处理斜杠命令，返回是否退出。
//
// 唯一入口是交互界面（tui_repl.go 的提交循环）；没有行式 REPL 了，
// 所以这里可以放心假定 stdout 是界面 sink。
func (a *app) command(ctx context.Context, input string) (bool, error) {
	fields := strings.Fields(input)
	cmd := strings.ToLower(fields[0])
	arg := ""
	if len(fields) > 1 {
		arg = strings.Join(fields[1:], " ")
	}

	switch cmd {
	case "/exit", "/quit", "/q":
		a.saveSession()
		return true, nil

	case "/help", "/h", "/?":
		a.term.printf("%s", replHelp)
		return false, nil

	case "/new":
		a.saveSession()
		s := agent.NewSession()
		a.sess = s
		a.sessID = a.store.newID()
		a.agent.SetSession(s)
		if a.ui != nil {
			a.ui.Reset() // 视图跟着清空，否则旧对话还挂在屏上
		}
		a.term.printf("%s\n", a.term.paint(cDim, "已开始新会话 "+a.sessID))
		return false, nil

	case "/compact":
		before := a.agent.ContextTokens()
		res, err := a.agent.Compact(ctx, "", "manual")
		if err != nil {
			// kernel 拿不出可压区间不是错误：新会话 / 历史都是一条大消息时就是这样。
			if errors.Is(err, agent.ErrNothingToCompact) {
				a.term.printf("%s\n", a.term.paint(cDim, "（无可压缩区间，不用压）"))
				return false, nil
			}
			return false, err
		}
		after := a.agent.ContextTokens()
		note := ""
		switch {
		case res == nil:
			note = "（kernel 判断当前无需压缩）"
		case res.Summary == "":
			note = "（无可压缩内容）"
		}
		a.term.printf("%s\n", a.term.paint(cDim,
			fmt.Sprintf("压缩完成：%d → %d token%s", before, after, note)))
		a.saveSession()
		return false, nil

	case "/context":
		used := a.agent.ContextTokens()
		win := a.agent.Model().ContextWindow
		pct := 0.0
		if win > 0 {
			pct = float64(used) / float64(win) * 100
		}
		a.term.printf("%s\n", a.term.paint(cDim,
			fmt.Sprintf("上下文 %d / %d token（%.1f%%），%d 条消息",
				used, win, pct, len(a.sess.Messages()))))
		return false, nil

	case "/await":
		// 后台等待的列表/取消。不改会话与工具状态，所以运行中也能立即用
		// （见 tui_repl.go 里 busy 分支对它的特殊处理）。
		return false, a.printAwait(arg)

	case "/subagents":
		// 子代理的执行明细：只读视图，同样不碰会话与工具状态，运行中也能看
		// （子代理正在跑时恰恰是最想看它跑到哪一步的时候）。
		return false, a.printSubagents(arg)

	case "/model":
		if arg == "" {
			m := a.agent.Model()
			a.term.printf("%s\n", a.term.paint(cDim,
				fmt.Sprintf("当前 %s/%s  ctx=%d  max_out=%d",
					m.Provider, m.ID, m.ContextWindow, m.MaxOutputTokens)))
			return false, nil
		}
		var m agent.Model
		if ep, ok := provider.LookupEndpoint(a.cfg.Provider); ok {
			m = ep.ModelFor(arg)
		} else {
			m = provider.ResolveModel(a.cfg.Provider, arg)
		}
		if err := a.agent.SetModel(m); err != nil {
			return false, err
		}
		a.term.printf("%s\n", a.term.paint(cDim,
			fmt.Sprintf("已切换到 %s（ctx=%d）", m.ID, m.ContextWindow)))
		return false, nil

	case "/tools":
		names := a.reg.Names()
		a.term.printf("%s\n", a.term.paint(cDim, fmt.Sprintf("%d 个工具：", len(names))))
		for _, n := range names {
			if t, ok := a.reg.Get(n); ok {
				a.term.printf("  %-14s %s\n", a.term.paint(cBold, n), firstLine(t.Description(), 100))
			}
		}
		return false, nil

	case "/cost":
		u := a.agent.TotalUsage()
		sym := "$"
		if u.Cost.Currency == "CNY" {
			sym = "¥"
		}
		a.term.printf("%s\n", a.term.paint(cDim, fmt.Sprintf(
			"累计 in=%d out=%d cache_read=%d reasoning=%d  %s%.4f  轮数=%d",
			u.Input, u.Output, u.CacheRead, u.Reasoning, sym, u.Cost.Total, a.agent.Turns())))
		return false, nil

	case "/save":
		path, err := a.exportMarkdown(arg)
		if err != nil {
			return false, err
		}
		a.term.printf("%s\n", a.term.paint(cDim, "已导出到 "+path))
		return false, nil

	case "/session":
		a.term.printf("%s\n", a.term.paint(cDim, fmt.Sprintf(
			"会话 %s\n消息 %d 条  leaf=%s",
			a.sessID, len(a.sess.Messages()), a.sess.LeafID())))
		return false, nil

	case "/init":
		return false, a.writeAgentsTemplate(arg)

	case "/mouse":
		if a.ui == nil {
			return false, fmt.Errorf("鼠标开关只在交互界面（默认）下有效")
		}
		on := strings.ToLower(arg) != "off"
		a.ui.SetMouse(on)
		if on {
			a.term.printf("%s\n", a.term.paint(cDim, "已开启鼠标（点击思考块折叠；左键拖选松开即复制）"))
		} else {
			a.term.printf("%s\n", a.term.paint(cDim, "已关闭鼠标（/mouse on 恢复）"))
		}
		return false, nil

	case "/reload":
		// MCP 与技能一起重载，不区分（参数被忽略：两者都是"重新读磁盘"，
		// 没有只重载一半的合理场景）。
		// 为什么需要：MCP server 与 .agents/skills 都可能在本进程运行期间被改
		// （装了个新 server、加了个新技能），以前只能退出重开。
		var errs []error
		if total, changed, err := a.reloadSkills(); err != nil {
			errs = append(errs, fmt.Errorf("技能: %w", err))
		} else {
			a.term.printf("%s\n", a.term.paint(cDim,
				fmt.Sprintf("技能已重载：%d 个（变化 %d）", total, changed)))
		}
		if servers, toolsN, err := a.reloadMCP(ctx); err != nil {
			errs = append(errs, fmt.Errorf("MCP: %w", err))
		} else {
			a.term.printf("%s\n", a.term.paint(cDim,
				fmt.Sprintf("MCP 已重载：%d 个 server，%d 个工具", servers, toolsN)))
		}
		// 一边失败不影响另一边：两者都已尽力执行，把错误一起报上去。
		return false, errors.Join(errs...)

	case "/freeze":
		if a.ui == nil {
			return false, fmt.Errorf("/freeze 只在交互界面（默认）下有效")
		}
		a.ui.Freeze()
		return false, nil

	default:
		return false, fmt.Errorf("未知命令 %s（/help 查看）", cmd)
	}
}

// printAwait 实现 /await：列出在等的后台任务，或取消其中的等待。
//
// 「取消等待」不等于「终止任务」：前者只是不再叫醒你，命令/子代理还在跑。
// 这个区分必须写进提示，否则用户会以为进程被杀了。
func (a *app) printAwait(arg string) error {
	sup := a.await
	if sup == nil {
		a.term.printf("%s\n", a.term.paint(cDim,
			"/await 只在交互界面里有意义：其它模式（-p / --acp / --mode json|rpc）没有自动唤醒。"))
		return nil
	}

	fields := strings.Fields(arg)
	if len(fields) > 0 && strings.EqualFold(fields[0], "cancel") {
		target := ""
		if len(fields) > 1 {
			target = fields[1]
		}
		switch {
		case target == "":
			return fmt.Errorf("用法：/await cancel <id> 取消一条，/await cancel all 全部取消")
		case strings.EqualFold(target, "all"):
			n := sup.CancelAll()
			if n == 0 {
				a.term.printf("%s\n", a.term.paint(cDim, "（没有在等的后台任务）"))
				return nil
			}
			a.term.printf("%s\n", a.term.paint(cDim,
				fmt.Sprintf("已取消 %d 条等待：不会再唤醒你（任务本身还在跑）", n)))
		default:
			if !sup.Cancel(target) {
				return fmt.Errorf("没有在等 %s（/await 看列表）", target)
			}
			a.term.printf("%s\n", a.term.paint(cDim, fmt.Sprintf(
				"已取消等待 %s：不会再唤醒你。它还在跑，要停用 bash_kill / subagent_kill", target)))
		}
		return nil
	}

	items := sup.Pending()
	used, max := sup.Used()
	if len(items) == 0 {
		a.term.printf("%s\n", a.term.paint(cDim,
			fmt.Sprintf("（没有在等的后台任务；本会话已用 %d/%d 次等待）", used, max)))
		return nil
	}
	a.term.printf("%s\n", a.term.paint(cDim,
		fmt.Sprintf("在等 %d 个后台任务（本会话已用 %d/%d 次等待）：", len(items), used, max)))
	for _, it := range items {
		a.term.printf("  %-10s %-6s 已等 %s\n", a.term.paint(cBold, it.ID),
			awaitKindLabel(it.Kind), awaitElapsed(time.Since(it.Since)))
	}
	a.term.printf("%s\n", a.term.paint(cDim,
		"/await cancel <id> 取消一条（任务不会停），/await cancel all 全部取消"))
	return nil
}

// awaitKindLabel 是 /await 列表里的来源列。
func awaitKindLabel(k tools.AwaitKind) string {
	if k == tools.AwaitSubagent {
		return "子代理"
	}
	return "后台命令"
}

func (a *app) writeAgentsTemplate(extra string) error {
	path := a.cfg.Root + string(os.PathSeparator) + "AGENTS.md"
	if _, err := os.Stat(path); err == nil {
		return fmt.Errorf("%s 已存在", path)
	}
	tmpl := "# AGENTS.md\n\n本文件会被 agent 自动加载为上下文。\n\n" +
		"## 项目概览\n\n- 语言/框架：\n- 目录结构：\n\n" +
		"## 约定\n\n- 代码风格：\n- 测试方式：\n- 禁止事项：\n"
	if extra != "" {
		tmpl += "\n## 补充\n\n" + extra + "\n"
	}
	if err := os.WriteFile(path, []byte(tmpl), 0o644); err != nil {
		return err
	}
	a.term.printf("%s\n", a.term.paint(cDim, "已创建 "+path))
	return nil
}

// （会话文件的检索与分配见 sessions.go 的 sessionStore。）

// mcpToolNames 取 manager 工具里属于 MCP 的那些名字（mcp__<server>__<tool>）。
func mcpToolNames(list []tools.Tool) []string {
	out := make([]string, 0, len(list))
	for _, t := range list {
		if strings.HasPrefix(t.Name(), "mcp__") {
			out = append(out, t.Name())
		}
	}
	return out
}

// reloadSkills 重新发现 .agents/skills，并把结果同步到系统提示与 skill 工具。
//
// 返回 (总数, 变化数)：变化数只用于提示里显示「变化 N」，不参与逻辑。
func (a *app) reloadSkills() (total, changed int, err error) {
	before := map[string]bool{}
	for _, s := range a.agent.Skills() {
		before[s.Name] = true
	}
	skillSet := skills.Discover(skills.Options{
		Root:       a.cfg.Root,
		ExtraPaths: a.cfg.Skills,
		Files:      a.cfg.SkillFiles,
		Disabled:   a.cfg.DisableSkills,
		NoPiDirs:   a.cfg.NoPiSkills,
		NoBuiltin:  a.cfg.NoBuiltinSkills,
	})
	after := map[string]bool{}
	for _, s := range skillSet.Skills {
		after[s.Name] = true
	}
	for name := range after {
		if !before[name] {
			changed++ // 新增
		}
	}
	for name := range before {
		if !after[name] {
			changed++ // 移除
		}
	}

	// 系统提示里的 Skills 段由 BuildSystemPrompt 每次请求现算，这里改数据即可。
	a.agent.SetSkills(skillSet.Skills)

	// 工具表跟着变：没有技能就不该留一个只会回「没有技能」的工具。
	a.rawReg.Unregister("skill")
	if len(skillSet.Skills) > 0 {
		if err := a.rawReg.Register(tools.NewSkillTool(skillSet.Skills)); err != nil {
			return len(skillSet.Skills), changed, fmt.Errorf("注册 skill 工具失败: %w", err)
		}
	}
	return len(skillSet.Skills), changed, nil
}

// reloadMCP 断开现有 MCP 连接，重新加载配置并连接。
//
// 配置来源与启动时完全一致（--mcp-config / --mcp-json / 默认文件链 / --extension），
// 所以改完 .mcp.json 直接 /reload mcp 就能生效。
func (a *app) reloadMCP(ctx context.Context) (servers, toolsN int, err error) {
	if a.cfg.NoMCP {
		return 0, 0, fmt.Errorf("启动时带了 --no-mcp，重载也不会连接 MCP")
	}
	// 先摘掉旧工具：名字可能与新配置无关，留着就是幽灵工具。
	if a.mcp != nil {
		// 名字必须在 Close **之前**取：Close 会把 m.tools 清空（manager.go 的
		// Close 里 m.tools = map[string][]tools.Tool{}）。先 Close 再问 Tools()
		// 拿到的是空列表 → 旧工具一个都没摘 → 新连接注册时全部因同名被跳过，
		// 表现出来就是「/reload mcp 好像没生效」。
		stale := mcpToolNames(a.mcp.Tools())
		a.mcp.Close()
		a.rawReg.Unregister(stale...)
		a.mcp = nil
	}
	mgr, err := connectMCP(ctx, a.cfg, a.rawReg, a.term, true)
	if err != nil {
		return 0, 0, err
	}
	a.mcp = mgr
	if mgr == nil {
		return 0, 0, nil
	}
	connected := 0
	for _, st := range mgr.Status() {
		if st.Connected {
			connected++
		}
	}
	return connected, len(mgr.Tools()), nil
}
