package providers

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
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
