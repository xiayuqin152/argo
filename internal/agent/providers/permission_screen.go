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

// ClaudeMenu is the parsed question and choices of an active Claude Code
// terminal dialog (Yes/No confirmation, tool permission, unnumbered
// hideIndexes:true choice menu, or promptless choice menu).
type ClaudeMenu struct {
	Prompt         string   `json:"prompt,omitempty"`
	Detail         string   `json:"detail,omitempty"`
	Warning        string   `json:"warning,omitempty"`
	HiddenLines    int      `json:"hiddenLines,omitempty"`
	Options        []string `json:"options"`
	Highlighted    int      `json:"highlighted"`
	Numbered       bool     `json:"numbered"`
	NotAnsweredYet bool     `json:"notAnsweredYet,omitempty"`
	NeedsDownArrow bool     `json:"needsDownArrow,omitempty"`
	Fingerprint    string   `json:"fingerprint"`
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

type menuFooterInfo struct {
	active         bool
	hasFooter      bool
	hiddenLines    int
	notAnsweredYet bool
	needsDownArrow bool
}

func isDialogFooterLine(norm string) bool {
	return containsFoldASCII(norm, "enter to confirm") ||
		containsFoldASCII(norm, "esc to cancel") ||
		containsFoldASCII(norm, "not answered yet")
}

func isWordRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '-'
}

func hasEscFooterToken(norm string) bool {
	for i := 0; i+3 <= len(norm); i++ {
		if !equalFoldASCII(norm[i:i+3], "esc") {
			continue
		}
		if i > 0 {
			prev, _ := utf8.DecodeLastRuneInString(norm[:i])
			if isWordRune(prev) {
				continue
			}
		}
		rest := norm[i+3:]
		if rest == "" ||
			equalFoldASCII(rest, " to") ||
			hasPrefixFoldASCII(rest, " to cancel") ||
			hasPrefixFoldASCII(rest, " to close") ||
			strings.HasPrefix(rest, " ·") {
			return true
		}
	}
	return false
}

func hasDialogNavArrowToken(norm string) bool {
	if strings.Contains(norm, "↑/↓") || strings.Contains(norm, "↓/↑") {
		return true
	}
	for i := 0; i < len(norm); {
		r, size := utf8.DecodeRuneInString(norm[i:])
		i += size
		if r != '↓' && r != '↑' {
			continue
		}
		rest := strings.TrimLeft(norm[i:], " \t")
		if rest == "" {
			return true
		}
		nr, _ := utf8.DecodeRuneInString(rest)
		if !unicode.IsDigit(nr) {
			return true
		}
	}
	return false
}

func isDialogFooterContinuation(norm string) bool {
	if isInterruptBanner(norm) || isComposerStatusRow(norm) || containsFoldASCII(norm, "tokens") {
		return false
	}
	return isDialogFooterLine(norm) ||
		containsFoldASCII(norm, "wait a second") ||
		containsFoldASCII(norm, "then press again") ||
		containsFoldASCII(norm, "after a second") ||
		containsFoldASCII(norm, "tab to amend") ||
		containsFoldASCII(norm, "to navigate") ||
		containsFoldASCII(norm, "to select") ||
		containsFoldASCII(norm, "to cancel") ||
		containsFoldASCII(norm, "to confirm") ||
		hasEscFooterToken(norm) ||
		hasDialogNavArrowToken(norm)
}

func isEmptyClaudePromptRow(raw string) bool {
	t := strings.Trim(raw, dialogTrimChars)
	return t == "❯" || t == ">"
}

func hasInvalidComposerBoxTail(tail []string) bool {
	var tailParts []string
	for _, raw := range tail {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		norm := normalizeDialogLine(raw)
		if isModelSwitchReceipt(norm) ||
			isClaudeTranscriptRow(raw, trimmed) ||
			isInterruptBanner(trimmed) ||
			isComposerStatusRow(trimmed) ||
			isBoxBorder(raw) ||
			isTopBoxBorder(raw) ||
			isDashedBorder(raw) ||
			promptRow("❯>", strings.TrimLeft(raw, dialogTrimChars)) ||
			isSelectionChoiceRow(raw) ||
			hasClaudeUnnumberedSelectionRow(raw) {
			return true
		}
		if norm != "" {
			tailParts = append(tailParts, norm)
		}
	}
	if len(tailParts) > 0 {
		joined := strings.Join(tailParts, " ")
		if isModelSwitchReceipt(joined) || isInterruptBanner(joined) {
			return true
		}
	}
	return false
}

