package providers

import (
	"strings"
	"testing"
)

func TestClaudeEmptyPlaceholderAndQueuedHints(t *testing.T) {
	t.Parallel()
	rule := strings.Repeat("─", 60)

	placeholderLines := []struct {
		name  string
		lines []string
		x, y  int
	}{
		{
			name:  "queued_edit_short",
			lines: []string{"✻ Thinking… (esc to interrupt)", rule, "❯ Press up to edit queued messages", rule, "  status"},
			x:     36, y: 2,
		},
		{
			name:  "queued_edit_enter_now",
			lines: []string{"✻ Working… (esc to interrupt)", rule, "❯ Press up to edit queued messages, Enter to send them now", rule, "  status"},
			x:     58, y: 2,
		},
		{
			name:  "queued_edit_colon",
			lines: []string{rule, "❯ Press up to edit queued messages:", rule},
			x:     37, y: 1,
		},
		{
			name:  "queued_edit_ellipsis",
			lines: []string{rule, "❯ Press up to edit queued messages…", rule},
			x:     37, y: 1,
		},
		{
			name:  "queued_select_then_enter",
			lines: []string{"✻ Thinking… (esc to interrupt)", rule, "❯ Press up to select a queued message, then Enter to edit it", rule},
			x:     62, y: 2,
		},
		{
			name:  "queued_select_or_send_now",
			lines: []string{"✻ Thinking… (esc to interrupt)", rule, "❯ Press up to select a queued message to edit, or Enter to send them now", rule},
			x:     74, y: 2,
		},
		{
			name:  "queued_enter_edit_selected",
			lines: []string{"✻ Thinking… (esc to interrupt)", rule, "❯ Press Enter to edit the selected message", rule},
			x:     44, y: 2,
		},
		{
			name:  "queued_taking_message_back_unicode_ellipsis",
			lines: []string{rule, "❯ Taking your message back…", rule},
			x:     29, y: 1,
		},
		{
			name:  "queued_taking_message_back_ascii_ellipsis",
			lines: []string{rule, "❯ Taking your message back...", rule},
			x:     31, y: 1,
		},
		{
			name:  "idle_try_double_quote",
			lines: []string{rule, `❯ Try "fix lint errors"`, rule},
			x:     25, y: 1,
		},
		{
			name:  "idle_try_curly_double_quote",
			lines: []string{rule, "❯ Try “refactor server.go”", rule},
			x:     28, y: 1,
		},
		{
			name:  "idle_try_single_quote",
			lines: []string{rule, "❯ try 'explain this package'", rule},
			x:     30, y: 1,
		},
		{
			name:  "idle_try_curly_single_quote",
			lines: []string{rule, "❯ Try ‘check tests’", rule},
			x:     21, y: 1,
		},
		{
			name:  "idle_message_at_unicode_ellipsis",
			lines: []string{rule, "❯ Message @worker-1…", rule},
			x:     22, y: 1,
		},
		{
			name:  "idle_message_at_ascii_ellipsis",
			lines: []string{rule, "❯ Message @worker-1...", rule},
			x:     24, y: 1,
		},
		{
			name:  "wrapped_queued_edit_2lines",
			lines: []string{"✻ Thinking… (esc to interrupt)", rule, "❯ Press up to edit queued", "  messages", rule},
			x:     10, y: 3,
		},
		{
			name:  "wrapped_queued_edit_enter_now_2lines",
			lines: []string{"✻ Thinking… (esc to interrupt)", rule, "❯ Press up to edit queued messages,", "  Enter to send them now", rule},
			x:     24, y: 3,
		},
		{
			name:  "wrapped_queued_select_2lines",
			lines: []string{rule, "❯ Press up to select a queued", "  message, then Enter to edit it", rule},
			x:     32, y: 2,
		},
		{
			name:  "wrapped_queued_select_after_message_2lines",
			lines: []string{rule, "❯ Press up to select a queued message", "  to edit, or Enter to send them now", rule},
			x:     36, y: 2,
		},
		{
			name:  "wrapped_queued_enter_selected_2lines",
			lines: []string{rule, "❯ Press Enter to edit the", "  selected message", rule},
			x:     18, y: 2,
		},
		{
			name:  "wrapped_taking_back_2lines",
			lines: []string{rule, "❯ Taking your message", "  back…", rule},
			x:     7, y: 2,
		},
		{
			name:  "wrapped_try_quote_2lines",
			lines: []string{rule, `❯ Try "fix lint in`, `  internal/server"`, rule},
			x:     18, y: 2,
		},
		{
			name: "wrapped_side_bordered_queued_edit_2lines",
			lines: []string{
				"╭" + strings.Repeat("─", 28) + "╮",
				"│ ❯ Press up to edit queued  │",
				"│   messages                 │",
				"╰" + strings.Repeat("─", 28) + "╯",
			},
			x: 12, y: 2,
		},
	}

	for _, tc := range placeholderLines {
		t.Run(tc.name, func(t *testing.T) {
			for _, dimCase := range []struct {
				label string
				dim   []int
			}{
				{"nil_dimRows", nil},
				{"empty_dimRows", []int{}},
			} {
				if !ClaudeInputBoxEmptyWithDim(tc.lines, dimCase.dim) {
					t.Errorf("%s (%s): ClaudeInputBoxEmptyWithDim = false, want true", tc.name, dimCase.label)
				}
				if ComposerDraftFull("claude", tc.lines, tc.x, tc.y, false, dimCase.dim) {
					t.Errorf("%s (%s): ComposerDraftFull = true, want false", tc.name, dimCase.label)
				}
			}
		})
	}

	// Older ptyd where reverse-video cell 0 kept row 1 out of dimRows while wrapped row 2 was dim.
	partialDimLines := []string{rule, "❯ Press up to edit queued", "  messages", rule}
	if !ClaudeInputBoxEmptyWithDim(partialDimLines, []int{2}) {
		t.Fatal("wrapped queued placeholder with dim row 2 only: ClaudeInputBoxEmptyWithDim = false, want true")
	}
	if ComposerDraftFull("claude", partialDimLines, 10, 2, false, []int{2}) {
		t.Fatal("wrapped queued placeholder with dim row 2 only: ComposerDraftFull = true, want false")
	}
	// Cursor parked on row 1 of wrapped placeholder must also not report a draft.
	if ComposerDraftFull("claude", partialDimLines, 20, 1, false, nil) {
		t.Fatal("wrapped queued placeholder with cursor on row 1: ComposerDraftFull = true, want false")
	}
}

