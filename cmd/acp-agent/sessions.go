package main

import (
	"bufio"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/leijux/acp-agent/internal/agent"
	"github.com/leijux/acp-agent/internal/sessiondb"
)

// sessionStore 把会话按工作目录分区存进 SQLite。
//
// 为什么要分区：会话里全是「在这个项目里干了什么」的上下文，混在一个库里，
// `-c`（继续最近一次）会把 A 项目的对话接到 B 项目的请求上。
//
// 布局（与上游 billion-context 的 sessions/index.db 同构）：
//
//	<DataDir>/sessions/<sha1(root)[:12]>/.cwd          # 原始路径，方便人肉排查
//	<DataDir>/sessions/<sha1(root)[:12]>/sessions.db   # 一会话一行
//
// 换存储前是「一会话一个 JSONL 文件」：列 20 条会话要 ReadDir + 逐个 stat +
// 逐个解析，写一个会话要 open/write/rename 且没有跨进程保护。现在列表是一条
// 走索引的查询（标题/条数/大小都是列），写入是一次带 busy_timeout 的 upsert。
//
// 升级兼容：老目录里的 *.jsonl 会在第一次打开时导入（导入后改名为
// *.migrated，不重复解析），共享目录（升级前平铺的 sessions/*.jsonl）只在
// 本项目还没有任何会话时接上 —— 与换存储之前的回退语义一致。
type sessionStore struct {
	root string // 已绝对化的工作目录
}

func newSessionStore(root string) sessionStore {
	if abs, err := filepath.Abs(root); err == nil {
		root = abs
	}
	return sessionStore{root: filepath.Clean(root)}
}

// key 把工作目录映射成稳定的 12 位十六进制目录名。
// 不用路径本身做目录名：Windows 路径可能超过 260 字符，且会泄漏用户名。
func (s sessionStore) key() string {
	p := s.root
	if runtime.GOOS == "windows" {
		p = strings.ToLower(p) // D:\Proj 与 d:\proj 是同一个目录
	}
	sum := sha1.Sum([]byte(p))
	return hex.EncodeToString(sum[:])[:12]
}

// legacyDir 是升级前的共享会话目录。
func legacyDir() string { return filepath.Join(DataDir(), "sessions") }

// dir 返回本项目专属的会话目录（库文件所在目录）。
func (s sessionStore) dir() string { return filepath.Join(legacyDir(), s.key()) }

// db 打开（必要时创建）本项目的会话库，并完成一次性迁移。
//
// 每次调用都打开一个新句柄：会话操作是低频的（一轮对话一次），
// 常驻一个 *sql.DB 只会让退出路径更难收尾。WAL 下并发打开是安全的。
func (s sessionStore) db() (*sessiondb.DB, error) {
	dir := s.dir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	// 记录原始路径，纯给人看：反查哈希目录属于哪个项目。
	cwdFile := filepath.Join(dir, ".cwd")
	if _, err := os.Stat(cwdFile); err != nil {
		_ = os.WriteFile(cwdFile, []byte(s.root+"\n"), 0o644)
	}
	d, err := sessiondb.Open(dir)
	if err != nil {
		return nil, err
	}
	s.importLegacy(d)
	return d, nil
}

// newID 分配一个新的会话 id。
func (s sessionStore) newID() string { return s.newIDAt(time.Now()) }

// newIDAt 是同 newID，但时间由调用方给（测试用）。
//
// 时间戳重复不是理论风险：Windows 的时钟粒度可能让连续两次调用拿到**同一个**
// 纳秒值，于是第二个会话覆盖第一个（真机现象：两个会话只列得出 1 条，
// 读 `-r 2` 报「超出范围」）。撞了就加序号，不覆盖任何已存在的会话。
func (s sessionStore) newIDAt(now time.Time) string {
	base := "session-" + now.Format("20060102-150405.000000000")
	d, err := s.db()
	if err != nil {
		return base
	}
	defer d.Close()
	id := base
	for i := 1; ; i++ {
		taken, err := d.Has(id)
		if err != nil {
			// 读不出占用情况：用当前 id 写入（Save 是 upsert，不会凭空失败），
			// 总比因为一次查询错误就分不出 id 强。
			return id
		}
		if !taken {
			return id
		}
		id = fmt.Sprintf("%s-%d", base, i)
	}
}