func emptyComposerBoxAt(rest []string, boxTop int) bool {
	if boxTop < 0 || boxTop >= len(rest) || !isTopBoxBorder(rest[boxTop]) {
		return false
	}
	if !ClaudeInputBoxEmptyWithDim(rest[boxTop:], nil) {
		return false
	}
	sawEmptyPrompt := false
	closeIdx := -1
	for k := boxTop + 1; k < len(rest); k++ {
		raw := rest[k]
		if isBoxBorder(raw) {
			closeIdx = k
			break
		}
		if strings.TrimSpace(raw) == "" {
			continue
		}
		if isEmptyClaudePromptRow(raw) {
			if sawEmptyPrompt {
				return false
			}
			sawEmptyPrompt = true
			continue
		}
		return false
	}
	if !sawEmptyPrompt || closeIdx < 0 {
		return false
	}
	return !hasInvalidComposerBoxTail(rest[closeIdx+1:])
}

// Claude Code 2.1.358 puts the scroll count between the last choice and
// the footer on long commands. An arrow followed by a number is also used
// for token counts, so require the whole row and a live footer underneath.
var claudeScrollCount = regexp.MustCompile(`^↑ ([1-9][0-9]*) more lines?$`)

func numberedMenuBelow(rest []string) menuFooterInfo {
	for len(rest) > 0 && strings.TrimSpace(rest[0]) == "" {
		rest = rest[1:]
	}
	if len(rest) > 0 {
		if m := claudeScrollCount.FindStringSubmatch(strings.TrimSpace(rest[0])); m != nil {
			info := analyzeMenuBelow(rest[1:])
			count, err := strconv.Atoi(m[1])
			if err != nil || !info.hasFooter {
				return menuFooterInfo{}
			}
			info.hiddenLines = count
			return info
		}
	}
	return analyzeMenuBelow(rest)
}

func analyzeMenuBelow(rest []string) menuFooterInfo {
	firstBox := -1
	for i, l := range rest {
		if isBoxBorder(l) || isTopBoxBorder(l) {
			firstBox = i
			break
		}
	}
	if firstBox < 0 {
		var parts []string
		nonBlank := 0
		sawStatus := false
		for _, l := range rest {
			trimmed := strings.TrimSpace(l)
			if trimmed == "" {
				continue
			}
			norm := normalizeDialogLine(l)
			if isModelSwitchReceipt(norm) || isInterruptBanner(trimmed) || isComposerStatusRow(trimmed) ||
				isClaudeTranscriptRow(l, trimmed) ||
				promptRow("❯>", strings.TrimLeft(l, dialogTrimChars)) ||
				hasClaudeUnnumberedSelectionRow(l) ||
				isSelectionChoiceRow(l) {
				return menuFooterInfo{}
			}
			if !sawStatus && isDialogFooterContinuation(norm) {
				nonBlank++
				if nonBlank > 3 {
					return menuFooterInfo{}
				}
				parts = append(parts, norm)
				continue
			}
			if isClaudeBottomStatusRow(trimmed) {
				sawStatus = true
				continue
			}
			return menuFooterInfo{}
		}
		joined := strings.Join(parts, " ")
		if isModelSwitchReceipt(joined) || isInterruptBanner(joined) {
			return menuFooterInfo{}
		}
		return menuFooterInfo{
			active:         true,
			hasFooter:      isDialogFooterLine(joined),
			notAnsweredYet: containsFoldASCII(joined, "not answered yet"),
			needsDownArrow: containsFoldASCII(joined, "after a second") && strings.Contains(joined, "↓"),
		}
	}
	var parts []string
	nonBlank := 0
	for _, l := range rest[:firstBox] {
		trimmed := strings.TrimSpace(l)
		if trimmed == "" {
			continue
		}
		norm := normalizeDialogLine(l)
		if isModelSwitchReceipt(norm) || isClaudeTranscriptRow(l, trimmed) ||
			isInterruptBanner(trimmed) || isComposerStatusRow(trimmed) ||
			promptRow("❯>", strings.TrimLeft(l, dialogTrimChars)) ||
			hasClaudeUnnumberedSelectionRow(l) ||
			isSelectionChoiceRow(l) {
			return menuFooterInfo{}
		}
		if !isDialogFooterContinuation(norm) {
			return menuFooterInfo{}
		}
		nonBlank++
		if nonBlank > 3 {
			return menuFooterInfo{}
		}
		parts = append(parts, norm)
	}
	joined := strings.Join(parts, " ")
	if isModelSwitchReceipt(joined) || isInterruptBanner(joined) ||
		!isDialogFooterLine(joined) || !emptyComposerBoxAt(rest, firstBox) {
		return menuFooterInfo{}
	}
	return menuFooterInfo{
		active:         true,
		hasFooter:      true,
		notAnsweredYet: containsFoldASCII(joined, "not answered yet"),
		needsDownArrow: containsFoldASCII(joined, "after a second") && strings.Contains(joined, "↓"),
	}
}

