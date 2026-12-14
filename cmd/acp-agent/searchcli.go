package main

// --search / --reindex：历史会话检索的 CLI 入口。
//
// 索引位置与主库分开（<DataDir>/session-index.db）：主库是「一会话一行 + 整份
// JSONL」，检索要的是「一行一条消息 + FTS」；混在一起会让每次写会话都背上
// 索引维护成本。详见 docs/history.md。

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/leijux/acp-agent/internal/sessionindex"
)

// 搜索用的默认值（与 sessionindex 里的保持一致，避免 CLI 与库各自为政）。
const (
	searchDefaultLimit = 10
	searchDefaultHits  = 3
)

// searchIndexPath 返回索引库路径。
func searchIndexPath() string { return filepath.Join(DataDir(), "session-index.db") }

// piSessionsDir 返回 pi.dev 的会话目录（<piAgentDir>/sessions）。不存在时返回空。
//
// 优先级：ACP_AGENT_PI_DIR（测试/多实例用）> ~/.pi/agent/sessions。
// 通过 pi 兼容模式（--mode json / --mode rpc）跑起来的对话只存在这里。
func piSessionsDir() string {
	if p := os.Getenv("ACP_AGENT_PI_DIR"); p != "" {
		if st, err := os.Stat(p); err == nil && st.IsDir() {
			return p
		}
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	dir := filepath.Join(home, ".pi", "agent", "sessions")
	if st, err := os.Stat(dir); err == nil && st.IsDir() {
		return dir
	}
	return ""
}

// sessionsRoot 返回主库根目录（每个子目录一个分区库）。
func sessionsRoot() string { return filepath.Join(DataDir(), "sessions") }

// searchOpts 是 --search 的全部参数。
type searchOpts struct {
	Text         string
	Root         string
	Since        string
	Role         string
	IncludeTools bool
	Limit        int
	Hits         int
	Sort         string
	JSON         bool
	Rebuild      bool
	Quiet        bool // 只同步不打印统计（--reindex 用）
}

// runSearch 执行「同步索引 → 查询 → 打印」。
func runSearch(ctx context.Context, out, errOut io.Writer, o searchOpts) error {
	idx, err := sessionindex.Open(searchIndexPath())
	if err != nil {
		return err
	}
	defer idx.Close()

	syncStart := time.Now()
	var st sessionindex.Stats
	if o.Rebuild {
		st, err = idx.Rebuild(sessionsRoot())
	} else {
		st, err = idx.Sync(sessionsRoot())
	}
	// pi 兼容模式的对话在 pi 自己的 jsonl 里（不在我们的 sessions.db），
	// 不并进来就等于「用 pi 跑的历史一条都搜不到」。
	if err == nil {
		if ps, perr := idx.SyncPi(piSessionsDir()); perr == nil {
			st.Libs += ps.Libs
			st.Skipped += ps.Skipped
			st.Reindexed += ps.Reindexed
			st.Removed += ps.Removed
			st.Errs = append(st.Errs, ps.Errs...)
		} else {
			st.Errs = append(st.Errs, perr.Error())
		}
	}
	if err != nil {
		return fmt.Errorf("建索引失败: %w", err)
	}
	for _, e := range st.Errs {
		fmt.Fprintf(errOut, "warning: 索引跳过 %s\n", e)
	}
	if !o.Quiet {
		fmt.Fprintf(errOut, "索引：%d 个库 / %d 条会话（重建 %d，跳过 %d，清理 %d，同步 %s）\n",
			st.Libs, st.Sessions, st.Reindexed, st.Skipped, st.Removed, time.Since(syncStart).Round(time.Millisecond))
	}
	if strings.TrimSpace(o.Text) == "" {
		return nil // --reindex：只同步
	}

	since, err := parseSince(o.Since)
	if err != nil {
		return err
	}
	qStart := time.Now()
	res, err := idx.Search(sessionindex.Query{
		Text:           o.Text,
		Root:           o.Root,
		Since:          since,
		Role:           o.Role,
		IncludeTools:   o.IncludeTools,
		Limit:          o.Limit,
		HitsPerSession: o.Hits,
		Sort:           o.Sort,
	})
	if err != nil {
		return err
	}
	if o.JSON {
		b, err := sessionindex.MarshalResult(res)
		if err != nil {
			return err
		}
		fmt.Fprintln(out, string(b))
		return nil
	}
	printSearchResult(out, res, time.Since(qStart))
	return nil
}

// printSearchResult 是人类可读的形态：会话聚合 + 每会话前几条命中。
func printSearchResult(w io.Writer, res sessionindex.Result, elapsed time.Duration) {
	if len(res.Sessions) == 0 {
		fmt.Fprintf(w, "没有匹配「%s」的会话（%s，%s）\n", res.Query, res.Mode, elapsed.Round(time.Millisecond))
		if res.Mode == "like" {
			fmt.Fprintln(w, "提示：2 个字走 LIKE 全表扫描；3 个字以上走 FTS 索引更快。")
		}
		return
	}
	mode := "FTS"
	if res.Mode == "like" {
		mode = "LIKE（2 字兜底）"
	}
	fmt.Fprintf(w, "找到 %d 个会话（%d 条命中，%s，%s）\n\n",
		len(res.Sessions), res.Total, mode, elapsed.Round(time.Millisecond))
	for _, s := range res.Sessions {
		title := s.Title
		if title == "" {
			title = "(无标题)"
		}
		fmt.Fprintf(w, "%s · %s · %d 条消息 · %s\n", s.Root, s.UpdatedAt.Format("2006-01-02 15:04"), s.Msgs, title)
		for _, h := range s.Hits {
			fmt.Fprintf(w, "  ↳ #%d [%s] %s\n", h.Index, roleLabel(h), h.Snippet)
		}
		fmt.Fprintf(w, "  （回复 --session %s 续聊）\n\n", s.SessionID)
	}
}

func roleLabel(h sessionindex.Hit) string {
	if h.Kind == "tool" {
		return "工具结果"
	}
	switch h.Role {
	case "user":
		return "你"
	case "assistant":
		return "助手"
	default:
		return h.Role
	}
}

// parseSince 解析 --since：7d / 24h / 2w / 2026-12-01（本地时区）。
func parseSince(s string) (time.Time, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, nil
	}
	if len(s) > 1 {
		unit := s[len(s)-1]
		if n, err := strconv.Atoi(s[:len(s)-1]); err == nil {
			switch unit {
			case 'd':
				return time.Now().Add(-time.Duration(n) * 24 * time.Hour), nil
			case 'h':
				return time.Now().Add(-time.Duration(n) * time.Hour), nil
			case 'w':
				return time.Now().Add(-time.Duration(n) * 7 * 24 * time.Hour), nil
			}
		}
	}
	for _, layout := range []string{"2006-01-02", "2006-01-02 15:04", time.RFC3339} {
		if t, err := time.ParseInLocation(layout, s, time.Local); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("--since 看不懂 %q（可用 7d / 24h / 2w / 2026-12-01）", s)
}
