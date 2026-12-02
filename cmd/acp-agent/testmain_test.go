package main

import (
	"os"
	"testing"
)

// TestMain 把记忆库钉到临时目录。
//
// newApp 启动时会打开持久记忆（ACP/交互/-p 三条路径都走它），默认落在用户真实的
// %AppData%\acp-agent\memory。测试不能往用户的记忆库里写数据，所以整个包统一改道。
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "acp-agent-test-memory")
	if err != nil {
		os.Exit(m.Run())
	}
	_ = os.Setenv("ACP_AGENT_MEMORY_DIR", dir)
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}
