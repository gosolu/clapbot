package wechat

import (
	"strings"
	"unicode"
)

// FilterMarkdown strips Markdown constructs that WeChat does not render well,
// matching Tencent/openclaw-weixin's markdown-filter.ts semantics:
//   - Preserves fenced code blocks (```), inline code (`), tables, horizontal rules,
//     bold (**), and italic/bold-italic wrapping non-CJK text.
//   - Strips italic/bold-italic markers (*...*, _..._, ***...***, ___...___) when they wrap CJK text.
//   - Strips H5/H6 heading prefixes ("##### ", "###### ").
//   - Removes Markdown image syntax (![alt](url)).
func FilterMarkdown(input string) string {
	if input == "" {
		return ""
	}
	lines := strings.Split(input, "\n")
	var out []string
	inFence := false

	for _, line := range lines {
		trimmedLeft := strings.TrimLeft(line, " \t")
		if strings.HasPrefix(trimmedLeft, "```") {
			inFence = !inFence
			out = append(out, line)
			continue
		}
		if inFence {
			out = append(out, line)
			continue
		}

		// Strip H5/H6 heading prefixes while keeping H1-H4.
		if strings.HasPrefix(line, "###### ") {
			line = line[7:]
		} else if strings.HasPrefix(line, "##### ") {
			line = line[6:]
		}

		// Preserve horizontal rules (---, ***, ___).
		if isHorizontalRule(line) {
			out = append(out, line)
			continue
		}

		out = append(out, filterInlineMarkdown(line))
	}
	return strings.Join(out, "\n")
}

func isHorizontalRule(line string) bool {
	trimmed := strings.TrimSpace(line)
	if len(trimmed) < 3 {
		return false
	}
	ch := trimmed[0]
	if ch != '-' && ch != '*' && ch != '_' {
		return false
	}
	count := 0
	for i := 0; i < len(trimmed); i++ {
		if trimmed[i] == ch {
			count++
		} else if trimmed[i] != ' ' {
			return false
		}
	}
	return count >= 3
}

func filterInlineMarkdown(line string) string {
	var b strings.Builder
	b.Grow(len(line))

	for i := 0; i < len(line); {
		// Preserve inline code spans verbatim.
		if line[i] == '`' {
			ticks := 0
			for i+ticks < len(line) && line[i+ticks] == '`' {
				ticks++
			}
			delim := line[i : i+ticks]
			if end := strings.Index(line[i+ticks:], delim); end >= 0 {
				b.WriteString(line[i : i+ticks+end+ticks])
				i += ticks + end + ticks
				continue
			}
			b.WriteString(delim)
			i += ticks
			continue
		}

		// Remove Markdown images: ![alt](url)
		if line[i] == '!' && i+1 < len(line) && line[i+1] == '[' {
			if closeBracket := strings.IndexByte(line[i+2:], ']'); closeBracket >= 0 {
				afterBracket := i + 2 + closeBracket + 1
				if afterBracket < len(line) && line[afterBracket] == '(' {
					if closeParen := strings.IndexByte(line[afterBracket+1:], ')'); closeParen >= 0 {
						i = afterBracket + 1 + closeParen + 1
						continue
					}
				}
			}
		}

		// Handle ***, **, *, ___, __, _
		if line[i] == '*' || line[i] == '_' {
			ch := line[i]
			// Triple marker: bold-italic -> bold (**) for CJK, unchanged for non-CJK.
			if i+2 < len(line) && line[i+1] == ch && line[i+2] == ch {
				delim := line[i : i+3]
				if end := strings.Index(line[i+3:], delim); end > 0 {
					content := line[i+3 : i+3+end]
					if containsCJK(content) {
						b.WriteString("**")
						b.WriteString(content)
						b.WriteString("**")
					} else {
						b.WriteString(delim)
						b.WriteString(content)
						b.WriteString(delim)
					}
					i += 3 + end + 3
					continue
				}
			}
			// Double marker: bold (** or __) — preserve verbatim.
			if i+1 < len(line) && line[i+1] == ch {
				b.WriteByte(ch)
				b.WriteByte(ch)
				i += 2
				continue
			}
			// Single marker: italic (* or _) — strip if content contains CJK.
			if end := findSingleMarkerClose(line, i+1, ch); end > i+1 {
				content := line[i+1 : end]
				if containsCJK(content) {
					b.WriteString(content)
				} else {
					b.WriteByte(ch)
					b.WriteString(content)
					b.WriteByte(ch)
				}
				i = end + 1
				continue
			}
		}

		b.WriteByte(line[i])
		i++
	}
	return b.String()
}

func findSingleMarkerClose(s string, start int, ch byte) int {
	for j := start; j < len(s); j++ {
		if s[j] == ch {
			if j+1 < len(s) && s[j+1] == ch {
				j++ // skip double marker inside
				continue
			}
			return j
		}
	}
	return -1
}

func containsCJK(s string) bool {
	for _, r := range s {
		if (r >= 0x2E80 && r <= 0x9FFF) ||
			(r >= 0xAC00 && r <= 0xD7AF) ||
			(r >= 0xF900 && r <= 0xFAFF) ||
			unicode.Is(unicode.Han, r) {
			return true
		}
	}
	return false
}
