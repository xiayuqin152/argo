package providers

import (
	"path/filepath"
	"strings"
	"unicode"

	"loom/internal/agent/model"
)

// runningScreenText is on screen while a turn runs, dialogScreenText while a
// dialog waits for a choice.
var (
	runningScreenText = []string{"esc to interrupt", "ctrl+c to interrupt"}
	dialogScreenText  = []string{"enter to confirm", "esc to cancel", "do you want to"}
	busyScreenText    = append(append([]string{}, runningScreenText...), dialogScreenText...)
)

// selectionMarks highlight the chosen entry of a CLI's menu: Claude Code ❯,
// Codex ›, Gemini CLI ●.
const selectionMarks = "❯›●"

// geminiDialogText is on screen while Gemini CLI asks for a confirmation.
// Measured with the real 0.59.0 against a mock API (cli_more r3): the tool
// approval box reads "Allow execution of [Shell]?", "● 1. Allow once",
// "3. No, suggest changes (esc)" and "Action Required"; its input box is not
// rendered then, while the user's earlier "> <prompt>" line stays above it.
// The others are the bundle's edit and older approval wordings.
var geminiDialogText = []string{"allow execution of", "allow once", "allow for this session", "no, suggest changes", "action required", "apply this change?", "waiting for user confirmation"}

// geminiPlaceholder is Gemini CLI's input placeholder (0.59.0
// InputPrompt): it is shown only while the input buffer is empty. The vim
// and shell-mode placeholders are deliberately not accepted: pasted text
// would be NORMAL-mode keys or a shell command there.
const geminiPlaceholder = "type your message or @path/to/file"

// ComposerKind names the prompt recogniser for a profile's CLI: "claude",
// "codex", "gemini", or "" when Loom cannot recognise its empty input box
// (BG14-01: such a CLI is never typed into by Loom). A CLI of another engine
// is known by its catalog command, the profile's command or the file it
// resolves to; a private wrapper of an unknown CLI stays "".
func ComposerKind(p model.Profile) string {
	switch p.Engine {
	case "claude", "codex":
		return p.Engine
	}
	for _, c := range []string{p.Command, p.Path} {
		if c == "" {
			continue
		}
		spec, ok := agentCommandSpec(filepath.Base(c))
		if !ok {
			spec, ok = agentPackageSpec(c)
		}
		if ok && spec.ID == "gemini" {
			return "gemini"
		}
	}
	return ""
}

// ComposerIdle reports that the agent CLI sits at an empty prompt: its prompt
// line is the last one with the CLI's marker, the cursor stands right after
// it, no turn is running and no dialog asks for a choice. Anything else —
// typed text, a menu, a screen it does not recognise, a kind without a
// recogniser — is false, so a caller never types into a draft or an answer.
// kind is ComposerKind's; lines are the screen rows, x and y the 0-based
// cursor.
func ComposerIdle(kind string, lines []string, x, y int) bool {
	if kind == "gemini" {
		text, at, ok := geminiInput(lines)
		return ok && at == y && strings.HasPrefix(text, geminiPlaceholder)
	}
	marker := '❯'
	switch kind {
	case "claude":
	case "codex":
		marker = '›'
	default:
		return false
	}
	prompt := -1
	for i, line := range lines {
		lower := strings.ToLower(line)
		for _, busy := range busyScreenText {
			if strings.Contains(lower, busy) {
				return false
			}
		}
		if promptRow(string(marker), line) {
			prompt = i
		}
	}
	if prompt < 0 || y != prompt {
		return false
	}
	col := 0
	for _, r := range lines[prompt] {
		if r == marker {
			break
		}
		col++
	}
	if x != col+2 {
		return false
	}
	// Moving the caret to Home does not empty a draft. Prove the prompt's
	// contents and every continuation row empty, up to a known box boundary.
	_, text, _ := strings.Cut(lines[prompt], string(marker))
	text = strings.TrimSpace(text)
	if text != "" && !(kind == "codex" && text == "Ask Codex to do anything") {
		return false
	}
	for i := prompt + 1; i < len(lines); i++ {
		row := strings.TrimSpace(lines[i])
		if ruleRow(row) || strings.HasPrefix(row, "╰") && strings.HasSuffix(row, "╯") && strings.Trim(row, "╰╯─") == "" {
			return true
		}
		if row == "" {
			continue
		}
		// Codex's measured empty composer has a blank row before this
		// footer. Other text below the prompt is a draft or an unknown view.
		if kind == "codex" && i > prompt+1 && strings.TrimSpace(lines[i-1]) == "" && row == "? for shortcuts" {
			for _, rest := range lines[i+1:] {
				if strings.TrimSpace(rest) != "" {
					return false
				}
			}
			return true
		}
		return false
	}
	return true
}

