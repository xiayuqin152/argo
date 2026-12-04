package store

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/statefile"
)

// Each run gets its own launch's record, in order; a record of another
// launch (or none) is the zero Runtime.
func TestReadLaunchRuntimes(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", filepath.Join(t.TempDir(), "state"))
	var runs []model.Manifest
	for i := 0; i < 20; i++ {
		m := model.Manifest{Version: 1, ID: fmt.Sprintf("run-%02d", i), LaunchID: fmt.Sprint("L", i), Created: time.Now()}
		if err := Create(m); err != nil {
			t.Fatal(err)
		}
		launch := m.LaunchID
		if i%5 == 4 {
			launch = "other"
		}
		if i%7 != 6 {
			Write(m.ID, "runtime.json", model.Runtime{LaunchID: launch, PID: 1000 + i})
		}
		runs = append(runs, m)
	}
	got := ReadLaunchRuntimes(runs)
	for i, rt := range got {
		want := 1000 + i
		if i%5 == 4 || i%7 == 6 {
			want = 0
		}
		if rt.PID != want {
			t.Errorf("run %d: pid %d, want %d", i, rt.PID, want)
		}
	}
	if len(ReadLaunchRuntimes(nil)) != 0 {
		t.Fatal("empty input")
	}
}

// serve's note follows one launch: a relaunch starts from an empty note, and
// a note about another launch is not read as the current one's.
func TestEndNoteBelongsToOneLaunch(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", filepath.Join(t.TempDir(), "state"))
	m := model.Manifest{Version: 1, ID: "noted", LaunchID: "L1", Created: time.Now()}
	if err := Create(m); err != nil {
		t.Fatal(err)
	}
	if n, err := ReadEndNote(m); err != nil || n != (model.EndNote{}) {
		t.Fatalf("no note: %+v %v", n, err)
	}
	if err := UpdateEndNote(m.ID, "L1", func(n *model.EndNote) { n.Dismissed = true }); err != nil {
		t.Fatal(err)
	}
	if n, _ := ReadEndNote(m); !n.Dismissed || n.LaunchID != "L1" {
		t.Fatalf("note: %+v", n)
	}
	m.LaunchID = "L2"
	if n, _ := ReadEndNote(m); n.Dismissed {
		t.Fatalf("an earlier launch's note read for the next launch: %+v", n)
	}
	at := time.Now().UTC()
	UpdateEndNote(m.ID, "L2", func(n *model.EndNote) { n.LostAt = &at })
	if n, _ := ReadEndNote(m); n.Dismissed || n.LostAt == nil {
		t.Fatalf("the next launch's note kept the earlier dismissal: %+v", n)
	}
}

