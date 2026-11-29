package store

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"loom/internal/agent/model"
)

// A tool server's first initialize lands on the current launch's kit only;
// a write that fails is retried by the next initialize and leaves no temp file.
func TestNoteToolConnected(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	m := model.Manifest{ID: "kit-run", LaunchID: "L2"}
	if err := Create(m); err != nil {
		t.Fatal(err)
	}
	t1, t2 := time.Date(2026, 11, 6, 1, 0, 0, 0, time.UTC), time.Date(2026, 11, 6, 1, 0, 9, 0, time.UTC)
	// No kit record for this launch (an older loomd started it): nothing.
	if err := NoteToolConnected(m.ID, "", "argo_browser", t1); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(mustDir(t, m.ID), "kit.json")); !os.IsNotExist(err) {
		t.Fatalf("kit.json written without a launch record: %v", err)
	}
	if err := WriteKit(m.ID, model.Kit{LaunchID: "L1"}); err != nil { // the previous launch's record
		t.Fatal(err)
	}
	if err := NoteToolConnected(m.ID, "", "argo_browser", t1); err != nil {
		t.Fatal(err)
	}
	if k, ok, _ := ReadKit(m); ok || k.Connected != nil {
		t.Fatalf("earlier launch's record counted: %+v", k)
	}
	if err := WriteKit(m.ID, model.Kit{LaunchID: "L2", Tools: []model.KitTool{{Name: "argo_browser", Registered: true}}}); err != nil {
		t.Fatal(err)
	}
	// A server of another launch (its LOOM_LAUNCH_ID) writes nothing.
	if err := NoteToolConnected(m.ID, "L1", "argo_browser", t1); err != nil {
		t.Fatal(err)
	}
	// Injected failure: the run directory refuses the write.
	dir := mustDir(t, m.ID)
	if err := os.Chmod(dir, 0500); err != nil {
		t.Fatal(err)
	}
	failed := NoteToolConnected(m.ID, "L2", "argo_browser", t1)
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if failed == nil {
		t.Fatal("write into a read-only run directory reported success")
	}
	if k, _, _ := ReadKit(m); k.Connected != nil {
		t.Fatalf("failed write left a connection: %+v", k)
	}
	// The next initialize (a reconnect) records it; a later one keeps the first time.
	for _, at := range []time.Time{t1, t2} {
		if err := NoteToolConnected(m.ID, "L2", "argo_browser", at); err != nil {
			t.Fatal(err)
		}
	}
	k, ok, err := ReadKit(m)
	if err != nil || !ok || !k.Connected["argo_browser"].Equal(t1) || len(k.Connected) != 1 {
		t.Fatalf("kit %+v ok=%v err=%v", k, ok, err)
	}
	left, _ := filepath.Glob(filepath.Join(dir, ".write-*"))
	if len(left) != 0 {
		t.Fatalf("temp files left: %v", left)
	}
}

func mustDir(t *testing.T, id string) string {
	t.Helper()
	dir, err := Dir(id)
	if err != nil {
		t.Fatal(err)
	}
	return dir
}