// save 把会话写进库（没有消息时不写：与旧的「只有真产生内容才落盘」一致）。
func (s sessionStore) save(id string, sess *agent.Session) error {
	if id == "" {
		return errors.New("sessionStore: 空会话 id")
	}
	d, err := s.db()
	if err != nil {
		return err
	}
	defer d.Close()
	return d.SaveSession(id, s.root, sessionTitle(sess), sess)
}

// load 从库里读出会话。
func (s sessionStore) load(id string) (*agent.Session, error) {
	d, err := s.db()
	if err != nil {
		return nil, err
	}
	defer d.Close()
	return d.LoadSession(id)
}

// has 报告某个 id 是否已存在（读失败当作不存在：这里只用于「是否可直接用」）。
func (s sessionStore) has(id string) bool {
	d, err := s.db()
	if err != nil {
		return false
	}
	defer d.Close()
	ok, err := d.Has(id)
	return err == nil && ok
}

// latest 返回本项目最近更新的会话 id；本项目为空时回退旧共享目录。
func (s sessionStore) latest() string {
	d, err := s.db()
	if err != nil {
		return ""
	}
	defer d.Close()
	if id, ok, _ := d.Latest(s.root); ok {
		return id
	}
	return ""
}

// ---------- 列表与选择（-r） ----------

// maxSessionList 是列表条数上限：会话可能攒了几百个，一次全渲染会把真正
// 要的那些顶出屏幕。
const maxSessionList = 20

// sessionInfo 是会话列表里的一行（-r 的选择菜单用）。
type sessionInfo struct {
	ID       string
	ModTime  time.Time
	Bytes    int64
	Messages int
	// First 是首条用户消息的首行 60 字，用来帮人认出「哪个才是要的那个」。
	First string
}

// summary 是一行「几条消息 / 开头是什么」。
func (si sessionInfo) summary() string {
	s := fmt.Sprintf("%d 条", si.Messages)
	if si.First != "" {
		s += "  " + si.First
	}
	return s
}

