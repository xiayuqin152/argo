package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
)

// FT174-01: `loomd hook` records the event and, for a file edit, snapshots
// the file's repository before the edit runs.
func TestHookSnapshotsTheEditedRepository(t *testing.T) {
	base := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
	repo := filepath.Join(base, "ws/repos/pack/main")
	os.MkdirAll(repo, 0o755)
	for _, args := range [][]string{{"init", "-q"}, {"-c", "user.name=t", "-c", "user.email=t@x", "commit", "-q", "--allow-empty", "-m", "init"}} {
		if out, err := exec.Command("git", append([]string{"-C", repo}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	if err := store.Create(model.Manifest{Version: 1, ID: "run-h", Created: time.Now(), CWD: filepath.Join(base, "ws")}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LOOM_RUN_ID", "run-h")
	payload, _ := json.Marshal(map[string]any{"hook_event_name": "PreToolUse", "session_id": "s", "tool_name": "Write", "tool_input": map[string]any{"file_path": filepath.Join(repo, "x.go")}})
	if err := hookCommand(strings.NewReader(string(payload))); err != nil {
		t.Fatal(err)
	}
	var rec struct {
		Repo, Commit, Why string
	}
	if err := store.Read("run-h", "review-base.json", &rec); err != nil || rec.Commit == "" || rec.Why != "edit" || !strings.HasSuffix(rec.Repo, "/repos/pack/main") {
		t.Fatalf("review-base %+v %v", rec, err)
	}
}
