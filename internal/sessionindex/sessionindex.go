// Package sessionindex 是历史会话的全文索引（跨项目、跨分区）。
//
// 主库（sessiondb）只存元数据列，正文是 data 列里整份 JSONL，任何查询都得先解码
// —— 161 MB / 298 条会话的量级，每次现扫要 1.5–3 s，只能做兜底。所以这里另建
// 一个独立索引库（默认 <DataDir>/session-index.db），把正文摊平成「一行一条消息」，
// 再用 SQLite 的 FTS5（trigram tokenizer）做子串检索：不需要中文分词，
// 3 个字以上就能匹配，毫秒级。
//
// 设计要点：
//   - 增量：按主库的 (updated_at, bytes) 比对，只有变化的会话才重新解码；
//   - 分区无关：所有 <sessionsRoot>/*/sessions.db 都扫，索引里记 lib（分区目录名），
//     主库删了会话就按 lib 清理，不会留幽灵结果；
//   - 工具输出（toolResult / bashExecution）单独标记 kind='tool'：体积大、噪音多，
//     默认不参与匹配，`--include-tools` 才放进来；
//   - trigram 的短板是 2 个字（"压缩""并发"）匹配不到，这时退回 LIKE 全扫。
package sessionindex

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	_ "modernc.org/sqlite"

	"github.com/leijux/acp-agent/internal/agent"
)

// schemaVersion 变化时整库重建（索引是派生物，重建的代价只是重扫一遍主库）。
const schemaVersion = "3"

// 单条消息入索引的文本上限。assistant 常整段贴文件，不截断会让索引膨胀几倍。
const (
	maxTextBytes    = 8 << 10
	maxToolBytes    = 2 << 10
	maxFTSResults   = 500
	defaultHitsPer  = 3
	defaultSessions = 10
)

// Index 是索引库句柄。并发安全（database/sql 连接池）。
type Index struct {
	db   *sql.DB
	path string
}

// Open 打开（必要时创建）索引库。
func Open(path string) (*Index, error) {
	if path == "" {
		return nil, errors.New("sessionindex: 索引路径为空")
	}
	if dir := filepath.Dir(path); dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, fmt.Errorf("sessionindex: 建目录: %w", err)
		}
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("sessionindex: 打开: %w", err)
	}
	db.SetMaxOpenConns(1) // 单写者：避免 SQLITE_BUSY 在大量 INSERT 里反复重试
	x := &Index{db: db, path: path}
	if err := x.migrate(); err != nil {
		db.Close()
		return nil, err
	}
	return x, nil
}

func (x *Index) Path() string { return x.path }
func (x *Index) Close() error {
	if x == nil || x.db == nil {
		return nil
	}
	return x.db.Close()
}

