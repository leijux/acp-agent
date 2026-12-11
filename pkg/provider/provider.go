// Package provider 是可独立使用的多模型客户端门面：OpenAI 兼容流式 +
// 内置端点预设 + 重试 + 模型表（窗口/输出上限/价格）。
//
// 只要「调一下模型」就这么用：
//
//	cl, err := provider.New(provider.Options{Name: "moonshot"}) // key 取 MOONSHOT_API_KEY
//	msg, err := cl.Complete(ctx, agent.Request{
//		Messages: []agent.Message{&agent.UserMessage{Content: []agent.Block{agent.TextBlock{Text: "hi"}}}},
//	})
//	fmt.Println(msg.Text())
//
// 想接进 agent loop 就把 Provider()/Model() 交给 ai.Config —— 两者共用
// 同一套消息类型，不需要在两层之间做转换。
package provider

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"strings"

	"github.com/leijux/acp-agent/internal/agent"
	iprovider "github.com/leijux/acp-agent/internal/provider"
)

// Endpoint 是内置端点（name / baseURL / key 环境变量 / 默认模型 / 额外头）。
type Endpoint = iprovider.Endpoint

// ModelInfo 是模型表里的一行（上下文窗口、输出上限、价格）。
type ModelInfo = iprovider.ModelInfo

// Endpoints 是内置端点表。
var Endpoints = iprovider.Endpoints

// LookupEndpoint 按短名查端点。
func LookupEndpoint(name string) (Endpoint, bool) { return iprovider.LookupEndpoint(name) }

// LookupModel 按模型 ID 查窗口/价格。
func LookupModel(id string) (ModelInfo, bool) { return iprovider.LookupModel(id) }

// ResolveModel 把 (provider 名, 模型 ID) 解析成一条完整的模型描述。
func ResolveModel(providerName, id string) agent.Model {
	return iprovider.ResolveModel(providerName, id)
}

// Options 配置客户端。零值可用（Name 空 = deepseek）。
type Options struct {
	// Name 是内置端点短名。未知名字会报错并列出可选值。
	Name string
	// APIKey 空 → 读端点预设的环境变量。
	APIKey string
	// BaseURL 覆盖端点地址（自建网关 / vLLM / 代理）。
	BaseURL string
	// Model 是默认模型 ID（影响 Model() 的返回值，不影响 Complete 的请求体）。
	Model string
	// Headers 追加到每个请求，覆盖端点预设的同名头。
	Headers map[string]string
	// Extra 合并进请求体的顶层字段（reasoning_effort、thinking 之类）。
	Extra map[string]any
	// MaxTokensField 覆盖输出上限的字段名（o 系列要 max_completion_tokens）。
	MaxTokensField string
	// Kind 覆盖端点家族（一般不用给，端点预设里已有）。
	Kind string
	// NoStreamUsage 对不认 stream_options 的网关置 true。
	NoStreamUsage *bool
	// HTTP 为 nil 时用内置的流式友好客户端。
	HTTP *http.Client
	// Retries 是总尝试次数（含首次）；0 = 4，负数 = 不重试。
	Retries int
}

// Client 是一个装配好重试的模型客户端。
type Client struct {
	name  string
	prov  agent.Provider
	model agent.Model
}

// New 构造客户端。不联网（首次请求才校验 key 是否真的有效）。
func New(o Options) (*Client, error) {
	name := strings.TrimSpace(o.Name)
	if name == "" {
		name = "deepseek"
	}
	ep, ok := iprovider.LookupEndpoint(name)
	if !ok {
		return nil, fmt.Errorf("未知 provider %q，可选：%s", name, strings.Join(EndpointNames(), ", "))
	}

	baseURL := o.BaseURL
	if baseURL == "" {
		baseURL = ep.BaseURL
	}
	key := o.APIKey
	if key == "" && ep.EnvKey != "" {
		key = os.Getenv(ep.EnvKey)
	}
	if ep.EnvKey != "" && key == "" && !isLocalURL(baseURL) {
		return nil, fmt.Errorf("缺少 API key：设置 %s 环境变量，或在 Options.APIKey 里给", ep.EnvKey)
	}

	headers := make(map[string]string, len(ep.Headers)+len(o.Headers))
	for k, v := range ep.Headers {
		headers[k] = v
	}
	for k, v := range o.Headers {
		headers[k] = v
	}

	noStreamUsage := ep.NoStreamUsage
	if o.NoStreamUsage != nil {
		noStreamUsage = *o.NoStreamUsage
	}
	kind := o.Kind
	if kind == "" {
		kind = ep.Kind
	}

	raw := iprovider.NewOpenAI(iprovider.OpenAIConfig{
		BaseURL:        baseURL,
		APIKey:         key,
		HTTP:           o.HTTP,
		Headers:        headers,
		Extra:          o.Extra,
		MaxTokensField: o.MaxTokensField,
		NoStreamUsage:  noStreamUsage,
		Kind:           kind,
	})

	var final agent.Provider = raw
	attempts := o.Retries
	if attempts == 0 {
		attempts = 4
	}
	if attempts > 0 {
		final = iprovider.Retry(raw, iprovider.RetryOptions{MaxAttempts: attempts})
	}

	modelID := strings.TrimSpace(o.Model)
	if modelID == "" {
		modelID = ep.DefaultModel
	}
	model := ep.ModelFor(modelID)
	if model.ContextWindow <= 0 {
		// 未知模型给保守窗口：估小了只会提前压缩，估大了会被上游 400。
		model.ContextWindow = 128_000
	}

	return &Client{name: name, prov: final, model: model}, nil
}

// EndpointNames 返回内置端点短名（报错信息与目录用）。
func EndpointNames() []string {
	out := make([]string, 0, len(Endpoints))
	for _, e := range Endpoints {
		out = append(out, e.Name)
	}
	return out
}

// Name 返回端点短名。
func (c *Client) Name() string { return c.name }

// Provider 返回底层 Provider（已带重试），可直接喂给 agent.Options / ai.Config。
func (c *Client) Provider() agent.Provider { return c.prov }

// Model 返回默认模型描述。
func (c *Client) Model() agent.Model { return c.model }

// ModelFor 用同一个端点的元信息解析另一个模型 ID（窗口/输出上限）。
func (c *Client) ModelFor(id string) agent.Model {
	if m := iprovider.ResolveModel(c.name, id); m.ID != "" {
		if m.ContextWindow <= 0 {
			m.ContextWindow = 128_000
		}
		return m
	}
	m := c.model
	m.ID = id
	return m
}

// Complete 跑一次请求，丢弃流式增量（问答/摘要这类不需要逐字显示的场合）。
func (c *Client) Complete(ctx context.Context, req agent.Request) (*agent.AssistantMessage, error) {
	return c.prov.Stream(ctx, req, nil)
}

// Stream 跑一次流式请求，增量交给 sink（sink 可为 nil）。
func (c *Client) Stream(ctx context.Context, req agent.Request, sink agent.Sink) (*agent.AssistantMessage, error) {
	return c.prov.Stream(ctx, req, sink)
}

// isLocalURL 判定「本地服务」：不需要 API key。
func isLocalURL(u string) bool {
	return strings.Contains(u, "127.0.0.1") || strings.Contains(u, "localhost") ||
		strings.Contains(u, "0.0.0.0") || strings.Contains(u, "::1")
}
