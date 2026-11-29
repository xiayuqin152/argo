package providers

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
)

// The cases diagnostic-parser.js's checkCommand agrees on
// (vscode-ext/loom-bridge/test/diagnostics.test.js reads the same file), so
// the rule exists once in spirit even though it is written twice.
func TestCheckLabelSharedCases(t *testing.T) {
	var cases struct{ Check, Other []string }
	b, err := os.ReadFile(filepath.Join("testdata", "check-commands.json"))
	if err != nil || json.Unmarshal(b, &cases) != nil {
		t.Fatal(err)
	}
	for _, c := range cases.Check {
		if CheckLabel(c) == "" {
			t.Errorf("%q is a check", c)
		}
	}
	for _, c := range cases.Other {
		if l := CheckLabel(c); l != "" {
			t.Errorf("%q is not a check: %q", c, l)
		}
	}
}

// The label is the tool (and its subcommand or make target), found by
// command structure: wrappers that keep the status are skipped, a mention
// in another command's arguments is not a run. Mutations: label without the
// make target, match anywhere in the line → red.
func TestCheckLabelStructure(t *testing.T) {
	for cmd, want := range map[string]string{
		"make lint":                      "make lint",
		"make -j4":                       "make",
		"CC=clang make -j4 all":          "make all",
		"nice -n 10 go vet ./...":        "go vet",
		"cd src && npm run lint":         "npm run lint",
		"git status && go build ./...":   "go build",
		"python3 -m pytest -q tests/":    "pytest",
		"npx eslint .":                   "eslint",
		"/usr/bin/golangci-lint run":     "golangci-lint",
		"bash -lc 'go test ./x'":         "go test",
		"go test ./x 2>&1 | tail -5":     "go test",
		"echo go test ./x":               "",
		"grep -rn 'go test' .":           "",
		"git commit -m 'make lint pass'": "",
		"go test -run 'Test[AB]*' ./测试":  "go test",
	} {
		if got := CheckLabel(cmd); got != want {
			t.Errorf("%q: %q, want %q", cmd, got, want)
		}
	}
}

// Real native transcripts (task_verify-evidence/tui_probe.py: Claude Code
// 2.1.289 and codex-cli 0.163 each ran `go test ./x` then `make lint`
// against a mock model) give the agent's last check. Mutations: drop the
// LastCheck write in either parser, or let a later non-check command clear it
// → red.
func TestLastCheckFromRealTranscripts(t *testing.T) {
	t.Parallel()
	s := model.Snapshot{Agents: []model.Agent{{ID: "root"}}}
	root := s.Agents[0]
	if err := parseClaude(filepath.Join("testdata", "claude-checks.jsonl"), &root, &s, map[string]string{}); err != nil {
		t.Fatal(err)
	}
	if c := root.LastCheck; c == nil || c.Label != "make lint" || c.OK || c.Command != "make lint" || c.At.IsZero() {
		t.Fatalf("claude: %+v", c)
	}
	path := filepath.Join("testdata", "codex-checks.jsonl")
	meta, err := readCodexMeta(path)
	if err != nil {
		t.Fatal(err)
	}
	id := str(meta["id"])
	c := newCodexCollector(model.Agent{ID: id})
	if err := c.parse(path, id); err != nil {
		t.Fatal(err)
	}
	if lc := c.agents[id].LastCheck; lc == nil || lc.Label != "make lint" || lc.OK || lc.ExitCode == nil || *lc.ExitCode != 2 {
		t.Fatalf("codex: %+v", lc)
	}
}

// Claude: a background start is not a result; a later ordinary command
// keeps the last check; a later passing run replaces a failure.
func TestClaudeLastCheckRules(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 11, 6, 1, 0, 0, 0, time.UTC)
	line := func(sec int, role string, part map[string]any) string {
		b, _ := json.Marshal(map[string]any{"type": role, "timestamp": at.Add(time.Duration(sec) * time.Second).Format(time.RFC3339Nano), "message": map[string]any{"role": role, "content": []any{part}}})
		return string(b)
	}
	use := func(sec int, id, cmd string, bg bool) string {
		in := map[string]any{"command": cmd}
		if bg {
			in["run_in_background"] = true
		}
		return line(sec, "assistant", map[string]any{"type": "tool_use", "id": id, "name": "Bash", "input": in})
	}
	result := func(sec int, id string, bad bool) string {
		return line(sec, "user", map[string]any{"type": "tool_result", "tool_use_id": id, "is_error": bad, "content": "x"})
	}
	path := filepath.Join(t.TempDir(), "s.jsonl")
	lines := []string{
		use(1, "a", "go test ./x", false), result(2, "a", true),
		use(3, "b", "go test ./x", true), result(4, "b", false), // background start
		use(5, "c", "ls", false), result(6, "c", false),
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	s := model.Snapshot{Agents: []model.Agent{{ID: "root"}}}
	root := s.Agents[0]
	if err := parseClaude(path, &root, &s, map[string]string{}); err != nil {
		t.Fatal(err)
	}
	if c := root.LastCheck; c == nil || c.OK || !c.At.Equal(at.Add(2*time.Second)) {
		t.Fatalf("after failure, background start and ls: %+v", c)
	}
}
