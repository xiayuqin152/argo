package providers

import (
	"strings"
	"testing"
)

// BG86-01 / BG103-03: rows are the bottom of real Claude Code 2.1.289
// screens rebuilt by ptyd's emulator (composer report r7 and r9, 80 and 50
// columns): a permission dialog stays on screen when the user moves its
// highlight and is gone once answered or declined. The question and the
// options wrap in a narrow pane, so the dialog is recognised by its
// structure — a numbered menu with the highlight that is not part of the
// transcript above the input box — not by one row ending in "?".
func TestClaudePermissionShown(t *testing.T) {
	t.Parallel()
	lines := func(l ...string) []string { return l }
	rule := "────────────────────────────────────────"
	for _, tc := range []struct {
		name  string
		lines []string
		want  bool
	}{
		{"80 columns, dialog", lines(" remove the build directory", "╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌", " sleep 5; rm -rf build", "╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌", " Do you want to proceed?", " ❯ 1. Yes", "   2. Yes, and always allow access to /tmp/repo/build from this", "      project", "   3. Yes, and switch to auto mode · auto mode handles these prompts for you", "   4. No", "", " Esc to cancel · Tab to amend"), true},
		{"80 columns, highlight moved with Down", lines(" remove the build directory", "╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌", " sleep 5; rm -rf build", "╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌", " Do you want to proceed?", "   1. Yes", " ❯ 2. Yes, and always allow access to /tmp/repo/build from this", "      project", "   3. Yes, and switch to auto mode · auto mode handles these prompts for you", "   4. No", "", " Esc to cancel"), true},
		{"approved, command running", lines("✶ Caramelizing… (1s · ↓ 20 tokens)", "                                                            ◐ medium · /effort", "────────────────────────────────────────────────────────────────────────────────", "❯", "────────────────────────────────────────────────────────────────────────────────", "  ⏸ manual mode on · esc to interrupt · ← for agents"), false},
		{"declined with Esc", lines("                                                            ◐ medium · /effort", "────────────────────────────────────────────────────────────────────────────────", "❯", "────────────────────────────────────────────────────────────────────────────────", "  ⏸ manual mode on · ? for shortcuts · ← for agents"), false},
		{"50 columns, options wrapped", lines(" sleep 5; rm -rf build", "╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌", " Do you want to proceed?", " ❯ 1. Yes", "   2. Yes, and always allow access to", "      /tmp/repo/build from this", "      project", "   3. Yes, and switch to auto mode · auto mode", "      handles these prompts for you", "   4. No", "", " Esc to cancel · Tab to amend"), true},
		{"50 columns, question wrapped (create file)", lines("  1 package server", "╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌", " Do you want to create", " agent_reply_keys_for_permissions.go?", " ❯ 1. Yes", "   2. Yes, and switch to accept edits", "      (auto-approve file edits and common file", "      commands) for this session (shift+tab)", "   3. No", "", " Esc to cancel · Tab to amend"), true},
		{"50 columns, question wrapped, highlight moved", lines("  1 package server", "╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌", " Do you want to create", " agent_reply_keys_for_permissions.go?", "   1. Yes", " ❯ 2. Yes, and switch to accept edits", "      (auto-approve file edits and common file", "      commands) for this session (shift+tab)", "   3. No", "", " Esc to cancel"), true},
		{"80 columns, create file", lines("╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌", "  1 package server", "╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌", " Do you want to create agent_reply_keys_for_permissions.go?", " ❯ 1. Yes", "   2. Yes, and switch to accept edits (auto-approve file edits and common file", "      commands) for this session (shift+tab)", "   3. No", "", " Esc to cancel · Tab to amend"), true},
		{"50 columns, highlight below a wrapped option", lines(" Do you want to proceed?", "   1. Yes", "   2. Yes, and always allow access to", "      /tmp/repo/build from this", "      project", " ❯ 3. Yes, and switch to auto mode · auto mode", "      handles these prompts for you", "   4. No", "", " Esc to cancel"), true},
		{"the question alone, no options", lines("Do you want to proceed?", "", "❯ "), false},
		{"a numbered list in an answer", lines("Do you want to proceed? Here are the steps:", "1. build", "2. test"), false},
		{"a numbered prompt sent earlier, above the input box", lines("❯ 1. build the image", "  2. run the tests", "", "● Done.", rule, "❯ ", rule), false},
		{"a numbered draft in the input box", lines(rule, "❯ 1. build", "  2. test", rule, "  ⏵⏵ auto mode on"), false},
		{"a numbered draft in a heavy-bordered input box", lines("━━━━━━━━━━━━━━", "❯ 1. build", "  2. test", "━━━━━━━━━━━━━━", "  ⏵⏵ auto mode on"), false},
		{"a numbered draft in a rounded input box", lines("╭──────────────╮", "❯ 1. build", "  2. test", "╰──────────────╯", "  ⏵⏵ auto mode on"), false},
		{"a highlighted menu without question or footer (unknown dialog)", lines("", " ❯ 1. Keep", "   2. Discard", ""), true},
		{"a single option", lines(" Do you want to proceed?", " ❯ 1. Yes", "", " Esc to cancel"), false},
	} {
		if got := ClaudePermissionShown(tc.lines); got != tc.want {
			t.Errorf("%s: got %v", tc.name, got)
		}
	}
}

