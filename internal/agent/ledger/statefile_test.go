package ledger

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"loom/internal/paths"
	"loom/internal/statefile"
	"loom/internal/statefile/statefiletest"
)

const a2Run = "20261104-100000-a1b2c3d4"

// A2 wrote the ledger without a version; it upgrades to 2 and reads back.
func TestA2LedgerUpgradesAndReadsBack(t *testing.T) {
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	path := filepath.Join(state, "loom", "ledger", a2Run+".json")
	raw := statefiletest.Install(t, "state/ledger/"+a2Run+".json", path)
	l, err := Load(a2Run)
	if err != nil {
		t.Fatal(err)
	}
	if l.Run != a2Run || l.Next != 3 || len(l.Items) != 2 || l.Items[0].Summary != "登录页报错" || l.Items[1].Status != StatusDone || l.Items[1].Evidence != "go test ./..." {
		t.Fatalf("read back %+v", l)
	}
	if !strings.Contains(string(statefiletest.Read(t, path)), `"version": 2`) {
		t.Fatalf("not upgraded: %s", statefiletest.Read(t, path))
	}
	if b := statefiletest.Siblings(t, path, ".pre-v2-"); len(b) != 1 || !bytes.Equal(statefiletest.Read(t, b[0]), raw) {
		t.Fatalf("backup %v", b)
	}
	if _, err := Update(a2Run, "1", Change{Status: StatusDoing}); err != nil {
		t.Fatal(err)
	}
	// A broken ledger is set aside; the run gets an empty one, not an error.
	statefiletest.Write(t, path, []byte(`{"run":`))
	if l, err := Load(a2Run); err != nil || len(l.Items) != 0 {
		t.Fatalf("corrupt: %+v %v", l, err)
	}
	if q := statefiletest.Siblings(t, path, ".invalid-"); len(q) != 1 {
		t.Fatalf("not set aside: %v", q)
	}
}

// BG212-02: the purge rewrites a ledger while holding its lock.
func TestPurgeRewritesTheLedgerUnderItsLock(t *testing.T) {
	isolate(t)
	path, _ := Path("r1")
	os.MkdirAll(filepath.Dir(path), 0700)
	os.WriteFile(path, []byte(`{"version":1}`), 0600)
	err := ledgerKind.WithTextLock(path, func() error {
		f, err := os.OpenFile(strings.TrimSuffix(path, ".json")+".lock", os.O_RDWR, 0600)
		if err != nil {
			return err
		}
		defer f.Close()
		if syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) == nil {
			t.Error("the ledger lock was free during the rewrite")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestPurgeRewritesLedgerCopiesUnderOwnerLock(t *testing.T) {
	isolate(t)
	stateDir, err := paths.StateDir()
	if err != nil {
		t.Fatal(err)
	}
	path, err := Path(a2Run)
	if err != nil {
		t.Fatal(err)
	}
	statefiletest.Install(t, "state/ledger/"+a2Run+".json", path)
	// Trigger a real v0 -> v2 upgrade so statefile creates a .pre-v2-* backup copy.
	if _, err := Load(a2Run); err != nil {
		t.Fatal(err)
	}
	if b := statefiletest.Siblings(t, path, ".pre-v2-"); len(b) != 1 {
		t.Fatalf("expected 1 .pre-v2- backup copy, got %v", b)
	}
	// Add quarantine copies alongside the live ledger and upgrade backup.
	for _, suffix := range []string{
		".invalid-20261104T100000.000000000Z-abc123",
		".invalid-items-20261104T100000.000000000Z-def456",
	} {
		statefiletest.Write(t, path+suffix, []byte(`{"version":2}`))
	}

	dirs := statefile.Dirs{State: stateDir}
	files, err := dirs.Files(ledgerKind, true)
	if err != nil || len(files) != 4 {
		t.Fatalf("ledger files = %v, %v (want 4)", files, err)
	}
	ownerLock := strings.TrimSuffix(path, ".json") + ".lock"
	for _, p := range files {
		ran := false
		if err := ledgerKind.WithTextLock(p, func() error {
			ran = true
			f, err := os.OpenFile(ownerLock, os.O_RDWR, 0600)
			if err != nil {
				return err
			}
			defer f.Close()
			if syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) == nil {
				t.Errorf("owner lock %s was free during rewrite of %s", ownerLock, p)
			}
			return nil
		}); err != nil {
			t.Fatalf("WithTextLock(%s): %v", p, err)
		}
		if !ran {
			t.Errorf("WithTextLock(%s) did not execute callback", p)
		}
	}

	after, err := dirs.Files(ledgerKind, true)
	if err != nil || !slices.Equal(after, files) {
		t.Fatalf("dirs.Files changed after WithTextLock: before=%v after=%v err=%v", files, after, err)
	}
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".lock") && e.Name() != filepath.Base(ownerLock) {
			t.Errorf("unexpected copy lock file created: %s", e.Name())
		}
	}
}
