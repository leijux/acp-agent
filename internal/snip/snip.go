// Package snip 把 snip（github.com/edouard-claude/snip）的过滤器当库用：
// 在把 shell 输出交给模型之前压缩它，省掉「编译通过」「260 passed」这类只剩
// 噪声的 token。
//
// 这个包只做**保守**的那一小部分，因为过滤器有两种会撒谎的用法：
//
//  1. 过滤器是按「CLI 会注入参数」写的（go-test 要 -json、git-status 要
//     --porcelain）。库不注入，喂错形态的输出会得到**错误结论**：实测纯文本
//     go test 输出被压成 "No tests found"，git status 被压成 "On: 1 / no: 1"。
//     所以 Plan 会自己把 Inject 的参数补上，补不上就整条放弃。
//  2. 成功与失败要用不同策略：go-test 成功时 "260 passed, 0 failed" 是纯赚，
//     失败时它会连测试名和断言一起丢掉。所以调用方必须遵守「只在退出码 0 时
//     用 Apply 的结果，否则给原文」——本包不替它判断（引擎拿不到退出码）。
//
// 另外只对白名单（allow）里的过滤器动手：git-diff 默认会把 patch 换成
// diffstat，对要读代码的 agent 是信息丢失，不放进来。
package snip

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/edouard-claude/snip/filters"
	"github.com/edouard-claude/snip/pkg/engine"
	snipfilter "github.com/edouard-claude/snip/pkg/filter"
)

// allow 是「压缩之后语义严格更好」的白名单。
//
// 进不来的典型：git-diff（默认 patch → diffstat，模型要补丁时是丢信息）、
// git-log（未验证过各种形态）、以及任何会改变命令语义的注入。
// 宁可少省 token，也不能让模型拿到假结论。
var allow = map[string]bool{
	"go-test":    true, // go test ./... → go test -json ./...，成功时 "260 passed, 0 failed"
	"go-build":   true, // 无输出 = 编译通过 → "ok (compiled)"；有错误时保留前 40 行
	"go-vet":     true, // 无问题 → "ok (no issues)"
	"git-status": true, // --porcelain 的文件行 + 状态计数
}

// takesValue 是「后面那个 token 是它的值」的 flag（用于定位子命令）。
var takesValue = map[string]bool{
	"-C": true, "-c": true,
	"--git-dir": true, "--work-tree": true, "--namespace": true,
}

// Filterer 已经载入的过滤器集合。并发安全（只读）。
type Filterer struct {
	all    []snipfilter.Filter
	byName map[string]*snipfilter.Filter
}

// New 载入内置过滤器 + 额外目录里的 YAML（dirs 可为空），
// 与 snip CLI 的合并语义一致（同名覆盖）。
func New(dirs []string) (*Filterer, error) {
	all, err := snipfilter.LoadAll(filters.FS, dirs)
	if err != nil {
		return nil, err
	}
	f := &Filterer{all: all, byName: make(map[string]*snipfilter.Filter, len(all))}
	for i := range all {
		f.byName[all[i].Name] = &all[i]
	}
	return f, nil
}

// Names 返回白名单里**真的存在**的过滤器名（用于 --help / 日志）。
func (f *Filterer) Names() []string {
	if f == nil {
		return nil
	}
	var out []string
	for _, flt := range f.all {
		if allow[flt.Name] {
			out = append(out, flt.Name)
		}
	}
	return out
}

// Plan 是一条命令的执行计划。
type Plan struct {
	// Filter 是命中的过滤器名（白名单内）。
	Filter string
	// Command 是**实际要执行的命令行**：需要注入参数时已经加好。
	Command string
	// Original 是调用方原本要执行的命令行（写进结果里，便于排查）。
	Original string
	// Injected 是注入的参数（空 = 原样执行）。
	Injected []string
}

// Plan 分析一条 shell 命令行。ok=false 表示「别过滤，按原样执行」。
//
// 只接受单个简单命令：带管道、重定向、&&/||、命令替换、变量展开的一律放弃
// —— 那些情况下「命令的输出」已经不是过滤器假设的那个形态了。
func (f *Filterer) Plan(command string) (Plan, bool) {
	if f == nil {
		return Plan{}, false
	}
	tokens, ok := splitCommand(command)
	if !ok || len(tokens) == 0 {
		return Plan{}, false
	}
	flt, found := snipfilter.Lookup(f.all, tokens[0], tokens[1:])
	if !found || flt == nil || !allow[flt.Name] {
		return Plan{}, false
	}
	p := Plan{Filter: flt.Name, Command: command, Original: command}
	if flt.Inject == nil || len(flt.Inject.Args) == 0 {
		return p, true
	}
	// 注入必须落在子命令之后：`go test ./... -json` 会把 -json 当成包路径。
	idx := subcommandIndex(tokens, flt.Match.Subcommand.Values())
	if idx < 0 {
		// 认不出子命令位置就不敢改命令 —— 改错了比不过滤糟得多。
		return Plan{}, false
	}
	merged := make([]string, 0, len(tokens)+len(flt.Inject.Args))
	merged = append(merged, tokens[:idx+1]...)
	merged = append(merged, flt.Inject.Args...)
	merged = append(merged, tokens[idx+1:]...)
	p.Command = quoteTokens(merged)
	p.Injected = flt.Inject.Args
	return p, true
}

