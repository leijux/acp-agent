package tools

// memory 工具：把持久记忆引擎（internal/memory）暴露成一个动作式工具。
//
// 为什么是单个工具而不是 remember/recall/link 三个：记忆的调用频率低但名字要短，
// 三个工具各占一段 prompt，而 action 只是多填一个字段。语义仍对齐上游 mnemon 的
// 三原语（remember / link / recall），模型学起来一样。
//
// 输出刻意是短文本而不是 JSON：这些内容紧接着要进上下文，JSON 的键名重复
// 在 N 条结果上就是纯浪费（一条 memory 记录 6 个字段名 ≈ 30 token）。

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/leijux/acp-agent/internal/memory"
)

// MemoryTool 读写持久记忆。Store 为 nil 时工具不注册。
type MemoryTool struct {
	Store *memory.Store
}

// NewMemoryTool 创建记忆工具。
func NewMemoryTool(s *memory.Store) *MemoryTool { return &MemoryTool{Store: s} }

func (*MemoryTool) Name() string { return "memory" }
func (*MemoryTool) Description() string {
	return "跨会话持久记忆。action=remember 存一条结论（偏好/决策/事实），" +
		"recall 按语义+图召回历史记忆，link 在两段记忆间建关联，" +
		"search 只做关键词匹配，show 看全文，forget 退休一条，status 看规模。" +
		"用户提到「上次/之前定过」或要求记住某事时用它；不要每轮都 recall。"
}

func (*MemoryTool) Parameters() map[string]any {
	return Schema(map[string]any{
		"action": PropEnum("string", "要做的动作", "remember", "recall", "link", "search", "show", "forget", "status"),
		// remember
		"content":    Prop("string", "remember：要记住的结论（一条只讲一件事，≤8000 字符）"),
		"category":   PropEnum("string", "remember：记忆类型", "preference", "decision", "fact", "insight", "context", "general"),
		"importance": PropInt("remember：重要性 1-5（5=长期硬约束）", 3),
		"tags":       PropArray("string", "remember：标签"),
		"entities":   PropArray("string", "remember：涉及的实体（文件/组件/人名）"),
		// recall / search
		"query":  Prop("string", "recall/search：查询词"),
		"limit":  PropInt("recall/search：最多返回条数（默认 10）", 10),
		"intent": PropEnum("string", "recall：查询意图（省略则自动判定）", "WHY", "WHEN", "ENTITY", "GENERAL"),
		// link
		"source_id": Prop("string", "link：起点记忆 id"),
		"target_id": Prop("string", "link：终点记忆 id"),
		"edge_type": PropEnum("string", "link：关系类型", "semantic", "causal", "temporal", "entity"),
		"weight":    map[string]any{"type": "number", "description": "link：权重 0-1（默认 0.5）", "default": 0.5},
		"meta":      Prop("string", "link：可选元数据 JSON，如 {\"reason\":\"因为 X 所以改成 Y\"}"),
		// show / forget
		"id": Prop("string", "show/forget：记忆 id"),
	}, "action")
}

// ConcurrencySafe=false：底层是单个 SQLite 写者。
func (*MemoryTool) ConcurrencySafe() bool { return false }

// Mutates=false：只写自己的记忆库，不碰用户文件与进程，
// 因此不参与「改动型操作要确认」那条门禁（与 todo 同理）。
func (*MemoryTool) Mutates() bool { return false }

func (t *MemoryTool) Execute(ctx context.Context, a Args) (Result, error) {
	if err := CtxError(ctx); err != nil {
		return Result{}, err
	}
	if t.Store == nil {
		return ErrorResult("记忆未启用"), nil
	}
	switch a.Str("action", "") {
	case "remember":
		return t.remember(ctx, a)
	case "recall":
		return t.recall(ctx, a)
	case "search":
		return t.search(ctx, a)
	case "link":
		return t.link(ctx, a)
	case "show":
		return t.show(ctx, a)
	case "forget":
		return t.forget(ctx, a)
	case "status":
		return t.status(ctx)
	default:
		return ErrorResult("action 必须是 remember|recall|search|link|show|forget|status"), nil
	}
}

