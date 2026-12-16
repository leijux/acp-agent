package sessionindex

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Message 是索引里的一行原文（Read 的返回单元）。
type Message struct {
	SessionID string `json:"session_id"`
	Index     int    `json:"idx"`
	Role      string `json:"role"`
	Kind      string `json:"kind"`
	TS        int64  `json:"ts,omitempty"`
	Text      string `json:"text"`
	Truncated bool   `json:"truncated,omitempty"`
}

// ReadQuery 描述一次「取某会话的原文」。
type ReadQuery struct {
	SessionID string
	Role      string // user | assistant | tool（空 = 不限）
	From      int    // idx 下界（含）；<=0 表示从头
	To        int    // idx 上界（含）；<=0 表示不限（零值就是不限）
	Tail      int    // >0 时忽略 From/To/Limit，只取最后 Tail 条（仍按 idx 升序返回）
	Limit     int    // 最多几条（默认 defaultRead，上限 maxRead）
	MaxBytes  int    // 每条正文的字节上限（默认 maxReadBytes）
}

const (
	defaultRead  = 20
	maxRead      = 100
	maxReadBytes = 4 << 10
)

// List 按最近更新列出会话（不检索正文）。
//
// 与 Search 的分工：Search 是「找词」（必须有关键词，走 FTS）；List 是「不知道找什么
// 词，只想看看最近有哪些会话」—— 只读 sessions 表，不碰 FTS，几十毫秒。
func (x *Index) List(q Query) (Result, error) {
	res := Result{Mode: "list"}
	if q.Limit <= 0 {
		q.Limit = defaultSessions
	}
	var conds []string
	var args []any
	if q.Root != "" {
		conds = append(conds, `root = ?`)
		args = append(args, normRoot(q.Root))
	}
	if !q.Since.IsZero() {
		conds = append(conds, `updated_at >= ?`)
		args = append(args, q.Since.UnixNano())
	}
	where := ""
	if len(conds) > 0 {
		where = " WHERE " + strings.Join(conds, " AND ")
	}
	if err := x.db.QueryRow(`SELECT COUNT(*) FROM sessions`+where, args...).Scan(&res.Total); err != nil {
		return res, fmt.Errorf("sessionindex: 列会话: %w", err)
	}
	rows, err := x.db.Query(`SELECT id, root, title, msgs, updated_at FROM sessions`+where+
		` ORDER BY updated_at DESC LIMIT ?`, append(args, q.Limit)...)
	if err != nil {
		return res, fmt.Errorf("sessionindex: 列会话: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var sh SessionHits
		var updated int64
		if err := rows.Scan(&sh.SessionID, &sh.Root, &sh.Title, &sh.Msgs, &updated); err != nil {
			continue
		}
		sh.UpdatedAt = time.Unix(0, updated)
		res.Sessions = append(res.Sessions, sh)
	}
	return res, rows.Err()
}

// Read 取某会话的原文（msgs 表），走 msgs_sid 索引。
//
// 输出是「按 idx 升序」的切片：Tail 模式内部倒序取完会翻回正序，调用方不必关心。
// 空结果不是错误：会话存在但没有符合条件的消息时返回 (nil, nil)；
// 会话根本不在索引里才报错（否则模型会以为「这个会话是空的」，其实是 id 写错了）。
func (x *Index) Read(q ReadQuery) ([]Message, error) {
	id := strings.TrimSpace(q.SessionID)
	if id == "" {
		return nil, errors.New("sessionindex: session_id 为空")
	}
	if q.Limit <= 0 {
		q.Limit = defaultRead
	}
	if q.Limit > maxRead {
		q.Limit = maxRead
	}
	if q.MaxBytes <= 0 {
		q.MaxBytes = maxReadBytes
	}

	conds := []string{`session_id = ?`}
	args := []any{id}
	switch role := strings.ToLower(strings.TrimSpace(q.Role)); role {
	case "":
	case "tool":
		conds = append(conds, `kind = 'tool'`)
	case "user", "assistant":
		conds = append(conds, `role = ?`)
		args = append(args, role)
	default:
		return nil, fmt.Errorf("sessionindex: 未知 role %q（可用 user / assistant / tool）", q.Role)
	}

	tail := q.Tail > 0
	limit := q.Limit
	order := "ASC"
	if tail {
		limit = q.Tail
		if limit > maxRead {
			limit = maxRead
		}
		order = "DESC"
	} else {
		if q.From > 0 {
			conds = append(conds, `idx >= ?`)
			args = append(args, q.From)
		}
		if q.To > 0 {
			conds = append(conds, `idx <= ?`)
			args = append(args, q.To)
		}
	}

	rows, err := x.db.Query(`SELECT idx, role, kind, ts, text FROM msgs WHERE `+
		strings.Join(conds, " AND ")+` ORDER BY idx `+order+` LIMIT ?`, append(args, limit)...)
	if err != nil {
		return nil, fmt.Errorf("sessionindex: 读会话: %w", err)
	}
	msgs := make([]Message, 0, limit)
	for rows.Next() {
		var m Message
		var ts sql.NullInt64
		if err := rows.Scan(&m.Index, &m.Role, &m.Kind, &ts, &m.Text); err != nil {
			continue
		}
		m.SessionID = id
		if ts.Valid {
			m.TS = ts.Int64
		}
		if len(m.Text) > q.MaxBytes {
			m.Text = clipBytes(m.Text, q.MaxBytes) + "…（已截断）"
			m.Truncated = true
		}
		msgs = append(msgs, m)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("sessionindex: 读会话: %w", err)
	}
	// 还连接池一个空闲连接：MaxOpenConns=1，下面还要查会话是否存在。
	rows.Close()

	if tail {
		for i, j := 0, len(msgs)-1; i < j; i, j = i+1, j-1 {
			msgs[i], msgs[j] = msgs[j], msgs[i]
		}
	}
	if len(msgs) == 0 {
		var n int
		_ = x.db.QueryRow(`SELECT COUNT(*) FROM sessions WHERE id=?`, id).Scan(&n)
		if n == 0 {
			return nil, fmt.Errorf("sessionindex: 索引里没有会话 %q（id 写错了，或它已被清理 / 还没同步进来）", id)
		}
	}
	return msgs, nil
}
