package ptyd

import (
	"sync/atomic"
	"testing"
	"time"
)

func TestListDuringShutdownIsUnavailable(t *testing.T) {
	s := NewServer()
	s.closed = true
	for _, op := range []string{"list", "get", "screen"} {
		resp := s.request(Request{Op: op, ID: "old"})
		if resp.OK || resp.Error != ErrUnavailable.Error() {
			t.Fatalf("shutdown %s looked authoritative: %+v", op, resp)
		}
	}
}

// list used to hold the server's lock while taking each terminal's lock, so one
// busy terminal made every lookup (attach, input, resize) wait (audit #6).
func TestListDoesNotHoldTheServerLockWhileWaitingForATerminal(t *testing.T) {
	t.Parallel()
	s := NewServer()
	term, err := s.create(CreateSpec{CWD: shortTemp(t), Command: []string{"sleep", "30"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	term.mu.Lock() // a terminal busy under its lock
	listed := make(chan struct{})
	go func() { s.request(Request{Op: "list"}); close(listed) }()
	time.Sleep(100 * time.Millisecond)
	got := make(chan error, 1)
	go func() { _, err := s.lookup(term.meta.ID); got <- err }()
	select {
	case err := <-got:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		term.mu.Unlock()
		t.Fatal("lookup waited for a list that waits for a terminal")
	}
	term.mu.Unlock()
	select {
	case <-listed:
	case <-time.After(5 * time.Second):
		t.Fatal("list never finished")
	}
}

func TestForegroundCwdIsCachedWhereLookupIsCostly(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	answer := atomic.Value{}
	answer.Store("/a")
	var tm terminal
	tm.cwd = cwdLookup{
		proc: func(pgrp int) string {
			calls.Add(1)
			time.Sleep(50 * time.Millisecond)
			return answer.Load().(string) + "-" + string(rune('0'+pgrp%10))
		},
		costly: true,
		ttl:    200 * time.Millisecond,
	}

	if got := tm.foregroundCwd(1); got != "/a-1" || calls.Load() != 1 {
		t.Fatalf("first lookup %q after %d calls", got, calls.Load())
	}
	start := time.Now()
	for i := 0; i < 20; i++ {
		tm.foregroundCwd(1)
	}
	if calls.Load() != 1 || time.Since(start) > 20*time.Millisecond {
		t.Fatalf("cached reads called the lookup %d times in %v", calls.Load(), time.Since(start))
	}
	answer.Store("/b")
	time.Sleep(250 * time.Millisecond) // older than the TTL
	if got := tm.foregroundCwd(1); got != "/a-1" {
		t.Fatalf("a stale read waited for the refresh: %q", got)
	}
	time.Sleep(150 * time.Millisecond)
	if got := tm.foregroundCwd(1); got != "/b-1" || calls.Load() != 2 {
		t.Fatalf("after the background refresh: %q, %d calls", got, calls.Load())
	}
	if got := tm.foregroundCwd(2); got != "/b-2" || calls.Load() != 3 {
		t.Fatalf("a new foreground group is looked up at once: %q, %d calls", got, calls.Load())
	}
}
