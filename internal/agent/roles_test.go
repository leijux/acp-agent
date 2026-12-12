package agent

import (
	"strings"
	"testing"

	"github.com/leijux/acp-agent/internal/tools"
)

// 角色表与 delegate 白名单必须同源：工具说支持 oracle、prompt 表里却没有，
// 就是「叫了名字但行为不变」的假角色。
func TestRolesMatchDelegateWhitelist(t *testing.T) {
	got, want := Roles(), tools.DefaultAgentRoles
	if len(got) != len(want) {
		t.Fatalf("Roles() = %v, delegate 白名单 = %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("第 %d 个角色不一致: %q vs %q", i, got[i], want[i])
		}
	}
}

// 每个角色都必须有 prompt，且都带上两条硬约束（无主会话历史 / 不许自建 worktree）。
func TestRolePromptCommonConstraints(t *testing.T) {
	seen := map[string]string{}
	for _, name := range Roles() {
		p := RolePrompt(name)
		if strings.TrimSpace(p) == "" {
			t.Fatalf("角色 %q 没有 prompt", name)
		}
		for _, must := range []string{"看不到主会话的历史", "git worktree"} {
			if !strings.Contains(p, must) {
				t.Errorf("角色 %q 的 prompt 缺 %q:\n%s", name, must, p)
			}
		}
		for other, prev := range seen {
			if p == prev {
				t.Errorf("角色 %q 与 %q 的 prompt 完全相同（复制粘贴漏改）", name, other)
			}
		}
		seen[name] = p
	}
}

// 空角色和未知角色都退化成「无额外指令」，不能让子代理起不来。
func TestRolePromptEmptyOrUnknown(t *testing.T) {
	if got := RolePrompt(""); got != "" {
		t.Errorf("空角色应返回空串，得到 %q", got)
	}
	if got := RolePrompt("supervisor"); got != "" {
		t.Errorf("未知角色应返回空串，得到 %q", got)
	}
	if KnownRole("supervisor") || KnownRole("") {
		t.Error("KnownRole 对未知/空角色应返回 false")
	}
	for _, name := range Roles() {
		if !KnownRole(name) {
			t.Errorf("KnownRole(%q) = false", name)
		}
	}
}

// 角色 prompt 要真的进 system prompt（拼在末尾），否则前面全是空转。
func TestRolePromptReachesSystemPrompt(t *testing.T) {
	prompt := BuildSystemPrompt(ContextOptions{
		BasePrompt:        "BASE",
		ExtraInstructions: RolePrompt("researcher"),
	})
	if !strings.HasPrefix(prompt, "BASE") {
		t.Fatalf("基础指令被挤掉了:\n%s", prompt)
	}
	if !strings.Contains(prompt, "调研者") {
		t.Fatalf("角色指令没进 system prompt:\n%s", prompt)
	}
	if strings.Contains(BuildSystemPrompt(ContextOptions{}), "调研者") {
		t.Fatal("没有角色时不该出现角色段")
	}
}

// Roles() 返回副本：调用方改了不能污染工具的白名单。
func TestRolesReturnsCopy(t *testing.T) {
	got := Roles()
	got[0] = "hacked"
	if Roles()[0] == "hacked" {
		t.Fatal("Roles() 暴露了内部切片")
	}
	if tools.DefaultAgentRoles[0] == "hacked" {
		t.Fatal("Roles() 改坏了 delegate 白名单")
	}
}
