package tools

// 子代理的 git worktree 隔离。
//
// 为什么放在 tools 层而不是 cmd：Manager 是任务生命周期的所有者 —— 它知道
// 任务何时启动、何时结束，而 worktree 正好要在两端做事（启动前建，结束前采集
// 改动）。cmd 只负责「在哪个目录里起子进程」（把 spec.Worktree 当 --root）。
//
// 三条硬约束（见 docs/subagent-scheduling.md §5）：
//  1. 目录默认在仓库内 `<repo>/.acp-worktrees/<job-id>`，用 `.git/info/exclude`
//     排除 —— 不动 .gitignore（那是版本控制的一部分）；
//  2. `git worktree add/remove` 必须串行（`.git/worktrees` 有锁，并发会撞）；
//  3. 分支名由调用方（主 agent）决定；不传就 --detach，不占分支名。

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// WorktreeSpec 描述一个任务的隔离工作区。
type WorktreeSpec struct {
	// Enabled 为真时给这个任务建 worktree。
	Enabled bool
	// Branch 是新分支名；空则 detached（不占分支名）。
	Branch string
	// Base 是起点（commit/tag/分支）；空则 HEAD。
	Base string
	// Dir 是工作区路径；空则 <RepoRoot>/.acp-worktrees/<job-id>。
	Dir string
}

// worktreeExcludeEntry 写进 .git/info/exclude 的条目（相对仓库根）。
const worktreeExcludeEntry = ".acp-worktrees/"

// prepareWorktree 为任务创建 worktree，返回工作区路径。
//
// 失败返回的错误一律包 ErrSubagentFatal：路径冲突、git 不可用、仓库不是 git
// 仓库 —— 这些重试都没用，只会再白花一次启动。
func (m *SubagentManager) prepareWorktree(ctx context.Context, id, repoRoot string, spec WorktreeSpec) (string, error) {
	if strings.TrimSpace(repoRoot) == "" {
		return "", fmt.Errorf("%w: worktree 需要仓库根目录", ErrSubagentFatal)
	}
	m.wtMu.Lock()
	defer m.wtMu.Unlock()

	dir := strings.TrimSpace(spec.Dir)
	if dir == "" {
		dir = filepath.Join(repoRoot, ".acp-worktrees", id)
	}
	if _, err := os.Stat(dir); err == nil {
		// 重试时上一次的工作区还在：不删（可能是要对比的现场），换一个带序号的目录。
		dir = fmt.Sprintf("%s-%d", dir, time.Now().UnixNano()%1000)
	}

	ensureWorktreeExclude(repoRoot)

	args := []string{"-C", repoRoot, "worktree", "add"}
	if spec.Branch != "" {
		args = append(args, "-b", spec.Branch)
	} else {
		args = append(args, "--detach")
	}
	args = append(args, dir)
	if spec.Base != "" {
		args = append(args, spec.Base)
	}
	if out, err := runGit(ctx, args...); err != nil {
		return "", fmt.Errorf("%w: git worktree add: %v（%s）", ErrSubagentFatal, err, firstLine(out))
	}
	return dir, nil
}

// collectWorktreeFiles 采集工作区里的改动文件（不靠模型自报）。
//
// 采集失败不算任务失败：改动清单是「附加信息」，git 临时不可用不该让一次
// 成功的任务变成失败。
func collectWorktreeFiles(ctx context.Context, dir string) []string {
	out, err := runGit(ctx, "-C", dir, "status", "--porcelain")
	if err != nil {
		return nil
	}
	var files []string
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimRight(line, "\r")
		if len(line) < 4 {
			continue
		}
		// " M path" / "?? path" / "R  old -> new"
		path := strings.TrimSpace(line[3:])
		if i := strings.Index(path, " -> "); i >= 0 {
			path = path[i+4:]
		}
		path = strings.Trim(path, `"`)
		if path != "" {
			files = append(files, path)
		}
		if len(files) >= 50 { // 够主 agent 判断了，不刷屏
			break
		}
	}
	return files
}

