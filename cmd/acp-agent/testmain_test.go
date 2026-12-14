package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestMain 把记忆库与会话数据都钉到临时目录。
//
// newApp 启动时会打开持久记忆、也会读写会话库（ACP/交互/-p 三条路径都走它）。
// 默认都落在用户真实的 %AppData%\acp-agent 下，而测试里的 root 是 t.TempDir()，
// 于是每个用例都会在 sessions/ 下**新建一个分区库**（sha1(root)[:12]）——
// 实测跑几轮 go test 就往用户目录里堆了几百个空库，索引同步要扫的库数从 333
// 涨到 816，每次 --search 都得多花 1 秒。所以整个包统一改道。
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "acp-agent-test")
	if err != nil {
		os.Exit(m.Run())
	}
	_ = os.Setenv("ACP_AGENT_MEMORY_DIR", filepath.Join(dir, "memory"))
	_ = os.Setenv("ACP_AGENT_DATA", filepath.Join(dir, "data"))
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

// TestTestMainIsolatesDataDir 钉住 TestMain 的改道：删掉那两行 Setenv 的话，
// 每个用例又会在真实 %AppData%\acp-agent\sessions 下新建一个分区库
// （实测几轮 go test 堆了 800+ 个空库，每个 --search 要多扫 1 秒）。
func TestTestMainIsolatesDataDir(t *testing.T) {
	data := os.Getenv("ACP_AGENT_DATA")
	if data == "" {
		t.Fatal("TestMain 必须把 ACP_AGENT_DATA 改道到临时目录")
	}
	if !strings.HasPrefix(strings.ToLower(data), strings.ToLower(os.TempDir())) {
		t.Fatalf("ACP_AGENT_DATA 应在临时目录下，实际 %q", data)
	}
}
