package server

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
)

// FT120-01: what 「后台 N」 opens: each command, how long it has run and the
// last lines of its output, read from the end of the file (4 KB), without
// terminal controls, and never through a symlink.
func TestAgentBackgroundCommands(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	long := strings.Repeat("早", 2000) + "\n" // 6000 bytes: the 4 KB window starts inside a character
	test := write("test.output", long+"=== RUN TestA\n\x1b[32mok\x1b[0m  loom/a 1.2s\n\n--- FAIL: TestB\n")
	link := filepath.Join(dir, "link.output")
	if err := os.Symlink(test, link); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 11, 6, 10, 30, 0, 0, time.UTC)
	agents := []model.Agent{
		{Background: map[string]model.BackgroundTask{
			"b1": {Description: "跑全量测试", Started: now.Add(-12 * time.Minute), Output: test},
			"b2": {Description: "make build", Started: now.Add(-2 * time.Minute), Output: link},
		}},
		{Background: map[string]model.BackgroundTask{"b3": {Description: "子 Agent 的服务", Started: now.Add(-time.Hour)}}},
	}
	list := bgCommandList(agents, now)
	if len(list) != 3 || list[0].ID != "b3" || list[1].ID != "b1" || list[2].ID != "b2" {
		t.Fatalf("order (oldest first): %+v", list)
	}
	b1 := list[1]
	if b1.Seconds != 12*60 || !b1.Output || strings.Join(b1.Tail, "|") != "=== RUN TestA|ok  loom/a 1.2s|--- FAIL: TestB" {
		t.Fatalf("b1 %+v", b1)
	}
	if list[2].Output || len(list[2].Tail) != 0 || list[2].Note == "" {
		t.Fatalf("a symlink is not read: %+v", list[2])
	}
	if list[0].Output || list[0].Note != "" {
		t.Fatalf("no output file known: %+v", list[0])
	}
	// The whole output, for the read-only viewer, from its own window.
	text, cut, err := bgCommandOutput(test, 64)
	if err != nil || !cut || !strings.HasSuffix(text, "--- FAIL: TestB\n") || strings.Contains(text, "\x1b") || !strings.HasPrefix(text, "=== RUN") {
		t.Fatalf("output %q cut %v err %v", text, cut, err)
	}
	if _, _, err := bgCommandOutput(link, 64); err == nil {
		t.Fatal("a symlink is refused")
	}
}

// FT120-02: the card names the first background commands (oldest first,
// without reading any output) so the close confirmation can list them.
func TestBackgroundNamesOnTheCard(t *testing.T) {
	now := time.Now()
	agents := []model.Agent{{Background: map[string]model.BackgroundTask{
		"b": {Description: "make build", Started: now.Add(-time.Minute)},
		"a": {Description: "go test ./...", Started: now.Add(-2 * time.Minute)},
		"c": {Description: "", Started: now},
		"d": {Description: "npm run dev", Started: now.Add(time.Second)},
	}}}
	if got := strings.Join(bgCommandNames(agents), "|"); got != "go test ./...|make build|npm run dev" {
		t.Fatalf("names %q", got)
	}
}