func stripClaudeSelectionLabel(raw string) string {
	trimmed := strings.TrimLeft(raw, dialogTrimChars)
	r, size := utf8.DecodeRuneInString(trimmed)
	if size == 0 || (r != '❯' && r != '>') {
		return ""
	}
	return strings.TrimSpace(trimmed[size:])
}

func isClaudeBottomStatusRow(trimmed string) bool {
	if trimmed == "" || isInterruptBanner(trimmed) || isComposerStatusRow(trimmed) ||
		isClaudeTranscriptRow(trimmed, trimmed) ||
		promptRow("❯>", strings.TrimLeft(trimmed, dialogTrimChars)) ||
		hasClaudeUnnumberedSelectionRow(trimmed) ||
		isSelectionChoiceRow(trimmed) {
		return false
	}
	return containsFoldASCII(trimmed, "? for shortcuts") ||
		containsFoldASCII(trimmed, "mode on") ||
		containsFoldASCII(trimmed, "/effort") ||
		strings.HasPrefix(trimmed, "⏸") ||
		strings.HasPrefix(trimmed, "⏵") ||
		strings.HasPrefix(trimmed, "○ ") ||
		isWorkflowProgressRow(trimmed) ||
		(strings.Contains(trimmed, "│") && !strings.HasPrefix(trimmed, "│") && !strings.HasSuffix(trimmed, "│"))
}

