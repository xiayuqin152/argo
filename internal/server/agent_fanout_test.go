package server

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/state"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
)

// Drive the subscriptions directly, with an empty terminal listing and no
// running PTY, CLI, HTTP server or poller.
func agentEventStreamFixture(t *testing.T) *Server {
	t.Helper()
	s := &Server{ctx: t.Context(), PTY: &ptyd.Client{Socket: filepath.Join(t.TempDir(), "missing.sock")}}
	s.agents = newAgentHub(s)
	s.agents.closed = true
	s.agents.list = func(context.Context) ([]ptyd.Info, int, error) { return nil, 1, nil }
	return s
}

// Drive one resync or poll tick synchronously in tests.
func (h *agentHub) resync(ctx context.Context, sub *agentSub, ws string, known map[string]string) []agentEvent {
	var out []agentEvent
	h.sendCards(ctx, sub, ws, maps.Clone(known), h.takeSignals(sub, ws, true), false, func(ev agentEvent) bool {
		if ev.Removed {
			delete(known, ev.Run)
		} else if ev.card() {
			known[ev.Run] = ev.WS
		}
		out = append(out, ev)
		return true
	})
	return out
}

func (h *agentHub) retryResyncs() {
	h.retryResyncsFrom(nil)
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
	s.agents.list = func(context.Context) ([]ptyd.Info, int, error) {
		if removed > 0 {
			// The marker is queued after the drain, so every resync event
			// will have been sent by the time we see it.
			sub.C <- agentEvent{WS: "w1", Launch: true}
		}
		return nil, 1, nil
	}
	s.streamAgentEvents(ctx, sub, "w1", func(ev agentEvent) bool {
		if ev.Removed {
			removed++
			if removed == 1 {
				sub.Resync <- struct{}{}
			}
		}
		return !ev.Launch
	}, nil)
	if removed != 1 || ctx.Err() != nil {
		t.Fatalf("removals through resync = %d, context error = %v", removed, ctx.Err())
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

func TestAgentEventStreamRefreshesAfterPartialWaitingAcknowledgement(t *testing.T) {
	s := agentEventStreamFixture(t)
	first, closeFirst := s.agents.subscribe()
	defer closeFirst()
	second, closeSecond := s.agents.subscribe()
	defer closeSecond()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	m := model.Manifest{ID: store.NewID()}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	run := agentRun{manifest: m}
	v := teamView{Run: m.ID, Revision: "fixed", View: state.View{State: state.Waiting},
		Asks: []askView{{QuestionID: "q1", Kind: "permission"}, {QuestionID: "q2", Kind: "permission"}}}
	before := run.waitingView(v)
	if !slices.Equal(before.WaitingIDs, []string{"q1", "q2"}) {
		t.Fatalf("initial reminders: %v", before.WaitingIDs)
	}
	s.agents.publish(newAgentEvent(m.ID, "ws", before))

	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	for _, sub := range []*agentSub{first, second} {
		refreshes := 0
		ended := s.streamAgentEvents(ctx, sub, "ws", func(ev agentEvent) bool {
			if ev.Removed {
				return false
			}
			if ev.Revision != "fixed" || ev.State != string(state.Waiting) || !ev.Unread || ev.Attention != before.Attention {
				t.Fatalf("waiting event changed revision, state, unread or attention: %+v", ev)
			}
			refreshes++
			if sub == first && refreshes == 1 {
				if err := run.acknowledgeWaiting([]string{"q1"}); err != nil {
					t.Fatal(err)
				}
				after := newAgentEvent(m.ID, "ws", run.waitingView(v))
				s.agents.publish(after)
				s.agents.publish(after) // an identical poll remains a duplicate
				s.agents.publish(agentEvent{Run: m.ID, WS: "ws", Removed: true})
			} else if refreshes == 2 {
				if current := run.waitingView(v); !slices.Equal(current.WaitingIDs, []string{"q2"}) {
					t.Fatalf("remaining reminders: %v", current.WaitingIDs)
				}
			}
			return true
		}, nil)
		if ended || refreshes != 2 {
			t.Fatalf("window got %d refreshes, want initial and partial acknowledgement", refreshes)
		}
	}
}

func TestAgentEventResyncRecoversLaunchChanges(t *testing.T) {
	for _, tc := range []struct {
		name string
		ws   string
		want []string
	}{
		{name: "all", want: []string{"dropped", "queued"}},
		{name: "scoped", ws: "dropped", want: []string{"dropped"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := agentEventStreamFixture(t)
			sub, stop := s.agents.subscribe()
			defer stop()
			launches := newLaunchHub(s)
			launches.changed("queued")
			for range cap(sub.C) - 1 {
				s.agents.publish(agentEvent{Run: "worker", WS: "queued", Revision: "progress"})
			}
			launches.changed("dropped")
			launches.changed("dropped")
			select {
			case <-sub.Resync:
			default:
				t.Fatal("launch invalidation did not overflow the subscriber queue")
			}
			known := map[string]string{}
			var got []string
			for _, ev := range s.agents.resync(t.Context(), sub, tc.ws, known) {
				if !ev.Launch || ev.Run != "" {
					t.Fatalf("unexpected event after launch resync: %+v", ev)
				}
				got = append(got, ev.WS)
			}
			slices.Sort(got)
			if !slices.Equal(got, tc.want) {
				t.Fatalf("resync lost pending launch invalidations: got %v, want %v", got, tc.want)
			}
			if again := s.agents.resync(t.Context(), sub, tc.ws, known); len(again) != 0 {
				t.Fatalf("resync replayed delivered launch invalidations: %+v", again)
			}
		})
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
