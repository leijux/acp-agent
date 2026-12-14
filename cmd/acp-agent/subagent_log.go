package main

// 后台子代理任务的审计日志（`-r` 的子任务区靠它）。
//
// 为什么不用会话库：子代理以 `--no-session` 启动 —— 它们不落会话（这是有意的：
// 子代理只负责干活，产出通过结论回传，不该在主库/ACP 库里留下几十条
// 一次性的短会话）。但用户仍然需要「刚才那些 sub-* 都干了什么」，
// 所以单独记一条轻量日志：只记元数据（角色、任务、状态、耗时、工作区、
// 改动文件），不记对话正文。
//
// 一行一条 JSON（append-only），文件大了就地压缩成最近若干条。

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/leijux/acp-agent/internal/tools"
)

// subagentJobRecord 是日志里的一行。
type subagentJobRecord struct {
	ID       string    `json:"id"`
	Role     string    `json:"role"`
	Task     string    `json:"task"`
	Status   string    `json:"status"`
	Err      string    `json:"err,omitempty"`
	Parent   string    `json:"parent,omitempty"` // 主会话 id
	Root     string    `json:"root,omitempty"`   // 项目（用于 -r 过滤）
	Started  time.Time `json:"started"`
	Elapsed  int64     `json:"elapsedMs"`
	Tokens   int       `json:"tokens,omitempty"`
	ToolCall int       `json:"toolCalls,omitempty"`
	Worktree string    `json:"worktree,omitempty"`
	Branch   string    `json:"branch,omitempty"`
	Files    []string  `json:"files,omitempty"`
	Attempts int       `json:"attempts,omitempty"`
}

// subagentLogMaxBytes 超过这个大小就把文件重写成最近 subagentLogKeep 条。
const (
	subagentLogMaxBytes = 2 << 20
	subagentLogKeep     = 500
)

// subagentLogMu 串行化同进程内的追加（ACP 一个进程服务多会话，各自有 Manager）。
var subagentLogMu sync.Mutex

func subagentLogPath() string {
	dir := DataDir()
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, "subagent-jobs.jsonl")
}

// recordSubagentJob 返回 Manager.OnFinish 的回调：任务到终态时追加一行。
//
// parent 是主会话 id，root 是项目路径 —— `-r` 据此把这批子任务归到本项目下。
func recordSubagentJob(parent, root string) func(tools.SubagentJob) {
	return func(j tools.SubagentJob) {
		path := subagentLogPath()
		if path == "" {
			return
		}
		rec := subagentJobRecord{
			ID: j.ID, Role: j.Role, Task: clipText(j.Task, 200),
			Status: string(j.Status), Err: clipText(j.Err, 200),
			Parent: parent, Root: root,
			Started: j.Started, Elapsed: int64(j.Elapsed() / time.Millisecond),
			Tokens: j.Tokens, ToolCall: j.ToolCalls,
			Worktree: j.Worktree, Branch: j.Branch,
			Files: j.Files, Attempts: j.Attempts,
		}
		line, err := json.Marshal(rec)
		if err != nil {
			return
		}
		subagentLogMu.Lock()
		defer subagentLogMu.Unlock()
		f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		if err != nil {
			return
		}
		_, werr := f.Write(append(line, '\n'))
		// 必须先关：Windows 上不能重命名一个还打开着的文件（共享冲突），
		// 而 compactSubagentLog 要 rename 覆盖它。
		f.Close()
		if werr == nil {
			compactSubagentLog(path)
		}
	}
}

// compactSubagentLog 在文件过大时重写成最近若干条（调用方须持 subagentLogMu）。
func compactSubagentLog(path string) {
	st, err := os.Stat(path)
	if err != nil || st.Size() < subagentLogMaxBytes {
		return
	}
	recs := readSubagentLog(path, "")
	if len(recs) <= subagentLogKeep {
		return
	}
	recs = recs[:subagentLogKeep]
	tmp := path + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return
	}
	w := bufio.NewWriter(f)
	for i := len(recs) - 1; i >= 0; i-- { // recs 是倒序，写回时按时间正序
		if b, err := json.Marshal(recs[i]); err == nil {
			w.Write(append(b, '\n'))
		}
	}
	w.Flush()
	f.Close()
	os.Rename(tmp, path)
}

// readSubagentLog 读日志（最近在前）；root 非空时只留该项目的。
//
// 解析失败的行直接跳过：这是审计日志，坏一行不该让 -r 打不开。
func readSubagentLog(path, root string) []subagentJobRecord {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []subagentJobRecord
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		var rec subagentJobRecord
		if err := json.Unmarshal(sc.Bytes(), &rec); err != nil {
			continue
		}
		if root != "" && !strings.EqualFold(filepath.Clean(rec.Root), filepath.Clean(root)) {
			continue
		}
		out = append(out, rec)
	}
	// 倒序：最近的在最前（日志是 append 的，文件尾就是最新）。
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out
}

// loadSubagentJobs 读某个项目最近的子任务记录（最多 limit 条）。
func loadSubagentJobs(root string, limit int) []subagentJobRecord {
	recs := readSubagentLog(subagentLogPath(), root)
	if limit > 0 && len(recs) > limit {
		recs = recs[:limit]
	}
	return recs
}

// subagentJobLine 渲染成 -r 列表里的一行（不参与编号）。
func subagentJobLine(rec subagentJobRecord) string {
	task := clipText(strings.ReplaceAll(rec.Task, "\n", " "), 40)
	line := fmt.Sprintf("     [sub] %-10s %-8s %s  %s",
		rec.Role, rec.Status, rec.Started.Format("01-02 15:04"), task)
	if rec.Parent != "" {
		line += "  ← 父 " + rec.Parent
	}
	if rec.Worktree != "" {
		line += "  @" + rec.Worktree
	}
	return line
}

// clipText 按字符（不是字节）截断，避免把中文切半。
func clipText(s string, n int) string {
	if n <= 0 {
		return s
	}
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}
