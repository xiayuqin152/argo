package server

// A done turn that ends by asking the user something in plain text (FT79-01):
// 「要我 push 吗？」 with no native dialog. The state machine is unchanged; the
// run view carries the question (endsAsking) only while the run is done and
// unseen, so the page and the Mac shell can treat it like a question. One
// rule only, no keyword guessing: the last non-empty paragraph of the turn's
// last reply, without code blocks and Markdown marks, ends with ？ or ?.

import (
	"regexp"
	"strings"

	"loom/internal/agent/model"
	"loom/internal/notify"
)

// askingMax is how much of the question the views quote.
const askingMax = 140

var (
	mdLink     = regexp.MustCompile(`!?\[([^\]]*)\]\([^)]*\)`)
	mdLead     = regexp.MustCompile(`^\s*(?:#{1,6}\s+|>\s?|[-*+]\s+|\d+[.)]\s+)+`)
	mdEmphasis = strings.NewReplacer("**", "", "__", "", "~~", "", "`", "")
)

// lastAssistantText is the turn's last reply; "" when the user spoke after
// it or it has none.
func lastAssistantText(lead model.Agent) string {
	// Stop acknowledges a control action. The last real prompt and its
	// answer are still in history, even if that answer arrived late.
	if lead.AutoContinueHeld {
		return ""
	}
	prompt := lead.LatestPrompt()
	for i := len(lead.Entries) - 1; i >= 0; i-- {
		e := &lead.Entries[i]
		if !e.BelongsTo(prompt) {
			continue
		}
		switch e.Role {
		case "user":
			return ""
		case "assistant":
			if !e.Commentary && strings.TrimSpace(e.Text) != "" {
				return e.Text
			}
		}
	}
	return ""
}

// endsAsking is the question that ends the lead's last reply, masked and cut
// to askingMax characters; "" when the turn does not end with one or the
// user spoke after it.
func endsAsking(lead model.Agent) string {
	paras := plainParagraphs(lastAssistantText(lead))
	if len(paras) == 0 {
		return ""
	}
	p := strings.Join(paras[len(paras)-1], " ")
	if !strings.HasSuffix(p, "？") && !strings.HasSuffix(p, "?") {
		return ""
	}
	return notify.Summary(p, askingMax)
}

// doneReply is what the turn's last reply says, for 「完成了」 (FT74-02): its
// text without code blocks and Markdown marks, masked, cut to askingMax.
func doneReply(lead model.Agent) string {
	var lines []string
	for _, p := range plainParagraphs(lastAssistantText(lead)) {
		lines = append(lines, p...)
	}
	return notify.Summary(strings.Join(lines, " "), askingMax)
}

// plainParagraphs is the text's paragraphs outside fenced code blocks, each
// a list of lines with Markdown marks taken off.
func plainParagraphs(text string) [][]string {
	var paras [][]string
	var cur []string
	fenced := false
	flush := func() {
		if len(cur) > 0 {
			paras = append(paras, cur)
			cur = nil
		}
	}
	for _, line := range strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~") {
			fenced = !fenced
			flush()
			continue
		}
		if fenced {
			continue
		}
		plain := strings.TrimSpace(mdEmphasis.Replace(mdLink.ReplaceAllString(mdLead.ReplaceAllString(line, ""), "$1")))
		if plain == "" {
			flush()
			continue
		}
		cur = append(cur, plain)
	}
	flush()
	return paras
}
