package sessionindex

// Pi（pi.dev / Multica）的会话是 jsonl，不在 acp-agent 的 sessions.db 里。
// 这造成一个很实际的缺口：**通过 pi 兼容模式（--mode json / --mode rpc）跑起来的
// 那些对话，history_search 一个都搜不到** —— 索引里只有我们自己的库。
//
// 这里把 <piAgentDir>/sessions 接进同一份索引：
//
//	<piAgentDir>/sessions/--C--Users-Maxwell--/2026-09-16T04-34-50-442Z_<uuid>.jsonl
//
// 每个文件一个会话；首行是 {"type":"session","cwd":...}，之后是 model_change /
// thinking_level_change / message 等条目，只有 message 有检索价值。

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// PiLibPrefix 把 pi 会话与 acp-agent 自己的分区（lib = sha1(root)[:12]）区分开。
// 前缀同时用于清理：libs 表里以它开头的、目录已消失的，整块删掉。
const PiLibPrefix = "pi|"

// piIndexVersion 进指纹：解析器升级（比如补上 toolCall/参数）后要让旧索引
// 自动失效重建，否则「文件没变」的指纹会让修正永远不生效。
const piIndexVersion = "4"

type piEntry struct {
	Type      string `json:"type"`
	Timestamp string `json:"timestamp"`
	Cwd       string `json:"cwd"`
	Message   *struct {
		Role    string `json:"role"`
		Content []struct {
			Type string          `json:"type"`
			Text string          `json:"text"`
			Name string          `json:"name"`
			Args json.RawMessage `json:"arguments"`
			Data json.RawMessage `json:"data"`
		} `json:"content"`
	} `json:"message"`
}

type piMsg struct {
	idx  int
	role string
	kind string
	ts   int64
	text string
}

// SyncPi 把 pi 的 sessions 目录并进索引。目录不存在时返回零值（调用方可忽略）。
func (x *Index) SyncPi(dir string) (Stats, error) {
	start := time.Now()
	var st Stats
	st.Elapsed = 0
	if dir == "" {
		return st, nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return st, nil
		}
		return st, fmt.Errorf("sessionindex: 读 pi 会话目录: %w", err)
	}
	defer func() { st.Elapsed = time.Since(start) }()

	// 估算本次要重写多少字节：超阈值的走批量路径（bulkFTS）。
	// 实测 pi 全量 269MB / 61817 条消息，逐条维护 FTS 触发器要 38 分 33 秒，
	// 而解析只要 3.5 秒 —— 时间全花在 6 万次「插入 + 逐条 FTS 更新」上。
	var pending int64
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		lib := PiLibPrefix + e.Name()
		sub := filepath.Join(dir, e.Name())
		fp := piDirFingerprint(sub)
		var oldFP string
		_ = x.db.QueryRow(`SELECT fp FROM libs WHERE lib = ?`, lib).Scan(&oldFP)
		if oldFP == fp {
			continue
		}
		if ents, err := os.ReadDir(sub); err == nil {
			for _, f := range ents {
				if info, err := f.Info(); err == nil && strings.HasSuffix(f.Name(), ".jsonl") {
					pending += info.Size()
				}
			}
		}
	}
	work := func() (Stats, error) { return x.syncPiWork(dir, entries) }
	if pending > 20<<20 {
		var inner Stats
		var ierr error
		berr := x.bulkFTS(func() error {
			inner, ierr = work()
			return ierr
		})
		inner.Elapsed = time.Since(start)
		return inner, berr
	}
	st2, err2 := work()
	st2.Elapsed = time.Since(start)
	return st2, err2
}

