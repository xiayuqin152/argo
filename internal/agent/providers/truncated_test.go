package providers

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
)

// A transcript whose last record was cut off (power loss, kill -9) must keep
// the complete records before it; the broken tail is ignored, not fatal.
func TestLoadKeepsCompleteRecordsBeforeATruncatedTail(t *testing.T) {
	taskTestEnvironment(t)
	path := filepath.Join(t.TempDir(), "session.jsonl")
	body := `{"type":"user","sessionId":"s1","cwd":"/work","timestamp":"2026-11-02T10:00:00Z","message":{"role":"user","content":"complete question"}}` + "\n" +
		`{"type":"assistant","sessionId":"s1","cwd":"/work","timestamp":"2026-11-02T10:00:01Z","message":{"role":"assistant","content":[{"ty`
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	m := model.Manifest{Version: 1, ID: "truncated-run", Created: time.Now().UTC(), CWD: "/work",
		WorkspaceID: "ws", RootSessionID: "s1", Profile: model.Profile{Name: "Fake", Command: "claude", Engine: "claude"}}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	if err := store.Write(m.ID, "binding.json", Binding{SessionID: "s1", Transcript: path}); err != nil {
		t.Fatal(err)
	}
	snap := Load(m)
	if len(snap.Agents) == 0 || len(snap.Agents[0].Entries) != 1 || !strings.Contains(snap.Agents[0].Entries[0].Text, "complete question") {
		t.Fatalf("complete record was lost: %+v", snap.Agents)
	}
}
