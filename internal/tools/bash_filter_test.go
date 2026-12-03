package tools

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/leijux/acp-agent/internal/snip"
)

// repoRoot 是仓库根目录：真跑 go 命令的用例要一个真模块。
func repoRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Skip("拿不到测试文件路径")
	}
	return filepath.Dir(filepath.Dir(filepath.Dir(file)))
}

// fakeOutputFilter 让「注入/压缩/退出码」这三条规则可以脱离真跑 go test 验证。
type fakeOutputFilter struct {
	plan       snip.Plan
	planOK     bool
	compressed string
	applyOK    bool
}

func (f *fakeOutputFilter) Plan(string) (snip.Plan, bool) { return f.plan, f.planOK }
func (f *fakeOutputFilter) Apply(snip.Plan, string) (string, bool) {
	return f.compressed, f.applyOK
}

// 成功时：结果里是压缩后的文本 + 原文路径；原文必须真的落盘（模型要细节时靠它）。
func TestBashFilterCompressesOnSuccess(t *testing.T) {
	ff := &fakeOutputFilter{
		plan:       snip.Plan{Filter: "go-test", Command: "echo hello", Original: "echo hello"},
		planOK:     true,
		compressed: "1 passed, 0 failed",
		applyOK:    true,
	}
	tool := &BashTool{Policy: testPolicy(t), Manager: NewBashManager(testPolicy(t)), Filter: ff}

	res, err := tool.Execute(context.Background(), Args{"command": "echo hello"})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	text := res.Text()
	if !strings.Contains(text, "1 passed, 0 failed") {
		t.Fatalf("应给出压缩结果:\n%s", text)
	}
	if !strings.Contains(text, "输出已压缩") || !strings.Contains(text, "完整原文") {
		t.Fatalf("缺少压缩说明:\n%s", text)
	}
	d, _ := res.Details.(map[string]any)
	path, _ := d["rawOutput"].(string)
	if path == "" {
		t.Fatalf("Details 缺 rawOutput: %+v", d)
	}
	t.Cleanup(func() { os.Remove(path) })
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("原文没落盘: %v", err)
	}
	if strings.TrimSpace(string(raw)) != "hello" {
		t.Fatalf("原文不对: %q", raw)
	}
	if d["filtered"] != "go-test" {
		t.Fatalf("Details.filtered 不对: %+v", d)
	}
}

// 失败时不用压缩结果：过滤器的失败摘要会把要查的细节丢掉。
func TestBashFilterKeepsRawOnFailure(t *testing.T) {
	ff := &fakeOutputFilter{
		// Command 就是工具**会真正执行**的那条（注入后的形态）；假的这里保持原样。
		plan:       snip.Plan{Filter: "go-test", Command: "echo detail-line; exit 3", Original: "echo detail-line; exit 3"},
		planOK:     true,
		compressed: "0 passed, 1 failed",
		applyOK:    true,
	}
	tool := &BashTool{Policy: testPolicy(t), Manager: NewBashManager(testPolicy(t)), Filter: ff}

	res, err := tool.Execute(context.Background(), Args{"command": "echo detail-line; exit 3"})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	text := res.Text()
	if !strings.Contains(text, "detail-line") {
		t.Fatalf("失败时应给原文:\n%s", text)
	}
	if strings.Contains(text, "输出已压缩") {
		t.Fatalf("失败时不该压缩:\n%s", text)
	}
}

// 过滤器说「这条命令不压」时，行为必须与没装过滤器完全一致。
func TestBashFilterPassesThroughWhenNotPlanned(t *testing.T) {
	ff := &fakeOutputFilter{planOK: false, applyOK: true, compressed: "不该出现"}
	tool := &BashTool{Policy: testPolicy(t), Manager: NewBashManager(testPolicy(t)), Filter: ff}

	res, err := tool.Execute(context.Background(), Args{"command": "echo plain"})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !strings.Contains(res.Text(), "plain") || strings.Contains(res.Text(), "不该出现") {
		t.Fatalf("应原样返回:\n%s", res.Text())
	}
	if strings.Contains(res.Text(), "输出已压缩") {
		t.Fatalf("不该有压缩说明:\n%s", res.Text())
	}
}

// 真跑一条 go 命令，验证 Plan → 执行 → 压缩 → 落盘这条链路接得上
// （前面的用例用的是假过滤器）。
func TestBashFilterRealGoBuild(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("没有 go 可执行文件")
	}
	f, err := snip.New(nil)
	if err != nil {
		t.Fatalf("snip.New: %v", err)
	}
	p := testPolicy(t)
	p.Root = repoRoot(t)
	tool := &BashTool{Policy: p, Manager: NewBashManager(p), Filter: f}

	res, err := tool.Execute(context.Background(), Args{"command": "go build ./internal/snip/", "timeout": 120000})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	text := res.Text()
	if !strings.Contains(text, "ok (compiled)") {
		t.Fatalf("应压成 ok (compiled):\n%s", text)
	}
	if !strings.Contains(text, "输出已压缩：go-build") {
		t.Fatalf("缺少压缩说明:\n%s", text)
	}
	if !strings.Contains(text, "命令原本没有输出") {
		t.Fatalf("无输出时不该提「完整原文」那一套:\n%s", text)
	}
	d, _ := res.Details.(map[string]any)
	if path, _ := d["rawOutput"].(string); path != "" {
		t.Fatalf("无输出时不该落盘: %s", path)
	}
}

// 开关一路传到工具：没开时 bash 不该带过滤器。
func TestRegistryFilterOutputFollowsOption(t *testing.T) {
	for _, want := range []bool{false, true} {
		reg, _ := DefaultRegistry(Options{Policy: testPolicy(t), FilterOutput: want})
		tool, ok := reg.Get("bash")
		if !ok {
			t.Fatal("没有注册 bash")
		}
		bt, ok := tool.(*BashTool)
		if !ok {
			t.Fatalf("bash 类型不对: %T", tool)
		}
		if want && bt.Filter == nil {
			t.Fatal("开了 FilterOutput，bash 却没拿到过滤器")
		}
		if !want && bt.Filter != nil {
			t.Fatal("没开 FilterOutput，bash 却有过滤器")
		}
	}
}