// syncPiWork 是 SyncPi 的主体（已假定有可能在 bulkFTS 内运行）。
func (x *Index) syncPiWork(dir string, entries []os.DirEntry) (Stats, error) {
	var st Stats

	scanned := make(map[string]bool, len(entries))
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		slug := e.Name()
		lib := PiLibPrefix + slug
		sub := filepath.Join(dir, slug)
		st.Libs++
		fp := piDirFingerprint(sub)
		var oldFP string
		_ = x.db.QueryRow(`SELECT fp FROM libs WHERE lib = ?`, lib).Scan(&oldFP)
		if oldFP != "" && oldFP == fp {
			st.Skipped++
			scanned[lib] = true
			continue
		}
		ids, err := x.scanPiLib(lib, slug, sub, &st)
		if err != nil {
			st.Errs = append(st.Errs, fmt.Sprintf("%s: %v", lib, err))
			continue
		}
		_, _ = x.db.Exec(`INSERT INTO libs(lib, fp) VALUES(?,?) ON CONFLICT(lib) DO UPDATE SET fp=excluded.fp`, lib, fp)
		// 差集清理：这个目录里已经删掉的 jsonl，索引里也要删
		if indexIDs, err := x.sessionIDsOfLib(lib); err == nil {
			for _, id := range indexIDs {
				if !ids[id] {
					if err := x.deleteSession(id); err == nil {
						st.Removed++
					}
				}
			}
		}
		scanned[lib] = true
	}
	// 整个目录都没了的
	gones, _ := x.libs()
	for _, lib := range gones {
		if !strings.HasPrefix(lib, PiLibPrefix) || scanned[lib] {
			continue
		}
		if _, err := os.Stat(filepath.Join(dir, strings.TrimPrefix(lib, PiLibPrefix))); err == nil {
			continue
		}
		n, _ := x.deleteLib(lib)
		_, _ = x.db.Exec(`DELETE FROM libs WHERE lib=?`, lib)
		st.Removed += n
	}
	_ = x.db.QueryRow(`SELECT COUNT(*) FROM sessions`).Scan(&st.Sessions)
	return st, nil
}
// scanPiLib 扫一个 slug 目录下的 jsonl，返回该目录里仍然存在的会话 id 集合。
func (x *Index) scanPiLib(lib, slug, dir string, st *Stats) (map[string]bool, error) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	ids := make(map[string]bool, len(ents))
	for _, e := range ents {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".jsonl") {
			continue
		}
		id := strings.TrimSuffix(name, ".jsonl")
		ids[id] = true
		path := filepath.Join(dir, name)
		root, title, rows, updated, bytes, err := parsePiFile(path)
		if err != nil {
			st.Errs = append(st.Errs, fmt.Sprintf("%s/%s: %v", lib, name, err))
			continue
		}
		if root == "" {
			root = piRootFromSlug(slug)
		}
		// 空会话（只有 model_change 之类）也要写：写 0 条消息的会话行会把旧索引
		// 覆盖掉；直接 continue 的话，内容被清空的会话会永远留着旧文本。
		if err := x.putPiSession(lib, id, root, title, rows, bytes, updated); err != nil {
			st.Errs = append(st.Errs, fmt.Sprintf("%s/%s: %v", lib, name, err))
			continue
		}
		st.Reindexed++
	}
	return ids, nil
}

// piDirFingerprint 是「目录内容指纹」：目录下所有 jsonl 的 (name,size,mtime)。
// 与主库的 libFingerprint 同一用途 —— 没变化的目录整块跳过。
func piDirFingerprint(dir string) string {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	parts := make([]string, 0, len(ents))
	for _, e := range ents {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".jsonl") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		parts = append(parts, fmt.Sprintf("%s:%d:%d", e.Name(), info.Size(), info.ModTime().UnixNano()))
	}
	if len(parts) == 0 {
		return ""
	}
	sort.Strings(parts)
	sum := 0
	for _, p := range parts {
		for i := 0; i < len(p); i++ {
			sum = sum*131 + int(p[i])
		}
	}
	return fmt.Sprintf("v%s-n%d-s%d", piIndexVersion, len(parts), sum)
}

