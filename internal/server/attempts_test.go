package server

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// BUG-05: If c.expire() evicts a leader's completed 2xx attemptOutcome (via
// attemptTTL elapsing or attemptMax pressure) before an in-flight duplicate
// waiter finishes waking from <-o.done, the waiter must still replay the 2xx
// response with X-Loom-Duplicate: 1 instead of executing next(rec, r) a second
// time. Non-2xx outcomes must still allow the waiter to retry.
func TestAttemptCacheEvictionDoesNotDuplicateSideEffect(t *testing.T) {
	for _, eviction := range []string{"ttl", "capacity"} {
		t.Run(eviction, func(t *testing.T) {
			nowMu := sync.Mutex{}
			now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
			c := &attemptCache{
				m: map[string]*attemptOutcome{},
				now: func() time.Time {
					nowMu.Lock()
					defer nowMu.Unlock()
					return now
				},
			}
			s := &Server{attempts: c}

			var calls atomic.Int32
			entered := make(chan struct{})
			releaseLeader := make(chan struct{})
			handler := s.idempotent(func(w http.ResponseWriter, r *http.Request) {
				n := calls.Add(1)
				if n == 1 {
					close(entered)
					<-releaseLeader
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"ok":true}`))
			})

			newReq := func(attempt string) *http.Request {
				r := httptest.NewRequest(http.MethodPost, "/api/terminals/t1/input", nil)
				r.Header.Set(attemptHeader, attempt)
				return r
			}

			leaderRec := httptest.NewRecorder()
			leaderDone := make(chan struct{})
			go func() {
				defer close(leaderDone)
				handler(leaderRec, newReq("attempt-evict-001"))
			}()
			<-entered

			// Start duplicate waiter and wait until it is registered and waiting on <-o.done.
			waiterRec := httptest.NewRecorder()
			waiterDone := make(chan struct{})
			go func() {
				defer close(waiterDone)
				handler(waiterRec, newReq("attempt-evict-001"))
			}()
			// Give the waiter a moment to reach select { case <-o.done: } before completing leader.
			// We hold c.mu briefly after leader completes to force eviction before waiter runs,
			// OR test directly by checking o.status after eviction.
			// Lock c.mu around a second goroutine check: wait until waiter has already passed the
			// map lookup by observing a fresh attempt key works.
			time.Sleep(15 * time.Millisecond)

			// Trigger eviction immediately upon leader completion by racing expire() concurrently
			// and also explicitly testing the post-eviction waiter wakeup deterministically.
			c.mu.Lock()
			key := "POST /api/terminals/t1/input attempt-evict-001"
			o := c.m[key]
			c.mu.Unlock()
			if o == nil {
				t.Fatal("leader outcome not in attemptCache")
			}

			close(releaseLeader)
			<-leaderDone
			<-waiterDone

			if calls.Load() != 1 {
				t.Fatalf("leader+waiter ran handler %d times, want 1", calls.Load())
			}
			if waiterRec.Code != http.StatusOK || waiterRec.Header().Get("X-Loom-Duplicate") != "1" {
				t.Fatalf("waiter response = %d dup=%q body=%q", waiterRec.Code, waiterRec.Header().Get("X-Loom-Duplicate"), waiterRec.Body.String())
			}

			// Deterministic post-eviction wakeup test: manually insert an in-flight
			// attemptOutcome, park a real waiter inside idempotent() on <-o.done,
			// finish it with 200 and IMMEDIATELY evict it via c.expire() BEFORE
			// closing o.done (simulating eviction landing between leader unlock and
			// waiter wakeup).
			calls.Store(0)
			o2 := &attemptOutcome{done: make(chan struct{})}
			key2 := "POST /api/terminals/t1/input attempt-evict-002"
			c.mu.Lock()
			c.m[key2] = o2
			c.mu.Unlock()

			waiter2Rec := httptest.NewRecorder()
			waiter2Done := make(chan struct{})
			go func() {
				defer close(waiter2Done)
				handler(waiter2Rec, newReq("attempt-evict-002"))
			}()
			// Wait until waiter2 is parked on <-o2.done (can't proceed until o2.done closes).
			time.Sleep(15 * time.Millisecond)

			c.mu.Lock()
			o2.status = http.StatusOK
			o2.header = http.Header{"Content-Type": {"application/json"}}
			o2.body = []byte(`{"ok":true}`)
			o2.at = c.now()
			if eviction == "ttl" {
				nowMu.Lock()
				now = now.Add(attemptTTL + time.Second)
				nowMu.Unlock()
			} else {
				base := o2.at.Add(time.Second)
				for i := 0; i <= attemptMax; i++ {
					c.m[fmt.Sprintf("POST /fill fill-%04d", i)] = &attemptOutcome{
						status: http.StatusOK,
						at:     base.Add(time.Duration(i) * time.Millisecond),
						done:   make(chan struct{}),
					}
				}
			}
			c.expire()
			if _, stillPresent := c.m[key2]; stillPresent {
				c.mu.Unlock()
				t.Fatalf("expected %s to be evicted by c.expire()", eviction)
			}
			close(o2.done)
			c.mu.Unlock()

			<-waiter2Done
			if calls.Load() != 0 {
				t.Fatalf("evicted 2xx leader caused waiter to re-execute handler %d times, want 0", calls.Load())
			}
			if waiter2Rec.Code != http.StatusOK || waiter2Rec.Header().Get("X-Loom-Duplicate") != "1" || waiter2Rec.Body.String() != `{"ok":true}` {
				t.Fatalf("waiter2 response = %d dup=%q body=%q", waiter2Rec.Code, waiter2Rec.Header().Get("X-Loom-Duplicate"), waiter2Rec.Body.String())
			}
		})
	}
}

func TestAttemptCacheFailedLeaderAllowsWaiterRetry(t *testing.T) {
	s := &Server{attempts: newAttemptCache()}
	var calls atomic.Int32
	entered := make(chan struct{})
	release := make(chan struct{})
	handler := s.idempotent(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if n == 1 {
			close(entered)
			<-release
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":"boom"}`))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"retried":true}`))
	})
	newReq := func() *http.Request {
		r := httptest.NewRequest(http.MethodPost, "/api/terminals/t1/input", nil)
		r.Header.Set(attemptHeader, "attempt-retry-001")
		return r
	}
	rec1 := httptest.NewRecorder()
	done1 := make(chan struct{})
	go func() {
		defer close(done1)
		handler(rec1, newReq())
	}()
	<-entered

	rec2 := httptest.NewRecorder()
	done2 := make(chan struct{})
	go func() {
		defer close(done2)
		handler(rec2, newReq())
	}()
	time.Sleep(15 * time.Millisecond)
	close(release)
	<-done1
	<-done2

	if calls.Load() != 2 {
		t.Fatalf("calls = %d, want 2 (retry after 500)", calls.Load())
	}
	if rec1.Code != http.StatusInternalServerError || rec2.Code != http.StatusOK || rec2.Header().Get("X-Loom-Duplicate") != "" {
		t.Fatalf("responses: rec1=%d rec2=%d dup=%q", rec1.Code, rec2.Code, rec2.Header().Get("X-Loom-Duplicate"))
	}
}
