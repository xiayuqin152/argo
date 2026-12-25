package procid

import "sync"

// treeSnapshotCall is the shared result of one coalesced scan round for all
// callers that arrived while an earlier scan was already running.
type treeSnapshotCall struct {
	done    chan struct{}
	result  TreeSnapshot
	waiters int
}

// treeSnapshotCoordinator coalesces concurrent TakeTreeSnapshot calls without
// ever serving a completed snapshot across separate calls:
//
//   - A caller that arrives while no scan is running becomes the leader of
//     that scan and returns its own result.
//   - Callers that arrive while scan K is running share the next round K+1.
//     When scan K finishes, one representative runs a fresh scan that starts
//     strictly after those callers arrived, then broadcasts the result to all
//     of them. Callers arriving while K+1 runs similarly share K+2.
//
// Every returned snapshot therefore starts after the call that receives it, so
// processes forked before a call are always visible, while bursts of overlap
// collapse to at most two full scans.
type treeSnapshotCoordinator struct {
	mu      sync.Mutex
	running bool
	pending *treeSnapshotCall
	scan    func() TreeSnapshot
}

func newTreeSnapshotCoordinator(scan func() TreeSnapshot) *treeSnapshotCoordinator {
	return &treeSnapshotCoordinator{scan: scan}
}

func (c *treeSnapshotCoordinator) take() TreeSnapshot {
	c.mu.Lock()
	if !c.running {
		c.running = true
		c.mu.Unlock()
		// Advance or reset the coordinator even if the leader scan panics, so
		// waiters never stay blocked and later calls are not stuck forever.
		defer func() {
			c.mu.Lock()
			c.finishRoundLocked()
			c.mu.Unlock()
		}()
		return c.scan()
	}
	call := c.pending
	if call == nil {
		call = &treeSnapshotCall{done: make(chan struct{})}
		c.pending = call
	}
	call.waiters++
	c.mu.Unlock()
	<-call.done
	return call.result
}

// finishRoundLocked completes the current round. Pending waiters are handed
// to a single representative running a fresh next round; otherwise the
// coordinator becomes idle. c.mu must be held.
func (c *treeSnapshotCoordinator) finishRoundLocked() {
	call := c.pending
	if call == nil {
		c.running = false
		return
	}
	c.pending = nil
	go c.runRound(call)
}

func (c *treeSnapshotCoordinator) runRound(call *treeSnapshotCall) {
	var result TreeSnapshot
	// A background scan panic must still wake waiters and leave the
	// coordinator consistent; waiters observe an unavailable snapshot.
	defer func() {
		if recover() != nil {
			result = TreeSnapshot{}
		}
		c.mu.Lock()
		call.result = result
		close(call.done)
		c.finishRoundLocked()
		c.mu.Unlock()
	}()
	result = c.scan()
}
