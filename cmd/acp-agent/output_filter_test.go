package main

import (
	"encoding/json"
	"testing"
)

// 输出压缩有两个入口：flag 与 config.json。两条都得真的到 Config 上，
// 否则 tools.Options 里永远是 false（功能静默失效，最难查的那种）。
func TestFilterOutputWiring(t *testing.T) {
	t.Run("flag", func(t *testing.T) {
		var cfg Config
		if err := applyRunMode(&flags{filterOutput: true}, &cfg); err != nil {
			t.Fatalf("applyRunMode: %v", err)
		}
		if !cfg.FilterOutput {
			t.Fatal("--filter-output 没写进 Config")
		}
	})

	t.Run("config.json", func(t *testing.T) {
		raw := `{"filterOutput": true, "filterDirs": ["D:/my/filters"]}`
		var cfg Config
		if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
			t.Fatalf("解析配置: %v", err)
		}
		if !cfg.FilterOutput {
			t.Fatal("filterOutput 键没生效")
		}
		if len(cfg.FilterDirs) != 1 || cfg.FilterDirs[0] != "D:/my/filters" {
			t.Fatalf("filterDirs = %v", cfg.FilterDirs)
		}
	})
}
