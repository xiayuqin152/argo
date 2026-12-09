package providers

import "testing"

func TestClaudeModelSwitchPrompt(t *testing.T) {
	cases := []struct {
		name  string
		lines []string
		want  ModelSwitchPromptKind
	}{
		{
			name: "cache_reread_confirm_focused",
			lines: []string{
				"Some earlier assistant response",
				"──────────────────────────────────────────────",
				"Switch model?",
				"Your next response will be slower and use more tokens",
				"",
				"This conversation is cached for the current model. Switching to claude-sonnet-4-6 means the full history gets re-read.",
				"",
				"❯ 1. Yes, switch to claude-sonnet-4-6",
				"  2. No, go back",
				"",
				"Enter to confirm · Esc to cancel",
			},
			want: ModelSwitchPromptConfirmCache,
		},
		{
			name: "narrow_wrapped_with_footer",
			lines: []string{
				"Switch model?",
				"This conversation is cached for the",
				"current model.",
				"❯ 1. Yes, switch to gemini-4-neon",
				"  2. No, go back",
				"Enter to confirm · Esc to cancel",
			},
			want: ModelSwitchPromptConfirmCache,
		},
		{
			name: "cancel_focused_never_auto_confirms",
			lines: []string{
				"Switch model?",
				"Your next response will be slower and use more tokens",
				"  1. Yes, switch to claude-sonnet-4-6",
				"❯ 2. No, go back",
				"Enter to confirm · Esc to cancel",
			},
			want: ModelSwitchPromptNone,
		},
		{
			name: "premodelswitch_hook_ask_blocks_fast",
			lines: []string{
				"Switch model?",
				"A PreModelSwitch hook asked you to confirm",
				"Org policy check before switching",
				"❯ 1. Yes, switch to claude-opus-4-6",
				"  2. No, go back",
				"Enter to confirm · Esc to cancel",
			},
			want: ModelSwitchPromptHookAsk,
		},
		{
			name: "usage_credits_consent_blocks_fast",
			lines: []string{
				"Fable now runs on usage credits. Switch models?",
				"❯ 1. Continue with usage credits",
				"  2. Stay on Sonnet",
				"Enter to confirm · Esc to cancel",
			},
			want: ModelSwitchPromptConsent,
		},
		{
			name: "permission_dialog_rejected",
			lines: []string{
				"Switch model?",
				"Do you want to proceed?",
				"❯ 1. Yes, switch to bash",
				"  2. No, go back",
			},
			want: ModelSwitchPromptNone,
		},
		{
			name: "stale_scrollback_above_idle_prompt",
			lines: []string{
				"Switch model?",
				"Your next response will be slower and use more tokens",
				"❯ 1. Yes, switch to claude-sonnet-4-6",
				"  2. No, go back",
				"Set model to claude-sonnet-4-6 for this session only",
				"──────────────────────────────────────────────",
				"❯ ",
				"──────────────────────────────────────────────",
			},
			want: ModelSwitchPromptNone,
		},
		{
			name: "empty_screen",
			lines: []string{
				"",
				"❯ ",
			},
			want: ModelSwitchPromptNone,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ClaudeModelSwitchPrompt(tc.lines); got != tc.want {
				t.Fatalf("ClaudeModelSwitchPrompt() = %v, want %v", got, tc.want)
			}
		})
	}
}
