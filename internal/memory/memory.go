// Package memory 是内嵌持久记忆引擎的进程内门面。
//
// 引擎（four-graph store + 意图自适应召回 + 重要性衰减）来自 mnemon
// (github.com/mnemon-dev/mnemon, Apache-2.0)，来源与改动清单见同目录的
// README.md（许可正文是 LICENSE）：
//
//	store/    SQLite 表结构与全部读写（含自动裁剪、软删除、oplog）
//	search/   关键词打分、意图判定、图召回（RRF 锚点 + beam search + 重排）
//	graph/    四类边的自动建立（temporal/entity/causal/semantic）与 BFS 邻域
//	model/    Insight / Edge 数据结构
//	embed/    Ollama / OpenAI 兼容嵌入客户端（可选，纯本机优先）
//
// 相对上游 CLI 的三处改动：
//
//  1. 不打印 JSON：每个动作返回结构体，输出格式交给调用方（工具层要中文短文本）；
//  2. 嵌入客户端只在打开时探测一次，且必须显式设了 MNEMON_EMBED_ENDPOINT 或
//     ACP_AGENT_MEMORY_EMBED 才启用 —— 上游每条命令探测一次 2s，对工具循环太贵；
//  3. 数据目录默认落在 acp-agent 自己的配置目录下，不碰 ~/.mnemon。
package memory

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/leijux/acp-agent/internal/memory/embed"
	"github.com/leijux/acp-agent/internal/memory/graph"
	"github.com/leijux/acp-agent/internal/memory/model"
	"github.com/leijux/acp-agent/internal/memory/search"
	"github.com/leijux/acp-agent/internal/memory/store"
)

const (
	// MaxContentLen 是单条记忆的字符上限（与上游一致）。
	MaxContentLen = 8000
	// MaxTags / MaxTagLen 是一条记忆的 tag 数量与长度上限。
	MaxTags   = 20
	MaxTagLen = 100
	// MaxEntities / MaxEntityLen 同上。
	MaxEntities  = 50
	MaxEntityLen = 200
	// DefaultLimit 是 recall/search 的默认返回条数。
	DefaultLimit = 10
	// MaxLimit 是 limit 上限。
	MaxLimit = 100
)

// Store 是一个打开的记忆库。
//
// 并发约定：Store 自己串行化所有动作（SQLite 单写 + 读操作要更新 access_count），
// 调用方不必加锁，但也不能指望并发吞吐 —— 记忆操作是低频的。
type Store struct {
	mu       sync.Mutex
	db       *store.DB
	embedder *embed.Client
	embedOK  bool
}

// Open 打开（必要时创建）dir 下的记忆库。
//
// dir 为空时用 DefaultDir()。db 文件是 dir/mnemon.db，沿用上游命名，
// 这样用户已有的 mnemon 库可以直接指过来。
func Open(dir string) (*Store, error) {
	if dir == "" {
		dir = DefaultDir()
	}
	if dir == "" {
		return nil, errors.New("无法确定记忆目录：请设置 ACP_AGENT_MEMORY_DIR")
	}
	db, err := store.Open(dir)
	if err != nil {
		return nil, fmt.Errorf("打开记忆库 %s: %w", dir, err)
	}
	s := &Store{db: db}
	// 只有显式配置了嵌入端点才探测：默认走纯本机关键词 + 图召回，不产生网络请求。
	if os.Getenv("MNEMON_EMBED_ENDPOINT") != "" || os.Getenv("ACP_AGENT_MEMORY_EMBED") != "" {
		s.embedder = embed.NewClientWithModel("")
		s.embedOK = s.embedder.Available()
		if s.embedOK {
			// 声明本进程的向量属于哪个模型：库里的向量按模型过滤，换模型后
			// 旧向量自动退出余弦计算（降级为关键词），而不是静默算成 0 分。
			db.SetEmbeddingModel(s.embedder.Model())
			// 另一个进程可能用不同目录/库，但同一个库只能有一种模型；不一致时
			// 记录一次，便于排查“明明配了向量却召回不到”的情况。
			if other := db.StoredEmbeddingModel(); other != "" && other != s.embedder.Model() {
				db.LogOp("embed-model-mismatch", "", fmt.Sprintf("库内向量模型=%s，当前=%s（旧向量已跳过）", other, s.embedder.Model()))
			}
		}
	}
	return s, nil
}

