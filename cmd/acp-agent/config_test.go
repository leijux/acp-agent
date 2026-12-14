package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/leijux/acp-agent/internal/web"
)

// 写一个配置文件并让 LoadConfig 指向它。
func useConfigFile(t *testing.T, content string) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ACP_AGENT_CONFIG", path)
}

func TestConfigPriorityFileEnvFlag(t *testing.T) {
	useConfigFile(t, `{
		"provider": "openai",
		"model": "gpt-4.1",
		"baseURL": "https://from-file/v1",
		"permissions": "readonly",
		"maxTurns": 5,
		"root": "/file/root"
	}`)
	t.Setenv("ACP_AGENT_MODEL", "from-env")
	t.Setenv("ACP_AGENT_BASE_URL", "https://from-env/v1")
	t.Setenv("ACP_AGENT_PERMISSIONS", "auto")
	t.Setenv("ACP_AGENT_MAX_TURNS", "42")
	t.Setenv("ACP_AGENT_ROOT", "/env/root")

	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	cfg.applyEnv()

	// 环境变量覆盖配置文件
	if cfg.Model != "from-env" || cfg.BaseURL != "https://from-env/v1" ||
		cfg.Permissions != "auto" || cfg.MaxTurns != 42 || cfg.Root != "/env/root" {
		t.Fatalf("环境变量未覆盖配置文件: %+v", cfg)
	}

	// flag 覆盖环境变量
	f := &flags{model: "from-flag", permissions: "readonly", root: "/flag/root", maxTurns: 3, maxTurnsSet: true}
	cfg.applyFlags(f)
	if cfg.Model != "from-flag" || cfg.Permissions != "readonly" ||
		cfg.Root != "/flag/root" || cfg.MaxTurns != 3 {
		t.Fatalf("flag 未覆盖环境变量: %+v", cfg)
	}
	// 未指定的字段保留 env 值
	if cfg.BaseURL != "https://from-env/v1" {
		t.Fatalf("未指定的 baseURL 被改写: %q", cfg.BaseURL)
	}
}

func TestConfigEnvProviderAndThinking(t *testing.T) {
	useConfigFile(t, `{"provider":"openai","thinkingLevel":"low"}`)
	t.Setenv("ACP_AGENT_PROVIDER", "ollama")
	t.Setenv("ACP_AGENT_THINKING", "high")
	t.Setenv("ACP_AGENT_SESSION", "/tmp/s.jsonl")
	t.Setenv("ACP_AGENT_TEMPERATURE", "0.35")

	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	cfg.applyEnv()
	cfg.applyDefaults()

	if cfg.Provider != "ollama" {
		t.Fatalf("provider = %q", cfg.Provider)
	}
	if cfg.ThinkingLevel != "high" {
		t.Fatalf("thinkingLevel = %q", cfg.ThinkingLevel)
	}
	if cfg.Session != "/tmp/s.jsonl" {
		t.Fatalf("session = %q", cfg.Session)
	}
	if cfg.Temperature != 0.35 {
		t.Fatalf("temperature = %v", cfg.Temperature)
	}
}

// 非法数值不应把配置弄坏，静默忽略并退回配置文件/默认值。
func TestConfigEnvInvalidNumbersIgnored(t *testing.T) {
	useConfigFile(t, `{"maxTurns": 9}`)
	t.Setenv("ACP_AGENT_MAX_TURNS", "abc")
	t.Setenv("ACP_AGENT_TEMPERATURE", "hot")

	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	cfg.applyEnv()
	cfg.applyDefaults()

	if cfg.MaxTurns != 9 {
		t.Fatalf("非法 maxTurns 污染了配置: %d", cfg.MaxTurns)
	}
	if cfg.Temperature != 0 {
		t.Fatalf("非法 temperature 污染了配置: %v", cfg.Temperature)
	}
}

