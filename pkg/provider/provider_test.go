package provider

import (
	"strings"
	"testing"
)

// 未知端点要报错并把可选值列出来（否则用户只能去翻源码）。
func TestNewUnknownEndpoint(t *testing.T) {
	_, err := New(Options{Name: "no-such-vendor"})
	if err == nil {
		t.Fatal("未知端点应当报错")
	}
	if !strings.Contains(err.Error(), "deepseek") {
		t.Fatalf("错误信息里没有可选端点：%v", err)
	}
}

// 缺 key 时在 New 就失败，而不是等到第一次请求（调用方本该早点知道）。
func TestNewNeedsAPIKey(t *testing.T) {
	t.Setenv("MOONSHOT_API_KEY", "")
	_, err := New(Options{Name: "moonshot"})
	if err == nil {
		t.Fatal("缺 key 应当报错")
	}
	if !strings.Contains(err.Error(), "MOONSHOT_API_KEY") {
		t.Fatalf("错误信息应当点出环境变量名：%v", err)
	}
}

// 本地端点（ollama）不需要 key。
func TestNewLocalEndpointNeedsNoKey(t *testing.T) {
	c, err := New(Options{Name: "ollama"})
	if err != nil {
		t.Fatalf("本地端点不该要求 key: %v", err)
	}
	if c.Name() != "ollama" {
		t.Fatalf("Name = %q", c.Name())
	}
	if c.Provider() == nil {
		t.Fatal("Provider 为空")
	}
	if c.Model().ID == "" {
		t.Fatal("默认模型为空")
	}
}

// 显式 key + BaseURL 覆盖（自建网关），模型窗口要跟着模型表走。
func TestNewOverrides(t *testing.T) {
	c, err := New(Options{
		Name:    "deepseek",
		APIKey:  "sk-test",
		BaseURL: "https://gw.example.com/v1",
		Model:   "deepseek-v4-pro",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if got := c.Model(); got.ID != "deepseek-v4-pro" || got.ContextWindow <= 0 {
		t.Fatalf("Model() = %+v", got)
	}
	if c.ModelFor("deepseek-flash").ID != "deepseek-flash" {
		t.Fatal("ModelFor 没换掉模型 ID")
	}
}

// 未知模型的窗口要有保守兜底：估小了只会提前压缩，估大了会被上游 400。
func TestUnknownModelGetsConservativeWindow(t *testing.T) {
	c, err := New(Options{Name: "deepseek", APIKey: "sk-test", Model: "some-private-finetune"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if got := c.Model().ContextWindow; got != 128_000 {
		t.Fatalf("未知模型窗口 = %d, want 128000", got)
	}
}

// 端点表与模型表可直接查询（CLI 的 --list-models 就是靠这个）。
func TestTablesAreQueryable(t *testing.T) {
	if len(Endpoints) < 5 {
		t.Fatalf("内置端点只有 %d 个", len(Endpoints))
	}
	if _, ok := LookupEndpoint("deepseek"); !ok {
		t.Fatal("deepseek 端点没了")
	}
	if info, ok := LookupModel("deepseek-flash"); !ok || info.ContextWindow <= 0 {
		t.Fatalf("模型表查不到 deepseek-flash: %+v", info)
	}
	if names := EndpointNames(); len(names) != len(Endpoints) {
		t.Fatalf("EndpointNames 长度 %d != %d", len(names), len(Endpoints))
	}
}