func TestClaudeDialogMenu(t *testing.T) {
	t.Parallel()
	screen := []string{
		" remove the build directory",
		"╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌",
		" sleep 5; rm -rf build",
		"╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌",
		" Do you want to proceed?",
		" ❯ 1. Yes",
		"   2. Yes, and always allow access to",
		"      /tmp/repo/build from this",
		"      project",
		"   3. No",
		"   4. Type something.",
		"",
		" Esc to cancel · Tab to amend",
	}
	menu, ok := ClaudeDialogMenu(screen)
	if !ok {
		t.Fatal("expected active Claude menu")
	}
	if !menu.Numbered || menu.NotAnsweredYet || menu.NeedsDownArrow {
		t.Fatalf("unexpected numbered/footer flags: %+v", menu)
	}
	if menu.Prompt != "Do you want to proceed?" || menu.Detail != "sleep 5; rm -rf build" {
		t.Fatalf("unexpected prompt/detail: %+v", menu)
	}
	if len(menu.Options) != 3 || menu.Options[0] != "Yes" || menu.Options[2] != "No" ||
		menu.Options[1] != "Yes, and always allow access to /tmp/repo/build from this project" {
		t.Fatalf("unexpected options: %#v", menu.Options)
	}
	// Moving the highlight keeps the same fingerprint because digit selection is absolute.
	moved := append([]string(nil), screen...)
	moved[5] = "   1. Yes"
	moved[6] = " ❯ 2. Yes, and always allow access to"
	menu2, ok := ClaudeDialogMenu(moved)
	if !ok || menu2.Fingerprint != menu.Fingerprint || menu2.Highlighted != 1 || !menu2.Numbered {
		t.Fatalf("moved menu mismatch: %+v vs %+v", menu2, menu)
	}
	// Multi-select checkboxes and multi-tab question bars are rejected.
	if _, ok := ClaudeDialogMenu([]string{"Pick:", "❯ 1. [ ] A", "  2. [x] B"}); ok {
		t.Fatal("checkbox menu must not be treated as instant single-key dialog")
	}
	if _, ok := ClaudeDialogMenu([]string{"← ☐ Scope  ✔ Submit →", "Which?", "❯ 1. Yes", "  2. No"}); ok {
		t.Fatal("multi-tab question bar must stay on the structured question path")
	}
}

func TestClaudeDialogMenuScrollablePermission(t *testing.T) {
	t.Parallel()
	// Claude Code 2.1.358, Bash safetyCheck in bypass mode. The command
	// scrolls above the viewport. The timer changes once a second.
	screen := []string{
		" │ echo finished",
		strings.Repeat("╌", 96),
		"",
		" │ Dangerous rm operation on possibly-empty variable path: ${…}/srv (use a literal path: when",
		" │ the expansion is empty this removes /srv)",
		" ⚠ Claude Code will automatically block this request in 1:57, to avoid holding up an unattended",
		" session", "", "",
		" Do you want to proceed?",
		" ❯ 1. Yes",
		"   2. No",
		" ↑ 149 more lines",
		" tab to amend · esc to cancel",
	}
	menu, ok := ClaudeDialogMenu(screen)
	if !ok || !menu.Numbered || menu.Highlighted != 0 || strings.Join(menu.Options, "|") != "Yes|No" || menu.Prompt != "Do you want to proceed?" {
		t.Fatalf("missing active confirmation: %+v", menu)
	}
	if menu.HiddenLines != 149 || !strings.Contains(menu.Warning, "when the expansion is empty this removes /srv)") || strings.Contains(menu.Warning, "1:57") {
		t.Fatalf("missing or unstable safety explanation: %+v", menu)
	}
	screen[5] = strings.ReplaceAll(screen[5], "1:57", "1:56")
	again, ok := ClaudeDialogMenu(screen)
	if !ok || again.Fingerprint != menu.Fingerprint {
		t.Fatalf("countdown invalidated a live menu: %+v", again)
	}
	screen[0] = " │ echo another script"
	changed, ok := ClaudeDialogMenu(screen)
	if !ok || changed.Fingerprint == menu.Fingerprint {
		t.Fatalf("different command retained the same confirmation: %+v", changed)
	}
	screen[12] = " ↑ 1 more line"
	if _, ok := ClaudeDialogMenu(screen); !ok {
		t.Fatal("single hidden line rejected")
	}
	if _, ok := ClaudeDialogMenu(screen[:13]); ok {
		t.Fatal("scroll count without a confirmation footer is not a dialog")
	}
	for _, row := range []string{"↑ 153 tokens", "↑ 12 more lines of output", "↑ 999999999999999999999 more lines", "✻ Thinking… (1s · ↑ 15)", "● Done."} {
		screen[12] = row
		if _, ok := ClaudeDialogMenu(screen); ok {
			t.Errorf("mistook %q for a dialog scroll indicator", row)
		}
	}
	screen[10], screen[11], screen[12] = " ❯ 2. Always allow", "   3. No", " ↑ 149 more lines"
	if _, ok := ClaudeDialogMenu(screen); ok || !ClaudePermissionShown(screen) {
		t.Fatal("a clipped menu must block normal input without offering misnumbered choices")
	}
}