func TestConfigDefaultsWhenNothingSet(t *testing.T) {
	t.Setenv("ACP_AGENT_CONFIG", filepath.Join(t.TempDir(), "missing.json"))
	for _, k := range []string{
		"ACP_AGENT_PROVIDER", "ACP_AGENT_MODEL", "ACP_AGENT_BASE_URL", "ACP_AGENT_PERMISSIONS",
		"ACP_AGENT_ROOT", "ACP_AGENT_SESSION", "ACP_AGENT_THINKING", "ACP_AGENT_MAX_TURNS",
		"ACP_AGENT_TEMPERATURE", "ACP_AGENT_WEB_SEARCH_PROVIDER", "ACP_AGENT_WEB_SEARCH_API_KEY",
		"ACP_AGENT_WEB_SEARCH_BASE_URL", "ACP_AGENT_WEB_OFF", "TAVILY_API_KEY", "BRAVE_API_KEY", "EXA_API_KEY",
	} {
		t.Setenv(k, "")
	}

	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	cfg.applyEnv()
	cfg.applyDefaults()

	if cfg.Provider != "deepseek" {
		t.Fatalf("默认 provider = %q", cfg.Provider)
	}
	if cfg.Permissions != permAsk || cfg.MaxTurns != defaultMaxTurns || cfg.ThinkingLevel != "medium" {
		t.Fatalf("默认值不对: %+v", cfg)
	}
	if cfg.Root == "" {
		t.Fatal("root 应回退到 cwd")
	}
	if cfg.Web == nil || cfg.Web.Search.Provider != web.ProviderDuckDuckGo {
		t.Fatalf("web 后端应默认 duckduckgo：%+v", cfg.Web)
	}
}

// 轮数上限：默认 500 兜底，但 0 / 负数表示「不限制」。
//
// 只看值区分不了「没给」与「显式不限」（两者都是 0 附近的值），
// 所以 flag/env 另外记了一个「显式设置」标记，这里是那个约定的回归点。
func TestConfigMaxTurnsUnlimited(t *testing.T) {
	cases := []struct {
		name string
		file string
		env  string
		fl   *flags
		want int
	}{
		{"未设置", `{}`, "", nil, defaultMaxTurns},
		{"flag 正数", `{}`, "", &flags{maxTurns: 20, maxTurnsSet: true}, 20},
		{"flag 0", `{}`, "", &flags{maxTurns: 0, maxTurnsSet: true}, 0},
		{"flag 负数", `{}`, "", &flags{maxTurns: -1, maxTurnsSet: true}, 0},
		{"env 正数", `{}`, "50", nil, 50},
		{"env 负数", `{}`, "-1", nil, 0},
		{"文件正数", `{"maxTurns": 20}`, "", nil, 20},
		{"文件负数", `{"maxTurns": -1}`, "", nil, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			useConfigFile(t, tc.file)
			t.Setenv("ACP_AGENT_MAX_TURNS", tc.env)

			cfg, err := LoadConfig()
			if err != nil {
				t.Fatal(err)
			}
			cfg.applyEnv()
			if tc.fl != nil {
				cfg.applyFlags(tc.fl)
			}
			cfg.applyDefaults()
			if cfg.MaxTurns != tc.want {
				t.Fatalf("MaxTurns = %d, want %d", cfg.MaxTurns, tc.want)
			}
		})
	}
}

// web 配置的优先级：file < env < flag，off 能关掉。
func TestWebConfigPriority(t *testing.T) {
	t.Setenv("ACP_AGENT_WEB_SEARCH_PROVIDER", "searxng")
	t.Setenv("ACP_AGENT_WEB_SEARCH_BASE_URL", "https://sx.example")
	t.Setenv("ACP_AGENT_WEB_SEARCH_API_KEY", "")

	cfg := Config{Web: &web.Config{Search: web.SearchConfig{Provider: "tavily", APIKey: "from-file"}}}
	cfg.applyEnv()
	if cfg.Web.Search.Provider != "searxng" || cfg.Web.Search.BaseURL != "https://sx.example" {
		t.Fatalf("env 未生效：%+v", cfg.Web.Search)
	}
	if cfg.Web.Search.APIKey != "from-file" {
		t.Fatalf("空 env 不应清掉文件里的 key：%q", cfg.Web.Search.APIKey)
	}

	// flag 压过 env。
	cfg.applyFlags(&flags{webSearch: "exa", webSearchKey: "ek"})
	if cfg.Web.Search.Provider != "exa" || cfg.Web.Search.APIKey != "ek" {
		t.Fatalf("flag 未生效：%+v", cfg.Web.Search)
	}

	// --no-web 压过一切。
	cfg.applyFlags(&flags{noWeb: true})
	if cfg.Web.Search.Provider != web.ProviderOff {
		t.Fatalf("off 未生效：%q", cfg.Web.Search.Provider)
	}
}

// 第三方 key 环境变量能直接复用。
func TestWebConfigProviderKeyEnv(t *testing.T) {
	for _, k := range []string{"ACP_AGENT_WEB_SEARCH_API_KEY", "BRAVE_API_KEY", "EXA_API_KEY"} {
		t.Setenv(k, "")
	}
	t.Setenv("TAVILY_API_KEY", "tvly-from-env")
	cfg := Config{}
	cfg.applyEnv()
	if cfg.Web.Search.APIKey != "tvly-from-env" {
		t.Fatalf("key = %q", cfg.Web.Search.APIKey)
	}
}

