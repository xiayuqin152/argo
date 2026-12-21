package providers

import "testing"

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
}