func (x *Index) migrate() error {
	stmts := []string{
		`PRAGMA journal_mode=WAL`,
		// 索引库是可重建的派生物：WAL 下 synchronous=NORMAL 不会弄坏库（最多少最后
		// 一个事务），但省掉了每次提交的 fsync。默认 FULL 在 6 万条 msg 的批量
		// 导入里是纯粹的浪费。
		`PRAGMA synchronous=NORMAL`,
		`PRAGMA busy_timeout=5000`,
		`PRAGMA temp_store=MEMORY`,
		`PRAGMA cache_size=-65536`, // 64MB 页缓存：建索引时最热的是 msgs 表
		`CREATE TABLE IF NOT EXISTS meta(k TEXT PRIMARY KEY, v TEXT)`,
		`CREATE TABLE IF NOT EXISTS sessions(
			id         TEXT PRIMARY KEY,
			lib        TEXT NOT NULL,       -- 分区目录名（sha1(root)[:12]），用于清理
			root       TEXT NOT NULL,
			title      TEXT,
			msgs       INTEGER,
			bytes      INTEGER,
			updated_at INTEGER,
			indexed_at INTEGER
		)`,
		`CREATE INDEX IF NOT EXISTS sessions_root ON sessions(root, updated_at DESC)`,
		// libs 存每个分区库的文件指纹：没变就整库跳过（333 个库逐个打开要 4-5 秒，
		// 全 stat 一遍只要几十毫秒）。
		`CREATE TABLE IF NOT EXISTS libs(lib TEXT PRIMARY KEY, fp TEXT NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS msgs(
			rid        INTEGER PRIMARY KEY,
			session_id TEXT NOT NULL,
			idx        INTEGER NOT NULL,    -- 会话内消息序号（原样保留，便于定位上下文）
			role       TEXT NOT NULL,
			kind       TEXT NOT NULL,       -- text | tool
			ts         INTEGER,
			text       TEXT NOT NULL,
			UNIQUE(session_id, idx)
		)`,
		`CREATE INDEX IF NOT EXISTS msgs_sid ON msgs(session_id)`,
		// external content：正文只存 msgs 一份，FTS 表用 rowid 引用。
		`CREATE VIRTUAL TABLE IF NOT EXISTS msgs_fts USING fts5(
			text, content='msgs', content_rowid='rid', tokenize='trigram'
		)`,
		// external content 表必须自己维护，触发器是最省心的一种（漏一条就永远搜不到）。
		`CREATE TRIGGER IF NOT EXISTS msgs_ai AFTER INSERT ON msgs BEGIN
			INSERT INTO msgs_fts(rowid, text) VALUES (new.rid, new.text);
		END`,
		`CREATE TRIGGER IF NOT EXISTS msgs_ad AFTER DELETE ON msgs BEGIN
			INSERT INTO msgs_fts(msgs_fts, rowid, text) VALUES('delete', old.rid, old.text);
		END`,
		`CREATE TRIGGER IF NOT EXISTS msgs_au AFTER UPDATE ON msgs BEGIN
			INSERT INTO msgs_fts(msgs_fts, rowid, text) VALUES('delete', old.rid, old.text);
			INSERT INTO msgs_fts(rowid, text) VALUES (new.rid, new.text);
		END`,
	}
	for _, s := range stmts {
		if _, err := x.db.Exec(s); err != nil {
			return fmt.Errorf("sessionindex: 建表: %w", err)
		}
	}
	var v string
	_ = x.db.QueryRow(`SELECT v FROM meta WHERE k='schema'`).Scan(&v)
	if v != schemaVersion {
		if err := x.dropAll(); err != nil {
			return err
		}
		if _, err := x.db.Exec(`INSERT INTO meta(k,v) VALUES('schema',?) ON CONFLICT(k) DO UPDATE SET v=excluded.v`, schemaVersion); err != nil {
			return fmt.Errorf("sessionindex: 写版本: %w", err)
		}
	}
	return nil
}

// dropAll 清空索引（--rebuild 与 schema 变更共用）。
func (x *Index) dropAll() error {
	// external content 表不能直接 DELETE（会报 "cannot DELETE from contentless/external
	// content fts5 table"，硬删还会把索引结构弄坏成 "database disk image is malformed"）。
	// 删 msgs 就行：触发器负责把对应 fts 行一起删；最后 rebuild 一次兜底。
	for _, s := range []string{`DELETE FROM msgs`, `DELETE FROM sessions`, `DELETE FROM libs`} {
		if _, err := x.db.Exec(s); err != nil {
			return fmt.Errorf("sessionindex: 清空: %w", err)
		}
	}
	if _, err := x.db.Exec(`INSERT INTO msgs_fts(msgs_fts) VALUES('rebuild')`); err != nil {
		return fmt.Errorf("sessionindex: 重建 fts: %w", err)
	}
	return nil
}

// Rebuild 清空索引后全量重建。
func (x *Index) Rebuild(sessionsRoot string) (Stats, error) {
	if err := x.dropAll(); err != nil {
		return Stats{}, err
	}
	// 全量重建是最大的一次批量写入，走 bulkFTS（关触发器 → 一次 rebuild）。
	var st Stats
	var err error
	berr := x.bulkFTS(func() error {
		st, err = x.Sync(sessionsRoot)
		return err
	})
	// dropAll 删掉的页 SQLite 不会自己还回来（删了 300MB 文件还是 372MB，
	// 实测 VACUUM 后 29MB、只要 1.8s）。只在全量重建后做：日常增量不动。
	if berr == nil {
		_, _ = x.db.Exec(`VACUUM`)
	}
	return st, berr
}

