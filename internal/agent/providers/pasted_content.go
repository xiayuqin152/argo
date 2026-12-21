package providers

import (
	"regexp"
	"strings"
	"unicode"
)

const pastedContentOpenPrefix = "<pasted_content"

// markdownFence carries a fenced code block across adjacent text chunks.
type markdownFence struct {
	marker byte
	length int
}

func (f *markdownFence) scan(text string) {
	if f.marker == 0 && !strings.Contains(text, "```") && !strings.Contains(text, "~~~") {
		return
	}
	for i := 0; i < len(text); {
		if f.marker != 0 {
			if end, ok := isFenceClose(text, i, f.marker, f.length); ok {
				*f = markdownFence{}
				i = end
				continue
			}
		} else if marker, length, end, ok := parseFenceOpen(text, i); ok {
			*f = markdownFence{marker, length}
			i = end
			continue
		}
		nl := strings.IndexByte(text[i:], '\n')
		if nl < 0 {
			break
		}
		i += nl + 1
	}
}

func markdownIndentedCode(text string) bool {
	// Inspect the indentation of the first nonblank line before trimming it.
	leading := text[:len(text)-len(strings.TrimLeft(text, " \t\r\n"))]
	indent := leading[strings.LastIndexByte(leading, '\n')+1:]
	return strings.HasPrefix(indent, "    ") || strings.ContainsRune(indent, '\t')
}

// UnwrapPastedContent strips Claude Code's paired <pasted_content ...>...</pasted_content ...>
// JSONL wrapper tags outside Markdown fenced code blocks and inline backtick
// spans. It returns text unchanged with zero allocations when "<pasted_content"
// is absent, matches closing tags by exact opening attribute string, and
// preserves control characters so downstream source-span validation stays sound.
func UnwrapPastedContent(text string) string {
	if !strings.Contains(text, pastedContentOpenPrefix) {
		return text
	}
	var out strings.Builder
	unwrapped := false
	inFence := false
	var fenceCh byte
	fenceLen := 0
	atLineStart := true
	unmatchedTicks := map[int]bool{}

	for i := 0; i < len(text); {
		if inFence {
			if atLineStart {
				if end, ok := isFenceClose(text, i, fenceCh, fenceLen); ok {
					out.WriteString(text[i:end])
					i = end
					inFence = false
					atLineStart = true
					continue
				}
			}
			nl := strings.IndexByte(text[i:], '\n')
			if nl < 0 {
				out.WriteString(text[i:])
				break
			}
			end := i + nl + 1
			out.WriteString(text[i:end])
			i = end
			atLineStart = true
			continue
		}

		if atLineStart {
			if ch, length, end, ok := parseFenceOpen(text, i); ok {
				out.WriteString(text[i:end])
				i = end
				inFence = true
				fenceCh = ch
				fenceLen = length
				atLineStart = true
				continue
			}
		}

		if text[i] == '`' {
			end, _ := matchInlineCodeSpan(text, i, unmatchedTicks)
			out.WriteString(text[i:end])
			i = end
			atLineStart = false
			continue
		}

		if text[i] == '<' && strings.HasPrefix(text[i:], pastedContentOpenPrefix) {
			if attrs, tagEnd, ok := parsePastedOpenTag(text, i); ok {
				closeTag := "</pasted_content" + attrs + ">"
				if closePos, found := findPastedCloseTag(text, tagEnd, closeTag); found {
					inner := text[tagEnd:closePos]
					if strings.IndexByte(inner, '\n') >= 0 {
						clear(unmatchedTicks)
					}
					inner = stripOneEdgeNewline(inner)
					out.WriteString(inner)
					i = closePos + len(closeTag)
					unwrapped = true
					atLineStart = false
					continue
				}
			}
		}

		if ch := text[i]; ch == '\n' {
			out.WriteByte(ch)
			i++
			atLineStart = true
			clear(unmatchedTicks)
			continue
		}

		ch := text[i]
		out.WriteByte(ch)
		i++
		atLineStart = false
	}

	if !unwrapped {
		return text
	}
	res := trimEdgeBlankLines(out.String())
	if strings.TrimSpace(res) == "" {
		return ""
	}
	return res
}

func isASCIIPastedSpace(b byte) bool {
	return b == ' ' || b == '\t'
}

