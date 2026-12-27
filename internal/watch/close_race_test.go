package watch

import (
	"testing"
	"time"
)

// syntheticHubSub builds a hub/sub pair without an fsnotify instance, so this
// lifecycle regression is independent of the per-user inotify budget. The
// subscription owns one root with refs=1; no dirs are registered, so a
// winning Sub.Close releases the root without touching h.fs (nil).
func syntheticHubSub() (*Hub, *Sub) {
	h := NewHub()
	r := &root{path: "/r", real: "/r", refs: 1, ready: make(chan struct{}), files: map[string]struct{}{}}
	close(r.ready)
	h.roots[r.path] = r
	c := make(chan Event, 64)
	s := &Sub{C: c, c: c, hub: h, roots: map[string]*root{r.path: r}, used: 1}
	h.subs[s] = struct{}{}
	return h, s
}

func closed(done <-chan struct{}) bool {
	select {
	case <-done:
		return true
	default:
		return false
	}
}

func assertClosedOnce(t *testing.T, h *Hub, s *Sub) {
	t.Helper()
	if _, ok := <-s.C; ok {
		t.Fatal("subscription channel is still open")
	}
	if !h.closed {
		t.Fatal("hub did not close")
	}
	if len(h.subs) != 0 || len(h.roots) != 0 || len(h.gitDirs) != 0 || len(h.dirs) != 0 || len(h.recent) != 0 {
		t.Fatalf("cleanup left state: subs=%d roots=%d dirs=%d gitDirs=%d recent=%d", len(h.subs), len(h.roots), len(h.dirs), len(h.gitDirs), len(h.recent))
	}
	if !closed(h.ctx.Done()) {
		t.Fatal("hub done channel is still open")
	}
}

func TestHubCloseJoinsRunningBatch(t *testing.T) {
	h, s := syntheticHubSub()
	entered, exited := make(chan struct{}), make(chan struct{})
	h.OnFiles = func(string, []string) {
		close(entered)
		<-h.ctx.Done()
		close(exited)
	}
	h.mu.Lock()
	h.fileChangedLocked(s.roots["/r"], "/r/edit.go")
	h.mu.Unlock()
	<-entered
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	if !closed(exited) {
		t.Fatal("Close returned before the active file batch exited")
	}
}

// The former lifecycle nested sync.Once and h.mu in opposite orders:
// Hub.Close held h.mu and waited for the subscription's once, while
// Sub.Close held once and waited for h.mu. Repeated simultaneous closes must
// finish within a tight bound; a deadlock fails the test instead of hanging it.
func TestHubAndSubCloseRaceCompletes(t *testing.T) {
	const rounds = 500
	for i := 0; i < rounds; i++ {
		h, s := syntheticHubSub()
		if i%2 != 0 {
			// Alternate the direct close and the case where a blocked
			// sender owns the channel and has more pending refreshes.
			for range cap(s.C) + 2 {
				h.NotifyWorktrees("/common")
			}
		}
		start := make(chan struct{})
		done := make(chan struct{}, 2)
		go func() { <-start; _ = h.Close(); done <- struct{}{} }()
		go func() { <-start; s.Close(); done <- struct{}{} }()
		close(start)
		timer := time.NewTimer(2 * time.Second)
		for n := 0; n < 2; n++ {
			select {
			case <-done:
			case <-timer.C:
				timer.Stop()
				t.Fatalf("round %d: Hub.Close and Sub.Close did not finish", i)
			}
		}
		if i%2 != 0 {
		drain:
			for {
				select {
				case _, ok := <-s.C:
					if !ok {
						break drain
					}
				case <-timer.C:
					t.Fatalf("round %d: blocked sender did not close", i)
				}
			}
		}
		timer.Stop()
		assertClosedOnce(t, h, s)
	}
}

// Both close orders, repeated double closes and a close after the hub stopped
// are idempotent: exactly one channel close and one cleanup.
func TestSubAndHubCloseAreIdempotent(t *testing.T) {
	for _, hubFirst := range []bool{true, false} {
		h, s := syntheticHubSub()
		if hubFirst {
			if err := h.Close(); err != nil {
				t.Fatal(err)
			}
			s.Close()
		} else {
			s.Close()
			if err := h.Close(); err != nil {
				t.Fatal(err)
			}
		}
		s.Close()
		if err := h.Close(); err != nil {
			t.Fatal(err)
		}
		assertClosedOnce(t, h, s)
	}
}

// A retained recent context subscription is closed by the hub exactly like an
// open one; the hub clears its retention list and never sends on the closed
// channel during teardown.
func TestHubCloseClosesRetainedRecentSubscription(t *testing.T) {
	h, s := syntheticHubSub()
	// Seed the retained state that Sub.Close leaves behind.
	delete(h.subs, s)
	s.keep = true
	s.closed = true
	close(s.c)
	h.recent = []*Sub{s}
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	if len(h.recent) != 0 || len(h.roots) != 0 || !closed(h.ctx.Done()) {
		t.Fatal("hub did not release the retained recent subscription")
	}
	if _, ok := <-s.C; ok {
		t.Fatal("retained subscription channel is still open")
	}
}