func (t *MemoryTool) remember(ctx context.Context, a Args) (Result, error) {
	content, err := a.Required("content")
	if err != nil {
		return ErrorResult("remember 需要 content"), nil
	}
	out, err := t.Store.Remember(ctx, memory.RememberInput{
		Content:    content,
		Category:   a.Str("category", "general"),
		Importance: int(a.Int("importance", 3)),
		Tags:       listArg(a, "tags"),
		Entities:   listArg(a, "entities"),
		Source:     "agent",
	})
	if err != nil {
		return ErrorResult("%v", err), nil
	}

	var b strings.Builder
	if out.Action == "skipped" {
		fmt.Fprintf(&b, "未写入：内容与已有记忆完全相同（%s）", shortID(out.ReplacedID))
		return Result{
			Content: []Block{{Kind: KindText, Text: b.String()}},
			Details: map[string]any{"action": "skipped", "replaced_id": out.ReplacedID},
		}, nil
	}
	fmt.Fprintf(&b, "已记住 %s（%s, 重要性 %d）", shortID(out.ID), out.Category, out.Importance)
	if e := out.Edges; e.Temporal+e.Entity+e.Causal+e.Semantic > 0 {
		fmt.Fprintf(&b, "；自动建边 temporal=%d entity=%d causal=%d semantic=%d", e.Temporal, e.Entity, e.Causal, e.Semantic)
	}
	b.WriteString("\n")
	if len(out.SemanticCandidates) > 0 {
		b.WriteString("语义候选（相似 ≠ 相关，判断后再 link）：\n")
		for _, c := range out.SemanticCandidates {
			fmt.Fprintf(&b, "  - %s [%s] %.2f %s\n", shortID(c.ID), c.Category, c.Similarity, oneLine(c.Content, 80))
		}
	}
	if len(out.CausalCandidates) > 0 {
		b.WriteString("因果候选（确认真的有因果关系再 link --type causal）：\n")
		for _, c := range out.CausalCandidates {
			fmt.Fprintf(&b, "  - %s %s\n", shortID(c.ID), oneLine(c.Content, 80))
		}
	}
	if len(out.AutoPruned) > 0 {
		fmt.Fprintf(&b, "容量已满，自动退休了 %d 条最不重要的记忆\n", len(out.AutoPruned))
	}
	return Result{
		Content: []Block{{Kind: KindText, Text: strings.TrimRight(b.String(), "\n")}},
		Details: map[string]any{"id": out.ID, "action": out.Action},
	}, nil
}

func (t *MemoryTool) recall(ctx context.Context, a Args) (Result, error) {
	query, err := a.Required("query")
	if err != nil {
		return ErrorResult("recall 需要 query"), nil
	}
	resp, err := t.Store.Recall(ctx, query, int(a.Int("limit", memory.DefaultLimit)), a.Str("intent", ""))
	if err != nil {
		return ErrorResult("%v", err), nil
	}
	if len(resp.Results) == 0 {
		return Result{Content: []Block{{Kind: KindText, Text: "没有相关记忆。"}}}, nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "命中 %d 条（intent=%s）：\n", len(resp.Results), resp.Meta.Intent)
	for _, r := range resp.Results {
		if r.Insight == nil {
			continue
		}
		mark := ""
		if r.Superseded {
			mark = " [已被更新的记忆取代]"
		}
		fmt.Fprintf(&b, "- %s [%s/重要性%d] %.2f%s %s\n",
			shortID(r.Insight.ID), r.Insight.Category, r.Insight.Importance, r.Score, mark,
			oneLine(r.Insight.Content, 240))
	}
	if resp.Meta.Hint != "" {
		fmt.Fprintf(&b, "\n%s\n", resp.Meta.Hint)
	}
	return Result{
		Content: []Block{{Kind: KindText, Text: strings.TrimRight(b.String(), "\n")}},
		Details: map[string]any{"count": len(resp.Results), "intent": string(resp.Meta.Intent)},
	}, nil
}

func (t *MemoryTool) search(ctx context.Context, a Args) (Result, error) {
	query, err := a.Required("query")
	if err != nil {
		return ErrorResult("search 需要 query"), nil
	}
	results, err := t.Store.Search(ctx, query, int(a.Int("limit", memory.DefaultLimit)))
	if err != nil {
		return ErrorResult("%v", err), nil
	}
	if len(results) == 0 {
		return Result{Content: []Block{{Kind: KindText, Text: "没有匹配的记忆。"}}}, nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "命中 %d 条（关键词）：\n", len(results))
	for _, r := range results {
		if r.Insight == nil {
			continue
		}
		fmt.Fprintf(&b, "- %s [%s] %.2f %s\n",
			shortID(r.Insight.ID), r.Insight.Category, r.Score, oneLine(r.Insight.Content, 240))
	}
	return Result{
		Content: []Block{{Kind: KindText, Text: strings.TrimRight(b.String(), "\n")}},
		Details: map[string]any{"count": len(results)},
	}, nil
}

