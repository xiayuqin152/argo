package server

import (
	"context"
	"sync"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
)

// Done is first read by sleep after the initial apply found no runtime.
// This barrier makes the next write require a retry, without a timing guess.
type endRetryContext struct {
	context.Context
	waiting chan struct{}
	once    sync.Once
}

func (c *endRetryContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.waiting) })
	return c.Context.Done()
}

func TestEndRecorderRetryLifecycle(t *testing.T) {
	if isolate(t) {
		return
	}
	every := endApplyEvery
	t.Cleanup(func() { endApplyEvery = every })
	for _, c := range []struct {
		name   string
		every  time.Duration
		closed bool
	}{
		{"retry-interval", 10 * time.Millisecond, false},
		{"cancel-long-wait", time.Hour, false},
		{"closed-server", time.Hour, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			waiting := &endRetryContext{Context: ctx, waiting: make(chan struct{})}
			s := &Server{ctx: waiting, closed: c.closed}
			endApplyEvery = c.every
			r := newEndRecorder(s)
			// A later recorder's default must not change this one's retries,
			// even when this recorder has not started its first loop yet.
			endApplyEvery = time.Hour
			m := model.Manifest{ID: "late-runtime", LaunchID: "launch"}
			if err := store.Create(m); err != nil {
				t.Fatal(err)
			}
			r.restarted(m.ID, m.LaunchID, time.Now())
			stopped := make(chan struct{})
			go func() { s.bg.Wait(); close(stopped) }()
			join := func() {
				cancel()
				select {
				case <-stopped:
				case <-time.After(5 * time.Second):
					t.Fatal("end recorder did not stop after cancellation")
				}
			}
			t.Cleanup(join)
			if !c.closed {
				select {
				case <-waiting.waiting:
				case <-time.After(5 * time.Second):
					t.Fatal("end recorder never reached its retry wait")
				}
			}
			wantPending := 1
			if c.name == "retry-interval" {
				now := time.Now().UTC()
				if err := store.Write(m.ID, "runtime.json", model.Runtime{LaunchID: m.LaunchID, Exited: &now, EndReason: model.EndHangup}); err != nil {
					t.Fatal(err)
				}
				if rt := waitEnd(t, r, m.ID); rt.EndReason != model.EndUserRestart {
					t.Fatalf("late runtime: %+v", rt)
				}
				wantPending = 0
			}
			join()
			r.mu.Lock()
			applying, pending := r.applying, len(r.pending)
			r.mu.Unlock()
			if applying || pending != wantPending {
				t.Fatalf("stopped recorder: applying=%v pending=%d, want %d", applying, pending, wantPending)
			}
		})
	}
}
