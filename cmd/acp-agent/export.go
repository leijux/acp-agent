package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/leijux/acp-agent/internal/agent"
)

// exportMarkdown 把当前会话导出成 Markdown 文件，返回写出的绝对路径。
//
// 顺带把会话刷进库（saveSession）：先落盘再导出，免得导出的只是内存里还没保存
// 的那一版（比如刚被 kill 前的最后一轮）。
func (a *app) exportMarkdown(arg string) (string, error) {
	msgs := a.sess.Messages()
	if len(msgs) == 0 {
		return "", errors.New("会话还是空的，没有可导出的内容")
	}
	a.saveSession()

	path := resolveExportPath(a.cfg.Root, a.sessID, arg)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", err
	}
	model := a.agent.Model().Provider + "/" + a.agent.Model().ID
	if err := os.WriteFile(path, []byte(sessionMarkdown(a.sessID, a.cfg.Root, model, msgs)), 0o644); err != nil {
		return "", err
	}
	return path, nil
}

// resolveExportPath 把 /save 的参数解析成绝对路径：
//   - 空参数 → session-<id>.md；
//   - 相对路径按**工作目录**（--root）解析，不按进程 cwd —— 两者可能不同；
//   - 没有后缀就补 .md（`/save notes` 写成 notes.md，而不是覆盖 notes 原文件）。
func resolveExportPath(root, id, arg string) string {
	path := strings.TrimSpace(arg)
	if path == "" {
		if id == "" {
			id = "session"
		}
		path = id + ".md"
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(root, path)
	}
	if filepath.Ext(path) == "" {
		path += ".md"
	}
	return filepath.Clean(path)
}

// sessionMarkdown 组装导出文件的完整内容：首部元信息 + Markdown 正文。
func sessionMarkdown(id, root, model string, msgs []agent.Message) string {
	var b strings.Builder
	title := id
	if title == "" {
		title = "(未分配)"
	}
	fmt.Fprintf(&b, "# 会话 %s\n\n", title)
	fmt.Fprintf(&b, "- 导出时间：%s\n", time.Now().Format("2006-01-02 15:04:05"))
	if root != "" {
		fmt.Fprintf(&b, "- 工作目录：%s\n", root)
	}
	if model != "" {
		fmt.Fprintf(&b, "- 模型：%s\n", model)
	}
	fmt.Fprintf(&b, "- 消息：%d 条\n\n", len(msgs))
	b.WriteString(agent.FormatMarkdown(msgs))
	return b.String()
}
