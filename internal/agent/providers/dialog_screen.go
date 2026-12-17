package providers

import (
	"regexp"
	"strconv"
	"strings"

	"loom/internal/agent/model"
)

// DialogPosition is where a dialog that asks several questions stands on
// the terminal screen.
type DialogPosition struct {
	Index  int  // the question shown (0-based)
	Review bool // Claude's 「Review your answers」 page after the last question
	// Answered is Claude's tab bar: which questions already have an answer
	// (☒). Nil for Codex, whose dialog submits once every question has one.
	Answered []bool
}

var codexQuestionHeader = regexp.MustCompile(`^Question (\d+)/(\d+)\b`)

// QuestionOnScreen reads which question of items a dialog of engine shows
// now (BG158-01): the user may have answered in the terminal or moved
// between the questions (← →), so Argo's own count of answers is not where
// the dialog is. Read from the real screens of Claude Code 2.1.289 (a tab
// bar 「← ☐ A ☒ B ✔ Submit →」 with the question below it, possibly wrapped
// behind 「│ 」, or 「Review your answers」) and Codex 0.163 (「Question k/n」
// with the question below it). ok is false when the screen shows no such
// dialog for items, or when the question cannot be told apart: a remote
// answer then sends nothing.
func QuestionOnScreen(engine string, lines []string, items []model.AskItem) (DialogPosition, bool) {
	from := lastPromptRow(promptMarks(engine), lines) + 1
	rows := lines[from:]
	switch engine {
	case "claude":
		return claudeQuestionOnScreen(rows, items)
	case "codex":
		return codexQuestionOnScreen(rows, items)
	}
	return DialogPosition{}, false
}

// A single question has no tab bar. A highlighted menu may also be a
// permission request, so match the question and its numbered choices.
func claudeSingleQuestion(rows []string, item model.AskItem) bool {
	for i := len(rows) - 1; i >= 0; i-- {
		if _, n, ok := parseClaudeMenuOption(strings.TrimSpace(rows[i])); !ok || n != 1 {
			continue
		}
		end, ok := highlightedMenu(rows, i)
		if !ok || len(item.Options) == 0 {
			return false
		}
		want, text := squash(item.Text), ""
		for j := i - 1; j >= 0 && len(text) < len(want); j-- {
			text = squash(strings.TrimLeft(rows[j], " │┃")) + text
		}
		if want == "" || text != want {
			return false
		}
		k := 0
		for _, row := range rows[i:end] {
			row = strings.TrimSpace(row)
			if prefix := claudeMenuOption.FindString(row); prefix != "" {
				if strings.TrimSpace(row[len(prefix):]) != item.Options[k] {
					return false
				}
				k++
				if k == len(item.Options) {
					return true
				}
			}
		}
		return false
	}
	return false
}

func claudeQuestionOnScreen(rows []string, items []model.AskItem) (DialogPosition, bool) {
	if len(items) == 1 {
		return DialogPosition{}, claudeSingleQuestion(rows, items[0])
	}
	for i := len(rows) - 1; i >= 0; i-- {
		bar := strings.TrimSpace(rows[i])
		if !strings.HasPrefix(bar, "←") || !strings.HasSuffix(bar, "→") || !strings.Contains(bar, "Submit") {
			continue
		}
		var answered []bool
		for _, r := range bar {
			switch r {
			case '☐':
				answered = append(answered, false)
			case '☒':
				answered = append(answered, true)
			}
		}
		if len(answered) != len(items) {
			return DialogPosition{}, false
		}
		var text strings.Builder
		for _, line := range rows[i+1:] {
			line = strings.TrimSpace(strings.TrimLeft(line, " │┃"))
			switch {
			case line == "":
				continue
			case line == "Review your answers":
				return DialogPosition{Review: true, Answered: answered}, true
			case choiceRow(line):
				k, ok := onlyItem(items, text.String())
				return DialogPosition{Index: k, Answered: answered}, ok
			}
			text.WriteString(line)
		}
		return DialogPosition{}, false
	}
	return DialogPosition{}, false
}

func codexQuestionOnScreen(rows []string, items []model.AskItem) (DialogPosition, bool) {
	for i, row := range rows {
		m := codexQuestionHeader.FindStringSubmatch(strings.TrimSpace(row))
		if m == nil {
			continue
		}
		k, _ := strconv.Atoi(m[1])
		n, _ := strconv.Atoi(m[2])
		if n != len(items) || k < 1 || k > n {
			return DialogPosition{}, false
		}
		// The question runs from the row below the header to the first
		// option, wrapped onto several rows when it is wider than the pane
		// (BG189-01). The header's number is authority only for the
		// question it names: the text must be that one and no other.
		var text strings.Builder
		for _, line := range rows[i+1:] {
			line = strings.TrimSpace(line)
			if line == "" && text.Len() > 0 || choiceRow(line) {
				if j, ok := onlyItem(items, text.String()); ok && j == k-1 {
					return DialogPosition{Index: k - 1}, true
				}
				return DialogPosition{}, false
			}
			text.WriteString(line)
		}
	}
	return DialogPosition{}, false
}

// choiceRow reports a dialog's option row, highlighted or not: 「❯ 1. api」,
// 「› 1. api」, 「2. web」.
func choiceRow(line string) bool {
	return strings.HasPrefix(line, "❯") || numberedChoice(strings.TrimLeft(line, "❯› "))
}

// onlyItem is the one question of items whose text is text (spacing and
// wrapping ignored); false when none or several match.
func onlyItem(items []model.AskItem, text string) (int, bool) {
	want, found := squash(text), -1
	if want == "" {
		return 0, false
	}
	for i, it := range items {
		if squash(it.Text) == want {
			if found >= 0 {
				return 0, false
			}
			found = i
		}
	}
	return found, found >= 0
}