func findUnnumberedClaudeMenu(lines []string) (menuStart, menuEnd, highlighted int, options []string, footer menuFooterInfo, ok bool) {
	lastNonBlank := -1
	for i := len(lines) - 1; i >= 0; i-- {
		if strings.TrimSpace(lines[i]) != "" {
			lastNonBlank = i
			break
		}
	}
	if lastNonBlank < 0 {
		return 0, 0, 0, nil, menuFooterInfo{}, false
	}

	// Determine where the dialog footer block can end: either right before an
	// empty hidesPrompt:false composer box, or at the bottom of the screen.
	footerLimit := lastNonBlank
	for i := lastNonBlank; i >= max(0, lastNonBlank-8); i-- {
		if isTopBoxBorder(lines[i]) && emptyComposerBoxAt(lines, i) {
			footerLimit = i - 1
			break
		}
	}
	if footerLimit < 1 {
		return 0, 0, 0, nil, menuFooterInfo{}, false
	}

	// Locate the active footer block ending at or right before footerLimit.
	footerStart := -1
	nonBlank := 0
	for i := footerLimit; i >= max(0, footerLimit-5); i-- {
		trimmed := strings.TrimSpace(lines[i])
		if trimmed == "" {
			if footerStart >= 0 {
				break
			}
			continue
		}
		if hasClaudeUnnumberedSelectionRow(lines[i]) {
			break
		}
		norm := normalizeDialogLine(lines[i])
		if isBoxBorder(lines[i]) || isTopBoxBorder(lines[i]) || isInterruptBanner(trimmed) ||
			isComposerStatusRow(trimmed) || isModelSwitchReceipt(norm) ||
			isClaudeTranscriptRow(lines[i], trimmed) {
			break
		}
		if !isDialogFooterContinuation(norm) {
			if footerStart < 0 && footerLimit == lastNonBlank && isClaudeBottomStatusRow(trimmed) {
				continue
			}
			break
		}
		nonBlank++
		if nonBlank > 3 {
			break
		}
		footerStart = i
	}
	if footerStart <= 0 {
		return 0, 0, 0, nil, menuFooterInfo{}, false
	}
	footer = analyzeMenuBelow(lines[footerStart:])
	if !footer.active || !footer.hasFooter {
		return 0, 0, 0, nil, menuFooterInfo{}, false
	}

	// Find the contiguous option block immediately above the footer.
	optEnd := footerStart - 1
	for optEnd >= 0 && strings.TrimSpace(lines[optEnd]) == "" {
		optEnd--
	}
	optStart, highlighted, options, ok := parseUnnumberedOptionBlock(lines, 0, optEnd)
	if !ok {
		return 0, 0, 0, nil, menuFooterInfo{}, false
	}
	return optStart, optEnd + 1, highlighted, options, footer, true
}

func parseUnnumberedOptionBlock(lines []string, minStart, optEnd int) (optStart, highlighted int, options []string, ok bool) {
	if optEnd < 1 || optEnd >= len(lines) {
		return 0, 0, nil, false
	}
	floor := max(minStart, optEnd-14)
	markedIdx := -1
	baseIndent := 0
	for k := optEnd; k >= floor; k-- {
		raw := lines[k]
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || isBoxBorder(raw) || isTopBoxBorder(raw) || isDashedDivider(trimmed) || isClaudeTranscriptRow(raw, trimmed) {
			break
		}
		if hasClaudeUnnumberedSelectionRow(raw) {
			if markedIdx >= 0 {
				return 0, 0, nil, false
			}
			markedIdx = k
			baseIndent = leadingDialogIndent(raw)
			continue
		}
		if markedIdx >= 0 && leadingDialogIndent(raw) < baseIndent+2 {
			break
		}
	}
	if markedIdx < 0 {
		return 0, 0, nil, false
	}

	// Every row below markedIdx through optEnd must be an indented sibling or continuation.
	for k := markedIdx + 1; k <= optEnd; k++ {
		raw := lines[k]
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || isBoxBorder(raw) || isTopBoxBorder(raw) || isDashedDivider(trimmed) ||
			isClaudeTranscriptRow(raw, trimmed) || leadingDialogIndent(raw) < baseIndent+2 {
			return 0, 0, nil, false
		}
	}
	// Walk upward above markedIdx while rows are indented siblings/continuations.
	optStart = markedIdx
	for k := markedIdx - 1; k >= floor; k-- {
		raw := lines[k]
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || isBoxBorder(raw) || isTopBoxBorder(raw) || isDashedDivider(trimmed) ||
			isClaudeTranscriptRow(raw, trimmed) || leadingDialogIndent(raw) < baseIndent+2 {
			break
		}
		optStart = k
	}

	for j := optStart; j <= optEnd; j++ {
		raw := lines[j]
		if j == markedIdx {
			highlighted = len(options)
			options = append(options, stripClaudeSelectionLabel(raw))
			continue
		}
		indent := leadingDialogIndent(raw)
		row := strings.TrimSpace(raw)
		if len(options) > 0 && indent >= baseIndent+4 {
			options[len(options)-1] += " " + row
		} else {
			options = append(options, row)
		}
	}
	if len(options) < 2 {
		return 0, 0, nil, false
	}
	return optStart, highlighted, options, true
}

