package main

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/leijux/acp-agent/internal/mcp"
	"github.com/leijux/acp-agent/internal/tools"
)

// connectMCP 按配置连接所有 MCP server，并把它们的工具注册进 reg。
//
// 设计要点：
//   - 连接失败不阻断启动。远程 server 常因网络、凭据、依赖缺失不可用，
//     为此让整个 CLI 起不来是过度反应；错误打到 stderr 即可。
//   - 注册发生在 wrapRegistry 之前（调用方保证），所以远程工具和内置
//     工具共享同一套权限门禁。
//   - 返回的 Manager 由 app 持有，退出时 Close 回收子进程树。
//
// connectMCP 加载 MCP 配置并连接。
//
// quiet 为真时不往 term 打启动日志：/reload 发生在 TUI 渲染期间，直接写 stderr
// 会把界面顶花（启动路径在 ui.Run 之前，没这个问题）。
func connectMCP(ctx context.Context, cfg Config, reg *tools.Registry, term *terminal, quiet bool) (*mcp.Manager, error) {
	logf := term.logf
	if quiet {
		logf = func(string, ...any) {}
	}
	if cfg.NoMCP {
		return nil, nil
	}
	mcpCfg, err := loadMCPConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("加载 MCP 配置: %w", err)
	}
	if len(mcpCfg.MCPServers) == 0 {
		return nil, nil
	}
	if err := mcpCfg.Validate(); err != nil {
		return nil, fmt.Errorf("MCP 配置有误: %w", err)
	}

	mgr := mcp.NewManager(mcpCfg,
		mcp.WithConnectTimeout(30*time.Second),
		mcp.WithServerErrorHandler(func(name string, err error) {
			logf("MCP %s: %v\n", name, err)
		}),
	)
	// Connect 返回聚合错误（部分 server 失败），这些不该挡住启动。
	if err := mgr.Connect(ctx); err != nil {
		logf("MCP: %v\n", err)
	}

	if skipped, err := mgr.RegisterInto(reg); err != nil {
		logf("MCP: 注册工具失败: %v\n", err)
	} else if len(skipped) > 0 {
		logf("MCP: 以下工具与内置工具重名，已跳过: %v\n", skipped)
	}

	// 远端 tools/list_changed 时同步 Registry。
	//
	// 注意 reg 是「底层」注册表，上层还有一层权限门禁视图（wrapRegistry 用
	// Registry.UseBase 建的是视图而不是拷贝），所以这里的增删会自动穿透到
	// 模型看到的工具表 —— 不需要也不应该再去通知视图。
	mgr.SetToolsChangedHandler(func([]tools.Tool) {
		if err := mgr.SyncRegistry(reg); err != nil {
			logf("MCP: 同步工具失败: %v\n", err)
		}
	})

	if len(mgr.Tools()) > 0 {
		connected := 0
		for _, st := range mgr.Status() {
			if st.Connected {
				connected++
			}
		}
		logf("MCP: %d 个 server，%d 个工具（%s）\n",
			connected, len(mgr.Tools()), describeSources(cfg, mcpCfg))
	}
	return mgr, nil
}

// describeSources 把加载来源拼成一行，没有时返回 "无配置文件"。
func describeSources(cfg Config, mc *mcp.Config) string {
	var parts []string
	if mc != nil {
		parts = append(parts, mc.SourceFiles...)
	}
	switch {
	case looksLikeJSON(cfg.MCPConfig):
		parts = append(parts, "内联 JSON（--mcp-config）")
	case cfg.MCPConfig != "":
		// 显式指定的文件以前完全不显示，排查来源时最需要它。
		parts = append(parts, cfg.MCPConfig+"（--mcp-config）")
	}
	// 判 --mcp-json 要看 hadInlineJSON：扩展会被合并进 MCPJSON，只看
	// MCPJSON != "" 会把「扩展」误报成「--mcp-json」。没有扩展文件时
	// MCPJSON 非空必然来自调用方，照旧显示（这条兜底让直接构造 Config 的
	// 调用方/测试不必关心那个内部标志）。
	if cfg.hadInlineJSON || (strings.TrimSpace(cfg.MCPJSON) != "" && len(cfg.ExtensionFiles) == 0) {
		parts = append(parts, "内联 JSON（--mcp-json）")
	}
	if len(cfg.ExtensionFiles) > 0 {
		parts = append(parts, "Pi 扩展（"+strings.Join(cfg.ExtensionFiles, ", ")+"）")
	}
	if len(parts) == 0 {
		return "无配置文件"
	}
	return strings.Join(parts, " + ")
}

