package providers

import (
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"loom/internal/agent/model"
)

// runningScreenText is on screen while a turn runs, dialogScreenText while a
// dialog waits for a choice.
var (
	runningScreenText = []string{"esc to interrupt", "ctrl+c to interrupt"}
	dialogFooterText  = []string{"enter to confirm", "esc to cancel"}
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

func isGeminiCommandOrPath(c string) bool {
	if c == "" {
		return false
	}
	spec, ok := agentCommandSpec(filepath.Base(c))
	if !ok {
		spec, ok = agentPackageSpec(c)
	}
	return ok && spec.ID == "gemini"
}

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
		if isGeminiCommandOrPath(c) {
			return "gemini"
		}
	}
	return ""
}

// SkillCLI returns the canonical CLI identifier ("claude", "codex", or
// "gemini") for default native-home resolution and skill discovery/selection,
// or "" for unknown "other" CLIs so callers remain fail-closed. Real Gemini
// CLI profiles carry Engine "other" (because validateProfiles accepts only
// claude, codex, or other) and are matched via Command, Path, or Links.
func SkillCLI(p model.Profile) string {
	switch p.Engine {
	case "claude", "codex", "gemini":
		return p.Engine
	}
	if kind := ComposerKind(p); kind != "" {
		return kind
	}
	for _, link := range p.Links {
		if isGeminiCommandOrPath(link) {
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
	if y < 0 || y >= len(lines) {
		return false
	}
	if kind == "gemini" {
		text, at, ok := geminiInput(lines)
		return ok && at == y && strings.HasPrefix(text, geminiPlaceholder)
	}
	var marker rune
	var markerStr string
	switch kind {
	case "claude":
		marker, markerStr = '❯', "❯"
	case "codex":
		marker, markerStr = '›', "›"
	default:
		return false
	}
	if !promptRow(markerStr, lines[y]) {
		return false
	}
	col := 0
	for _, r := range lines[y] {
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
	_, text, _ := strings.Cut(lines[y], markerStr)
	text = strings.TrimSpace(text)
	if text != "" && !(kind == "codex" && isCodexEmptyPlaceholder(text)) {
		return false
	}
	if !composerIdleTailEmpty(kind, lines, y) {
		return false
	}
	for i, line := range lines {
		if hasBusyScreenText(line) {
			return false
		}
		if i > y && promptRow(markerStr, line) {
			return false
		}
	}
	return true
}

func composerIdleTailEmpty(kind string, lines []string, prompt int) bool {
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
	marker := "❯"
	if engine == "codex" {
		marker = "›"
	}
	return y >= 0 && y < len(lines) && promptRow(marker, lines[y])
}

func isRegexpSpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\f' || b == '\r'
}

func parseClaudeMenuOption(row string) (marked bool, num int, ok bool) {
	s := row
	if strings.HasPrefix(s, "❯") {
		marked = true
		s = s[len("❯"):]
		for len(s) > 0 && isRegexpSpace(s[0]) {
			s = s[1:]
		}
	}
	digits := 0
	for digits < len(s) && s[digits] >= '0' && s[digits] <= '9' {
		digits++
	}
	if digits == 0 || digits+1 >= len(s) || s[digits] != '.' || !isRegexpSpace(s[digits+1]) {
		return false, 0, false
	}
	n := 0
	for k := 0; k < digits; k++ {
		if n > 1<<30 {
			return marked, 0, true
		}
		n = n*10 + int(s[k]-'0')
	}
	return marked, n, true
}

// claudePermissionShown is a zero-alloc equivalent of ClaudePermissionShown
// for hot composer screen checks.
func claudePermissionShown(lines []string) bool {
	for i := 0; i < len(lines); i++ {
		want, options, marked := 0, 0, false
		j := i
		for ; j < len(lines); j++ {
			row := strings.TrimSpace(lines[j])
			isMarked, n, ok := parseClaudeMenuOption(row)
			if !ok {
				if options > 0 && row != "" && strings.HasPrefix(lines[j], "     ") {
					continue
				}
				break
			}
			if options > 0 && n != want {
				break
			}
			want, options = n+1, options+1
			marked = marked || isMarked
		}
		if options < 2 || !marked {
			continue
		}
		if !inputBoxBelow(lines[j:]) {
			return true
		}
		i = j - 1
	}
	return false
}

func isIndentedBoxRow(line string) bool {
	r, size := utf8.DecodeRuneInString(line)
	return size > 0 && (r == ' ' || r == '\t' || r == ' ' || r == '│' || r == '┃')
}

func isDashedBorder(row string) bool {
	row = strings.TrimSpace(row)
	if row == "" {
		return false
	}
	n := 0
	for _, r := range row {
		if r != '╌' && r != '┄' && r != '┈' {
			return false
		}
		n++
	}
	return n >= 10
}

func isModalOverlayHint(row string) bool {
	return containsFoldASCII(row, "enter to select") ||
		containsFoldASCII(row, "esc to close") ||
		containsFoldASCII(row, "tab/arrow keys to navigate")
}

func isClaudeTranscriptRow(_, trimmed string) bool {
	return strings.HasPrefix(trimmed, "● ") ||
		strings.HasPrefix(trimmed, "⏺ ") ||
		strings.HasPrefix(trimmed, "⎿")
}

func isSelectionChoiceRow(line string) bool {
	trimmed := strings.TrimLeft(line, " \t │┃")
	r, size := utf8.DecodeRuneInString(trimmed)
	return size > 0 && strings.ContainsRune(selectionMarks, r) && numberedChoice(trimmed[size:])
}

// boxedDraftEnd returns the row index of the closing box border for a closed
// top-and-bottom Claude or Codex input frame around prompt, or -1 if the
// prompt is not inside a proven closed box with only blank/indented rows.
func boxedDraftEnd(engine string, lines []string, prompt int) int {
	if engine != "claude" && engine != "codex" {
		return -1
	}
	if prompt <= 0 || prompt >= len(lines) || !isTopBoxBorder(lines[prompt-1]) {
		return -1
	}
	for i := prompt + 1; i < len(lines); i++ {
		if isBoxBorder(lines[i]) {
			return i
		}
		if strings.TrimSpace(lines[i]) != "" && !isIndentedBoxRow(lines[i]) {
			return -1
		}
	}
	return -1
}

// borderlessCodexDraftEnd returns the row index of Codex's closing footer row
// for a borderless Codex composer starting at prompt, or -1 unless every
// intervening row is blank or an indented continuation row (excluding menu
// choices, borders, slash menus, composer status rows, and modal overlays)
// bounded by isCodexFooterRow.
func borderlessCodexDraftEnd(lines []string, prompt int) int {
	if prompt < 0 || prompt >= len(lines) {
		return -1
	}
	_, promptText, _ := strings.Cut(lines[prompt], "›")
	placeholder := isCodexEmptyPlaceholder(strings.TrimSpace(promptText))
	for i := prompt + 1; i < len(lines) && i-prompt <= 30; i++ {
		line := lines[i]
		row := strings.TrimSpace(line)
		if row == "" {
			continue
		}
		if isCodexFooterRow(row) {
			return i
		}
		if placeholder || !isIndentedBoxRow(line) || isSelectionChoiceRow(line) ||
			isBoxBorder(row) || isTopBoxBorder(row) || isDashedBorder(row) ||
			isCodexSlashMenuRow(row) || isComposerStatusRow(row) || isModalOverlayHint(row) {
			return -1
		}
	}
	return -1
}

// ComposerInBox reports that the cursor of Claude Code or Codex stands inside
// its input box — either on the prompt row (ComposerAtPrompt) or on a
// continuation row of a wrapped/multi-line draft (including a blank trailing
// Shift+Enter row) — with no dialog on screen. Continuation rows require
// positive evidence (for Claude, both top and closing box borders; for Codex,
// a closing boundary/footer or non-placeholder draft text on the prompt row
// with indented non-status continuation rows and cursor x >= 2), so a status
// or footer separator row is rejected.
func ComposerInBox(engine string, lines []string, x, y int) bool {
	marker := "❯"
	switch engine {
	case "claude":
	case "codex":
		marker = "›"
	default:
		return false
	}
	if x < 0 || y < 0 || y >= len(lines) {
		return false
	}
	if DialogShown(engine, lines) || (engine == "claude" && claudePermissionShown(lines)) {
		return false
	}
	if ComposerAtPrompt(engine, lines, y) {
		return true
	}
	prompt := lastPromptRow(marker, lines)
	if prompt < 0 || y <= prompt {
		return false
	}
	if engine == "claude" {
		if y-prompt > 30 {
			return false
		}
		if prompt == 0 || !isTopBoxBorder(lines[prompt-1]) {
			return false
		}
		for i := prompt + 1; i <= y; i++ {
			row := strings.TrimSpace(lines[i])
			if isBoxBorder(row) {
				return false
			}
			if row != "" && !isIndentedBoxRow(lines[i]) {
				return false
			}
		}
		for i := y + 1; i < len(lines) && i-prompt <= 30; i++ {
			row := strings.TrimSpace(lines[i])
			if isBoxBorder(row) {
				return true
			}
			if row != "" && !isIndentedBoxRow(lines[i]) {
				return false
			}
		}
		return false
	}
	if y-prompt > 10 {
		return false
	}
	// Codex continuation rows are indented under the two-column "› " gutter.
	if x < 2 {
		return false
	}
	if end := boxedDraftEnd("codex", lines, prompt); end > y && end-y <= 10 {
		return true
	}
	_, text, _ := strings.Cut(lines[prompt], marker)
	text = strings.TrimSpace(text)
	if isCodexEmptyPlaceholder(text) {
		return false
	}
	for i := prompt + 1; i <= y; i++ {
		row := strings.TrimSpace(lines[i])
		if isBoxBorder(row) || isCodexFooterRow(row) || isCodexSlashMenuRow(row) || isComposerStatusRow(row) {
			return false
		}
		if row != "" && !isIndentedBoxRow(lines[i]) {
			return false
		}
	}
	// A blank row immediately above "? for shortcuts" or any non-blank footer
	// row is Codex's separator, never a blank Shift+Enter draft row.
	if strings.TrimSpace(lines[y]) == "" && y+1 < len(lines) && strings.TrimSpace(lines[y+1]) != "" {
		return false
	}
	// Positive evidence 1: a closing box boundary below the cursor confirms the
	// cursor is inside a boxed composer; Codex's "? for shortcuts" footer also
	// confirms a continuation row only when the prompt holds non-empty draft
	// text and no intervening row is a status, slash-menu, or footer row.
	for i := y + 1; i < len(lines) && i-y <= 10; i++ {
		row := strings.TrimSpace(lines[i])
		if isBoxBorder(row) {
			return true
		}
		if row == "? for shortcuts" {
			return text != ""
		}
		if isComposerStatusRow(row) || isCodexSlashMenuRow(row) {
			return false
		}
		if isCodexFooterRow(row) {
			return text != "" && strings.TrimSpace(lines[y]) != ""
		}
	}
	// Positive evidence 2 (borderless Codex with a draft): the prompt row holds
	// non-placeholder draft text, intermediate rows are non-blank indented
	// continuation rows, and the cursor row is indented continuation text or a
	// blank trailing Shift+Enter row.
	if text == "" {
		return false
	}
	for i := prompt + 1; i < y; i++ {
		if strings.TrimSpace(lines[i]) == "" {
			return false
		}
	}
	return true
}

func claudeInputBoxBounds(lines []string) (prompt, end int, ok bool) {
	if len(lines) == 0 || DialogShown("claude", lines) || claudePermissionShown(lines) {
		return -1, -1, false
	}
	prompt = lastPromptRow("❯", lines)
	end = boxedDraftEnd("claude", lines, prompt)
	if end <= prompt || end-prompt > 30 {
		return -1, -1, false
	}
	for i := end + 1; i < len(lines); i++ {
		line := lines[i]
		row := strings.TrimSpace(line)
		if row == "" {
			continue
		}
		if isTopBoxBorder(row) || isBoxBorder(row) || isDashedBorder(row) ||
			isModalOverlayHint(row) || isClaudeTranscriptRow(line, row) ||
			containsFoldASCII(row, "-- normal --") {
			return -1, -1, false
		}
	}
	return prompt, end, true
}

// ClaudeInputBoxOpen reports that Claude Code's bordered composer box is open
// near the bottom of the screen with no dialog or permission prompt shown,
// regardless of where the terminal cursor is parked (e.g., Ink hidden cursor,
// evicted DECTCEM after replay wrap, or footer/origin cursor parking).
func ClaudeInputBoxOpen(lines []string) bool {
	_, _, ok := claudeInputBoxBounds(lines)
	return ok
}

// ClaudeInputBoxEmpty reports that Claude Code's bordered composer box is open
// and empty (single prompt row with no draft text), allowing safe submission
// even when Ink hides or parks the terminal cursor.
func ClaudeInputBoxEmpty(lines []string) bool {
	return ClaudeInputBoxEmptyWithDim(lines, nil)
}

// ClaudeInputBoxEmptyWithDim is ClaudeInputBoxEmpty that also recognises faint/dim
// ghost prompt suggestions (including wrapped ghost text on narrow PTYs) recorded
// in dimRows, as well as Claude Code's built-in idle and queued-message composer
// placeholders even when dimRows is nil or empty.
func ClaudeInputBoxEmptyWithDim(lines []string, dimRows []int) bool {
	prompt, end, ok := claudeInputBoxBounds(lines)
	if !ok {
		return false
	}
	_, afterPrompt, found := strings.Cut(lines[prompt], "❯")
	if !found {
		return false
	}
	sideBordered := hasLeadingBoxEdge(lines[prompt])
	trimmed := claudeBoxRowText(afterPrompt, sideBordered, false)
	promptDim := slices.Contains(dimRows, prompt)
	if end == prompt+1 {
		return trimmed == "" || promptDim || isClaudeEmptyPlaceholder(trimmed)
	}
	// Multi-row box: first check the wrapped dim ghost-text case. A multi-line
	// blank Shift+Enter draft has no dim rows and stays non-empty; a dim first
	// line followed by non-dim user text also stays non-empty.
	allDimOK := trimmed == "" || promptDim
	anyDim := promptDim
	hasBlankCont := false
	hasNonDimCont := false
	for i := prompt + 1; i < end; i++ {
		row := claudeBoxRowText(lines[i], sideBordered, true)
		if slices.Contains(dimRows, i) {
			anyDim = true
			continue
		}
		if row == "" {
			hasBlankCont = true
			continue
		}
		allDimOK = false
		hasNonDimCont = true
	}
	if allDimOK && anyDim {
		return true
	}
	// Built-in placeholder wrapped across multiple rows when dimRows is nil/empty
	// or cell 0 uses non-faint attributes (e.g. focused reverse-video cursor on
	// an older ptyd). Reject empty line 1, dim line 1 + non-dim continuation,
	// blank continuation rows (Shift+Enter), or extra trailing user lines.
	if trimmed == "" || (promptDim && hasNonDimCont) || hasBlankCont {
		return false
	}
	return isClaudeJoinedPlaceholderRows(lines, prompt, end, trimmed, sideBordered)
}

func hasLeadingBoxEdge(line string) bool {
	trimmed := strings.TrimSpace(line)
	return strings.HasPrefix(trimmed, "│") || strings.HasPrefix(trimmed, "┃")
}

func claudeBoxRowText(s string, sideBordered, stripLeading bool) string {
	if sideBordered {
		return stripSuggestionRowBorders(s, stripLeading)
	}
	return strings.TrimSpace(s)
}

func isClosedTryPlaceholder(trimmed string) bool {
	for _, pair := range [4][2]string{
		{`try "`, `"`},
		{"try “", "”"},
		{"try '", "'"},
		{"try ‘", "’"},
	} {
		if hasPrefixFoldASCII(trimmed, pair[0]) {
			return strings.Contains(trimmed[len(pair[0]):], pair[1])
		}
	}
	return false
}

func isCompleteClaudePlaceholder(trimmed string) bool {
	if isClosedTryPlaceholder(trimmed) || isClaudeClearTokensPlaceholder(trimmed) {
		return true
	}
	return equalFoldASCII(trimmed, "press up to edit queued messages") ||
		equalFoldASCII(trimmed, "press up to edit queued messages, enter to send them now") ||
		equalFoldASCII(trimmed, "press up to select a queued message, then enter to edit it") ||
		equalFoldASCII(trimmed, "press up to select a queued message to edit, or enter to send them now") ||
		equalFoldASCII(trimmed, "press enter to edit the selected message") ||
		equalFoldASCII(trimmed, "taking your message back") ||
		equalFoldASCII(trimmed, "taking your message back...") ||
		equalFoldASCII(trimmed, "taking your message back…")
}

func hasPrefixOrIsPrefixFoldASCII(s, lowerPrefix string) bool {
	n := min(len(s), len(lowerPrefix))
	for i := 0; i < n; i++ {
		if toLowerASCII(s[i]) != lowerPrefix[i] {
			return false
		}
	}
	return n > 0
}

func mayStartClaudePlaceholder(trimmed string) bool {
	return hasPrefixOrIsPrefixFoldASCII(trimmed, "press ") ||
		hasPrefixOrIsPrefixFoldASCII(trimmed, "taking ") ||
		hasPrefixOrIsPrefixFoldASCII(trimmed, "try ") ||
		hasPrefixOrIsPrefixFoldASCII(trimmed, "message @") ||
		hasPrefixOrIsPrefixFoldASCII(trimmed, "new task? /clear") ||
		hasPrefixOrIsPrefixFoldASCII(trimmed, "/clear to save ")
}

func isClaudeJoinedPlaceholderRows(lines []string, prompt, end int, trimmed string, sideBordered bool) bool {
	if !mayStartClaudePlaceholder(trimmed) {
		return false
	}
	var b strings.Builder
	b.WriteString(trimmed)
	for i := prompt + 1; i < end; i++ {
		row := claudeBoxRowText(lines[i], sideBordered, true)
		if row == "" {
			continue
		}
		if isCompleteClaudePlaceholder(b.String()) {
			return false
		}
		b.WriteByte(' ')
		b.WriteString(row)
	}
	return isClaudeEmptyPlaceholder(b.String())
}

func codexInputBoxBounds(lines []string) (prompt, end int, ok bool) {
	if len(lines) == 0 || DialogShown("codex", lines) {
		return -1, -1, false
	}
	prompt = lastPromptRow("›", lines)
	if prompt < 0 {
		return -1, -1, false
	}
	end = boxedDraftEnd("codex", lines, prompt)
	if end >= 0 {
		if end <= prompt || end-prompt > 30 {
			return -1, -1, false
		}
	} else {
		end = borderlessCodexDraftEnd(lines, prompt)
		if end < 0 {
			return -1, -1, false
		}
	}
	for i := end + 1; i < len(lines); i++ {
		row := strings.TrimSpace(lines[i])
		if row == "" {
			continue
		}
		if isTopBoxBorder(row) || isBoxBorder(row) || isDashedBorder(row) ||
			isCodexSlashMenuRow(row) || isModalOverlayHint(row) ||
			strings.HasPrefix(row, "• ") || strings.HasPrefix(row, "● ") ||
			(isComposerStatusRow(row) && !isCodexFooterRow(row) && !isInterruptBanner(row)) {
			return -1, -1, false
		}
	}
	return prompt, end, true
}

// CodexInputBoxOpen reports that Codex's composer box is open near the bottom
// of the screen with no dialog shown, supporting paste-only writes even when
// the terminal cursor is parked away from the prompt.
func CodexInputBoxOpen(lines []string) bool {
	_, _, ok := codexInputBoxBounds(lines)
	return ok
}

// CodexInputBoxEmpty reports that Codex's composer box is open and empty (or
// holds only its built-in empty placeholder), allowing safe submission even
// when Ratatui hides or parks the terminal cursor.
func CodexInputBoxEmpty(lines []string) bool {
	return CodexInputBoxEmptyWithDim(lines, nil)
}

// CodexInputBoxEmptyWithDim is CodexInputBoxEmpty that also recognises faint/dim
// ghost placeholder rows recorded in dimRows.
func CodexInputBoxEmptyWithDim(lines []string, dimRows []int) bool {
	prompt, end, ok := codexInputBoxBounds(lines)
	if !ok {
		return false
	}
	_, afterPrompt, found := strings.Cut(lines[prompt], "›")
	if !found {
		return false
	}
	trimmed := strings.TrimSpace(afterPrompt)
	if trimmed != "" && !isCodexEmptyPlaceholder(trimmed) && !slices.Contains(dimRows, prompt) {
		return false
	}
	for i := prompt + 1; i < end; i++ {
		if strings.TrimSpace(lines[i]) != "" && !slices.Contains(dimRows, i) {
			return false
		}
	}
	return true
}

func isBoxBorder(row string) bool {
	row = strings.TrimSpace(row)
	if row == "" {
		return false
	}
	if ruleRow(row) || (utf8.RuneCountInString(row) >= 10 && strings.Trim(row, "─━") == "") {
		return true
	}
	return strings.HasPrefix(row, "╰") && strings.HasSuffix(row, "╯") && strings.Trim(row, "╰╯─") == ""
}

func isTopBoxBorder(row string) bool {
	row = strings.TrimSpace(row)
	if row == "" {
		return false
	}
	if ruleRow(row) || (utf8.RuneCountInString(row) >= 10 && strings.Trim(row, "─━") == "") || isLabeledTopRule(row) {
		return true
	}
	return strings.HasPrefix(row, "╭") && strings.HasSuffix(row, "╮") && strings.Trim(row, "╭╮─") == ""
}

// isLabeledTopRule recognises Claude Code's top input border with an inline
// right-aligned mode label (e.g. "──────────...───ultracode─"): at least 10
// leading ─/━ runes, a non-empty no-space mode label, and 1..4 trailing ─/━
// runes. Zero-alloc for hot composer screen checks.
func isLabeledTopRule(row string) bool {
	lead, pos := 0, 0
	for pos < len(row) {
		r, size := utf8.DecodeRuneInString(row[pos:])
		if r != '─' && r != '━' {
			break
		}
		lead++
		pos += size
	}
	if lead < 10 || pos >= len(row) {
		return false
	}
	trail, end := 0, len(row)
	for end > pos {
		r, size := utf8.DecodeLastRuneInString(row[:end])
		if r != '─' && r != '━' {
			break
		}
		trail++
		end -= size
	}
	if trail == 0 || trail > 4 || end <= pos {
		return false
	}
	labelRunes := 0
	for i := pos; i < end; {
		r, size := utf8.DecodeRuneInString(row[i:end])
		if r == '─' || r == '━' || unicode.IsSpace(r) || unicode.IsControl(r) {
			return false
		}
		if !(unicode.IsLetter(r) || unicode.IsDigit(r) || r == '-' || r == '_' || r == '.' || r == ':' || r == '/' || r == '+') {
			return false
		}
		labelRunes++
		if labelRunes > 32 {
			return false
		}
		i += size
	}
	return labelRunes > 0
}

var (
	codexSlashMenuRe = regexp.MustCompile(`^/[a-zA-Z][a-zA-Z0-9_-]*\s{2,}\S`)
)

func isCodexSlashMenuRow(row string) bool {
	if len(row) < 4 || row[0] != '/' {
		return false
	}
	return codexSlashMenuRe.MatchString(row)
}

var (
	composerStatusPrefixes = []string{
		"working…", "working...", "working (",
		"thinking…", "thinking...",
		"starting…", "starting...",
		"loading…", "loading...",
		"running…", "running...",
		"waiting…", "waiting...",
	}
	composerStatusEllipsisPrefixes = []string{
		"working ", "thinking ", "starting ", "loading ", "running ", "waiting ",
	}
	composerStatusBulletPrefixes = []string{
		"ran ", "running ", "edited ", "explored ", "read ", "searched ", "called ", "calling ", "worked for ", "waiting for ",
	}
)

func toLowerASCII(b byte) byte {
	if b >= 'A' && b <= 'Z' {
		return b + ('a' - 'A')
	}
	return b
}

func equalFoldASCII(s, lower string) bool {
	if len(s) != len(lower) {
		return false
	}
	for i := 0; i < len(lower); i++ {
		if toLowerASCII(s[i]) != lower[i] {
			return false
		}
	}
	return true
}

func isCodexEmptyPlaceholder(trimmed string) bool {
	return equalFoldASCII(trimmed, "ask codex to do anything") || equalFoldASCII(trimmed, "ask codex anything")
}

func isClaudeClearTokensPlaceholder(trimmed string) bool {
	var suffixLen int
	switch {
	case hasSuffixFoldASCII(trimmed, " tokens"):
		suffixLen = len(" tokens")
	case hasSuffixFoldASCII(trimmed, " token"):
		suffixLen = len(" token")
	default:
		return false
	}
	s := trimmed
	if hasPrefixFoldASCII(s, "new task?") {
		s = strings.TrimSpace(s[len("new task?"):])
	}
	const prefix = "/clear to save "
	if !hasPrefixFoldASCII(s, prefix) || len(s) <= len(prefix)+suffixLen {
		return false
	}
	mid := strings.TrimSpace(s[len(prefix) : len(s)-suffixLen])
	if mid == "" || len(mid) > 16 {
		return false
	}
	hasDigit := false
	for i := 0; i < len(mid); i++ {
		c := mid[i]
		if c >= '0' && c <= '9' {
			hasDigit = true
			continue
		}
		if c == '.' || c == ',' || c == 'k' || c == 'K' || c == 'm' || c == 'M' || c == '~' {
			continue
		}
		return false
	}
	return hasDigit
}

func isClaudeEmptyPlaceholder(trimmed string) bool {
	if trimmed == "" {
		return false
	}
	if isClaudeClearTokensPlaceholder(trimmed) {
		return true
	}
	if hasPrefixFoldASCII(trimmed, "press up to edit queued messages") ||
		hasPrefixFoldASCII(trimmed, "press up to select a queued message") ||
		hasPrefixFoldASCII(trimmed, "press enter to edit the selected message") ||
		hasPrefixFoldASCII(trimmed, "taking your message back") ||
		hasPrefixFoldASCII(trimmed, `try "`) ||
		hasPrefixFoldASCII(trimmed, "try “") ||
		hasPrefixFoldASCII(trimmed, "try '") ||
		hasPrefixFoldASCII(trimmed, "try ‘") {
		return true
	}
	return hasPrefixFoldASCII(trimmed, "message @") &&
		(strings.HasSuffix(trimmed, "…") || strings.HasSuffix(trimmed, "..."))
}

func hasPrefixFoldASCII(s, lowerPrefix string) bool {
	if len(s) < len(lowerPrefix) {
		return false
	}
	for i := 0; i < len(lowerPrefix); i++ {
		if toLowerASCII(s[i]) != lowerPrefix[i] {
			return false
		}
	}
	return true
}

func containsFoldASCII(s, lowerNeedle string) bool {
	n := len(lowerNeedle)
	if n == 0 {
		return true
	}
	if len(s) < n {
		return false
	}
	first := lowerNeedle[0]
	firstUpper := first
	if first >= 'a' && first <= 'z' {
		firstUpper = first - ('a' - 'A')
	}
	limit := len(s) - n
	for i := 0; i <= limit; i++ {
		if c := s[i]; c != first && c != firstUpper {
			continue
		}
		match := true
		for j := 1; j < n; j++ {
			if toLowerASCII(s[i+j]) != lowerNeedle[j] {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}

func lastPromptRow(marks string, lines []string) int {
	for i := len(lines) - 1; i >= 0; i-- {
		if promptRow(marks, lines[i]) {
			return i
		}
	}
	return -1
}

func isRE2Space(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\f' || b == '\r'
}

func isRE2Word(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_'
}

func isCodexModelFooter(row string) bool {
	var minToken int
	switch {
	case hasPrefixFoldASCII(row, "gpt-"):
		minToken = 5
	case len(row) >= 2 && toLowerASCII(row[0]) == 'o' && row[1] >= '0' && row[1] <= '9':
		minToken = 2
	case hasPrefixFoldASCII(row, "codex"):
		minToken = 5
	default:
		return false
	}
	i := 0
	for i < len(row) && !isRE2Space(row[i]) {
		i++
	}
	if i < minToken || i >= len(row) {
		return false
	}
	wsStart := i
	for i < len(row) && isRE2Space(row[i]) {
		i++
	}
	if i == wsStart || i >= len(row) {
		return false
	}
	wordStart := i
	for i < len(row) && isRE2Word(row[i]) {
		i++
	}
	word := row[wordStart:i]
	return equalFoldASCII(word, "default") ||
		equalFoldASCII(word, "low") ||
		equalFoldASCII(word, "medium") ||
		equalFoldASCII(word, "high") ||
		equalFoldASCII(word, "xhigh") ||
		equalFoldASCII(word, "minimal") ||
		equalFoldASCII(word, "max")
}

func isCodexFooterRow(row string) bool {
	if row == "" {
		return false
	}
	if row == "? for shortcuts" || strings.Contains(row, "? for shortcuts") {
		return true
	}
	if isCodexModelFooter(row) {
		return true
	}
	return containsFoldASCII(row, "% left") ||
		containsFoldASCII(row, "context left") ||
		(strings.Contains(row, "·") &&
			(containsFoldASCII(row, "% used") ||
				(containsFoldASCII(row, "context ") && containsFoldASCII(row, "window"))))
}

var (
	claudeTokenCounterRe  = regexp.MustCompile(`(?i)(?:^|\(|·\s*)[↓↑]\s*\d[0-9.,kKmM]*\s+tokens?\b`)
	claudeSpinnerVerbRe   = regexp.MustCompile(`^[✢✳✶✻✽]\s+[A-Za-z][A-Za-z0-9'’_-]*(?:\s+[A-Za-z][A-Za-z0-9'’_-]*){0,2}(?:…|\.\.\.)(?:\s|$)`)
	claudeSpinnerClauseRe = regexp.MustCompile(`(?i)^[*·✢✳✶✻✽⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏]\s+[A-Za-z][A-Za-z0-9'’_-]*(?:\s+[A-Za-z][A-Za-z0-9'’_-]*){0,2}(?:…|\.\.\.)\s+\([^)]*(?:\b\d+[hms]\b|\bthinking\b|\btokens?\b|[↓↑]\s*\d)`)
)

func isClaudeSpinnerStatusRow(row string) bool {
	s := strings.TrimSpace(row)
	if s == "" {
		return false
	}
	if (strings.ContainsRune(s, '↓') || strings.ContainsRune(s, '↑')) && containsFoldASCII(s, "token") {
		if claudeTokenCounterRe.MatchString(s) {
			return true
		}
	}
	r, _ := utf8.DecodeRuneInString(s)
	switch r {
	case '✢', '✳', '✶', '✻', '✽':
		if claudeSpinnerVerbRe.MatchString(s) {
			return true
		}
		if strings.ContainsRune(s, '(') && claudeSpinnerClauseRe.MatchString(s) {
			return true
		}
	case '*', '·', '⠋', '⠙', '⠹', '⠸', '⠼', '⠴', '⠦', '⠧', '⠇', '⠏':
		if strings.ContainsRune(s, '(') && claudeSpinnerClauseRe.MatchString(s) {
			return true
		}
	}
	return false
}

func isComposerStatusRow(row string) bool {
	if row == "" {
		return false
	}
	if isInterruptBanner(row) || isClaudeSpinnerStatusRow(row) {
		return true
	}
	s := strings.TrimSpace(row)
	if s == "" {
		return false
	}
	bulleted := strings.HasPrefix(s, "• ") || strings.HasPrefix(s, "● ")
	trimmed := strings.TrimLeft(s, "•●✻*·✢✳✶✽⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏ ")
	for _, p := range composerStatusPrefixes {
		if hasPrefixFoldASCII(trimmed, p) {
			return true
		}
	}
	if strings.HasSuffix(trimmed, "...") || strings.HasSuffix(trimmed, "…") {
		for _, p := range composerStatusEllipsisPrefixes {
			if hasPrefixFoldASCII(trimmed, p) {
				return true
			}
		}
	}
	if bulleted {
		for _, p := range composerStatusBulletPrefixes {
			if hasPrefixFoldASCII(trimmed, p) {
				return true
			}
		}
	}
	return false
}

func hasBusyScreenText(line string) bool {
	for _, busy := range busyScreenText {
		if containsFoldASCII(line, busy) {
			return true
		}
	}
	return false
}

func hasDialogFooterText(line string) bool {
	for _, text := range dialogFooterText {
		if containsFoldASCII(line, text) {
			return true
		}
	}
	return false
}

// workflowProgressRe matches Claude Code's bottom workflow progress row
// rendered below the input box border, e.g. "○ my-workflow 1/3 · 17m17s".
var workflowProgressRe = regexp.MustCompile(`^[○◐◑◒◓⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏]\s+\S.*\s\d+/\d+\s*·\s*\d+[hms]`)

// workflowBannerRe matches anchored CLI workflow/background live status banners
// (optionally prefixed by a live spinner/status glyph, never assistant prose
// bullets or mid-sentence mentions).
var workflowBannerRe = []*regexp.Regexp{
	regexp.MustCompile(`(?i)^(?:[*✳✢✻✽✶·○◐◑◒◓⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏]\s+)?waiting\s+for\s+\d+\s+(?:dynamic\s+workflows?|workflows?|background\s+(?:tasks?|agents?|shells?|commands?)|agents?|subagents?|tasks?)\s+to\s+finish(?:\s*[.…]+|\s*\([^)]*\)|\s*·.*)?$`),
	regexp.MustCompile(`(?i)^(?:[*✳✢✻✽✶·○◐◑◒◓⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏]\s+)?\d+\s+(?:background\s+)?(?:agents?|subagents?|tasks?|shells?|commands?|workflows?|dynamic\s+workflows?)\s+running\s+in\s+the\s+background(?:\s*[.…]+|\s*\([^)]*\)|\s*·.*)?$`),
	regexp.MustCompile(`(?i)^[*✳✢✻✽✶·○◐◑◒◓⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏]\s+\d+\s+dynamic\s+workflows?(?:\s+(?:running|active|in\s+progress))?(?:\s*[.…]+|\s*\([^)]*\)|\s*·.*)?$`),
	regexp.MustCompile(`(?i)^\d+\s+dynamic\s+workflows?\s+(?:running|active|in\s+progress)(?:\s*[.…]+|\s*\([^)]*\)|\s*·.*)?$`),
}

func isInterruptBanner(line string) bool {
	for _, text := range runningScreenText {
		if containsFoldASCII(line, text) {
			return true
		}
	}
	return false
}

func isWorkflowBanner(line string) bool {
	row := strings.TrimSpace(line)
	if row == "" {
		return false
	}
	if !containsFoldASCII(row, "waiting") && !containsFoldASCII(row, "background") && !containsFoldASCII(row, "workflow") {
		return false
	}
	for _, re := range workflowBannerRe {
		if re.MatchString(row) {
			return true
		}
	}
	return false
}

func isWorkflowProgressRow(line string) bool {
	row := strings.TrimSpace(line)
	if strings.IndexByte(row, '/') < 0 || !strings.Contains(row, "·") {
		return false
	}
	return workflowProgressRe.MatchString(row)
}

// ComposerRunning recognises live running/waiting indicators around the current
// Claude/Codex input box — both in the live status band immediately above the
// input box top border (or prompt) and in status/footer rows strictly below the
// closing input box border. Earlier turns, arbitrary assistant prose above the
// status band, and text inside the user's own input draft box never match; a
// dialog still takes precedence.
func ComposerRunning(engine string, lines []string, y int) bool {
	return composerBannerScan(engine, lines, y, true)
}

// ComposerWorkflowBanner recognises anchored live workflow or background-task
// banners in the status band immediately above the input box or in the footer
// strictly below its closing border, excluding generic turn-spinner interrupt
// text ("esc to interrupt" / "ctrl+c to interrupt") and assistant prose.
func ComposerWorkflowBanner(engine string, lines []string, y int) bool {
	return composerBannerScan(engine, lines, y, false)
}

func composerBannerScan(engine string, lines []string, y int, includeInterrupt bool) bool {
	if engine != "claude" && engine != "codex" {
		return false
	}
	if DialogShown(engine, lines) || (engine == "claude" && claudePermissionShown(lines)) {
		return false
	}
	marks := promptMarks(engine)
	prompt := -1
	if ComposerAtPrompt(engine, lines, y) {
		prompt = y
	} else {
		prompt = lastPromptRow(marks, lines)
		if prompt < 0 || (y >= 0 && y < prompt) {
			return false
		}
	}
	// Restrict above-prompt banner scanning to the live status band immediately
	// adjacent to the input box top border (or prompt when borderless): up to 2
	// non-blank rows, allowing at most 1 blank row gap, never reaching arbitrary
	// assistant prose above.
	bandStart := prompt - 1
	if bandStart >= 0 && isTopBoxBorder(lines[bandStart]) {
		bandStart--
	}
	nonBlank, blanks := 0, 0
	for i := bandStart; i >= 0 && nonBlank < 2; i-- {
		if promptRow(marks, lines[i]) || isBoxBorder(lines[i]) || isTopBoxBorder(lines[i]) {
			break
		}
		if strings.TrimSpace(lines[i]) == "" {
			blanks++
			if blanks > 1 {
				break
			}
			continue
		}
		nonBlank++
		if isWorkflowBanner(lines[i]) || (includeInterrupt && isInterruptBanner(lines[i])) {
			return true
		}
	}
	// Scan status/footer rows strictly below the closing input box border so
	// text inside the user's own input draft box is never matched.
	footerStart := -1
	for i := prompt + 1; i < len(lines); i++ {
		if isBoxBorder(lines[i]) {
			footerStart = i + 1
			break
		}
	}
	if footerStart >= 0 {
		for i := footerStart; i < len(lines); i++ {
			if isWorkflowBanner(lines[i]) || isWorkflowProgressRow(lines[i]) || (includeInterrupt && isInterruptBanner(lines[i])) {
				return true
			}
		}
	}
	return false
}

// ComposerBusy reports active-turn or dialog-footer indicators around the live
// Claude/Codex input box that composerBannerScan's 2-row / boxed-footer window
// can miss:
//   - upward from the live prompt row to the previous prompt row (or top of
//     screen) for interrupt banners ("esc to interrupt", "ctrl+c to interrupt")
//     and dialog footer indicators ("enter to confirm", "esc to cancel");
//   - downward across all footer rows below the input box (including borderless
//     Codex prompts after borderlessCodexDraftEnd or prompt+1) for interrupt
//     banners, workflow banners, and workflow progress rows.
//
// Text inside a bounded input box and rows above the previous prompt row are
// excluded.
func ComposerBusy(engine string, lines []string) bool {
	if engine != "claude" && engine != "codex" {
		return false
	}
	marks := promptMarks(engine)
	prompt := lastPromptRow(marks, lines)
	if prompt < 0 {
		return false
	}
	for i := prompt - 1; i >= 0; i-- {
		if promptRow(marks, lines[i]) {
			break
		}
		if isInterruptBanner(lines[i]) || hasDialogFooterText(lines[i]) {
			return true
		}
	}
	footerStart := -1
	if end := boxedDraftEnd(engine, lines, prompt); end >= 0 {
		footerStart = end + 1
	} else {
		for i := prompt + 1; i < len(lines); i++ {
			if isBoxBorder(lines[i]) {
				footerStart = i + 1
				break
			}
		}
		if footerStart < 0 && engine == "codex" {
			if end := borderlessCodexDraftEnd(lines, prompt); end >= 0 {
				footerStart = end
			} else {
				footerStart = prompt + 1
			}
		}
	}
	if footerStart >= 0 {
		for i := footerStart; i < len(lines); i++ {
			if isInterruptBanner(lines[i]) || isWorkflowBanner(lines[i]) || isWorkflowProgressRow(lines[i]) {
				return true
			}
		}
	}
	return false
}

// HasPromptRow reports whether lines contains a recognised prompt row for engine.
func HasPromptRow(engine string, lines []string) bool {
	return lastPromptRow(promptMarks(engine), lines) >= 0
}

// DialogShown reports a dialog of an agent CLI of engine waiting for a choice
// on screen: its wording, or a highlighted numbered entry ("❯ 1. Yes",
// "● 1. Allow once"). An Enter, a digit or a shortcut letter typed now
// answers it (D69). Only rows below the last row of the input box count: a
// dialog takes the box's place, while the Agent's own answer ("Do you want
// to …", a numbered list) stays above it (BG43-01). When no prompt row is
// visible (evicted/wrapped replay), bare "do you want to" prose alone is not
// treated as a dialog without a selection choice row or explicit footer hint.
func DialogShown(engine string, lines []string) bool {
	prompt := lastPromptRow(promptMarks(engine), lines)
	if prompt < 0 {
		for _, line := range lines {
			for _, text := range dialogFooterText {
				if containsFoldASCII(line, text) {
					return true
				}
			}
			if isSelectionChoiceRow(line) {
				return true
			}
		}
		return false
	}
	from := prompt + 1
	if end := boxedDraftEnd(engine, lines, prompt); end >= 0 {
		from = end + 1
	} else if engine == "codex" {
		if end := borderlessCodexDraftEnd(lines, prompt); end >= 0 {
			from = end
		}
	}
	for _, line := range lines[from:] {
		for _, text := range dialogScreenText {
			if containsFoldASCII(line, text) {
				return true
			}
		}
		if isSelectionChoiceRow(line) {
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
	trimmed := strings.TrimLeft(line, " │┃")
	r, size := utf8.DecodeRuneInString(trimmed)
	return size > 0 && strings.ContainsRune(marks, r) && !numberedChoice(trimmed[size:])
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

// ComposerInputOpen reports that the input box of a CLI without hooks is open
// and holds the cursor — empty or with an active draft — with no dialog or
// running turn on screen. Used for paste-only (submit=false) appends into a
// draft; complete submits still require ComposerIdle.
func ComposerInputOpen(kind string, lines []string, y int) bool {
	if kind != "gemini" || ComposerBlocked(kind, lines) || DialogShown("other", lines) {
		return false
	}
	text, at, ok := geminiInput(lines)
	if !ok || at <= 0 || !isGeminiTopEdge(lines[at-1]) {
		return false
	}
	end := geminiBoxEnd(lines, at)
	if end >= len(lines) || y < at || y >= end {
		return false
	}
	if strings.HasPrefix(text, "press 'i' for insert mode") {
		return false
	}
	return true
}

// ModelSwitchPromptKind classifies a Claude Code `/model <id>` confirmation
// prompt currently shown at the bottom of the PTY screen.
type ModelSwitchPromptKind int

const (
	ModelSwitchPromptNone ModelSwitchPromptKind = iota
	// ModelSwitchPromptConfirmCache is Claude Code's cache-invalidation prompt
	// ("Switch model?" / "Yes, switch to <model>" focused / "No, go back"),
	// safe to confirm with Enter after an explicit user-initiated model switch.
	ModelSwitchPromptConfirmCache
	// ModelSwitchPromptConfirmCacheYN is Claude Code's screen-reader mode
	// cache-invalidation prompt ("y. Yes, switch to <model>" / "n. No, go back"
	// / "Enter y/n:"), confirmed with "y\r".
	ModelSwitchPromptConfirmCacheYN
	// ModelSwitchPromptHookAsk is a PreModelSwitch hook explicitly asking for
	// user confirmation; never bypassed automatically.
	ModelSwitchPromptHookAsk
	// ModelSwitchPromptConsent is a usage-credits / billing consent prompt;
	// never confirmed automatically.
	ModelSwitchPromptConsent
)

const (
	nbspRune        = rune(0x00a0)
	dialogTrimChars = " \t" + string(nbspRune) + "│┃"
)

func normalizeDialogLine(line string) string {
	return strings.Join(strings.Fields(strings.Trim(line, dialogTrimChars)), " ")
}

func isModelSwitchReceipt(norm string) bool {
	return containsFoldASCII(norm, "set model to") || containsFoldASCII(norm, "kept model")
}

func hasModelSwitchCacheNotice(text string) bool {
	return containsFoldASCII(text, "cached for the current") ||
		containsFoldASCII(text, "slower and use more tokens") ||
		containsFoldASCII(text, "full history gets re-read")
}

func hasModelSwitchConfirmFooter(text string) bool {
	return containsFoldASCII(text, "enter to confirm") ||
		containsFoldASCII(text, "esc to cancel") ||
		containsFoldASCII(text, "not answered yet") ||
		containsFoldASCII(text, "enter y/n:")
}

func hasYNChoice(norm string, key byte, phrase string) bool {
	rest := norm
	if r, size := utf8.DecodeRuneInString(rest); size > 0 && (strings.ContainsRune(selectionMarks, r) || r == '>') {
		rest = strings.TrimSpace(rest[size:])
	}
	prefix := string([]byte{key, '.', ' '}) + phrase
	return len(rest) >= len(prefix) && equalFoldASCII(rest[:len(prefix)], prefix)
}

func hasClaudeUnnumberedSelectionRow(line string) bool {
	trimmed := strings.TrimLeft(line, dialogTrimChars)
	r, size := utf8.DecodeRuneInString(trimmed)
	if size == 0 || (r != '❯' && r != '>') {
		return false
	}
	rest := trimmed[size:]
	if rest == "" {
		return false
	}
	nr, _ := utf8.DecodeRuneInString(rest)
	if nr != ' ' && nr != '\t' && nr != nbspRune {
		return false
	}
	rest = strings.TrimSpace(rest)
	return rest != "" && !numberedChoice(rest)
}

func isClaudePermissionWording(text string) bool {
	return containsFoldASCII(text, "do you want to") ||
		containsFoldASCII(text, "allow execution") ||
		containsFoldASCII(text, "allow once")
}

// activeHidesPromptComposerBox validates that the rows between lastChoiceIdx
// and a hidesPrompt:false composer box starting at promptIdx-1 contain only
// blank lines and strict dialog footer lines (with an explicit confirmation
// footer), and that the composer box itself is empty with no later prompt rows.
func activeHidesPromptComposerBox(lines []string, lastChoiceIdx, promptIdx int) bool {
	if lastChoiceIdx < 0 || promptIdx <= lastChoiceIdx+1 || !isTopBoxBorder(lines[promptIdx-1]) {
		return false
	}
	boxStart := promptIdx - 1
	var footerParts []string
	for k := lastChoiceIdx + 1; k < boxStart; k++ {
		raw := lines[k]
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		norm := normalizeDialogLine(raw)
		if isModelSwitchReceipt(norm) || isClaudeTranscriptRow(raw, trimmed) ||
			isInterruptBanner(trimmed) || isComposerStatusRow(trimmed) ||
			isTopBoxBorder(raw) || isBoxBorder(raw) || isDashedBorder(raw) ||
			promptRow("❯>", strings.TrimLeft(raw, dialogTrimChars)) {
			return false
		}
		if !isDialogFooterContinuation(norm) && !containsFoldASCII(norm, "enter y/n:") {
			return false
		}
		footerParts = append(footerParts, norm)
	}
	joinedFooter := strings.Join(footerParts, " ")
	if len(footerParts) == 0 || len(footerParts) > 3 ||
		isModelSwitchReceipt(joinedFooter) || isInterruptBanner(joinedFooter) ||
		!hasModelSwitchConfirmFooter(joinedFooter) {
		return false
	}
	boxSlice := lines[boxStart:]
	if lastPromptRow("❯", boxSlice) != 1 || !ClaudeInputBoxEmptyWithDim(boxSlice, nil) {
		return false
	}
	closeIdx := boxedDraftEnd("claude", boxSlice, 1)
	if closeIdx < 0 {
		return false
	}
	return !hasInvalidComposerBoxTail(boxSlice[closeIdx+1:])
}

func parseNumberedConsentOptionBlock(lines []string, minStart, optEnd int) (optStart int, options []string, ok bool) {
	if optEnd < 1 || optEnd >= len(lines) {
		return 0, nil, false
	}
	type numberedEntry struct {
		num    int
		marked bool
		label  string
		start  int
	}
	floor := max(minStart, optEnd-14)
	var entries []numberedEntry
	var cont []string
	for k := optEnd; k >= floor; k-- {
		raw := lines[k]
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || isBoxBorder(raw) || isTopBoxBorder(raw) || isDashedDivider(trimmed) || isClaudeTranscriptRow(raw, trimmed) {
			break
		}
		norm := normalizeDialogLine(raw)
		marked := hasLeadingSelectionMark(raw)
		rest := norm
		if marked {
			if _, size := utf8.DecodeRuneInString(rest); size > 0 {
				rest = strings.TrimSpace(rest[size:])
			}
		}
		if numberedChoice(rest) {
			dot := strings.IndexAny(rest, ".)")
			if dot <= 0 || dot > 9 {
				break
			}
			n := 0
			for d := 0; d < dot; d++ {
				if rest[d] < '0' || rest[d] > '9' {
					n = -1
					break
				}
				n = n*10 + int(rest[d]-'0')
			}
			if n < 0 {
				break
			}
			label := strings.TrimSpace(rest[dot+1:])
			for i := len(cont) - 1; i >= 0; i-- {
				label += " " + cont[i]
			}
			cont = nil
			entries = append(entries, numberedEntry{num: n, marked: marked, label: label, start: k})
			continue
		}
		if strings.HasPrefix(raw, "     ") {
			cont = append(cont, trimmed)
			continue
		}
		break
	}
	if len(entries) < 2 || len(cont) > 0 {
		return 0, nil, false
	}
	slices.Reverse(entries)
	anyMarked := false
	for i, e := range entries {
		if i > 0 && e.num != entries[i-1].num+1 {
			return 0, nil, false
		}
		anyMarked = anyMarked || e.marked
		options = append(options, e.label)
	}
	if !anyMarked {
		return 0, nil, false
	}
	return entries[0].start, options, true
}

func claudeUsageCreditsConsent(lines []string, winStart, lastNonBlank int) bool {
	if menu, ok := ClaudeDialogMenu(lines); ok {
		dialogText := menu.Prompt + " " + menu.Detail + " " + strings.Join(menu.Options, " ")
		if isClaudePermissionWording(dialogText) {
			return false
		}
		if containsFoldASCII(dialogText, "usage credits") {
			return true
		}
		if !containsFoldASCII(menu.Prompt, "switch") {
			return false
		}
	}

	// Locate a hidesPrompt:false composer box below the dialog (ignoring any
	// earlier composer box that has dialog rows below its closing border).
	boxStart := -1
	for i := lastNonBlank; i >= winStart; i-- {
		if isTopBoxBorder(lines[i]) && i+1 <= lastNonBlank && promptRow("❯>", strings.TrimLeft(lines[i+1], dialogTrimChars)) {
			end := boxedDraftEnd("claude", lines, i+1)
			hasDialogBelow := false
			if end >= 0 {
				for k := end + 1; k <= lastNonBlank; k++ {
					norm := normalizeDialogLine(lines[k])
					if isDialogFooterLine(norm) || hasClaudeUnnumberedSelectionRow(lines[k]) || isSelectionChoiceRow(lines[k]) {
						hasDialogBelow = true
						break
					}
				}
			}
			if !hasDialogBelow {
				boxStart = i
			}
			break
		}
	}

	footerLimit := lastNonBlank
	if boxStart >= 0 {
		boxSlice := lines[boxStart:]
		if lastPromptRow("❯", boxSlice) != 1 || !ClaudeInputBoxEmptyWithDim(boxSlice, nil) {
			return false
		}
		closeIdx := boxedDraftEnd("claude", boxSlice, 1)
		if closeIdx < 0 || hasInvalidComposerBoxTail(boxSlice[closeIdx+1:]) {
			return false
		}
		footerLimit = boxStart - 1
	}
	if footerLimit < winStart+1 {
		return false
	}

	// Locate a contiguous strict dialog footer block immediately above the
	// composer box (or at the bottom of the screen).
	footerStart := -1
	var footerParts []string
	for i := footerLimit; i >= max(winStart, footerLimit-5); i-- {
		raw := lines[i]
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			if footerStart >= 0 {
				break
			}
			continue
		}
		if hasClaudeUnnumberedSelectionRow(raw) || isSelectionChoiceRow(raw) {
			break
		}
		norm := normalizeDialogLine(raw)
		if isModelSwitchReceipt(norm) || isClaudeTranscriptRow(raw, trimmed) ||
			isInterruptBanner(trimmed) || isComposerStatusRow(trimmed) ||
			isTopBoxBorder(raw) || isBoxBorder(raw) || isDashedBorder(raw) {
			break
		}
		if !isDialogFooterContinuation(norm) && !containsFoldASCII(norm, "enter y/n:") {
			if footerStart < 0 && boxStart < 0 && isClaudeBottomStatusRow(trimmed) {
				footerLimit = i - 1
				continue
			}
			break
		}
		if len(footerParts) >= 3 {
			break
		}
		footerParts = append([]string{norm}, footerParts...)
		footerStart = i
	}
	hasExplicitFooter := footerStart >= 0 && hasModelSwitchConfirmFooter(strings.Join(footerParts, " "))
	if boxStart >= 0 && !hasExplicitFooter {
		return false
	}

	optEnd := footerLimit
	if hasExplicitFooter {
		optEnd = footerStart - 1
	}
	for optEnd >= winStart && strings.TrimSpace(lines[optEnd]) == "" {
		optEnd--
	}
	if optEnd < winStart+1 {
		return false
	}

	optStart, _, options, ok := parseUnnumberedOptionBlock(lines, winStart, optEnd)
	if !ok {
		optStart, options, ok = parseNumberedConsentOptionBlock(lines, winStart, optEnd)
	}
	if !ok {
		return false
	}

	var tailParts []string
	for i := optStart; i <= lastNonBlank; i++ {
		trimmed := strings.TrimSpace(lines[i])
		if isInterruptBanner(trimmed) || isComposerStatusRow(trimmed) || isClaudeTranscriptRow(lines[i], trimmed) {
			return false
		}
		if norm := normalizeDialogLine(lines[i]); norm != "" {
			if isModelSwitchReceipt(norm) {
				return false
			}
			tailParts = append(tailParts, norm)
		}
	}
	joinedTail := strings.Join(tailParts, " ")
	if isModelSwitchReceipt(joinedTail) || isInterruptBanner(joinedTail) {
		return false
	}

	// Collect the explicit consent dialog heading directly above optStart,
	// stopping at any border, divider, transcript row, or prompt row.
	maxBlanks := 0
	if hasExplicitFooter {
		maxBlanks = 2
	}
	var headingLines []string
	blanks := 0
	for k := optStart - 1; k >= max(winStart, optStart-10); k-- {
		raw := lines[k]
		trimmed := strings.TrimSpace(strings.TrimLeft(raw, " │┃"))
		if trimmed == "" {
			blanks++
			if (len(headingLines) == 0 && blanks > 1) || (len(headingLines) > 0 && blanks > maxBlanks) {
				break
			}
			continue
		}
		norm := normalizeDialogLine(raw)
		if isDashedDivider(trimmed) || isBoxBorder(raw) || isTopBoxBorder(raw) ||
			isClaudeTranscriptRow(raw, trimmed) || promptRow("❯>", strings.TrimLeft(raw, dialogTrimChars)) ||
			isSelectionChoiceRow(raw) || isDialogFooterLine(norm) {
			break
		}
		if isModelSwitchReceipt(norm) {
			return false
		}
		headingLines = append([]string{norm}, headingLines...)
	}
	if len(headingLines) == 0 {
		return false
	}
	headingText := strings.Join(headingLines, " ")
	optionsText := strings.Join(options, " ")
	if isClaudePermissionWording(headingText) || isClaudePermissionWording(optionsText) {
		return false
	}
	hasCredits := containsFoldASCII(headingText, "usage credits") || containsFoldASCII(optionsText, "usage credits")
	if !hasCredits {
		return false
	}
	hasSwitchHeading := containsFoldASCII(headingText, "switch to ") ||
		containsFoldASCII(headingText, "switch model?") ||
		containsFoldASCII(headingText, "switch models?")
	if hasExplicitFooter {
		return hasSwitchHeading || containsFoldASCII(headingText, "usage credits")
	}
	return hasSwitchHeading
}

func leadingDialogIndent(raw string) int {
	n := 0
	for i := 0; i < len(raw); {
		r, size := utf8.DecodeRuneInString(raw[i:])
		if r != ' ' && r != nbspRune {
			break
		}
		n++
		i += size
	}
	return n
}

// ClaudeModelSwitchPrompt inspects the active bottom dialog on a Claude Code
// screen to distinguish the cache re-read confirmation dialog from hook asks,
// billing consent dialogs, generic permission prompts, and stale scrollback.
func ClaudeModelSwitchPrompt(lines []string) ModelSwitchPromptKind {
	// Find the last non-blank row and scan only the active bottom dialog window.
	lastNonBlank := -1
	for i := len(lines) - 1; i >= 0; i-- {
		if strings.TrimSpace(lines[i]) != "" {
			lastNonBlank = i
			break
		}
	}
	if lastNonBlank < 0 {
		return ModelSwitchPromptNone
	}
	winStart := max(0, lastNonBlank-30)

	// Locate the last "Switch model?" heading inside the bottom window.
	titleIdx := -1
	for i := lastNonBlank; i >= winStart; i-- {
		if containsFoldASCII(normalizeDialogLine(lines[i]), "switch model?") {
			titleIdx = i
			break
		}
	}
	if titleIdx < 0 {
		// Check for Claude Code's usage-credits consent dialog when switching to
		// an overage/credits-gated model (including Kxn hideIndexes:true menus
		// and Ph.drops() "Not answered yet" footers).
		if claudeUsageCreditsConsent(lines, winStart, lastNonBlank) {
			return ModelSwitchPromptConsent
		}
		return ModelSwitchPromptNone
	}

	// Any model-switch receipt after titleIdx means the dialog was already
	// answered and is now stale scrollback.
	var tailParts []string
	for i := titleIdx + 1; i <= lastNonBlank; i++ {
		if norm := normalizeDialogLine(lines[i]); norm != "" {
			if isModelSwitchReceipt(norm) {
				return ModelSwitchPromptNone
			}
			tailParts = append(tailParts, norm)
		}
	}
	if isModelSwitchReceipt(strings.Join(tailParts, " ")) {
		return ModelSwitchPromptNone
	}

	// Only inspect lines from the dialog heading down to the bottom of the screen
	// (stopping at an active hidesPrompt:false composer box below the footer).
	var hasYes, yesFocused, hasNo, noFocused bool
	var hasYNYes, hasYNNo, hasYNPrompt bool
	var hasHookAsk, hasCredits, hasCacheNotice, hasConfirmFooter bool
	var dialogParts []string
	lastChoiceIdx := -1
	choicesClosed := false
	hasNumberedChoice := false
	promptBelowIdx := -1
	for i := titleIdx; i <= lastNonBlank; i++ {
		line := lines[i]
		trimmed := strings.TrimSpace(line)
		norm := normalizeDialogLine(line)
		// If a prompt row appears below the choices (or inside a composer box),
		// stop collecting dialog body and validate the hidesPrompt:false footer
		// and empty composer box below.
		if i > titleIdx && promptRow("❯>", strings.TrimLeft(line, dialogTrimChars)) &&
			(isTopBoxBorder(lines[i-1]) || (hasYes && hasNo) || (hasYNYes && hasYNNo) ||
				(lastChoiceIdx >= 0 && choicesClosed) || hasNumberedChoice) {
			promptBelowIdx = i
			break
		}
		if i > titleIdx && (isClaudeTranscriptRow(line, trimmed) ||
			isInterruptBanner(trimmed) ||
			isComposerStatusRow(trimmed)) {
			return ModelSwitchPromptNone
		}
		if isClaudePermissionWording(norm) {
			return ModelSwitchPromptNone
		}
		if containsFoldASCII(norm, "premodelswitch") {
			hasHookAsk = true
		}
		if containsFoldASCII(norm, "usage credits") {
			hasCredits = true
		}
		if hasModelSwitchCacheNotice(norm) {
			hasCacheNotice = true
		}
		if hasModelSwitchConfirmFooter(norm) {
			hasConfirmFooter = true
		}
		if containsFoldASCII(norm, "enter y/n:") {
			hasYNPrompt = true
			hasConfirmFooter = true
		}
		isChoice := false
		if hasYNChoice(norm, 'y', "yes, switch to") {
			hasYNYes = true
			isChoice = true
		}
		if hasYNChoice(norm, 'n', "no, go back") {
			hasYNNo = true
			isChoice = true
		}
		if containsFoldASCII(norm, "yes, switch to") {
			hasYes = true
			isChoice = true
			if hasLeadingSelectionMark(line) {
				yesFocused = true
			}
		}
		if containsFoldASCII(norm, "no, go back") {
			hasNo = true
			isChoice = true
			if hasLeadingSelectionMark(line) {
				noFocused = true
			}
		}
		if !isChoice && !choicesClosed && !(hasYes && hasNo) && !(hasYNYes && hasYNNo) &&
			(isSelectionChoiceRow(line) || claudeMenuOption.MatchString(trimmed)) {
			isChoice = true
		}
		if isChoice {
			if isSelectionChoiceRow(line) || claudeMenuOption.MatchString(trimmed) {
				hasNumberedChoice = true
			}
			lastChoiceIdx = i
			choicesClosed = false
		} else if lastChoiceIdx == i-1 && !choicesClosed && norm != "" && strings.HasPrefix(line, "     ") &&
			!isDialogFooterContinuation(norm) && !containsFoldASCII(norm, "enter y/n:") {
			lastChoiceIdx = i
		} else if lastChoiceIdx >= 0 && trimmed != "" {
			choicesClosed = true
		}
		if norm != "" && !isTopBoxBorder(line) && !isBoxBorder(line) {
			dialogParts = append(dialogParts, norm)
		}
	}
	if promptBelowIdx >= 0 {
		if lastChoiceIdx < 0 || !activeHidesPromptComposerBox(lines, lastChoiceIdx, promptBelowIdx) {
			if claudeUsageCreditsConsent(lines, titleIdx, lastNonBlank) {
				return ModelSwitchPromptConsent
			}
			return ModelSwitchPromptNone
		}
	}
	joined := strings.Join(dialogParts, " ")
	if isClaudePermissionWording(joined) || isInterruptBanner(joined) {
		return ModelSwitchPromptNone
	}
	if containsFoldASCII(joined, "premodelswitch") {
		hasHookAsk = true
	}
	if containsFoldASCII(joined, "usage credits") {
		hasCredits = true
	}
	if hasModelSwitchCacheNotice(joined) {
		hasCacheNotice = true
	}
	if hasModelSwitchConfirmFooter(joined) {
		hasConfirmFooter = true
	}
	if containsFoldASCII(joined, "enter y/n:") {
		hasYNPrompt = true
		hasConfirmFooter = true
	}
	if hasCredits && ((hasYes && hasNo) || (hasYNYes && hasYNNo && hasYNPrompt) || claudeUsageCreditsConsent(lines, titleIdx, lastNonBlank)) {
		return ModelSwitchPromptConsent
	}
	if hasHookAsk && (hasYes || hasNo) {
		return ModelSwitchPromptHookAsk
	}
	if hasYNYes && hasYNNo && hasYNPrompt && !noFocused {
		return ModelSwitchPromptConfirmCacheYN
	}
	if hasYes && hasNo && yesFocused && !noFocused && (hasCacheNotice || hasConfirmFooter) {
		return ModelSwitchPromptConfirmCache
	}
	return ModelSwitchPromptNone
}

func hasLeadingSelectionMark(line string) bool {
	trimmed := strings.TrimLeft(line, dialogTrimChars)
	r, size := utf8.DecodeRuneInString(trimmed)
	if size == 0 {
		return false
	}
	if strings.ContainsRune(selectionMarks, r) {
		return true
	}
	if r == '>' {
		rest := trimmed[size:]
		if rest == "" {
			return false
		}
		nr, _ := utf8.DecodeRuneInString(rest)
		return nr == ' ' || nr == '\t' || nr == nbspRune || (nr >= '0' && nr <= '9')
	}
	return false
}

func isGeminiTopEdge(line string) bool {
	row := strings.TrimSpace(line)
	return strings.HasPrefix(row, "▄") || strings.HasPrefix(row, "╭") || strings.HasPrefix(row, "─")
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
		for _, dialog := range geminiDialogText {
			if containsFoldASCII(line, dialog) {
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
	raw := ""
	for i, line := range lines {
		if hasBusyScreenText(line) {
			return "", -1, false
		}
		for _, dialog := range geminiDialogText {
			if containsFoldASCII(line, dialog) {
				return "", -1, false
			}
		}
		// The prompt is at most one space in from the box's edge; a draft's
		// further rows are indented by three, so a "> " quoted in the draft
		// is not taken for a new input line.
		rest := strings.TrimLeft(line, "│┃")
		rest = strings.TrimPrefix(rest, " ")
		if strings.HasPrefix(rest, "> ") || strings.HasPrefix(rest, "* ") {
			raw, at = rest[2:], i
		}
	}
	if at < 0 {
		return "", -1, false
	}
	return strings.ToLower(strings.TrimSpace(strings.TrimRight(raw, " │┃"))), at, true
}

// numberedChoice reports a menu entry such as "❯ 1. Yes".
func numberedChoice(rest string) bool {
	i := 0
	for i < len(rest) && rest[i] == ' ' {
		i++
	}
	start := i
	for i < len(rest) && rest[i] >= '0' && rest[i] <= '9' {
		i++
	}
	return i > start && i < len(rest) && (rest[i] == '.' || rest[i] == ')')
}

func runeVisualWidth(r rune) int {
	if r < 0x80 {
		if r < 0x20 || r == 0x7f {
			return 0
		}
		return 1
	}
	if unicode.Is(unicode.Mn, r) || unicode.Is(unicode.Me, r) || unicode.Is(unicode.Cf, r) {
		return 0
	}
	if (r >= 0x1100 && r <= 0x115f) ||
		r == 0x2329 || r == 0x232a ||
		(r >= 0x2e80 && r <= 0xa4cf && r != 0x303f) ||
		(r >= 0xac00 && r <= 0xd7a3) ||
		(r >= 0xf900 && r <= 0xfaff) ||
		(r >= 0xfe10 && r <= 0xfe19) ||
		(r >= 0xfe30 && r <= 0xfe6f) ||
		(r >= 0xff00 && r <= 0xff60) ||
		(r >= 0xffe0 && r <= 0xffe6) ||
		(r >= 0x1f300 && r <= 0x1faff) ||
		(r >= 0x20000 && r <= 0x3fffd) {
		return 2
	}
	return 1
}

func promptVisualCol(marker rune, line string) int {
	col := 0
	for _, r := range line {
		if r == marker {
			break
		}
		col += runeVisualWidth(r)
	}
	return col
}

// PromptEmptyCursor reports that the cursor stands on the prompt row at or
// before the empty caret column (marker visual col + 2).
func PromptEmptyCursor(engine string, lines []string, x, y int) bool {
	var marker rune
	switch engine {
	case "claude":
		marker = '❯'
	case "codex":
		marker = '›'
	default:
		return false
	}
	if x < 0 || !ComposerAtPrompt(engine, lines, y) {
		return false
	}
	return x <= promptVisualCol(marker, lines[y])+2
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
	return composerDraft(engine, lines, x, y, false, nil)
}

// ComposerDraftFull is ComposerDraft with hidden-cursor and dim-placeholder
// awareness from ptyd.Screen.
func ComposerDraftFull(engine string, lines []string, x, y int, cursorHidden bool, dimRows []int) bool {
	return composerDraft(engine, lines, x, y, cursorHidden, dimRows)
}

func lineVisualWidth(line string) int {
	trimmed := strings.TrimRight(line, " \t")
	w := 0
	for _, r := range trimmed {
		w += runeVisualWidth(r)
	}
	return w
}

// isSoftWrappedDraftRow reports whether a non-indented row at lines[i] can be a
// terminal soft-wrap continuation of lines[i-1] (e.g. a long single-line paste
// wrapping at column 0 in a raw/hosted terminal without gutter indentation).
func isSoftWrappedDraftRow(engine, prevLine, line, row, trimmedPrompt string) bool {
	if trimmedPrompt == "" ||
		(engine == "codex" && isCodexEmptyPlaceholder(trimmedPrompt)) ||
		(engine == "claude" && isClaudeEmptyPlaceholder(trimmedPrompt)) {
		return false
	}
	if isClaudeTranscriptRow(line, row) || strings.HasPrefix(row, "• ") || strings.HasPrefix(row, "● ") {
		return false
	}
	return lineVisualWidth(prevLine) >= 58
}

func composerDraft(engine string, lines []string, x, y int, cursorHidden bool, dimRows []int) bool {
	if cursorHidden {
		return false
	}
	var marker rune
	var markerStr string
	switch engine {
	case "claude":
		marker, markerStr = '❯', "❯"
	case "codex":
		marker, markerStr = '›', "›"
	default:
		return false
	}
	if y < 0 || y >= len(lines) {
		return false
	}
	prompt := lastPromptRow(markerStr, lines)
	if prompt < 0 || y < prompt {
		return false
	}
	_, afterPrompt, _ := strings.Cut(lines[prompt], markerStr)
	sideBordered := engine == "claude" && hasLeadingBoxEdge(lines[prompt])
	trimmedPrompt := claudeBoxRowText(afterPrompt, sideBordered, false)
	if y == prompt {
		col := promptVisualCol(marker, lines[prompt])
		if x <= col+2 {
			return false
		}
		if trimmedPrompt == "" {
			return false
		}
		if slices.Contains(dimRows, prompt) {
			return false
		}
		if engine == "codex" && isCodexEmptyPlaceholder(trimmedPrompt) {
			return false
		}
		if engine == "claude" {
			if _, end, ok := claudeInputBoxBounds(lines); ok {
				if end == prompt+1 {
					if isClaudeEmptyPlaceholder(trimmedPrompt) {
						return false
					}
				} else if ClaudeInputBoxEmptyWithDim(lines, dimRows) {
					return false
				}
			} else if isClaudeEmptyPlaceholder(trimmedPrompt) {
				return false
			}
		}
		return true
	}
	// Continuation rows: indented (or soft-wrapped) non-border/non-footer text,
	// at most 10 rows down.
	if y-prompt > 10 {
		return false
	}
	promptDim := slices.Contains(dimRows, prompt)
	allDim := promptDim || trimmedPrompt == ""
	for i := prompt + 1; i <= y; i++ {
		line := lines[i]
		row := claudeBoxRowText(line, sideBordered, true)
		if row == "" || isBoxBorder(row) || isTopBoxBorder(row) || isDashedBorder(row) ||
			isCodexFooterRow(row) || isComposerStatusRow(row) || isModalOverlayHint(row) ||
			isSelectionChoiceRow(line) ||
			(!isIndentedBoxRow(line) && !isSoftWrappedDraftRow(engine, lines[i-1], line, row, trimmedPrompt)) ||
			(engine == "codex" && isCodexSlashMenuRow(row)) {
			return false
		}
		if !slices.Contains(dimRows, i) {
			allDim = false
		}
	}
	if allDim {
		return false
	}
	if engine == "claude" {
		if _, _, ok := claudeInputBoxBounds(lines); ok {
			if ClaudeInputBoxEmptyWithDim(lines, dimRows) {
				return false
			}
		} else if trimmedPrompt != "" && !promptDim && isClaudeJoinedPlaceholderRows(lines, prompt, y+1, trimmedPrompt, sideBordered) {
			return false
		}
	}
	return true
}

const maxPromptSuggestionRunes = 200

var staticPromptPlaceholderPrefixes = []string{
	`try "`,
	`try “`,
	`try '`,
	`try ‘`,
	"press up to edit queued messages",
	"press up to select a queued message",
	"press enter to edit the selected message",
	"press enter to edit",
	"taking your message back",
	"new task? /clear",
	"/clear to save ",
	"message @",
	"type your message",
	"write a message",
	"ask anything",
	"ask claude",
	"ask codex",
	"? for shortcuts",
	"tab to accept",
	"↵ send",
	"⏎ send",
	"enter to send",
	"esc to cancel",
	"esc to interrupt",
}

var claudeAcceptHintSuffixes = []string{
	"tab to accept · ↵ send",
	"tab to accept · ⏎ send",
	"tab to accept · enter to send",
	"tab to accept",
}

var trailingPromptHints = []string{
	"tab to accept · ↵ send",
	"tab to accept · ⏎ send",
	"tab to accept · enter to send",
	"tab to accept",
	"↵ send",
	"⏎ send",
	"enter to send",
}

func hasTrailingClaudeAcceptHint(s string) bool {
	s = strings.TrimSpace(s)
	for _, hint := range claudeAcceptHintSuffixes {
		if !hasSuffixFoldASCII(s, hint) {
			continue
		}
		prefix := s[:len(s)-len(hint)]
		if prefix == "" {
			return true
		}
		spaces := 0
		for i := len(prefix); i > 0; {
			r, size := utf8.DecodeLastRuneInString(prefix[:i])
			if r != ' ' && r != ' ' {
				break
			}
			spaces++
			i -= size
		}
		if spaces >= 2 {
			return true
		}
	}
	return false
}

func claudeBoxHasAcceptHint(lines []string, prompt, end int, afterPrompt string, sideBordered bool) bool {
	if end == prompt+1 {
		return hasTrailingClaudeAcceptHint(claudeBoxRowText(afterPrompt, sideBordered, false))
	}
	if claudeBoxRowText(afterPrompt, sideBordered, false) == "" {
		return false
	}
	for i := prompt + 1; i < end-1; i++ {
		if claudeBoxRowText(lines[i], sideBordered, true) == "" {
			return false
		}
	}
	return hasTrailingClaudeAcceptHint(claudeBoxRowText(lines[end-1], sideBordered, true))
}

func codexBoxRowCount(lines []string, prompt, end int) int {
	if isBoxBorder(lines[end]) {
		return end - prompt
	}
	rows := 1
	for i := prompt + 1; i < end; i++ {
		if strings.TrimSpace(lines[i]) != "" {
			rows++
		}
	}
	return rows
}

// SuggestionBoxIdleWithoutDim reports that a Claude Code or Codex composer box
// looks idle on an older ptyd whose Screen.DimRows is empty, using read-only
// heuristics strictly for the reply-suggestion endpoint (never used to relax
// ComposerDraft / input-delivery safety):
//  1. Valid single-row box with no dialog and not ComposerBusy where the cursor
//     stands right after the prompt marker ("❯ " / "› "), ahead of any ghost
//     placeholder or suggestion text.
//  2. Valid 1–2 row box with no dialog and not ComposerBusy where Ink/Ratatui
//     hid the VT cursor and parked it outside the input box (cursorY > end,
//     cursorY >= end on borderless Codex footers, or origin (0, 0)).
//  3. Valid idle Claude box whose text ends with Claude Code's trailing
//     "tab to accept" / "tab to accept · ↵ send" / "tab to accept · ⏎ send"
//     ghost-suggestion hint.
func SuggestionBoxIdleWithoutDim(engine string, lines []string, cursorX, cursorY int) bool {
	var (
		marker      rune
		markerStr   string
		prompt, end int
		ok          bool
	)
	switch engine {
	case "claude":
		prompt, end, ok = claudeInputBoxBounds(lines)
		marker, markerStr = '❯', "❯"
	case "codex":
		prompt, end, ok = codexInputBoxBounds(lines)
		marker, markerStr = '›', "›"
	default:
		return false
	}
	if !ok || ComposerBusy(engine, lines) {
		return false
	}
	_, afterPrompt, found := strings.Cut(lines[prompt], markerStr)
	if !found {
		return false
	}
	boxRows := end - prompt
	if engine == "codex" {
		boxRows = codexBoxRowCount(lines, prompt, end)
	}
	if boxRows == 1 && cursorY == prompt && cursorX == promptVisualCol(marker, lines[prompt])+2 {
		return true
	}
	cursorParkedOutside := cursorY > end || (cursorX == 0 && cursorY == 0)
	if engine == "codex" && !isBoxBorder(lines[end]) && cursorY >= end {
		cursorParkedOutside = true
	}
	if boxRows >= 1 && boxRows <= 2 && cursorParkedOutside {
		return true
	}
	if engine == "claude" {
		sideBordered := hasLeadingBoxEdge(lines[prompt])
		return claudeBoxHasAcceptHint(lines, prompt, end, afterPrompt, sideBordered)
	}
	return false
}

// PromptSuggestionFromAcceptHint extracts Claude Code's native ghost prompt
// suggestion without DimRows when the idle composer box explicitly carries
// Claude Code's trailing "tab to accept" hint (Tier 1 fallback on older ptyd
// instances whose Screen.DimRows is nil).
func PromptSuggestionFromAcceptHint(engine string, lines []string) string {
	if engine != "claude" && engine != "" {
		return ""
	}
	prompt, end, ok := claudeInputBoxBounds(lines)
	if !ok || ComposerBusy("claude", lines) {
		return ""
	}
	_, afterPrompt, found := strings.Cut(lines[prompt], "❯")
	if !found {
		return ""
	}
	sideBordered := hasLeadingBoxEdge(lines[prompt])
	if !claudeBoxHasAcceptHint(lines, prompt, end, afterPrompt, sideBordered) {
		return ""
	}
	joined := stripTrailingPromptHint(stripSuggestionRowBorders(afterPrompt, false))
	for i := prompt + 1; i < end; i++ {
		chunk := stripTrailingPromptHint(stripSuggestionRowBorders(lines[i], true))
		if chunk == "" {
			continue
		}
		joined = joinWrappedSuggestion(joined, chunk)
	}
	text := collapseSuggestionWhitespace(joined)
	if text == "" || utf8.RuneCountInString(text) > maxPromptSuggestionRunes {
		return ""
	}
	if isStaticPromptPlaceholder(text) {
		return ""
	}
	return text
}

// PromptSuggestion extracts a dim ghost prompt suggestion from an idle, empty
// Claude Code or Codex input box, returning "" when no dynamic suggestion is
// shown, the box contains a user draft, a turn/dialog is active, or the ghost
// text is a static non-suggestion placeholder.
func PromptSuggestion(engine string, lines []string, dimRows []int) string {
	var (
		resolvedEngine string
		marker         string
		prompt, end    int
		ok             bool
	)
	switch engine {
	case "claude", "":
		if !ClaudeInputBoxEmptyWithDim(lines, dimRows) {
			return ""
		}
		prompt, end, ok = claudeInputBoxBounds(lines)
		resolvedEngine, marker = "claude", "❯"
	case "codex":
		if !CodexInputBoxEmptyWithDim(lines, dimRows) {
			return ""
		}
		prompt, end, ok = codexInputBoxBounds(lines)
		resolvedEngine, marker = "codex", "›"
	default:
		return ""
	}
	if !ok || !slices.Contains(dimRows, prompt) {
		return ""
	}
	if ComposerBusy(resolvedEngine, lines) {
		return ""
	}
	_, afterPrompt, found := strings.Cut(lines[prompt], marker)
	if !found {
		return ""
	}
	joined := stripTrailingPromptHint(stripSuggestionRowBorders(afterPrompt, false))
	for i := prompt + 1; i < end; i++ {
		if !slices.Contains(dimRows, i) {
			continue
		}
		chunk := stripTrailingPromptHint(stripSuggestionRowBorders(lines[i], true))
		if chunk == "" {
			continue
		}
		joined = joinWrappedSuggestion(joined, chunk)
	}
	text := collapseSuggestionWhitespace(joined)
	if text == "" || utf8.RuneCountInString(text) > maxPromptSuggestionRunes {
		return ""
	}
	if isStaticPromptPlaceholder(text) {
		return ""
	}
	return text
}

func stripSuggestionRowBorders(s string, stripLeading bool) string {
	s = strings.TrimSpace(s)
	if stripLeading {
		if strings.HasPrefix(s, "│") {
			s = strings.TrimSpace(strings.TrimPrefix(s, "│"))
		} else if strings.HasPrefix(s, "┃") {
			s = strings.TrimSpace(strings.TrimPrefix(s, "┃"))
		}
	}
	if strings.HasSuffix(s, "│") {
		s = strings.TrimSpace(strings.TrimSuffix(s, "│"))
	} else if strings.HasSuffix(s, "┃") {
		s = strings.TrimSpace(strings.TrimSuffix(s, "┃"))
	}
	return s
}

func hasSuffixFoldASCII(s, lowerSuffix string) bool {
	if len(s) < len(lowerSuffix) {
		return false
	}
	off := len(s) - len(lowerSuffix)
	for i := 0; i < len(lowerSuffix); i++ {
		if toLowerASCII(s[off+i]) != lowerSuffix[i] {
			return false
		}
	}
	return true
}

func stripTrailingPromptHint(s string) string {
	s = strings.TrimSpace(s)
	for s != "" {
		matched := ""
		for _, hint := range trailingPromptHints {
			if hasSuffixFoldASCII(s, hint) {
				matched = hint
				break
			}
		}
		if matched == "" {
			return s
		}
		prefix := s[:len(s)-len(matched)]
		if prefix == "" {
			return ""
		}
		spaces := 0
		i := len(prefix)
		for i > 0 {
			r, size := utf8.DecodeLastRuneInString(prefix[:i])
			if r != ' ' && r != ' ' {
				break
			}
			spaces++
			i -= size
		}
		if spaces < 2 {
			return s
		}
		s = strings.TrimSpace(prefix[:i])
	}
	return ""
}

func joinWrappedSuggestion(prev, next string) string {
	if prev == "" {
		return next
	}
	if next == "" {
		return prev
	}
	lastRune, _ := utf8.DecodeLastRuneInString(prev)
	firstRune, _ := utf8.DecodeRuneInString(next)
	if lastRune == '-' || lastRune == '/' || runeVisualWidth(lastRune) == 2 || runeVisualWidth(firstRune) == 2 {
		return prev + next
	}
	return prev + " " + next
}

func collapseSuggestionWhitespace(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	inSpace := false
	for _, r := range strings.TrimSpace(s) {
		if unicode.IsSpace(r) {
			if !inSpace {
				b.WriteByte(' ')
				inSpace = true
			}
			continue
		}
		b.WriteRune(r)
		inSpace = false
	}
	return b.String()
}

func isStaticPromptPlaceholder(text string) bool {
	if isCodexEmptyPlaceholder(text) || isClaudeEmptyPlaceholder(text) {
		return true
	}
	for _, prefix := range staticPromptPlaceholderPrefixes {
		if hasPrefixFoldASCII(text, prefix) {
			return true
		}
	}
	return false
}
