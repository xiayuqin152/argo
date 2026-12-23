package providers

import (
	"strings"
	"testing"
)

func TestPromptSuggestion(t *testing.T) {
	t.Parallel()
	rule := strings.Repeat("─", 60)

	cases := []struct {
		name    string
		engine  string
		lines   []string
		dimRows []int
		want    string
	}{
		{
			name:    "claude_cjk_suggestion",
			engine:  "claude",
			lines:   []string{"● Done.", rule, "❯ 推送并合并 PR", rule, "  ? for shortcuts"},
			dimRows: []int{2},
			want:    "推送并合并 PR",
		},
		{
			name:    "claude_english_suggestion",
			engine:  "claude",
			lines:   []string{"● Fixed the bug.", rule, "❯ Run the unit tests", rule, "  status"},
			dimRows: []int{2},
			want:    "Run the unit tests",
		},
		{
			name:    "empty_engine_matches_claude_box",
			engine:  "",
			lines:   []string{"● Done.", rule, "❯ Commit the changes", rule},
			dimRows: []int{2},
			want:    "Commit the changes",
		},
		{
			name:    "claude_bordered_suggestion",
			engine:  "claude",
			lines:   []string{"╭" + strings.Repeat("─", 30) + "╮", "│ ❯ 推送并合并 PR              │", "╰" + strings.Repeat("─", 30) + "╯"},
			dimRows: []int{1},
			want:    "推送并合并 PR",
		},
		{
			name:    "claude_wrapped_english_suggestion",
			engine:  "claude",
			lines:   []string{rule, "❯ Run the unit tests in", "  internal/server and commit", rule, "  status"},
			dimRows: []int{1, 2},
			want:    "Run the unit tests in internal/server and commit",
		},
		{
			name:    "claude_wrapped_path_and_hyphen",
			engine:  "claude",
			lines:   []string{rule, "❯ Check internal/agent/", "  providers/composer.go for post-", "  turn bugs", rule},
			dimRows: []int{1, 2, 3},
			want:    "Check internal/agent/providers/composer.go for post-turn bugs",
		},
		{
			name:    "claude_wrapped_cjk_suggestion",
			engine:  "claude",
			lines:   []string{rule, "❯ 推送当前分支并创建 PR 合并到主", "  分支", rule},
			dimRows: []int{1, 2},
			want:    "推送当前分支并创建 PR 合并到主分支",
		},
		{
			name:    "claude_wrapped_bordered_suggestion",
			engine:  "claude",
			lines:   []string{"╭" + strings.Repeat("─", 28) + "╮", "│ ❯ Run tests in             │", "│   internal/server          │", "╰" + strings.Repeat("─", 28) + "╯"},
			dimRows: []int{1, 2},
			want:    "Run tests in internal/server",
		},
		{
			name:    "claude_strips_right_aligned_tab_hint",
			engine:  "claude",
			lines:   []string{rule, "❯ 推送并合并 PR            tab to accept", rule},
			dimRows: []int{1},
			want:    "推送并合并 PR",
		},
		{
			name:    "claude_strips_right_aligned_combined_hint",
			engine:  "claude",
			lines:   []string{rule, "❯ Run go test ./...      tab to accept · ↵ send", rule},
			dimRows: []int{1},
			want:    "Run go test ./...",
		},
		{
			name:    "claude_strips_right_aligned_enter_hint",
			engine:  "claude",
			lines:   []string{rule, "❯ Check git diff   ↵ send", rule},
			dimRows: []int{1},
			want:    "Check git diff",
		},
		{
			name:    "claude_collapses_tabs_and_extra_spaces",
			engine:  "claude",
			lines:   []string{rule, "❯  Run\tgo   test   ./internal/ptyd/...  ", rule},
			dimRows: []int{1},
			want:    "Run go test ./internal/ptyd/...",
		},
		{
			name:    "codex_borderless_suggestion",
			engine:  "codex",
			lines:   []string{"• Done.", "› Run go test ./...", "", "  ? for shortcuts"},
			dimRows: []int{1},
			want:    "Run go test ./...",
		},
		{
			name:    "codex_wrapped_suggestion",
			engine:  "codex",
			lines:   []string{"• Done.", "› Run unit tests in", "  internal/server", "", "  ? for shortcuts"},
			dimRows: []int{1, 2},
			want:    "Run unit tests in internal/server",
		},
		{
			name:    "codex_boxed_suggestion",
			engine:  "codex",
			lines:   []string{rule, "› 补齐单元测试", rule, "  ? for shortcuts"},
			dimRows: []int{1},
			want:    "补齐单元测试",
		},
		{
			name:    "reject_codex_static_placeholder_1",
			engine:  "codex",
			lines:   []string{"", "› Ask Codex to do anything", "", "  ? for shortcuts"},
			dimRows: []int{1},
			want:    "",
		},
		{
			name:    "reject_codex_static_placeholder_2",
			engine:  "codex",
			lines:   []string{"", "› Ask Codex anything", "", "  ? for shortcuts"},
			dimRows: []int{1},
			want:    "",
		},
		{
			name:    "reject_claude_try_double_quote",
			engine:  "claude",
			lines:   []string{rule, `❯ Try "how do I log an error?"`, rule},
			dimRows: []int{1},
			want:    "",
		},
		{
			name:    "reject_claude_try_curly_quote",
			engine:  "claude",
			lines:   []string{rule, "❯ Try “refactor server.go”", rule},
			dimRows: []int{1},
			want:    "",
		},
		{
			name:    "reject_claude_try_single_quote",
			engine:  "claude",
			lines:   []string{rule, "❯ try 'explain this repo'", rule},
			dimRows: []int{1},
			want:    "",
		},
		{
			name:    "reject_press_up_to_edit_queued",
			engine:  "claude",
			lines:   []string{rule, "❯ Press up to edit queued messages", rule},
			dimRows: []int{1},
			want:    "",
		},
		{
			name:    "reject_press_enter_to_edit",
			engine:  "claude",
			lines:   []string{rule, "❯ Press Enter to edit", rule},
			dimRows: []int{1},
			want:    "",
		},
		{
			name:    "reject_taking_your_message_back",
			engine:  "claude",
			lines:   []string{rule, "❯ Taking your message back...", rule},
			dimRows: []int{1},
			want:    "",
		},
		{
			name:    "reject_message_at",
			engine:  "claude",
			lines:   []string{rule, "❯ Message @worker-1", rule},
			dimRows: []int{1},
			want:    "",
		},
		{
			name:    "reject_type_your_message",
			engine:  "claude",
			lines:   []string{rule, "❯ Type your message here", rule},
			dimRows: []int{1},
			want:    "",
		},
		{
			name:    "reject_write_a_message",
			engine:  "claude",
			lines:   []string{rule, "❯ Write a message...", rule},
			dimRows: []int{1},
			want:    "",
		},
		{
			name:    "reject_ask_anything",
			engine:  "claude",
			lines:   []string{rule, "❯ Ask anything", rule},
			dimRows: []int{1},
			want:    "",
		},
		{
			name:    "reject_ask_claude",
			engine:  "claude",
			lines:   []string{rule, "❯ Ask Claude anything", rule},
			dimRows: []int{1},
			want:    "",
		},
		{
			name:    "reject_shortcuts_hint",
			engine:  "claude",
			lines:   []string{rule, "❯ ? for shortcuts", rule},
			dimRows: []int{1},
			want:    "",
		},
		{
			name:    "reject_pure_tab_to_accept",
			engine:  "claude",
			lines:   []string{rule, "❯ tab to accept", rule},
			dimRows: []int{1},
			want:    "",
		},
		{
			name:    "reject_non_dim_user_draft",
			engine:  "claude",
			lines:   []string{rule, "❯ Run the unit tests", rule},
			dimRows: nil,
			want:    "",
		},
		{
			name:    "reject_dim_prompt_with_non_dim_continuation",
			engine:  "claude",
			lines:   []string{rule, "❯ Run the unit tests", "  user typed line", rule},
			dimRows: []int{1},
			want:    "",
		},
		{
			name:    "reject_permission_dialog_screen",
			engine:  "claude",
			lines:   []string{"Do you want to proceed?", "❯ 1. Yes", "  2. No", "Esc to cancel"},
			dimRows: []int{1},
			want:    "",
		},
		{
			name:    "reject_busy_working_screen",
			engine:  "claude",
			lines:   []string{"✻ Thinking… (esc to interrupt)", rule, "❯ Run tests", rule},
			dimRows: []int{2},
			want:    "",
		},
		{
			name:    "reject_empty_prompt",
			engine:  "claude",
			lines:   []string{rule, "❯ ", rule},
			dimRows: []int{1},
			want:    "",
		},
		{
			name:    "reject_over_200_runes",
			engine:  "claude",
			lines:   []string{rule, "❯ " + strings.Repeat("测", 201), rule},
			dimRows: []int{1},
			want:    "",
		},
		{
			name:    "accept_exact_200_runes",
			engine:  "claude",
			lines:   []string{rule, "❯ " + strings.Repeat("测", 200), rule},
			dimRows: []int{1},
			want:    strings.Repeat("测", 200),
		},
		{
			name:    "reject_unsupported_engine",
			engine:  "gemini",
			lines:   []string{rule, "❯ Run tests", rule},
			dimRows: []int{1},
			want:    "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := PromptSuggestion(tc.engine, tc.lines, tc.dimRows); got != tc.want {
				t.Fatalf("PromptSuggestion(%q) = %q, want %q", tc.engine, got, tc.want)
			}
		})
	}
}
