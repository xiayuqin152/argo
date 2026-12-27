package providers

import (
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

// BG212-02: the purge rewrites a task record and a race record while
// holding the lock their runner and checks use.
func TestPurgeRewritesTasksAndRacesUnderTheirLocks(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	busy := func(lock string) bool {
		f, err := os.OpenFile(lock, os.O_RDWR, 0600)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		return syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil
	}
	meta, _ := TaskFile("t-1", "meta.json")
	os.MkdirAll(filepath.Dir(meta), 0700)
	race, _ := racePath("r-1")
	os.MkdirAll(filepath.Dir(race), 0700)
	for _, tc := range []struct {
		kind interface {
			WithTextLock(string, func() error) error
		}
		path, lock string
	}{
		{taskKind, meta, filepath.Join(filepath.Dir(meta), "lock")},
		{raceKind, race, strings.TrimSuffix(race, ".json") + ".lock"},
	} {
		if err := tc.kind.WithTextLock(tc.path, func() error {
			if !busy(tc.lock) {
				t.Errorf("%s was free during the rewrite of %s", tc.lock, tc.path)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestTextLockRaceCopiesAndCopyLikeIDs(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	stateDir, err := paths.StateDir()
	if err != nil {
		t.Fatal(err)
	}
	busy := func(lock string) bool {
		f, err := os.OpenFile(lock, os.O_RDWR, 0600)
		if err != nil {
			t.Fatalf("open lock %s: %v", lock, err)
		}
		defer f.Close()
		return syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil
	}

	// 1. Trigger a real v0 -> v1 upgrade so statefile generates a .pre-v1-* backup.
	v0Path, err := racePath("r-v0")
	if err != nil {
		t.Fatal(err)
	}
	statefiletest.Write(t, v0Path, []byte(`{"id":"r-v0","repo":"/tmp/repo","base":"main","base_commit":"abc","members":[]}`))
	if _, err := LoadRace("r-v0"); err != nil {
		t.Fatalf("LoadRace(r-v0): %v", err)
	}
	if b := statefiletest.Siblings(t, v0Path, ".pre-v1-"); len(b) != 1 {
		t.Fatalf("expected 1 .pre-v1- backup for r-v0, got %v", b)
	}

	// 2. Normal race ID with both realistic long (>40 chars) and short (<=40 chars)
	// backup/quarantine copy names, plus valid race IDs whose own names contain
	// ".pre-v1-" or ".invalid-" before ".json".
	for _, tc := range []struct {
		id       string
		suffixes []string
	}{
		{
			id: "r-1",
			suffixes: []string{
				"",
				".pre-v1-20261104T100000.000000000Z-abc123",
				".pre-v1-s",
				".invalid-20261104T100000.000000000Z-def456",
				".invalid-items-20261104T100000.000000000Z-ghi789",
			},
		},
		{
			id: "a.pre-v1-b",
			suffixes: []string{
				"",
				".pre-v1-20261104T100000.000000000Z-abc123",
				".invalid-20261104T100000.000000000Z-def456",
			},
		},
		{
			id: "a.invalid-b",
			suffixes: []string{
				"",
				".pre-v1-20261104T100000.000000000Z-abc123",
				".invalid-items-20261104T100000.000000000Z-ghi789",
			},
		},
	} {
		live, err := racePath(tc.id)
		if err != nil {
			t.Fatalf("racePath(%q): %v", tc.id, err)
		}
		for _, suffix := range tc.suffixes {
			statefiletest.Write(t, live+suffix, []byte(`{"version":1,"id":"`+tc.id+`"}`))
		}
	}

	dirs := statefile.Dirs{State: stateDir}
	files, err := dirs.Files(raceKind, true)
	if err != nil {
		t.Fatal(err)
	}
	// 2 (r-v0 live + .pre-v1) + 5 (r-1) + 3 (a.pre-v1-b) + 3 (a.invalid-b) = 13.
	if len(files) != 13 {
		t.Fatalf("race files count = %d (%v), want 13", len(files), files)
	}

	wantLocks := map[string]bool{
		"r-v0.lock":        true,
		"r-1.lock":         true,
		"a.pre-v1-b.lock":  true,
		"a.invalid-b.lock": true,
	}
	for _, p := range files {
		live := raceKind.LivePath(p)
		ownerLock := strings.TrimSuffix(live, ".json") + ".lock"
		if !wantLocks[filepath.Base(ownerLock)] {
			t.Fatalf("unexpected LivePath(%s) -> %s", p, live)
		}
		ran := false
		if err := raceKind.WithTextLock(p, func() error {
			ran = true
			if !busy(ownerLock) {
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

	after, err := dirs.Files(raceKind, true)
	if err != nil || !slices.Equal(after, files) {
		t.Fatalf("dirs.Files changed after WithTextLock: before=%v after=%v err=%v", files, after, err)
	}
	entries, err := os.ReadDir(filepath.Dir(v0Path))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".lock") && !wantLocks[e.Name()] {
			t.Errorf("unexpected copy lock file created: %s", e.Name())
		}
	}
}