func isDialogHeadingLine(trimmed string) bool {
	if strings.Contains(trimmed, "?") {
		return true
	}
	return hasPrefixFoldASCII(trimmed, "warning: claude code") ||
		hasPrefixFoldASCII(trimmed, "choose the text style")
}

func hasQuestionHeadingAbove(lines []string, menuStart int, prompt string) bool {
	if isDialogHeadingLine(prompt) {
		return true
	}
	blanks := 0
	for k := menuStart - 1; k >= max(0, menuStart-16); k-- {
		raw := lines[k]
		trimmed := strings.TrimSpace(strings.TrimLeft(raw, " │┃"))
		if trimmed == "" {
			blanks++
			if blanks > 4 {
				break
			}
			continue
		}
		if isDashedDivider(trimmed) || isBoxBorder(raw) || isTopBoxBorder(raw) ||
			strings.HasPrefix(strings.TrimSpace(raw), "❯") || strings.HasPrefix(strings.TrimSpace(raw), "●") {
			break
		}
		if isDialogHeadingLine(trimmed) {
			return true
		}
	}
	return false
}

// Bash safety checks separate the command from the question with a framed
// explanation and an optional, changing auto-denial countdown. Keep the
// explanation and bind the visible command to the choice, never the timer.
func claudeBashWarning(rows []string) (warning string, command []string) {
	for i := len(rows) - 1; i >= max(0, len(rows)-16); i-- {
		row := strings.TrimSpace(rows[i])
		if isBoxBorder(row) || isClaudeTranscriptRow(rows[i], row) || strings.HasPrefix(row, "❯") {
			break
		}
		if !isDashedDivider(row) {
			continue
		}
		var parts []string
		for _, line := range rows[i+1:] {
			text := strings.TrimSpace(line)
			if text == "" && len(parts) == 0 {
				continue
			}
			if !strings.HasPrefix(text, "│") {
				break
			}
			parts = append(parts, strings.TrimSpace(strings.TrimPrefix(text, "│")))
		}
		start := i
		for start > 0 && strings.HasPrefix(strings.TrimSpace(rows[start-1]), "│") {
			start--
		}
		return strings.Join(parts, " "), rows[start:i]
	}
	return "", nil
}