func parsePastedOpenTag(text string, pos int) (attrs string, tagEnd int, ok bool) {
	after := pos + len(pastedContentOpenPrefix)
	if after >= len(text) {
		return "", 0, false
	}
	if text[after] == '>' {
		return "", after + 1, true
	}
	if !isASCIIPastedSpace(text[after]) {
		return "", 0, false
	}
	for k := after; k < len(text); k++ {
		if text[k] == '<' || text[k] == '\n' || text[k] == '\r' {
			return "", 0, false
		}
		if text[k] == '>' {
			return text[after:k], k + 1, true
		}
	}
	return "", 0, false
}

func findPastedCloseTag(text string, start int, closeTag string) (int, bool) {
	if !strings.Contains(text[start:], closeTag) {
		return -1, false
	}
	inFence := false
	var fenceCh byte
	fenceLen := 0
	atLineStart := true
	unmatchedTicks := map[int]bool{}
	unclosedFenceClose := -1

	for i := start; i < len(text); {
		if inFence {
			if atLineStart {
				if end, ok := isFenceClose(text, i, fenceCh, fenceLen); ok {
					i = end
					inFence = false
					atLineStart = true
					unclosedFenceClose = -1
					clear(unmatchedTicks)
					continue
				}
			}
			nl := strings.IndexByte(text[i:], '\n')
			var lineEnd int
			if nl < 0 {
				lineEnd = len(text)
			} else {
				lineEnd = i + nl + 1
			}
			if idx := strings.LastIndex(text[i:lineEnd], closeTag); idx >= 0 {
				unclosedFenceClose = i + idx
			}
			if nl < 0 {
				break
			}
			i = lineEnd
			atLineStart = true
			continue
		}

		if atLineStart {
			if ch, length, end, ok := parseFenceOpen(text, i); ok {
				i = end
				inFence = true
				fenceCh = ch
				fenceLen = length
				atLineStart = true
				unclosedFenceClose = -1
				clear(unmatchedTicks)
				continue
			}
		}

		if text[i] == '`' {
			end, _ := matchInlineCodeSpan(text, i, unmatchedTicks)
			i = end
			atLineStart = false
			continue
		}

		if text[i] == '<' && strings.HasPrefix(text[i:], closeTag) {
			return i, true
		}

		ch := text[i]
		i++
		if ch == '\n' {
			atLineStart = true
			clear(unmatchedTicks)
		} else {
			atLineStart = false
		}
	}
	if inFence && unclosedFenceClose >= 0 {
		return unclosedFenceClose, true
	}
	return -1, false
}

func parseFenceOpen(text string, lineStart int) (ch byte, length int, lineEnd int, ok bool) {
	p := lineStart
	for spaces := 0; spaces < 3 && p < len(text) && text[p] == ' '; spaces++ {
		p++
	}
	if p >= len(text) || (text[p] != '`' && text[p] != '~') {
		return 0, 0, 0, false
	}
	ch = text[p]
	q := p
	for q < len(text) && text[q] == ch {
		q++
	}
	length = q - p
	if length < 3 {
		return 0, 0, 0, false
	}
	nl := strings.IndexByte(text[q:], '\n')
	if nl < 0 {
		lineEnd = len(text)
	} else {
		lineEnd = q + nl + 1
	}
	if ch == '`' {
		infoEnd := lineEnd
		if nl >= 0 {
			infoEnd = q + nl
		}
		if strings.IndexByte(text[q:infoEnd], '`') >= 0 {
			return 0, 0, 0, false
		}
	}
	return ch, length, lineEnd, true
}

func isFenceClose(text string, lineStart int, ch byte, minLen int) (lineEnd int, ok bool) {
	p := lineStart
	for spaces := 0; spaces < 3 && p < len(text) && text[p] == ' '; spaces++ {
		p++
	}
	q := p
	for q < len(text) && text[q] == ch {
		q++
	}
	if q-p < minLen {
		return 0, false
	}
	nl := strings.IndexByte(text[q:], '\n')
	var end int
	if nl < 0 {
		end = len(text)
		lineEnd = len(text)
	} else {
		end = q + nl
		lineEnd = end + 1
	}
	for k := q; k < end; k++ {
		if text[k] != ' ' && text[k] != '\t' && text[k] != '\r' {
			return 0, false
		}
	}
	return lineEnd, true
}

