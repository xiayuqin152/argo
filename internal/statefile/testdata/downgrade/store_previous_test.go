package store

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/statefile"
)

func TestPreviousReleaseWriteback(t *testing.T) {
	root := os.Getenv("ARGO_DOWNGRADE_ROOT")
	release := os.Getenv("ARGO_DOWNGRADE_PREVIOUS_RELEASE")
	if root == "" || release == "" {
		t.Fatal("run scripts/test-statefile-downgrade.sh")
	}
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "manifest-state"))
	m, err := Manifest("budget-downgrade")
	if err != nil || m.Title != "预算护栏" {
		t.Fatalf("old reader cannot display manifest: %+v, %v", m, err)
	}
	m.Title, m.Notify = "旧版改名", "all"
	if err := Write(m.ID, "manifest.json", m); err != nil {
		t.Fatalf("old writer must remain writable with a budget: %v", err)
	}
	exited, code := m.Created.Add(time.Minute), 0
	rt := model.Runtime{LaunchID: m.LaunchID, PID: 12345, Started: m.Created, Exited: &exited, ExitCode: &code, EndReason: model.EndExit}
	if err := Write(m.ID, "runtime.json", rt); err != nil {
		t.Fatal("old writer could not save exit state:", err)
	}
	if err := Write(m.ID, "end_note.json", model.EndNote{LaunchID: m.LaunchID, Dismissed: true}); err != nil {
		t.Fatal("old writer could not save end note:", err)
	}
	t.Logf("%s successfully saved the manifest, runtime and end note using its native writers", release)
	protected, err := Manifest("prompt-downgrade")
	if err != nil || protected.Title != "预算护栏" {
		t.Fatalf("old reader cannot display the protected manifest: %v", err)
	}
	dir, _ := Dir(protected.ID)
	path := filepath.Join(dir, "manifest.json")
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	protected.Version, protected.Title = 1, "must not replace the protected snapshot"
	var ro *statefile.ReadOnlyError
	if err := Write(protected.ID, "manifest.json", protected); !errors.As(err, &ro) {
		t.Fatalf("old writer did not refuse the v2 snapshot: %v", err)
	}
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("old writer changed the protected snapshot: %v", err)
	}
}