// list 列出本项目的历史会话（最近更新在前）。
func (s sessionStore) list() []sessionInfo {
	d, err := s.db()
	if err != nil {
		return nil
	}
	defer d.Close()
	infos, err := d.List(s.root, maxSessionList)
	if err != nil {
		return nil
	}
	out := make([]sessionInfo, 0, len(infos))
	for _, in := range infos {
		out = append(out, sessionInfo{
			ID: in.ID, ModTime: in.UpdatedAt, Bytes: in.Bytes,
			Messages: in.Messages, First: in.Title,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ModTime.After(out[j].ModTime) })
	return out
}

// sessionTitle 取会话的首条用户消息首行，作为列表页标题（实现见
// agent.Session.Title，与 ACP 会话库共用同一套口径）。
func sessionTitle(sess *agent.Session) string { return sess.Title(60) }

// resolveResume 把 -r 的选择器解析成一个会话 id。
//
//	"2"    → 本项目第 2 条（1 = 最近，与列表序号一致）
//	"id"   → 原样返回（之后走 --session 那套加载：库里没有就新建同名会话）
//	""     → 打印列表后从 in 读一行：回车 = 最近一条，q = 不继续（返回空 = 新会话）
//
// in 为 nil 表示没有交互通道（-p / --acp / --mode rpc、stdin 不是终端）：
// 这种情况只能报错，不能去抢 stdin。
func resolveResume(sel string, store sessionStore, in *bufio.Reader, out io.Writer) (string, error) {
	if trimmed := strings.TrimSpace(sel); trimmed != "" {
		if n, err := strconv.Atoi(trimmed); err == nil {
			infos := store.list()
			if n < 1 || n > len(infos) {
				return "", fmt.Errorf("-r %s 超出范围（本项目有 %d 个会话，1 = 最近）", trimmed, len(infos))
			}
			return infos[n-1].ID, nil
		}
		return trimmed, nil
	}
	if in == nil {
		return "", errors.New("裸 -r 要交互终端才能选：请给编号（-r 2）或会话 id（-r session-…）")
	}

	infos := store.list()
	if len(infos) == 0 {
		fmt.Fprintf(out, "本项目还没有历史会话，直接开新会话\n")
		return "", nil
	}
	fmt.Fprintf(out, "本项目的历史会话（%d 个，1 = 最近）：\n", len(infos))
	for i, si := range infos {
		fmt.Fprintf(out, "  %2d  %s  %s\n", i+1, si.ModTime.Format("2006-01-02 15:04"), si.summary())
	}
	// 子任务：底部成组、不参与编号。
	//
	// 子代理以 --no-session 跑，所以这里读的是审计日志（subagent-jobs.jsonl），
	// 不是会话库 —— 它们没有可续聊的会话，只留「谁干了什么」。
	if subs := loadSubagentJobs(store.root, 10); len(subs) > 0 {
		fmt.Fprintf(out, "  -- 后台子任务（%d，不参与编号）-------------------------\n", len(subs))
		for _, rec := range subs {
			fmt.Fprintln(out, subagentJobLine(rec))
		}
	}
	fmt.Fprintf(out, "选择编号 [1]（q 取消）: ")

	line, err := in.ReadString('\n')
	if err != nil && line == "" {
		return "", fmt.Errorf("读取选择失败: %w", err)
	}
	switch line = strings.TrimSpace(line); line {
	case "q", "Q":
		fmt.Fprintln(out, "已取消，开新会话")
		return "", nil
	case "":
		return infos[0].ID, nil
	}
	n, cerr := strconv.Atoi(line)
	if cerr != nil || n < 1 || n > len(infos) {
		return "", fmt.Errorf("无效的选择 %q（1..%d，或 q 取消）", line, len(infos))
	}
	return infos[n-1].ID, nil
}

// ---------- 旧 JSONL 迁移 ----------

// importedMark 记录「旧文件已迁移」，避免每次打开都把目录扫一遍。
const importedMark = "legacy_jsonl_imported"

// importLegacy 把旧 JSONL 会话导进库（每个库只做一次）。
//
// 导入失败一律静默：迁移是尽力而为的兼容，不该让启动失败。
func (s sessionStore) importLegacy(d *sessiondb.DB) {
	if v, ok, _ := d.Meta(importedMark); ok && v == "1" {
		return
	}
	importJSONLDir(d, s.dir(), s.root)

	// 升级前的共享目录：只在本项目还没有任何会话时接上（与旧回退语义一致）。
	if list, err := d.List(s.root, 1); err == nil && len(list) == 0 {
		importJSONLDir(d, legacyDir(), s.root)
	}
	_ = d.SetMeta(importedMark, "1")
}

// importJSONLDir 把 dir 顶层的 *.jsonl 导进库；导成功的改名为 *.migrated。
func importJSONLDir(d *sessiondb.DB, dir, root string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".jsonl") {
			continue
		}
		path := filepath.Join(dir, e.Name())
		id := strings.TrimSuffix(e.Name(), ".jsonl")
		// 查重失败就跳过这个文件（而不是当成空 id 写进去覆盖已有会话）。
		if taken, herr := d.Has(id); herr != nil || taken {
			continue
		}
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		sess, err := agent.DecodeSession(data)
		if err != nil {
			// 坏会话不迁移，文件留着让人自己看。
			continue
		}
		if err := d.Save(id, root, sessionTitle(sess), len(sess.Messages()), data); err != nil {
			continue
		}
		_ = os.Rename(path, path+".migrated")
	}
}