func (t *MemoryTool) link(ctx context.Context, a Args) (Result, error) {
	src, err1 := a.Required("source_id")
	dst, err2 := a.Required("target_id")
	if err1 != nil || err2 != nil {
		return ErrorResult("link 需要 source_id 与 target_id"), nil
	}
	meta := map[string]string{}
	if raw := strings.TrimSpace(a.Str("meta", "")); raw != "" {
		if err := json.Unmarshal([]byte(raw), &meta); err != nil {
			return ErrorResult("meta 必须是 JSON 对象：%v", err), nil
		}
	}
	weight := 0.5
	if v, ok := a["weight"].(float64); ok {
		weight = v
	}
	edgeType := a.Str("edge_type", "semantic")
	if err := t.Store.Link(ctx, src, dst, edgeType, weight, meta); err != nil {
		return ErrorResult("%v", err), nil
	}
	return Result{
		Content: []Block{{Kind: KindText, Text: fmt.Sprintf("已建立 %s 边：%s → %s（权重 %.2f）",
			edgeType, shortID(src), shortID(dst), weight)}},
		Details: map[string]any{"source_id": src, "target_id": dst, "edge_type": edgeType},
	}, nil
}

func (t *MemoryTool) show(ctx context.Context, a Args) (Result, error) {
	id, err := a.Required("id")
	if err != nil {
		return ErrorResult("show 需要 id"), nil
	}
	in, err := t.Store.Show(ctx, id)
	if err != nil {
		return ErrorResult("%v", err), nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s [%s] 重要性 %d 来源 %s 创建 %s 访问 %d\n",
		in.ID, in.Category, in.Importance, in.Source,
		// 库里存的是 UTC（见 internal/memory 的 Remember/Link），展示必须转本地时区，
		// 否则 UTC+8 的用户看到的「创建时间」整体早 8 小时。
		in.CreatedAt.Local().Format("2006-01-02 15:04"), in.AccessCount)
	if len(in.Tags) > 0 {
		fmt.Fprintf(&b, "tags: %s\n", strings.Join(in.Tags, ", "))
	}
	if len(in.Entities) > 0 {
		fmt.Fprintf(&b, "entities: %s\n", strings.Join(in.Entities, ", "))
	}
	b.WriteString("\n")
	b.WriteString(in.Content)
	return Result{
		Content: []Block{{Kind: KindText, Text: b.String()}},
		Details: map[string]any{"id": in.ID},
	}, nil
}

func (t *MemoryTool) forget(ctx context.Context, a Args) (Result, error) {
	id, err := a.Required("id")
	if err != nil {
		return ErrorResult("forget 需要 id"), nil
	}
	if err := t.Store.Forget(ctx, id); err != nil {
		return ErrorResult("%v", err), nil
	}
	return Result{
		Content: []Block{{Kind: KindText, Text: fmt.Sprintf("已退休 %s（软删除，可从历史里追回）", shortID(id))}},
		Details: map[string]any{"id": id},
	}, nil
}

func (t *MemoryTool) status(ctx context.Context) (Result, error) {
	st, err := t.Store.Status(ctx)
	if err != nil {
		return ErrorResult("%v", err), nil
	}
	embed := "关闭（关键词 + 图召回）"
	if st.Embeddings {
		embed = fmt.Sprintf("开启（%d/%d 条有向量，模型 %s）", st.Embedded, st.Active, st.EmbeddingModel)
		if st.StaleEmbeddings > 0 {
			embed += fmt.Sprintf("；%d 条来自旧模型，已跳过", st.StaleEmbeddings)
		}
	}
	text := fmt.Sprintf("活跃 %d / 上限 %d，已删除 %d，边 %d\n向量：%s\n库文件：%s",
		st.Active, st.MaxInsights, st.Deleted, st.Edges, embed, st.Path)
	return Result{
		Content: []Block{{Kind: KindText, Text: text}},
		Details: map[string]any{"active": st.Active, "edges": st.Edges, "path": st.Path},
	}, nil
}

// listArg 读列表参数：优先数组，其次逗号分隔字符串（模型两种都会写）。
func listArg(a Args, key string) []string {
	if v := a.StrSlice(key); len(v) > 0 {
		return v
	}
	raw := strings.TrimSpace(a.Str(key, ""))
	if raw == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// shortID 把 uuid 截成前 8 位：模型只需要能把它传回 link/show/forget。
func shortID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

// oneLine 把多行内容压成一行并限长，避免一条记忆占满输出。
func oneLine(s string, max int) string {
	s = strings.Join(strings.Fields(s), " ")
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "…"
}
