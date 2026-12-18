package server

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"loom/internal/gitx"
	"loom/internal/workspace"
)

func fakeWorkTreeAt(t *testing.T, root string) string {
	t.Helper()
	gitDir := filepath.Join(root, ".git")
	if err := os.MkdirAll(filepath.Join(gitDir, "refs", "heads"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte("ref: refs/heads/main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gitDir, "index"), []byte("v1"), 0o644); err != nil {
		t.Fatal(err)
	}
	return root
}

func TestGitStatusCacheBoundedRootsAndLRUEviction(t *testing.T) {
	t.Parallel()
	c := newGitStatusCache()
	base := t.TempDir()

	total := maxGitStatusCache + 80
	roots := make([]string, total)
	for i := range total {
		roots[i] = fakeWorkTreeAt(t, filepath.Join(base, fmt.Sprintf("wt-%04d", i)))
	}

	var calls atomic.Int32
	compute := func(root string) func(context.Context) gitStatusResult {
		return func(context.Context) gitStatusResult {
			calls.Add(1)
			return gitStatusResult{
				found: true,
				status: &repoStatus{
					Root:   root,
					Branch: "main",
					Files:  []gitx.FileStatus{{Path: filepath.Join(root, "a.go"), Status: "M"}},
				},
			}
		}
	}

	// Fill up to maxGitStatusCache.
	for i := range maxGitStatusCache {
		res := c.get(context.Background(), roots[i], true, compute(roots[i]))
		if res.err != nil || !res.found || res.status.Root != roots[i] {
			t.Fatalf("get(%d) = %+v", i, res)
		}
	}

	// Touch roots[0] so it becomes MRU and survives eviction while roots[1] stays LRU.
	beforeCalls := calls.Load()
	if res := c.get(context.Background(), roots[0], true, compute(roots[0])); res.err != nil || !res.found {
		t.Fatalf("hot hit failed: %+v", res)
	}
	if calls.Load() != beforeCalls {
		t.Fatalf("hot root recomputed on cache hit: %d -> %d", beforeCalls, calls.Load())
	}

	// Insert 80 more distinct roots and assert the map stays capped at maxGitStatusCache.
	for i := maxGitStatusCache; i < total; i++ {
		res := c.get(context.Background(), roots[i], true, compute(roots[i]))
		if res.err != nil || !res.found {
			t.Fatalf("get(%d) = %+v", i, res)
		}
		c.mu.Lock()
		n := len(c.roots)
		c.mu.Unlock()
		if n > maxGitStatusCache {
			t.Fatalf("c.roots grew past cap after root %d: %d > %d", i, n, maxGitStatusCache)
		}
	}

	c.mu.Lock()
	_, hotKept := c.roots[roots[0]]
	_, coldKept := c.roots[roots[1]]
	finalLen := len(c.roots)
	c.mu.Unlock()
	if finalLen != maxGitStatusCache {
		t.Fatalf("len(c.roots) = %d, want %d", finalLen, maxGitStatusCache)
	}
	if !hotKept {
		t.Fatal("hot MRU root was evicted")
	}
	if coldKept {
		t.Fatal("cold LRU root was not evicted")
	}
}

func TestGitStatusCacheUnknownInvalidateAndNonCacheablePruned(t *testing.T) {
	t.Parallel()
	c := newGitStatusCache()

	// Invalidating unknown roots must never grow c.roots.
	for i := range 500 {
		c.invalidate(fmt.Sprintf("/nonexistent/ephemeral/wt-%d", i))
	}
	c.mu.Lock()
	n := len(c.roots)
	c.mu.Unlock()
	if n != 0 {
		t.Fatalf("unknown invalidate inserted %d entries into c.roots, want 0", n)
	}

	// Invalidating a known cached root clears both cached status and metadata.
	root := fakeWorkTree(t)
	res := c.get(context.Background(), root, true, func(context.Context) gitStatusResult {
		return gitStatusResult{found: true, status: &repoStatus{Root: root, Branch: "main"}}
	})
	if res.err != nil || !res.found {
		t.Fatalf("initial cached get = %+v", res)
	}
	c.invalidate(root)
	c.mu.Lock()
	ent := c.roots[root]
	if ent == nil || ent.cached != nil || ent.meta.valid {
		c.mu.Unlock()
		t.Fatalf("invalidate did not clear cached/meta: %+v", ent)
	}
	c.mu.Unlock()

	// Non-cacheable gets coalesce concurrent waiters and prune the map entry once the flight ends.
	uncacheable := filepath.Join(t.TempDir(), "sub")
	if err := os.MkdirAll(uncacheable, 0o755); err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	compute := func(context.Context) gitStatusResult {
		calls.Add(1)
		close(started)
		<-release
		return gitStatusResult{found: true, status: &repoStatus{Root: uncacheable, Branch: "dev"}}
	}

	var wg sync.WaitGroup
	results := make([]gitStatusResult, 2)
	wg.Add(1)
	go func() {
		defer wg.Done()
		results[0] = c.get(context.Background(), uncacheable, false, compute)
	}()
	<-started
	wg.Add(1)
	go func() {
		defer wg.Done()
		results[1] = c.get(context.Background(), uncacheable, false, compute)
	}()
	// Give the waiter a moment to attach to the in-flight entry.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		c.mu.Lock()
		attached := c.roots[uncacheable] != nil && c.roots[uncacheable].flight != nil && c.roots[uncacheable].flight.callers == 2
		c.mu.Unlock()
		if attached {
			break
		}
		time.Sleep(time.Millisecond)
	}
	close(release)
	wg.Wait()

	if calls.Load() != 1 {
		t.Fatalf("non-cacheable coalesced calls = %d, want 1", calls.Load())
	}
	for i, r := range results {
		if r.err != nil || !r.found || r.status.Branch != "dev" {
			t.Fatalf("caller %d result = %+v", i, r)
		}
	}
	c.mu.Lock()
	_, leaked := c.roots[uncacheable]
	c.mu.Unlock()
	if leaked {
		t.Fatal("non-cacheable root leaked in c.roots after flight completion")
	}
}

func TestGitStatusCacheForgetActiveFlightAndConcurrentStampOf(t *testing.T) {
	t.Parallel()
	c := newGitStatusCache()
	idleRoot := fakeWorkTree(t)
	flightRoot := fakeWorkTree(t)

	// Populate idleRoot, then forget using an uncleaned path spelling.
	res := c.get(context.Background(), idleRoot, true, func(context.Context) gitStatusResult {
		return gitStatusResult{found: true, status: &repoStatus{Root: idleRoot, Branch: "main"}}
	})
	if res.err != nil || !res.found {
		t.Fatalf("idle get = %+v", res)
	}
	c.forget(idleRoot + string(filepath.Separator) + ".")
	c.mu.Lock()
	_, idleExists := c.roots[idleRoot]
	c.mu.Unlock()
	if idleExists {
		t.Fatal("forget did not remove idle root")
	}

	// forget while a cacheable flight is active must prune the entry as soon as compute exits.
	started := make(chan struct{})
	release := make(chan struct{})
	done := make(chan gitStatusResult, 1)
	go func() {
		done <- c.get(context.Background(), flightRoot, true, func(context.Context) gitStatusResult {
			close(started)
			<-release
			return gitStatusResult{found: true, status: &repoStatus{Root: flightRoot, Branch: "feat"}}
		})
	}()
	<-started
	c.forget(flightRoot)
	close(release)
	got := <-done
	if got.err != nil || !got.found || got.status.Branch != "feat" {
		t.Fatalf("in-flight leader result = %+v", got)
	}
	c.mu.Lock()
	_, flightExists := c.roots[flightRoot]
	c.mu.Unlock()
	if flightExists {
		t.Fatal("forgotten in-flight root was cached or left in c.roots")
	}

	// Concurrent forget + stampOf + get race check.
	raceRoot := fakeWorkTree(t)
	var wg sync.WaitGroup
	stop := make(chan struct{})
	wg.Add(2)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				_ = c.stampOf(raceRoot)
			}
		}
	}()
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				_ = c.get(context.Background(), raceRoot, true, func(context.Context) gitStatusResult {
					return gitStatusResult{found: true, status: &repoStatus{Root: raceRoot}}
				})
			}
		}
	}()
	for range 100 {
		c.forget(raceRoot)
		time.Sleep(time.Millisecond)
	}
	close(stop)
	wg.Wait()
	c.forget(raceRoot)
	c.mu.Lock()
	_, raceExists := c.roots[raceRoot]
	c.mu.Unlock()
	if raceExists {
		t.Fatal("raceRoot remained in c.roots after final forget")
	}
}

