package server

import (
	"context"
	"errors"
	"testing"
	"time"

	"loom/internal/discover"
	"loom/internal/watch"
	"loom/internal/workspace"
)

// TestLinkedActivityCoalescesABurst (featscan4 #5): a burst of working-tree
// file events for one repository arms a single timer and ends in one
// worktrees frame, never a frame per edit. The frame must not be sent before
// the owner's state is known.
func TestLinkedActivityCoalescesABurst(t *testing.T) {
	store := workspace.OpenAt(t.TempDir() + "/workspaces.json")
	hub := watch.NewHub()
	t.Cleanup(func() { hub.Close() })
	l := newLinkedWorktrees(store, hub)
	const common = "/repo/.git"
	// Seed a known repository so a signal is allowed to go out.
	l.mu.Lock()
	l.repos[common] = &linkedRepo{}
	l.byPath["/repo/wt"] = common
	l.mu.Unlock()

	sub, err := hub.Subscribe(nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(sub.Close)

	// A burst of file events before the debounce window elapses.
	for i := 0; i < 10; i++ {
		l.filesChanged("/repo/wt")
	}
	l.mu.Lock()
	pending := len(l.activity)
	l.mu.Unlock()
	if pending != 1 {
		t.Fatalf("burst armed %d timers, want exactly 1", pending)
	}

	frames := 0
	deadline := time.After(5 * time.Second)
	for frames == 0 {
		select {
		case ev := <-sub.C:
			if ev.Type == "worktrees" && ev.Root == common {
				frames++
			}
		case <-deadline:
			t.Fatal("no coalesced worktrees frame arrived")
		}
	}
	// No further frame follows once the single timer fired.
	select {
	case ev := <-sub.C:
		t.Fatalf("unexpected extra frame: %+v", ev)
	case <-time.After(activityDelay + 200*time.Millisecond):
	}
	if frames != 1 {
		t.Fatalf("got %d frames, want 1", frames)
	}
}

// TestLinkedTouchRelistsBeforeSignalling: a git metadata event asks for both
// a re-read and a frame; the pending record must carry both flags so the frame
// is only sent after the relist.
func TestLinkedTouchRelistsBeforeSignalling(t *testing.T) {
	store := workspace.OpenAt(t.TempDir() + "/workspaces.json")
	hub := watch.NewHub()
	t.Cleanup(func() { hub.Close() })
	l := newLinkedWorktrees(store, hub)
	const common = "/repo/.git"
	l.mu.Lock()
	l.repos[common] = &linkedRepo{}
	l.byPath["/repo/wt"] = common
	l.mu.Unlock()

	l.touch("/repo/wt")
	l.mu.Lock()
	p := l.activity[common]
	relist, signal := p != nil && p.relist, p != nil && p.signal
	l.mu.Unlock()
	if !relist || !signal {
		t.Fatalf("touch pending = {relist:%v signal:%v}, want both true", relist, signal)
	}

	// A later file-only event merges into the same timer without downgrading
	// the pending relist.
	l.filesChanged("/repo/wt")
	l.mu.Lock()
	timers := len(l.activity)
	relist2 := l.activity[common].relist
	l.mu.Unlock()
	if timers != 1 || !relist2 {
		t.Fatalf("merged activity = %d timers, relist %v; want 1 timer keeping relist", timers, relist2)
	}
}

func TestLinkedRootsSteadyStateZeroSyscallsAndReindexRetainsExternal(t *testing.T) {
	store := workspace.OpenAt(t.TempDir() + "/workspaces.json")
	hub := watch.NewHub()
	t.Cleanup(func() { hub.Close() })
	l := newLinkedWorktrees(store, hub)

	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	l.now = func() time.Time { return now }

	evalCalls := 0
	inspectCalls := 0
	l.evalSymlinks = func(p string) (string, error) {
		evalCalls++
		if !l.mu.TryLock() {
			t.Errorf("l.mu held during evalSymlinks(%s)", p)
		} else {
			l.mu.Unlock()
		}
		return p, nil
	}
	l.inspectFn = func(p string) (discover.Checkout, error) {
		inspectCalls++
		if !l.mu.TryLock() {
			t.Errorf("l.mu held during inspectFn(%s)", p)
		} else {
			l.mu.Unlock()
		}
		return discover.Checkout{Path: p, Primary: "/repo/main", Common: "/repo/.git", Linked: true}, nil
	}

	proj := workspace.Project{
		ID: "p1",
		Roots: []workspace.Root{
			{Path: "/saved/repo", Kind: discover.KindMain},
		},
		ExternalWorktrees: []workspace.ExternalWorktree{
			{Path: "/ext/wt1"},
		},
	}

	// Cold call resolves canonical paths and inspects the external worktree once.
	got := l.roots(proj)
	if len(got) != 2 || got[0].Path != "/saved/repo" || got[1].Path != "/ext/wt1" || !got[1].External {
		t.Fatalf("cold roots = %+v", got)
	}
	if evalCalls != 2 || inspectCalls != 1 {
		t.Fatalf("cold calls: eval=%d inspect=%d, want 2, 1", evalCalls, inspectCalls)
	}

	// Steady-state calls must perform zero EvalSymlinks and zero Inspect calls.
	evalCalls, inspectCalls = 0, 0
	for i := 0; i < 5; i++ {
		got = l.roots(proj)
		if len(got) != 2 || got[1].Path != "/ext/wt1" || !got[1].External {
			t.Fatalf("steady roots[%d] = %+v", i, got)
		}
	}
	if evalCalls != 0 || inspectCalls != 0 {
		t.Fatalf("steady-state performed syscalls: eval=%d inspect=%d", evalCalls, inspectCalls)
	}

	// reindexLocked must retain active external worktrees in l.inspect and evict inactive ones.
	l.mu.Lock()
	l.inspect["/stale/wt"] = inspectEntry{root: workspace.Root{Path: "/stale/wt"}, ok: true, checkedAt: now}
	l.reindexLocked()
	_, extKept := l.inspect["/ext/wt1"]
	_, staleKept := l.inspect["/stale/wt"]
	l.mu.Unlock()
	if !extKept {
		t.Fatal("reindexLocked evicted active external worktree from l.inspect")
	}
	if staleKept {
		t.Fatal("reindexLocked failed to evict inactive path from l.inspect")
	}
	// Still zero syscalls after reindexLocked.
	got = l.roots(proj)
	if evalCalls != 0 || inspectCalls != 0 || len(got) != 2 {
		t.Fatalf("after reindexLocked: eval=%d inspect=%d len=%d", evalCalls, inspectCalls, len(got))
	}
}

func TestLinkedExternalNegativeCacheTTLInvalidateAndSync(t *testing.T) {
	store := workspace.OpenAt(t.TempDir() + "/workspaces.json")
	hub := watch.NewHub()
	t.Cleanup(func() { hub.Close() })
	l := newLinkedWorktrees(store, hub)

	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	l.now = func() time.Time { return now }

	extExists := false
	inspectCalls := 0
	l.evalSymlinks = func(p string) (string, error) { return p, nil }
	l.inspectFn = func(p string) (discover.Checkout, error) {
		inspectCalls++
		if !extExists {
			return discover.Checkout{}, errors.New("not found")
		}
		return discover.Checkout{Path: p, Primary: "/repo/main", Common: "/repo/.git", Linked: true}, nil
	}

	proj := workspace.Project{
		ID:                "p1",
		ExternalWorktrees: []workspace.ExternalWorktree{{Path: "/ext/vanished"}},
	}

	// First call misses and caches negative inspect entry.
	if got := l.roots(proj); len(got) != 0 {
		t.Fatalf("expected 0 roots for vanished external, got %+v", got)
	}
	if inspectCalls != 1 {
		t.Fatalf("expected 1 inspect call, got %d", inspectCalls)
	}

	// Before inspectMissTTL, negative cache avoids re-probing.
	now = now.Add(inspectMissTTL - time.Second)
	if got := l.roots(proj); len(got) != 0 {
		t.Fatalf("expected 0 roots within negative TTL, got %+v", got)
	}
	if inspectCalls != 1 {
		t.Fatalf("negative cache was bypassed: inspectCalls=%d", inspectCalls)
	}

	// After inspectMissTTL expires, roots re-probes and picks up the restored worktree.
	extExists = true
	now = now.Add(time.Second)
	if got := l.roots(proj); len(got) != 1 || got[0].Path != "/ext/vanished" || !got[0].External {
		t.Fatalf("expected restored external after TTL expiry, got %+v", got)
	}
	if inspectCalls != 2 {
		t.Fatalf("expected 2nd inspect call after TTL, got %d", inspectCalls)
	}

	// invalidateExternal forces immediate re-probe even before TTL.
	extExists = false
	l.invalidateExternal("p1", "/ext/vanished")
	if got := l.roots(proj); len(got) != 0 {
		t.Fatalf("expected 0 roots after invalidateExternal, got %+v", got)
	}
	if inspectCalls != 3 {
		t.Fatalf("expected 3rd inspect call after invalidateExternal, got %d", inspectCalls)
	}

	// sync() refreshes external worktrees outside l.mu and updates l.inspect.
	extDir := t.TempDir()
	savedProj, _, err := store.CreateProject("demo", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.SetExternalWorktree(savedProj.ID, extDir, workspace.ExternalShown); err != nil {
		t.Fatal(err)
	}
	extExists = true
	l.sync(context.Background())
	l.mu.Lock()
	ent, ok := l.inspect[extDir]
	l.mu.Unlock()
	if !ok || !ent.ok || ent.root.Path != extDir {
		t.Fatalf("sync did not populate l.inspect for external worktree: ok=%v ent=%+v", ok, ent)
	}
}

func TestLinkedLabelAndCommonOfUnlockDuringDiskIO(t *testing.T) {
	store := workspace.OpenAt(t.TempDir() + "/workspaces.json")
	hub := watch.NewHub()
	t.Cleanup(func() { hub.Close() })
	l := newLinkedWorktrees(store, hub)

	failNext := true
	inspectCalls := 0
	l.inspectFn = func(p string) (discover.Checkout, error) {
		inspectCalls++
		if !l.mu.TryLock() {
			t.Errorf("l.mu held during label inspectFn(%s)", p)
		} else {
			l.mu.Unlock()
		}
		if failNext {
			return discover.Checkout{}, errors.New("transient git worktree add race")
		}
		return discover.Checkout{Path: p, Primary: "/repo/main", Common: "/repo/.git", Linked: true}, nil
	}

	// label must NOT negatively cache failures.
	if _, ok := l.label("/repo/wt-new"); ok {
		t.Fatal("expected label failure on transient error")
	}
	failNext = false
	r, ok := l.label("/repo/wt-new")
	if !ok || r.Path != "/repo/wt-new" {
		t.Fatalf("label did not retry after transient failure: ok=%v r=%+v", ok, r)
	}
	if inspectCalls != 2 {
		t.Fatalf("expected 2 inspect calls (no negative caching in label), got %d", inspectCalls)
	}
	// Positive result IS cached.
	if _, ok := l.label("/repo/wt-new"); !ok || inspectCalls != 2 {
		t.Fatalf("positive label result was not cached: inspectCalls=%d", inspectCalls)
	}

	// commonOf must unlock l.mu before evalSymlinks on cache miss.
	evalCalls := 0
	l.evalSymlinks = func(p string) (string, error) {
		evalCalls++
		if !l.mu.TryLock() {
			t.Errorf("l.mu held during commonOf evalSymlinks(%s)", p)
		} else {
			l.mu.Unlock()
		}
		return "/real/wt", nil
	}
	l.mu.Lock()
	l.byPath["/real/wt"] = "/repo/.git"
	l.mu.Unlock()

	if c := l.commonOf("/alias/wt"); c != "/repo/.git" || evalCalls != 1 {
		t.Fatalf("commonOf miss = %q (evalCalls=%d), want /repo/.git (1)", c, evalCalls)
	}
	// Second call hits canonical cache with 0 evalSymlinks calls.
	if c := l.commonOf("/alias/wt"); c != "/repo/.git" || evalCalls != 1 {
		t.Fatalf("commonOf hit = %q (evalCalls=%d), want /repo/.git (1)", c, evalCalls)
	}
}

func TestLinkedRootsPhase2DoesNotOverwriteConcurrentInspectUpdates(t *testing.T) {
	store := workspace.OpenAt(t.TempDir() + "/workspaces.json")
	hub := watch.NewHub()
	t.Cleanup(func() { hub.Close() })
	l := newLinkedWorktrees(store, hub)

	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	l.now = func() time.Time { return now }
	l.evalSymlinks = func(p string) (string, error) { return p, nil }

	extUpdated := "/ext/updated-by-sync"
	extInvalidated := "/ext/invalidated"
	extMiss := "/ext/cold-miss"

	// Pre-populate canonical entries for all three and positive inspect entries
	// for extUpdated and extInvalidated (leaving extMiss cold to trigger unlock).
	l.mu.Lock()
	for _, p := range []string{extUpdated, extInvalidated, extMiss} {
		l.canonical[p] = canonicalEntry{path: p, ok: true, checkedAt: now}
	}
	l.inspect[extUpdated] = inspectEntry{
		root:      workspace.Root{Path: extUpdated, Name: "updated", Kind: discover.KindWorktree},
		ok:        true,
		checkedAt: now,
	}
	l.inspect[extInvalidated] = inspectEntry{
		root:      workspace.Root{Path: extInvalidated, Name: "invalidated", Kind: discover.KindWorktree},
		ok:        true,
		checkedAt: now,
	}
	l.mu.Unlock()

	l.inspectFn = func(p string) (discover.Checkout, error) {
		if p != extMiss {
			t.Errorf("unexpected inspectFn(%q), want only %q", p, extMiss)
		}
		// Simulate concurrent sync() updating extUpdated to ok:false and
		// concurrent invalidateExternal() deleting extInvalidated while l.mu is unlocked.
		l.mu.Lock()
		l.inspect[extUpdated] = inspectEntry{ok: false, checkedAt: now}
		l.mu.Unlock()
		l.invalidateExternal("p1", extInvalidated)
		return discover.Checkout{Path: p, Primary: "/repo/main", Common: "/repo/.git", Linked: true}, nil
	}

	proj := workspace.Project{
		ID: "p1",
		ExternalWorktrees: []workspace.ExternalWorktree{
			{Path: extUpdated},
			{Path: extInvalidated},
			{Path: extMiss},
		},
	}
	_ = l.roots(proj)

	l.mu.Lock()
	defer l.mu.Unlock()
	if ent, ok := l.inspect[extUpdated]; !ok || ent.ok {
		t.Fatalf("l.inspect[%q] overwritten with stale entry: ok=%v ent=%+v", extUpdated, ok, ent)
	}
	if ent, ok := l.inspect[extInvalidated]; ok {
		t.Fatalf("l.inspect[%q] resurrected after invalidateExternal: ent=%+v", extInvalidated, ent)
	}
	if ent, ok := l.inspect[extMiss]; !ok || !ent.ok || ent.root.Path != extMiss {
		t.Fatalf("l.inspect[%q] not stored after cold probe: ok=%v ent=%+v", extMiss, ok, ent)
	}
}