// Stats 是一次同步的统计。
type Stats struct {
	Libs      int           // 扫描到的分区库数
	Skipped   int           // 指纹没变、整库跳过的数
	Sessions  int           // 索引里的会话总数
	Reindexed int           // 重新索引的会话数
	Removed   int           // 从索引删掉的会话数（主库已不存在）
	Errs      []string      // 打不开/解不开的库与会话（不中断整体）
	Elapsed   time.Duration // 耗时
}

// Sync 增量同步：只重建 (updated_at, bytes) 变化过的会话，并清理主库里已删的。
//
// sessionsRoot 是 <DataDir>/sessions：每个子目录一个分区库（acp/ 子目录里是
// ACP 会话，格式不同，跳过）。
func (x *Index) Sync(sessionsRoot string) (st Stats, err error) {
	start := time.Now()
	entries, err := os.ReadDir(sessionsRoot)
	if err != nil {
		return st, fmt.Errorf("sessionindex: 读会话目录: %w", err)
	}

	seen := make(map[string]struct{})            // 主库里还在的 id（全局）
	mainIDs := make(map[string]map[string]bool) // lib → 主库里的 id 集合（用于差集清理）
	libOK := make(map[string]bool)             // 该库是否完整扫过（没扫完就不清理，防误删）
	defer func() { st.Elapsed = time.Since(start) }()

	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		lib := e.Name()
		dbPath := filepath.Join(sessionsRoot, lib, "sessions.db")
		if _, err := os.Stat(dbPath); err != nil {
			continue // 没建过会话的分区（只有 config 之类）
		}
		st.Libs++
		// 库级指纹：sessions.db 与其 WAL/共享内存文件都没变 → 整库跳过。
		// 333 个库逐个打开要 4-5 秒，全 stat 一遍只要几十毫秒。
		fp := libFingerprint(dbPath)
		var oldFP string
		_ = x.db.QueryRow(`SELECT fp FROM libs WHERE lib = ?`, lib).Scan(&oldFP)
		if oldFP != "" && oldFP == fp {
			st.Skipped++
			libOK[lib] = true // 目录还在：别被「分区消失」的清理误删
			continue
		}
		ids := make(map[string]bool)
		if _, err := x.scanLib(lib, dbPath, seen, ids, &st); err != nil {
			st.Errs = append(st.Errs, fmt.Sprintf("%s: %v", lib, err))
			continue
		}
		if _, err := x.db.Exec(`INSERT INTO libs(lib, fp) VALUES(?,?) ON CONFLICT(lib) DO UPDATE SET fp=excluded.fp`, lib, fp); err != nil {
			st.Errs = append(st.Errs, fmt.Sprintf("%s: 写指纹: %v", lib, err))
		}
		mainIDs[lib] = ids
		libOK[lib] = true
	}

	// 清理：索引里有、主库里已经没有的会话（按 lib 做差集）。
	// 只处理「完整扫过」的分区：打不开的库不能当作「会话全没了」。
	for lib, ids := range mainIDs {
		indexIDs, err := x.sessionIDsOfLib(lib)
		if err != nil {
			st.Errs = append(st.Errs, fmt.Sprintf("%s: 读索引: %v", lib, err))
			continue
		}
		for _, id := range indexIDs {
			if ids[id] {
				continue
			}
			if err := x.deleteSession(id); err != nil {
				st.Errs = append(st.Errs, fmt.Sprintf("%s/%s: 清理: %v", lib, id, err))
			} else {
				st.Removed++
			}
		}
	}
	// 主库整个分区都没了的（目录被删）：索引里按 lib 清干净。
	//
	// 必须跳过 pi| 前缀：那些 lib 属于 pi 的 jsonl 目录，不在 sessionsRoot 下，
	// 不跳的话每次 Sync 都会把 pi 的索引当成「分区已删」清掉、然后 SyncPi 再
	// 全量重建一遍 —— 实测一次 --search 因此跑了 6 分半。
	gones, _ := x.libs()
	for _, lib := range gones {
		if strings.HasPrefix(lib, PiLibPrefix) {
			continue
		}
		if _, ok := libOK[lib]; ok {
			continue
		}
		if _, err := os.Stat(filepath.Join(sessionsRoot, lib)); err == nil {
			continue // 目录还在，只是这次没扫到（上面的 Errs 会说明原因）
		}
		n, _ := x.deleteLib(lib)
		_, _ = x.db.Exec(`DELETE FROM libs WHERE lib=?`, lib)
		st.Removed += n
	}

	// 会话总数从索引里数：跳过的库也算在内。
	_ = x.db.QueryRow(`SELECT COUNT(*) FROM sessions`).Scan(&st.Sessions)
	return st, nil
}