// CleanupWorktree 删除任务的工作区（不删分支：分支名与去留由主 agent 决定）。
//
// 返回值：true = 已经删干净；false = 目录仍被占用（Windows 上很常见：杀毒/索引
// 服务正在扫刚检出的一堆文件），已转后台重试，稍后自己会消失。
func (m *SubagentManager) CleanupWorktree(id string) (bool, error) {
	if m == nil {
		return false, ErrSubagentNotFound
	}
	m.mu.Lock()
	j, ok := m.jobs[id]
	if !ok {
		m.mu.Unlock()
		return false, fmt.Errorf("%w: %s", ErrSubagentNotFound, id)
	}
	dir, root := j.Worktree, j.repoRoot
	m.mu.Unlock()
	if dir == "" || root == "" {
		return true, nil
	}

	m.wtMu.Lock()
	defer m.wtMu.Unlock()

	// 收尾分两步，因为 Windows 上「git 删注册」与「文件系统删目录」经常只成功一半：
	//   1) 先让 git 摘掉登记（失败也不打紧，后面 prune 兜底）；
	//   2) 再自己 RemoveAll 目录。
	// 只对我们自己建的 <root>/.acp-worktrees/ 路径做 RemoveAll；
	// 用户显式指定的 Dir 交给 git，避免误删别人的目录。
	managed := filepath.Join(root, ".acp-worktrees") + string(filepath.Separator)
	out, gitErr := runGit(context.Background(), "-C", root, "worktree", "remove", "--force", dir)
	if !strings.HasPrefix(dir, managed) {
		if gitErr != nil {
			return false, fmt.Errorf("tools: 删除 worktree %s: %v（%s）", dir, gitErr, firstLine(out))
		}
		m.clearWorktree(j)
		return true, nil
	}

	// 同步多试几次：实测子代理退出后 1–3 秒内 Defender 才放开刚检出的文件，
	// 3.2 秒足够覆盖绝大多数情况；超过就转后台（长驻进程里会继续试）。
	rmErr := removeTreeWithRetry(dir, 8)
	if rmErr == nil {
		_, _ = runGit(context.Background(), "-C", root, "worktree", "prune")
		m.clearWorktree(j)
		return true, nil
	}

	// 还占着（典型：Defender 正在扫 worktree 里几千个文件）。转到后台继续试，
	// 工具立即返回 —— 别让模型为一次删目录等半分钟。
	go m.retryCleanupWorktree(dir, root)
	return false, nil
}

// retryCleanupWorktree 在后台把删不掉的目录继续删（最多 60s）。
func (m *SubagentManager) retryCleanupWorktree(dir, root string) {
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		time.Sleep(time.Second)
		m.wtMu.Lock()
		err := removeTreeWithRetry(dir, 1)
		if err == nil {
			_, _ = runGit(context.Background(), "-C", root, "worktree", "prune")
		}
		m.wtMu.Unlock()
		if err == nil {
			return
		}
	}
}

// removeTreeWithRetry 删目录并重试（间隔 300ms）。
func removeTreeWithRetry(dir string, attempts int) error {
	var err error
	for i := 0; i < attempts; i++ {
		if err = os.RemoveAll(dir); err == nil {
			return nil
		}
		if i < attempts-1 {
			time.Sleep(300 * time.Millisecond)
		}
	}
	return err
}

// ensureWorktreeExclude 把 ".acp-worktrees/" 写进 .git/info/exclude（幂等）。
//
// 用 exclude 而不是 .gitignore：后者是仓库内容的一部分，替用户改它等于
// 偷偷改别人的版本控制。exclude 是本地配置，不进提交。
func ensureWorktreeExclude(repoRoot string) {
	gitDir := filepath.Join(repoRoot, ".git")
	if st, err := os.Stat(gitDir); err != nil || !st.IsDir() {
		// worktree 里 .git 是文件；子模块也可能不是目录。这两种情况都不处理。
		return
	}
	infoDir := filepath.Join(gitDir, "info")
	if err := os.MkdirAll(infoDir, 0o755); err != nil {
		return
	}
	path := filepath.Join(infoDir, "exclude")
	body, err := os.ReadFile(path)
	if err == nil && strings.Contains(string(body), worktreeExcludeEntry) {
		return
	}
	if err != nil && !os.IsNotExist(err) {
		return
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	if len(body) > 0 && !strings.HasSuffix(string(body), "\n") {
		f.WriteString("\n")
	}
	f.WriteString("# acp-agent 的子代理工作区\n")
	f.WriteString(worktreeExcludeEntry + "\n")
}

// runGit 跑一条 git 命令并返回合并输出。
func runGit(ctx context.Context, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	return s
}

// clearWorktree 把 job 上的工作区路径清掉（避免重复清理/展示陈旧路径）。
func (m *SubagentManager) clearWorktree(j *subagentJob) {
	m.mu.Lock()
	j.Worktree = ""
	m.mu.Unlock()
}