func matchInlineCodeSpan(text string, pos int, unmatched map[int]bool) (int, bool) {
	q := pos
	for q < len(text) && text[q] == '`' {
		q++
	}
	n := q - pos
	if unmatched[n] {
		return q, false
	}
	lineEnd := len(text)
	if nl := strings.IndexByte(text[q:], '\n'); nl >= 0 {
		lineEnd = q + nl
	}
	for j := q; j < lineEnd; {
		if text[j] != '`' {
			j++
			continue
		}
		k := j
		for k < lineEnd && text[k] == '`' {
			k++
		}
		if k-j == n {
			return k, true
		}
		j = k
	}
	unmatched[n] = true
	return q, false
}

func stripOneEdgeNewline(s string) string {
	if strings.HasPrefix(s, "\r\n") {
		s = s[2:]
	} else if strings.HasPrefix(s, "\n") {
		s = s[1:]
	}
	if strings.HasSuffix(s, "\r\n") {
		s = s[:len(s)-2]
	} else if strings.HasSuffix(s, "\n") {
		s = s[:len(s)-1]
	}
	return s
}

func trimEdgeBlankLines(s string) string {
	for len(s) > 0 {
		nl := strings.IndexByte(s, '\n')
		if nl < 0 {
			break
		}
		line := s[:nl]
		if len(line) > 0 && line[len(line)-1] == '\r' {
			line = line[:len(line)-1]
		}
		if strings.Trim(line, " \t") != "" {
			break
		}
		s = s[nl+1:]
	}
	for len(s) > 0 {
		nl := strings.LastIndexByte(s, '\n')
		if nl < 0 {
			break
		}
		tail := s[nl+1:]
		if strings.Trim(tail, " \t\r") != "" {
			break
		}
		end := nl
		if end > 0 && s[end-1] == '\r' {
			end--
		}
		s = s[:end]
	}
	return s
}

var (
	composerImageChipRe = regexp.MustCompile(`\[Image #\d+\]`)
	leadingImageChipRe  = regexp.MustCompile(`^\[Image #\d+\]`)
)

// CountComposerImageChips counts [Image #N] tokens rendered inside Claude
// Code's or Codex's input box. Returns 0 when the box is not visible or a
// dialog covers the screen.
func CountComposerImageChips(engine string, lines []string) int {
	var raw string
	switch engine {
	case "claude":
		if DialogShown("claude", lines) || claudePermissionShown(lines) {
			return 0
		}
		if prompt, end, ok := claudeInputBoxBounds(lines); ok {
			raw = joinBoxRows("❯", lines[prompt:end])
		} else if box, ok := claudeInputBox(lines); ok {
			raw = box
		} else if prompt := lastPromptRow("❯", lines); prompt >= 0 {
			raw = joinPromptTail("❯", lines, prompt)
		}
	case "codex":
		if DialogShown("codex", lines) {
			return 0
		}
		if prompt, end, ok := codexInputBoxBounds(lines); ok {
			raw = joinBoxRows("›", lines[prompt:end])
		} else if prompt := lastPromptRow("›", lines); prompt >= 0 {
			raw = joinPromptTail("›", lines, prompt)
		}
	default:
		return 0
	}
	if !strings.Contains(raw, "[Image #") {
		return 0
	}
	return len(composerImageChipRe.FindAllStringIndex(raw, -1))
}

func joinBoxRows(marker string, rows []string) string {
	if len(rows) == 0 {
		return ""
	}
	first := strings.TrimPrefix(strings.TrimLeft(rows[0], " │┃"), marker)
	if len(rows) == 1 {
		return first
	}
	out := make([]string, len(rows))
	out[0] = first
	copy(out[1:], rows[1:])
	return strings.Join(out, "\n")
}

func joinPromptTail(marker string, lines []string, prompt int) string {
	end := prompt + 1
	for end < len(lines) && end-prompt <= 10 {
		row := strings.TrimSpace(lines[end])
		if row == "" || isBoxBorder(row) || isTopBoxBorder(row) || isCodexFooterRow(row) || isComposerStatusRow(row) || !isIndentedBoxRow(lines[end]) {
			break
		}
		end++
	}
	return joinBoxRows(marker, lines[prompt:end])
}

func peelLeadingImageChips(raw string, max int) (rest string, count int) {
	s := raw
	for count < max {
		trimmed := strings.TrimLeftFunc(s, unicode.IsSpace)
		loc := leadingImageChipRe.FindStringIndex(trimmed)
		if loc == nil {
			break
		}
		s = trimmed[loc[1]:]
		count++
	}
	return s, count
}