// scanLib 扫一个分区库：逐个会话比对 (updated_at, bytes)，变化的重新索引。
func (x *Index) scanLib(lib, dbPath string, seen map[string]struct{}, ids map[string]bool, st *Stats) (int, error) {
	// busy_timeout：主进程可能正在写（WAL），瞬间的锁冲突不该让整库漏索引。
	db, err := sql.Open("sqlite", dbPath+"?_pragma=busy_timeout(3000)")
	if err != nil {
		return 0, err
	}
	defer db.Close()

	rows, err := db.Query(`SELECT id, root, title, messages, bytes, updated_at FROM sessions`)
	if err != nil {
		return 0, err
	}
	type meta struct {
		id, root, title string
		msgs            int
		bytes           int64
		updatedAt       int64
	}
	var list []meta
	for rows.Next() {
		var m meta
		if err := rows.Scan(&m.id, &m.root, &m.title, &m.msgs, &m.bytes, &m.updatedAt); err != nil {
			continue
		}
		list = append(list, m)
	}
	rows.Close()

	for _, m := range list {
		seen[m.id] = struct{}{}
		ids[m.id] = true
		var gotUpdated, gotBytes int64
		err := x.db.QueryRow(`SELECT updated_at, bytes FROM sessions WHERE id=?`, m.id).
			Scan(&gotUpdated, &gotBytes)
		if err == nil && gotUpdated == m.updatedAt && gotBytes == m.bytes {
			continue // 没变
		}
		data, err := loadData(db, m.id)
		if err != nil {
			st.Errs = append(st.Errs, fmt.Sprintf("%s/%s: %v", lib, m.id, err))
			continue
		}
		sess, err := agent.DecodeSession(data)
		if err != nil {
			st.Errs = append(st.Errs, fmt.Sprintf("%s/%s: 解码: %v", lib, m.id, err))
			continue
		}
		if err := x.putSession(lib, m.id, m.root, m.title, m.msgs, m.bytes, m.updatedAt, sess); err != nil {
			st.Errs = append(st.Errs, fmt.Sprintf("%s/%s: 写索引: %v", lib, m.id, err))
			continue
		}
		st.Reindexed++
	}
	return len(list), nil
}

func loadData(db *sql.DB, id string) ([]byte, error) {
	var data []byte
	if err := db.QueryRow(`SELECT data FROM sessions WHERE id=?`, id).Scan(&data); err != nil {
		return nil, err
	}
	if len(data) == 0 {
		return nil, errors.New("会话正文为空")
	}
	return data, nil
}