// ClaudeDialogMenu parses the active Claude numbered or unnumbered
// (hideIndexes:true) menu at the bottom of the terminal screen. Multi-select
// checkbox menus, multi-tab review screens and menus with more than 9 options
// return false so they remain in the terminal.
func ClaudeDialogMenu(lines []string) (ClaudeMenu, bool) {
	menuStart, menuEnd := -1, -1
	var footer menuFooterInfo
	numbered := true
	var options []string
	highlighted := 0

	for i := 0; i < len(lines); i++ {
		end, ok := highlightedMenu(lines, i)
		if !ok {
			continue
		}
		if info := numberedMenuBelow(lines[end:]); info.active {
			menuStart, menuEnd, footer = i, end, info
		}
		i = end - 1
	}

	if menuStart >= 0 {
		for j := menuStart; j < menuEnd; j++ {
			raw := lines[j]
			row := strings.TrimSpace(raw)
			m := claudeMenuOption.FindStringSubmatch(row)
			if m != nil {
				// The answer key is 1 + index. A clipped menu starting at
				// another number still blocks input, but cannot be answered.
				if m[2] != strconv.Itoa(len(options)+1) {
					return ClaudeMenu{}, false
				}
				if m[1] != "" {
					highlighted = len(options)
				}
				label := strings.TrimSpace(row[len(m[0]):])
				options = append(options, label)
			} else if len(options) > 0 && row != "" && strings.HasPrefix(raw, "     ") {
				options[len(options)-1] += " " + row
			}
		}
	} else {
		var ok bool
		menuStart, menuEnd, highlighted, options, footer, ok = findUnnumberedClaudeMenu(lines)
		if !ok {
			return ClaudeMenu{}, false
		}
		numbered = false
	}

	// Reject multi-question tab bars ("← ☐ ... Submit →") which need per-tab state.
	for k := max(0, menuStart-8); k < menuStart; k++ {
		bar := strings.TrimSpace(lines[k])
		if strings.HasPrefix(bar, "←") && strings.HasSuffix(bar, "→") && strings.Contains(bar, "Submit") {
			return ClaudeMenu{}, false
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
		if !numbered {
			return ClaudeMenu{}, false
		}
		highlighted = -1
	}

	// Extract the prompt and optional detail block above menuStart.
	var blocks [][]string
	var curBlock []string
	dividerIdx := -1
	sawTopBorder := false
	blanks := 0
	for k := menuStart - 1; k >= max(0, menuStart-16); k-- {
		raw := lines[k]
		trimmed := strings.TrimSpace(strings.TrimLeft(raw, " │┃"))
		if trimmed == "" {
			if len(curBlock) > 0 {
				blocks = append([][]string{curBlock}, blocks...)
				curBlock = nil
				if numbered {
					break
				}
			}
			blanks++
			if blanks > 4 {
				break
			}
			continue
		}
		if isDashedDivider(trimmed) {
			dividerIdx = k
			break
		}
		if isBoxBorder(raw) || isTopBoxBorder(raw) {
			sawTopBorder = true
			break
		}
		if strings.HasPrefix(strings.TrimSpace(raw), "❯") || strings.HasPrefix(strings.TrimSpace(raw), "●") {
			break
		}
		if len(curBlock) < 6 {
			curBlock = append([]string{trimmed}, curBlock...)
		}
	}
	if len(curBlock) > 0 {
		blocks = append([][]string{curBlock}, blocks...)
	}
	var prompt string
	var extraDetail string
	if len(blocks) > 1 {
		headingIdx := -1
		if sawTopBorder && isDialogHeadingLine(strings.Join(blocks[0], " ")) {
			headingIdx = 0
		} else {
			for i := len(blocks) - 1; i >= 0; i-- {
				if isDialogHeadingLine(strings.Join(blocks[i], " ")) {
					headingIdx = i
					break
				}
			}
		}
		if headingIdx >= 0 {
			prompt = strings.Join(blocks[headingIdx], " ")
			if headingIdx+1 < len(blocks) {
				var rest []string
				for _, blk := range blocks[headingIdx+1:] {
					rest = append(rest, strings.Join(blk, " "))
				}
				extraDetail = strings.Join(rest, "\n")
			}
		} else {
			prompt = strings.Join(blocks[len(blocks)-1], " ")
		}
	} else if len(blocks) > 0 {
		prompt = strings.Join(blocks[0], " ")
	}
	if !numbered && !hasQuestionHeadingAbove(lines, menuStart, prompt) {
		return ClaudeMenu{}, false
	}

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
	} else if extraDetail != "" {
		detail = extraDetail
	}
	var warning string
	var command []string
	if numbered && dividerIdx < 0 && equalFoldASCII(prompt, "do you want to proceed?") {
		warning, command = claudeBashWarning(lines[:menuStart])
	}
	if hasControlRune(prompt) || hasControlRune(detail) || hasControlRune(warning) {
		return ClaudeMenu{}, false
	}

	h := sha256.New()
	h.Write([]byte(prompt))
	h.Write([]byte{0})
	h.Write([]byte(detail))
	h.Write([]byte{0})
	if warning != "" || footer.hiddenLines > 0 {
		h.Write([]byte(strconv.Itoa(footer.hiddenLines)))
		h.Write([]byte{0})
		h.Write([]byte(warning))
		h.Write([]byte{0})
		for _, line := range command {
			h.Write([]byte(line))
			h.Write([]byte{0})
		}
	}
	for _, opt := range options {
		h.Write([]byte(opt))
		h.Write([]byte{0})
	}
	fp := hex.EncodeToString(h.Sum(nil))[:16]
	return ClaudeMenu{
		Prompt:         prompt,
		Detail:         detail,
		Warning:        warning,
		HiddenLines:    footer.hiddenLines,
		Options:        options,
		Highlighted:    highlighted,
		Numbered:       numbered,
		NotAnsweredYet: footer.notAnsweredYet,
		NeedsDownArrow: footer.needsDownArrow,
		Fingerprint:    fp,
	}, true
}
