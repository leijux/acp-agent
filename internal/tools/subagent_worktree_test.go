package tools

// worktree 隔离的测试：用真的 git 仓库（git 行为只能实测，mock 出来的是假的）。

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func gitRepo(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("没有 git")
	}
	dir := t.TempDir()
	for _, args := range [][]string{
		{"init", "-q"},
		{"config", "user.email", "t@example.com"},
		{"config", "user.name", "t"},
	} {
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"add", "."}, {"commit", "-qm", "init"}} {
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	return dir
}

// TestSubagentWorktreeIsolation：两个并行 worker 各自在自己的工作区改同一个文件，
// 互不影响；结果里能拿到 worktree 路径与改动文件。
func TestSubagentWorktreeIsolation(t *testing.T) {
	repo := gitRepo(t)
	release := make(chan struct{})
	m := NewSubagentManagerEx(func(ctx context.Context, spec SubagentRunSpec) (SubagentOutcome, error) {
		// 每个任务在自己的 worktree 里改同名文件，内容各自不同。
		if err := os.WriteFile(filepath.Join(spec.Worktree, "a.txt"), []byte(spec.Task+"\n"), 0o644); err != nil {
			return SubagentOutcome{}, err
		}
		<-release
		return SubagentOutcome{Text: "ok:" + spec.Task}, nil
	})
	m.SetMaxRunning(2)

	a, err := m.StartTask(SubagentTask{ID: "a", Role: "worker", Task: "a", RepoRoot: repo,
		Worktree: &WorktreeSpec{Enabled: true}})
	if err != nil {
		t.Fatalf("StartTask: %v", err)
	}
	b, err := m.StartTask(SubagentTask{ID: "b", Role: "worker", Task: "b", RepoRoot: repo,
		Worktree: &WorktreeSpec{Enabled: true, Branch: "feat/b"}})
	if err != nil {
		t.Fatalf("StartTask: %v", err)
	}
	if a.Worktree != "" || b.Worktree != "" {
		t.Fatalf("提交时还没有工作区: %+v %+v", a.Worktree, b.Worktree)
	}

	// 等工作区建好并写完文件（粗暴但有界：轮询两个任务都 running 且 Worktree 非空）。
	waitWorktree := func(id string) SubagentJob {
		deadline := 5
		for i := 0; i < deadline*100; i++ {
			if j, ok := m.Get(id); ok && j.Worktree != "" {
				return j
			}
			sleepMS(10)
		}
		j, _ := m.Get(id)
		t.Fatalf("任务 %s 没拿到 worktree: %+v", id, j)
		return j
	}
	ja := waitWorktree("a")
	jb := waitWorktree("b")

	if ja.Worktree == jb.Worktree {
		t.Fatalf("两个任务共用了一个工作区: %s", ja.Worktree)
	}
	if !strings.HasSuffix(filepath.ToSlash(ja.Worktree), ".acp-worktrees/a") {
		t.Fatalf("默认目录应在 <repo>/.acp-worktrees/<id>，实际 %s", ja.Worktree)
	}
	if jb.Branch != "feat/b" {
		t.Fatalf("显式分支没生效: %q", jb.Branch)
	}

	// 两个工作区互不影响：各写各的，主仓库的 a.txt 也没变。
	//
	// 注意不能读完就算：runner 写入文件后阻塞在 <-release，而 waitWorktree 只等
	// 「worktree 路径非空」（那是启动前就填好的），两者之间没有先后保证 ——
	// 直接读会偶发读到空文件（实测在 CI 上大约一半概率）。
	readWant := func(dir, want string) {
		path := filepath.Join(dir, "a.txt")
		deadline := time.Now().Add(3 * time.Second)
		var last string
		for time.Now().Before(deadline) {
			if body, err := os.ReadFile(path); err == nil {
				last = string(body)
				if strings.TrimSpace(last) == want {
					return
				}
			}
			sleepMS(10)
		}
		t.Fatalf("%s 的 a.txt = %q，期望 %q（等 3s 仍未写入）", dir, last, want)
	}
	for _, c := range []struct{ dir, want string }{{ja.Worktree, "a"}, {jb.Worktree, "b"}} {
		readWant(c.dir, c.want)
	}
	if body, _ := os.ReadFile(filepath.Join(repo, "a.txt")); strings.TrimSpace(string(body)) != "a" {
		t.Fatalf("主工作区被污染: %q", body)
	}

	close(release)
	waitStatus(t, m, "a", SubagentDone)
	jbDone := waitStatus(t, m, "b", SubagentDone)
	if len(jbDone.Files) == 0 || jbDone.Files[0] != "a.txt" {
		t.Fatalf("改动文件采集不对: %v", jbDone.Files)
	}

	// .git/info/exclude 里要有条目（否则用户的 git status 会被工作区刷屏）。
	ex, err := os.ReadFile(filepath.Join(repo, ".git", "info", "exclude"))
	if err != nil || !strings.Contains(string(ex), worktreeExcludeEntry) {
		t.Fatalf(".git/info/exclude 没写入 %q: %v %s", worktreeExcludeEntry, err, ex)
	}

	// 清理：删掉一个工作区，另一个不受影响。
	okClean, err := m.CleanupWorktree("a")
	if err != nil || !okClean {
		t.Fatalf("CleanupWorktree: ok=%v err=%v", okClean, err)
	}
	if _, err := os.Stat(ja.Worktree); !os.IsNotExist(err) {
		t.Fatalf("工作区 a 没删掉: %v", err)
	}
	if _, err := os.Stat(jb.Worktree); err != nil {
		t.Fatalf("工作区 b 被误删: %v", err)
	}
}

// TestSubagentWorktreeNeedsRunnerEx：旧 runner 不支持 worktree，要当场拒绝，
// 不能悄悄退化成「在共享目录里干活」（那比不隔离更糟）。
func TestSubagentWorktreeNeedsRunnerEx(t *testing.T) {
	m := NewSubagentManager(func(ctx context.Context, role, task string) (string, error) {
		return "ok", nil
	})
	_, err := m.StartTask(SubagentTask{ID: "a", Role: "worker", Task: "a",
		RepoRoot: t.TempDir(), Worktree: &WorktreeSpec{Enabled: true}})
	if err == nil || !strings.Contains(err.Error(), "SubagentRunnerEx") {
		t.Fatalf("应拒绝 worktree 请求，得到 %v", err)
	}
	// 拒绝后不能留下半启动的任务。
	if got := m.Running() + m.Queued(); got != 0 {
		t.Fatalf("不该有任务被启动: %d", got)
	}
}
