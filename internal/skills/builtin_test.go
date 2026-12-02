package skills

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 每个内嵌技能都得是能用的：有名字、有 description（否则 parseSkill 会丢掉它）、
// 有正文、位置是 builtin:<dir>。新增技能忘了写 description 吋这里。
func TestEveryBuiltinSkillIsUsable(t *testing.T) {
	for _, s := range Builtin() {
		if s.Name == "" || s.Description == "" {
			t.Errorf("内嵌技能 %q 缺 name/description", s.Path)
		}
		if strings.TrimSpace(s.Body) == "" {
			t.Errorf("内嵌技能 %q 正文为空", s.Name)
		}
		if !s.Embedded || s.Dir != "" || !strings.HasPrefix(s.Path, BuiltinPrefix) {
			t.Errorf("内嵌技能 %q 的来源标记不对：Embedded=%v Dir=%q Path=%q", s.Name, s.Embedded, s.Dir, s.Path)
		}
	}
}

// 内嵌技能必须真的进了二进制：没有它，memory 这类能力的说明书就只能靠
// system prompt 常驻，或者指望用户在 .agents/skills 里摆一份。
func TestBuiltinEmbedsSkills(t *testing.T) {
	list := Builtin()
	if len(list) == 0 {
		t.Fatal("Builtin() 为空：//go:embed 没匹配到 builtin/*/SKILL.md")
	}
	var found *Skill
	for i := range list {
		if list[i].Name == "memory" {
			found = &list[i]
		}
	}
	if found == nil {
		t.Fatalf("内置技能里没有 memory：%v", names(list))
	}
	if !found.Embedded {
		t.Error("Embedded 未置位")
	}
	if want := BuiltinPrefix + "memory"; found.Path != want {
		t.Errorf("Path = %q，期望 %q", found.Path, want)
	}
	if found.Dir != "" {
		t.Errorf("内嵌技能不该有目录，Dir = %q", found.Dir)
	}
	if found.Description == "" {
		t.Error("Description 为空：parseSkill 会把没有 description 的技能丢掉")
	}
	if !strings.Contains(found.Body, "remember") {
		t.Error("正文没有提到 remember，看起来解析到的不是记忆技能")
	}
}

func TestDiscoverIncludesBuiltin(t *testing.T) {
	root := t.TempDir()
	res := Discover(Options{Root: root, Home: t.TempDir()})
	if _, ok := Find(res.Skills, "memory"); !ok {
		t.Fatalf("Discover 没带上内嵌技能：%v", names(res.Skills))
	}
}

// 磁盘同名技能压过内置版本：用户改行为不需要重新编译。
func TestDiskSkillOverridesBuiltin(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, AgentsDir, SubDir, "memory")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	body := "---\nname: memory\ndescription: 我自己的记忆技能\n---\n\n自定正文\n"
	if err := os.WriteFile(filepath.Join(dir, SkillFile), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}

	res := Discover(Options{Root: root, Home: t.TempDir()})
	s, ok := Find(res.Skills, "memory")
	if !ok {
		t.Fatal("找不到 memory")
	}
	if s.Embedded {
		t.Error("磁盘技能应当覆盖内置版本，但拿到的是内置的")
	}
	if s.Description != "我自己的记忆技能" {
		t.Errorf("description = %q，期望磁盘版本", s.Description)
	}
	// 覆盖是预期用法，不该产生「重复定义」噪声。
	for _, w := range res.Warnings {
		if strings.Contains(w, "memory") {
			t.Errorf("覆盖内置技能不该有 warning：%s", w)
		}
	}
}

func TestDiscoverNoBuiltin(t *testing.T) {
	root := t.TempDir()
	// 放一个 .git 把祖先扫描截停在这里：否则 root 在 %TEMP% 下时会一路走到
	// 用户家目录，把本机 ~/.agents/skills 的真实技能算进来（测试就依赖环境了）。
	if err := os.MkdirAll(filepath.Join(root, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	res := Discover(Options{Root: root, Home: t.TempDir(), NoBuiltin: true})
	if len(res.Skills) != 0 {
		t.Fatalf("NoBuiltin 时仍有技能：%v", names(res.Skills))
	}
	for _, s := range Builtin() {
		if _, ok := Find(res.Skills, s.Name); ok {
			t.Fatalf("NoBuiltin 时不应加载内嵌技能 %s", s.Name)
		}
	}
}

// 内置技能的 location 不是能打开的路径，prompt 里必须说清楚这一点，
// 否则模型会去 read builtin:memory。
func TestPromptBlockMentionsBuiltinLocation(t *testing.T) {
	block := PromptBlock(Builtin(), 0)
	if !strings.Contains(block, "<location>"+BuiltinPrefix+"memory</location>") {
		t.Errorf("prompt 里没有内嵌技能位置：\n%s", block)
	}
	if !strings.Contains(block, "compiled into this binary") {
		t.Error("prompt 没有说明内嵌技能的 location 不能用 read 打开")
	}
}

func names(list []Skill) []string {
	out := make([]string, 0, len(list))
	for _, s := range list {
		out = append(out, s.Name)
	}
	return out
}
