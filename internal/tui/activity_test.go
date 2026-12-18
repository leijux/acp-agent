package tui

import (
	"strings"
	"testing"
)

// 活动栏必须原地刷新而不是新增块行：子代理跑几十步不该在主对话里留几十行。
func TestActivityLineIsNotABlock(t *testing.T) {
	m, _ := newTestModel(100, 20)
	before := len(m.blocks)

	send(m, ActivityMsg{Text: "⚙ 子代理 worker 3 步 2s"})
	if got := len(m.blocks); got != before {
		t.Fatalf("活动行不该产生块：块数 %d → %d", before, got)
	}
	if m.activity == "" {
		t.Fatal("activity 没被记下")
	}
	if !strings.Contains(m.viewString(), "子代理 worker 3 步 2s") {
		t.Fatalf("活动行没渲染出来:\n%s", m.viewString())
	}

	send(m, ActivityMsg{Text: ""})
	if m.activity != "" {
		t.Fatalf("空文案应清掉活动行，实际 %q", m.activity)
	}
	if strings.Contains(m.viewString(), "子代理 worker") {
		t.Fatal("清空后活动行还在屏幕上")
	}
}

// 活动行占一行，视口高度必须跟着让位，否则总行数超过终端高度会把状态行挤掉。
func TestActivityRowShrinksViewport(t *testing.T) {
	m, _ := newTestModel(100, 20)
	base := m.vpH

	send(m, ActivityMsg{Text: "⚙ 子代理 worker 1 步 0s"})
	if m.vpH != base-1 {
		t.Fatalf("活动行出现后 vpH = %d，期望 %d", m.vpH, base-1)
	}
	rows := strings.Split(m.viewString(), "\n")
	if len(rows) != 20 {
		t.Fatalf("渲染 %d 行，必须严格等于终端高度 20", len(rows))
	}
	// 状态行（最后一行）不能被挤掉。
	if last := rows[len(rows)-1]; !strings.Contains(last, "↑/↓ 历史") {
		t.Fatalf("状态行被挤掉了: %q", last)
	}

	send(m, ActivityMsg{Text: ""})
	if m.vpH != base {
		t.Fatalf("活动行清空后 vpH 应回到 %d，实际 %d", base, m.vpH)
	}
}

// 同一文案重复推不该反复触发 layout（子代理每一步都会推一次）。
func TestActivitySameTextIsNoop(t *testing.T) {
	m, _ := newTestModel(100, 20)
	send(m, ActivityMsg{Text: "⚙ 子代理 worker 1 步 0s"})
	vp := m.vpH
	send(m, ActivityMsg{Text: "⚙ 子代理 worker 1 步 0s"})
	if m.vpH != vp {
		t.Fatalf("重复文案改变了布局: %d → %d", vp, m.vpH)
	}
}
