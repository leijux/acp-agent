package agent

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
)

// 自动召回的完整链路：run 入口查一次，注入到 system prompt 末尾。
func TestAutoRecallInjectedIntoSystemPrompt(t *testing.T) {
	var (
		mu      sync.Mutex
		queries []string
	)
	p := NewScriptedProvider(reply("好"))
	a := newTestAgent(t, p, func(o *Options) {
		o.AutoRecall = func(_ context.Context, query string) (string, error) {
			mu.Lock()
			queries = append(queries, query)
			mu.Unlock()
			return "<memory_context>\n- 用户要求所有 Go 错误用 %w 包装\n</memory_context>", nil
		}
	})

	if _, err := a.Run(context.Background(), "改一下错误处理"); err != nil {
		t.Fatalf("Run: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(queries) != 1 {
		t.Fatalf("AutoRecall 调用了 %d 次，期望 1 次（每个 run 只查一次库）", len(queries))
	}
	if queries[0] != "改一下错误处理" {
		t.Fatalf("query = %q，期望本次用户输入", queries[0])
	}

	reqs := p.Requests()
	if len(reqs) != 1 {
		t.Fatalf("provider 收到 %d 次请求，期望 1 次", len(reqs))
	}
	if !strings.Contains(reqs[0].SystemPrompt, "%w 包装") {
		t.Fatalf("system prompt 里没有召回内容:\n%s", reqs[0].SystemPrompt)
	}
	if !strings.HasSuffix(strings.TrimSpace(reqs[0].SystemPrompt), "</memory_context>") {
		t.Errorf("召回段应拼在 system prompt 末尾:\n%s", reqs[0].SystemPrompt)
	}
}

// 同一 run 内的多次请求复用同一次召回：不能每轮 tool loop 都重查一遍。
func TestAutoRecallQueriedOncePerRun(t *testing.T) {
	calls := 0
	a := newTestAgent(t, NewScriptedProvider(reply("好")), func(o *Options) {
		o.AutoRecall = func(context.Context, string) (string, error) {
			calls++
			return "<memory_context>历史</memory_context>", nil
		}
	})

	a.prepareAutoRecall(context.Background(), TextMessage("问题"))
	a.buildRequest()
	a.buildRequest()
	a.buildRequest()

	if calls != 1 {
		t.Fatalf("AutoRecall 调用了 %d 次，期望 1 次", calls)
	}
}

// 空召回不注入：不要给 prompt 留一个空的 <memory_context> 段。
func TestAutoRecallEmptyNotInjected(t *testing.T) {
	p := NewScriptedProvider(reply("好"))
	a := newTestAgent(t, p, func(o *Options) {
		o.AutoRecall = func(context.Context, string) (string, error) { return "", nil }
	})

	if _, err := a.Run(context.Background(), "随便问问"); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if sys := p.Requests()[0].SystemPrompt; strings.Contains(sys, autoRecallMarker) {
		t.Fatalf("空召回不该注入标记:\n%s", sys)
	}
}

// 召回失败不能拖垮整个 run：这是辅助能力。
func TestAutoRecallErrorDoesNotBreakRun(t *testing.T) {
	p := NewScriptedProvider(reply("好"))
	a := newTestAgent(t, p, func(o *Options) {
		o.AutoRecall = func(context.Context, string) (string, error) {
			return "", errors.New("库锁住了")
		}
	})

	res, err := a.Run(context.Background(), "干活")
	if err != nil {
		t.Fatalf("召回失败不该让 Run 报错: %v", err)
	}
	if res.LastAssistant() == nil || res.LastAssistant().Text() != "好" {
		t.Fatalf("模型响应丢失: %+v", res.Messages)
	}
	if sys := p.Requests()[0].SystemPrompt; strings.Contains(sys, autoRecallMarker) {
		t.Fatalf("召回失败时不该有注入段:\n%s", sys)
	}
}

// 两端都截断：query 太长拖着检索走，注入文本太长挤占预算。
func TestAutoRecallTruncates(t *testing.T) {
	var gotQuery string
	a := newTestAgent(t, NewScriptedProvider(reply("好")), func(o *Options) {
		o.AutoRecall = func(_ context.Context, query string) (string, error) {
			gotQuery = query
			return strings.Repeat("记", autoRecallMaxChars*2), nil
		}
	})

	huge := strings.Repeat("问", autoRecallQueryMaxChars*3)
	a.prepareAutoRecall(context.Background(), TextMessage(huge))

	if n := len([]rune(gotQuery)); n != autoRecallQueryMaxChars {
		t.Errorf("query 长度 = %d，期望截到 %d", n, autoRecallQueryMaxChars)
	}
	text := a.currentAutoRecall()
	if n := len([]rune(text)); n > autoRecallMaxChars+64 {
		t.Errorf("注入文本长度 = %d，期望不超过 %d（留出截断提示）", n, autoRecallMaxChars)
	}
	if !strings.Contains(text, "已截断") {
		t.Error("截断后应留下截断提示")
	}
}

// run 结束清空召回，避免下一次请求用到上一轮的旧记忆。
func TestAutoRecallClearedAfterRun(t *testing.T) {
	a := newTestAgent(t, NewScriptedProvider(reply("好")), func(o *Options) {
		o.AutoRecall = func(context.Context, string) (string, error) {
			return "<memory_context>历史</memory_context>", nil
		}
	})
	if _, err := a.Run(context.Background(), "第一次"); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := a.currentAutoRecall(); got != "" {
		t.Fatalf("run 结束后仍残留召回文本: %q", got)
	}
}

// 宿主注入的事件消息（后台任务结束的唤醒）不触发召回：
// 那不是提问，拿它检索只会白花一次 SQLite 查询（有 embedding 还多一次 HTTP）。
func TestAutoRecallSkippedForHostNotification(t *testing.T) {
	var mu sync.Mutex
	var queries []string
	recall := func(_ context.Context, query string) (string, error) {
		mu.Lock()
		queries = append(queries, query)
		mu.Unlock()
		return "<memory_context>历史</memory_context>", nil
	}

	notif := "<task_notification id=\"bash-1\" status=\"exit\" exitCode=0 cursor=29>\nAWAKE-T1-DONE\n</task_notification>\n" +
		"这条通知来自宿主（自动），不是用户输入：后台命令已结束。"

	t.Run("通知不召回", func(t *testing.T) {
		a := newTestAgent(t, NewScriptedProvider(reply("好")), func(o *Options) { o.AutoRecall = recall })
		if _, err := a.Run(context.Background(), notif); err != nil {
			t.Fatalf("Run: %v", err)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(queries) != 0 {
			t.Fatalf("通知轮不该召回，收到 query=%q", queries)
		}
	})

	t.Run("多条通知拼在一起也不召回", func(t *testing.T) {
		a := newTestAgent(t, NewScriptedProvider(reply("好")), func(o *Options) { o.AutoRecall = recall })
		a.prepareAutoRecall(context.Background(), TextMessage(notif+"\n\n"+notif))
		if got := a.currentAutoRecall(); got != "" {
			t.Fatalf("不该有召回文本: %q", got)
		}
	})

	t.Run("普通输入照旧召回", func(t *testing.T) {
		a := newTestAgent(t, NewScriptedProvider(reply("好")), func(o *Options) { o.AutoRecall = recall })
		a.prepareAutoRecall(context.Background(), TextMessage("  帮我看下这个 bug  "))
		if got := a.currentAutoRecall(); !strings.Contains(got, "历史") {
			t.Fatalf("普通输入应召回: %q", got)
		}
	})
}

// 通知里提到 task_notification 但不在开头时，仍然当普通输入处理
// （用户自己贴了这段文本，也不该被静默跳过）。
func TestIsHostInjectedOnlyMatchesPrefix(t *testing.T) {
	if isHostInjected("  帮我看下 <task_notification 是什么格式") {
		t.Error("中间出现的标记不该算宿主注入")
	}
	if !isHostInjected("\n\n<task_notification id=\"x\">…") {
		t.Error("开头（允许前导空白）应算宿主注入")
	}
	if isHostInjected("") {
		t.Error("空串不算")
	}
}
