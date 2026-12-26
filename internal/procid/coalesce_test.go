package procid

import (
	"sync/atomic"
	"testing"
	"time"
)

func TestTreeSnapshotCoordinatorCoalescesInFlightCalls(t *testing.T) {
	const callers = 20
	var scans atomic.Int32
	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	coord := newTreeSnapshotCoordinator(func() TreeSnapshot {
		n := scans.Add(1)
		if n == 1 {
			close(firstStarted)
			<-releaseFirst
		}
		return TreeSnapshot{ok: true, pids: []int{int(n)}, children: map[int][]int{}}
	})

	results := make(chan TreeSnapshot, callers)
	go func() { results <- coord.take() }()
	<-firstStarted
	for i := 1; i < callers; i++ {
		go func() { results <- coord.take() }()
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		coord.mu.Lock()
		waiting := 0
		if coord.pending != nil {
			waiting = coord.pending.waiters
		}
		coord.mu.Unlock()
		if waiting == callers-1 {
			break
		}
		if time.Now().After(deadline) {
			close(releaseFirst)
			t.Fatalf("only %d/%d waiters registered", waiting, callers-1)
		}
		time.Sleep(time.Millisecond)
	}
	close(releaseFirst)

	rounds := map[int]int{}
	for i := 0; i < callers; i++ {
		snap := <-results
		pids, ok := snap.PIDs()
		if !ok || len(pids) != 1 {
			t.Fatalf("snapshot = %+v ok=%v, want one pid", snap, ok)
		}
		rounds[pids[0]]++
	}
	if got := scans.Load(); got != 2 {
		t.Fatalf("scans = %d, want 2 (leader round + one shared next round)", got)
	}
	if rounds[1] != 1 || rounds[2] != callers-1 {
		t.Fatalf("round distribution = %v, want leader in round 1 and %d waiters in round 2", rounds, callers-1)
	}
}

func TestTreeSnapshotCoordinatorNeverServesCompletedSnapshot(t *testing.T) {
	var scans atomic.Int32
	coord := newTreeSnapshotCoordinator(func() TreeSnapshot {
		n := int(scans.Add(1))
		return TreeSnapshot{ok: true, pids: []int{n}, children: map[int][]int{}}
	})
	for i := 1; i <= 5; i++ {
		snap := coord.take()
		pids, ok := snap.PIDs()
		if !ok || len(pids) != 1 || pids[0] != i {
			t.Fatalf("call %d got pids=%v ok=%v, want [%d]", i, pids, ok, i)
		}
	}
	if got := scans.Load(); got != 5 {
		t.Fatalf("sequential calls ran %d scans, want 5 (no cross-call cache)", got)
	}
}

func TestTreeSnapshotPIDsReturnsCopy(t *testing.T) {
	snap := TreeSnapshot{ok: true, pids: []int{1, 2, 3}, children: map[int][]int{}}
	got, ok := snap.PIDs()
	if !ok {
		t.Fatal("PIDs() ok=false")
	}
	got[0] = 99
	again, _ := snap.PIDs()
	if again[0] != 1 {
		t.Fatalf("mutating returned PIDs changed snapshot: %v", again)
	}
}

func waitForTreeSnapshotWaiters(t *testing.T, coord *treeSnapshotCoordinator, want int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		coord.mu.Lock()
		waiting := 0
		if coord.pending != nil {
			waiting = coord.pending.waiters
		}
		coord.mu.Unlock()
		if waiting == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("only %d/%d waiters registered", waiting, want)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestTreeSnapshotCoordinatorLeaderPanicResetsWithoutPending(t *testing.T) {
	var scans atomic.Int32
	coord := newTreeSnapshotCoordinator(func() TreeSnapshot {
		if scans.Add(1) == 1 {
			panic("leader scan boom")
		}
		return TreeSnapshot{ok: true, pids: []int{2}, children: map[int][]int{}}
	})
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("leader scan panic did not propagate")
			}
		}()
		coord.take()
	}()
	snap := coord.take()
	pids, ok := snap.PIDs()
	if !ok || len(pids) != 1 || pids[0] != 2 {
		t.Fatalf("after leader panic got %v ok=%v, want [2]", pids, ok)
	}
	if got := scans.Load(); got != 2 {
		t.Fatalf("scans = %d, want 2", got)
	}
}

func TestTreeSnapshotCoordinatorLeaderPanicAdvancesPending(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var scans atomic.Int32
	coord := newTreeSnapshotCoordinator(func() TreeSnapshot {
		n := scans.Add(1)
		if n == 1 {
			close(started)
			<-release
			panic("leader scan boom")
		}
		return TreeSnapshot{ok: true, pids: []int{int(n)}, children: map[int][]int{}}
	})
	leaderPanic := make(chan any, 1)
	go func() {
		defer func() { leaderPanic <- recover() }()
		coord.take()
	}()
	<-started
	waiter := make(chan TreeSnapshot, 1)
	go func() { waiter <- coord.take() }()
	waitForTreeSnapshotWaiters(t, coord, 1)
	close(release)
	if r := <-leaderPanic; r == nil {
		t.Fatal("leader scan panic did not propagate")
	}
	snap := <-waiter
	pids, ok := snap.PIDs()
	if !ok || len(pids) != 1 || pids[0] != 2 {
		t.Fatalf("waiter after leader panic got %v ok=%v, want fresh round [2]", pids, ok)
	}
	next := coord.take()
	nextPIDs, ok := next.PIDs()
	if !ok || len(nextPIDs) != 1 || nextPIDs[0] != 3 {
		t.Fatalf("next call got %v ok=%v, want [3]", nextPIDs, ok)
	}
}

func TestTreeSnapshotCoordinatorBackgroundPanicWakesWaiters(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var scans atomic.Int32
	coord := newTreeSnapshotCoordinator(func() TreeSnapshot {
		n := scans.Add(1)
		switch n {
		case 1:
			close(started)
			<-release
			return TreeSnapshot{ok: true, pids: []int{1}, children: map[int][]int{}}
		case 2:
			panic("background round boom")
		default:
			return TreeSnapshot{ok: true, pids: []int{int(n)}, children: map[int][]int{}}
		}
	})
	leader := make(chan TreeSnapshot, 1)
	go func() { leader <- coord.take() }()
	<-started
	waiter := make(chan TreeSnapshot, 1)
	go func() { waiter <- coord.take() }()
	waitForTreeSnapshotWaiters(t, coord, 1)
	close(release)
	leaderSnap := <-leader
	if pids, ok := leaderSnap.PIDs(); !ok || len(pids) != 1 || pids[0] != 1 {
		t.Fatalf("leader snapshot = %v ok=%v, want [1]", pids, ok)
	}
	waiterSnap := <-waiter
	if _, ok := waiterSnap.PIDs(); ok {
		t.Fatalf("waiter after background panic got available snapshot: %+v", waiterSnap)
	}
	next := coord.take()
	nextPIDs, ok := next.PIDs()
	if !ok || len(nextPIDs) != 1 || nextPIDs[0] != 3 {
		t.Fatalf("next call after background panic got %v ok=%v, want [3]", nextPIDs, ok)
	}
}
