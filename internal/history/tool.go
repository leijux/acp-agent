// Package history 把历史会话索引（internal/sessionindex）暴露成 agent 的工具。
//
// 为什么工具不放在 internal/tools：那会形成 import 环
// （tools → sessionindex → agent → tools）。这里只依赖 tools 的接口，
// 由宿主（cmd / pkg）注册到 Registry 上。
//
// 语义与 `--search` 一致，但面向模型做了三处适配：
//   - 默认只搜**当前项目**（跨项目搜会把无关结论塞进上下文，用户需要时用 scope=all）；
//   - **排除当前会话**（搜到自己的对话既浪费 token 又容易自我循环）；
//   - 输出压到 6 KB 内，每条会话只给前 2 条命中片段。
package history

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/leijux/acp-agent/internal/sessionindex"
	"github.com/leijux/acp-agent/internal/tools"
)

// Options 是工具的依赖。
type Options struct {
	IndexPath    string // <DataDir>/session-index.db
	SessionsRoot string // <DataDir>/sessions
	// PiDir 是 pi.dev 的 session 目录（<piAgentDir>/sessions）：pi 兼容模式
	// 跑出来的对话只存在那里，不并进来就一条都搜不到。空 = 不索引 pi。
	PiDir string
	DefaultRoot  string // 不传 scope=all 时用的项目过滤（通常是当前工作目录）
	// Exclude 返回当前会话 id：搜到自己的话没意义。可以是动态的（/new 会换 id）。
	Exclude func() string
	// SyncInterval 是两次增量同步的最小间隔（默认 30s）：
	// 模型常常连着搜好几次，每次 300ms 的同步没必要。
	SyncInterval time.Duration
}

// Tool 是 history_search 的实现。
type Tool struct {
	opts Options

	mu       sync.Mutex
	idx      *sessionindex.Index
	lastSync time.Time
	busy     bool // 正在同步（只允许一个）
}

func NewTool(o Options) *Tool {
	if o.SyncInterval <= 0 {
		o.SyncInterval = 30 * time.Second
	}
	return &Tool{opts: o}
}

func (*Tool) Name() string { return "history_search" }

// Close 关闭底层索引库。宿主（Registry 的 cleanup）在会话/进程结束时调用：
// SQLite 连接不关，Windows 上索引文件会被占住（测试里表现为 TempDir 清理失败）。
func (t *Tool) Close() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.idx == nil {
		return nil
	}
	err := t.idx.Close()
	t.idx = nil
	return err
}

func (*Tool) Description() string {
	return "检索过去的历史会话（跨会话全文搜索，只索引人说的话与模型正文）。" +
		"用户说「上次那个」「之前讨论过」「我们不是定过吗」时先用它，别猜。" +
		"默认只搜当前项目；要看别的项目用 scope=all。" +
		"结果是会话摘要 + 命中片段（不是全文）：片段里的结论够用就直接引用，" +
		"不够再换一个更短的关键词搜一次 —— 不要反复换词试。" +
		"query 留空 = 不搜正文，按最近更新倒序列出会话（最近做过什么）；" +
		"要看某个会话的原文/最后的结论，用 session= 里的 id 调 history_read。"
}

func (*Tool) Parameters() map[string]any {
	return tools.Schema(map[string]any{
		"query": tools.Prop("string", "关键词（3 个字以上走索引，2 个字会退化成全表扫描）；留空 = 按时间倒序列出最近会话"),
		"scope": tools.PropEnum("string", "搜索范围：project（默认，当前项目）/ all（所有项目）", "project", "all"),
		"root":  tools.Prop("string", "显式指定项目路径（覆盖 scope）"),
		"since": tools.Prop("string", "只看这段时间之后更新过的会话：7d / 24h / 2w / 2026-12-01"),
		"role":  tools.PropEnum("string", "只看某类消息：user / assistant / tool", "user", "assistant", "tool"),
		"sort": tools.PropEnum("string", "排序：relevance（默认，按相关度）/ time（按最近更新）", "relevance", "time"),
		"limit": tools.PropInt("最多返回几个会话（默认 5）", 0),
		"hits":  tools.PropInt("每个会话最多几条命中片段（默认 2）", 0),
	})
}

// 只读：索引是独立文件，不改工作区。
func (*Tool) Mutates() bool         { return false }
func (*Tool) ConcurrencySafe() bool { return true }

