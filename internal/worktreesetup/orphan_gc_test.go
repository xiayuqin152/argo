package worktreesetup

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"loom/internal/procid"
)

func TestOrphanAllocationsReclaimedBeforeAllocation(t *testing.T) {
	testEnv(t)
	repo := testRepo(t)
	base := freeBase(t)
	if err := SetPortBase(base); err != nil {
		t.Fatal(err)
	}
	if _, err := SaveConfig(repo, Config{Init: "true"}); err != nil {
		t.Fatal(err)
	}
	dead := testWorktree(t, repo, "feat/gc-dead")
	live := testWorktree(t, repo, "feat/gc-live")
	deadStatus, err := RunSync(repo, dead)
	if err != nil {
		t.Fatalf("RunSync dead: %v", err)
	}
	liveStatus, err := RunSync(repo, live)
	if err != nil {
		t.Fatalf("RunSync live: %v", err)
	}
	if deadStatus.Port == 0 || liveStatus.Port == 0 || deadStatus.Port == liveStatus.Port {
		t.Fatalf("unexpected segments: dead=%d live=%d", deadStatus.Port, liveStatus.Port)
	}
	deadInitLog, err := logPath(deadStatus.Worktree, "init")
	if err != nil {
		t.Fatal(err)
	}
	deadArchiveLog, err := logPath(deadStatus.Worktree, "archive")
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, deadArchiveLog, "archive")
	liveInitLog, err := logPath(liveStatus.Worktree, "init")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(deadInitLog); err != nil {
		t.Fatalf("dead init log missing: %v", err)
	}
	if _, err := os.Stat(liveInitLog); err != nil {
		t.Fatalf("live init log missing: %v", err)
	}
	// Delete the first checkout outside Argo: its row is now an orphan.
	gitRun(t, repo, "worktree", "remove", "--force", dead)

	// Also leave a stale pending row whose owner is dead for another missing
	// directory; reconcile must mark it failed before reclaiming it.
	deadPending := filepath.Join(t.TempDir(), "gone-pending")
	if err := saveAllocation(deadPending, Allocation{
		Repo: realPath(t, repo), Port: deadStatus.Port + 20,
		State: StatePending, OwnerPID: 999999, Started: time.Now().UTC().Add(-time.Minute),
	}); err != nil {
		t.Fatal(err)
	}

	next := testWorktree(t, repo, "feat/gc-next")
	nextStatus, err := RunSync(repo, next)
	if err != nil {
		t.Fatalf("RunSync next: %v", err)
	}
	if nextStatus.Port != deadStatus.Port {
		t.Fatalf("deleted worktree segment not reclaimed: got %d want %d (live=%d)", nextStatus.Port, deadStatus.Port, liveStatus.Port)
	}
	for _, lp := range []string{deadInitLog, deadArchiveLog} {
		if _, err := os.Stat(lp); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("orphan log still exists %s: %v", lp, err)
		}
	}
	if _, err := os.Stat(liveInitLog); err != nil {
		t.Fatalf("live worktree log was removed: %v", err)
	}
	allocs, err := ListAllocations()
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]int{}
	for _, a := range allocs {
		got[a.Worktree] = a.Port
	}
	if _, ok := got[deadStatus.Worktree]; ok {
		t.Fatalf("deleted worktree row was not reclaimed: %+v", allocs)
	}
	if _, ok := got[deadPending]; ok {
		t.Fatalf("stale pending row was not reclaimed: %+v", allocs)
	}
	if port, ok := got[liveStatus.Worktree]; !ok || port != liveStatus.Port {
		t.Fatalf("live worktree row changed: %+v", allocs)
	}
	if port, ok := got[nextStatus.Worktree]; !ok || port != nextStatus.Port {
		t.Fatalf("new worktree row missing: %+v", allocs)
	}
}

func TestReleaseRefusesRunningSetupForDeletedDirectory(t *testing.T) {
	for _, state := range []string{StatePending, StateRunning} {
		t.Run(state, func(t *testing.T) {
			testEnv(t)
			repo := testRepo(t)
			owner := exec.Command("sleep", "30")
			if err := owner.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				_ = owner.Process.Kill()
				_ = owner.Wait()
			})
			start := procid.Start(owner.Process.Pid)
			if start == "" {
				t.Skip("cannot observe owner start identity on this platform")
			}
			gone := filepath.Join(t.TempDir(), "gone-"+state)
			if err := saveAllocation(gone, Allocation{
				Repo: realPath(t, repo), Port: 20000, State: state,
				OwnerPID: owner.Process.Pid, OwnerStart: start, Started: time.Now().UTC(),
			}); err != nil {
				t.Fatal(err)
			}
			err := Release(gone)
			if !errors.Is(err, ErrConflict) {
				t.Fatalf("Release of deleted directory with running setup = %v, want ErrConflict", err)
			}
			allocs, err := ListAllocations()
			if err != nil {
				t.Fatal(err)
			}
			found := false
			for _, a := range allocs {
				if a.Worktree == gone {
					found = true
				}
			}
			if !found {
				t.Fatalf("running setup allocation was released: %+v", allocs)
			}
		})
	}
	t.Run("dead owner can be released", func(t *testing.T) {
		testEnv(t)
		repo := testRepo(t)
		gone := filepath.Join(t.TempDir(), "gone-dead-owner")
		if err := saveAllocation(gone, Allocation{
			Repo: realPath(t, repo), Port: 20000, State: StateRunning,
			OwnerPID: 999999, OwnerStart: "dead-start",
			Started: time.Now().UTC().Add(-time.Minute),
		}); err != nil {
			t.Fatal(err)
		}
		if err := Release(gone); err != nil {
			t.Fatalf("Release of dead owner's deleted directory: %v", err)
		}
		allocs, err := ListAllocations()
		if err != nil {
			t.Fatal(err)
		}
		if len(allocs) != 0 {
			t.Fatalf("dead owner allocation was not released: %+v", allocs)
		}
	})
}

func TestRunningSetupAllocationKeptWhenDirectoryMissing(t *testing.T) {
	testEnv(t)
	repo := testRepo(t)
	base := freeBase(t)
	if err := SetPortBase(base); err != nil {
		t.Fatal(err)
	}
	owner := exec.Command("sleep", "30")
	if err := owner.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = owner.Process.Kill()
		_ = owner.Wait()
	})
	start := procid.Start(owner.Process.Pid)
	if start == "" {
		t.Skip("cannot observe owner start identity on this platform")
	}
	gone := filepath.Join(t.TempDir(), "gone-running")
	if err := saveAllocation(gone, Allocation{
		Repo: realPath(t, repo), Port: base, State: StateRunning,
		OwnerPID: owner.Process.Pid, OwnerStart: start, Started: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	wt := testWorktree(t, repo, "feat/gc-running")
	st, err := RunSync(repo, wt)
	if err != nil {
		t.Fatalf("RunSync: %v", err)
	}
	if st.Port == base {
		t.Fatalf("running setup's segment %d was reclaimed", base)
	}
	allocs, err := ListAllocations()
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, a := range allocs {
		if a.Worktree == gone && a.Port == base && a.State == StateRunning {
			found = true
		}
	}
	if !found {
		t.Fatalf("running setup row was removed: %+v", allocs)
	}
}
