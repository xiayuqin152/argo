package providers

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"loom/internal/agent/model"
)

// BG158-01: which question a several-question dialog shows, read from the
// real screens of Claude Code 2.1.289 and Codex 0.163.0-alpha.5 (testdata/
// dialogs: raw PTY output of the probes rendered with ptyd's emulator).
func TestQuestionOnScreen(t *testing.T) {
	screen := func(name string) []string {
		b, err := os.ReadFile(filepath.Join("testdata", "dialogs", name))
		if err != nil {
			t.Fatal(err)
		}
		return strings.Split(string(b), "\n")
	}
	three := []model.AskItem{{Text: "Which module should change?"}, {Text: "Add a feature flag?"}, {Text: "Where do the tests go?"}}
	narrow := []model.AskItem{{Text: "Which module should change first, given that the API layer and the page both read the same configuration file?"}, {Text: "Add a feature flag?"}}
	two := three[:2]
	codexNarrow := []model.AskItem{
		{Text: "Which module should change first, given that the API layer and the page both read the same configuration file?"},
		{Text: "Should the new behaviour sit behind a feature flag that is off by default until the rollout is complete?"}}
	// The real Codex screen with the blank row above the options removed:
	// the question also ends at the first option row.
	tight := func(lines []string) []string {
		out := []string{}
		for i, l := range lines {
			if l == "" && i+1 < len(lines) && strings.Contains(lines[i+1], "› 1.") {
				continue
			}
			out = append(out, l)
		}
		return out
	}
	for _, c := range []struct {
		name, engine, file string
		items              []model.AskItem
		want               DialogPosition
		ok                 bool
	}{
		{"claude first", "claude", "claude-q1.txt", three, DialogPosition{Index: 0, Answered: []bool{false, false, false}}, true},
		{"claude second after a number", "claude", "claude-q2.txt", three, DialogPosition{Index: 1, Answered: []bool{true, false, false}}, true},
		{"claude back on the first with ←", "claude", "claude-back-to-q1.txt", three, DialogPosition{Index: 0, Answered: []bool{true, false, false}}, true},
		{"claude third, blank rows in between", "claude", "claude-q3.txt", three, DialogPosition{Index: 2, Answered: []bool{true, true, false}}, true},
		{"claude review page", "claude", "claude-review.txt", three, DialogPosition{Review: true, Answered: []bool{true, true, true}}, true},
		{"claude wrapped question in a narrow terminal", "claude", "claude-narrow-q1.txt", narrow, DialogPosition{Index: 0, Answered: []bool{false, false}}, true},
		{"codex first", "codex", "codex-q1.txt", two, DialogPosition{Index: 0}, true},
		{"codex second", "codex", "codex-q2.txt", two, DialogPosition{Index: 1}, true},
		// BG189-01: a question wider than the pane wraps onto several rows.
		{"codex wrapped question in a narrow terminal", "codex", "codex-narrow-q1.txt", codexNarrow, DialogPosition{Index: 0}, true},
		{"codex wrapped second question", "codex", "codex-narrow-q2.txt", codexNarrow, DialogPosition{Index: 1}, true},
		{"codex wrapped question (no blank row)", "codex", "codex-narrow-q1.txt", codexNarrow, DialogPosition{Index: 0}, true},
		{"codex wrapped question of another request", "codex", "codex-narrow-q1.txt", []model.AskItem{{Text: "Which module should change first?"}, codexNarrow[1]}, DialogPosition{}, false},
		// Cannot tell: another request's dialog, a count that does not match,
		// two questions with the same text, no dialog at all.
		{"claude other questions", "claude", "claude-q2.txt", []model.AskItem{{Text: "x?"}, {Text: "y?"}, {Text: "z?"}}, DialogPosition{}, false},
		{"claude tab count differs", "claude", "claude-q1.txt", two, DialogPosition{}, false},
		{"claude same text twice", "claude", "claude-q2.txt", []model.AskItem{{Text: "Add a feature flag?"}, {Text: "Add a feature flag?"}, {Text: "z?"}}, DialogPosition{}, false},
		{"codex count differs", "codex", "codex-q1.txt", three, DialogPosition{}, false},
		{"codex other question", "codex", "codex-q2.txt", []model.AskItem{{Text: "Which module should change?"}, {Text: "z?"}}, DialogPosition{}, false},
		{"no dialog", "claude", "codex-q1.txt", three, DialogPosition{}, false},
	} {
		lines := screen(c.file)
		if strings.HasSuffix(c.name, "(no blank row)") {
			lines = tight(lines)
		}
		got, ok := QuestionOnScreen(c.engine, lines, c.items)
		if ok != c.ok || ok && (got.Index != c.want.Index || got.Review != c.want.Review || strings.Join(boolStrings(got.Answered), ",") != strings.Join(boolStrings(c.want.Answered), ",")) {
			t.Errorf("%s: %+v %v, want %+v %v", c.name, got, ok, c.want, c.ok)
		}
	}
	// Earlier scrollback tab bar above the active dialog must not shadow the
	// bottom-most active tab bar.
	t.Run("claude bottom-most tab bar wins over scrollback", func(t *testing.T) {
		lines := append([]string{}, screen("claude-q1.txt")...)
		lines = append(lines, screen("claude-q2.txt")[11:]...) // skip duplicate "❯" prompt row
		got, ok := QuestionOnScreen("claude", lines, three)
		if !ok || got.Index != 1 || got.Review || strings.Join(boolStrings(got.Answered), ",") != "x,-,-" {
			t.Fatalf("got %+v %v, want index=1 answered=x,-,-", got, ok)
		}

		reviewLines := append([]string{}, screen("claude-q3.txt")...)
		reviewLines = append(reviewLines, screen("claude-review.txt")[12:]...)
		got, ok = QuestionOnScreen("claude", reviewLines, three)
		if !ok || !got.Review || strings.Join(boolStrings(got.Answered), ",") != "x,x,x" {
			t.Fatalf("review over scrollback: got %+v %v, want review=true answered=x,x,x", got, ok)
		}
	})

	t.Run("claude review validation rejects stale scrollback and mismatched items", func(t *testing.T) {
		review := screen("claude-review.txt")

		// Active review with standard dialog footer below Submit menu stays valid.
		withFooter := append(append([]string{}, review...), "Enter to select · Tab/Arrow keys to navigate · Esc to cancel")
		if got, ok := QuestionOnScreen("claude", withFooter, three); !ok || !got.Review {
			t.Fatalf("review with footer: got %+v %v, want review=true", got, ok)
		}

		// Wrapped summary bullet in a narrow pane matches items via squash.
		wrappedReview := []string{
			"❯ please ask",
			"←  ☒ Module  ☒ Flag  ✔ Submit  →",
			"",
			"Review your answers",
			"",
			"│  ● Which module should change first, given that the API layer",
			"│    and the page both read the same configuration file?",
			"│    → web",
			"│  ● Add a feature flag?",
			"│    → yes",
			"",
			"Ready to submit your answers?",
			"",
			"❯ 1. Submit answers",
			"  2. Cancel",
		}
		if got, ok := QuestionOnScreen("claude", wrappedReview, narrow); !ok || !got.Review {
			t.Fatalf("wrapped narrow review: got %+v %v, want review=true", got, ok)
		}

		otherThree := []model.AskItem{
			{Text: "Different question 1?"},
			{Text: "Different question 2?"},
			{Text: "Different question 3?"},
		}
		partialMismatch := []model.AskItem{
			three[0],
			{Text: "Not the second question?"},
			three[2],
		}

		for _, tc := range []struct {
			name  string
			lines []string
			items []model.AskItem
		}{
			{
				name:  "mismatched items on scrollback review",
				lines: review,
				items: otherThree,
			},
			{
				name:  "partial summary bullet mismatch",
				lines: review,
				items: partialMismatch,
			},
			{
				name:  "stale review followed by assistant transcript output",
				lines: append(append([]string{}, review...), "● Implementing the web module change now."),
				items: three,
			},
			{
				name:  "stale review followed by plain prose output",
				lines: append(append([]string{}, review...), "Thanks, applying those answers."),
				items: three,
			},
			{
				name:  "stale review followed by prose mentioning navigate",
				lines: append(append([]string{}, review...), "Use the sidebar to navigate to settings."),
				items: three,
			},
			{
				name:  "stale review followed by permission prompt below Submit menu",
				lines: append(append([]string{}, review...), "Do you want to proceed?", "❯ 1. Yes", "  2. No", "Esc to cancel"),
				items: three,
			},
			{
				name:  "stale review followed by footer then permission prompt",
				lines: append(append([]string{}, review...), "Enter to confirm · Esc to cancel", "Do you want to proceed?", "❯ 1. Yes", "  2. No"),
				items: three,
			},
			{
				name:  "stale review followed by input box border",
				lines: append(append([]string{}, review...), "────────────────────────────────────────────────────"),
				items: three,
			},
			{
				name:  "stale review followed by labeled top input border",
				lines: append(append([]string{}, review...), "──────────────────────────────────────────ultracode─"),
				items: three,
			},
			{
				name: "review header overwritten by permission menu",
				lines: []string{
					"❯ please ask",
					"←  ☒ Module  ☒ Flag  ☒ Tests  ✔ Submit  →",
					"Review your answers",
					"Do you want to proceed?",
					"❯ 1. Yes",
					"  2. No",
				},
				items: three,
			},
			{
				name: "review header without highlighted menu",
				lines: []string{
					"❯ please ask",
					"←  ☒ Module  ☒ Flag  ☒ Tests  ✔ Submit  →",
					"Review your answers",
					"  1. Submit answers",
					"  2. Cancel",
				},
				items: three,
			},
			{
				name: "review header with nothing below",
				lines: []string{
					"❯ please ask",
					"←  ☒ Module  ☒ Flag  ☒ Tests  ✔ Submit  →",
					"Review your answers",
				},
				items: three,
			},
		} {
			if got, ok := QuestionOnScreen("claude", tc.lines, tc.items); ok {
				t.Errorf("%s: got %+v ok=true, want false", tc.name, got)
			}
		}
	})
}

func TestSingleQuestionAfterTerminalInput(t *testing.T) {
	items := []model.AskItem{{Text: "Continue with the tests?", Options: []string{"Run", "Skip"}}}
	for _, tc := range []struct {
		rows []string
		want bool
	}{
		{[]string{"Continue with", "the tests?", "  1. Run", "❯ 2. Skip"}, true},
		{[]string{"Continue with the tests?", "❯ 1. Run", "     details", "  2. Skip", "  3. Type something."}, true},
		{[]string{"Do you want to proceed?", "❯ 1. Yes", "  2. No"}, false},
		{[]string{"Continue with the tests?", "❯ 1. Yes", "  2. No"}, false},
		{[]string{"Continue with the tests?", "❯ 1. Run", "  2. Always allow"}, false},
	} {
		if _, ok := QuestionOnScreen("claude", tc.rows, items); ok != tc.want {
			t.Errorf("screen %q: match = %t, want %t", tc.rows, ok, tc.want)
		}
	}
}

func boolStrings(b []bool) []string {
	out := make([]string, len(b))
	for i, v := range b {
		if v {
			out[i] = "x"
		} else {
			out[i] = "-"
		}
	}
	return out
}
