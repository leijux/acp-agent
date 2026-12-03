package agent

import "strings"

// Title 返回会话标题：首条用户消息的首行，最多 limit 个字符（0 = 不截断）。
//
// 会话列表（CLI 的 -r、ACP 会话库的 title 列）靠它认出「哪个才是要的那个」，
// 所以取的是首条**用户**消息，而不是 system / 注入的上下文。
func (s *Session) Title(limit int) string {
	for _, m := range s.Messages() {
		if _, ok := m.(*UserMessage); ok {
			return firstLineRunes(TextOf(m), limit)
		}
	}
	return ""
}

// firstLineRunes 取首个非空行，按字符（不是字节）截断。
func firstLineRunes(s string, limit int) string {
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if limit > 0 {
			r := []rune(line)
			if len(r) > limit {
				return string(r[:limit]) + "…"
			}
		}
		return line
	}
	return ""
}