func TestRuntimeAndEndNoteStatStampedCache(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", filepath.Join(t.TempDir(), "state"))
	runtimeCache.clear()
	endNoteCache.clear()

	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	exitCode := 137
	full := 2.5
	avail := 3.0
	m := model.Manifest{Version: 2, ID: "cached-run", LaunchID: "L1", Created: now}
	if err := Create(m); err != nil {
		t.Fatal(err)
	}
	if err := Write(m.ID, "runtime.json", model.Runtime{
		LaunchID:  "L1",
		PID:       4242,
		Started:   now,
		Exited:    &now,
		ExitCode:  &exitCode,
		EndReason: model.EndOOM,
		EndMemory: &model.EndMemory{FullAvg60: &full, AvailablePercent: &avail},
	}); err != nil {
		t.Fatal(err)
	}
	lost := now.Add(time.Minute)
	if err := Write(m.ID, "end_note.json", model.EndNote{LaunchID: "L1", LostAt: &lost, Dismissed: true}); err != nil {
		t.Fatal(err)
	}

	// First read parses once; second read hits cache with 0 disk parses.
	beforeRT := runtimeReads.Load()
	rt1, err := ReadLaunchRuntime(m)
	if err != nil || rt1.PID != 4242 || rt1.ExitCode == nil || *rt1.ExitCode != 137 {
		t.Fatalf("first ReadLaunchRuntime: %+v %v", rt1, err)
	}
	if got := runtimeReads.Load() - beforeRT; got != 1 {
		t.Fatalf("first ReadLaunchRuntime reads = %d, want 1", got)
	}
	// Mutating caller's pointer fields must not corrupt the cached value.
	*rt1.ExitCode = 999
	*rt1.EndMemory.FullAvg60 = 99.0
	beforeRT = runtimeReads.Load()
	rt2, err := ReadLaunchRuntime(m)
	if err != nil || *rt2.ExitCode != 137 || *rt2.EndMemory.FullAvg60 != 2.5 {
		t.Fatalf("cached ReadLaunchRuntime corrupted or failed: %+v %v", rt2, err)
	}
	if got := runtimeReads.Load() - beforeRT; got != 0 {
		t.Fatalf("cached ReadLaunchRuntime reads = %d, want 0", got)
	}

	// Same for ReadEndNote.
	beforeEN := endNoteReads.Load()
	en1, err := ReadEndNote(m)
	if err != nil || !en1.Dismissed || en1.LostAt == nil || !en1.LostAt.Equal(lost) {
		t.Fatalf("first ReadEndNote: %+v %v", en1, err)
	}
	if got := endNoteReads.Load() - beforeEN; got != 1 {
		t.Fatalf("first ReadEndNote reads = %d, want 1", got)
	}
	*en1.LostAt = time.Time{}
	beforeEN = endNoteReads.Load()
	en2, err := ReadEndNote(m)
	if err != nil || en2.LostAt == nil || !en2.LostAt.Equal(lost) {
		t.Fatalf("cached ReadEndNote corrupted: %+v %v", en2, err)
	}
	if got := endNoteReads.Load() - beforeEN; got != 0 {
		t.Fatalf("cached ReadEndNote reads = %d, want 0", got)
	}

	// Concurrent ReadLaunchRuntimes under -race all hit cache cleanly.
	runs := []model.Manifest{m, m, m, m, m, m, m, m}
	beforeRT = runtimeReads.Load()
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got := ReadLaunchRuntimes(runs)
			for _, g := range got {
				if g.PID != 4242 {
					t.Errorf("concurrent ReadLaunchRuntimes PID = %d, want 4242", g.PID)
				}
			}
		}()
	}
	wg.Wait()
	if got := runtimeReads.Load() - beforeRT; got != 0 {
		t.Fatalf("concurrent cached ReadLaunchRuntimes reads = %d, want 0", got)
	}

	// Same-inode, same-size, same-mtime edit is detected via ctime.
	dir, _ := Dir(m.ID)
	rtPath := filepath.Join(dir, "runtime.json")
	info, err := os.Stat(rtPath)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(rtPath)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(10 * time.Millisecond)
	if err := os.WriteFile(rtPath, []byte(strings.Replace(string(raw), "4242", "5353", 1)), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(rtPath, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	rt3, err := ReadLaunchRuntime(m)
	if err != nil || rt3.PID != 5353 {
		t.Fatalf("after in-place same-size/mtime edit: %+v %v", rt3, err)
	}

	// Corrupting file invalidates cache and returns *CorruptError.
	if err := os.WriteFile(rtPath, []byte("{broken"), 0600); err != nil {
		t.Fatal(err)
	}
	var corrupt *CorruptError
	if _, err := ReadLaunchRuntime(m); !errors.As(err, &corrupt) {
		t.Fatalf("corrupt runtime.json err = %v, want *CorruptError", err)
	}

	// Deleting file invalidates cache and returns os.ErrNotExist without disk read.
	if err := os.Remove(rtPath); err != nil {
		t.Fatal(err)
	}
	beforeRT = runtimeReads.Load()
	if _, err := ReadLaunchRuntime(m); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing runtime.json err = %v, want os.ErrNotExist", err)
	}
	if got := runtimeReads.Load() - beforeRT; got != 0 {
		t.Fatalf("missing runtime.json reads = %d, want 0", got)
	}

	// statefile.TextRewritten() clears both runtimeCache and endNoteCache.
	if err := Write(m.ID, "runtime.json", model.Runtime{LaunchID: "L1", PID: 6464}); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadLaunchRuntime(m); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadEndNote(m); err != nil {
		t.Fatal(err)
	}
	statefile.TextRewritten()
	runtimeCache.RLock()
	nRT := len(runtimeCache.entries)
	runtimeCache.RUnlock()
	endNoteCache.RLock()
	nEN := len(endNoteCache.entries)
	endNoteCache.RUnlock()
	if nRT != 0 || nEN != 0 {
		t.Fatalf("TextRewritten left cached entries: runtime=%d endNote=%d", nRT, nEN)
	}
}