func TestClaudeDialogMenuUnnumberedHidesPromptAndPhDrops(t *testing.T) {
	t.Parallel()
	rule := "────────────────────────────────────────"

	t.Run("kxn_unnumbered_credits_dialog", func(t *testing.T) {
		lines := []string{
			"Opus now runs on usage credits. Switch models?",
			"❯ Continue with usage credits",
			"  Stay on Sonnet",
			"",
			"Enter to confirm · Esc to cancel",
		}
		menu, ok := ClaudeDialogMenu(lines)
		if !ok {
			t.Fatal("expected Kxn unnumbered dialog to parse")
		}
		if menu.Numbered || menu.Highlighted != 0 || menu.NotAnsweredYet || menu.NeedsDownArrow {
			t.Fatalf("unexpected unnumbered menu flags: %+v", menu)
		}
		if len(menu.Options) != 2 || menu.Options[0] != "Continue with usage credits" || menu.Options[1] != "Stay on Sonnet" {
			t.Fatalf("unexpected unnumbered options: %#v", menu.Options)
		}

		// Highlight moved to second option.
		moved := []string{
			"Opus now runs on usage credits. Switch models?",
			"  Continue with usage credits",
			"❯ Stay on Sonnet",
			"Not answered yet · wait a second, then press again",
		}
		menu2, ok := ClaudeDialogMenu(moved)
		if !ok || menu2.Numbered || menu2.Highlighted != 1 || !menu2.NotAnsweredYet || menu2.NeedsDownArrow {
			t.Fatalf("unexpected moved unnumbered menu: %+v (ok=%v)", menu2, ok)
		}
		if menu2.Fingerprint != menu.Fingerprint {
			t.Fatalf("fingerprint changed when moving highlight: %q vs %q", menu2.Fingerprint, menu.Fingerprint)
		}
	})

	t.Run("kxn_leading_question_mark_heading", func(t *testing.T) {
		lines := []string{
			"❯ /model opus",
			"? Allow usage credits",
			"❯ Continue with usage credits",
			"  Stay on Sonnet",
			"Enter to confirm · Esc to cancel",
			"  ⏸ manual mode on · ? for shortcuts",
		}
		menu, ok := ClaudeDialogMenu(lines)
		if !ok || menu.Numbered || menu.Prompt != "? Allow usage credits" || len(menu.Options) != 2 {
			t.Fatalf("leading ? heading menu = (%+v, %v)", menu, ok)
		}
	})

	t.Run("numbered_ph_drops_footers", func(t *testing.T) {
		waitAgain := []string{
			"Switch model?",
			"❯ 1. Yes, switch to claude-sonnet-4-6",
			"  2. No, go back",
			"Not answered yet · wait a second, then press again",
		}
		m1, ok := ClaudeDialogMenu(waitAgain)
		if !ok || !m1.Numbered || !m1.NotAnsweredYet || m1.NeedsDownArrow {
			t.Fatalf("waitAgain menu = (%+v, %v)", m1, ok)
		}

		needsDown := []string{
			"Switch model?",
			"❯ 1. Yes, switch to claude-sonnet-4-6",
			"  2. No, go back",
			"Not answered yet · ↓",
			"after a second",
		}
		m2, ok := ClaudeDialogMenu(needsDown)
		if !ok || !m2.Numbered || !m2.NotAnsweredYet || !m2.NeedsDownArrow {
			t.Fatalf("needsDown menu = (%+v, %v)", m2, ok)
		}
	})

	t.Run("hides_prompt_false_active_menu_above_empty_composer", func(t *testing.T) {
		numbered := []string{
			"Switch model?",
			"❯ 1. Yes, switch to claude-sonnet-4-6",
			"  2. No, go back",
			"Not answered yet · ↓ after a second",
			rule,
			"❯ ",
			rule,
		}
		m, ok := ClaudeDialogMenu(numbered)
		if !ok || !m.Numbered || !m.NotAnsweredYet || !m.NeedsDownArrow {
			t.Fatalf("hidesPrompt:false numbered = (%+v, %v)", m, ok)
		}

		unnumbered := []string{
			"Opus now runs on usage credits. Switch models?",
			"❯ Continue with usage credits",
			"  Stay on Sonnet",
			"Enter to confirm · Esc to cancel",
			rule,
			"❯ ",
			rule,
		}
		mu, ok := ClaudeDialogMenu(unnumbered)
		if !ok || mu.Numbered || len(mu.Options) != 2 {
			t.Fatalf("hidesPrompt:false unnumbered = (%+v, %v)", mu, ok)
		}
	})

	t.Run("rejects_scrollback_receipts_drafts_and_non_question_unnumbered", func(t *testing.T) {
		rejects := []struct {
			name  string
			lines []string
		}{
			{
				name: "transcript_scrollback_without_footer",
				lines: []string{
					"❯ 1. build the image",
					"  2. run the tests",
					"",
					"● Done.",
					rule,
					"❯ ",
					rule,
				},
			},
			{
				name: "stale_dialog_with_receipt_above_composer",
				lines: []string{
					"Switch model?",
					"❯ 1. Yes, switch to claude-sonnet-4-6",
					"  2. No, go back",
					"Enter to confirm · Esc to cancel",
					"Set model to claude-sonnet-4-6 for this session only",
					rule,
					"❯ ",
					rule,
				},
			},
			{
				name: "hides_prompt_false_with_non_empty_draft",
				lines: []string{
					"Switch model?",
					"❯ 1. Yes, switch to claude-sonnet-4-6",
					"  2. No, go back",
					"Enter to confirm · Esc to cancel",
					rule,
					"❯ unsent draft",
					rule,
				},
			},
			{
				name: "unnumbered_without_question_heading",
				lines: []string{
					"Regular prose heading",
					"❯ First item",
					"  Second item",
					"Enter to confirm · Esc to cancel",
				},
			},
		}
		for _, tc := range rejects {
			if m, ok := ClaudeDialogMenu(tc.lines); ok {
				t.Errorf("%s: unexpectedly parsed menu %+v", tc.name, m)
			}
		}
	})

	t.Run("stripped_non_instant_highlight_safety", func(t *testing.T) {
		numberedFocusedTypeSomething := []string{
			"Switch model?",
			"  1. Yes, switch to claude-sonnet-4-6",
			"  2. No, go back",
			"❯ 3. Type something.",
			"Not answered yet · wait a second, then press again",
		}
		m, ok := ClaudeDialogMenu(numberedFocusedTypeSomething)
		if !ok || !m.Numbered || len(m.Options) != 2 || m.Highlighted != -1 || !m.NotAnsweredYet {
			t.Fatalf("numbered focused Type something. = (%+v, %v), want Highlighted=-1 with 2 options", m, ok)
		}

		numberedFocusedChatAboutThis := []string{
			"Do you want to proceed?",
			"  1. Yes",
			"  2. No",
			"❯ 3. Chat about this",
			"Not answered yet · ↓ after a second",
		}
		m2, ok := ClaudeDialogMenu(numberedFocusedChatAboutThis)
		if !ok || !m2.Numbered || len(m2.Options) != 2 || m2.Highlighted != -1 || !m2.NeedsDownArrow {
			t.Fatalf("numbered focused Chat about this = (%+v, %v), want Highlighted=-1 with 2 options", m2, ok)
		}

		unnumberedFocusedTypeSomething := []string{
			"Opus now runs on usage credits. Switch models?",
			"  Continue with usage credits",
			"  Stay on Sonnet",
			"❯ Type something.",
			"Enter to confirm · Esc to cancel",
		}
		if mu, ok := ClaudeDialogMenu(unnumberedFocusedTypeSomething); ok {
			t.Fatalf("unnumbered focused Type something. unexpectedly parsed: %+v", mu)
		}

		unnumberedFocusedChatAboutThis := []string{
			"Opus now runs on usage credits. Switch models?",
			"  Continue with usage credits",
			"  Stay on Sonnet",
			"❯ Chat about this",
			"Enter to confirm · Esc to cancel",
		}
		if mu, ok := ClaudeDialogMenu(unnumberedFocusedChatAboutThis); ok {
			t.Fatalf("unnumbered focused Chat about this unexpectedly parsed: %+v", mu)
		}

		unnumberedTrailingNonInstantNotFocused := []string{
			"Opus now runs on usage credits. Switch models?",
			"❯ Continue with usage credits",
			"  Stay on Sonnet",
			"  Type something.",
			"Enter to confirm · Esc to cancel",
		}
		mu, ok := ClaudeDialogMenu(unnumberedTrailingNonInstantNotFocused)
		if !ok || mu.Numbered || len(mu.Options) != 2 || mu.Highlighted != 0 {
			t.Fatalf("unnumbered trailing non-instant unfocused = (%+v, %v), want 2 options Highlighted=0", mu, ok)
		}
	})

	t.Run("footer_esc_token_and_selection_boundary", func(t *testing.T) {
		withDescriptionOption := []string{
			"Which details do you want?",
			"❯ Compact summary",
			"  Show full description",
			"Enter to confirm · Esc to cancel",
		}
		m, ok := ClaudeDialogMenu(withDescriptionOption)
		if !ok || m.Numbered || len(m.Options) != 2 || m.Options[0] != "Compact summary" || m.Options[1] != "Show full description" {
			t.Fatalf("Show full description option = (%+v, %v)", m, ok)
		}

		withEscapeAndRescueOptions := []string{
			"Which fallback do you want?",
			"❯ Run rescue plan",
			"  Press escape to exit",
			"Enter to confirm · Esc",
			"to cancel",
		}
		m2, ok := ClaudeDialogMenu(withEscapeAndRescueOptions)
		if !ok || m2.Numbered || len(m2.Options) != 2 || m2.Options[0] != "Run rescue plan" || m2.Options[1] != "Press escape to exit" {
			t.Fatalf("escape/rescue options with wrapped Esc footer = (%+v, %v)", m2, ok)
		}

		selectionRowWithFooterPhrase := []string{
			"Which view do you want?",
			"  Compact summary",
			"❯ Click to select full view",
			"Enter to confirm · Esc to cancel",
		}
		m3, ok := ClaudeDialogMenu(selectionRowWithFooterPhrase)
		if !ok || m3.Numbered || len(m3.Options) != 2 || m3.Highlighted != 1 || m3.Options[1] != "Click to select full view" {
			t.Fatalf("selection row containing footer phrase = (%+v, %v)", m3, ok)
		}

		proseWithDescriptionBeforeComposer := []string{
			"Switch model?",
			"❯ 1. Yes, switch to claude-sonnet-4-6",
			"  2. No, go back",
			"Enter to confirm · Esc to cancel",
			"Added description to README.md",
			rule,
			"❯ ",
			rule,
		}
		if bad, ok := ClaudeDialogMenu(proseWithDescriptionBeforeComposer); ok {
			t.Fatalf("stale scrollback with description prose before composer parsed: %+v", bad)
		}

		proseWithDescriptionAfterUnnumberedFooter := []string{
			"Opus now runs on usage credits. Switch models?",
			"❯ Continue with usage credits",
			"  Stay on Sonnet",
			"Enter to confirm · Esc to cancel",
			"Added description to README.md",
		}
		if bad, ok := ClaudeDialogMenu(proseWithDescriptionAfterUnnumberedFooter); ok {
			t.Fatalf("stale unnumbered menu with trailing description prose parsed: %+v", bad)
		}
	})

	t.Run("rejects_running_turn_spinner_below_historical_indented_rows", func(t *testing.T) {
		if hasEscFooterToken("✳ Thinking… (esc to interrupt)") {
			t.Fatal("hasEscFooterToken matched running-turn interrupt banner")
		}
		if !hasEscFooterToken("Esc") || !hasEscFooterToken("Esc to") ||
			!hasEscFooterToken("Esc to cancel") || !hasEscFooterToken("Esc to close") ||
			!hasEscFooterToken("Esc · Tab to amend") {
			t.Fatal("hasEscFooterToken rejected valid cancel/close footer token")
		}
		if isDialogFooterContinuation("✳ Thinking… (esc to interrupt)") ||
			isDialogFooterContinuation("✳ Thinking… (1s · ↓ 20 tokens · esc to interrupt)") {
			t.Fatal("isDialogFooterContinuation matched running-turn interrupt banner")
		}

		spinnerCases := []struct {
			name  string
			lines []string
		}{
			{
				name: "unnumbered_indented_rows_above_spinner",
				lines: []string{
					"Which option should we pick?",
					"❯ Historical option A",
					"  Historical option B",
					"✳ Thinking… (esc to interrupt)",
				},
			},
			{
				name: "unnumbered_indented_rows_with_footer_above_spinner",
				lines: []string{
					"Opus now runs on usage credits. Switch models?",
					"❯ Continue with usage credits",
					"  Stay on Sonnet",
					"Enter to confirm · Esc to cancel",
					"✳ Thinking… (esc to interrupt)",
				},
			},
			{
				name: "numbered_historical_menu_above_spinner_and_empty_composer",
				lines: []string{
					"Switch model?",
					"❯ 1. Yes, switch to claude-sonnet-4-6",
					"  2. No, go back",
					"Enter to confirm · Esc to cancel",
					"✳ Thinking… (1s · ↓ 20 tokens · esc to interrupt)",
					rule,
					"❯ ",
					rule,
				},
			},
			{
				name: "numbered_historical_menu_above_empty_composer_and_interrupt_status_row",
				lines: []string{
					"Switch model?",
					"❯ 1. Yes, switch to claude-sonnet-4-6",
					"  2. No, go back",
					"Enter to confirm · Esc to cancel",
					rule,
					"❯ ",
					rule,
					"  ⏸ manual mode on · esc to interrupt · ← for agents",
				},
			},
		}
		for _, tc := range spinnerCases {
			if m, ok := ClaudeDialogMenu(tc.lines); ok {
				t.Errorf("%s: unexpectedly parsed menu %+v", tc.name, m)
			}
		}
	})

	t.Run("rejects_historical_menu_with_empty_composer_then_transcript_or_receipt", func(t *testing.T) {
		trailingCases := []struct {
			name  string
			lines []string
		}{
			{
				name: "numbered_empty_box_then_transcript_output",
				lines: []string{
					"Switch model?",
					"❯ 1. Yes, switch to claude-sonnet-4-6",
					"  2. No, go back",
					"Enter to confirm · Esc to cancel",
					rule,
					"❯ ",
					rule,
					"● Done with the previous turn.",
				},
			},
			{
				name: "numbered_empty_box_then_model_switch_receipt",
				lines: []string{
					"Switch model?",
					"❯ 1. Yes, switch to claude-sonnet-4-6",
					"  2. No, go back",
					"Enter to confirm · Esc to cancel",
					rule,
					"❯ ",
					rule,
					"Set model to claude-sonnet-4-6 for this session only",
				},
			},
			{
				name: "unnumbered_empty_box_then_transcript_output",
				lines: []string{
					"Opus now runs on usage credits. Switch models?",
					"❯ Continue with usage credits",
					"  Stay on Sonnet",
					"Enter to confirm · Esc to cancel",
					rule,
					"❯ ",
					rule,
					"● Continuing with Sonnet.",
					"  ? for shortcuts",
				},
			},
			{
				name: "unnumbered_empty_box_then_model_switch_receipt",
				lines: []string{
					"Opus now runs on usage credits. Switch models?",
					"❯ Continue with usage credits",
					"  Stay on Sonnet",
					"Enter to confirm · Esc to cancel",
					rule,
					"❯ ",
					rule,
					"Set model to claude-opus-4-6 for this session only",
					"  ? for shortcuts",
				},
			},
			{
				name: "numbered_empty_box_then_second_box_border",
				lines: []string{
					"Switch model?",
					"❯ 1. Yes, switch to claude-sonnet-4-6",
					"  2. No, go back",
					"Enter to confirm · Esc to cancel",
					rule,
					"❯ ",
					rule,
					rule,
				},
			},
		}
		for _, tc := range trailingCases {
			if m, ok := ClaudeDialogMenu(tc.lines); ok {
				t.Errorf("%s: unexpectedly parsed menu %+v", tc.name, m)
			}
		}
	})

	t.Run("accepts_hides_prompt_false_menu_above_empty_composer_and_bottom_status_row", func(t *testing.T) {
		numbered := []string{
			"Switch model?",
			"❯ 1. Yes, switch to claude-sonnet-4-6",
			"  2. No, go back",
			"Enter to confirm · Esc to cancel",
			rule,
			"❯ ",
			rule,
			"  ⏸ manual mode on · ? for shortcuts",
		}
		m, ok := ClaudeDialogMenu(numbered)
		if !ok || !m.Numbered || m.Prompt != "Switch model?" || len(m.Options) != 2 || m.Highlighted != 0 {
			t.Fatalf("hidesPrompt:false numbered with status row = (%+v, %v)", m, ok)
		}

		unnumbered := []string{
			"Opus now runs on usage credits. Switch models?",
			"❯ Continue with usage credits",
			"  Stay on Sonnet",
			"Enter to confirm · Esc to cancel",
			rule,
			"❯ ",
			rule,
			"  ? for shortcuts",
		}
		mu, ok := ClaudeDialogMenu(unnumbered)
		if !ok || mu.Numbered || len(mu.Options) != 2 || mu.Highlighted != 0 ||
			mu.Options[0] != "Continue with usage credits" || mu.Options[1] != "Stay on Sonnet" {
			t.Fatalf("hidesPrompt:false unnumbered with status row = (%+v, %v)", mu, ok)
		}

		numberedStatusLine := []string{
			"Switch model?",
			"❯ 1. Yes, switch to claude-sonnet-4-6",
			"  2. No, go back",
			"Enter to confirm · Esc to cancel",
			rule,
			"❯ ",
			rule,
			"  MYCC01 claude-opus-4-6 │ CTX ░░░░░░░░ 0%/500k │ $0.0000 │ ⚡BYPASS",
			"  ○ my-workflow 1/3 · 17m17s",
		}
		ms, ok := ClaudeDialogMenu(numberedStatusLine)
		if !ok || !ms.Numbered || ms.Prompt != "Switch model?" || len(ms.Options) != 2 || ms.Highlighted != 0 {
			t.Fatalf("hidesPrompt:false numbered with statusLine + workflow row = (%+v, %v)", ms, ok)
		}

		unnumberedStatusLine := []string{
			"Opus now runs on usage credits. Switch models?",
			"❯ Continue with usage credits",
			"  Stay on Sonnet",
			"Enter to confirm · Esc to cancel",
			rule,
			"❯ ",
			rule,
			"  MYCC01 claude-opus-4-6 │ CTX ░░░░░░░░ 0%/500k │ $0.0000 │ ⚡BYPASS",
			"  ○ my-workflow 1/3 · 17m17s",
		}
		mus, ok := ClaudeDialogMenu(unnumberedStatusLine)
		if !ok || mus.Numbered || len(mus.Options) != 2 || mus.Highlighted != 0 {
			t.Fatalf("hidesPrompt:false unnumbered with statusLine + workflow row = (%+v, %v)", mus, ok)
		}

		unnumberedNoBoxStatusLine := []string{
			"Opus now runs on usage credits. Switch models?",
			"❯ Continue with usage credits",
			"  Stay on Sonnet",
			"Enter to confirm · Esc to cancel",
			"  MYCC01 claude-opus-4-6 │ CTX ░░░░░░░░ 0%/500k │ $0.0000 │ ⚡BYPASS",
			"  ○ my-workflow 1/3 · 17m17s",
		}
		munb, ok := ClaudeDialogMenu(unnumberedNoBoxStatusLine)
		if !ok || munb.Numbered || len(munb.Options) != 2 || munb.Highlighted != 0 {
			t.Fatalf("unnumbered no-box with statusLine + workflow row = (%+v, %v)", munb, ok)
		}
	})

	t.Run("bottom_status_row_and_footer_continuation_filters", func(t *testing.T) {
		for _, bad := range []string{
			"",
			"⏸ manual mode on · esc to interrupt · ← for agents",
			"✳ Thinking… (esc to interrupt)",
			"Working…",
			"Thinking…",
			"● Running 1 shell command…",
			"│ Added description │",
		} {
			if isClaudeBottomStatusRow(bad) {
				t.Errorf("isClaudeBottomStatusRow(%q) = true, want false", bad)
			}
		}
		for _, good := range []string{
			"? for shortcuts",
			"⏸ manual mode on · ? for shortcuts",
			"◐ medium · /effort",
			"MYCC01 claude-opus-4-6 │ CTX ░░░░░░░░ 0%/500k │ $0.0000 │ ⚡BYPASS",
			"○ my-workflow 1/3 · 17m17s",
		} {
			if !isClaudeBottomStatusRow(good) {
				t.Errorf("isClaudeBottomStatusRow(%q) = false, want true", good)
			}
		}

		for _, bad := range []string{
			"✶ Caramelizing… (1s · ↓ 20 tokens)",
			"✶ Caramelizing… (1s · ↓ 20",
			"✶ Caramelizing… (1s · ↑ 1.2k)",
			"Working…",
			"Thinking…",
			"✳ Thinking… (esc to interrupt)",
		} {
			if isDialogFooterContinuation(bad) {
				t.Errorf("isDialogFooterContinuation(%q) = true, want false", bad)
			}
		}
		for _, good := range []string{
			"Enter to select · ↑/↓ to navigate · Esc to cancel",
			"↑/↓",
			"↓/↑",
			"Not answered yet · ↓",
			"↓",
			"↓ after a second",
		} {
			if !isDialogFooterContinuation(good) {
				t.Errorf("isDialogFooterContinuation(%q) = false, want true", good)
			}
		}
	})

	t.Run("rejects_caramelizing_spinner_and_no_box_or_tail_denylist_rows", func(t *testing.T) {
		rejects := []struct {
			name  string
			lines []string
		}{
			{
				name: "numbered_above_caramelizing_spinner_and_empty_composer",
				lines: []string{
					"Switch model?",
					"❯ 1. Yes, switch to claude-sonnet-4-6",
					"  2. No, go back",
					"Enter to confirm · Esc to cancel",
					"✶ Caramelizing… (1s · ↓ 20 tokens)",
					rule,
					"❯ ",
					rule,
				},
			},
			{
				name: "numbered_no_box_followed_by_interrupt_banner",
				lines: []string{
					"Switch model?",
					"❯ 1. Yes, switch to claude-sonnet-4-6",
					"  2. No, go back",
					"Enter to confirm · Esc to cancel",
					"✳ Thinking… (esc to interrupt)",
				},
			},
			{
				name: "numbered_no_box_followed_by_wrapped_interrupt_banner",
				lines: []string{
					"Switch model?",
					"❯ 1. Yes, switch to claude-sonnet-4-6",
					"  2. No, go back",
					"Enter to confirm · Esc to cancel",
					"esc to",
					"interrupt",
				},
			},
			{
				name: "numbered_no_box_followed_by_composer_status_row",
				lines: []string{
					"Switch model?",
					"❯ 1. Yes, switch to claude-sonnet-4-6",
					"  2. No, go back",
					"Enter to confirm · Esc to cancel",
					"  Working…",
				},
			},
			{
				name: "numbered_no_box_followed_by_transcript_row",
				lines: []string{
					"Switch model?",
					"❯ 1. Yes, switch to claude-sonnet-4-6",
					"  2. No, go back",
					"Enter to confirm · Esc to cancel",
					"● Continuing with current model.",
				},
			},
			{
				name: "unnumbered_no_box_followed_by_composer_status_row",
				lines: []string{
					"Opus now runs on usage credits. Switch models?",
					"❯ Continue with usage credits",
					"  Stay on Sonnet",
					"Enter to confirm · Esc to cancel",
					"  Working…",
				},
			},
			{
				name: "empty_box_then_wrapped_model_switch_receipt",
				lines: []string{
					"Switch model?",
					"❯ 1. Yes, switch to claude-sonnet-4-6",
					"  2. No, go back",
					"Enter to confirm · Esc to cancel",
					rule,
					"❯ ",
					rule,
					"Set model",
					"to claude-sonnet-4-6 for this session only",
				},
			},
			{
				name: "empty_box_then_indented_bullet_transcript",
				lines: []string{
					"Switch model?",
					"❯ 1. Yes, switch to claude-sonnet-4-6",
					"  2. No, go back",
					"Enter to confirm · Esc to cancel",
					rule,
					"❯ ",
					rule,
					"  ● Done.",
				},
			},
			{
				name: "empty_box_then_composer_status_row",
				lines: []string{
					"Switch model?",
					"❯ 1. Yes, switch to claude-sonnet-4-6",
					"  2. No, go back",
					"Enter to confirm · Esc to cancel",
					rule,
					"❯ ",
					rule,
					"  Working…",
				},
			},
			{
				name: "empty_box_then_dashed_border",
				lines: []string{
					"Switch model?",
					"❯ 1. Yes, switch to claude-sonnet-4-6",
					"  2. No, go back",
					"Enter to confirm · Esc to cancel",
					rule,
					"❯ ",
					rule,
					"╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌",
				},
			},
			{
				name: "empty_box_then_prompt_or_selection_row",
				lines: []string{
					"Switch model?",
					"❯ 1. Yes, switch to claude-sonnet-4-6",
					"  2. No, go back",
					"Enter to confirm · Esc to cancel",
					rule,
					"❯ ",
					rule,
					"❯ next prompt",
				},
			},
			{
				name: "numbered_no_box_followed_by_claude_spinner_asterisk",
				lines: []string{
					"Switch model?",
					"Your next response will be slower and use more tokens",
					"❯ 1. Yes, switch to claude-sonnet-4-6",
					"  2. No, go back",
					"Enter to confirm · Esc to cancel",
					"✳ Thinking…",
				},
			},
			{
				name: "numbered_no_box_followed_by_claude_spinner_star_working",
				lines: []string{
					"Switch model?",
					"❯ 1. Yes, switch to claude-sonnet-4-6",
					"  2. No, go back",
					"Enter to confirm · Esc to cancel",
					"✶ Working…",
				},
			},
			{
				name: "numbered_no_box_followed_by_claude_spinner_diamond_loading",
				lines: []string{
					"Switch model?",
					"❯ 1. Yes, switch to claude-sonnet-4-6",
					"  2. No, go back",
					"Enter to confirm · Esc to cancel",
					"✢ Loading…",
				},
			},
			{
				name: "numbered_no_box_followed_by_claude_spinner_teardrop_thinking",
				lines: []string{
					"Switch model?",
					"❯ 1. Yes, switch to claude-sonnet-4-6",
					"  2. No, go back",
					"Enter to confirm · Esc to cancel",
					"✽ Thinking…",
				},
			},
			{
				name: "numbered_no_box_followed_by_claude_spinner_dot_thinking",
				lines: []string{
					"Switch model?",
					"❯ 1. Yes, switch to claude-sonnet-4-6",
					"  2. No, go back",
					"Enter to confirm · Esc to cancel",
					"· Thinking…",
				},
			},
			{
				name: "numbered_no_box_followed_by_caramelizing_token_spinner",
				lines: []string{
					"Switch model?",
					"Your next response will be slower and use more tokens",
					"❯ 1. Yes, switch to claude-sonnet-4-6",
					"  2. No, go back",
					"Enter to confirm · Esc to cancel",
					"✶ Caramelizing… (1s · ↓ 20 tokens)",
				},
			},
			{
				name: "empty_box_then_indented_claude_spinner",
				lines: []string{
					"Switch model?",
					"❯ 1. Yes, switch to claude-sonnet-4-6",
					"  2. No, go back",
					"Enter to confirm · Esc to cancel",
					rule,
					"❯ ",
					rule,
					"  ✳ Thinking…",
				},
			},
			{
				name: "empty_box_then_caramelizing_token_spinner",
				lines: []string{
					"Switch model?",
					"❯ 1. Yes, switch to claude-sonnet-4-6",
					"  2. No, go back",
					"Enter to confirm · Esc to cancel",
					rule,
					"❯ ",
					rule,
					"  ✶ Caramelizing… (1s · ↓ 20 tokens)",
				},
			},
			{
				name: "unnumbered_no_box_followed_by_indented_transcript_bullet",
				lines: []string{
					"Opus now runs on usage credits. Switch models?",
					"❯ Continue with usage credits",
					"  Stay on Sonnet",
					"  ● Continuing with Sonnet.",
				},
			},
			{
				name: "numbered_no_box_followed_by_borderless_echoed_prompt",
				lines: []string{
					"Do you want to proceed?",
					"❯ 1. Yes",
					"  2. No",
					"Enter to confirm · Esc to cancel",
					"❯ please fix the failing tests",
				},
			},
			{
				name: "numbered_no_box_followed_by_bare_borderless_prompt",
				lines: []string{
					"Do you want to proceed?",
					"❯ 1. Yes",
					"  2. No",
					"Enter to confirm · Esc to cancel",
					"❯ ",
				},
			},
		}
		for _, tc := range rejects {
			if m, ok := ClaudeDialogMenu(tc.lines); ok {
				t.Errorf("%s: unexpectedly parsed menu %+v", tc.name, m)
			}
		}
	})

	t.Run("historical_numbered_menu_falls_through_to_active_unnumbered_dialog", func(t *testing.T) {
		lines := []string{
			"Do you want to proceed?",
			"❯ 1. Yes",
			"  2. No",
			"Enter to confirm · Esc to cancel",
			"Opus now runs on usage credits. Switch models?",
			"❯ Continue with usage credits",
			"  Stay on Sonnet",
			"Enter to confirm · Esc to cancel",
		}
		m, ok := ClaudeDialogMenu(lines)
		if !ok || m.Numbered || len(m.Options) != 2 ||
			m.Options[0] != "Continue with usage credits" || m.Options[1] != "Stay on Sonnet" {
			t.Fatalf("ClaudeDialogMenu() = (%+v, %v), want active unnumbered usage-credits menu", m, ok)
		}
	})
}

