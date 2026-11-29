package sessions

import (
	"regexp"
	"strings"
)

// PromptTheme is the part of a first prompt worth a title (S6). Dispatched
// prompts open with the same role line or reading instruction ("你是…，",
// "先读 `x.md`，里面的规则全部适用。", "You are …", a <task> tag), so the
// first 14 characters of hundreds of sessions were identical. Those leading
// clauses and markup are dropped; the rest is kept as written. Nothing is
// guessed: a prompt that is all boilerplate keeps its own text.
func PromptTheme(prompt string) string {
	text := strings.TrimSpace(prompt)
	for range 8 {
		text = strings.TrimSpace(leadingTags.ReplaceAllString(text, ""))
		text = strings.TrimSpace(strings.TrimLeft(text, "*#>-` "))
		text = strings.TrimSpace(taskLabel.ReplaceAllString(text, ""))
		if !boilerplate.MatchString(text) {
			break
		}
		end := strings.IndexAny(text, "。；;！!？?，,：:\n")
		if dot := strings.Index(text, ". "); dot >= 0 && (end < 0 || dot < end) {
			end = dot // an English sentence; "x.md" alone is not one
		}
		if end < 0 {
			return strings.TrimSpace(prompt) // nothing after the boilerplate
		}
		text = text[end:]
		_, size := firstRune(text)
		text = strings.TrimSpace(text[size:])
	}
	text = strings.TrimSpace(trailingTag.ReplaceAllString(text, ""))
	text = strings.TrimSpace(strings.NewReplacer("**", "", "`", "").Replace(text))
	if text == "" {
		return strings.TrimSpace(prompt)
	}
	return text
}

var (
	leadingTags = regexp.MustCompile(`^(<[^<>\s][^<>]{0,40}>\s*)+`)
	trailingTag = regexp.MustCompile(`</[^<>\s]{1,40}>\s*$`)
	taskLabel   = regexp.MustCompile(`^(?i)(任务|目标|需求|task)\s*[:：]\s*`)
	// A role line, a reading instruction, or the dispatch template's
	// "the rules there all apply" clause.
	boilerplate = regexp.MustCompile(`^(?i)(你是|你在为|你现在是|你作为|您是|you are|you're|act as|as an? |` +
		`请?先(完整)?(阅读|读取|读)|完整(阅读|读取|读)|first,? read |` +
		`(里面的|其中的|文件里的)?(规则|要求)(全部|都)适用)`)
)

func firstRune(s string) (rune, int) {
	for _, r := range s {
		return r, len(string(r))
	}
	return 0, 0
}