// ComposerAtPrompt reports that the cursor of Claude Code or Codex stands on
// its input box, empty or with a draft, and that text typed now goes there:
// a dialog moves the cursor onto its menu (BG20-03). A running turn keeps the
// box. y is the 0-based cursor row.
func ComposerAtPrompt(engine string, lines []string, y int) bool {
	marker := '❯'
	if engine == "codex" {
		marker = '›'
	}
	return y >= 0 && y < len(lines) && promptRow(string(marker), lines[y])
}

// ComposerRunning recognises the live interrupt hint above the current
// Claude/Codex input box. Earlier prompts and text in the draft are not a
// running indicator; a dialog still takes precedence over that hint.
func ComposerRunning(engine string, lines []string, y int) bool {
	if (engine != "claude" && engine != "codex") || !ComposerAtPrompt(engine, lines, y) || DialogShown(engine, lines) {
		return false
	}
	for i := y - 1; i >= 0; i-- {
		if promptRow(promptMarks(engine), lines[i]) {
			break
		}
		for _, text := range runningScreenText {
			if strings.Contains(strings.ToLower(lines[i]), text) {
				return true
			}
		}
	}
	return false
}

// DialogShown reports a dialog of an agent CLI of engine waiting for a choice
// on screen: its wording, or a highlighted numbered entry ("❯ 1. Yes",
// "● 1. Allow once"). An Enter, a digit or a shortcut letter typed now
// answers it (D69). Only rows below the last row of the input box count: a
// dialog takes the box's place, while the Agent's own answer ("Do you want
// to …", a numbered list) stays above it (BG43-01).
func DialogShown(engine string, lines []string) bool {
	marks := promptMarks(engine)
	from := 0
	for i, line := range lines {
		if promptRow(marks, line) {
			from = i + 1
		}
	}
	for _, line := range lines[from:] {
		lower := strings.ToLower(line)
		for _, text := range dialogScreenText {
			if strings.Contains(lower, text) {
				return true
			}
		}
		runes := []rune(strings.TrimLeft(line, " │┃"))
		if len(runes) > 0 && strings.ContainsRune(selectionMarks, runes[0]) && numberedChoice(runes[1:]) {
			return true
		}
	}
	return false
}

// promptMarks are the first glyphs of the rows of a CLI's input box, and of
// the earlier prompts it echoes: Claude Code ❯, Codex ›, Gemini CLI > or *.
func promptMarks(engine string) string {
	switch engine {
	case "claude":
		return "❯"
	case "codex":
		return "›"
	}
	return ">*"
}

// promptRow reports a row of the CLI's input box: one of marks first, not a
// menu entry.
func promptRow(marks, line string) bool {
	runes := []rune(strings.TrimLeft(line, " │┃"))
	return len(runes) > 0 && strings.ContainsRune(marks, runes[0]) && !numberedChoice(runes[1:])
}

// ComposerOpen reports that draft, just pasted, still sits in the CLI's
// input box and no dialog took the screen since: the check before Loom
// presses Enter. The cursor must be inside the input box — from its "> "
// row down to the box's bottom edge, since Gemini keeps the cursor at the end
// of a draft that spans or wraps over several rows (BG32-02) — and the box
// must show the draft's first characters, or Gemini's own placeholder for a
// long paste ("[Pasted Text: 12 lines]"). The user's earlier "> <prompt>"
// above a dialog is never taken for it: a dialog on screen is never open.
// Only kinds whose input box Loom recognises answer true; y is the 0-based
// cursor row.
func ComposerOpen(kind string, lines []string, y int, draft string) bool {
	if kind != "gemini" {
		return false
	}
	text, at, ok := geminiInput(lines)
	if !ok || y < at || y >= geminiBoxEnd(lines, at) {
		return false
	}
	if strings.HasPrefix(text, "[pasted text: ") {
		return true
	}
	first, _, _ := strings.Cut(strings.TrimSpace(draft), "\n")
	want := []rune(strings.ToLower(strings.TrimSpace(first)))
	return len(want) > 0 && strings.HasPrefix(text, string(want[:min(len(want), 12)]))
}