// DefaultDir 返回默认数据目录：ACP_AGENT_MEMORY_DIR 优先，否则
// 与 config.json 同级的 memory/（Windows: %AppData%\acp-agent\memory）。
func DefaultDir() string {
	if p := os.Getenv("ACP_AGENT_MEMORY_DIR"); p != "" {
		return p
	}
	if p := os.Getenv("ACP_AGENT_CONFIG_DIR"); p != "" {
		return filepath.Join(p, "memory")
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, "acp-agent", "memory")
}

// Close 关闭数据库。
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db == nil {
		return nil
	}
	err := s.db.Close()
	s.db = nil
	return err
}

// Path 返回数据库文件路径。
func (s *Store) Path() string {
	if s.db == nil {
		return ""
	}
	return s.db.Path()
}

// HasEmbeddings 报告是否启用了向量信号（配置了可用的嵌入端点）。
func (s *Store) HasEmbeddings() bool { return s.embedOK }

// RememberInput 是一条待写入的记忆。
type RememberInput struct {
	Content    string
	Category   string // preference|decision|fact|insight|context|general
	Importance int    // 1-5，0 表示默认 3
	Tags       []string
	Entities   []string
	Source     string // user|agent|external
}

// RememberResult 是写入结果，对齐上游 remember 的 JSON 字段语义。
type RememberResult struct {
	ID                  string                    `json:"id"`
	Action              string                    `json:"action"` // added | skipped
	DiffSuggestion      string                    `json:"diff_suggestion"`
	ReplacedID          string                    `json:"replaced_id,omitempty"`
	Category            string                    `json:"category"`
	Importance          int                       `json:"importance"`
	Tags                []string                  `json:"tags"`
	Entities            []string                  `json:"entities"`
	CreatedAt           time.Time                 `json:"created_at"`
	Edges               graph.EdgeStats           `json:"edges_created"`
	SemanticCandidates  []graph.SemanticCandidate `json:"semantic_candidates"`
	CausalCandidates    []graph.CausalCandidate   `json:"causal_candidates"`
	Embedded            bool                      `json:"embedded"`
	EffectiveImportance float64                   `json:"effective_importance"`
	AutoPruned          []string                  `json:"auto_pruned_ids"`
}