func TestClaudeQueuedHintsNeverReturnPromptSuggestion(t *testing.T) {
	t.Parallel()
	rule := strings.Repeat("─", 60)

	cases := []struct {
		name    string
		lines   []string
		dimRows []int
	}{
		{
			name:    "edit_queued_messages",
			lines:   []string{"● Done.", rule, "❯ Press up to edit queued messages", rule},
			dimRows: []int{2},
		},
		{
			name:    "edit_queued_messages_send_now",
			lines:   []string{"● Done.", rule, "❯ Press up to edit queued messages, Enter to send them now", rule},
			dimRows: []int{2},
		},
		{
			name:    "select_queued_message_then_enter",
			lines:   []string{"● Done.", rule, "❯ Press up to select a queued message, then Enter to edit it", rule},
			dimRows: []int{2},
		},
		{
			name:    "select_queued_message_or_send_now",
			lines:   []string{"● Done.", rule, "❯ Press up to select a queued message to edit, or Enter to send them now", rule},
			dimRows: []int{2},
		},
		{
			name:    "press_enter_edit_selected",
			lines:   []string{"● Done.", rule, "❯ Press Enter to edit the selected message", rule},
			dimRows: []int{2},
		},
		{
			name:    "taking_message_back",
			lines:   []string{"● Done.", rule, "❯ Taking your message back…", rule},
			dimRows: []int{2},
		},
		{
			name:    "wrapped_select_queued_message",
			lines:   []string{"● Done.", rule, "❯ Press up to select a queued", "  message, then Enter to edit it", rule},
			dimRows: []int{2, 3},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := PromptSuggestion("claude", tc.lines, tc.dimRows); got != "" {
				t.Fatalf("PromptSuggestion(%s) = %q, want empty", tc.name, got)
			}
		})
	}
}