func TestClaudeModelSwitchPromptUnnumberedSwitchModelConsent(t *testing.T) {
	t.Parallel()
	rule := "────────────────────────────────────────"
	for _, tc := range []struct {
		name  string
		lines []string
		want  ModelSwitchPromptKind
	}{
		{
			name: "unnumbered_switch_model_usage_credits_consent",
			lines: []string{
				"Switch model?",
				"Opus now runs on usage credits.",
				"❯ Continue with usage credits",
				"  Stay on Sonnet",
				"Enter to confirm · Esc to cancel",
			},
			want: ModelSwitchPromptConsent,
		},
		{
			name: "unnumbered_switch_model_usage_credits_consent_above_empty_composer_and_status",
			lines: []string{
				"Switch model?",
				"Opus now runs on usage credits.",
				"❯ Continue with usage credits",
				"  Stay on Sonnet",
				"Enter to confirm · Esc to cancel",
				rule,
				"❯ ",
				rule,
				"  ? for shortcuts",
			},
			want: ModelSwitchPromptConsent,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ClaudeModelSwitchPrompt(tc.lines); got != tc.want {
				t.Fatalf("ClaudeModelSwitchPrompt() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestClaudeDialogMenuCC21358TrustAndBypassDialogs(t *testing.T) {
	t.Parallel()
	rule := "────────────────────────────────────────────────────────────────────────"
	trustLines := []string{
		rule,
		" Trust this repository and your home folder?",
		"",
		" /tmp",
		" Opened from /tmp/work/ws",
		"",
		" Files here can run code without asking. Learn more",
		"",
		" ❯ No, exit",
		"   Yes, I trust this repository and my home folder",
		"",
		" enter to confirm · esc to cancel",
	}
	m, ok := ClaudeDialogMenu(trustLines)
	if !ok || m.Numbered || m.Highlighted != 0 || len(m.Options) != 2 ||
		m.Prompt != "Trust this repository and your home folder?" ||
		!strings.Contains(m.Detail, "/tmp") ||
		m.Options[0] != "No, exit" ||
		m.Options[1] != "Yes, I trust this repository and my home folder" {
		t.Fatalf("ClaudeDialogMenu(trustLines) = (%+v, %v), want active 2-option trust menu", m, ok)
	}

	bypassLines := []string{
		rule,
		"  WARNING: Claude Code running in Bypass Permissions mode",
		"",
		"  In Bypass Permissions mode, Claude Code will not ask for your approval before running potentially dangerous commands.",
		"",
		"  By proceeding, you accept all responsibility for actions taken while running in Bypass Permissions mode.",
		"",
		"  https://code.claude.com/docs/en/security",
		"",
		"  ❯ No, exit",
		"    Yes, I accept",
		"",
		"  enter to confirm · esc to cancel",
	}
	mb, ok := ClaudeDialogMenu(bypassLines)
	if !ok || mb.Numbered || mb.Highlighted != 0 || len(mb.Options) != 2 ||
		mb.Prompt != "WARNING: Claude Code running in Bypass Permissions mode" ||
		mb.Options[0] != "No, exit" || mb.Options[1] != "Yes, I accept" {
		t.Fatalf("ClaudeDialogMenu(bypassLines) = (%+v, %v), want active 2-option bypass menu", mb, ok)
	}

	// Unbordered trust/bypass dialogs (top horizontal rule scrolled off row 0) retain heading & target path.
	unborderedTrust, ok := ClaudeDialogMenu(trustLines[1:])
	if !ok || unborderedTrust.Prompt != "Trust this repository and your home folder?" || !strings.Contains(unborderedTrust.Detail, "/tmp") {
		t.Fatalf("ClaudeDialogMenu(unbordered trust) = (%+v, %v), want heading & path preserved", unborderedTrust, ok)
	}
	unborderedBypass, ok := ClaudeDialogMenu(bypassLines[1:])
	if !ok || unborderedBypass.Prompt != "WARNING: Claude Code running in Bypass Permissions mode" || !strings.Contains(unborderedBypass.Detail, "https://code.claude.com/docs/en/security") {
		t.Fatalf("ClaudeDialogMenu(unbordered bypass) = (%+v, %v), want heading & detail preserved", unborderedBypass, ok)
	}

	// Numbered scrollback menus without a composer box followed by plain prose/output must be rejected.
	staleScrollback := []string{
		"Switch model?",
		"❯ 1. Yes, switch to claude-sonnet-4-6",
		"  2. No, go back",
		"Enter to confirm · Esc to cancel",
		"Added description to README.md",
	}
	if ms, ok := ClaudeDialogMenu(staleScrollback); ok {
		t.Fatalf("stale numbered scrollback menu accepted: %+v", ms)
	}
}
