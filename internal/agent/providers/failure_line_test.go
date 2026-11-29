package providers

import (
	"path/filepath"
	"testing"

	"loom/internal/agent/model"
)

// FT129-01: what a failed call said, in one line, from the real Bash result
// shape ("Exit code N" then the output): the first line that names the
// failure, else the first output line, else the exit code.
func TestFailureLine(t *testing.T) {
	for _, c := range []struct{ text, want string }{
		{"Exit code 1\n=== RUN   TestB\n    b_test.go:12: got 2, want 3\n--- FAIL: TestB (0.00s)\nFAIL", "--- FAIL: TestB (0.00s)"},
		{"Exit code 128\nfatal: not a git repository (or any parent up to mount point /)\nStopping at filesystem boundary", "fatal: not a git repository (or any parent up to mount point /)"},
		{"Exit code 2\n\n\x1b[31mmake: *** [build] 错误 2\x1b[0m", "make: *** [build] 错误 2"},
		{"Exit code 1\nsomething odd happened", "something odd happened"},
		{"Exit code 1", "Exit code 1"},
		{"<tool_use_error>File does not exist.</tool_use_error>", "File does not exist."},
		{"", ""},
	} {
		if got := failureLine(c.text); got != c.want {
			t.Errorf("%q: %q, want %q", c.text, got, c.want)
		}
	}
}

// FT129-01: the Claude parser keeps that line on the failed result only.
func TestClaudeResultCarriesItsFailureLine(t *testing.T) {
	t.Parallel()
	result := func(id string, bad bool, text string, second int) object {
		r := claudeResult(id, bad, nil, second)
		r["message"].(object)["content"].([]any)[0].(object)["content"] = text
		return r
	}
	path := filepath.Join(t.TempDir(), "root.jsonl")
	writeLines(t, path,
		claudeTool("a", "Bash", object{"command": "go test ./x"}, 1), result("a", true, "Exit code 1\n--- FAIL: TestB (0.00s)\nFAIL", 2),
		claudeTool("b", "Bash", object{"command": "go test ./x"}, 3), result("b", false, "--- FAIL: in passing output", 4))
	s := model.Snapshot{Agents: []model.Agent{{ID: "root"}}}
	if err := parseClaude(path, &s.Agents[0], &s, map[string]string{}); err != nil {
		t.Fatal(err)
	}
	rs := s.Agents[0].Results
	if len(rs) != 2 || rs[0].Error != "--- FAIL: TestB (0.00s)" || rs[1].Error != "" {
		t.Fatalf("%+v", rs)
	}
}

// FT129-01 for a Codex task: the failed command's own output.
func TestCodexExecResultCarriesItsFailureLine(t *testing.T) {
	t.Parallel()
	var a model.Agent
	for _, c := range []struct {
		code   float64
		output string
	}{{1, "=== RUN   TestB\n--- FAIL: TestB (0.00s)\nFAIL"}, {0, "--- FAIL: in passing output"}} {
		applyCodexExecEvent(&a, object{"type": "item.completed", "item": object{"type": "command_execution", "command": "go test ./x", "aggregated_output": c.output, "exit_code": c.code, "status": "completed"}})
	}
	if rs := a.Results; len(rs) != 2 || rs[0].Error != "--- FAIL: TestB (0.00s)" || rs[1].Error != "" {
		t.Fatalf("%+v", rs)
	}
}