// putSession 用一个事务替换某会话的全部消息行（会话是 append-only，整条重建最省心）。
func (x *Index) putSession(lib, id, root, title string, msgs int, bytes int64, updatedAt int64, sess *agent.Session) error {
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

	for i, m := range sess.Messages() {
		role := string(m.Role())
		kind := "text"
		switch m.(type) {
		case *agent.ToolResultMessage, *agent.BashExecutionMessage:
			kind = "tool"
		case *agent.SystemMessage:
			continue // 系统提示/bootstrap 没有检索价值
		}
		text := agent.TextOf(m)
		if strings.TrimSpace(text) == "" {
			continue
		}
		if role == string(agent.RoleCompactionSummary) || role == string(agent.RoleBranchSummary) {
			kind = "tool" // 摘要是派生物，别让它们抢命中
		}
		// 工具输出**不入索引**：它占体积的大头（实测 pi 的 269MB 里绝大多数是工具
		// 输出），而真正要翻的是人说的话。一并省掉了「搜到一堆命令回显」的噪声。
		if kind == "tool" {
			continue
		}
		text = clipBytes(text, limitFor(kind))
		if _, err := ins.Exec(id, i, role, kind, m.Timestamp(), text); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`INSERT INTO sessions(id, lib, root, title, msgs, bytes, updated_at, indexed_at)
		VALUES(?,?,?,?,?,?,?,?)
		ON CONFLICT(id) DO UPDATE SET
			lib=excluded.lib, root=excluded.root, title=excluded.title, msgs=excluded.msgs,
			bytes=excluded.bytes, updated_at=excluded.updated_at, indexed_at=excluded.indexed_at`,
		id, lib, root, title, msgs, bytes, updatedAt, time.Now().UnixNano()); err != nil {
		return err
	}
	return tx.Commit()
}

func limitFor(kind string) int {
	if kind == "tool" {
		return maxToolBytes
	}
	return maxTextBytes
}

