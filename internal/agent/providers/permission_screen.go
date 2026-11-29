package providers

import (
	"regexp"
	"strconv"
	"strings"
)

// Claude Code's permission dialog on screen (BG86-01), measured on 2.1.289
// (composer report r7, r9): a question row ("Do you want to proceed?",
// "… create <file>?") over numbered options, the highlighted one marked "❯",
// and a footer ("Esc to cancel"). In a narrow pane the question and the
// options wrap (BG103-03), so no single row can be relied on. The dialog
// takes the place of the input box: what identifies it is a numbered menu
// with the highlight that has no input box (a full-width "─" rule) below it.
// Moving the highlight keeps it; answering or Esc removes it and the prompt
// comes back. A paste on the dialog is swallowed; an Enter picks the
// highlighted option. Any highlighted menu counts, a question dialog too:
// an Enter on it would answer it.
var claudeMenuOption = regexp.MustCompile(`^(❯\s*)?(\d+)\.\s`)

// ClaudePermissionShown reports a Claude dialog menu among the screen rows.
func ClaudePermissionShown(lines []string) bool {
	for i := 0; i < len(lines); i++ {
		end, ok := highlightedMenu(lines, i)
		if !ok {
			continue
		}
		if !inputBoxBelow(lines[end:]) {
			return true
		}
		i = end - 1
	}
	return false
}

// highlightedMenu reports a menu starting at row i: options numbered one
// after another (wrapped options continue on indented rows), at least two,
// one of them marked "❯". end is the row after it.
func highlightedMenu(lines []string, i int) (end int, ok bool) {
	want, options, marked := 0, 0, false
	j := i
	for ; j < len(lines); j++ {
		row := strings.TrimSpace(lines[j])
		m := claudeMenuOption.FindStringSubmatch(row)
		if m == nil {
			// A wrapped option continues on a row indented past its number.
			if options > 0 && row != "" && strings.HasPrefix(lines[j], "     ") {
				continue
			}
			break
		}
		n, _ := strconv.Atoi(m[2])
		if options > 0 && n != want {
			break
		}
		want, options = n+1, options+1
		marked = marked || m[1] != ""
	}
	return j, options >= 2 && marked
}

// inputBoxBelow reports Claude's input box (a rule of "─") under a menu: the
// menu is then part of the transcript or of a draft, not a dialog.
func inputBoxBelow(rest []string) bool {
	for _, l := range rest {
		if r := strings.TrimSpace(l); len(r) >= 3*10 && strings.Trim(r, "─") == "" {
			return true
		}
	}
	return false
}
