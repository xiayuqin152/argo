package automation

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestFailureObservationErrorsNotifyOnceWithoutQueueOrBudget(t *testing.T) {
	f := newFixture(t)
	f.enable(false, true)
	ch := make(chan Notice, 4)
	f.s.mu.Lock()
	f.s.subs[ch] = struct{}{}
	f.s.mu.Unlock()
	for _, msg := range []string{"AUTH_REQUIRED: check log", "AUTH_REQUIRED: check log", "SCM query timeout"} {
		f.failures[0].ch <- Failure{Kind: f.failures[0].kind, Error: errors.New(msg)}
	}
	for range 2 {
		select {
		case <-ch:
		case <-time.After(time.Second):
			t.Fatal("missing raw observation error")
		}
	}
	if len(f.s.Status().Notices) != 2 {
		t.Fatal("duplicate notice")
	}
	ev := failureEvent(SCM, "with-error") // a command's own error is quiet (D80, handoff_test.go)
	ev.Error = errors.New("original error")
	if err := f.s.HandleFailure(context.Background(), ev); !errors.Is(err, ev.Error) {
		t.Fatal(err)
	}
	f.s.mu.Lock()
	n := len(f.s.doc.Failures)
	f.s.mu.Unlock()
	if len(f.texts) != 0 || n != 0 {
		t.Fatal("observation error spent feedback budget")
	}
}
