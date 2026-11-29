//go:build linux || darwin

package providers

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
)

// D68 keeps a run with an unreadable manifest out of the listings, but not
// out of the ownership checks: while its wrapper lives it may write any
// session, so both entries refuse; once it is gone they pass again. The
// wrapper changes between the two checks, as it can between a resume's
// confirmation and its launch.
func TestOwnershipChecksAndAnUnreadableRun(t *testing.T) {
	dir := taskTestEnvironment(t)
	home := filepath.Join(dir, ".claude")
	if err := store.Create(model.Manifest{ID: "bad", Version: 1}); err != nil {
		t.Fatal(err)
	}
	path, _ := store.Dir("bad")
	if err := os.WriteFile(filepath.Join(path, "manifest.json"), []byte(`{"id":"bad","prof`), 0600); err != nil {
		t.Fatal(err)
	}
	checks := map[string]func() error{
		"SessionBusy":             func() error { return SessionBusy("claude", home, "s1") },
		"checkInteractiveSession": func() error { return checkInteractiveSession("claude", home, "s1") },
	}
	for _, alive := range []bool{false, true} {
		rt := model.Runtime{PID: os.Getpid(), ProcessStart: ProcessStart(os.Getpid()), Started: time.Now()}
		if !alive {
			at := time.Now()
			rt.Exited = &at
		}
		if err := store.Write("bad", "runtime.json", rt); err != nil {
			t.Fatal(err)
		}
		for name, check := range checks {
			err := WithTaskLaunchLock(check)
			if alive != errors.Is(err, ErrTaskSessionBusy) || !alive && err != nil {
				t.Fatalf("%s with wrapper alive=%v: %v", name, alive, err)
			}
			if alive && !strings.Contains(SessionBusyMessage(err), "Agent bad ") {
				t.Fatalf("%s: message %q does not name the run", name, SessionBusyMessage(err))
			}
		}
	}
}
