package providers

import (
	"context"
	"sync"
	"testing"
	"time"
)

func TestRunStateLockSemaphore(t *testing.T) {
	var st runState

	// Already cancelled context fails immediately even when unlocked.
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if st.lock(cancelled) {
		st.Unlock()
		t.Fatal("lock acquired with already-cancelled context")
	}

	// Lock wakes immediately when unlocked (without 5ms ticker polling).
	st.Lock()
	acquired := make(chan struct{})
	go func() {
		if !st.lock(context.Background()) {
			t.Error("expected lock to succeed after Unlock")
			return
		}
		close(acquired)
		st.Unlock()
	}()
	time.Sleep(time.Millisecond)
	start := time.Now()
	st.Unlock()
	select {
	case <-acquired:
		if elapsed := time.Since(start); elapsed > 100*time.Millisecond {
			t.Fatalf("lock wake took too long: %v", elapsed)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for lock after Unlock")
	}

	// Mutual exclusion under concurrency.
	var wg sync.WaitGroup
	inCrit := 0
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				if !st.lock(context.Background()) {
					t.Error("lock failed")
					return
				}
				inCrit++
				if inCrit != 1 {
					t.Errorf("concurrent entry into critical section: %d", inCrit)
				}
				inCrit--
				st.Unlock()
			}
		}()
	}
	wg.Wait()

	// Unlocking an unlocked runState or double-unlocking must panic immediately
	// instead of blocking or corrupting mutual exclusion.
	assertUnlockPanics := func(label string, s *runState) {
		t.Helper()
		var got any
		func() {
			defer func() { got = recover() }()
			s.Unlock()
		}()
		if got != "providers: unlock of unlocked runState" {
			t.Fatalf("%s: panic = %v, want %q", label, got, "providers: unlock of unlocked runState")
		}
	}

	var fresh runState
	assertUnlockPanics("zero-value unlock", &fresh)

	fresh.Lock()
	fresh.Unlock()
	assertUnlockPanics("double unlock", &fresh)

	// Mutual exclusion remains intact after a recovered mismatched unlock.
	fresh.Lock()
	ctx, cancelLock := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancelLock()
	if fresh.lock(ctx) {
		fresh.Unlock()
		t.Fatal("lock succeeded while already held after recovered mismatched unlock")
	}
	fresh.Unlock()
}
