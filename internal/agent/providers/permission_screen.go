package providers

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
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

// inputBoxBelow reports Claude's input box border under a menu: the menu is
// then part of the transcript or of a draft, not a dialog.
func inputBoxBelow(rest []string) bool {
	for _, l := range rest {
		if isBoxBorder(l) {
			return true
		}
	}
	return false
}

// ClaudeMenu is the parsed question and numbered choices of an active Claude
// Code terminal dialog (Yes/No confirmation, tool permission, or promptless
// choice menu). Pressing byte('1' + index) selects that option directly.
type ClaudeMenu struct {
	Prompt      string   `json:"prompt,omitempty"`
	Detail      string   `json:"detail,omitempty"`
	Options     []string `json:"options"`
	Highlighted int      `json:"highlighted"`
	Fingerprint string   `json:"fingerprint"`
}

func isDashedDivider(row string) bool {
	row = strings.TrimSpace(row)
	return utf8.RuneCountInString(row) >= 10 && strings.Trim(row, "╌┄┈") == ""
}

func hasControlRune(s string) bool {
	return strings.ContainsFunc(s, func(r rune) bool {
		return r != '\n' && r != '\t' && unicode.IsControl(r)
	})
}

func isNonInstantMenuOption(label string) bool {
	low := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(label), "."))
	return low == "type something" || low == "chat about this"
}

func isCheckboxOption(label string) bool {
	trimmed := strings.TrimSpace(label)
	return strings.HasPrefix(trimmed, "[ ]") || strings.HasPrefix(trimmed, "[x]") ||
		strings.HasPrefix(trimmed, "[X]") || strings.HasPrefix(trimmed, "☐") || strings.HasPrefix(trimmed, "☒")
}

// ClaudeDialogMenu parses the active Claude numbered menu at the bottom of the
// terminal screen. Multi-select checkbox menus, multi-tab review screens and
// menus with more than 9 options return false so they remain in the terminal.
func ClaudeDialogMenu(lines []string) (ClaudeMenu, bool) {
	menuStart, menuEnd := -1, -1
	for i := 0; i < len(lines); i++ {
		end, ok := highlightedMenu(lines, i)
		if !ok {
			continue
		}
		if !inputBoxBelow(lines[end:]) {
			menuStart, menuEnd = i, end
		}
		i = end - 1
	}
	if menuStart < 0 {
		return ClaudeMenu{}, false
	}

	// Reject multi-question tab bars ("← ☐ ... Submit →") which need per-tab state.
	for k := max(0, menuStart-8); k < menuStart; k++ {
		bar := strings.TrimSpace(lines[k])
		if strings.HasPrefix(bar, "←") && strings.HasSuffix(bar, "→") && strings.Contains(bar, "Submit") {
			return ClaudeMenu{}, false
		}
	}

	var options []string
	highlighted := 0
	for j := menuStart; j < menuEnd; j++ {
		raw := lines[j]
		row := strings.TrimSpace(raw)
		m := claudeMenuOption.FindStringSubmatch(row)
		if m != nil {
			if m[1] != "" {
				highlighted = len(options)
			}
			label := strings.TrimSpace(row[len(m[0]):])
			options = append(options, label)
		} else if len(options) > 0 && row != "" && strings.HasPrefix(raw, "     ") {
			options[len(options)-1] += " " + row
		}
	}
	if len(options) > 9 {
		return ClaudeMenu{}, false
	}
	for _, opt := range options {
		if opt == "" || isCheckboxOption(opt) || hasControlRune(opt) {
			return ClaudeMenu{}, false
		}
	}
	for len(options) > 0 && isNonInstantMenuOption(options[len(options)-1]) {
		options = options[:len(options)-1]
	}
	if len(options) == 0 {
		return ClaudeMenu{}, false
	}
	if highlighted >= len(options) {
		highlighted = 0
	}

	// Extract the prompt and optional detail block above menuStart.
	var promptLines []string
	dividerIdx := -1
	for k := menuStart - 1; k >= 0 && len(promptLines) < 6; k-- {
		raw := lines[k]
		trimmed := strings.TrimSpace(strings.TrimLeft(raw, " │┃"))
		if trimmed == "" {
			if len(promptLines) > 0 {
				break
			}
			continue
		}
		if isDashedDivider(trimmed) {
			dividerIdx = k
			break
		}
		if isBoxBorder(raw) || isTopBoxBorder(raw) || strings.HasPrefix(strings.TrimSpace(raw), "❯") || strings.HasPrefix(strings.TrimSpace(raw), "●") {
			break
		}
		promptLines = append([]string{trimmed}, promptLines...)
	}
	prompt := strings.Join(promptLines, " ")

	var detail string
	if dividerIdx > 0 {
		var detailLines []string
		for k := dividerIdx - 1; k >= 0 && len(detailLines) < 6; k-- {
			raw := lines[k]
			trimmed := strings.TrimSpace(raw)
			if isDashedDivider(trimmed) || isBoxBorder(raw) || isTopBoxBorder(raw) || strings.HasPrefix(trimmed, "❯") || strings.HasPrefix(trimmed, "●") {
				break
			}
			if trimmed == "" {
				if len(detailLines) > 0 {
					break
				}
				continue
			}
			detailLines = append([]string{trimmed}, detailLines...)
		}
		detail = strings.Join(detailLines, "\n")
	}
	if hasControlRune(prompt) || hasControlRune(detail) {
		return ClaudeMenu{}, false
	}

	h := sha256.New()
	h.Write([]byte(prompt))
	h.Write([]byte{0})
	h.Write([]byte(detail))
	h.Write([]byte{0})
	for _, opt := range options {
		h.Write([]byte(opt))
		h.Write([]byte{0})
	}
	fp := hex.EncodeToString(h.Sum(nil))[:16]
	return ClaudeMenu{
		Prompt:      prompt,
		Detail:      detail,
		Options:     options,
		Highlighted: highlighted,
		Fingerprint: fp,
	}, true
}
