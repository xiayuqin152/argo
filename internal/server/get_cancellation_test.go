package server

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/events"
	"loom/internal/ptyd"
)

// The fixture's socket stays absent. Get must leave the daemon startup
// retry loop on cancellation without a listener or an actual daemon.
func stallGetStartup(s *Server) <-chan struct{} {
	started := make(chan struct{})
	s.PTY.Spawn = func() error {
		close(started)
		return nil
	}
	return started
}

func TestListAgentsCancelDuringList(t *testing.T) {
	s := agentEventStreamFixture(t)
	started := stallGetStartup(s)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/agents?members=summary", nil)
	w := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.listAgents(w, r)
	}()
	timed(t, "agent list startup", time.Second, func() { <-started })
	cancel()
	timed(t, "canceled agent list", time.Second, func() { <-done })
	if w.Body.Len() != 0 || w.Header().Get("ETag") != "" {
		t.Fatal("canceled list returned a representation")
	}
}

func TestAdoptCanceledDuringScreen(t *testing.T) {
	s := agentEventStreamFixture(t)
	s.submitLocks = map[string]*submitLock{"term": {}}
	started := stallGetStartup(s)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/terminals/term/adopt", nil)
	done := make(chan bool, 1)
	go func() {
		u := &terminalUnmanaged{Session: &unmanagedSession{Engine: "claude"}}
		// Complete the input hello so the absent daemon stalls the screen read.
		write := func(_ context.Context, _ string, _ []byte, check func() error) (bool, error) { return false, check() }
		ok := s.submitTakeover(httptest.NewRecorder(), r, ptyd.Info{ID: "term"}, takeoverForeground{agent: u}, "/exit", s.readTakeoverForeground, write)
		done <- ok
	}()
	timed(t, "takeover screen", time.Second, func() { <-started })
	cancel()
	timed(t, "canceled takeover", time.Second, func() {
		if <-done || s.isAdopting("term") || s.submitLocks["term"].waiters != 0 {
			t.Error("canceled takeover retained its claim or submit lock")
		}
	})
}

func TestSubmitCanceledBeforeInput(t *testing.T) {
	for _, stage := range []string{"cold", "queued"} {
		t.Run(stage, func(t *testing.T) {
			s := agentEventStreamFixture(t)
			var started <-chan struct{}
			if stage == "cold" {
				started = stallGetStartup(s)
			} else {
				s.submitLocks = map[string]*submitLock{"term": {}}
				defer s.lockSubmit("term")()
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- s.writeTerminalInputContext(ctx, "term", terminalInput{Submit: true}) }()
			if stage == "cold" {
				timed(t, "first get", time.Second, func() { <-started })
			} else {
				eventually(t, "second submit queued", func() bool {
					s.submitMu.Lock()
					defer s.submitMu.Unlock()
					return s.submitLocks["term"].waiters == 2
				})
				s.dropSubmitLock("term")
			}
			cancel()
			select {
			case err := <-done:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("submit returned %v", err)
				}
			case <-time.After(time.Second):
				t.Fatal("canceled submit still waiting")
			}
			l := s.submitLocks["term"]
			if stage == "cold" && l != nil {
				t.Fatal("canceled lookup registered a lock")
			}
			if stage == "queued" && (l == nil || l.waiters != 1) {
				t.Fatal("expected only the original holder on the closing terminal")
			}
		})
	}
}

func stubModelCachePrompt(t *testing.T) {
	t.Helper()
	old := modelSwitchScreen
	t.Cleanup(func() { modelSwitchScreen = old })
	modelSwitchScreen = func(*ptyd.Client, context.Context, string) (ptyd.Screen, error) {
		return ptyd.Screen{Lines: []string{
			"Switch model?",
			"This conversation is cached for the current model. Switching to claude-sonnet-4-6 means the full history gets re-read.",
			"❯ 1. Yes, switch to claude-sonnet-4-6",
			"  2. No, go back",
		}}, nil
	}
}

func TestManagedModelCanceledWaitingForSubmit(t *testing.T) {
	stubModelCachePrompt(t)
	for _, phase := range []string{"write", "confirm"} {
		t.Run(phase, func(t *testing.T) {
			s := agentEventStreamFixture(t)
			s.submitLocks = map[string]*submitLock{"term": {}}
			defer s.lockSubmit("term")()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				if phase == "confirm" {
					if msg, confirmed := s.confirmClaudeModelSwitch(ctx, "term", modelSwitchTarget{}, true); msg != "" || confirmed {
						done <- errors.New("canceled confirmation acted on the dialog")
					} else {
						done <- ctx.Err()
					}
					return
				}
				h := &queueHub{s: s}
				done <- h.writePTYWith(ctx, &runQueue{}, target{info: ptyd.Info{ID: "term"}}, queueItem{Submit: true}, true, true, DeliverOptions{RefuseWorking: true})
			}()
			eventually(t, "model switch queued", func() bool {
				s.submitMu.Lock()
				defer s.submitMu.Unlock()
				return s.submitLocks["term"].waiters == 2
			})
			cancel()
			select {
			case err := <-done:
				if !errors.Is(err, context.Canceled) || s.submitLocks["term"].waiters != 1 {
					t.Fatalf("canceled waiter: %v, lock=%+v", err, s.submitLocks["term"])
				}
			case <-time.After(time.Second):
				t.Fatal("model switch still waiting for the active writer")
			}
		})
	}
}

