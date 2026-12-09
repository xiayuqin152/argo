package providers

import (
	"encoding/base64"
	"regexp"
	"strings"
	"unicode"

	"loom/internal/agent/handoff"
	"loom/internal/agent/model"
)

const encryptedAssignmentNote = "原生分派正文已加密"

// Native Codex collaboration arguments can contain a Fernet envelope. Recognize
// the documented binary layout (version, timestamp, IV, AES blocks and HMAC)
// without decrypting it. Opaque ciphertext is never presentation text.
func assignmentText(raw string) (string, string) {
	value := strings.TrimSpace(raw)
	decoded, err := base64.URLEncoding.DecodeString(value)
	if err != nil {
		decoded, err = base64.RawURLEncoding.DecodeString(value)
	}
	if err == nil && len(decoded) >= 73 && decoded[0] == 0x80 && (len(decoded)-57)%16 == 0 {
		return "", encryptedAssignmentNote
	}
	return raw, ""
}

func publicAssignment(raw string) string {
	message, note := assignmentText(raw)
	if note != "" {
		return note
	}
	return message
}

// LatestPromptTitle names a run by its newest instruction (FT67-03) with the
// first prompt's rule. A reused session's instructions repeat the same
// opening sentences every round, so sentences already sent in an earlier
// instruction of this session are dropped first. "" when nothing new is left
// (a repeated nudge such as 「继续完成任务书…」): the caller then looks at
// the instruction before it.
func LatestPromptTitle(text string, earlier []string) string {
	seen := map[string]bool{}
	for _, e := range earlier {
		for _, line := range strings.Split(e, "\n") {
			for _, part := range strings.SplitAfter(line, "。") {
				seen[strings.TrimSpace(part)] = true
			}
		}
	}
	var fresh []string
	for _, line := range strings.Split(text, "\n") {
		var kept strings.Builder
		for _, part := range strings.SplitAfter(line, "。") {
			if p := strings.TrimSpace(part); p != "" && !seen[p] {
				kept.WriteString(part)
			}
		}
		fresh = append(fresh, kept.String())
	}
	return promptTitle(strings.Join(fresh, "\n"))
}

// promptTitle returns a user's own prompt for a main chat's title, or "" for
// context a CLI injects as a user message (instructions, environment, echoes).
func promptTitle(text string) string {
	text = strings.TrimSpace(text)
	if text == "" || isHarnessInjectedUserText(text) || strings.HasPrefix(text, "# AGENTS.md") || strings.HasPrefix(text, "Caveat:") {
		return ""
	}
	text = strings.TrimSpace(UnwrapPastedContent(text))
	if strings.HasPrefix(text, handoff.Header) {
		if i := strings.LastIndex(text, "\n---\n用户的新指令："); i >= 0 {
			text = text[i+len("\n---\n用户的新指令："):]
		} else if header, _, _ := strings.Cut(text, "\n## 任务\n"); strings.Contains(header, "\n来源标题：") {
			_, title, _ := strings.Cut(header, "\n来源标题：")
			title, _, _ = strings.Cut(title, "\n")
			if title = model.TitleLine(title); title != "" {
				return model.Clip("分叉："+title, 200)
			}
			return ""
		} else if _, task, ok := strings.Cut(text, "\n## 任务\n"); ok {
			task, _, _ = strings.Cut(task, "\n\n## ")
			task, _, _ = strings.Cut(task, "\n---\n")
			if title := model.TitleLine(promptTask(task)); title != "" && title != "（未记录）" {
				return model.Clip("分叉："+title, 200)
			}
			return ""
		} else {
			return ""
		}
	}
	text = strings.TrimSpace(text)
	text = strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(text, handoff.DiscussPrefix), handoff.ReadonlyPrefix))
	if text == "" || strings.HasPrefix(text, "<") || strings.HasPrefix(text, "# AGENTS.md") || strings.HasPrefix(text, "Caveat:") {
		return ""
	}
	return model.Clip(model.TitleLine(promptTask(text)), 200)
}

// A reference line points at rules kept elsewhere: backquoted paths, bracketed
// remarks and fixed words carry no task of their own (FT67-01). The rule
// phrases (规则全部适用) are removed anywhere; a short verb (先读/参照/按…)
// only when it governs a path, so 按钮 or 参考线 stay task text (BG100-01).
var (
	referenceSpans   = regexp.MustCompile("`[^`]*`|（[^（）]*）|\\([^()]*\\)")
	referencePhrases = strings.NewReplacer("规则全部适用", "", "全部适用", "")
	referenceVerbs   = regexp.MustCompile(`(先阅读|先读|参照|参考|按)([\s\p{P}]*\x00)`)
	headingMark      = regexp.MustCompile(`^#{1,6}\s+`)
)

// referenceLine reports a line that only references something: once its
// paths, remarks and fixed words are removed, fewer than 6 letters or digits
// remain. This judges the line's format; it never guesses the task's kind,
// and a short line with nothing referenced (修复登录) stays a task.
func referenceLine(line string) bool {
	rest := referenceSpans.ReplaceAllString(line, "\x00")
	words := referenceVerbs.ReplaceAllString(referencePhrases.Replace(rest), "$2")
	if !strings.Contains(line, "`") && words == rest {
		return false
	}
	n := 0
	for _, r := range words {
		if unicode.IsLetter(r) || unicode.IsNumber(r) {
			n++
		}
	}
	return n < 6
}

// promptTask starts a prompt at its first non-empty line that is not a
// reference line; a prompt made only of reference lines keeps its first line.
// A Markdown heading mark on the chosen line is dropped, and the rest of the
// prompt is kept as it was.
func promptTask(text string) string {
	lines := strings.Split(strings.TrimSpace(text), "\n")
	start := 0
	for i, line := range lines {
		if strings.TrimSpace(line) != "" && !referenceLine(line) {
			start = i
			break
		}
	}
	lines[start] = headingMark.ReplaceAllString(strings.TrimSpace(lines[start]), "")
	return strings.Join(lines[start:], "\n")
}