// DataDir / ConfigPath 的环境变量覆盖。
func TestDataAndConfigPathEnv(t *testing.T) {
	t.Setenv("ACP_AGENT_DATA", "/tmp/dd")
	if got := DataDir(); got != "/tmp/dd" {
		t.Fatalf("DataDir() = %q", got)
	}
	t.Setenv("ACP_AGENT_CONFIG", "/tmp/cc.json")
	if got := ConfigPath(); got != "/tmp/cc.json" {
		t.Fatalf("ConfigPath() = %q", got)
	}
}

// skills 相关配置：路径列表与关闭开关（--no-skills / disableSkills）。
func TestConfigSkillsOptions(t *testing.T) {
	useConfigFile(t, `{"skills": ["extra/skills", "/abs/skills"], "disableSkills": true}`)
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Skills) != 2 || cfg.Skills[0] != "extra/skills" || cfg.Skills[1] != "/abs/skills" {
		t.Fatalf("skills 路径解析不对: %+v", cfg.Skills)
	}
	if !cfg.DisableSkills {
		t.Fatal("disableSkills 未解析")
	}

	// --no-skills 走 applyRunMode（与 --mode json / -p 同一处）
	t.Setenv("ACP_AGENT_CONFIG", filepath.Join(t.TempDir(), "missing.json"))
	base, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if base.DisableSkills {
		t.Fatal("默认不该关闭 skills")
	}
	withFlag := base
	if err := applyRunMode(&flags{noSkills: true}, &withFlag); err != nil {
		t.Fatalf("applyRunMode: %v", err)
	}
	if !withFlag.DisableSkills {
		t.Fatal("--no-skills 应置 DisableSkills")
	}
}

// --no-pi-skills 关掉 Pi 私有目录；默认与 --no-skills 无关（两者正交）。
func TestNoPiSkillsFlag(t *testing.T) {
	f, err := parseFlags([]string{"-p", "x", "--no-pi-skills"})
	if err != nil {
		t.Fatalf("parseFlags: %v", err)
	}
	var cfg Config
	cfg.applyFlags(f)
	if !cfg.NoPiSkills {
		t.Fatal("--no-pi-skills 应置 NoPiSkills")
	}
	if cfg.DisableSkills {
		t.Fatal("--no-pi-skills 不该连带关掉 .agents/skills")
	}

	// 默认不关
	var def Config
	f2, err := parseFlags([]string{"-p", "x"})
	if err != nil {
		t.Fatalf("parseFlags: %v", err)
	}
	def.applyFlags(f2)
	if def.NoPiSkills {
		t.Fatal("默认应读 Pi 私有技能目录")
	}
}

// 内嵌技能默认开；--no-builtin-skills 只关它，不影响磁盘发现。
func TestNoBuiltinSkillsFlag(t *testing.T) {
	f, err := parseFlags([]string{"-p", "x", "--no-builtin-skills"})
	if err != nil {
		t.Fatalf("parseFlags: %v", err)
	}
	var cfg Config
	cfg.applyFlags(f)
	if !cfg.NoBuiltinSkills {
		t.Fatal("--no-builtin-skills 应置 NoBuiltinSkills")
	}
	if cfg.DisableSkills || cfg.NoPiSkills {
		t.Fatal("--no-builtin-skills 不该连带关掉磁盘技能发现")
	}

	def, err := parseFlags([]string{"-p", "x"})
	if err != nil {
		t.Fatalf("parseFlags: %v", err)
	}
	var dcfg Config
	dcfg.applyFlags(def)
	if dcfg.NoBuiltinSkills {
		t.Fatal("默认应加载内嵌技能")
	}
}

// --skill 可重复，且值必须是路径（会被原样收进 SkillFiles）。
func TestSkillFlagRepeats(t *testing.T) {
	f, err := parseFlags([]string{
		"-p", "x",
		"--skill", "/tmp/a/SKILL.md",
		"--skill=/tmp/b/SKILL.md",
	})
	if err != nil {
		t.Fatalf("parseFlags: %v", err)
	}
	if len(f.skillFiles) != 2 || f.skillFiles[0] != "/tmp/a/SKILL.md" || f.skillFiles[1] != "/tmp/b/SKILL.md" {
		t.Fatalf("skillFiles = %v", f.skillFiles)
	}
	var cfg Config
	cfg.applyFlags(f)
	if len(cfg.SkillFiles) != 2 {
		t.Fatalf("SkillFiles = %v", cfg.SkillFiles)
	}
}

