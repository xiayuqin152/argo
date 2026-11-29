package checkpoints

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// C-04: a workspace deleted while one of its repositories was unreachable
// keeps its checkpoint record, and the startup sweep finishes the cleanup
// once the repository is back. Two failures are injected: the repository
// directory gone (unmounted disk), and a ref that git refuses to delete.
func TestSweepFinishesInterruptedCleanup(t *testing.T) {
	for _, tc := range []struct {
		name    string
		breakIt func(t *testing.T, f *fixture, cp Checkpoint) (restore func())
	}{
		{"repository unreachable", func(t *testing.T, f *fixture, cp Checkpoint) func() {
			moved := f.repos[0] + ".away"
			if err := os.Rename(f.repos[0], moved); err != nil {
				t.Fatal(err)
			}
			return func() {
				if err := os.Rename(moved, f.repos[0]); err != nil {
					t.Fatal(err)
				}
			}
		}},
		{"ref deletion fails", func(t *testing.T, f *fixture, cp Checkpoint) func() {
			// git cannot take the ref's lock while another writer holds it.
			lock := filepath.Join(f.repos[0], ".git", filepath.FromSlash(refName(f.ws.ID, cp.ID))+".lock")
			writeFile(t, lock, "")
			return func() {
				if err := os.Remove(lock); err != nil {
					t.Fatal(err)
				}
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, Options{})
			cp := f.create(TriggerManual)
			record := filepath.Join(f.base, "state", "loom", "checkpoints", "workspaces", f.ws.ID+".json")
			restore := tc.breakIt(t, f, cp)
			if err := f.store.Delete(f.ws.ID); err != nil {
				t.Fatal(err)
			}
			if err := f.svc.CleanupWorkspace(f.ws.ID); err == nil {
				t.Fatal("cleanup with an unreachable ref reported success")
			}
			if _, err := os.Stat(record); err != nil {
				t.Fatalf("the record naming the leftover refs was removed: %v", err)
			}
			// Still broken: the sweep retries, fails again and keeps the record.
			if n := f.svc.SweepDeletedWorkspaces(noHold); n != 0 {
				t.Fatalf("sweep finished %d workspaces while the repository was broken", n)
			}
			if _, err := os.Stat(record); err != nil {
				t.Fatalf("a failed sweep removed the record: %v", err)
			}
			restore()
			// A deletion backup (or one running) owns the checkpoints.
			if n := f.svc.SweepDeletedWorkspaces(func(string) (func(), bool) { return nil, false }); n != 0 {
				t.Fatalf("sweep finished %d workspaces the hold refused", n)
			}
			if _, err := os.Stat(record); err != nil {
				t.Fatalf("a refused sweep removed the record: %v", err)
			}
			released := false
			if n := f.svc.SweepDeletedWorkspaces(func(string) (func(), bool) { return func() { released = true }, true }); n != 1 || !released {
				t.Fatalf("sweep finished %d workspaces (released %v), want 1", n, released)
			}
			for _, repo := range f.repos {
				if out, err := gitTry(t, repo, "for-each-ref", refPrefix(f.ws.ID)); err != nil || out != "" {
					t.Fatalf("orphan refs left in %s: %q %v", repo, out, err)
				}
			}
			if _, err := os.Stat(record); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("record kept after a complete sweep: %v", err)
			}
		})
	}
}

// The sweep never touches a live workspace, nor refs it has no record of
// (another loomd sharing the repository may own them).
func TestSweepLeavesLiveAndUnknownRefs(t *testing.T) {
	f := newFixture(t, Options{})
	cp := f.create(TriggerManual)
	foreign := "refs/argo/checkpoints/ws-of-another-loomd/x"
	gitRun(t, f.repos[0], "update-ref", foreign, "HEAD")
	if n := f.svc.SweepDeletedWorkspaces(noHold); n != 0 {
		t.Fatalf("sweep finished %d workspaces", n)
	}
	if _, err := gitTry(t, f.repos[0], "rev-parse", "--verify", refName(f.ws.ID, cp.ID)); err != nil {
		t.Fatal("sweep deleted a live workspace's ref")
	}
	if _, err := gitTry(t, f.repos[0], "rev-parse", "--verify", foreign); err != nil {
		t.Fatal("sweep deleted a ref this argo has no record of")
	}
}

// noHold is a server with no deletion running and no backups.
func noHold(string) (func(), bool) { return func() {}, true }
