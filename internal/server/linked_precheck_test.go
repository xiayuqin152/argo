package server

import (
	"testing"
	"time"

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