// ACP_AGENT_MCP_CONFIG 让编排器按智能体注入一份 MCP 配置文件（语义同 --mcp-config）。
func TestMCPConfigEnv(t *testing.T) {
	t.Setenv("ACP_AGENT_MCP_CONFIG", "/tmp/agent-42.json")
	var cfg Config
	cfg.applyEnv()
	if cfg.MCPConfig != "/tmp/agent-42.json" {
		t.Fatalf("MCPConfig = %q", cfg.MCPConfig)
	}
	// flag 优先于环境变量
	cfg.applyFlags(&flags{mcpConfig: "/tmp/explicit.json"})
	if cfg.MCPConfig != "/tmp/explicit.json" {
		t.Fatalf("flag 应覆盖环境变量，得到 %q", cfg.MCPConfig)
	}
}

// config.json 的 memory.embedding 要桥接成 MNEMON_EMBED_*：不依赖系统环境变量
// 也能启用记忆向量。
func TestMemoryEmbeddingFromConfig(t *testing.T) {
	useConfigFile(t, `{
		"provider": "deepseek",
		"model": "deepseek-flash",
		"memory": {
			"embedding": {
				"endpoint": "https://dashscope.aliyuncs.com/compatible-mode/v1",
				"model": "text-embedding-v4",
				"apiKey": "sk-from-file",
				"dimensions": 1024
			}
		}
	}`)
	// 开发机可能已经配了这些变量，先清空；t.Setenv 负责在用例结束时恢复。
	for _, k := range []string{
		"MNEMON_EMBED_ENDPOINT", "MNEMON_EMBED_MODEL", "MNEMON_EMBED_API_KEY",
		"MNEMON_EMBED_DIMENSIONS", "MNEMON_EMBED_PROTOCOL", "MNEMON_EMBED_KEEP_ALIVE",
	} {
		t.Setenv(k, "")
	}

	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	cfg.applyEnv()
	cfg.applyMemoryEnv()

	if got := os.Getenv("MNEMON_EMBED_ENDPOINT"); got != "https://dashscope.aliyuncs.com/compatible-mode/v1" {
		t.Fatalf("endpoint = %q", got)
	}
	if got := os.Getenv("MNEMON_EMBED_MODEL"); got != "text-embedding-v4" {
		t.Fatalf("model = %q", got)
	}
	if got := os.Getenv("MNEMON_EMBED_API_KEY"); got != "sk-from-file" {
		t.Fatalf("apiKey = %q", got)
	}
	if got := os.Getenv("MNEMON_EMBED_DIMENSIONS"); got != "1024" {
		t.Fatalf("dimensions = %q", got)
	}
}

// 环境变量仍然优先；空的 env 视为未设，文件值补齐（与 web 配置一致）。
func TestMemoryEmbeddingEnvWinsOverConfig(t *testing.T) {
	useConfigFile(t, `{
		"memory": {"embedding": {
			"endpoint": "https://from-file/v1",
			"model": "file-model"
		}}
	}`)
	t.Setenv("MNEMON_EMBED_ENDPOINT", "https://from-env/v1")
	t.Setenv("MNEMON_EMBED_MODEL", "")

	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	cfg.applyEnv()
	cfg.applyMemoryEnv()

	if got := os.Getenv("MNEMON_EMBED_ENDPOINT"); got != "https://from-env/v1" {
		t.Fatalf("环境变量应优先，得到 %q", got)
	}
	if got := os.Getenv("MNEMON_EMBED_MODEL"); got != "file-model" {
		t.Fatalf("空 env 应由配置文件补齐，得到 %q", got)
	}
}

// TestFlagsSubagentGate：并发闸门与中断策略必须能从命令行配置，
// 否则默认值一错就没有逃生口。
func TestFlagsSubagentGate(t *testing.T) {
	cfg := Config{}
	cfg.applyFlags(&flags{maxSubagents: 6, keepSubagents: true})
	if cfg.MaxSubagents != 6 {
		t.Errorf("MaxSubagents = %d，期望 6", cfg.MaxSubagents)
	}
	if cfg.Subagent == nil || !cfg.Subagent.KeepOnInterrupt {
		t.Fatalf("--keep-subagents-on-interrupt 没写进 Subagent: %+v", cfg.Subagent)
	}

	// 不传时保持零值：默认 4 由 tools 层决定，config 不该替它拍板。
	empty := Config{}
	empty.applyFlags(&flags{})
	if empty.MaxSubagents != 0 || empty.Subagent != nil {
		t.Errorf("不传 flag 时不该写值: MaxSubagents=%d Subagent=%+v", empty.MaxSubagents, empty.Subagent)
	}
}