func TestClaudeEmptyPlaceholderRejectsRealUserDrafts(t *testing.T) {
	t.Parallel()
	rule := strings.Repeat("─", 60)

	cases := []struct {
		name        string
		lines       []string
		dimRows     []int
		x, y        int
		expectDraft bool
	}{
		{
			name:    "press_up_to_my_branch",
			lines:   []string{rule, "❯ press up to my branch", rule},
			dimRows: nil,
			x:       23, y: 1,
			expectDraft: true,
		},
		{
			name:    "try_running_make_test",
			lines:   []string{rule, "❯ try running make test", rule},
			dimRows: nil,
			x:       23, y: 1,
			expectDraft: true,
		},
		{
			name:    "message_at_without_ellipsis",
			lines:   []string{rule, "❯ message @alice please review", rule},
			dimRows: nil,
			x:       30, y: 1,
			expectDraft: true,
		},
		{
			name:    "image_chip_with_follow_up",
			lines:   []string{rule, "❯ [Image #1] follow up", rule},
			dimRows: nil,
			x:       22, y: 1,
			expectDraft: true,
		},
		{
			name:    "chinese_follow_up",
			lines:   []string{rule, "❯ 继续处理第二项", rule},
			dimRows: nil,
			x:       16, y: 1,
			expectDraft: true,
		},
		{
			name:    "multiline_real_draft",
			lines:   []string{rule, "❯ follow up line 1", "  follow up line 2", rule},
			dimRows: nil,
			x:       18, y: 2,
			expectDraft: true,
		},
		{
			name:    "multiline_empty_line1_non_dim_line2",
			lines:   []string{rule, "❯ ", "  follow up message", rule},
			dimRows: nil,
			x:       19, y: 2,
			expectDraft: true,
		},
		{
			name:    "multiline_empty_line1_placeholder_text_line2",
			lines:   []string{rule, "❯ ", "  Press up to edit queued messages", rule},
			dimRows: nil,
			x:       34, y: 2,
			expectDraft: true,
		},
		{
			name:    "multiline_dim_line1_non_dim_line2",
			lines:   []string{rule, `❯ Try "fix lint"`, "  follow up message", rule},
			dimRows: []int{1},
			x:       19, y: 2,
			expectDraft: true,
		},
		{
			name:    "multiline_non_dim_line1_dim_line2",
			lines:   []string{rule, "❯ follow up message", "  ghost continuation", rule},
			dimRows: []int{2},
			x:       19, y: 1,
			expectDraft: true,
		},
		{
			name:    "multiline_non_dim_line1_blank_line2",
			lines:   []string{rule, "❯ follow up message", "  ", rule},
			dimRows: nil,
			x:       19, y: 1,
			expectDraft: true,
		},
		{
			name:    "multiline_closed_try_with_trailing_user_line",
			lines:   []string{rule, `❯ Try "fix lint"`, "  follow up message", rule},
			dimRows: nil,
			x:       19, y: 2,
			expectDraft: true,
		},
		{
			name:    "multiline_complete_queued_hint_with_trailing_user_line",
			lines:   []string{rule, "❯ Press up to edit queued messages", "  follow up message", rule},
			dimRows: nil,
			x:       19, y: 2,
			expectDraft: true,
		},
		{
			name:    "multiline_complete_queued_hint_trailing_line_cursor_on_row1",
			lines:   []string{rule, "❯ Press up to edit queued messages", "  follow up message", rule},
			dimRows: nil,
			x:       34, y: 1,
			expectDraft: true,
		},
		{
			name:    "multiline_blank_shift_enter_draft",
			lines:   []string{rule, "❯ ", "  ", rule},
			dimRows: nil,
			x:       2, y: 2,
			expectDraft: false, // blank continuation row has no visible text for ComposerDraftFull
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if ClaudeInputBoxEmptyWithDim(tc.lines, tc.dimRows) {
				t.Errorf("%s: ClaudeInputBoxEmptyWithDim = true, want false", tc.name)
			}
			if got := ComposerDraftFull("claude", tc.lines, tc.x, tc.y, false, tc.dimRows); got != tc.expectDraft {
				t.Errorf("%s: ComposerDraftFull = %v, want %v", tc.name, got, tc.expectDraft)
			}
		})
	}
}
