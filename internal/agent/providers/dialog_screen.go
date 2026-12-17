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
		for r, raw := range rows[i+1:] {
			line := strings.TrimSpace(strings.TrimLeft(raw, " │┃"))
			switch {
			case line == "":
				continue
			case text.Len() == 0 && line == "Review your answers":
				if claudeReviewOnScreen(rows[i+1+r+1:], items) {
					return DialogPosition{Review: true, Answered: answered}, true
				}
				return DialogPosition{}, false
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

// claudeReviewOnScreen verifies that the rows below "Review your answers" show
// an active Claude Review confirmation dialog for items rather than stale
// scrollback overwritten by later output, a prompt, or a permission dialog:
//  1. There must be an active highlightedMenu whose first option is "1. Submit answers".
//  2. Only blank or dialog-footer rows may appear below that Submit menu (no
//     other highlighted menu, box border, transcript bullet, or prompt row).
//  3. Any "● <question>" summary bullets above the Submit menu must each match
//     one of items (spacing and wrapping ignored).
func claudeReviewOnScreen(rest []string, items []model.AskItem) bool {
	menuEnd := -1
	var bullets []string
	var bullet strings.Builder
	inBullet := false
	flushBullet := func() {
		if inBullet {
			bullets = append(bullets, bullet.String())
			bullet.Reset()
			inBullet = false
		}
	}
	for j := 0; j < len(rest); j++ {
		raw := rest[j]
		if end, ok := highlightedMenu(rest, j); ok {
			flushBullet()
			if !isClaudeSubmitAnswersMenu(rest[j:end]) {
				return false
			}
			menuEnd = end
			break
		}
		if isBoxBorder(raw) || isTopBoxBorder(raw) || isDashedBorder(raw) || promptRow("❯", raw) {
			return false
		}
		line := strings.TrimSpace(strings.TrimLeft(raw, " │┃"))
		switch {
		case line == "":
			flushBullet()
		case strings.HasPrefix(line, "● "):
			flushBullet()
			bullet.WriteString(strings.TrimSpace(strings.TrimPrefix(line, "● ")))
			inBullet = true
		case line == "●":
			flushBullet()
			inBullet = true
		case strings.HasPrefix(line, "→ ") || line == "→":
			flushBullet()
		case equalFoldASCII(line, "ready to submit your answers?"):
			flushBullet()
		case inBullet && isIndentedBoxRow(raw) && !choiceRow(line):
			bullet.WriteString(line)
		default:
			flushBullet()
		}
	}
	if menuEnd < 0 {
		return false
	}
	for _, q := range bullets {
		if !matchesAnyItem(items, q) {
			return false
		}
	}
	for k := menuEnd; k < len(rest); k++ {
		raw := rest[k]
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		if _, ok := highlightedMenu(rest, k); ok {
			return false
		}
		if isBoxBorder(raw) || isTopBoxBorder(raw) || isDashedBorder(raw) ||
			promptRow("❯", raw) || isSelectionChoiceRow(raw) ||
			isClaudeTranscriptRow(raw, trimmed) || strings.HasPrefix(trimmed, "● ") ||
			isInterruptBanner(trimmed) || isComposerStatusRow(trimmed) {
			return false
		}
		if !isClaudeReviewFooterRow(trimmed) {
			return false
		}
	}
	return true
}

func isClaudeSubmitAnswersMenu(menu []string) bool {
	if len(menu) < 2 {
		return false
	}
	first := strings.TrimSpace(menu[0])
	m := claudeMenuOption.FindStringSubmatch(first)
	if m == nil || m[2] != "1" {
		return false
	}
	label := strings.TrimSpace(first[len(m[0]):])
	for k := 1; k < len(menu); k++ {
		row := strings.TrimSpace(menu[k])
		if claudeMenuOption.MatchString(row) {
			break
		}
		if row != "" && strings.HasPrefix(menu[k], "     ") {
			label += " " + row
		}
	}
	return equalFoldASCII(label, "submit answers")
}

func isClaudeReviewFooterRow(row string) bool {
	return hasDialogFooterText(row) ||
		isModalOverlayHint(row) ||
		containsFoldASCII(row, "enter to submit") ||
		containsFoldASCII(row, "arrow keys to navigate") ||
		containsFoldASCII(row, "↑/↓ to navigate") ||
		containsFoldASCII(row, "←/→ to navigate")
}

func matchesAnyItem(items []model.AskItem, text string) bool {
	want := squash(text)
	if want == "" {
		return false
	}
	for _, it := range items {
		if squash(it.Text) == want {
			return true
		}
	}
	return false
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