// Apply 把命令输出压成给模型看的形态。ok=false 表示「别用，给原文」。
//
// 调用方必须已经确认命令**成功**（退出码 0）：失败时这些过滤器会丢掉
// 测试名、断言和文件行号（见包注释）。
func (f *Filterer) Apply(p Plan, raw string) (string, bool) {
	if f == nil || p.Filter == "" {
		return "", false
	}
	flt := f.byName[p.Filter]
	if flt == nil {
		return "", false
	}
	out, err := engine.Apply(flt, raw)
	if err != nil {
		return "", false
	}
	// 过滤空了就别用它：空文本会让模型以为「什么也没输出」。
	if strings.TrimSpace(out) == "" {
		return "", false
	}
	return strings.TrimRight(out, "\n"), true
}

// rawDir 是压缩后原文的落盘目录。
func rawDir() string { return filepath.Join(os.TempDir(), "acp-agent-output") }

// Spill 把原文写到一个临时文件，返回路径。
//
// 压缩必然有损，模型要细节时得有地方查（结果里会给出这个路径）。
func Spill(raw string) (string, error) {
	dir := rawDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	path := filepath.Join(dir, "output-"+time.Now().Format("20060102-150405.000000000")+".log")
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		return "", err
	}
	return path, nil
}

// splitCommand 把命令行拆成 token，遇到 shell 元字符就放弃。
//
// 放弃是刻意的：`go test ./... | tail -5` 的输出已经不是 go test 的全貌，
// 过滤器按全貌写的 pipeline 会在半截输入上给出错数字。
func splitCommand(s string) ([]string, bool) {
	var (
		toks  []string
		cur   strings.Builder
		in    bool
		quote byte
	)
	flush := func() {
		if in {
			toks = append(toks, cur.String())
			cur.Reset()
			in = false
		}
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if quote == '\'' {
			if c == '\'' {
				quote = 0
				continue
			}
			cur.WriteByte(c)
			in = true
			continue
		}
		if quote == '"' {
			switch {
			case c == '"':
				quote = 0
			case c == '\\' && i+1 < len(s):
				i++
				cur.WriteByte(s[i])
				in = true
			case c == '`' || c == '$':
				// 命令替换 / 变量展开：执行结果不可预知
				return nil, false
			default:
				cur.WriteByte(c)
				in = true
			}
			continue
		}
		switch c {
		case '\'', '"':
			quote = c
			in = true
		case '\\':
			if i+1 < len(s) {
				i++
				cur.WriteByte(s[i])
				in = true
			}
		case ' ', '\t', '\n', '\r':
			flush()
		case '|', '&', ';', '<', '>', '(', ')', '`', '$':
			return nil, false
		default:
			cur.WriteByte(c)
			in = true
		}
	}
	if quote != 0 {
		return nil, false
	}
	flush()
	return toks, true
}

// subcommandIndex 找子命令 token 的下标（注入参数就插在它后面）。
//
// 认不出来返回 -1：宁可不注入，也不要把参数塞到错位置。
func subcommandIndex(tokens []string, values []string) int {
	if len(values) == 0 {
		return -1
	}
	want := make(map[string]bool, len(values))
	for _, v := range values {
		want[v] = true
	}
	skip := 0
	for i := 1; i < len(tokens); i++ {
		t := tokens[i]
		if skip > 0 {
			skip--
			continue
		}
		if want[t] {
			return i
		}
		if strings.HasPrefix(t, "-") {
			if takesValue[t] {
				skip = 1
			}
			continue
		}
		// 第一个既不是 flag 也不是目标子命令的 token：形态不认识。
		return -1
	}
	return -1
}

// quoteTokens 把 token 重新拼成命令行。
func quoteTokens(tokens []string) string {
	parts := make([]string, len(tokens))
	for i, t := range tokens {
		parts[i] = quoteOne(t)
	}
	return strings.Join(parts, " ")
}

// quoteOne 只在必要时加单引号。
func quoteOne(s string) string {
	if s == "" {
		return "''"
	}
	if !strings.ContainsAny(s, " \t\n'\"\\$&|;<>()*?[]#~!`") {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// HumanBytes 把字节数写成 205.5KB 这种形态（结果里给模型看）。
func HumanBytes(n int) string {
	switch {
	case n < 1024:
		return fmt.Sprintf("%dB", n)
	case n < 1024*1024:
		return fmt.Sprintf("%.1fKB", float64(n)/1024)
	default:
		return fmt.Sprintf("%.1fMB", float64(n)/(1024*1024))
	}
}
