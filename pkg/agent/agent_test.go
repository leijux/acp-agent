package agent

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	coreagent "github.com/leijux/acp-agent/internal/agent"
	"github.com/leijux/acp-agent/internal/tools"
)

// stubProvider 是不联网的 Provider：只回一条固定文本。
type stubProvider struct {
	reply string
	calls atomic.Int32
	// last 记住最近一次请求，便于断言 system prompt / 工具定义。
	last atomic.Value // coreagent.Request
}

func (p *stubProvider) Stream(_ context.Context, req coreagent.Request, sink coreagent.Sink) (*coreagent.AssistantMessage, error) {
	p.calls.Add(1)
	p.last.Store(req)
	if sink != nil {
		sink.Text(p.reply)
	}
	return &coreagent.AssistantMessage{
		Content:    []coreagent.Block{coreagent.TextBlock{Text: p.reply}},
		Model:      req.Model.ID,
		StopReason: coreagent.StopEnd,
		Usage:      coreagent.Usage{Input: 100, Output: 20, TotalTokens: 120},
	}, nil
}

func newChat(t *testing.T, mutate func(*Config)) (*Chat, *stubProvider) {
	t.Helper()
	p := &stubProvider{reply: "好的"}
	cfg := Config{
		Provider: p,
		Model:    Model{Provider: "test", ID: "test-model", ContextWindow: 200_000, MaxOutputTokens: 8_192},
		WorkDir:  t.TempDir(),
	}
	if mutate != nil {
		mutate(&cfg)
	}
	c, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c, p
}

// 装配出来的工具集必须与 CLI 对齐：内建工具在，context_* 在，delegate 默认不在。
func TestNewWiresBuiltinTools(t *testing.T) {
	c, _ := newChat(t, nil)
	names := map[string]bool{}
	for _, n := range c.Registry().Names() {
		names[n] = true
	}
	for _, want := range []string{"read", "write", "edit", "ls", "glob", "grep", "bash", "js", "todo", "parallel", "context_check", "context_apply"} {
		if !names[want] {
			t.Errorf("注册表缺少内建工具 %q（实际：%v）", want, c.Registry().Names())
		}
	}
	if names["delegate"] {
		t.Error("delegate 默认不该注册：SDK 没给 SubagentRunner，注册一个必失败的工具只会诱发重试")
	}
}

// "*" 只关内建工具：context_* 属于压缩机制，必须留下（CLI 的 --no-tools 语义）。
func TestDisableAllKeepsContextTools(t *testing.T) {
	c, _ := newChat(t, func(cfg *Config) { cfg.DisableTools = []string{"*"} })
	for _, n := range c.Registry().Names() {
		if !strings.HasPrefix(n, "context_") {
			t.Fatalf("DisableTools=* 之后还剩 %q（应当只剩 context_*）", n)
		}
	}
}

// mutatingTool 是一个会改文件的假工具（用来验证门禁）。
type mutatingTool struct {
	name string
	ran  *atomic.Int32
}

func (m *mutatingTool) Name() string               { return m.name }
func (m *mutatingTool) Description() string        { return "测试用改动型工具" }
func (m *mutatingTool) Parameters() map[string]any { return map[string]any{"type": "object"} }
func (m *mutatingTool) Mutates() bool              { return true }
func (m *mutatingTool) ConcurrencySafe() bool      { return false }
func (m *mutatingTool) Execute(context.Context, tools.Args) (tools.Result, error) {
	m.ran.Add(1)
	return tools.TextResult("已执行"), nil
}

