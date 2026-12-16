package server

import (
	"bufio"
	"context"
	"net"
	"net/http/httptest"
	"testing"
	"time"

	"loom/internal/events"
	"loom/internal/ptyd"
)

type agentSocketWriter struct {
	*httptest.ResponseRecorder
	conn net.Conn
}

func (w agentSocketWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return w.conn, bufio.NewReadWriter(bufio.NewReader(w.conn), bufio.NewWriter(w.conn)), nil
}

func TestAgentEventSocketClosesDuringList(t *testing.T) {
	for _, reason := range []string{"shutdown", "disconnect"} {
		t.Run(reason, func(t *testing.T) {
			s := agentEventStreamFixture(t)
			ctx, shutdown := context.WithCancel(t.Context())
			defer shutdown()
			s.ctx = ctx
			listing := make(chan struct{})
			s.agents.list = func(ctx context.Context) ([]ptyd.Info, int, error) {
				close(listing)
				<-ctx.Done()
				return nil, 0, ctx.Err()
			}
			server, peer := net.Pipe()
			defer peer.Close()
			defer server.Close()
			w := agentSocketWriter{httptest.NewRecorder(), server}
			req := httptest.NewRequest("GET", "/api/agents/events?ws=ws", nil)
			req.Header.Set("Connection", "Upgrade")
			req.Header.Set("Upgrade", "websocket")
			req.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
			req.Header.Set("Sec-WebSocket-Version", "13")
			done := make(chan struct{})
			go func() {
				defer close(done)
				s.agentEvents(w, req)
			}()
			timed(t, "agent event socket listing", time.Second, func() { <-listing })
			if reason == "shutdown" {
				shutdown()
			} else {
				peer.Close()
			}
			timed(t, "agent event socket shutdown", time.Second, func() { <-done })
			if w.Code != 101 || len(s.agents.subs) != 0 {
				t.Fatalf("upgrade=%d subscriptions=%d", w.Code, len(s.agents.subs))
			}
		})
	}
}

func TestAgentWatcherCancelsListing(t *testing.T) {
	for _, name := range []string{"unsubscribe", "shutdown", "feed-close", "last-subscriber"} {
		t.Run(name, func(t *testing.T) {
			s := agentEventStreamFixture(t)
			ctx, shutdown := context.WithCancel(t.Context())
			defer shutdown()
			s.ctx = ctx
			started := make(chan struct{})
			s.agents.list = func(ctx context.Context) ([]ptyd.Info, int, error) {
				close(started)
				<-ctx.Done()
				return nil, 0, ctx.Err()
			}
			var stop func()
			switch name {
			case "last-subscriber":
				s.timing = DefaultTiming()
				s.agents.closed = false
				_, stop = s.agents.subscribe()
			case "feed-close":
				sub, err := (agentsFeed{s}).Open(events.Request{}, nil)
				if err != nil {
					t.Fatal(err)
				}
				stop = sub.Close
			default:
				stop = s.OnAgentStuck(nil)
			}
			defer stop()
			select {
			case <-started:
			case <-time.After(time.Second):
				t.Fatal("no initial listing")
			}
			if name == "shutdown" {
				shutdown()
			} else {
				stop()
			}
			timed(t, "watcher blocked listing", time.Second, s.bg.Wait)
			if len(s.agents.subs) != 0 {
				t.Fatal("watcher exited without unsubscribing")
			}
		})
	}
}

func TestAgentWatcherCanceledPollKeepsLastLiveObservation(t *testing.T) {
	s := agentEventStreamFixture(t)
	s.timing = DefaultTiming()
	s.ends = newEndRecorder(s)
	s.ends.ptydPID, s.ends.scannedAt = 1, 1
	s.ends.alive = map[string]string{"live": "launch"}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s.agents.list = func(context.Context) ([]ptyd.Info, int, error) {
		// The last subscriber leaves after List, before the first read.
		cancel()
		return []ptyd.Info{{ID: "term", Alive: true, Agent: []byte(`{"run":"live","launch":"launch"}`)}}, 1, nil
	}
	s.agents.poll(ctx)
	if s.ends.alive["live"] != "launch" {
		t.Fatal("cancelled poll replaced the last complete list of live launches")
	}
}