// piRootFromSlug 从目录名反推工作目录：--C--Users-Maxwell-- → c:\users\maxwell。
// 只在文件里没有 session 头（cwd）时兜底。
func piRootFromSlug(slug string) string {
	s := strings.Trim(slug, "-")
	if s == "" {
		return ""
	}
	s = strings.ReplaceAll(s, "--", `\`)
	s = strings.ReplaceAll(s, "-", `\`)
	// `--C--Users--` → `C\Users`：盘符丢了冒号，补回来（真正的 root 通常来自
	// session 头的 cwd，这里只是没有头时的兜底）。
	if len(s) >= 2 && s[1] == '\\' && ((s[0] >= 'A' && s[0] <= 'Z') || (s[0] >= 'a' && s[0] <= 'z')) {
		s = s[:1] + ":" + s[1:]
	}
	return normRoot(s)
}

// parsePiFile 读一个 jsonl，返回会话元信息与可索引的消息行。
func parsePiFile(path string) (root, title string, rows []piMsg, updated, bytes int64, err error) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	if st, e := f.Stat(); e == nil {
		bytes = st.Size()
		updated = st.ModTime().UnixNano()
	}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64<<10), 8<<20) // 单行可能很大（附件/长文本）
	idx := 0
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) < 2 {
			continue
		}
		var e piEntry
		if json.Unmarshal(line, &e) != nil {
			continue
		}
		switch e.Type {
		case "session":
			root = normRoot(e.Cwd)
		case "message":
			if e.Message == nil || e.Message.Role == "system" {
				continue
			}
			kind := "text"
			if e.Message.Role == "toolResult" {
				kind = "tool" // 工具输出：include_tools 开关靠它
			}
			var b strings.Builder
			for _, c := range e.Message.Content {
				switch c.Type {
				case "text":
					b.WriteString(c.Text)
					b.WriteString("\n")
				case "toolCall", "tool_use":
					// pi 的写法是 toolCall（不是 Anthropic 的 tool_use）；参数也入库：
					// 模型搜「上次那条 grep 命令怎么写的」靠的就是这里。
					kind = "tool"
					fmt.Fprintf(&b, "🔧 %s %s\n", c.Name, clipBytes(string(c.Args), 2000))
				case "tool_result":
					kind = "tool"
					var s string
					if json.Unmarshal(c.Data, &s) == nil {
						b.WriteString(s)
					} else {
						b.WriteString(string(c.Data))
					}
					b.WriteString("\n")
				}
			}
			// 立刻截断：整份 jsonl 可能上百 MB，先攒原始文本再 clip 会把内存吃光。
			text := clipBytes(strings.TrimSpace(b.String()), limitFor(kind))
			if text == "" {
				continue
			}
			ts := updated
			if e.Timestamp != "" {
				if t, err := time.Parse(time.RFC3339Nano, e.Timestamp); err == nil {
					ts = t.UnixNano()
				}
			}
			if title == "" && e.Message.Role == "user" {
				title = oneLine(text, 60)
			}
			rows = append(rows, piMsg{idx: idx, role: e.Message.Role, kind: kind, ts: ts, text: text})
			idx++
		}
	}
	// Scanner 遇到超长行（>8MB）会中止：不能当成「文件就到这」，否则后面全丢。
	if err := sc.Err(); err != nil {
		return root, title, rows, updated, bytes, fmt.Errorf("读 %s: %w", filepath.Base(path), err)
	}
	return
}

// putPiSession 把一个 pi 会话写进索引（与 putSession 同一套表）。
func (x *Index) putPiSession(lib, id, root, title string, rows []piMsg, bytes, updated int64) error {
	tx, err := x.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM msgs WHERE session_id=?`, id); err != nil {
		return err
	}
	ins, err := tx.Prepare(`INSERT INTO msgs(session_id, idx, role, kind, ts, text) VALUES(?,?,?,?,?,?)`)
	if err != nil {
		return err
	}
	defer ins.Close()
	for _, m := range rows {
		if _, err := ins.Exec(id, m.idx, m.role, m.kind, m.ts, clipBytes(m.text, limitFor(m.kind))); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`INSERT INTO sessions(id, lib, root, title, msgs, bytes, updated_at, indexed_at)
		VALUES(?,?,?,?,?,?,?,?)
		ON CONFLICT(id) DO UPDATE SET
			lib=excluded.lib, root=excluded.root, title=excluded.title, msgs=excluded.msgs,
			bytes=excluded.bytes, updated_at=excluded.updated_at, indexed_at=excluded.indexed_at`,
		id, lib, root, title, len(rows), bytes, updated, time.Now().UnixNano()); err != nil {
		return err
	}
	return tx.Commit()
}