func (t *Tool) Execute(ctx context.Context, a tools.Args) (tools.Result, error) {
	query := strings.TrimSpace(a.Str("query", ""))

	idx, ready, err := t.index()
	if err != nil {
		return tools.ErrorResult("历史索引不可用: %v", err), nil
	}
	if !ready {
		return tools.Result{Content: []tools.Block{{Kind: tools.KindText, Text: t.buildingHint()}}}, nil
	}

	limit := int(a.Int("limit", 0))
	if limit <= 0 {
		limit = 5
	}
	hits := int(a.Int("hits", 0))
	if hits <= 0 {
		hits = 2
	}

	since, err := parseSince(a.Str("since", ""))
	if err != nil {
		return tools.ErrorResult("%v", err), nil
	}

	root := strings.TrimSpace(a.Str("root", ""))
	if root == "" && !strings.EqualFold(a.Str("scope", ""), "all") {
		root = t.opts.DefaultRoot
	}

	// query 留空 = 不搜正文，按时间倒序列出最近会话（List 只读 sessions 表）。
	if query == "" {
		res, err := idx.List(sessionindex.Query{Root: root, Since: since, Limit: limit + 1})
		if err != nil {
			return tools.ErrorResult("列会话失败: %v", err), nil
		}
		shown := t.dropCurrent(res.Sessions)
		if len(shown) > limit {
			shown = shown[:limit]
		}
		if len(shown) == 0 {
			return tools.Result{Content: []tools.Block{{Kind: tools.KindText, Text: "（没有历史会话）"}}}, nil
		}
		return tools.Result{
			Content: []tools.Block{{Kind: tools.KindText, Text: renderList(res.Total, shown)}},
			Details: map[string]any{"sessions": len(shown), "total": res.Total, "mode": res.Mode},
		}, nil
	}

	res, err := idx.Search(sessionindex.Query{
		Text:           query,
		Root:           root,
		Since:          since,
		Role:           a.Str("role", ""),
		Sort:           a.Str("sort", ""),
		Limit:          limit + 1, // 多取一个：可能要靠排除当前会话
		HitsPerSession: hits,
	})
	if err != nil {
		return tools.ErrorResult("检索失败: %v", err), nil
	}

	shown := t.dropCurrent(res.Sessions)
	if len(shown) > limit {
		shown = shown[:limit]
	}

	if len(shown) == 0 {
		hint := "（没有匹配的历史会话）"
		if res.Mode == "like" {
			hint += "\n提示：2 个字只能全表扫描，换成 3 个字以上的关键词更准。"
		}
		return tools.Result{Content: []tools.Block{{Kind: tools.KindText, Text: hint}}}, nil
	}

	return tools.Result{
		Content: []tools.Block{{Kind: tools.KindText, Text: render(res, shown)}},
		Details: map[string]any{
			"sessions": len(shown),
			"total":    res.Total,
			"mode":     res.Mode,
		},
	}, nil
}

// dropCurrent 去掉当前会话（搜到自己的话没意义）。返回的切片复用入参的底层数组。
func (t *Tool) dropCurrent(in []sessionindex.SessionHits) []sessionindex.SessionHits {
	exclude := ""
	if t.opts.Exclude != nil {
		exclude = strings.TrimSpace(t.opts.Exclude())
	}
	out := in[:0]
	for _, s := range in {
		if exclude != "" && s.SessionID == exclude {
			continue
		}
		out = append(out, s)
	}
	return out
}

// index 打开索引库；第一次见到空索引时在后台建，不在工具调用里阻塞几十秒。
func (t *Tool) index() (*sessionindex.Index, bool, error) {
	t.mu.Lock()
	if t.idx == nil {
		idx, err := sessionindex.Open(t.opts.IndexPath)
		if err != nil {
			t.mu.Unlock()
			return nil, false, err
		}
		t.idx = idx
	}
	idx := t.idx
	t.mu.Unlock()

	empty, err := idx.IsEmpty()
	if err != nil {
		return idx, true, nil // 查不了就当有索引，让 Search 自己报错
	}
	if empty {
		t.backgroundSync()
		return idx, false, nil
	}
	// 增量同步：库级指纹命中的库直接跳过，通常 <300ms。同一时间只允许一个同步。
	if t.mu.Lock(); time.Since(t.lastSync) >= t.opts.SyncInterval && !t.busy {
		t.busy = true
		t.mu.Unlock()
		_, _ = idx.Sync(t.opts.SessionsRoot)
		_, _ = idx.SyncPi(t.opts.PiDir)
		t.mu.Lock()
		t.busy = false
		t.lastSync = time.Now()
		t.mu.Unlock()
	} else {
		t.mu.Unlock()
	}
	return idx, true, nil
}