// clipBytes 按 UTF-8 边界截断（不能切出半个汉字，否则 FTS 与 snippet 都会乱）。
func clipBytes(s string, max int) string {
	if len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

func (x *Index) deleteSession(id string) error {
	if _, err := x.db.Exec(`DELETE FROM msgs WHERE session_id=?`, id); err != nil {
		return err
	}
	_, err := x.db.Exec(`DELETE FROM sessions WHERE id=?`, id)
	return err
}

func (x *Index) deleteLib(lib string) (int, error) {
	var n int
	_ = x.db.QueryRow(`SELECT COUNT(*) FROM sessions WHERE lib=?`, lib).Scan(&n)
	if _, err := x.db.Exec(`DELETE FROM msgs WHERE session_id IN (SELECT id FROM sessions WHERE lib=?)`, lib); err != nil {
		return 0, err
	}
	if _, err := x.db.Exec(`DELETE FROM sessions WHERE lib=?`, lib); err != nil {
		return 0, err
	}
	return n, nil
}

// sessionIDsOfLib 返回索引里某个分区记录的会话 id（与主库做差集用）。
func (x *Index) sessionIDsOfLib(lib string) ([]string, error) {
	rows, err := x.db.Query(`SELECT id FROM sessions WHERE lib = ?`, lib)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

func (x *Index) libs() ([]string, error) {
	rows, err := x.db.Query(`SELECT DISTINCT lib FROM sessions`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		rows.Scan(&s)
		out = append(out, s)
	}
	return out, rows.Err()
}

// ---------- 查询 ----------

// Query 是检索条件。
type Query struct {
	Text           string    // 关键词（≥3 字符走 FTS，2 字符退 LIKE）
	Root           string    // 限定项目（空 = 全部）；走 filepath.Clean + 小写归一
	Since          time.Time // 只看这段时间之后更新过的会话
	Role           string    // user | assistant | tool（空 = 不限）
	IncludeTools   bool      // 是否让工具输出参与匹配（默认不参与）
	Limit          int       // 返回多少个会话（默认 10）
	HitsPerSession int       // 每个会话最多几条命中（默认 3）
	Sort           string    // relevance（默认）| time
}

// Hit 是一条命中消息。
type Hit struct {
	SessionID string  `json:"session_id"`
	Index     int     `json:"idx"`
	Role      string  `json:"role"`
	Kind      string  `json:"kind"`
	Snippet   string  `json:"snippet"`
	Score     float64 `json:"score"`
}

// SessionHits 是一个会话的命中聚合。
type SessionHits struct {
	SessionID string    `json:"session_id"`
	Root      string    `json:"root"`
	Title     string    `json:"title"`
	UpdatedAt time.Time `json:"updated_at"`
	Msgs      int       `json:"msgs"`
	Hits      []Hit     `json:"hits"`
}

// Result 是检索结果。
type Result struct {
	Query    string        `json:"query"`
	Mode     string        `json:"mode"` // fts | like
	Total    int           `json:"total"`
	Sessions []SessionHits `json:"sessions"`
	Skipped  string        `json:"skipped,omitempty"`
}

// Search 执行检索。
func (x *Index) Search(q Query) (Result, error) {
	res := Result{Query: q.Text}
	text := strings.TrimSpace(q.Text)
	if text == "" {
		return res, errors.New("sessionindex: 查询词为空")
	}
	if q.Limit <= 0 {
		q.Limit = defaultSessions
	}
	if q.HitsPerSession <= 0 {
		q.HitsPerSession = defaultHitsPer
	}
	role := strings.ToLower(strings.TrimSpace(q.Role))

	// 公共过滤条件（s = sessions 别名，m = msgs 别名）。
	var conds []string
	var args []any
	if q.Root != "" {
		conds = append(conds, `s.root = ?`)
		args = append(args, normRoot(q.Root))
	}
	if !q.Since.IsZero() {
		conds = append(conds, `s.updated_at >= ?`)
		args = append(args, q.Since.UnixNano())
	}
	switch role {
	case "tool":
		conds = append(conds, `m.kind = 'tool'`)
	case "user", "assistant":
		conds = append(conds, `m.role = ?`)
		args = append(args, role)
		if !q.IncludeTools {
			conds = append(conds, `m.kind <> 'tool'`)
		}
	default:
		if !q.IncludeTools {
			conds = append(conds, `m.kind <> 'tool'`)
		}
	}
	where := ""
	if len(conds) > 0 {
		where = " AND " + strings.Join(conds, " AND ")
	}

	type raw struct {
		id      string
		idx     int
		role    string
		kind    string
		text    string
		updated int64
		root    string
		title   string
		msgs    int
		score   float64
	}
	var hits []raw

	if utf8.RuneCountInString(text) >= 3 {
		res.Mode = "fts"
		// 包成 phrase：既避免用户输入里的 FTS 元字符（- * " AND）改变语义，
		// 又正好符合「连续子串」的预期。
		phrase := `"` + strings.ReplaceAll(text, `"`, `""`) + `"`
		query := `SELECT m.session_id, m.idx, m.role, m.kind, m.text, s.updated_at, s.root, s.title, s.msgs,
			bm25(msgs_fts) AS score
			FROM msgs_fts JOIN msgs m ON m.rid = msgs_fts.rowid JOIN sessions s ON s.id = m.session_id
			WHERE msgs_fts MATCH ?` + where + `
			ORDER BY score LIMIT ?`
		params := append([]any{phrase}, args...)
		params = append(params, maxFTSResults)
		rows, err := x.db.Query(query, params...)
		if err != nil {
			return res, fmt.Errorf("sessionindex: 检索: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var r raw
			if err := rows.Scan(&r.id, &r.idx, &r.role, &r.kind, &r.text, &r.updated, &r.root, &r.title, &r.msgs, &r.score); err != nil {
				continue
			}
			if !containsFold(r.text, text) {
				continue // 见 containsFold 的注释：trigram 召回偏松
			}
			hits = append(hits, r)
		}
	} else {
		// trigram 至少要 3 个字符，2 字词（"压缩"）走 LIKE 全扫。161 MB 量级
		// 是几百毫秒，可接受；结果里标注 mode=like，让人知道这次没有走索引。
		res.Mode = "like"
		like := "%" + escapeLike(text) + "%"
		query := `SELECT m.session_id, m.idx, m.role, m.kind, m.text, s.updated_at, s.root, s.title, s.msgs, 0
			FROM msgs m JOIN sessions s ON s.id = m.session_id
			WHERE m.text LIKE ? ESCAPE '\'` + where + `
			LIMIT ?`
		params := append([]any{like}, args...)
		params = append(params, maxFTSResults)
		rows, err := x.db.Query(query, params...)
		if err != nil {
			return res, fmt.Errorf("sessionindex: 检索(LIKE): %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var r raw
			if err := rows.Scan(&r.id, &r.idx, &r.role, &r.kind, &r.text, &r.updated, &r.root, &r.title, &r.msgs, &r.score); err != nil {
				continue
			}
			hits = append(hits, r)
		}
	}
	res.Total = len(hits)
	if len(hits) == 0 {
		return res, nil
	}

	// 按会话聚合：会话内按得分（bm25 越小越相关），会话间按最佳得分或时间。
	bySession := make(map[string]*SessionHits)
	best := make(map[string]float64)
	order := make([]string, 0, 16)
	for _, h := range hits {
		sh, ok := bySession[h.id]
		if !ok {
			sh = &SessionHits{
				SessionID: h.id, Root: h.root, Title: h.title,
				UpdatedAt: time.Unix(0, h.updated), Msgs: h.msgs,
			}
			bySession[h.id] = sh
			best[h.id] = h.score
			order = append(order, h.id)
		}
		if h.score < best[h.id] {
			best[h.id] = h.score
		}
		if len(sh.Hits) < q.HitsPerSession {
			sh.Hits = append(sh.Hits, Hit{
				SessionID: h.id, Index: h.idx, Role: h.role, Kind: h.kind,
				Snippet: snippet(h.text, text, 160), Score: h.score,
			})
		}
	}
	if strings.EqualFold(q.Sort, "time") {
		sort.SliceStable(order, func(i, j int) bool {
			return bySession[order[i]].UpdatedAt.After(bySession[order[j]].UpdatedAt)
		})
	} else if res.Mode == "fts" {
		sort.SliceStable(order, func(i, j int) bool { return best[order[i]] < best[order[j]] })
	} else {
		sort.SliceStable(order, func(i, j int) bool {
			return bySession[order[i]].UpdatedAt.After(bySession[order[j]].UpdatedAt)
		})
	}
	for i, id := range order {
		if i >= q.Limit {
			break
		}
		res.Sessions = append(res.Sessions, *bySession[id])
	}
	return res, nil
}

// snippet 截取 query 附近的片段（前后各约 half 个字符），便于人看上下文。
func snippet(text, query string, width int) string {
	half := width / 2
	lower := strings.ToLower(text)
	pos := strings.Index(lower, strings.ToLower(query))
	if pos < 0 {
		return oneLine(text, width)
	}
	// 按 rune 定位（byte 偏移会切坏中文）
	startRune := utf8.RuneCountInString(text[:pos])
	runes := []rune(text)
	from := startRune - half
	if from < 0 {
		from = 0
	}
	to := startRune + utf8.RuneCountInString(query) + half
	if to > len(runes) {
		to = len(runes)
	}
	out := oneLine(string(runes[from:to]), width+16)
	if from > 0 {
		out = "…" + out
	}
	if to < len(runes) {
		out += "…"
	}
	return out
}

// oneLine 压掉换行与连续空白（表格/代码块进片段后会撑爆一行）。
func oneLine(s string, maxRunes int) string {
	s = strings.Join(strings.Fields(s), " ")
	r := []rune(s)
	if len(r) > maxRunes {
		return string(r[:maxRunes]) + "…"
	}
	return s
}

func escapeLike(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}

// normRoot 与 sessiondb.normRoot 一致（那边未导出）：Windows 折叠大小写。
// 索引里的 root 直接来自主库，主库的值已在写入时归一过（--search 前跑过一次性迁移）。
func normRoot(root string) string {
	p := filepath.Clean(root)
	if os.PathSeparator == '\\' {
		p = strings.ToLower(p)
	}
	return p
}

// MarshalResult 是 --json 的序列化入口（集中在一处，字段顺序稳定）。
func MarshalResult(res Result) ([]byte, error) { return json.MarshalIndent(res, "", "  ") }

// containsFold 做大小写不敏感的子串校验。
//
// 为什么必须有：FTS5 的 trigram tokenizer 把文本切成 3 字符滑动窗口，phrase 查询
// 的语义是「这些 trigram 都出现」，**不要求连续** —— 于是查「共同关键字」会把
// 「共同关键字节流」也召回（实测）。用户要的是子串，所以在 FTS 粗筛之后再做一次
// 精确校验；召回量本来就被 LIMIT 500 压着，这一步很快。
func containsFold(text, query string) bool {
	if query == "" {
		return true
	}
	return strings.Contains(strings.ToLower(text), strings.ToLower(query))
}

// libFingerprint 是分区库的「内容变过没有」指纹。
//
// 不能只看 sessions.db 的 mtime：SQLite 在 WAL 模式下，写入先落 -wal 文件，
// 主库文件在 checkpoint 之前可能一动不动 —— 只看主库会漏掉刚写进去的会话。
// 所以把 db / -wal / -shm 的大小与纳秒 mtime 拼起来。
func libFingerprint(dbPath string) string {
	var b strings.Builder
	for _, p := range []string{dbPath, dbPath + "-wal"} {
		st, err := os.Stat(p)
		if err != nil {
			b.WriteString("-;")
			continue
		}
		fmt.Fprintf(&b, "%d:%d;", st.Size(), st.ModTime().UnixNano())
	}
	return b.String()
}

// IsEmpty 报告索引里是否还没有任何会话（宿主据此决定要不要在后台建索引）。
func (x *Index) IsEmpty() (bool, error) {
	var n int
	if err := x.db.QueryRow(`SELECT COUNT(*) FROM sessions`).Scan(&n); err != nil {
		return false, err
	}
	return n == 0, nil
}

// bulkFTS 在**批量导入**期间关掉 FTS 触发器，导完一次性 rebuild。
//
// 为什么需要它：msgs 上的三个触发器会为每条 INSERT 逐条维护 trigram 索引。
// 实测把 pi 的 61817 条消息（269MB）灌进索引要 38 分 33 秒 —— 而单看解析只要
// 3.5 秒，其余全花在 6 万次「插入 + 逐条 FTS 更新」上。批量导完再 rebuild 一次
// 把索引建起来，省掉逐条维护的写放大。
//
// 注意 rebuild 是对整张 FTS 表（含主库那些会话）做，所以只在本次要重写大量
// 会话时才用；日常增量还是走触发器（一条一条维护，便宜）。
func (x *Index) bulkFTS(fn func() error) error {
	type trig struct{ name, sql string }
	var saved []trig
	rows, err := x.db.Query(`SELECT name, sql FROM sqlite_master WHERE type='trigger' AND tbl_name='msgs' AND sql IS NOT NULL`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var t trig
		if err := rows.Scan(&t.name, &t.sql); err == nil {
			saved = append(saved, t)
		}
	}
	rows.Close()
	for _, t := range saved {
		if _, err := x.db.Exec(`DROP TRIGGER IF EXISTS ` + t.name); err != nil {
			return fmt.Errorf("sessionindex: 关触发器 %s: %w", t.name, err)
		}
	}
	// 触发器关掉后 DELETE 不再连带删 FTS，但那无所谓：rebuild 会按 msgs 重建。
	ferr := fn()
	if _, err := x.db.Exec(`INSERT INTO msgs_fts(msgs_fts) VALUES('rebuild')`); err != nil {
		return fmt.Errorf("sessionindex: 重建 FTS: %w", err)
	}
	for _, t := range saved {
		if _, err := x.db.Exec(t.sql); err != nil {
			return fmt.Errorf("sessionindex: 恢复触发器 %s: %w", t.name, err)
		}
	}
	return ferr
}