func TestGitStatusCacheEvictsOnLinkedDropAndWorkspaceDelete(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	a, b := e.repos()

	// Seed gitCache for both repos.
	for _, r := range []string{a, b} {
		res := e.s.gitCache.get(context.Background(), r, true, func(context.Context) gitStatusResult {
			return gitStatusResult{found: true, status: &repoStatus{Root: r, Branch: "main"}}
		})
		if res.err != nil || !res.found {
			t.Fatalf("seed %s: %+v", r, res)
		}
	}

	// 1. linkedWorktrees.publishLocked dropping checkout a evicts a from gitCache while keeping b.
	common := filepath.Join(a, ".git")
	e.s.linked.mu.Lock()
	e.s.linked.repos[common] = &linkedRepo{
		read: 1,
		checkouts: []linkedCheckout{
			{root: workspace.Root{Path: a}},
			{root: workspace.Root{Path: b}},
		},
	}
	_, dropped := e.s.linked.publishLocked(common, &linkedRepo{
		checkouts: []linkedCheckout{
			{root: workspace.Root{Path: b}},
		},
	})
	e.s.linked.mu.Unlock()
	if len(dropped) != 1 || dropped[0] != a {
		t.Fatalf("publishLocked dropped = %v, want [%s]", dropped, a)
	}
	e.s.linked.onEvict(dropped)
	e.s.gitCache.mu.Lock()
	_, aAfterDrop := e.s.gitCache.roots[a]
	_, bAfterDrop := e.s.gitCache.roots[b]
	e.s.gitCache.mu.Unlock()
	if aAfterDrop {
		t.Fatal("dropped checkout a remained in gitCache")
	}
	if !bAfterDrop {
		t.Fatal("kept checkout b was evicted from gitCache")
	}

	// 2. linkedWorktrees.removed(wt) immediately evicts wt from gitCache via onEvict.
	wt := fakeWorkTree(t)
	_ = e.s.gitCache.get(context.Background(), wt, true, func(context.Context) gitStatusResult {
		return gitStatusResult{found: true, status: &repoStatus{Root: wt}}
	})
	e.s.linked.removed(wt)
	e.s.gitCache.mu.Lock()
	_, wtAfterRemoved := e.s.gitCache.roots[wt]
	e.s.gitCache.mu.Unlock()
	if wtAfterRemoved {
		t.Fatal("linked.removed did not evict wt from gitCache")
	}

	// 2b. linkedWorktrees.invalidateExternal evicts external worktree roots from gitCache.
	extWT := fakeWorkTree(t)
	_ = e.s.gitCache.get(context.Background(), extWT, true, func(context.Context) gitStatusResult {
		return gitStatusResult{found: true, status: &repoStatus{Root: extWT}}
	})
	e.s.linked.invalidateExternal("proj-1", extWT)
	e.s.gitCache.mu.Lock()
	_, extAfterInvalidate := e.s.gitCache.roots[extWT]
	e.s.gitCache.mu.Unlock()
	if extAfterInvalidate {
		t.Fatal("linked.invalidateExternal did not evict extWT from gitCache")
	}

	// 3. DELETE /api/workspaces/{id} forgets all deleted workspace roots from gitCache.
	wsID := e.workspace(b)
	_ = e.s.gitCache.get(context.Background(), b, true, func(context.Context) gitStatusResult {
		return gitStatusResult{found: true, status: &repoStatus{Root: b}}
	})
	e.api(http.MethodDelete, "/api/workspaces/"+wsID, nil, nil)
	e.s.gitCache.mu.Lock()
	_, bAfterWSDelete := e.s.gitCache.roots[b]
	e.s.gitCache.mu.Unlock()
	if bAfterWSDelete {
		t.Fatal("deleteWorkspace did not evict workspace root from gitCache")
	}
}
