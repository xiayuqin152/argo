package worktreesetup

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"loom/internal/statefile"
	"loom/internal/statefile/statefiletest"
)

func TestA2WorktreeSetupReadBack(t *testing.T) {
	base := t.TempDir()
	t.Setenv("XDG_STATE_HOME", base)
	path := filepath.Join(base, "loom", "worktree-setup.json")
	raw := statefiletest.Install(t, "state/worktree-setup.json", path)
	var f file
	if err := withRead(func(got *file) error { f = *got; return nil }); err != nil {
		t.Fatal(err)
	}
	a := f.Allocations["/work/repo-a-wt"]
	if f.PortBase != 21000 || f.Repos["/work/repo-a"].Init != "make deps" || a.Port != 21000 || a.State != StateSucceeded || a.ExitCode == nil || *a.ExitCode != 0 {
		t.Fatalf("read back %+v", f)
	}
	if !bytes.Equal(statefiletest.Read(t, path), raw) {
		t.Fatal("current file rewritten")
	}
	if err := SetPortBase(22000); err != nil {
		t.Fatal(err)
	}
	newer := statefiletest.WithVersion(t, statefiletest.Read(t, path), 2)
	statefiletest.Write(t, path, newer)
	var ro *statefile.ReadOnlyError
	if err := SetPortBase(23000); !errors.As(err, &ro) {
		t.Fatalf("newer overwritten: %v", err)
	}
	if !bytes.Equal(statefiletest.Read(t, path), newer) {
		t.Fatal("newer changed")
	}
}

// Bughunt 167 note: worktree-setup.json is in the rolling backups, and when
// it cannot be read the message names the restore command for the backup
// that still holds it — broken bytes or a read error alike; restoring it
// brings the allocations back. The file stays in place (InPlace): an empty
// default would read as "nothing initialising" (BG88-01, BG132-01).
func TestBrokenSetupFileNamesItsRestoreCommand(t *testing.T) {
	base := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "config"))
	path := filepath.Join(base, "state", "loom", "worktree-setup.json")
	statefiletest.Install(t, "state/worktree-setup.json", path)
	d, err := statefile.DefaultDirs()
	if err != nil {
		t.Fatal(err)
	}
	snap, err := statefile.TakeSnapshot(d, statefile.ReasonHourly, "", false)
	if err != nil || !strings.Contains(strings.Join(snap.Classes(), ","), "worktree-setup") {
		t.Fatalf("snapshot %v %v", snap.Classes(), err)
	}
	want := "argo state restore worktree-setup --at " + snap.ID

	os.Chmod(path, 0) // a read error
	err = withRead(func(*file) error { return nil })
	os.Chmod(path, 0600)
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("read error: %v", err)
	}

	broken := []byte(`{"version":1,"allocations":`)
	statefiletest.Write(t, path, broken)
	if err := withRead(func(*file) error { return nil }); err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("broken bytes: %v", err)
	}
	if !bytes.Equal(statefiletest.Read(t, path), broken) {
		t.Fatal("the broken file was moved or rewritten")
	}
	found := false
	for _, w := range statefile.Warnings() {
		found = found || w.Component == "worktree-setup" && strings.Contains(w.Message, want)
	}
	if !found {
		t.Fatalf("no restore command in %+v", statefile.Warnings())
	}
	if _, err := statefile.Restore(d, "worktree-setup", snap.Created, ""); err != nil {
		t.Fatal(err)
	}
	var f file
	withRead(func(got *file) error { f = *got; return nil })
	if f.Allocations["/work/repo-a-wt"].Port != 21000 {
		t.Fatalf("after restore %+v", f)
	}
}