func TestQueueCanceledWaitingForWriter(t *testing.T) {
	for _, tc := range []struct{ method, suffix, attempt string }{
		{"interrupt", "", ""},
		{"model", "", ""},
		{"summary", "", ""},
		{"GET", "?bounded=1", ""},
		{"GET", "/item", ""},
		{"POST", "", ""},
		{"POST", "", "same-attempt"},
		{"POST", "/item/send", ""},
		{"POST", "/flush", ""},
		{"DELETE", "/item", ""},
	} {
		t.Run(tc.method+tc.suffix+tc.attempt, func(t *testing.T) {
			s := newContinueServer(t)
			s.attempts = newAttemptCache()
			const run = "locked-run"
			testRun(t, run)
			mux := http.NewServeMux()
			s.registerQueue(mux)
			h := s.queue
			q, err := h.get(run)
			if err != nil {
				t.Fatal(err)
			}
			q.mu.Lock()
			q.loaded = false
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan struct{})
			var response *httptest.ResponseRecorder
			go func() {
				defer close(done)
				switch tc.method {
				case "interrupt":
					_, err = s.interruptAgent(ctx, run)
				case "model":
					_, err = s.deliverContext(ctx, run, "/model test", DeliverOptions{When: "now", Source: "model", Submit: true, RefuseWorking: true})
				case "summary":
					_, _, err = h.countsContext(ctx, run)
				default:
					response = boundaryRequest(mux, tc.method, "/api/agents/"+run+"/queue"+tc.suffix,
						map[string]string{"text": "fixture"}, tc.attempt, withSourceContext(ctx))
				}
			}()
			defer func() {
				q.mu.Unlock()
				<-done
				h.release(run, q)
				h.mu.Lock()
				defer h.mu.Unlock()
				if h.runs[run] != nil {
					t.Error("empty queue remained after the last writer released it")
				}
			}()
			users := func() int {
				h.mu.Lock()
				defer h.mu.Unlock()
				return q.users
			}
			eventually(t, "request waiting for queue", func() bool { return users() == 2 })
			cancel()
			select {
			case <-done:
			case <-time.After(time.Second):
				t.Fatal("canceled queue request is still waiting for the writer")
			}
			if q.loaded || users() != 1 || len(s.attempts.m) != 0 {
				t.Fatalf("loaded=%v users=%d cached=%d", q.loaded, users(), len(s.attempts.m))
			}
			if response != nil {
				if response.Body.Len() != 0 {
					t.Errorf("unexpected response: %s", response.Body)
				}
			} else if !errors.Is(err, context.Canceled) || tc.method == "model" && !isNotSent(err) {
				t.Errorf("unexpected cancellation: %v", err)
			}
		})
	}
}

func TestAgentsFeedCloseDuringGet(t *testing.T) {
	s := agentEventStreamFixture(t)
	s.continues, s.trust = newContinueEngine(s), newTrustNotices()
	s.loadEvery.Store(int64(time.Hour))
	e := &agentRun{
		manifest:  model.Manifest{ID: "run", WorkspaceID: "ws", CWD: t.TempDir(), Profile: model.Profile{Engine: "claude"}},
		ready:     make(chan struct{}),
		loadedAt:  time.Now(),
		snap:      model.Snapshot{Agents: []model.Agent{{ID: "lead", Status: model.Done, StatusAt: time.Now()}}},
		workingAt: map[int]bool{101: true},
	}
	close(e.ready)
	s.agents.runs["run"] = e
	s.agents.list = func(context.Context) ([]ptyd.Info, int, error) {
		return []ptyd.Info{{ID: "term", WS: "ws", Alive: true, Agent: []byte(`{"run":"run","engine":"claude"}`)}}, 101, nil
	}
	started := stallGetStartup(s)
	sink := make(terminalEventSink, 1)
	sub, err := (agentsFeed{s}).Open(events.Request{}, sink)
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	timed(t, "working to done confirmation", time.Second, func() { <-started })
	sub.Close()
	timed(t, "feed close during get", time.Second, s.bg.Wait)
	if len(sink) != 0 || !e.workingAt[101] || len(s.agents.subs) != 0 {
		t.Fatalf("sends=%d working=%v subscriptions=%d", len(sink), e.workingAt, len(s.agents.subs))
	}
}

func TestAgentsFeedCloseDuringScreen(t *testing.T) {
	s, term, _ := orderedCardFixture(t)
	e := s.agents.runs["r"]
	e.manifest.Profile.Engine = "claude"
	e.snap.Agents[0].Ask = &model.Ask{Kind: "question", ID: "ask", At: time.Now().Add(-time.Second)}
	e.snap.IdlePromptAt = time.Now()
	s.agents.list = func(context.Context) ([]ptyd.Info, int, error) {
		return []ptyd.Info{term}, 101, nil
	}
	started := stallGetStartup(s)
	sink := make(terminalEventSink, 1)
	sub, err := (agentsFeed{s}).Open(events.Request{}, sink)
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	timed(t, "idle prompt screen", time.Second, func() { <-started })
	sub.Close()
	timed(t, "feed close during screen", time.Second, s.bg.Wait)
	if len(sink) != 0 || !e.idlePrompt.at.IsZero() || len(s.agents.subs) != 0 {
		t.Fatalf("sends=%d cached=%v subscriptions=%d", len(sink), e.idlePrompt.at, len(s.agents.subs))
	}
}
