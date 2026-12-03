package agent

// 压缩终态事件：发了 CompactionStartEvent 就必须发一个终态（End 或 Abort）。
//
// 回归点：以前四条失败路径（摘要失败 / kernel 拒绝 / 镜像块失败 / 区间已被覆盖的
// noop）都是「发过 Start 就直接 return error」，订阅方（ACP 的 compaction_update）
// 于是永远停在 in_progress。

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/leijux/acp-agent/internal/tools"
)

// collectEvents 挂一个收集器。
func collectEvents(a *Agent) func() []Event {
	var mu sync.Mutex
	var out []Event
	a.On(func(ev Event) {
		mu.Lock()
		out = append(out, ev)
		mu.Unlock()
	})
	return func() []Event {
		mu.Lock()
		defer mu.Unlock()
		return append([]Event(nil), out...)
	}
}

// compactionTrail 把压缩相关事件压成 "start" / "end" / "abort:phase" 序列。
func compactionTrail(events []Event) []string {
	var out []string
	for _, ev := range events {
		switch e := ev.(type) {
		case CompactionStartEvent:
			out = append(out, "start")
		case CompactionEndEvent:
			out = append(out, "end")
		case CompactionAbortEvent:
			out = append(out, "abort:"+e.Phase)
		}
	}
	return out
}

// TestCompactSummarizeFailureEmitsAbort 摘要模型报错 → start + abort(summarize)。
func TestCompactSummarizeFailureEmitsAbort(t *testing.T) {
	p := NewScriptedProvider(func(req Request) (*AssistantMessage, error) {
		if req.Purpose == PurposeSummarize {
			return nil, errors.New("摘要模型炸了")
		}
		return reply("x"), nil
	})
	reg := tools.NewRegistry()
	a := newTestAgent(t, p, func(o *Options) {
		o.Registry = reg
		o.ContextWindow = 60_000
	})
	fillContext(t, a, 40)
	trail := collectEvents(a)

	if _, err := a.Compact(context.Background(), "", "manual"); err == nil {
		t.Fatal("摘要失败时 Compact 应报错")
	}

	got := compactionTrail(trail())
	want := []string{"start", "abort:summarize"}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("压缩事件序列 = %v, want %v", got, want)
	}
}

// TestCompactNothingToCompactLeavesNoStart 「没东西可压」在 Start **之前** 就返回，
// 不会给订阅方留下一个 forever in_progress 的实体。
//
// （Start 之后的 noop 路径——区间已被块覆盖——已由 compact.go 的 abort 闭包
// 覆盖；它在实际流程里几乎不可达，所以这里只钉住更容易踩的这条。）
func TestCompactNothingToCompactLeavesNoStart(t *testing.T) {
	p := NewScriptedProvider(reply("x"))
	reg := tools.NewRegistry()
	a := newTestAgent(t, p, func(o *Options) {
		o.Registry = reg
		o.ContextWindow = 60_000
	})
	// 只塞一点点历史：不够 kernel 的可压单元下限。
	a.Push(TextMessage("短历史"))
	trail := collectEvents(a)

	_, err := a.Compact(context.Background(), "", "manual")
	if !errors.Is(err, ErrNothingToCompact) {
		t.Fatalf("应返回 ErrNothingToCompact，实际 %v", err)
	}
	if got := compactionTrail(trail()); len(got) != 0 {
		t.Fatalf("没有可压区间时不应发任何压缩事件（会有裸 start），实际 %v", got)
	}
}

// hasErrorEvent 报告事件流里是否有 ErrorEvent。
func hasErrorEvent(events []Event) bool {
	for _, ev := range events {
		if _, ok := ev.(ErrorEvent); ok {
			return true
		}
	}
	return false
}

// TestCompactPartialSpanFailureEmitsEnd 多段压缩里「前面的段压成了、后面的段失败」：
// 历史确实被折叠了，终态必须是 End（而不是 Abort/failed），失败原因另发 ErrorEvent。
//
// 回归点：把部分成功报成 failed，客户端会以为上下文没动 —— 而实际上它已经变了，
// 且 Compact 返回错误会连累 overflow 重试（agent.go 只在 cerr == nil 时才重发）。
func TestCompactPartialSpanFailureEmitsEnd(t *testing.T) {
	body := strings.Repeat("这是一段比较长的中文内容，用于撑大上下文并制造可压区间。", 8)
	replyBody := strings.Repeat("模型回复内容。", 8)

	var mu sync.Mutex
	calls := 0
	fn := func(req Request) (*AssistantMessage, error) {
		if req.Purpose != PurposeSummarize {
			return reply("x"), nil
		}
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		if n >= 2 {
			return nil, errors.New("摘要模型炸了")
		}
		return reply(strings.Repeat("摘要内容。", 20)), nil
	}
	steps := make([]any, 8)
	for i := range steps {
		steps[i] = fn
	}
	p := NewScriptedProvider(steps...)

	reg := tools.NewRegistry()
	a := newTestAgent(t, p, func(o *Options) {
		o.Registry = reg
		// 窗口故意开小：need = used - compactTarget 要大到「一段不够」，
		// 否则 kernel 给的相邻区间会被合并成单段，测不到多段路径。
		o.ContextWindow = 8_000
	})
	push := func(n int) {
		for i := 0; i < n; i++ {
			a.Push(TextMessage(body))
			a.Push(reply(replyBody))
		}
	}
	be := &contextBackend{a: a}
	push(80)

	// 先在中间压掉一段：这样后面的可压区间之间就会出现真实空洞（gap），
	// planCompaction 才会切出 2 段。
	st, err := be.ContextStatus(context.Background())
	if err != nil {
		t.Fatalf("ContextStatus: %v", err)
	}
	if len(st.Ranges) < 2 {
		t.Fatalf("kernel 只给了 %d 个可压区间，无法制造多段场景", len(st.Ranges))
	}
	mid := st.Ranges[1]
	if _, err := be.ContextApply(context.Background(), []tools.ContextRange{{
		StartRef: mid.StartRef, EndRef: mid.EndRef,
		Summary: strings.Repeat("中段摘要。", 20),
	}}); err != nil {
		t.Fatalf("中间压缩失败: %v", err)
	}
	push(40)

	trail := collectEvents(a)
	calls = 0
	res, err := a.Compact(context.Background(), "", "threshold")
	if err != nil {
		t.Fatalf("部分成功不应返回错误（否则 overflow 重试会被跳过）: %v", err)
	}
	if res == nil || res.TokensAfter >= res.TokensBefore {
		t.Fatalf("应报出真实的 token 收益: %+v", res)
	}
	if got := compactionTrail(trail()); len(got) != 2 || got[0] != "start" || got[1] != "end" {
		t.Fatalf("终态应为 start+end（历史已变），实际 %v", got)
	}
	if !hasErrorEvent(trail()) {
		t.Fatal("没压成的那一段应另发 ErrorEvent，否则用户看不到失败原因")
	}
}
