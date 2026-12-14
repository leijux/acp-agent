package main

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/leijux/acp-agent/internal/sessionindex"
)

func TestParseSince(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		in   string
		want time.Duration // 距今大约多久（0 = 零值）
	}{
		{"", 0},
		{"7d", 7 * 24 * time.Hour},
		{"24h", 24 * time.Hour},
		{"2w", 14 * 24 * time.Hour},
	} {
		got, err := parseSince(tc.in)
		if err != nil {
			t.Fatalf("parseSince(%q): %v", tc.in, err)
		}
		if tc.want == 0 {
			if !got.IsZero() {
				t.Fatalf("空串应返回零值，得到 %v", got)
			}
			continue
		}
		if d := now.Sub(got); d < tc.want-time.Minute || d > tc.want+time.Minute {
			t.Fatalf("parseSince(%q) = %v，距现在 %v，期望约 %v", tc.in, got, d, tc.want)
		}
	}
	// 日期按本地时区解析
	got, err := parseSince("2026-12-01")
	if err != nil {
		t.Fatalf("日期: %v", err)
	}
	if got.Format("2006-01-02") != "2026-12-01" {
		t.Fatalf("日期解析错: %v", got)
	}
	// 听不懂的要报错，而不是静默忽略（否则用户以为过滤生效了）
	if _, err := parseSince("上个月"); err == nil {
		t.Fatal("非法 --since 应报错")
	}
}

func TestPrintSearchResultEmpty(t *testing.T) {
	var buf bytes.Buffer
	printSearchResult(&buf, sessionindex.Result{Query: "不存在", Mode: "fts"}, time.Millisecond)
	out := buf.String()
	if !strings.Contains(out, "没有匹配") {
		t.Fatalf("无结果提示缺失: %q", out)
	}
	if strings.Contains(out, "提示：") {
		t.Fatalf("FTS 模式不该提示 2 字兜底: %q", out)
	}
	// LIKE 模式要提示为什么走了全扫
	buf.Reset()
	printSearchResult(&buf, sessionindex.Result{Query: "压缩", Mode: "like"}, time.Millisecond)
	if !strings.Contains(buf.String(), "提示：") {
		t.Fatalf("LIKE 模式应提示: %q", buf.String())
	}
}

func TestPrintSearchResultHits(t *testing.T) {
	res := sessionindex.Result{
		Query: "表格", Mode: "fts", Total: 7,
		Sessions: []sessionindex.SessionHits{{
			SessionID: "session-1", Root: `e:\go\acp-agent`, Title: "排查表格",
			UpdatedAt: time.Date(2026, 12, 11, 20, 31, 0, 0, time.Local), Msgs: 12,
			Hits: []sessionindex.Hit{
				{Index: 14, Role: "user", Kind: "text", Snippet: "排查一下 tui 表格渲染"},
				{Index: 20, Role: "assistant", Kind: "text", Snippet: "找到两个 bug"},
				{Index: 22, Role: "toolResult", Kind: "tool", Snippet: "go test 输出"},
			},
		}},
	}
	var buf bytes.Buffer
	printSearchResult(&buf, res, 3*time.Millisecond)
	out := buf.String()
	for _, want := range []string{
		"找到 1 个会话", "7 条命中", "FTS",
		`e:\go\acp-agent`, "2026-12-11 20:31", "12 条消息", "排查表格",
		"#14 [你]", "#20 [助手]", "#22 [工具结果]",
		"--session session-1", // 让人知道怎么接着聊
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("输出缺少 %q:\n%s", want, out)
		}
	}
	// 没有标题时不能打出空行
	buf.Reset()
	res.Sessions[0].Title = ""
	printSearchResult(&buf, res, time.Millisecond)
	if !strings.Contains(buf.String(), "(无标题)") {
		t.Fatalf("空标题应显示占位: %q", buf.String())
	}
}
