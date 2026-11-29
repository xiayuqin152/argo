package debate

import (
	"regexp"
	"strings"
)

// Verbs of a structured mark. The reviewer raises (block, suggest, risk),
// retracts (withdraw), insists, or confirms a fix; the author accepts or
// rebuts. A mark that does not belong to the speaking role is ignored.
const (
	VerbBlock    = "block"
	VerbSuggest  = "suggest"
	VerbRisk     = "risk"
	VerbWithdraw = "withdraw"
	VerbInsist   = "insist"
	VerbConfirm  = "confirm"
	VerbAccept   = "accept"
	VerbRebut    = "rebut"
)

const (
	RoleAuthor   = "author"
	RoleReviewer = "reviewer"
)

var verbWords = map[string]string{
	"阻塞": VerbBlock, "建议": VerbSuggest, "风险": VerbRisk, "风险提示": VerbRisk,
	"撤回": VerbWithdraw, "坚持": VerbInsist, "确认": VerbConfirm, "已修复": VerbConfirm,
	"接受": VerbAccept, "反驳": VerbRebut,
}

// A mark starts its own line: `[F3][阻塞] text`, in any bracket style, behind
// an optional list bullet, number, quote or bold marker. A mark in the middle
// of a sentence is prose quoting one, not a mark.
var markLine = regexp.MustCompile(`(?i)^[ \t>]*(?:(?:[-*+•]|\d+[.)、])[ \t]+)?[*_` + "`" + `]{0,3}[\[【(（][ \t]*F(\d{1,4})[ \t]*[\]】)）][ \t]*[\[【(（][ \t]*(阻塞|建议|风险提示|风险|撤回|坚持|确认|已修复|接受|反驳)[ \t]*[\]】)）][*_` + "`" + `]{0,3}[ \t]*[:：]?[ \t]*(.*)$`)

// The conclusion is a line of its own.
var conclusionLine = regexp.MustCompile(`^[ \t>*_` + "`" + `-]*[\[【(（]?审阅结论[\]】)）]?[ \t]*[:：]?[ \t]*\**[ \t]*无阻塞问题`)

// Mark is one parsed line. Text runs to the next mark or the conclusion and is
// bounded; it is a display excerpt, never an instruction.
type Mark struct {
	ID   string `json:"id"` // F3
	Verb string `json:"verb"`
	Text string `json:"text"`
}

// Parsed is what a turn's last answer says in marks. Unmarked means the answer
// has content but neither a mark nor the conclusion: nothing is inferred from
// its prose.
type Parsed struct {
	Marks      []Mark
	Conclusion bool
	Unmarked   bool
	// Ignored are marks the speaking role may not make.
	Ignored []Mark
	Excerpt string
}

const (
	maxMarkText = 600
	maxExcerpt  = 240
)

// Parse reads the marks of role's answer. It is deliberately lenient about
// layout and strict about meaning: a line that is not a mark is text of the
// mark above it, or ignored.
func Parse(role, answer string) Parsed {
	var p Parsed
	text := strings.ReplaceAll(strings.ReplaceAll(answer, "\r\n", "\n"), "\r", "\n")
	p.Excerpt = clip(oneLine(text), maxExcerpt)
	var cur *Mark
	flush := func() {
		if cur == nil {
			return
		}
		cur.Text = clip(strings.TrimSpace(cur.Text), maxMarkText)
		if allowed(role, cur.Verb) {
			p.Marks = append(p.Marks, *cur)
		} else {
			p.Ignored = append(p.Ignored, *cur)
		}
		cur = nil
	}
	inFence := false
	for _, line := range strings.Split(text, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "```") {
			inFence = !inFence
		}
		if inFence {
			if cur != nil {
				cur.Text += "\n" + line
			}
			continue
		}
		if m := markLine.FindStringSubmatch(line); m != nil {
			flush()
			cur = &Mark{ID: "F" + strings.TrimLeft(m[1], "0"), Verb: verbWords[m[2]], Text: m[3]}
			if cur.ID == "F" {
				cur.ID = "F0"
			}
			continue
		}
		if conclusionLine.MatchString(line) {
			flush()
			if role == RoleReviewer {
				p.Conclusion = true
			}
			continue
		}
		if cur != nil {
			// A blank line ends nothing: a mark's text may have paragraphs.
			cur.Text += "\n" + line
		}
	}
	flush()
	p.Unmarked = strings.TrimSpace(text) != "" && len(p.Marks) == 0 && len(p.Ignored) == 0 && !p.Conclusion
	return p
}

func allowed(role, verb string) bool {
	switch role {
	case RoleReviewer:
		return verb == VerbBlock || verb == VerbSuggest || verb == VerbRisk || verb == VerbWithdraw || verb == VerbInsist || verb == VerbConfirm
	case RoleAuthor:
		return verb == VerbAccept || verb == VerbRebut
	}
	return false
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

func clip(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}