// geminiBoxEnd is the row of the input box's bottom edge below row at: the
// half-block "▀" row of 0.59.0, or a rule ("─") or rounded corner ("╰") in
// other layouts. Blank rows are inside the box: Gemini draws a draft's empty
// line as a fully blank row (BG57-01, measured on 0.59.0). Without an edge
// the box reaches the screen's end; the draft's first characters and the
// dialog check still decide.
func geminiBoxEnd(lines []string, at int) int {
	for i := at + 1; i < len(lines); i++ {
		row := strings.TrimSpace(lines[i])
		if strings.HasPrefix(row, "▀") || strings.HasPrefix(row, "─") || strings.HasPrefix(row, "╰") {
			return i
		}
	}
	return len(lines)
}

// ComposerBlocked reports that a dialog of the CLI waits for a choice (Gemini
// CLI's tool approval, for one): its input box is gone and a key would answer
// the dialog. Only recognised kinds answer true.
func ComposerBlocked(kind string, lines []string) bool {
	if kind != "gemini" {
		return false
	}
	for _, line := range lines {
		lower := strings.ToLower(line)
		for _, dialog := range geminiDialogText {
			if strings.Contains(lower, dialog) {
				return true
			}
		}
	}
	return false
}

// geminiInput is Gemini CLI's input line: its text after "> " (or, in YOLO
// mode, "* "), lower-cased, and its row (the last such line). ok is false
// while a dialog or a running turn is on screen, or without such a line.
func geminiInput(lines []string) (text string, at int, ok bool) {
	at = -1
	for i, line := range lines {
		lower := strings.ToLower(line)
		for _, busy := range busyScreenText {
			if strings.Contains(lower, busy) {
				return "", -1, false
			}
		}
		for _, dialog := range geminiDialogText {
			if strings.Contains(lower, dialog) {
				return "", -1, false
			}
		}
		// The prompt is at most one space in from the box's edge; a draft's
		// further rows are indented by three, so a "> " quoted in the draft
		// is not taken for a new input line.
		rest := strings.TrimLeft(line, "│┃")
		rest = strings.TrimPrefix(rest, " ")
		if strings.HasPrefix(rest, "> ") || strings.HasPrefix(rest, "* ") {
			text, at = strings.ToLower(strings.TrimSpace(strings.TrimRight(rest[2:], " │┃"))), i
		}
	}
	return text, at, at >= 0
}

// numberedChoice reports a menu entry such as "❯ 1. Yes".
func numberedChoice(rest []rune) bool {
	s := strings.TrimLeft(string(rest), " ")
	n := 0
	for n < len(s) && unicode.IsDigit(rune(s[n])) {
		n++
	}
	return n > 0 && n < len(s) && (s[n] == '.' || s[n] == ')')
}

// ComposerDraft reports positive evidence that the CLI's input box holds
// text the user typed and has not sent (CMP-Q): the cursor stands after text
// on the prompt line, or on a non-blank continuation row of a multi-line or
// wrapped draft right below it. A screen without a recognised prompt, or a
// cursor elsewhere, is no evidence and returns false. Shapes measured on
// Claude Code 2.1.289 and Codex 0.163 (composer report r3): an empty prompt
// keeps the cursor two columns after the marker even when Codex shows its
// placeholder; a draft's continuation rows are indented under it.
func ComposerDraft(engine string, lines []string, x, y int) bool {
	marker := '❯'
	if engine == "codex" {
		marker = '›'
	} else if engine != "claude" {
		return false
	}
	prompt, col := -1, 0
	for i, line := range lines {
		runes := []rune(strings.TrimLeft(line, " │┃"))
		if len(runes) > 0 && runes[0] == marker && !numberedChoice(runes[1:]) {
			prompt = i
			col = 0
			for _, r := range line {
				if r == marker {
					break
				}
				col++
			}
		}
	}
	if prompt < 0 || y < prompt || y >= len(lines) {
		return false
	}
	if y == prompt {
		return x > col+2
	}
	// Continuation rows: indented text, no rule line, at most 10 rows down.
	if y-prompt > 10 {
		return false
	}
	for i := prompt + 1; i <= y; i++ {
		row := strings.TrimSpace(lines[i])
		if row == "" || strings.Trim(row, "─━") == "" {
			return false
		}
	}
	return true
}