// 自定义工具必须经过门禁：Executor 与 agent 拿到的必须是同一个被包装的 Registry。
func TestCustomToolGoesThroughGate(t *testing.T) {
	run := func(perm Permission, on func(context.Context, PermissionRequest) Decision) (string, int32) {
		var ran atomic.Int32
		c, _ := newChat(t, func(cfg *Config) {
			cfg.Permission = perm
			cfg.OnPermission = on
			cfg.Tools = []Tool{&mutatingTool{name: "fake_write", ran: &ran}}
		})
		tool, ok := c.Registry().Get("fake_write")
		if !ok {
			t.Fatal("自定义工具没进注册表")
		}
		res, err := tool.Execute(context.Background(), nil)
		if err != nil {
			t.Fatalf("执行返回错误而非工具结果: %v", err)
		}
		text := ""
		for _, b := range res.Content {
			text += b.Text
		}
		return text, ran.Load()
	}

	t.Run("readonly 拒绝", func(t *testing.T) {
		text, ran := run(PermReadOnly, nil)
		if ran != 0 {
			t.Fatalf("只读档下工具被执行了 %d 次", ran)
		}
		if !strings.Contains(text, "拒绝") {
			t.Fatalf("拒绝理由缺失: %q", text)
		}
	})

	t.Run("ask 没回调 = 拒绝", func(t *testing.T) {
		if _, ran := run(PermAsk, nil); ran != 0 {
			t.Fatal("ask 档没给 OnPermission 时必须拒绝")
		}
	})

	t.Run("ask + DecisionAllow 放行", func(t *testing.T) {
		_, ran := run(PermAsk, func(context.Context, PermissionRequest) Decision { return DecisionAllow })
		if ran != 1 {
			t.Fatalf("放行后执行次数 = %d, want 1", ran)
		}
	})

	t.Run("auto 直通且不打扰回调", func(t *testing.T) {
		asked := false
		_, ran := run(PermAuto, func(context.Context, PermissionRequest) Decision {
			asked = true
			return DecisionDeny
		})
		if ran != 1 || asked {
			t.Fatalf("auto 档应当直通（执行 %d 次，回调被调用=%v）", ran, asked)
		}
	})
}

// DecisionAlways 只对同类工具生效，且是 Chat 生命周期内的记忆。
func TestDecisionAlwaysRemembers(t *testing.T) {
	var asked atomic.Int32
	var ran atomic.Int32
	c, _ := newChat(t, func(cfg *Config) {
		cfg.Permission = PermAsk
		cfg.OnPermission = func(context.Context, PermissionRequest) Decision {
			asked.Add(1)
			return DecisionAlways
		}
		cfg.Tools = []Tool{&mutatingTool{name: "fake_write", ran: &ran}}
	})
	tool, _ := c.Registry().Get("fake_write")
	for i := 0; i < 3; i++ {
		if _, err := tool.Execute(context.Background(), nil); err != nil {
			t.Fatal(err)
		}
	}
	if got := asked.Load(); got != 1 {
		t.Fatalf("DecisionAlways 之后应不再询问，实际问了 %d 次", got)
	}
	if ran.Load() != 3 {
		t.Fatalf("执行次数 = %d, want 3", ran.Load())
	}
}

// Run/Ask 走完整链路（含 system prompt 与工具定义），Usage 能累计。
func TestAskRunsLoop(t *testing.T) {
	c, p := newChat(t, nil)
	out, err := c.Ask(context.Background(), "说句话")
	if err != nil {
		t.Fatalf("Ask: %v", err)
	}
	if out != "好的" {
		t.Fatalf("Ask 返回 %q", out)
	}
	if p.calls.Load() != 1 {
		t.Fatalf("Provider 调用 %d 次, want 1", p.calls.Load())
	}
	req, _ := p.last.Load().(coreagent.Request)
	if !strings.Contains(req.SystemPrompt, "编码助手") {
		t.Errorf("system prompt 没装好：%q", req.SystemPrompt)
	}
	if len(req.Tools) == 0 {
		t.Error("请求里没有工具定义")
	}
	if u := c.Usage(); u.TotalTokens == 0 {
		t.Errorf("Usage 没有累计：%+v", u)
	}
	if len(c.Messages()) < 2 {
		t.Fatalf("会话里应当有 user+assistant，实际 %d 条", len(c.Messages()))
	}
}

// Reset 清空历史但保留装配（工具/技能/模型）。
func TestResetKeepsWiring(t *testing.T) {
	c, _ := newChat(t, nil)
	if _, err := c.Ask(context.Background(), "第一轮"); err != nil {
		t.Fatal(err)
	}
	before := len(c.Messages())
	if err := c.Reset(); err != nil {
		t.Fatalf("Reset: %v", err)
	}
	if len(c.Messages()) != 0 {
		t.Fatalf("Reset 后仍有 %d 条消息", len(c.Messages()))
	}
	if len(c.Registry().Names()) == 0 {
		t.Fatal("Reset 后工具丢了")
	}
	if _, err := c.Ask(context.Background(), "第二轮"); err != nil {
		t.Fatal(err)
	}
	if len(c.Messages()) >= before+2 {
		t.Fatal("Reset 之前的消息又回来了")
	}
}

