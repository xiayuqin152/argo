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
