//go:build linux

package procid

import (
	"os"
	"os/exec"
	"slices"
	"sync/atomic"
	"testing"
	"time"
)

func TestTreeSnapshotCoalescedWaitersSeeProcessForkedAfterLeaderStarted(t *testing.T) {
	const waiters = 8
	staleTaken := make(chan struct{})
	release := make(chan struct{})
	var scans atomic.Int32
	coord := newTreeSnapshotCoordinator(func() TreeSnapshot {
		n := scans.Add(1)
		if n == 1 {
			stale := scanTreeSnapshot() // starts before the child exists
			close(staleTaken)
			<-release
			return stale
		}
		return scanTreeSnapshot()
	})

	leaderDone := make(chan TreeSnapshot, 1)
	go func() { leaderDone <- coord.take() }()
	<-staleTaken

	cmd := exec.Command("sleep", "30")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	child := cmd.Process.Pid

	waiterDone := make(chan TreeSnapshot, waiters)
	for i := 0; i < waiters; i++ {
		go func() { waiterDone <- coord.take() }()
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		coord.mu.Lock()
		waiting := 0
		if coord.pending != nil {
			waiting = coord.pending.waiters
		}
		coord.mu.Unlock()
		if waiting == waiters {
			break
		}
		if time.Now().After(deadline) {
			close(release)
			t.Fatalf("only %d/%d waiters registered", waiting, waiters)
		}
		time.Sleep(time.Millisecond)
	}
	close(release)
	<-leaderDone
	for i := 0; i < waiters; i++ {
		snap := <-waiterDone
		if tree := snap.Tree(os.Getpid()); !slices.Contains(tree, child) {
			t.Fatalf("waiter snapshot missed child %d forked after leader scan started: %v", child, tree)
		}
	}
	if got := scans.Load(); got != 2 {
		t.Fatalf("scans = %d, want 2", got)
	}
}