// Close 幂等（漏调用会留下后台 bash / 子代理进程，所以重复调用也不能炸）。
func TestCloseIsIdempotent(t *testing.T) {
	c, _ := newChat(t, nil)
	if err := c.Close(); err != nil {
		t.Fatalf("首次 Close: %v", err)
	}
	if err := c.Close(); err != nil {
		t.Fatalf("再次 Close: %v", err)
	}
}

// Hub 把事件归一化：文本增量与用量都要到。
func TestHubReceivesTextAndUsage(t *testing.T) {
	var text strings.Builder
	var usage Usage
	c, _ := newChat(t, func(cfg *Config) {
		cfg.Hub = Hub{
			OnText:  func(d string) { text.WriteString(d) },
			OnUsage: func(u Usage) { usage = u },
		}
	})
	if _, err := c.Ask(context.Background(), "hi"); err != nil {
		t.Fatal(err)
	}
	if text.String() != "好的" {
		t.Fatalf("Hub 收到的文本 = %q", text.String())
	}
	if usage.TotalTokens == 0 {
		t.Fatalf("Hub 没收到用量：%+v", usage)
	}
}

// 没给 Provider 时走内置端点：这里只验证配置校验与报错路径（不联网）。
func TestNewWithoutProviderNeedsKey(t *testing.T) {
	t.Setenv("DEEPSEEK_API_KEY", "")
	_, err := New(Config{Name: "deepseek", WorkDir: t.TempDir()})
	if err == nil {
		t.Fatal("缺 key 应当报错")
	}
	if !strings.Contains(err.Error(), "API key") {
		t.Fatalf("错误信息不够明确: %v", err)
	}
}

// 给了 Provider 却忘了 Model 是常见接线错误，必须在 New 就报出来。
func TestNewRequiresModelWithProvider(t *testing.T) {
	_, err := New(Config{Provider: &stubProvider{reply: "x"}, WorkDir: t.TempDir()})
	if err == nil || !IsConfigError(err) {
		t.Fatalf("应当返回配置错误，实际 %v", err)
	}
}

// 未知 Permission 值要尽早失败，而不是静默当 readonly。
func TestNewRejectsUnknownPermission(t *testing.T) {
	_, err := New(Config{
		Provider:   &stubProvider{reply: "x"},
		Model:      Model{ID: "m", ContextWindow: 8_000},
		Permission: "yolo-maybe",
		WorkDir:    t.TempDir(),
	})
	if err == nil || !IsConfigError(err) {
		t.Fatalf("应当返回配置错误，实际 %v", err)
	}
}

// 压缩默认开启；Compact.Disable 时连 context_* 工具都不该注册。
func TestCompactDisableRemovesContextTools(t *testing.T) {
	c, _ := newChat(t, func(cfg *Config) { cfg.Compact = CompactOptions{Disable: true} })
	for _, n := range c.Registry().Names() {
		if strings.HasPrefix(n, "context_") {
			t.Fatalf("关掉压缩后不该有 %q", n)
		}
	}
}

// 事件逃生口：原始事件也要能拿到（ACP / JSON 事件流那类宿主靠它）。
func TestOnEventReceivesRawEvents(t *testing.T) {
	c, _ := newChat(t, nil)
	var starts, ends atomic.Int32
	off := c.On(func(ev coreagent.Event) {
		switch ev.(type) {
		case coreagent.AgentStartEvent:
			starts.Add(1)
		case coreagent.AgentEndEvent:
			ends.Add(1)
		}
	})
	if _, err := c.Ask(context.Background(), "hi"); err != nil {
		t.Fatal(err)
	}
	if starts.Load() != 1 || ends.Load() != 1 {
		t.Fatalf("事件没收到：start=%d end=%d", starts.Load(), ends.Load())
	}
	off()
	if _, err := c.Ask(context.Background(), "again"); err != nil {
		t.Fatal(err)
	}
	if starts.Load() != 1 {
		t.Fatal("卸载之后还在收事件")
	}
}

// 单次 Run 的轮数上限透传到 agent（0 = 不限制）。
func TestMaxTurnsPassthrough(t *testing.T) {
	c, _ := newChat(t, func(cfg *Config) { cfg.MaxTurns = 3 })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := c.Run(ctx, "hi"); err != nil {
		t.Fatal(err)
	}
}
