package snip

import (
	"os"
	"strings"
	"testing"
)

func mustFilterer(t *testing.T) *Filterer {
	t.Helper()
	f, err := New(nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return f
}

// 需要注入参数的过滤器：参数必须落在子命令**之后**，否则 `go test ./... -json`
// 会把 -json 当成包路径。
func TestPlanInjectsAfterSubcommand(t *testing.T) {
	f := mustFilterer(t)

	cases := []struct {
		cmd      string
		wantCmd  string
		wantName string
	}{
		{"go test ./...", "go test -json ./...", "go-test"},
		{"go test -count=1 ./internal/tools/", "go test -json -count=1 ./internal/tools/", "go-test"},
		{"git status", "git status --porcelain", "git-status"},
		{"git -C sub status", "git -C sub status --porcelain", "git-status"},
		// 不需要注入的：命令保持原样。
		{"go build ./...", "go build ./...", "go-build"},
		{"go vet ./...", "go vet ./...", "go-vet"},
	}
	for _, c := range cases {
		p, ok := f.Plan(c.cmd)
		if !ok {
			t.Errorf("%q 应该命中 %s，却被拒绝", c.cmd, c.wantName)
			continue
		}
		if p.Filter != c.wantName {
			t.Errorf("%q 命中 %q，期望 %q", c.cmd, p.Filter, c.wantName)
		}
		if p.Command != c.wantCmd {
			t.Errorf("%q 注入后是 %q，期望 %q", c.cmd, p.Command, c.wantCmd)
		}
		if p.Original != c.cmd {
			t.Errorf("Original 被改了: %q", p.Original)
		}
	}
}

// 白名单之外的一律不动。git-diff 是最典型的：它会把 patch 换成 diffstat，
// 模型要补丁时就是丢信息。
func TestPlanRefusesNonWhitelisted(t *testing.T) {
	f := mustFilterer(t)
	for _, cmd := range []string{"git diff", "git log", "git status --porcelain", "go test -json ./..."} {
		if p, ok := f.Plan(cmd); ok {
			t.Errorf("%q 不该被压缩，却命中了 %q → %q", cmd, p.Filter, p.Command)
		}
	}
}

// 带 shell 语法的命令一律放弃：管道之后的输出已经不是过滤器假设的那个形态。
func TestPlanRefusesShellSyntax(t *testing.T) {
	f := mustFilterer(t)
	for _, cmd := range []string{
		"go test ./... | tail -5",
		"go test ./... 2>&1",
		"go test ./... && echo ok",
		"go test ./...; echo ok",
		"cd /tmp && go test ./...",
		"go test $(ls)",
		"go test `pwd`",
		"go test $PKG",
		"go test > out.txt",
		"go test ./... > /dev/null",
	} {
		if _, ok := f.Plan(cmd); ok {
			t.Errorf("%q 含 shell 语法，不该被压缩", cmd)
		}
	}
}

// snip 自己不解析 `go -C dir test` 这种全局选项在前面的形态（Lookup 不命中），
// 所以我们也不猜 —— 宁可不压，也不要把 -json 塞到错位置。
func TestPlanRefusesUnparsedGlobalFlagForm(t *testing.T) {
	if p, ok := mustFilterer(t).Plan("go -C sub test ./..."); ok {
		t.Fatalf("不该命中，得到 %+v", p)
	}
}

// 引号里的空格不该被当成分隔符；token 重建时要还原成能跑的命令。
func TestPlanHandlesQuotes(t *testing.T) {
	f := mustFilterer(t)
	p, ok := f.Plan(`go test -run 'TestAwait|TestPlan' ./...`)
	// -run 在 go-test 的 exclude_flags 里：这种情况不该过滤（用户显式挑了输出形态）。
	if ok {
		t.Fatalf("带 -run 的命令不该过滤，得到 %+v", p)
	}
	p, ok = f.Plan(`git status --untracked-files=all`)
	if !ok {
		t.Fatal("git status 带 --untracked-files=all 应命中")
	}
	if p.Command != `git status --porcelain --untracked-files=all` {
		t.Fatalf("注入结果不对: %q", p.Command)
	}
}

// 成功路径：go test 的 JSON 输出被压成一行计数。
func TestApplyGoTest(t *testing.T) {
	f := mustFilterer(t)
	raw := strings.Join([]string{
		`{"Action":"run","Package":"x","Test":"TestA"}`,
		`{"Action":"pass","Package":"x","Test":"TestA"}`,
		`{"Action":"pass","Package":"x"}`,
	}, "\n")
	p, ok := f.Plan("go test ./x")
	if !ok {
		t.Fatal("没命中 go-test")
	}
	out, ok := f.Apply(p, raw)
	if !ok {
		t.Fatal("压缩失败")
	}
	if out != "1 passed, 0 failed" {
		t.Fatalf("压缩结果 = %q", out)
	}
}

// 压成空文本不能用：模型会以为「什么也没输出」。
func TestApplyRejectsEmpty(t *testing.T) {
	f := mustFilterer(t)
	if _, ok := f.Apply(Plan{}, "whatever"); ok {
		t.Fatal("没有过滤器时不该压缩")
	}
	// 空输入：keep_lines 把内容全滤掉后输出空串，这时必须退回原文
	// （go-build / go-vet 不会走到这里：它们的 on_empty 会给出 "ok"）。
	p, ok := f.Plan("git status")
	if !ok {
		t.Fatal("没命中 git-status")
	}
	if _, ok := f.Apply(p, "\n\n"); ok {
		t.Fatal("空输出不该算压缩成功")
	}
}

func TestSpillWritesRaw(t *testing.T) {
	raw := "line1\nline2\n"
	path, err := Spill(raw)
	if err != nil {
		t.Fatalf("Spill: %v", err)
	}
	defer os.Remove(path)
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读回: %v", err)
	}
	if string(got) != raw {
		t.Fatalf("内容不一致: %q", got)
	}
	if !strings.Contains(path, "acp-agent-output") {
		t.Fatalf("路径应在 acp-agent-output 下: %s", path)
	}
}

func TestNamesOnlyListsWhitelist(t *testing.T) {
	f := mustFilterer(t)
	names := f.Names()
	if len(names) == 0 {
		t.Fatal("Names 为空")
	}
	for _, n := range names {
		if !allow[n] {
			t.Fatalf("Names 里出现了白名单外的 %q", n)
		}
	}
}
