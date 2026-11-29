package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"loom/internal/ptyd/ptydtest"
)

// Only the empty, in-process terminal directory is used. No terminal, CLI,
// poller, HTTP server or browser is started by this fixture.
func agentEventStreamFixture(t *testing.T) *Server {
	t.Helper()
	s := &Server{PTY: ptydtest.Start(t, filepath.Join(t.TempDir(), "events.sock"))}
	s.agents = newAgentHub(s)
	s.agents.closed = true // subscriptions are driven by the fixture, not a poll
	return s
}

func TestAgentEventStreamResyncRemovesLiveRuns(t *testing.T) {
	s := agentEventStreamFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	const subscribers = 20
	ready := make(chan struct{}, subscribers)
	release := make(chan struct{})
	done := make(chan bool, subscribers)
	var wg sync.WaitGroup
	defer func() { cancel(); wg.Wait() }()
	for range subscribers {
		sub, stop := s.agents.subscribe()
		t.Cleanup(stop)
		wg.Add(1)
		go func() {
			defer wg.Done()
			removed := false
			s.streamAgentEvents(ctx, sub, "", func(ev agentEvent) bool {
				if ev.Run != "live-run" {
					return true
				}
				if ev.Removed {
					removed = true
					return false
				}
				ready <- struct{}{}
				select {
				case <-release:
				case <-ctx.Done():
				}
				return true
			}, nil)
			done <- removed
		}()
	}
	s.agents.publish(agentEvent{Run: "live-run", WS: "w1", Revision: "v1", State: "working"})
	for range subscribers {
		select {
		case <-ready:
		case <-ctx.Done():
			t.Fatal("subscribers did not receive the live run")
		}
	}
	// All consumers are paused in send. Small, ordinary progress events fill
	// their 64-entry queues; the removal is dropped and requests a resync.
	for i := range 64 {
		s.agents.publish(agentEvent{Run: fmt.Sprintf("worker-%d", i%20), WS: "w1", Revision: fmt.Sprint(i), State: "working"})
	}
	s.agents.publish(agentEvent{Run: "live-run", WS: "w1", Removed: true})
	close(release)
	removed := 0
	for range subscribers {
		if <-done {
			removed++
		}
	}
	if removed != subscribers {
		t.Fatalf("resync recovered the dropped live-run removal for %d/%d subscribers", removed, subscribers)
	}
}

func TestAgentEventStreamResyncDoesNotRepeatDeliveredRemoval(t *testing.T) {
	s := agentEventStreamFixture(t)
	sub, stop := s.agents.subscribe()
	defer stop()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	sub.C <- agentEvent{Run: "live-run", WS: "w1", Revision: "v1"}
	sub.C <- agentEvent{Run: "live-run", WS: "w1", Removed: true}
	removed := 0
	s.streamAgentEvents(ctx, sub, "w1", func(ev agentEvent) bool {
		if ev.Removed {
			removed++
			sub.Resync <- struct{}{}
		}
		return true
	}, nil)
	if removed != 1 {
		t.Fatalf("delivered removal repeated by resync: %d", removed)
	}
}

func TestAgentEventStreamPreservesOrderFilterAndDeduplication(t *testing.T) {
	s := agentEventStreamFixture(t)
	sub, stop := s.agents.subscribe()
	defer stop()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	input := []agentEvent{
		{Run: "other-run", WS: "w2", Revision: "other"},
		{Run: "live-run", WS: "w1", Revision: "v1"},
		{Run: "live-run", WS: "w1", Revision: "v1"},
		{Run: "live-run", WS: "w1", Revision: "v2"},
		{Run: "live-run", WS: "w1", Removed: true},
		{WS: "w1", Launch: true},
	}
	for _, ev := range input {
		sub.C <- ev
	}
	var got []agentEvent
	s.streamAgentEvents(ctx, sub, "w1", func(ev agentEvent) bool {
		got = append(got, ev)
		return !ev.Launch
	}, nil)
	want := []agentEvent{input[1], input[3], input[4], input[5]}
	if len(got) != len(want) {
		t.Fatalf("events = %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("event %d = %+v, want %+v", i, got[i], want[i])
		}
	}
}

func BenchmarkAgentEventFanout20(b *testing.B) {
	for _, encode := range []bool{false, true} {
		name := "hub"
		if encode {
			name = "hub-and-json"
		}
		b.Run(name, func(b *testing.B) {
			h := &agentHub{subs: map[*agentSub]struct{}{}, closed: true}
			subs := make([]*agentSub, 20)
			for i := range subs {
				var stop func()
				subs[i], stop = h.subscribe()
				b.Cleanup(stop)
			}
			ev := agentEvent{Run: "worker-01", WS: "workspace", Revision: "normal-progress-v2", State: "working", Title: "Implement ordinary progress", PlanDone: 1, PlanTotal: 3}
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				h.publish(ev)
				for _, sub := range subs {
					got := <-sub.C
					if encode {
						if _, err := json.Marshal(got); err != nil {
							b.Fatal(err)
						}
					}
				}
			}
			b.ReportMetric(20, "subscribers")
			if encode {
				b.ReportMetric(20, "json/op")
			}
		})
	}
}

// Exercise the existing notice producer with a vanished terminal, then lose
// the correctly scoped removal through the real hub's bounded queue. No PTY
// process, TCP listener, browser, or external service is created.
func TestReviewResyncRetainsWorkspaceAfterUnscopedNotice(t *testing.T) {
	s := agentEventStreamFixture(t)
	s.trust = newTrustNotices()
	s.trust.runs["live-run"] = &trustNotice{Seen: true}
	s.trust.read["live-run"] = true
	sub, stop := s.agents.subscribe()
	defer stop()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	sub.C <- agentEvent{Run: "live-run", WS: "w1", Revision: "v1"}
	var tombstone *agentEvent
	sawNotice := false
	s.streamAgentEvents(ctx, sub, "", func(ev agentEvent) bool {
		if ev.Run != "live-run" {
			return true
		}
		if ev.Removed {
			tombstone = &ev
			return false
		}
		if ev.Revision != "" {
			r := httptest.NewRequest(http.MethodPost, "/api/agents/live-run/trust-notice/seen", nil)
			r.SetPathValue("run", "live-run")
			w := httptest.NewRecorder()
			s.trustNoticeSeen(w, r)
			if w.Code != http.StatusOK {
				t.Fatalf("notice handler status=%d body=%s", w.Code, w.Body.String())
			}
			return true
		}
		if ev.WS != "" {
			t.Fatalf("vanished-terminal notice has unexpected workspace: %+v", ev)
		}
		sawNotice = true
		for range cap(sub.C) {
			s.agents.publish(agentEvent{WS: "other-workspace", Launch: true})
		}
		s.agents.publish(agentEvent{Run: "live-run", WS: "w1", Removed: true})
		if len(sub.Resync) != 1 {
			t.Fatal("removal did not overflow the bounded queue")
		}
		return true
	}, nil)
	if !sawNotice || tombstone == nil {
		t.Fatalf("missing notice/removal: sawNotice=%v tombstone=%+v", sawNotice, tombstone)
	}
	if tombstone.WS != "w1" {
		t.Fatalf("resync removal lost workspace after actual notice: got %q, want %q", tombstone.WS, "w1")
	}
}
