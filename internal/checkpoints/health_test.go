package checkpoints

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"loom/internal/health"
)

// FT16-01: a failed automatic checkpoint warns while the switch is on; the
// retry redoes it for the same run, and its success leaves no failure row in
// memory or on disk.
func TestAutoFailureWarnsAndRetryClears(t *testing.T) {
	var changed atomic.Int32
	var f *fixture
	// Like the board: the hook reads the warnings back.
	f = newFixture(t, Options{MinInterval: 10 * time.Millisecond, HealthChanged: func() { f.svc.HealthWarnings(); changed.Add(1) }})
	auto := true
	if _, err := f.svc.UpdateSettings(&auto, nil, false); err != nil {
		t.Fatal(err)
	}
	locks := []string{}
	for _, repo := range f.repos {
		lock := filepath.Join(repo, ".git", "index.lock")
		if err := os.WriteFile(lock, []byte("x"), 0600); err != nil {
			t.Fatal(err)
		}
		locks = append(locks, lock)
	}
	before := changed.Load()
	f.svc.ObserveAgent(f.ws.ID, "run1", "done")
	f.svc.ObserveAgent(f.ws.ID, "run1", "working")
	var w []health.Warning
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline) && len(w) == 0; time.Sleep(10 * time.Millisecond) {
		w = f.svc.HealthWarnings()
	}
	if len(w) != 1 || w[0].Key != f.ws.ID || w[0].Settings != "agent" || w[0].Retry == "" ||
		!strings.Contains(w[0].Message, "「"+f.ws.Name+"」") || !strings.Contains(w[0].Message, "index.lock") {
		t.Fatalf("warning = %+v", w)
	}
	if changed.Load() <= before {
		t.Fatal("recording the failure did not report a health change")
	}

	// Still locked: the retry fails and the warning stays.
	if err := f.svc.RetryHealth(f.ws.ID); err == nil || len(f.svc.HealthWarnings()) != 1 {
		t.Fatalf("retry while locked: %v %+v", err, f.svc.HealthWarnings())
	}
	for _, lock := range locks {
		os.Remove(lock)
	}
	if err := f.svc.RetryHealth(f.ws.ID); err != nil {
		t.Fatal(err)
	}
	if w := f.svc.HealthWarnings(); len(w) != 0 {
		t.Fatalf("still warned: %+v", w)
	}
	list, err := f.svc.List(f.ws.ID)
	if err != nil || len(list) != 1 || list[0].Trigger != TriggerAuto || list[0].Run != "run1" {
		t.Fatalf("retry checkpoint = %+v %v", list, err)
	}
	path, _ := f.svc.settingsPath()
	if b, err := os.ReadFile(path); err != nil || strings.Contains(string(b), f.ws.ID) {
		t.Fatalf("failure row left on disk: %s %v", b, err)
	}
}

// The switch is turned off between showing the warning and clicking 「重试」:
// nothing is promised any more, so nothing is warned or created.
func TestRetryAfterSwitchOffCreatesNothing(t *testing.T) {
	f := newFixture(t, Options{})
	auto := true
	if _, err := f.svc.UpdateSettings(&auto, nil, false); err != nil {
		t.Fatal(err)
	}
	f.svc.recordAuto(f.ws.ID, "run1", errors.New("snapshot failed"))
	if len(f.svc.HealthWarnings()) != 1 {
		t.Fatal("fixture failure did not warn")
	}
	auto = false
	if _, err := f.svc.UpdateSettings(&auto, nil, false); err != nil {
		t.Fatal(err)
	}
	if w := f.svc.HealthWarnings(); len(w) != 0 {
		t.Fatalf("warned with the switch off: %+v", w)
	}
	if err := f.svc.RetryHealth(f.ws.ID); !errors.Is(err, health.ErrResolved) {
		t.Fatalf("retry = %v, want ErrResolved", err)
	}
	if list, _ := f.svc.List(f.ws.ID); len(list) != 0 {
		t.Fatalf("retry created %+v", list)
	}
}

// Deleting a workspace moves its checkpoints into the backup (FT15-01); its
// failure row goes with it and the board hears of the change (FT16-01).
func TestDeletionBackupClearsTheWarning(t *testing.T) {
	var changed atomic.Int32
	f := newFixture(t, Options{HealthChanged: func() { changed.Add(1) }})
	auto := true
	if _, err := f.svc.UpdateSettings(&auto, nil, false); err != nil {
		t.Fatal(err)
	}
	f.create(TriggerManual)
	f.svc.recordAuto(f.ws.ID, "", errors.New("snapshot failed"))
	if len(f.svc.HealthWarnings()) != 1 {
		t.Fatalf("fixture warning = %+v", f.svc.HealthWarnings())
	}
	before := changed.Load()
	if err := f.store.Delete(f.ws.ID); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.BackupData(f.ws.ID, t.TempDir(), "b1"); err != nil {
		t.Fatal(err)
	}
	if w := f.svc.HealthWarnings(); len(w) != 0 || changed.Load() <= before {
		t.Fatalf("after the deletion's backup: warnings %+v, changes %d→%d", w, before, changed.Load())
	}
}
