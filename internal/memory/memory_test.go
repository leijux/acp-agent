package memory

import (
	"context"
	"strings"
	"testing"
)

func openTest(t *testing.T) *Store {
	t.Helper()
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// remember → recall 的闭环：写入结论，用相关查询找回来。
func TestRememberRecallRoundTrip(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()

	out, err := s.Remember(ctx, RememberInput{
		Content:    "用户要求所有 Go 错误必须用 %w 包装后再返回",
		Category:   "preference",
		Importance: 4,
		Tags:       []string{"go", "error-handling"},
	})
	if err != nil {
		t.Fatalf("Remember: %v", err)
	}
	if out.Action != "added" {
		t.Fatalf("action = %q，期望 added", out.Action)
	}
	if out.ID == "" {
		t.Fatal("返回的 id 为空")
	}

	resp, err := s.Recall(ctx, "错误处理约定", 5, "")
	if err != nil {
		t.Fatalf("Recall: %v", err)
	}
	if len(resp.Results) == 0 {
		t.Fatal("recall 没有命中刚写入的记忆")
	}
	if got := resp.Results[0].Insight.Content; got != "用户要求所有 Go 错误必须用 %w 包装后再返回" {
		t.Errorf("命中的内容不对：%q", got)
	}
}

// 逐字节相同的内容不重复写：否则同一个偏好每次会话都要多一条。
func TestRememberSkipsExactDuplicate(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	in := RememberInput{Content: "构建用 task build", Category: "fact"}
	if _, err := s.Remember(ctx, in); err != nil {
		t.Fatal(err)
	}
	dup, err := s.Remember(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	if dup.Action != "skipped" {
		t.Fatalf("action = %q，期望 skipped", dup.Action)
	}
	if dup.ReplacedID == "" {
		t.Error("skipped 时应当回报撞上了哪一条")
	}
}

// 工具层打印的是 8 位短 id，show/forget 必须能按前缀解析回完整 uuid。
func TestShortIDPrefixResolution(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()

	out, err := s.Remember(ctx, RememberInput{Content: "发布前必须跑 go vet", Category: "decision"})
	if err != nil {
		t.Fatal(err)
	}
	short := out.ID[:8]

	got, err := s.Show(ctx, short)
	if err != nil {
		t.Fatalf("Show(%s): %v", short, err)
	}
	if got.ID != out.ID {
		t.Errorf("Show 返回的 id = %q，期望 %q", got.ID, out.ID)
	}
	if err := s.Forget(ctx, short); err != nil {
		t.Fatalf("Forget(%s): %v", short, err)
	}
	if _, err := s.Show(ctx, short); err == nil {
		t.Error("已删除的记忆仍能 show 出来")
	}
}

func TestLinkCreatesBothDirections(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()

	a, err := s.Remember(ctx, RememberInput{Content: "把日志库换成 slog", Category: "decision"})
	if err != nil {
		t.Fatal(err)
	}
	b, err := s.Remember(ctx, RememberInput{Content: "换成 slog 之后启动快了 30ms", Category: "insight"})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Link(ctx, a.ID[:8], b.ID[:8], "causal", 0.8, map[string]string{"reason": "因为换了库"}); err != nil {
		t.Fatalf("Link: %v", err)
	}

	st, err := s.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// 两条记忆写入时间很近，图引擎会额外自动建 temporal 边；这里只要确认
	// 手工 link 的无向边双向各写了一条。
	if st.Edges < 2 {
		t.Errorf("边数 = %d，期望至少 2（无向边双向各一条）", st.Edges)
	}
}

func TestValidation(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()

	cases := []struct {
		name string
		in   RememberInput
		want string
	}{
		{"空内容", RememberInput{Content: "   "}, "content 不能为空"},
		{"非法分类", RememberInput{Content: "x", Category: "nope"}, "category"},
		{"重要性越界", RememberInput{Content: "x", Importance: 9}, "importance"},
		{"超长内容", RememberInput{Content: strings.Repeat("字", MaxContentLen+1)}, "太长"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := s.Remember(ctx, tc.in)
			if err == nil {
				t.Fatal("期望报错")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("错误信息 = %q，期望包含 %q", err, tc.want)
			}
		})
	}
}

// 上限按字符（rune）计，不是字节：中文写满 8000 字必须能存进去。
func TestContentLimitCountsRunes(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()

	out, err := s.Remember(ctx, RememberInput{Content: strings.Repeat("字", MaxContentLen)})
	if err != nil {
		t.Fatalf("8000 个汉字应能写入（%d 字节）：%v", MaxContentLen*3, err)
	}
	if out.Action != "added" {
		t.Fatalf("action = %q，期望 added", out.Action)
	}
	if _, err := s.Remember(ctx, RememberInput{Content: strings.Repeat("字", MaxContentLen+1)}); err == nil {
		t.Fatal("8001 个汉字应被拒")
	}
}

// 默认不开嵌入：没有配置端点就不该有任何网络请求，库也照常可用。
func TestDefaultNoEmbeddings(t *testing.T) {
	t.Setenv("MNEMON_EMBED_ENDPOINT", "")
	t.Setenv("ACP_AGENT_MEMORY_EMBED", "")
	s := openTest(t)
	if s.HasEmbeddings() {
		t.Error("没配置端点却启用了向量信号")
	}
}
