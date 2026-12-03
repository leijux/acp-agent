// Package sessiondb 把会话存进 SQLite（对齐上游 billion-context 的
// sessions/index.db：一会话一行，而不是一会话一个 JSONL 文件）。
//
// 为什么换：
//   - 列会话要「按更新时间倒序 + 只看本项目」——文件系统只能全目录 ReadDir
//     再逐个 stat/解析，会话攒到几百个就明显慢；SQL 是一条走索引的查询。
//   - 写一个文件要 open/write/rename 三步，且没有跨进程保护；SQLite 一行
//     upsert 自带原子性与 busy_timeout 重试。
//   - 标题 / 条数 / 大小这些「列表页要显示的东西」可以物化成列，不必为了
//     画出 20 行列表把 20 个会话整个解析一遍。
//
// 存储格式：一行一个会话，`data` 是 agent.Session.Encode() 的 JSONL 字节流。
// 不拆成「每 entry 一行」是刻意的：会话树是整读整写的（活动分支、leaf、
// kernel state 是一个整体），拆表只会让一次恢复变成 N 次查询。
package sessiondb

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/leijux/acp-agent/internal/agent"
	_ "modernc.org/sqlite"
)

// FileName 是会话库文件名（与上游的 index.db 同构，叫得好认一点）。
const FileName = "sessions.db"

// Info 是会话列表里的一行。
type Info struct {
	ID        string
	Root      string
	Title     string
	Messages  int
	Bytes     int64
	CreatedAt time.Time
	UpdatedAt time.Time
}

// ErrNotFound 表示会话不存在。
var ErrNotFound = errors.New("sessiondb: 会话不存在")

// normRoot 归一化 root（工作目录）后再当分区键用。
//
// 为什么必须归一：`root` 是「这个会话属于哪个项目」的唯一依据，而同一个目录
// 有多种写法 —— 尾部斜杠、`.` / `..` 段、Windows 上的大小写。不归一的话，
// 同一个项目换个写法启动就会「库在、会话也在，但 root 列对不上」，表现为
// `-c` 报「没有可继续的历史会话」（真机踩法：cwd 是 `E:\go\proj`，用户
// 手写 `--root e:\go\proj`）。
//
// 大小写只在 Windows 折叠：Linux 上 `/tmp/A` 与 `/tmp/a` 是两个目录。
func normRoot(root string) string {
	if root == "" {
		return ""
	}
	p := filepath.Clean(root)
	if runtime.GOOS == "windows" {
		p = strings.ToLower(p)
	}
	return p
}

// DB 是会话库。并发安全（database/sql 负责连接池），可跨 goroutine 使用。
type DB struct {
	db   *sql.DB
	path string
}

// Open 打开（必要时创建）dir 下的会话库。
//
// dir 一般是「项目专属的会话目录」：DB 跟着项目走，-c（继续最近一次）就
// 不会把 A 项目的对话接到 B 项目的请求上 —— 这个分区语义和换存储之前一致。
func Open(dir string) (*DB, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, FileName)
	// WAL + busy_timeout：TUI 一边写、ACP 子代理一边读时不会撞 SQLITE_BUSY。
	dsn := path + "?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=synchronous(NORMAL)&_txlock=immediate"
	conn, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("sessiondb: 打开 %s: %w", path, err)
	}
	d := &DB{db: conn, path: path}
	if err := d.migrate(); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return d, nil
}

// Path 返回库文件路径（诊断用）。
func (d *DB) Path() string { return d.path }

// schemaVersion 是库结构版本（存在 `PRAGMA user_version`）。
//
// 没有它的话每次打开都要跑一遍 DDL：CREATE TABLE IF NOT EXISTS 看着无害，
// 但它要拿写锁 —— 而 CLI 每轮对话都会开一次库。
const schemaVersion = 1

func (d *DB) migrate() error {
	var v int
	if err := d.db.QueryRow(`PRAGMA user_version`).Scan(&v); err != nil {
		return fmt.Errorf("sessiondb: 读版本: %w", err)
	}
	if v >= schemaVersion {
		return nil
	}
	const schema = `
CREATE TABLE IF NOT EXISTS sessions (
    id         TEXT PRIMARY KEY,
    root       TEXT NOT NULL DEFAULT '',
    title      TEXT NOT NULL DEFAULT '',
    messages   INTEGER NOT NULL DEFAULT 0,
    bytes      INTEGER NOT NULL DEFAULT 0,
    data       BLOB NOT NULL,
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS sessions_root_updated ON sessions(root, updated_at DESC);
CREATE TABLE IF NOT EXISTS meta (
    key   TEXT PRIMARY KEY,
    value TEXT NOT NULL
);`
	if _, err := d.db.Exec(schema); err != nil {
		return fmt.Errorf("sessiondb: 建表: %w", err)
	}
	if _, err := d.db.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, schemaVersion)); err != nil {
		return fmt.Errorf("sessiondb: 写版本: %w", err)
	}
	return nil
}

// Close 关闭连接。
func (d *DB) Close() error { return d.db.Close() }

