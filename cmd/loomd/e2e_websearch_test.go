package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// FT101-01: `task result` ends with a note when the task's WebSearch calls
// ran no search (the runner counted them into empty_searches).
func TestE2ETaskResultNotesEmptySearches(t *testing.T) {
	e := newE2E(t)
	for _, c := range []struct {
		id    string
		empty int
		note  bool
	}{{"searched-none", 2, true}, {"searched", 0, false}} {
		dir := filepath.Join(e.state, "loom", "tasks", c.id)
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		meta, _ := json.Marshal(map[string]any{
			"id": c.id, "name": "调研", "status": "done", "cli": "dscc", "engine": "claude",
			"autonomy": "readonly", "workdir": "/tmp", "created": time.Now().UTC(), "empty_searches": c.empty,
		})
		if err := os.WriteFile(filepath.Join(dir, "meta.json"), meta, 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "output.md"), []byte("根据搜索结果，Orca 2.0 已发布"), 0600); err != nil {
			t.Fatal(err)
		}
		out, code := e.loomdIn(nil, "task", "result", c.id)
		if code != 0 {
			t.Fatalf("%s: exit %d\n%s", c.id, code, out)
		}
		lines := strings.Split(strings.TrimSpace(out), "\n")
		got := strings.Contains(lines[len(lines)-1], "2 次 WebSearch 没有真正搜索")
		if got != c.note || !strings.HasPrefix(out, "根据搜索结果") {
			t.Fatalf("%s: output\n%s", c.id, out)
		}
	}
}
