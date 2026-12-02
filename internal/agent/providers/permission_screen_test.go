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