// backgroundSync 在后台建索引（首次调用时）。不阻塞模型：下一次调用就能用。
func (t *Tool) backgroundSync() {
	t.mu.Lock()
	if t.busy {
		t.mu.Unlock()
		return
	}
	t.busy = true
	idx, root, piDir := t.idx, t.opts.SessionsRoot, t.opts.PiDir
	t.mu.Unlock()

	go func() {
		_, _ = idx.Sync(root)
		_, _ = idx.SyncPi(piDir)
		t.mu.Lock()
		t.busy = false
		t.lastSync = time.Now()
		t.mu.Unlock()
	}()
}

func (t *Tool) buildingHint() string {
	return "历史索引还没建好（第一次使用需要扫一遍所有会话库，约几十秒）。" +
		"已经在后台建了：先继续当前任务，过一会儿再搜一次；" +
		"或者让用户运行 `acp-agent --reindex`。"
}

// render 把结果压成模型友好的短文本（总量控制在 6KB 以内）。
func render(res sessionindex.Result, sessions []sessionindex.SessionHits) string {
	var b strings.Builder
	mode := "FTS"
	if res.Mode == "like" {
		mode = "LIKE"
	}
	fmt.Fprintf(&b, "%d 个会话 / %d 条命中（%s）\n", len(sessions), res.Total, mode)
	const maxBytes = 6 << 10
	for i, s := range sessions {
		if b.Len() > maxBytes {
			fmt.Fprintf(&b, "…（还有 %d 个会话未显示，用 limit 或更窄的 root/since 缩小范围）\n", len(sessions)-i)
			break
		}
		fmt.Fprintf(&b, "\n%d) %s · %s · %d 条消息 · %s\n",
			i+1, s.Root, s.UpdatedAt.Format("2006-01-02 15:04"), s.Msgs, clip(s.Title, 60))
		for _, h := range s.Hits {
			fmt.Fprintf(&b, "   #%d [%s] %s\n", h.Index, label(h), clip(h.Snippet, 200))
		}
		fmt.Fprintf(&b, "   session=%s\n", s.SessionID)
	}
	return b.String()
}

// renderList 是「无关键词」模式的输出：只要标题行 + session id（让模型接着调 history_read）。
func renderList(total int, sessions []sessionindex.SessionHits) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%d 个会话（按最近更新，共 %d 个）\n", len(sessions), total)
	const maxBytes = 6 << 10
	for i, s := range sessions {
		if b.Len() > maxBytes {
			fmt.Fprintf(&b, "…（还有 %d 个会话未显示，用 limit 或更窄的 root/since 缩小范围）\n", len(sessions)-i)
			break
		}
		fmt.Fprintf(&b, "\n%d) %s · %s · %d 条消息 · %s\n   session=%s\n",
			i+1, s.Root, s.UpdatedAt.Format("2006-01-02 15:04"), s.Msgs, clip(s.Title, 60), s.SessionID)
	}
	return b.String()
}

func label(h sessionindex.Hit) string {
	if h.Kind == "tool" {
		return "工具结果"
	}
	if h.Role == "user" {
		return "用户"
	}
	return "助手"
}

func clip(s string, maxRunes int) string {
	s = strings.Join(strings.Fields(s), " ")
	if s == "" {
		return "(无标题)"
	}
	r := []rune(s)
	if len(r) > maxRunes {
		return string(r[:maxRunes]) + "…"
	}
	return s
}

// parseSince 与 CLI 的 --since 同语义：7d / 24h / 2w / 2026-12-01。
func parseSince(s string) (time.Time, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, nil
	}
	if n := len(s); n > 1 {
		unit := s[n-1]
		var num float64
		if _, err := fmt.Sscanf(s[:n-1], "%g", &num); err == nil {
			switch unit {
			case 'd':
				return time.Now().Add(-time.Duration(num * 24 * float64(time.Hour))), nil
			case 'h':
				return time.Now().Add(-time.Duration(num * float64(time.Hour))), nil
			case 'w':
				return time.Now().Add(-time.Duration(num * 7 * 24 * float64(time.Hour))), nil
			}
		}
	}
	for _, layout := range []string{"2006-01-02", "2006-01-02 15:04", time.RFC3339} {
		if t, err := time.ParseInLocation(layout, s, time.Local); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("since 看不懂 %q（可用 7d / 24h / 2w / 2026-12-01）", s)
}
