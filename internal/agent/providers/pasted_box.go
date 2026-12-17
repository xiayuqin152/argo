package providers

import (
	"regexp"
	"strconv"
	"strings"
	"unicode"
)

// PasteState is where a message loomd pasted into Claude Code's input box
// stands, read off the screen (BG200-01/02).
type PasteState int

const (
	PasteUnknown PasteState = iota // no input box on screen (a dialog, another CLI)
	PasteExact                     // the box holds this message and nothing else
	PasteEdited                    // the box holds it with the user's changes
	PasteGone                      // the box is empty or holds something else
	// PasteUnverified: a folded paste of as many lines, but which paste it
	// is cannot be told (its placeholder number was never seen, BG244-02).
	PasteUnverified
)

func (s PasteState) String() string {
	return [...]string{"unknown", "exact", "edited", "gone", "unverified"}[s]
}

// Claude Code 2.1.289 (composer report r11, round11/paste_probe.py): the
// input box is a "❯" row right under a full-width "─" rule, its text
// continuing on indented rows up to the next rule. A short paste shows as
// typed, wrapped at the pane's width (the wrap may drop the space it broke
// at); a long multi-line one is folded into "[Pasted text #N +M lines]",
// M its newlines. Typing changes the text around it; Ctrl+U empties it.
var claudePastedText = regexp.MustCompile(`\[Pasted text #\d+ \+(\d+) lines\]`)

// PastedInBox reports where text, pasted into engine's input box, stands on
// screen. Only Claude Code is known; whitespace does not count, as the box
// wraps rows where the text had none and breaks at spaces. A folded paste is
// told by its placeholder: placeholder is the one this paste got (from
// PastePlaceholder); another paste of as many lines has another number.
func PastedInBox(engine string, lines []string, text, placeholder string) PasteState {
	return PastedInBoxWithImages(engine, lines, text, placeholder, 0)
}

// PastedInBoxWithImages is PastedInBox for a message that also pasted
// imageCount native images ahead of text (rendering leading [Image #N] chips
// in Claude Code's input box).
func PastedInBoxWithImages(engine string, lines []string, text, placeholder string, imageCount int) PasteState {
	if engine != "claude" || ClaudePermissionShown(lines) {
		return PasteUnknown
	}
	raw, ok := claudeInputBox(lines)
	if !ok {
		return PasteUnknown
	}
	if squash(raw) == "" {
		return PasteGone
	}
	if imageCount <= 0 {
		return matchPastedText(raw, text, placeholder)
	}
	restRaw, peeled := peelLeadingImageChips(raw, imageCount)
	restBox := squash(restRaw)
	if squash(text) == "" {
		if peeled == imageCount && restBox == "" {
			return PasteExact
		}
		if peeled == 0 && !composerImageChipRe.MatchString(raw) {
			return PasteGone
		}
		return PasteEdited
	}
	textState := matchPastedText(restRaw, text, placeholder)
	if peeled == imageCount {
		if textState == PasteGone {
			return PasteEdited
		}
		return textState
	}
	switch textState {
	case PasteExact, PasteEdited:
		return PasteEdited
	case PasteUnverified:
		if peeled == 0 && !composerImageChipRe.MatchString(raw) {
			return PasteGone
		}
		return PasteEdited
	default:
		if peeled > 0 {
			return PasteEdited
		}
		return PasteGone
	}
}

// PasteImageChips returns the ordered leading image markers in Claude's
// composer. Two drafts can contain the same number of different images.
func PasteImageChips(lines []string, count int) string {
	raw, ok := claudeInputBox(lines)
	if !ok {
		return ""
	}
	rest, n := peelLeadingImageChips(raw, count)
	if n != count {
		return ""
	}
	return squash(strings.TrimSuffix(raw, rest))
}

func matchPastedText(raw, text, placeholder string) PasteState {
	box := squash(raw)
	if box == "" {
		return PasteGone
	}
	if want := squash(text); box == want {
		return PasteExact
	} else if strings.Contains(box, want) {
		return PasteEdited
	}
	for _, m := range foldedPastes(raw, text) {
		switch {
		case placeholder == "":
			return PasteUnverified
		case m != placeholder:
			continue // another paste of as many lines
		case box == squash(m):
			return PasteExact
		default:
			return PasteEdited
		}
	}
	return PasteGone
}

// PastePlaceholder is the placeholder a folded paste of text got, when the
// box holds that paste and nothing else ("" otherwise): read right after the
// paste, it tells this paste from a later one of as many lines.
func PastePlaceholder(engine string, lines []string, text string) string {
	return PastePlaceholderWithImages(engine, lines, text, 0)
}

// PastePlaceholderWithImages is PastePlaceholder for a message carrying
// imageCount leading [Image #N] chips ahead of the folded text paste.
func PastePlaceholderWithImages(engine string, lines []string, text string, imageCount int) string {
	if engine != "claude" || ClaudePermissionShown(lines) {
		return ""
	}
	raw, ok := claudeInputBox(lines)
	if !ok {
		return ""
	}
	if imageCount > 0 {
		var peeled int
		raw, peeled = peelLeadingImageChips(raw, imageCount)
		if peeled != imageCount {
			return ""
		}
	}
	if m := foldedPastes(raw, text); len(m) == 1 && squash(raw) == squash(m[0]) {
		return m[0]
	}
	return ""
}

// foldedPastes are the placeholders in the box with text's line count.
func foldedPastes(raw, text string) []string {
	newlines := strconv.Itoa(strings.Count(strings.TrimSpace(text), "\n"))
	var out []string
	for _, m := range claudePastedText.FindAllStringSubmatch(raw, -1) {
		if m[1] == newlines {
			out = append(out, m[0])
		}
	}
	return out
}

// claudeInputBox is the text in Claude Code's input box (rows joined, the
// prompt mark and indents dropped); ok is false when the screen shows none.
func claudeInputBox(lines []string) (string, bool) {
	for i := len(lines) - 1; i > 0; i-- {
		if !promptRow("❯", lines[i]) || !isTopBoxBorder(lines[i-1]) {
			continue
		}
		rows := []string{strings.TrimPrefix(strings.TrimLeft(lines[i], " │┃"), "❯")}
		for _, l := range lines[i+1:] {
			if isBoxBorder(l) {
				break
			}
			rows = append(rows, l)
		}
		return strings.Join(rows, "\n"), true
	}
	return "", false
}

func ruleRow(l string) bool {
	r := strings.TrimSpace(l)
	return len(r) >= 3*10 && strings.Trim(r, "─") == ""
}

func squash(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return -1
		}
		return r
	}, s)
}
