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
		{
			name: "narrow_wrapped_cache_notice_without_footer",
			lines: []string{
				"Switch model?",
				"Your next response will be",
				"slower and use more",
				"tokens",
				"",
				"This conversation is cached",
				"for the current model.",
				"Switching to claude-sonnet-4-6",
				"means the full history gets",
				"re-read.",
				"❯ 1. Yes, switch to",
				"  claude-sonnet-4-6",
				"  2. No, go back",
			},
			want: ModelSwitchPromptConfirmCache,
		},
		{
			name: "not_answered_yet_footer_overlay",
			lines: []string{
				"Switch model?",
				"❯ 1. Yes, switch to claude-sonnet-4-6",
				"  2. No, go back",
				"Not answered yet · wait a second, then press again",
			},
			want: ModelSwitchPromptConfirmCache,
		},
		{
			name: "not_answered_yet_down_arrow_footer",
			lines: []string{
				"Switch model?",
				"❯ 1. Yes, switch to claude-sonnet-4-6",
				"  2. No, go back",
				"Not answered yet · ↓ after a second",
			},
			want: ModelSwitchPromptConfirmCache,
		},
		{
			name: "hides_prompt_false_composer_below_active_footer",
			lines: []string{
				"Switch model?",
				"Your next response will be slower and use more tokens",
				"❯ 1. Yes, switch to claude-sonnet-4-6",
				"  2. No, go back",
				"Enter to confirm · Esc to cancel",
				"──────────────────────────────────────────────",
				"❯ ",
				"──────────────────────────────────────────────",
			},
			want: ModelSwitchPromptConfirmCache,
		},
		{
			name: "hides_prompt_false_not_answered_yet_above_composer",
			lines: []string{
				"Switch model?",
				"❯ 1. Yes, switch to claude-sonnet-4-6",
				"  2. No, go back",
				"Not answered yet · wait a second, then press again",
				"──────────────────────────────────────────────",
				"❯ ",
				"──────────────────────────────────────────────",
			},
			want: ModelSwitchPromptConfirmCache,
		},
		{
			name: "stale_with_footer_and_set_model_receipt_rejected",
			lines: []string{
				"Switch model?",
				"❯ 1. Yes, switch to claude-sonnet-4-6",
				"  2. No, go back",
				"Enter to confirm · Esc to cancel",
				"Set model to claude-sonnet-4-6 for this session only",
				"──────────────────────────────────────────────",
				"❯ ",
				"──────────────────────────────────────────────",
			},
			want: ModelSwitchPromptNone,
		},
		{
			name: "stale_with_kept_model_receipt_rejected",
			lines: []string{
				"Switch model?",
				"❯ 1. Yes, switch to claude-sonnet-4-6",
				"  2. No, go back",
				"Enter to confirm · Esc to cancel",
				"Kept model as claude-opus-4-6",
				"──────────────────────────────────────────────",
				"❯ ",
				"──────────────────────────────────────────────",
			},
			want: ModelSwitchPromptNone,
		},
		{
			name: "stale_without_footer_above_prompt_rejected",
			lines: []string{
				"Switch model?",
				"Your next response will be slower and use more tokens",
				"❯ 1. Yes, switch to claude-sonnet-4-6",
				"  2. No, go back",
				"──────────────────────────────────────────────",
				"❯ ",
				"──────────────────────────────────────────────",
			},
			want: ModelSwitchPromptNone,
		},
		{
			name: "term_linux_ascii_pointer_and_nbsp",
			lines: []string{
				"Switch model?",
				"This conversation is cached for the current model.",
				string(rune(0x00a0)) + ">" + string(rune(0x00a0)) + "1. Yes, switch to claude-sonnet-4-6",
				"  2. No, go back",
				"Enter to confirm · Esc to cancel",
			},
			want: ModelSwitchPromptConfirmCache,
		},
		{
			name: "screen_reader_yn_cache_confirm",
			lines: []string{
				"Switch model?",
				"Your next response will be slower and use more tokens",
				"y. Yes, switch to claude-sonnet-4-6",
				"n. No, go back",
				"Enter y/n:",
			},
			want: ModelSwitchPromptConfirmCacheYN,
		},
		{
			name: "screen_reader_yn_hook_ask_blocks_fast",
			lines: []string{
				"Switch model?",
				"A PreModelSwitch hook asked you to confirm",
				"y. Yes, switch to claude-opus-4-6",
				"n. No, go back",
				"Enter y/n:",
			},
			want: ModelSwitchPromptHookAsk,
		},
		{
			name: "kxn_unnumbered_usage_credits_consent",
			lines: []string{
				"Opus now runs on usage credits. Switch models?",
				"❯ Continue with usage credits",
				"  Stay on Sonnet",
			},
			want: ModelSwitchPromptConsent,
		},
		{
			name: "kxn_unnumbered_usage_credits_with_not_answered_yet",
			lines: []string{
				"Opus now runs on usage credits. Switch models?",
				"❯ Continue with usage credits",
				"  Stay on Sonnet",
				"Not answered yet · wait a second, then press again",
			},
			want: ModelSwitchPromptConsent,
		},
		{
			name: "usage_credits_transcript_prose_above_idle_prompt_ignored",
			lines: []string{
				"● Opus uses usage credits on this plan.",
				"──────────────────────────────────────────────",
				"❯ ",
				"──────────────────────────────────────────────",
			},
			want: ModelSwitchPromptNone,
		},
		{
			name: "expanded_30_line_dialog_window",
			lines: []string{
				"Switch model?",
				"Your next response will be slower and use more tokens",
				"",
				"This conversation is cached for the current model.",
				"Switching to claude-sonnet-4-6 means the full history",
				"gets re-read.",
				"",
				"❯ 1. Yes, switch to claude-sonnet-4-6",
				"  2. No, go back",
				"",
				"Enter to confirm · Esc to cancel",
				"",
				"──────────────────────────────────────────────",
				"❯ ",
				"──────────────────────────────────────────────",
				"line 15", "line 16", "line 17", "line 18", "line 19",
				"line 20", "line 21", "line 22", "line 23", "line 24",
				"line 25", "line 26",
			},
			want: ModelSwitchPromptConfirmCache,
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