// Save 写入（或覆盖）一个会话：root 是工作目录，title 是列表页显示的首行，
// data 是 agent.Session.Encode() 的字节流。
//
// root 会经 normRoot 归一后存储：同一目录的不同写法（尾斜杠、Windows 大小写）
// 必须能被 List/Latest 用另一种写法查回来。
func (d *DB) Save(id, root, title string, messages int, data []byte) error {
	if id == "" {
		return errors.New("sessiondb: 空会话 id")
	}
	root = normRoot(root)
	// 纳秒时间戳：毫秒粒度下「同一毫秒内建的两个会话」会排不出先后。
	now := time.Now().UnixNano()
	_, err := d.db.Exec(`
INSERT INTO sessions(id, root, title, messages, bytes, data, created_at, updated_at)
VALUES(?,?,?,?,?,?,?,?)
ON CONFLICT(id) DO UPDATE SET
    root=excluded.root, title=excluded.title, messages=excluded.messages,
    bytes=excluded.bytes, data=excluded.data, updated_at=excluded.updated_at`,
		id, root, title, messages, int64(len(data)), data, now, now)
	if err != nil {
		return fmt.Errorf("sessiondb: 保存 %s: %w", id, err)
	}
	return nil
}

// SaveSession 是 Save 的便利版本（自己编码）。
func (d *DB) SaveSession(id, root, title string, s *agent.Session) error {
	data, err := s.Encode()
	if err != nil {
		return err
	}
	return d.Save(id, root, title, len(s.Messages()), data)
}

// Load 返回会话字节流（配合 agent.DecodeSession 使用）。
func (d *DB) Load(id string) ([]byte, error) {
	var data []byte
	err := d.db.QueryRow(`SELECT data FROM sessions WHERE id = ?`, id).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("sessiondb: 读取 %s: %w", id, err)
	}
	return data, nil
}

// LoadSession 读出并解码成 agent.Session。
func (d *DB) LoadSession(id string) (*agent.Session, error) {
	data, err := d.Load(id)
	if err != nil {
		return nil, err
	}
	return agent.DecodeSession(data)
}

// Has 报告会话是否存在。
//
// 读失败必须报错而不能当作「不存在」：调用方（newIDAt 避让重名、旧文件
// 导入前查重）拿 false 当作「这个 id 空着」，会把已有会话覆盖掉。
func (d *DB) Has(id string) (bool, error) {
	var n int
	if err := d.db.QueryRow(`SELECT COUNT(1) FROM sessions WHERE id = ?`, id).Scan(&n); err != nil {
		return false, fmt.Errorf("sessiondb: 查 %s: %w", id, err)
	}
	return n > 0, nil
}

// List 返回某个工作目录下的会话，最近更新的在前。
//
// root 走与 Save 同一套 normRoot，所以调用方不必自己对齐写法。
func (d *DB) List(root string, limit int) ([]Info, error) {
	if limit <= 0 {
		limit = 20
	}
	root = normRoot(root)
	rows, err := d.db.Query(`
SELECT id, root, title, messages, bytes, created_at, updated_at
FROM sessions WHERE root = ? ORDER BY updated_at DESC, rowid DESC LIMIT ?`, root, limit)
	if err != nil {
		return nil, fmt.Errorf("sessiondb: 列表: %w", err)
	}
	defer rows.Close()
	var out []Info
	for rows.Next() {
		var (
			it        Info
			createdAt int64
			updatedAt int64
		)
		if err := rows.Scan(&it.ID, &it.Root, &it.Title, &it.Messages, &it.Bytes, &createdAt, &updatedAt); err != nil {
			return nil, err
		}
		it.CreatedAt = time.Unix(0, createdAt)
		it.UpdatedAt = time.Unix(0, updatedAt)
		out = append(out, it)
	}
	return out, rows.Err()
}

// Latest 返回某个工作目录下最近更新的会话 id（没有时 ok=false）。
func (d *DB) Latest(root string) (string, bool, error) {
	var id string
	root = normRoot(root)
	// rowid 做次级序：同一纳秒内写入的两行也能有稳定先后。
	err := d.db.QueryRow(`SELECT id FROM sessions WHERE root = ? ORDER BY updated_at DESC, rowid DESC LIMIT 1`, root).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("sessiondb: 查最近会话: %w", err)
	}
	return id, true, nil
}

// Delete 删除一个会话（不存在不算错）。
func (d *DB) Delete(id string) error {
	if _, err := d.db.Exec(`DELETE FROM sessions WHERE id = ?`, id); err != nil {
		return fmt.Errorf("sessiondb: 删除 %s: %w", id, err)
	}
	return nil
}

// Meta 读一个键值（用于「旧 JSONL 只迁移一次」这类标记）。
func (d *DB) Meta(key string) (string, bool, error) {
	var v string
	err := d.db.QueryRow(`SELECT value FROM meta WHERE key = ?`, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return v, true, nil
}

// SetMeta 写一个键值。
func (d *DB) SetMeta(key, value string) error {
	_, err := d.db.Exec(`INSERT INTO meta(key, value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, key, value)
	return err
}