// looksLikeJSON 报告配置字符串是不是内联 JSON 而不是文件路径。
// 路径几乎不可能以 { 开头（Windows 盘符肯定不是），所以这个判别足够稳。
func looksLikeJSON(s string) bool {
	return strings.HasPrefix(strings.TrimSpace(s), "{")
}

// closeMCP 结束所有 MCP 会话（含 stdio 子进程树）。
func closeMCP(mgr *mcp.Manager) {
	if mgr == nil {
		return
	}
	_ = mgr.Close()
}

// runMCPStatus 连接所有配置的 MCP server，打印状态与工具清单后退出。
// 排查「配置写对了但模型看不到工具」这类问题的最短路径。
func runMCPStatus(ctx context.Context, cfg Config) error {
	if cfg.NoMCP {
		fmt.Println("--no-mcp：未连接任何 MCP server")
		return nil
	}
	mcpCfg, err := loadMCPConfig(cfg)
	if err != nil {
		return err
	}
	fmt.Println("MCP 配置来源:", describeSources(cfg, mcpCfg))
	switch {
	case looksLikeJSON(cfg.MCPConfig):
		fmt.Println("（--mcp-config 内联 JSON，未读任何配置文件）")
	case cfg.MCPConfig != "":
		fmt.Println("（由 --mcp-config 指定）")
	default:
		fmt.Printf("搜索顺序: %s\n", strings.Join(mcp.DefaultPaths(cfg.Root), "  →  "))
	}
	// 与 describeSources 同一套判断：扩展会写进 MCPJSON，不能一看 MCPJSON
	// 非空就说「叠加了 --mcp-json」。
	if cfg.hadInlineJSON || (strings.TrimSpace(cfg.MCPJSON) != "" && len(cfg.ExtensionFiles) == 0) {
		fmt.Println("（并叠加了 --mcp-json 内联配置）")
	}
	if len(cfg.ExtensionFiles) > 0 {
		fmt.Println("（并叠加了 Pi 扩展里的 MCP 配置）")
	}
	if len(mcpCfg.MCPServers) == 0 {
		fmt.Println("未配置任何 MCP server。")
		return nil
	}
	if err := mcpCfg.Validate(); err != nil {
		fmt.Printf("配置校验警告: %v\n", err)
	}

	mgr := mcp.NewManager(mcpCfg, mcp.WithConnectTimeout(30*time.Second))
	if err := mgr.Connect(ctx); err != nil {
		fmt.Printf("连接警告: %v\n", err)
	}
	defer mgr.Close()

	for _, st := range mgr.Status() {
		state := "✗ 未连接"
		if st.Connected {
			state = "✓ 已连接"
		}
		fmt.Printf("\n[%s] %s  (%s)\n", st.Name, state, st.Transport)
		if st.ServerName != "" {
			fmt.Printf("  server: %s %s  protocol=%s\n", st.ServerName, st.Version, st.Protocol)
		}
		if st.Err != nil {
			fmt.Printf("  错误: %v\n", st.Err)
		}
		for _, tool := range mgr.Tools() {
			if !strings.HasPrefix(tool.Name(), "mcp__"+st.Name+"__") {
				continue
			}
			flag := ""
			if m, ok := tool.(tools.Mutation); ok && m.Mutates() {
				flag = " [需确认]"
			}
			desc := tool.Description()
			if len(desc) > 70 {
				desc = desc[:70] + "…"
			}
			fmt.Printf("  - %s%s\n    %s\n", tool.Name(), flag, desc)
		}
	}
	return nil
}

// loadMCPConfig 把 Config 里的几种来源组装成最终配置：
//
//	基础层：--mcp-config（路径或内联 JSON）> 默认位置的文件
//	叠加层：--mcp-json 内联 JSON（同名 server 覆盖，方便临时注入）
func loadMCPConfig(cfg Config) (*mcp.Config, error) {
	var (
		base *mcp.Config
		err  error
	)
	switch {
	case looksLikeJSON(cfg.MCPConfig):
		base, err = mcp.LoadJSON([]byte(cfg.MCPConfig))
	case cfg.MCPConfig != "":
		base, err = mcp.Load(cfg.MCPConfig)
	default:
		base, err = mcp.LoadFiles(mcp.DefaultPaths(cfg.Root)...)
	}
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(cfg.MCPJSON) == "" {
		return base, nil
	}
	inline, err := mcp.LoadJSON([]byte(cfg.MCPJSON))
	if err != nil {
		return nil, err
	}
	base.Merge(inline)
	return base, nil
}
