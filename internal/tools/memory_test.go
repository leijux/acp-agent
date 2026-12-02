package tools

import (
	"context"
	"strings"
	"testing"

	"github.com/leijux/acp-agent/internal/memory"
)

func openMemoryTool(t *testing.T) *MemoryTool {
	t.Helper()
	st, err := memory.Open(t.TempDir())
	if err != nil {
		t.Fatalf("memory.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return NewMemoryTool(st)
}

// remember → recall 走完整工具层：输出是给模型看的短文本，不是 JSON。
func TestMemoryToolRememberRecall(t *testing.T) {
	tool := openMemoryTool(t)
	ctx := context.Background()

	res, err := tool.Execute(ctx, Args{
		"action":  "remember",
		"content": "所有工具的输出都要中文",
		"tags":    []any{"style", "i18n"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.IsError {
		t.Fatalf("remember 失败: %s", res.Text())
	}
	if !strings.Contains(res.Text(), "已记住") {
		t.Fatalf("输出不像写入成功: %q", res.Text())
	}
	if strings.Contains(res.Text(), `"id"`) {
		t.Error("输出不该是 JSON")
	}

	res, err = tool.Execute(ctx, Args{"action": "recall", "query": "输出语言"})
	if err != nil {
		t.Fatal(err)
	}
	if res.IsError {
		t.Fatalf("recall 失败: %s", res.Text())
	}
	if !strings.Contains(res.Text(), "所有工具的输出都要中文") {
		t.Fatalf("recall 没命中: %q", res.Text())
	}
}

// tags / entities 两种写法都要认：数组是 schema 推荐，逗号串是模型常写的。
func TestMemoryToolListArgs(t *testing.T) {
	tool := openMemoryTool(t)
	ctx := context.Background()

	res, err := tool.Execute(ctx, Args{
		"action":   "remember",
		"content":  "CLI 输出用 zap",
		"tags":     "logging, go",
		"entities": "internal/log",
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.IsError {
		t.Fatalf("remember 失败: %s", res.Text())
	}

	res, _ = tool.Execute(ctx, Args{"action": "status"})
	if !strings.Contains(res.Text(), "活跃 1") {
		t.Fatalf("status = %q，期望活跃 1", res.Text())
	}
}

// show 的「创建」时间按本地时区展示：引擎写入的是 UTC（internal/memory
// 的 Remember 用 time.Now().UTC()），展示层若不转本地时区，UTC+8 的用户
// 看到的时间会整体早 8 小时（拿它做 WHEN 推理就会错一天）。
func TestMemoryToolShowLocalTime(t *testing.T) {
	tool := openMemoryTool(t)
	ctx := context.Background()

	res, err := tool.Execute(ctx, Args{"action": "remember", "content": "show 的时间要按本地时区展示"})
	if err != nil {
		t.Fatal(err)
	}
	if res.IsError {
		t.Fatalf("remember 失败: %s", res.Text())
	}
	details, _ := res.Details.(map[string]any)
	id, _ := details["id"].(string)
	if id == "" {
		t.Fatalf("remember 没返回 id: %+v", res.Details)
	}

	ins, err := tool.Store.Show(ctx, id)
	if err != nil {
		t.Fatal(err)
	}

	res, err = tool.Execute(ctx, Args{"action": "show", "id": id})
	if err != nil {
		t.Fatal(err)
	}
	if res.IsError {
		t.Fatalf("show 失败: %s", res.Text())
	}

	local := ins.CreatedAt.Local().Format("2006-01-02 15:04")
	if want := "创建 " + local + " "; !strings.Contains(res.Text(), want) {
		t.Fatalf("show 输出 %q 里没有本地时间 %q", res.Text(), want)
	}

	// 库里时间与本地时间不在同一钟点时，输出必须不是库里那个 UTC 字符串。
	if raw := ins.CreatedAt.Format("2006-01-02 15:04"); raw != local {
		if strings.Contains(res.Text(), "创建 "+raw+" ") {
			t.Fatalf("show 输出用了库里的 UTC 时间 %s，应当转本地时区", raw)
		}
	}
}

func TestMemoryToolUnknownAction(t *testing.T) {
	res, _ := openMemoryTool(t).Execute(context.Background(), Args{"action": "nope"})
	if !res.IsError {
		t.Fatal("未知 action 应当报错")
	}
	if !strings.Contains(res.Text(), "remember|recall") {
		t.Errorf("报错里应给出可用动作: %q", res.Text())
	}
}

// 记忆库为 nil 时不注册工具：注册表里没有它，模型就不会去调用。
func TestMemoryToolRegistration(t *testing.T) {
	p := DefaultPolicy()
	p.Root = t.TempDir()

	without, _ := DefaultRegistry(Options{Policy: p})
	if _, ok := without.Get("memory"); ok {
		t.Fatal("没有记忆库时不该注册 memory")
	}

	st, err := memory.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	with, _ := DefaultRegistry(Options{Policy: p, Memory: st})
	if _, ok := with.Get("memory"); !ok {
		t.Fatal("有记忆库时应注册 memory")
	}
}
