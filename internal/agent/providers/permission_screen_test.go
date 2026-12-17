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
	if !ok || menu2.Fingerprint != menu.Fingerprint || menu2.Highlighted != 1 {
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