// Remember 写入一条记忆：去重判定 → 单事务写节点/嵌入/四类边/有效重要性/自动裁剪。
func (s *Store) Remember(ctx context.Context, in RememberInput) (*RememberResult, error) {
	content := strings.TrimSpace(in.Content)
	if content == "" {
		return nil, errors.New("content 不能为空")
	}
	// 按 rune 计，与工具 schema 里的「≤8000 字符」一致：用 len() 数字节的话
	// 中文只能写到 2666 字，模型按说明写到 8000 字会被平白拒掉。
	if n := utf8.RuneCountInString(content); n > MaxContentLen {
		return nil, fmt.Errorf("content 太长（%d 字符，上限 %d）：请拆成多条", n, MaxContentLen)
	}
	cat := model.Category(strings.TrimSpace(in.Category))
	if cat == "" {
		cat = model.CategoryGeneral
	}
	if !model.ValidCategories[cat] {
		return nil, fmt.Errorf("category %q 非法；可用：preference, decision, fact, insight, context, general", in.Category)
	}
	importance := in.Importance
	if importance == 0 {
		importance = 3
	}
	if importance < 1 || importance > 5 {
		return nil, fmt.Errorf("importance 必须是 1-5，收到 %d", importance)
	}
	tags, err := normalizeList(in.Tags, MaxTags, MaxTagLen, "tag")
	if err != nil {
		return nil, err
	}
	entities, err := normalizeList(in.Entities, MaxEntities, MaxEntityLen, "entity")
	if err != nil {
		return nil, err
	}
	source := strings.TrimSpace(in.Source)
	if source == "" {
		source = "agent"
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db == nil {
		return nil, errors.New("记忆库已关闭")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	now := time.Now().UTC()
	insight := &model.Insight{
		ID:         uuid.New().String(),
		Content:    content,
		Category:   cat,
		Importance: importance,
		Tags:       tags,
		Entities:   entities,
		Source:     source,
		CreatedAt:  now,
		UpdatedAt:  now,
	}

	// 1. 嵌入在事务之外算：HTTP 调用不该占着数据库锁。
	var embeddingBlob []byte
	var embeddingVec []float64
	if s.embedOK {
		if vec, eerr := s.embedder.Embed(content); eerr == nil {
			embeddingVec = vec
			embeddingBlob = embed.SerializeVector(vec)
		}
	}

	// 2. 查重（只读，事务之前）。embedCache 同时给 diff、图引擎与语义候选复用。
	var embedCache graph.EmbedCache
	if s.embedOK {
		if all, eerr := s.db.GetAllEmbeddings(); eerr == nil && len(all) > 0 {
			embedCache = make(graph.EmbedCache, len(all))
			for _, e := range all {
				if v := embed.DeserializeVector(e.Embedding); v != nil {
					embedCache[e.ID] = v
				}
			}
		}
	}

	all, err := s.db.GetAllActiveInsights()
	if err != nil {
		return nil, fmt.Errorf("读取已有记忆: %w", err)
	}
	opts := search.DiffOptions{Limit: 5, NewEmbedding: embeddingVec}
	for id, v := range embedCache {
		opts.ExistingEmbed = append(opts.ExistingEmbed, search.EmbeddedItem{ID: id, Embedding: v})
	}
	diff := search.Diff(all, content, opts)

	// 相似度分不清「同一件事」还是「两件很像的事」：只有逐字节相同才跳过写入，
	// 其余一律保留并把 diff 建议交回给模型判断（上游也是这个结论）。
	if dupID := search.FindExactDuplicateID(all, content); dupID != "" {
		s.db.LogOp("diff-skip", insight.ID, "duplicate of "+dupID)
		return &RememberResult{
			ID:             insight.ID,
			Action:         "skipped",
			DiffSuggestion: string(search.DiffDuplicate),
			ReplacedID:     dupID,
			Category:       string(cat),
			Importance:     importance,
			Tags:           tags,
			Entities:       entities,
			CreatedAt:      now,
		}, nil
	}

	// 3. 写入：一个事务里完成，失败整体回滚。
	var (
		edgeStats graph.EdgeStats
		eff       float64
		pruned    []string
		embedded  bool
	)
	err = s.db.InTransaction(func() error {
		if ierr := s.db.InsertInsight(insight); ierr != nil {
			return fmt.Errorf("写入记忆: %w", ierr)
		}
		if embeddingBlob != nil {
			if ierr := s.db.UpdateEmbeddingWithModel(insight.ID, embeddingBlob, s.embedder.Model()); ierr != nil {
				return fmt.Errorf("写入嵌入: %w", ierr)
			}
			embedded = true
			if embedCache != nil {
				embedCache[insight.ID] = embeddingVec
			}
		}
		engine := graph.NewEngine(s.db, embedCache)
		edgeStats = engine.OnInsightCreated(insight)
		if len(insight.Entities) > 0 {
			if ierr := s.db.UpdateEntities(insight.ID, insight.Entities); ierr != nil {
				return fmt.Errorf("更新实体: %w", ierr)
			}
		}
		eff, _ = s.db.RefreshEffectiveImportance(insight.ID)
		// 超容量时裁剪最不重要的（排除刚写入的这条）。
		pruned, err = s.db.AutoPruneWithResult(store.MaxInsightsLimit(), []string{insight.ID}, insight.ID)
		if err != nil {
			return fmt.Errorf("自动裁剪: %w", err)
		}
		s.db.LogOp("remember", insight.ID, insight.Content)
		return nil
	})
	if err != nil {
		return nil, err
	}

	semanticCandidates := graph.FindSemanticCandidates(s.db, insight, embedCache)
	if semanticCandidates == nil {
		semanticCandidates = []graph.SemanticCandidate{}
	}
	causalCandidates := graph.FindCausalCandidates(s.db, insight)
	if causalCandidates == nil {
		causalCandidates = []graph.CausalCandidate{}
	}
	return &RememberResult{
		ID:                  insight.ID,
		Action:              "added",
		DiffSuggestion:      string(diff.Suggestion),
		Category:            string(cat),
		Importance:          importance,
		Tags:                tags,
		Entities:            insight.Entities,
		CreatedAt:           now,
		Edges:               edgeStats,
		SemanticCandidates:  semanticCandidates,
		CausalCandidates:    causalCandidates,
		Embedded:            embedded,
		EffectiveImportance: eff,
		AutoPruned:          pruned,
	}, nil
}

// Link 在两段记忆之间建一条边。无向边双向各写一次（有向的 supersedes 只写一次）。
func (s *Store) Link(ctx context.Context, sourceID, targetID, edgeType string, weight float64, meta map[string]string) error {
	sourceID = strings.TrimSpace(sourceID)
	targetID = strings.TrimSpace(targetID)
	if sourceID == "" || targetID == "" {
		return errors.New("source_id 与 target_id 都不能为空")
	}
	if sourceID == targetID {
		return errors.New("source_id 与 target_id 相同")
	}
	et := model.EdgeType(strings.TrimSpace(edgeType))
	if et == "" {
		et = model.EdgeSemantic
	}
	if !model.ValidEdgeTypes[et] {
		return fmt.Errorf("edge_type %q 非法；可用：%s", edgeType, strings.Join(model.EdgeTypeNames(), ", "))
	}
	if weight < 0 || weight > 1 {
		return fmt.Errorf("weight 必须在 0-1 之间，收到 %.2f", weight)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db == nil {
		return errors.New("记忆库已关闭")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	fullSrc, err := s.resolveID(sourceID)
	if err != nil {
		return err
	}
	fullDst, err := s.resolveID(targetID)
	if err != nil {
		return err
	}
	sourceID, targetID = fullSrc, fullDst
	if src, err := s.db.GetInsightByID(sourceID); err != nil || src == nil {
		return fmt.Errorf("source 记忆 %s 不存在", sourceID)
	}
	if tgt, err := s.db.GetInsightByID(targetID); err != nil || tgt == nil {
		return fmt.Errorf("target 记忆 %s 不存在", targetID)
	}
	metadata := map[string]string{"created_by": "agent"}
	for k, v := range meta {
		metadata[k] = v
	}
	now := time.Now().UTC()
	if err := s.db.InsertEdge(&model.Edge{
		SourceID: sourceID, TargetID: targetID, EdgeType: et,
		Weight: weight, Metadata: metadata, CreatedAt: now,
	}); err != nil {
		return fmt.Errorf("建立边 %s→%s: %w", sourceID, targetID, err)
	}
	if !et.IsDirected() {
		if err := s.db.InsertEdge(&model.Edge{
			SourceID: targetID, TargetID: sourceID, EdgeType: et,
			Weight: weight, Metadata: metadata, CreatedAt: now,
		}); err != nil {
			return fmt.Errorf("建立边 %s→%s: %w", targetID, sourceID, err)
		}
	}
	s.db.LogOp("link", sourceID, fmt.Sprintf("%s→%s type=%s weight=%.2f", sourceID, targetID, et, weight))
	return nil
}

// Recall 做意图自适应召回（关键词 + 图扩散 + 可选向量）。
func (s *Store) Recall(ctx context.Context, query string, limit int, intent string) (search.RecallResponse, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return search.RecallResponse{}, errors.New("query 不能为空")
	}
	limit = clampLimit(limit)

	var override *search.Intent
	if strings.TrimSpace(intent) != "" {
		parsed, err := search.IntentFromString(strings.TrimSpace(intent))
		if err != nil {
			return search.RecallResponse{}, err
		}
		override = &parsed
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db == nil {
		return search.RecallResponse{}, errors.New("记忆库已关闭")
	}
	if err := ctx.Err(); err != nil {
		return search.RecallResponse{}, err
	}

	var vec []float64
	if s.embedOK {
		vec, _ = s.embedder.Embed(query)
	}
	all, err := s.db.GetAllActiveInsights()
	if err != nil {
		return search.RecallResponse{}, err
	}
	// 已知实体表让实体抽取只认库里出现过的词，避免「的/了」这类噪声成为锚点。
	entities := graph.ExtractEntitiesIndexed(query, store.KnownEntities(all))
	resp, err := search.IntentAwareRecallFrom(s.db, all, query, vec, entities, limit, override)
	if err != nil {
		return search.RecallResponse{}, err
	}
	for _, r := range resp.Results {
		if r.Insight != nil {
			_ = s.db.IncrementAccessCount(r.Insight.ID)
		}
	}
	s.db.LogOp("recall", "", fmt.Sprintf("q=%s hits=%d", query, len(resp.Results)))
	return resp, nil
}

// Search 只做关键词检索（比 Recall 快，不扩散图、不用向量）。
func (s *Store) Search(ctx context.Context, query string, limit int) ([]search.ScoredInsight, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return nil, errors.New("query 不能为空")
	}
	limit = clampLimit(limit)

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db == nil {
		return nil, errors.New("记忆库已关闭")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	all, err := s.db.GetAllActiveInsights()
	if err != nil {
		return nil, err
	}
	results := search.KeywordSearch(all, query, limit)
	for _, r := range results {
		_ = s.db.IncrementAccessCount(r.Insight.ID)
	}
	s.db.LogOp("search", "", fmt.Sprintf("q=%s hits=%d", query, len(results)))
	return results, nil
}

// resolveID 把可能被截短的 id 还原成完整 uuid。
//
// 工具层打印的是 8 位短 id（uuid 全串在上下文里是纯浪费），模型回传的就是短 id，
// 所以这里做前缀解析：唯一匹配才算数，歧义就让模型自己看 show 输出重新挑。
// 调用方必须已经持有 s.mu。
func (s *Store) resolveID(id string) (string, error) {
	if id == "" {
		return "", errors.New("id 不能为空")
	}
	if len(id) >= 36 {
		return id, nil
	}
	rows, err := s.db.Conn().Query(`SELECT id FROM insights WHERE id LIKE ? AND deleted_at IS NULL LIMIT 2`, id+"%")
	if err != nil {
		return "", fmt.Errorf("查询记忆 %s: %w", id, err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var full string
		if err := rows.Scan(&full); err != nil {
			return "", err
		}
		ids = append(ids, full)
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	switch len(ids) {
	case 0:
		return "", fmt.Errorf("记忆 %s 不存在（或已删除）", id)
	case 1:
		return ids[0], nil
	default:
		return "", fmt.Errorf("id 前缀 %s 不唯一，请用更长的 id", id)
	}
}

// Show 按 id 取一条记忆全文（会累加 access_count）。
func (s *Store) Show(ctx context.Context, id string) (*model.Insight, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, errors.New("id 不能为空")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db == nil {
		return nil, errors.New("记忆库已关闭")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	full, err := s.resolveID(id)
	if err != nil {
		return nil, err
	}
	insight, err := s.db.GetInsightByID(full)
	if err != nil {
		return nil, err
	}
	if insight == nil {
		return nil, fmt.Errorf("记忆 %s 不存在（或已删除）", id)
	}
	_ = s.db.IncrementAccessCount(insight.ID)
	s.db.LogOp("show", insight.ID, "full insight")
	return insight, nil
}

// Forget 软删除一条记忆（保留审计与去重历史）。
func (s *Store) Forget(ctx context.Context, id string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return errors.New("id 不能为空")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db == nil {
		return errors.New("记忆库已关闭")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	full, err := s.resolveID(id)
	if err != nil {
		return err
	}
	insight, err := s.db.GetInsightByID(full)
	if err != nil {
		return err
	}
	if insight == nil {
		return fmt.Errorf("记忆 %s 不存在（或已删除）", id)
	}
	if err := s.db.SoftDeleteInsight(full); err != nil {
		return err
	}
	s.db.LogOp("forget", full, insight.Content)
	return nil
}

// Status 汇总记忆库规模。
type Status struct {
	Path        string `json:"path"`
	Total       int    `json:"total"`
	Active      int    `json:"active"`
	Deleted     int    `json:"deleted"`
	Embedded    int    `json:"embedded"`
	Edges       int    `json:"edges"`
	MaxInsights int    `json:"max_insights"`
	Embeddings  bool   `json:"embeddings"`
	// EmbeddingModel is the model that vector reads are restricted to.
	EmbeddingModel string `json:"embedding_model"`
	// StaleEmbeddings counts active rows holding a vector from another model;
	// they are skipped by recall and need re-remembering to rejoin the pool.
	StaleEmbeddings int `json:"stale_embeddings"`
}

// Status 读取统计。
func (s *Store) Status(ctx context.Context) (Status, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db == nil {
		return Status{}, errors.New("记忆库已关闭")
	}
	if err := ctx.Err(); err != nil {
		return Status{}, err
	}
	stats, err := s.db.GetStats()
	if err != nil {
		return Status{}, err
	}
	st := Status{
		Path:        s.db.Path(),
		Total:       stats.Total + stats.DeletedCount,
		Active:      stats.Total,
		Deleted:     stats.DeletedCount,
		Edges:       stats.EdgeCount,
		MaxInsights: store.MaxInsightsLimit(),
		Embeddings:  s.embedOK,
	}
	if total, embedded, eerr := s.db.EmbeddingStats(); eerr == nil {
		st.Embedded = embedded
		_ = total
	}
	if s.embedOK {
		st.EmbeddingModel = s.embedder.Model()
		if stale, eerr := s.db.CountStaleEmbeddings(); eerr == nil {
			st.StaleEmbeddings = stale
		}
	}
	return st, nil
}

// normalizeList 归一化 tag/entity 列表：去空、去重、限长限量、保持顺序。
func normalizeList(in []string, maxN, maxLen int, kind string) ([]string, error) {
	out := make([]string, 0, len(in))
	seen := make(map[string]bool, len(in))
	for _, raw := range in {
		v := strings.TrimSpace(raw)
		if v == "" {
			continue
		}
		if len(v) > maxLen {
			return nil, fmt.Errorf("%s 太长（%d 字符，上限 %d）：%s", kind, len(v), maxLen, truncate(v, 40))
		}
		if seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
	}
	if len(out) > maxN {
		return nil, fmt.Errorf("%s 太多（%d 个，上限 %d）", kind, len(out), maxN)
	}
	return out, nil
}

func clampLimit(limit int) int {
	if limit <= 0 {
		return DefaultLimit
	}
	if limit > MaxLimit {
		return MaxLimit
	}
	return limit
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}
