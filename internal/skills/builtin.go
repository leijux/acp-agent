package skills

// 内嵌技能：正文随二进制一起编译进来，用户机器上不需要落下任何文件。
//
// 为什么值得内嵌：agent 的一些能力是「模型必须知道怎么用」的（例如记忆工具的
// 写入门槛、什么时候该 recall），这类说明写进 system prompt 会一直占 token，
// 做成技能就只在命中描述时才加载。而它又不是用户资产 —— 不该依赖用户在
// `.agents/skills` 里摆一份，也不该因为换项目就消失。
//
// 优先级排在最后：磁盘上的同名技能一律压过内置版本，用户想改行为就自己写一份
// 同名技能，不需要改二进制，也不需要关开关。
//
// 布局与磁盘技能一致（`<name>/SKILL.md`），这样 parseSkill 只认文本、不关心来源：

import (
	"embed"
	"io/fs"
	"path"
	"sort"
)

//go:embed builtin/*/SKILL.md
var builtinFS embed.FS

// BuiltinPrefix 是内嵌技能写进 prompt 的位置前缀（`builtin:<name>`）。
// 它不是一个能打开的路径：正文已经在内存里，只能用 skill 工具加载。
const BuiltinPrefix = "builtin:"

// Builtin 返回内嵌技能（按名字排序）。
//
// 每次都重新解析：技能数量是个位数，解析成本可以忽略，而返回新切片能保证
// 调用方（例如 /reload 之后替换技能集）随便改都不影响下一轮。
func Builtin() []Skill {
	paths, err := fs.Glob(builtinFS, "builtin/*/SKILL.md")
	if err != nil || len(paths) == 0 {
		return nil
	}
	out := make([]Skill, 0, len(paths))
	for _, p := range paths {
		data, err := builtinFS.ReadFile(p)
		if err != nil {
			continue
		}
		// 目录名就是兜底名字（与磁盘布局同样的规则）。
		dir := path.Base(path.Dir(p))
		s, _, ok := parseSkill(BuiltinPrefix+dir, dir, string(data))
		if !ok {
			continue
		}
		s.Embedded = true
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}
