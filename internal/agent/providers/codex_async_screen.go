package providers

import (
	"fmt"
	"strconv"
	"strings"

	"loom/internal/agent/model"
)

// Codex 0.177.3 keeps asynchronous questions above the composer. Shift+Left
// focuses them. A digit in the composer itself is ordinary user input.
func CodexAsyncPrompt(lines []string, remaining int) bool {
	if !CodexInputBoxEmpty(lines) {
		return false
	}
	prompt := lastPromptRow("›", lines)
	rows := followUpRows(lines[:prompt])
	count := fmt.Sprintf("? %d question", remaining)
	if remaining > 1 {
		count += "s"
	}
	return len(rows) >= 2 && rows[0] == count && rows[1] == "shift+← to answer" &&
		(len(rows) == 2 || len(rows) == 3 && ruleRow(rows[2]))
}

func followUpRows(lines []string) []string {
	for i := len(lines) - 1; i >= 0; i-- {
		if strings.TrimSpace(lines[i]) != "• Queued follow-up inputs" {
			continue
		}
		var rows []string
		for _, line := range lines[i+1:] {
			if row := strings.TrimSpace(line); row != "" {
				rows = append(rows, row)
			}
		}
		return rows
	}
	return nil
}

// CodexAsyncPanel matches the *focused* question, including every numbered
// choice, the free-text row and the footer. A replay in scrollback, a draft,
// another question or a permission prompt must never take the answer.
func CodexAsyncPanel(lines []string, q model.AskItem, remaining int, draft string) bool {
	rows := followUpRows(lines)
	if len(rows) < 3 || len(q.Text) == 0 {
		return false
	}
	footer := "enter submit ^] skip shift+→ main prompt"
	if remaining > 1 {
		if rows[0] != fmt.Sprintf("1 of %d", remaining) {
			return false
		}
		rows = rows[1:]
		footer += " shift+← next question"
	}
	if strings.Join(strings.Fields(rows[len(rows)-1]), " ") != footer {
		return false
	}
	rows = rows[:len(rows)-1]
	// Match complete rows, allowing only the whitespace at a wrap boundary
	// to disappear. Keep internal spaces in labels and in user text.
	take := func(want string) bool {
		want = strings.TrimSpace(want)
		for len(rows) > 0 && want != "" {
			if !strings.HasPrefix(want, rows[0]) {
				return false
			}
			want = strings.TrimSpace(want[len(rows[0]):])
			rows = rows[1:]
		}
		return want == ""
	}
	if !take(q.Text) {
		return false
	}
	if len(q.Options) == 0 {
		if draft == "" {
			draft = "Type your answer"
		}
		return take(draft) && len(rows) == 0
	}
	highlight := 0
	for i := 0; i <= len(q.Options); i++ {
		if len(rows) == 0 {
			return false
		}
		if rest, ok := strings.CutPrefix(rows[0], "› "); ok {
			if highlight != 0 {
				return false
			}
			highlight, rows[0] = i+1, rest
		}
		label := "Other"
		if i < len(q.Options) {
			label = q.Options[i]
		} else if draft != "" {
			label = draft
		}
		if !take(strconv.Itoa(i+1) + ". " + label) {
			return false
		}
	}
	return len(rows) == 0 && highlight > 0 && (draft == "" || highlight == len(q.Options)+1)
}