func TestAgentEventStreamResyncRetriesFailedList(t *testing.T) {
	s := agentEventStreamFixture(t)
	// Let the real poll clock drive retries. Its listing always fails, so
	// no poll event or other publisher can rescue the dropped removal.
	s.timing.PollEvery = 25 * time.Millisecond
	s.agents.closed = false
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	lists := 0
	s.agents.list = func(c context.Context) ([]ptyd.Info, int, error) {
		if c != ctx {
			return nil, 0, ptyd.ErrNoAnswer // poll
		}
		lists++
		// The initial snapshot succeeds, the next two attempts fail.
		if lists == 2 || lists == 3 {
			return nil, 0, ptyd.ErrNoAnswer
		}
		return nil, 1, nil
	}
	sub, stop := s.agents.subscribe()
	defer func() { stop(); s.bg.Wait() }()
	live := agentEvent{Run: "live-run", WS: "w1", Revision: "v1"}
	removed := agentEvent{Run: live.Run, WS: live.WS, Removed: true}
	launch := agentEvent{WS: live.WS, Launch: true}
	s.agents.publish(live)
	launches := 0
	ended := s.streamAgentEvents(ctx, sub, live.WS, func(ev agentEvent) bool {
		switch ev {
		case live:
			for range cap(sub.C) {
				s.agents.publish(agentEvent{WS: "other", Launch: true})
			}
			s.agents.publish(removed)
			s.agents.publish(launch)
			if len(sub.Resync) != 1 {
				t.Fatal("removal did not overflow the queue")
			}
			return true // no more events
		case launch:
			launches++
			if lists != 2 {
				t.Fatalf("launch was held back by a failed List or replayed (lists=%d)", lists)
			}
			return true
		case removed:
			if lists != 4 || launches != 1 {
				t.Fatalf("removal after %d lists and %d launches, want 4 and 1", lists, launches)
			}
			return false
		default:
			t.Fatalf("unexpected event: %+v", ev)
			return false
		}
	}, nil)
	if ended {
		t.Fatalf("dropped removal was not recovered without new events (lists=%d)", lists)
	}
}

func TestAgentResyncCoalescesOverflowDuringFailedList(t *testing.T) {
	s := agentEventStreamFixture(t)
	sub, stop := s.agents.subscribe()
	defer stop()
	noise := agentEvent{WS: "w1", Launch: true}
	s.agents.list = func(context.Context) ([]ptyd.Info, int, error) {
		for range cap(sub.C) + 1 {
			s.agents.publish(noise)
		}
		return nil, 0, ptyd.ErrNoAnswer
	}
	known := map[string]string{"still-here": "w1"}
	s.agents.resync(t.Context(), sub, "", known)
	s.agents.publish(noise) // still full while the retry is pending
	if len(sub.Resync) != 0 || known["still-here"] != "w1" {
		t.Fatalf("overflow bypassed retry delay or erased a known run: %d %+v", len(sub.Resync), known)
	}
	s.agents.retryResyncs()
	select {
	case <-sub.Resync:
	default:
		t.Fatal("poll tick lost the retry")
	}
	s.agents.retryResyncs()
	if len(sub.Resync) != 0 {
		t.Fatal("repeated overflow scheduled multiple retries")
	}
}

func TestAgentEventStreamCancelDuringResyncRetry(t *testing.T) {
	s := agentEventStreamFixture(t)
	sub, stop := s.agents.subscribe()
	defer stop()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	lists := 0
	s.agents.list = func(context.Context) ([]ptyd.Info, int, error) {
		lists++
		if lists == 1 {
			return nil, 1, nil
		}
		// A live event arriving during the failed read must still reach
		// the subscriber while the retry is pending.
		s.agents.publish(agentEvent{WS: "w1", Launch: true})
		return nil, 0, ptyd.ErrNoAnswer
	}
	sub.Resync <- struct{}{}
	s.streamAgentEvents(ctx, sub, "w1", func(ev agentEvent) bool {
		if !ev.Launch {
			t.Fatalf("unexpected event: %+v", ev)
		}
		cancel()
		return true
	}, nil)
	stop()
	if ctx.Err() != context.Canceled || lists != 2 {
		t.Fatalf("stream ended with %v after %d lists", ctx.Err(), lists)
	}
	s.agents.retryResyncs()
	if len(sub.Resync) != 0 {
		t.Fatal("retry signalled after unsubscribe")
	}
}
