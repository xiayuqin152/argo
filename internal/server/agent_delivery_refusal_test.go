package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
)

func TestOriginInputResultClassification(t *testing.T) {
	if got := originInputResult([]byte("x"), true, nil); got != nil {
		t.Fatalf("nil error = %v, want nil", got)
	}
	for _, tc := range []struct {
		name      string
		data      []byte
		started   bool
		err       error
		wantNot   bool
		wantUncer bool
	}{
		{name: "not-started-no-answer", data: []byte("x"), started: false, err: ptyd.ErrNoAnswer, wantNot: true},
		{name: "empty-data-no-answer", data: nil, started: true, err: ptyd.ErrNoAnswer, wantNot: true},
		{name: "keyboard-changed", data: []byte("x"), started: true, err: ptyd.ErrKeyboardChanged, wantNot: true},
		{name: "terminal-not-found", data: []byte("x"), started: true, err: &ptyd.RemoteError{Msg: "terminal not found"}, wantNot: true},
		{name: "terminal-exited", data: []byte("x"), started: true, err: &ptyd.RemoteError{Msg: "terminal has exited"}, wantNot: true},
		{name: "agent-input-unsupported", data: []byte("x"), started: true, err: ptyd.ErrAgentInputUnsupported, wantNot: true},
		{name: "ptyd-unavailable", data: []byte("x"), started: true, err: ptyd.ErrUnavailable, wantNot: true},
		{name: "started-no-answer", data: []byte("x"), started: true, err: ptyd.ErrNoAnswer, wantUncer: true},
		{name: "started-generic-remote", data: []byte("x"), started: true, err: &ptyd.RemoteError{Msg: "write failed"}, wantUncer: true},
		{name: "started-unexpected-fail-closed", data: []byte("x"), started: true, err: errors.New("unexpected io error"), wantUncer: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := originInputResult(tc.data, tc.started, tc.err)
			if isNotSent(got) != tc.wantNot {
				t.Fatalf("isNotSent(%v) = %v, want %v", got, isNotSent(got), tc.wantNot)
			}
			if uncertainInput(got) != tc.wantUncer {
				t.Fatalf("uncertainInput(%v) = %v, want %v", got, uncertainInput(got), tc.wantUncer)
			}
		})
	}
}

func TestAgentReplyDefiniteRefusalsRollBackClaimAndEmitNotSent(t *testing.T) {
	cases := []struct {
		name       string
		ptyErr     string
		wantStatus int
		wantCode   string
	}{
		{name: "unsupported-op", ptyErr: `unknown op "input-agent"`, wantStatus: http.StatusInternalServerError},
		{name: "identity-changed", ptyErr: "terminal identity changed", wantStatus: http.StatusConflict},
		{name: "terminal-exited", ptyErr: "terminal has exited", wantStatus: http.StatusConflict, wantCode: "terminal_exited"},
		{name: "terminal-not-found", ptyErr: "terminal not found", wantStatus: http.StatusNotFound, wantCode: "terminal_not_found"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, m, term := managedInputFixture(t)
			s.attempts = newAttemptCache()
			markSignalsReady(s, term.ID)
			askQuestion(t, m, "q1")
			e, err := s.agents.load(m.ID)
			if err != nil {
				t.Fatal(err)
			}
			qid := questionIdentity(m, e.snap.Agents[0])
			e.mu.Unlock()

			var failNext atomic.Bool
			failNext.Store(true)
			var writes atomic.Int32
			s.PTY = fakePTYWithHello(t, func() *ptyd.Response {
				return &ptyd.Response{OK: true, Version: ptyd.Version}
			}, func(req ptyd.Request) ptyd.Response {
				switch req.Op {
				case "list":
					return ptyd.Response{OK: true, Terminals: []ptyd.Info{term}}
				case "get":
					return ptyd.Response{OK: true, Terminal: &term}
				case "screen":
					return ptyd.Response{OK: true, Screen: &idleScreen}
				case "input-agent":
					writes.Add(1)
					if failNext.Swap(false) {
						return ptyd.Response{OK: false, Error: tc.ptyErr}
					}
					return ptyd.Response{OK: true}
				default:
					return ptyd.Response{OK: true}
				}
			})

			mux := http.NewServeMux()
			mux.HandleFunc("POST /api/agents/{run}/reply", s.idempotent(s.replyToQuestion))
			body := map[string]any{"terminal": term.ID, "questionID": qid, "text": "同意"}

			first := boundaryRequest(mux, http.MethodPost, "/api/agents/"+m.ID+"/reply", body, "reply-refusal-1")
			if first.Code != tc.wantStatus {
				t.Fatalf("first status = %d %s, want %d", first.Code, first.Body, tc.wantStatus)
			}
			assertNotSent(t, first, true)
			if tc.wantCode != "" {
				var resp map[string]any
				if err := json.Unmarshal(first.Body.Bytes(), &resp); err != nil {
					t.Fatalf("unmarshal: %v", err)
				}
				if resp["code"] != tc.wantCode {
					t.Fatalf("code = %v, want %q (%s)", resp["code"], tc.wantCode, first.Body)
				}
			}

			// Verify question-replies.json claim was rolled back so a fresh attempt works.
			var claims map[string]string
			if err := store.Read(m.ID, "question-replies.json", &claims); err != nil && !os.IsNotExist(err) {
				t.Fatalf("read claims: %v", err)
			}
			if claims[""] != "" {
				t.Fatalf("claim was not rolled back: %+v", claims)
			}

			// Retry with a fresh attempt after ptyd recovery succeeds (not burned with 409 stale).
			retry := boundaryRequest(mux, http.MethodPost, "/api/agents/"+m.ID+"/reply", body, "reply-refusal-2")
			if retry.Code != http.StatusOK || retry.Header().Get("X-Loom-Duplicate") != "" || writes.Load() != 2 {
				t.Fatalf("retry = %d %s dup=%q writes=%d", retry.Code, retry.Body, retry.Header().Get("X-Loom-Duplicate"), writes.Load())
			}
		})
	}
}

func TestAgentReplySecondStepRefusalOmitsNotSentAndRetainsAttempt(t *testing.T) {
	s, m, term := managedInputFixture(t)
	s.attempts = newAttemptCache()
	markSignalsReady(s, term.ID)
	// Custom free-text reply for a question with options uses multi-step key
	// writes (option selection -> paste -> Enter), so step 0 succeeds and step 1
	// hits terminal_exited.
	askQuestion(t, m, "q-multi")
	e, err := s.agents.load(m.ID)
	if err != nil {
		t.Fatal(err)
	}
	qid := questionIdentity(m, e.snap.Agents[0])
	e.mu.Unlock()

	var step atomic.Int32
	s.PTY = fakePTYWithHello(t, func() *ptyd.Response {
		return &ptyd.Response{OK: true, Version: ptyd.Version}
	}, func(req ptyd.Request) ptyd.Response {
		switch req.Op {
		case "list":
			return ptyd.Response{OK: true, Terminals: []ptyd.Info{term}}
		case "get":
			return ptyd.Response{OK: true, Terminal: &term}
		case "screen":
			return ptyd.Response{OK: true, Screen: &idleScreen}
		case "input-agent":
			if step.Add(1) == 1 {
				return ptyd.Response{OK: true}
			}
			return ptyd.Response{OK: false, Error: "terminal has exited"}
		default:
			return ptyd.Response{OK: true}
		}
	})

	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/agents/{run}/reply", s.idempotent(s.replyToQuestion))
	body := map[string]any{"terminal": term.ID, "questionID": qid, "text": "custom free-form answer"}

	first := boundaryRequest(mux, http.MethodPost, "/api/agents/"+m.ID+"/reply", body, "reply-multi-1")
	if first.Code != http.StatusConflict {
		t.Fatalf("first = %d %s, want 409", first.Code, first.Body)
	}
	assertNotSent(t, first, false)
	if step.Load() != 2 {
		t.Fatalf("input-agent calls = %d, want 2", step.Load())
	}

	replay := boundaryRequest(mux, http.MethodPost, "/api/agents/"+m.ID+"/reply", body, "reply-multi-1")
	if replay.Code != http.StatusConflict || replay.Header().Get("X-Loom-Duplicate") != "1" || step.Load() != 2 {
		t.Fatalf("replay = %d %s dup=%q steps=%d", replay.Code, replay.Body, replay.Header().Get("X-Loom-Duplicate"), step.Load())
	}
	assertNotSent(t, replay, false)
}

func markSignalsReady(s *Server, termID string) {
	ready := make(chan struct{})
	close(ready)
	s.signalWatch = map[string]*signalWatch{termID: {ready: ready}}
}

func TestQueueFirstPasteDefiniteRefusalsEmitNotSentAndRollBack(t *testing.T) {
	cases := []struct {
		name       string
		ptyErr     string
		wantStatus int
		wantCode   string
	}{
		{name: "terminal-exited", ptyErr: "terminal has exited", wantStatus: http.StatusConflict, wantCode: "terminal_exited"},
		{name: "terminal-not-found", ptyErr: "terminal not found", wantStatus: http.StatusNotFound, wantCode: "terminal_not_found"},
		{name: "identity-changed", ptyErr: "terminal identity changed", wantStatus: http.StatusConflict},
		{name: "unsupported-op", ptyErr: `unknown op "input-agent"`, wantStatus: http.StatusInternalServerError},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, m, term := managedInputFixture(t)
			s.attempts = newAttemptCache()
			s.timing = Timing{KnownEnterDelay: time.Millisecond}
			markSignalsReady(s, term.ID)
			stubScreen(t, idleScreen, nil)
			notificationHook(t, m, "Stop", nil)

			s.PTY = fakePTYWithHello(t, func() *ptyd.Response {
				return &ptyd.Response{OK: true, Version: ptyd.Version}
			}, func(req ptyd.Request) ptyd.Response {
				switch req.Op {
				case "list":
					return ptyd.Response{OK: true, Terminals: []ptyd.Info{term}}
				case "get":
					return ptyd.Response{OK: true, Terminal: &term}
				case "screen":
					return ptyd.Response{OK: true, Screen: &idleScreen}
				case "input-agent":
					return ptyd.Response{OK: false, Error: tc.ptyErr}
				default:
					return ptyd.Response{OK: true}
				}
			})

			mux := http.NewServeMux()
			s.registerQueue(mux)
			body := map[string]any{"text": "hello", "when": "now", "submit": true}
			w := boundaryRequest(mux, http.MethodPost, "/api/agents/"+m.ID+"/queue", body, "queue-refusal-1")
			if w.Code != tc.wantStatus {
				t.Fatalf("status = %d %s, want %d", w.Code, w.Body, tc.wantStatus)
			}
			assertNotSent(t, w, true)
			if tc.wantCode != "" {
				var resp map[string]any
				if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
					t.Fatalf("unmarshal: %v", err)
				}
				if resp["code"] != tc.wantCode {
					t.Fatalf("code = %v, want %q (%s)", resp["code"], tc.wantCode, w.Body)
				}
			}

			// First-paste refusal must roll back the queue item.
			getW := boundaryRequest(mux, http.MethodGet, "/api/agents/"+m.ID+"/queue", nil, "")
			var view queueView
			if err := json.Unmarshal(getW.Body.Bytes(), &view); err != nil {
				t.Fatalf("unmarshal queue: %v (%s)", err, getW.Body)
			}
			if len(view.Items) != 0 {
				t.Fatalf("queue items = %+v, want empty after first-paste refusal", view.Items)
			}
		})
	}
}

func TestQueuePostPasteEnterIdentityAndExitRefusalsDoNotKeepPasted(t *testing.T) {
	t.Run("post-paste-enter-identity-changed-returns-409-and-unknown", func(t *testing.T) {
		s, m, term := managedInputFixture(t)
		s.attempts = newAttemptCache()
		s.timing = Timing{KnownEnterDelay: time.Millisecond}
		markSignalsReady(s, term.ID)
		stubScreen(t, idleScreen, nil)
		notificationHook(t, m, "Stop", nil)

		var calls atomic.Int32
		s.PTY = fakePTYWithHello(t, func() *ptyd.Response {
			return &ptyd.Response{OK: true, Version: ptyd.Version}
		}, func(req ptyd.Request) ptyd.Response {
			switch req.Op {
			case "list":
				return ptyd.Response{OK: true, Terminals: []ptyd.Info{term}}
			case "get":
				return ptyd.Response{OK: true, Terminal: &term}
			case "screen":
				return ptyd.Response{OK: true, Screen: &idleScreen}
			case "input-agent":
				if calls.Add(1) == 1 {
					return ptyd.Response{OK: true}
				}
				return ptyd.Response{OK: false, Error: "terminal identity changed"}
			default:
				return ptyd.Response{OK: true}
			}
		})

		mux := http.NewServeMux()
		s.registerQueue(mux)
		body := map[string]any{"text": "OLD-RUN-QUEUE-MESSAGE", "when": "now", "submit": true}
		w := boundaryRequest(mux, http.MethodPost, "/api/agents/"+m.ID+"/queue", body, "queue-handoff-1")
		if w.Code != http.StatusConflict {
			t.Fatalf("post-paste enter identity-changed = %d %s, want 409 (not 200 Pasted)", w.Code, w.Body)
		}
		assertNotSent(t, w, false)

		getW := boundaryRequest(mux, http.MethodGet, "/api/agents/"+m.ID+"/queue", nil, "")
		var view queueView
		if err := json.Unmarshal(getW.Body.Bytes(), &view); err != nil {
			t.Fatalf("unmarshal queue: %v", err)
		}
		if len(view.Items) != 1 || view.Items[0].DeliveryUnknown == "" || view.Items[0].Pasted != nil {
			t.Fatalf("queue after post-paste handoff = %+v, want 1 DeliveryUnknown item (not Pasted)", view.Items)
		}
	})

	t.Run("post-paste-enter-terminal-exited-marks-unknown-not-pasted", func(t *testing.T) {
		s, m, term := managedInputFixture(t)
		s.attempts = newAttemptCache()
		s.timing = Timing{KnownEnterDelay: time.Millisecond}
		markSignalsReady(s, term.ID)
		stubScreen(t, idleScreen, nil)
		notificationHook(t, m, "Stop", nil)

		var calls atomic.Int32
		s.PTY = fakePTYWithHello(t, func() *ptyd.Response {
			return &ptyd.Response{OK: true, Version: ptyd.Version}
		}, func(req ptyd.Request) ptyd.Response {
			switch req.Op {
			case "list":
				return ptyd.Response{OK: true, Terminals: []ptyd.Info{term}}
			case "get":
				return ptyd.Response{OK: true, Terminal: &term}
			case "screen":
				return ptyd.Response{OK: true, Screen: &idleScreen}
			case "input-agent":
				if calls.Add(1) == 1 {
					return ptyd.Response{OK: true}
				}
				return ptyd.Response{OK: false, Error: "terminal has exited"}
			default:
				return ptyd.Response{OK: true}
			}
		})

		mux := http.NewServeMux()
		s.registerQueue(mux)
		body := map[string]any{"text": "OLD-RUN-EXITED-BEFORE-ENTER", "when": "now", "submit": true}
		w := boundaryRequest(mux, http.MethodPost, "/api/agents/"+m.ID+"/queue", body, "queue-exit-enter-1")
		var res DeliverResult
		if w.Code == http.StatusOK {
			if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if res.Pasted {
				t.Fatalf("post-paste terminal_exited falsely entered keepPasted: %s", w.Body)
			}
		} else {
			assertNotSent(t, w, false)
		}

		getW := boundaryRequest(mux, http.MethodGet, "/api/agents/"+m.ID+"/queue", nil, "")
		var view queueView
		if err := json.Unmarshal(getW.Body.Bytes(), &view); err != nil {
			t.Fatalf("unmarshal queue: %v", err)
		}
		if len(view.Items) != 1 || view.Items[0].DeliveryUnknown == "" || view.Items[0].Pasted != nil {
			t.Fatalf("queue after post-paste terminal_exited = %+v, want 1 DeliveryUnknown item (not Pasted)", view.Items)
		}
	})

	t.Run("multichunk-paste-identity-changed-returns-409-without-notsent", func(t *testing.T) {
		s, m, term := managedInputFixture(t)
		s.attempts = newAttemptCache()
		s.timing = Timing{KnownEnterDelay: time.Millisecond}
		markSignalsReady(s, term.ID)
		stubScreen(t, idleScreen, nil)
		notificationHook(t, m, "Stop", nil)

		s.PTY = fakePTYWithHello(t, func() *ptyd.Response {
			return &ptyd.Response{OK: true, Version: ptyd.Version}
		}, func(req ptyd.Request) ptyd.Response {
			switch req.Op {
			case "list":
				return ptyd.Response{OK: true, Terminals: []ptyd.Info{term}}
			case "get":
				return ptyd.Response{OK: true, Terminal: &term}
			case "screen":
				return ptyd.Response{OK: true, Screen: &idleScreen}
			case "input-agent":
				return ptyd.Response{OK: false, Error: "terminal identity changed"}
			default:
				return ptyd.Response{OK: true}
			}
		})

		mux := http.NewServeMux()
		s.registerQueue(mux)
		bigText := strings.Repeat("a", hcSingleChunkLimit+512)
		body := map[string]any{"text": bigText, "when": "now", "submit": true}
		w := boundaryRequest(mux, http.MethodPost, "/api/agents/"+m.ID+"/queue", body, "queue-multichunk-1")
		if w.Code != http.StatusConflict {
			t.Fatalf("multichunk identity-changed = %d %s, want 409", w.Code, w.Body)
		}
		assertNotSent(t, w, false)

		getW := boundaryRequest(mux, http.MethodGet, "/api/agents/"+m.ID+"/queue", nil, "")
		var view queueView
		if err := json.Unmarshal(getW.Body.Bytes(), &view); err != nil {
			t.Fatalf("unmarshal queue: %v", err)
		}
		if len(view.Items) != 1 || view.Items[0].DeliveryUnknown == "" {
			t.Fatalf("queue after multichunk identity-changed = %+v, want 1 DeliveryUnknown item", view.Items)
		}
	})
}

func TestTerminalCompactDefaultPrePasteRefusalsSetNotSent(t *testing.T) {
	cases := []struct {
		name       string
		failOp     string // "second-get" or "input"
		ptyErr     string
		wantStatus int
		wantCode   string
	}{
		{name: "second-get-not-found", failOp: "second-get", ptyErr: "terminal not found", wantStatus: http.StatusNotFound, wantCode: "terminal_not_found"},
		{name: "second-get-unavailable", failOp: "second-get", ptyErr: ptyd.ErrUnavailable.Error(), wantStatus: http.StatusServiceUnavailable, wantCode: "ptyd_unavailable"},
		{name: "input-not-found", failOp: "input", ptyErr: "terminal not found", wantStatus: http.StatusNotFound, wantCode: "terminal_not_found"},
		{name: "input-terminal-exited", failOp: "input", ptyErr: "terminal has exited", wantStatus: http.StatusConflict, wantCode: "terminal_exited"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now().UTC()
			cur := compactTestUnmanaged("session-compact-refusal", now)
			origUnmanaged := terminalInputUnmanaged
			t.Cleanup(func() { terminalInputUnmanaged = origUnmanaged })
			terminalInputUnmanaged = func(_ *Server, ctx context.Context, _ ptyd.Info) (*terminalUnmanaged, *unmanagedNative) {
				if ctx.Err() != nil {
					return nil, nil
				}
				cp := *cur
				return &cp, nil
			}

			term := ptyd.Info{ID: "term-compact-refusal", Alive: true, PID: 42}
			var mu sync.Mutex
			shouldFail := true
			getCalls := 0
			var writes atomic.Int32

			s := &Server{
				ctx:      t.Context(),
				attempts: newAttemptCache(),
				timing:   Timing{KnownEnterDelay: 5 * time.Millisecond},
			}
			s.PTY = fakePTYWithHello(t, func() *ptyd.Response {
				return &ptyd.Response{OK: true, Version: ptyd.Version}
			}, func(req ptyd.Request) ptyd.Response {
				switch req.Op {
				case "get":
					mu.Lock()
					getCalls++
					// get #1: compactTerminal:159, get #2: lockSubmitContext, get #3: writeTerminalInputContext:2082.
					fail := tc.failOp == "second-get" && shouldFail && getCalls == 3
					if fail {
						shouldFail = false
					}
					mu.Unlock()
					if fail {
						return ptyd.Response{OK: false, Error: tc.ptyErr}
					}
					return ptyd.Response{OK: true, Terminal: &term}
				case "screen":
					sc := compactIdleScreen
					return ptyd.Response{OK: true, Screen: &sc}
				case "input":
					mu.Lock()
					fail := tc.failOp == "input" && shouldFail
					if fail {
						shouldFail = false
					}
					mu.Unlock()
					if fail {
						return ptyd.Response{OK: false, Error: tc.ptyErr}
					}
					writes.Add(1)
					return ptyd.Response{OK: true}
				default:
					return ptyd.Response{OK: true}
				}
			})

			mux := http.NewServeMux()
			s.registerTerminalRoutes(mux)
			attempt := "compact-default-refusal-" + tc.name
			first := boundaryRequest(mux, http.MethodPost, "/api/terminals/"+term.ID+"/compact", nil, attempt)
			if first.Code != tc.wantStatus {
				t.Fatalf("first = %d %s, want %d", first.Code, first.Body, tc.wantStatus)
			}
			assertNotSent(t, first, true)
			if tc.wantCode != "" {
				var resp map[string]any
				if err := json.Unmarshal(first.Body.Bytes(), &resp); err != nil {
					t.Fatalf("unmarshal: %v", err)
				}
				if resp["code"] != tc.wantCode {
					t.Fatalf("code = %v, want %q (%s)", resp["code"], tc.wantCode, first.Body)
				}
			}
			if writes.Load() != 0 {
				t.Fatalf("writes after refusal = %d, want 0", writes.Load())
			}

			// Same X-Loom-Attempt remains retryable and succeeds once recovered.
			retry := boundaryRequest(mux, http.MethodPost, "/api/terminals/"+term.ID+"/compact", nil, attempt)
			if retry.Code != http.StatusOK || retry.Header().Get("X-Loom-Duplicate") != "" || writes.Load() != 2 {
				t.Fatalf("retry = %d %s dup=%q writes=%d", retry.Code, retry.Body, retry.Header().Get("X-Loom-Duplicate"), writes.Load())
			}
		})
	}
}

func TestTerminalDialogTerminalExitedAndPreWriteRefusals(t *testing.T) {
	dialogScreen := ptyd.Screen{
		Lines: []string{
			" git status",
			"╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌",
			" Do you want to proceed?",
			" ❯ 1. Yes",
			"   2. No",
			" Esc to cancel",
		},
		CursorX: 1,
		CursorY: 3,
	}
	menu, ok := providers.ClaudeDialogMenu(dialogScreen.Lines)
	if !ok {
		t.Fatal("fixture did not parse as Claude dialog menu")
	}

	cases := []struct {
		name       string
		managed    bool
		ptyErr     string
		wantStatus int
		wantCode   string
		wantMsg    string
	}{
		{name: "managed-terminal-exited", managed: true, ptyErr: "terminal has exited", wantStatus: http.StatusConflict, wantCode: "terminal_exited", wantMsg: "终端已退出"},
		{name: "unmanaged-terminal-exited", managed: false, ptyErr: "terminal has exited", wantStatus: http.StatusConflict, wantCode: "terminal_exited", wantMsg: "终端已退出"},
		{name: "managed-terminal-not-found", managed: true, ptyErr: "terminal not found", wantStatus: http.StatusNotFound, wantCode: "terminal_not_found"},
		{name: "unmanaged-terminal-not-found", managed: false, ptyErr: "terminal not found", wantStatus: http.StatusNotFound, wantCode: "terminal_not_found"},
		{name: "managed-unsupported-op", managed: true, ptyErr: `unknown op "input-agent"`, wantStatus: http.StatusInternalServerError},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var s *Server
			var term ptyd.Info
			if tc.managed {
				s, _, term = managedInputFixture(t)
				s.attempts = newAttemptCache()
				markSignalsReady(s, term.ID)
			} else {
				origProcs := chatForegroundProcesses
				t.Cleanup(func() { chatForegroundProcesses = origProcs })
				chatForegroundProcesses = func(int) []providers.ForegroundProcess {
					return []providers.ForegroundProcess{{PID: 42, Name: "claude", Argv: []string{"claude"}}}
				}
				s = agentEventStreamFixture(t)
				s.attempts = newAttemptCache()
				term = ptyd.Info{ID: "term-unmanaged-dialog", Alive: true, PID: 42}
				markSignalsReady(s, term.ID)
			}

			var failOnce atomic.Bool
			failOnce.Store(true)
			var writes atomic.Int32
			s.PTY = fakePTYWithHello(t, func() *ptyd.Response {
				return &ptyd.Response{OK: true, Version: ptyd.Version}
			}, func(req ptyd.Request) ptyd.Response {
				switch req.Op {
				case "get":
					return ptyd.Response{OK: true, Terminal: &term}
				case "screen":
					return ptyd.Response{OK: true, Screen: &dialogScreen}
				case "input", "input-agent":
					if failOnce.Swap(false) {
						return ptyd.Response{OK: false, Error: tc.ptyErr}
					}
					writes.Add(1)
					return ptyd.Response{OK: true}
				default:
					return ptyd.Response{OK: true}
				}
			})

			mux := http.NewServeMux()
			s.registerTerminalRoutes(mux)
			body := map[string]any{
				"fingerprint": menu.Fingerprint,
				"index":       0,
				"label":       menu.Options[0],
			}
			attempt := "dialog-refusal-" + tc.name
			first := boundaryRequest(mux, http.MethodPost, "/api/terminals/"+term.ID+"/dialog", body, attempt)
			if first.Code != tc.wantStatus {
				t.Fatalf("first = %d %s, want %d", first.Code, first.Body, tc.wantStatus)
			}
			assertNotSent(t, first, true)
			var resp map[string]any
			if err := json.Unmarshal(first.Body.Bytes(), &resp); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if tc.wantCode != "" && resp["code"] != tc.wantCode {
				t.Fatalf("code = %v, want %q (%s)", resp["code"], tc.wantCode, first.Body)
			}
			if tc.wantMsg != "" && !strings.Contains(first.Body.String(), tc.wantMsg) {
				t.Fatalf("body = %s, want localized %q", first.Body, tc.wantMsg)
			}

			retry := boundaryRequest(mux, http.MethodPost, "/api/terminals/"+term.ID+"/dialog", body, attempt)
			if retry.Code != http.StatusOK || retry.Header().Get("X-Loom-Duplicate") != "" || writes.Load() != 1 {
				t.Fatalf("retry = %d %s dup=%q writes=%d", retry.Code, retry.Body, retry.Header().Get("X-Loom-Duplicate"), writes.Load())
			}
		})
	}

	t.Run("canceled-during-hello-aborts-cleanly-and-remains-retryable", func(t *testing.T) {
		s, _, term := managedInputFixture(t)
		s.attempts = newAttemptCache()
		markSignalsReady(s, term.ID)
		reqCtx, cancel := context.WithCancel(t.Context())
		defer cancel()

		var armed, canceled atomic.Bool
		var writes atomic.Int32
		s.PTY = fakePTYWithHello(t, func() *ptyd.Response {
			if armed.Load() && canceled.CompareAndSwap(false, true) {
				cancel()
			}
			return &ptyd.Response{OK: true, Version: ptyd.Version}
		}, func(req ptyd.Request) ptyd.Response {
			switch req.Op {
			case "get":
				return ptyd.Response{OK: true, Terminal: &term}
			case "screen":
				armed.Store(true)
				return ptyd.Response{OK: true, Screen: &dialogScreen}
			case "input-agent":
				writes.Add(1)
				return ptyd.Response{OK: true}
			default:
				return ptyd.Response{OK: true}
			}
		})

		mux := http.NewServeMux()
		s.registerTerminalRoutes(mux)
		body := map[string]any{
			"fingerprint": menu.Fingerprint,
			"index":       0,
			"label":       menu.Options[0],
		}
		attempt := "dialog-cancel-1"
		first := boundaryRequest(mux, http.MethodPost, "/api/terminals/"+term.ID+"/dialog", body, attempt, withSourceContext(reqCtx))
		if first.Body.Len() != 0 || writes.Load() != 0 {
			t.Fatalf("canceled dialog = %d %q writes=%d, want empty body & 0 writes", first.Code, first.Body.String(), writes.Load())
		}
		s.attempts.mu.Lock()
		retained := len(s.attempts.m)
		s.attempts.mu.Unlock()
		if retained != 0 {
			t.Fatalf("canceled dialog retained %d attempt entries", retained)
		}

		retry := boundaryRequest(mux, http.MethodPost, "/api/terminals/"+term.ID+"/dialog", body, attempt)
		if retry.Code != http.StatusOK || retry.Header().Get("X-Loom-Duplicate") != "" || writes.Load() != 1 {
			t.Fatalf("retry = %d %s dup=%q writes=%d", retry.Code, retry.Body, retry.Header().Get("X-Loom-Duplicate"), writes.Load())
		}
	})
}

func TestAgentInterruptPreWriteRefusalsTerminalExitedAndCancel(t *testing.T) {
	t.Run("nonexistent-run-404-notsent", func(t *testing.T) {
		s, _, term := managedInputFixture(t)
		s.attempts = newAttemptCache()
		markSignalsReady(s, term.ID)
		s.PTY = fakePTYWithHello(t, func() *ptyd.Response {
			return &ptyd.Response{OK: true, Version: ptyd.Version}
		}, func(req ptyd.Request) ptyd.Response {
			return ptyd.Response{OK: true, Terminal: &term, Terminals: []ptyd.Info{term}}
		})

		mux := http.NewServeMux()
		mux.HandleFunc("POST /api/agents/{run}/interrupt", s.idempotent(s.agentInterrupt))
		w := boundaryRequest(mux, http.MethodPost, "/api/agents/does-not-exist/interrupt", nil, "int-404-attempt")
		if w.Code != http.StatusNotFound {
			t.Fatalf("nonexistent run = %d %s, want 404", w.Code, w.Body)
		}
		assertNotSent(t, w, true)
	})

	t.Run("unsupported-engine-and-concurrent-409-notsent", func(t *testing.T) {
		s, _, _ := managedInputFixture(t)
		s.attempts = newAttemptCache()
		home := t.TempDir()
		gm := model.Manifest{
			ID: store.NewID(), LaunchID: store.NewID(), CWD: home, NativeHome: home,
			WorkspaceID: "ws", RootSessionID: "root-g", Profile: model.Profile{Engine: "gemini"},
		}
		if err := store.Create(gm); err != nil {
			t.Fatal(err)
		}
		meta, _ := json.Marshal(agentMeta{Run: gm.ID, Launch: gm.LaunchID, Engine: "gemini"})
		gterm := ptyd.Info{ID: "term-gemini", WS: gm.WorkspaceID, Alive: true, Agent: meta}
		markSignalsReady(s, gterm.ID)
		s.PTY = fakePTYWithHello(t, func() *ptyd.Response {
			return &ptyd.Response{OK: true, Version: ptyd.Version}
		}, func(req ptyd.Request) ptyd.Response {
			return ptyd.Response{OK: true, Terminal: &gterm, Terminals: []ptyd.Info{gterm}}
		})

		mux := http.NewServeMux()
		mux.HandleFunc("POST /api/agents/{run}/interrupt", s.idempotent(s.agentInterrupt))
		w := boundaryRequest(mux, http.MethodPost, "/api/agents/"+gm.ID+"/interrupt", nil, "int-unsupported")
		if w.Code != http.StatusConflict {
			t.Fatalf("unsupported engine = %d %s, want 409", w.Code, w.Body)
		}
		assertNotSent(t, w, true)
	})

	t.Run("concurrent-interrupt-409-notsent", func(t *testing.T) {
		s, m, term := managedInputFixture(t)
		s.attempts = newAttemptCache()
		markSignalsReady(s, term.ID)
		notificationHook(t, m, "UserPromptSubmit", map[string]any{"prompt": "working"})
		s.PTY = fakePTYWithHello(t, func() *ptyd.Response {
			return &ptyd.Response{OK: true, Version: ptyd.Version}
		}, func(req ptyd.Request) ptyd.Response {
			return ptyd.Response{OK: true, Terminal: &term, Terminals: []ptyd.Info{term}, Screen: &busyScreen}
		})
		q, err := s.queue.getContext(t.Context(), m.ID)
		if err != nil {
			t.Fatal(err)
		}
		q.mu.Lock()
		q.interrupting = true
		q.mu.Unlock()
		defer func() {
			q.mu.Lock()
			q.interrupting = false
			q.mu.Unlock()
			s.queue.releaseContext(t.Context(), m.ID, q)
		}()

		mux := http.NewServeMux()
		mux.HandleFunc("POST /api/agents/{run}/interrupt", s.idempotent(s.agentInterrupt))
		w := boundaryRequest(mux, http.MethodPost, "/api/agents/"+m.ID+"/interrupt", nil, "int-concurrent")
		if w.Code != http.StatusConflict {
			t.Fatalf("concurrent interrupt = %d %s, want 409", w.Code, w.Body)
		}
		assertNotSent(t, w, true)
	})

	for _, tc := range []struct {
		name       string
		ptyErr     string
		wantStatus int
		wantCode   string
	}{
		{name: "terminal-exited", ptyErr: "terminal has exited", wantStatus: http.StatusConflict, wantCode: "terminal_exited"},
		{name: "terminal-not-found", ptyErr: "terminal not found", wantStatus: http.StatusNotFound, wantCode: "terminal_not_found"},
		{name: "identity-changed", ptyErr: "terminal identity changed", wantStatus: http.StatusConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			oldWait := interruptWait
			interruptWait = 10 * time.Millisecond
			t.Cleanup(func() { interruptWait = oldWait })

			s, m, term := managedInputFixture(t)
			s.attempts = newAttemptCache()
			markSignalsReady(s, term.ID)
			notificationHook(t, m, "UserPromptSubmit", map[string]any{"prompt": "working"})
			stubScreen(t, busyScreen, nil)

			var failOnce atomic.Bool
			failOnce.Store(true)
			var writes atomic.Int32
			s.PTY = fakePTYWithHello(t, func() *ptyd.Response {
				return &ptyd.Response{OK: true, Version: ptyd.Version}
			}, func(req ptyd.Request) ptyd.Response {
				switch req.Op {
				case "list":
					return ptyd.Response{OK: true, Terminals: []ptyd.Info{term}}
				case "get":
					return ptyd.Response{OK: true, Terminal: &term}
				case "screen":
					return ptyd.Response{OK: true, Screen: &busyScreen}
				case "input-agent":
					if failOnce.Swap(false) {
						return ptyd.Response{OK: false, Error: tc.ptyErr}
					}
					writes.Add(1)
					return ptyd.Response{OK: true}
				default:
					return ptyd.Response{OK: true}
				}
			})

			mux := http.NewServeMux()
			mux.HandleFunc("POST /api/agents/{run}/interrupt", s.idempotent(s.agentInterrupt))
			attempt := "int-pty-" + tc.name
			first := boundaryRequest(mux, http.MethodPost, "/api/agents/"+m.ID+"/interrupt", nil, attempt)
			if first.Code != tc.wantStatus {
				t.Fatalf("first = %d %s, want %d", first.Code, first.Body, tc.wantStatus)
			}
			assertNotSent(t, first, true)
			if tc.wantCode != "" {
				var resp map[string]any
				if err := json.Unmarshal(first.Body.Bytes(), &resp); err != nil {
					t.Fatalf("unmarshal: %v", err)
				}
				if resp["code"] != tc.wantCode {
					t.Fatalf("code = %v, want %q (%s)", resp["code"], tc.wantCode, first.Body)
				}
			}

			retry := boundaryRequest(mux, http.MethodPost, "/api/agents/"+m.ID+"/interrupt", nil, attempt)
			if retry.Code != http.StatusOK || retry.Header().Get("X-Loom-Duplicate") != "" || writes.Load() != 1 {
				t.Fatalf("retry = %d %s dup=%q writes=%d", retry.Code, retry.Body, retry.Header().Get("X-Loom-Duplicate"), writes.Load())
			}
		})
	}

	t.Run("canceled-prewrite-aborts-cleanly-without-500", func(t *testing.T) {
		oldWait := interruptWait
		interruptWait = 10 * time.Millisecond
		t.Cleanup(func() { interruptWait = oldWait })

		s, m, term := managedInputFixture(t)
		s.attempts = newAttemptCache()
		markSignalsReady(s, term.ID)
		notificationHook(t, m, "UserPromptSubmit", map[string]any{"prompt": "working"})
		reqCtx, cancel := context.WithCancel(t.Context())
		defer cancel()

		var armed, canceled atomic.Bool
		var writes atomic.Int32
		stubScreen(t, busyScreen, nil)
		resumeScreen = func(*Server, string) (ptyd.Screen, error) {
			armed.Store(true)
			return busyScreen, nil
		}
		s.PTY = fakePTYWithHello(t, func() *ptyd.Response {
			if armed.Load() && canceled.CompareAndSwap(false, true) {
				cancel()
			}
			return &ptyd.Response{OK: true, Version: ptyd.Version}
		}, func(req ptyd.Request) ptyd.Response {
			switch req.Op {
			case "list":
				return ptyd.Response{OK: true, Terminals: []ptyd.Info{term}}
			case "get":
				return ptyd.Response{OK: true, Terminal: &term}
			case "input-agent":
				writes.Add(1)
				return ptyd.Response{OK: true}
			default:
				return ptyd.Response{OK: true}
			}
		})

		mux := http.NewServeMux()
		mux.HandleFunc("POST /api/agents/{run}/interrupt", s.idempotent(s.agentInterrupt))
		attempt := "int-cancel-1"
		first := boundaryRequest(mux, http.MethodPost, "/api/agents/"+m.ID+"/interrupt", nil, attempt, withSourceContext(reqCtx))
		if first.Body.Len() != 0 || writes.Load() != 0 {
			t.Fatalf("canceled interrupt = %d %q writes=%d, want empty body & 0 writes", first.Code, first.Body.String(), writes.Load())
		}
		s.attempts.mu.Lock()
		retained := len(s.attempts.m)
		s.attempts.mu.Unlock()
		if retained != 0 {
			t.Fatalf("canceled interrupt retained %d attempt entries", retained)
		}

		retry := boundaryRequest(mux, http.MethodPost, "/api/agents/"+m.ID+"/interrupt", nil, attempt)
		if retry.Code != http.StatusOK || retry.Header().Get("X-Loom-Duplicate") != "" || writes.Load() != 1 {
			t.Fatalf("retry = %d %s dup=%q writes=%d", retry.Code, retry.Body, retry.Header().Get("X-Loom-Duplicate"), writes.Load())
		}
	})

	t.Run("uncertain-write-still-keeps-attempt-even-if-context-cancels", func(t *testing.T) {
		s, m, term := managedInputFixture(t)
		s.attempts = newAttemptCache()
		markSignalsReady(s, term.ID)
		notificationHook(t, m, "UserPromptSubmit", map[string]any{"prompt": "working"})
		stubScreen(t, busyScreen, nil)
		s.PTY = fakePTYWithHello(t, func() *ptyd.Response {
			return &ptyd.Response{OK: true, Version: ptyd.Version}
		}, func(req ptyd.Request) ptyd.Response {
			return ptyd.Response{OK: true, Terminal: &term, Terminals: []ptyd.Info{term}, Screen: &busyScreen}
		})

		reqCtx, cancel := context.WithCancel(t.Context())
		defer cancel()

		origInput := interruptInput
		t.Cleanup(func() { interruptInput = origInput })
		var calls atomic.Int32
		interruptInput = func(_ *Server, _ context.Context, _ ptyd.Info, _ []byte, _ func() error) error {
			calls.Add(1)
			cancel()
			return errors.Join(errAgentInputUnknown, ptyd.ErrNoAnswer, context.Canceled)
		}

		mux := http.NewServeMux()
		mux.HandleFunc("POST /api/agents/{run}/interrupt", s.idempotent(s.agentInterrupt))
		attempt := "int-uncertain-cancel"
		first := boundaryRequest(mux, http.MethodPost, "/api/agents/"+m.ID+"/interrupt", nil, attempt, withSourceContext(reqCtx))
		if first.Body.Len() == 0 || first.Code < 400 {
			t.Fatalf("uncertain interrupt = %d %s, want retained error response", first.Code, first.Body)
		}
		assertNotSent(t, first, false)

		replay := boundaryRequest(mux, http.MethodPost, "/api/agents/"+m.ID+"/interrupt", nil, attempt)
		if replay.Header().Get("X-Loom-Duplicate") != "1" || calls.Load() != 1 {
			t.Fatalf("replay = %d %s dup=%q calls=%d, want duplicate replay with 1 call", replay.Code, replay.Body, replay.Header().Get("X-Loom-Duplicate"), calls.Load())
		}
		assertNotSent(t, replay, false)
	})
}

func TestCancelTerminalDialogRefusalsTerminalExitedUncertainAndCancel(t *testing.T) {
	dialogScreen := ptyd.Screen{
		Lines: []string{
			" Select model",
			" ❯ 1. Sonnet",
			" Esc to cancel",
		},
		CursorX: 1,
		CursorY: 1,
	}

	rawPost := func(h http.Handler, path, rawBody, attempt string, ctx context.Context) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(rawBody))
		if attempt != "" {
			req.Header.Set("X-Loom-Attempt", attempt)
		}
		if ctx != nil {
			req = req.WithContext(ctx)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}

	t.Run("prewrite-decode-target-and-pty-get-emit-notsent", func(t *testing.T) {
		s, _, term := managedInputFixture(t)
		s.attempts = newAttemptCache()
		s.PTY = fakePTYWithHello(t, func() *ptyd.Response {
			return &ptyd.Response{OK: true, Version: ptyd.Version}
		}, func(req ptyd.Request) ptyd.Response {
			if req.Op == "get" {
				return ptyd.Response{OK: false, Error: "terminal not found"}
			}
			return ptyd.Response{OK: true}
		})
		mux := http.NewServeMux()
		s.registerTerminalRoutes(mux)

		// Malformed JSON -> 400 + notSent:true.
		w := rawPost(mux, "/api/terminals/"+term.ID+"/cancel-dialog", "{bad", "", nil)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("bad json = %d %s, want 400", w.Code, w.Body)
		}
		assertNotSent(t, w, true)

		// Invalid target -> 400 + notSent:true.
		w = boundaryRequest(mux, http.MethodPost, "/api/terminals/"+term.ID+"/cancel-dialog", map[string]any{
			"target": map[string]any{"engine": "claude"},
		}, "")
		if w.Code != http.StatusBadRequest {
			t.Fatalf("invalid target = %d %s, want 400", w.Code, w.Body)
		}
		assertNotSent(t, w, true)

		// PTY.GetContext terminal_not_found -> 404 + notSent:true.
		w = boundaryRequest(mux, http.MethodPost, "/api/terminals/"+term.ID+"/cancel-dialog", map[string]any{}, "")
		if w.Code != http.StatusNotFound {
			t.Fatalf("missing terminal = %d %s, want 404", w.Code, w.Body)
		}
		assertNotSent(t, w, true)
	})

	t.Run("screen-terminal-exited-409-notsent", func(t *testing.T) {
		s, _, term := managedInputFixture(t)
		s.attempts = newAttemptCache()
		s.PTY = fakePTYWithHello(t, func() *ptyd.Response {
			return &ptyd.Response{OK: true, Version: ptyd.Version}
		}, func(req ptyd.Request) ptyd.Response {
			switch req.Op {
			case "get":
				return ptyd.Response{OK: true, Terminal: &term}
			case "screen":
				return ptyd.Response{OK: false, Error: "terminal has exited"}
			default:
				return ptyd.Response{OK: true}
			}
		})
		mux := http.NewServeMux()
		s.registerTerminalRoutes(mux)

		w := boundaryRequest(mux, http.MethodPost, "/api/terminals/"+term.ID+"/cancel-dialog", map[string]any{}, "")
		if w.Code != http.StatusConflict {
			t.Fatalf("screen exited = %d %s, want 409", w.Code, w.Body)
		}
		assertNotSent(t, w, true)
		var resp map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if resp["code"] != "terminal_exited" || !strings.Contains(w.Body.String(), "终端已退出") {
			t.Fatalf("body = %s, want terminal_exited with localized summary", w.Body)
		}
	})

	t.Run("managed-missing-launch-409-notsent", func(t *testing.T) {
		s, m, term := managedInputFixture(t)
		s.attempts = newAttemptCache()
		meta, _ := json.Marshal(agentMeta{Run: m.ID, Engine: "claude"}) // empty Launch
		term.Agent = meta
		s.PTY = fakePTYWithHello(t, func() *ptyd.Response {
			return &ptyd.Response{OK: true, Version: ptyd.Version}
		}, func(req ptyd.Request) ptyd.Response {
			switch req.Op {
			case "get":
				return ptyd.Response{OK: true, Terminal: &term}
			case "screen":
				return ptyd.Response{OK: true, Screen: &dialogScreen}
			default:
				return ptyd.Response{OK: true}
			}
		})
		mux := http.NewServeMux()
		s.registerTerminalRoutes(mux)

		w := boundaryRequest(mux, http.MethodPost, "/api/terminals/"+term.ID+"/cancel-dialog", map[string]any{}, "")
		if w.Code != http.StatusConflict {
			t.Fatalf("missing launch = %d %s, want 409", w.Code, w.Body)
		}
		assertNotSent(t, w, true)
	})

	for _, tc := range []struct {
		name       string
		managed    bool
		ptyErr     string
		wantStatus int
		wantCode   string
		wantMsg    string
	}{
		{name: "managed-terminal-exited", managed: true, ptyErr: "terminal has exited", wantStatus: http.StatusConflict, wantCode: "terminal_exited", wantMsg: "终端已退出"},
		{name: "unmanaged-terminal-exited", managed: false, ptyErr: "terminal has exited", wantStatus: http.StatusConflict, wantCode: "terminal_exited", wantMsg: "终端已退出"},
		{name: "managed-identity-changed", managed: true, ptyErr: "terminal identity changed", wantStatus: http.StatusConflict},
		{name: "managed-terminal-not-found", managed: true, ptyErr: "terminal not found", wantStatus: http.StatusNotFound, wantCode: "terminal_not_found"},
		{name: "managed-unsupported-op", managed: true, ptyErr: `unknown op "input-agent"`, wantStatus: http.StatusInternalServerError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var s *Server
			var term ptyd.Info
			if tc.managed {
				s, _, term = managedInputFixture(t)
				s.attempts = newAttemptCache()
			} else {
				origProcs := chatForegroundProcesses
				t.Cleanup(func() { chatForegroundProcesses = origProcs })
				chatForegroundProcesses = func(int) []providers.ForegroundProcess {
					return []providers.ForegroundProcess{{PID: 42, Name: "claude", Argv: []string{"claude"}}}
				}
				s = agentEventStreamFixture(t)
				s.attempts = newAttemptCache()
				term = ptyd.Info{ID: "term-unmanaged-cancel", Alive: true, PID: 42}
			}

			var failOnce atomic.Bool
			failOnce.Store(true)
			var writes atomic.Int32
			s.PTY = fakePTYWithHello(t, func() *ptyd.Response {
				return &ptyd.Response{OK: true, Version: ptyd.Version}
			}, func(req ptyd.Request) ptyd.Response {
				switch req.Op {
				case "get":
					return ptyd.Response{OK: true, Terminal: &term}
				case "screen":
					return ptyd.Response{OK: true, Screen: &dialogScreen}
				case "input", "input-agent":
					if failOnce.Swap(false) {
						return ptyd.Response{OK: false, Error: tc.ptyErr}
					}
					writes.Add(1)
					return ptyd.Response{OK: true}
				default:
					return ptyd.Response{OK: true}
				}
			})

			mux := http.NewServeMux()
			s.registerTerminalRoutes(mux)
			first := boundaryRequest(mux, http.MethodPost, "/api/terminals/"+term.ID+"/cancel-dialog", map[string]any{}, "")
			if first.Code != tc.wantStatus {
				t.Fatalf("first = %d %s, want %d", first.Code, first.Body, tc.wantStatus)
			}
			assertNotSent(t, first, true)
			var resp map[string]any
			if err := json.Unmarshal(first.Body.Bytes(), &resp); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if tc.wantCode != "" && resp["code"] != tc.wantCode {
				t.Fatalf("code = %v, want %q (%s)", resp["code"], tc.wantCode, first.Body)
			}
			if tc.wantMsg != "" && !strings.Contains(first.Body.String(), tc.wantMsg) {
				t.Fatalf("body = %s, want localized %q", first.Body, tc.wantMsg)
			}

			retry := boundaryRequest(mux, http.MethodPost, "/api/terminals/"+term.ID+"/cancel-dialog", map[string]any{}, "")
			if retry.Code != http.StatusOK || writes.Load() != 1 {
				t.Fatalf("retry = %d %s writes=%d, want 200 with 1 write", retry.Code, retry.Body, writes.Load())
			}
		})
	}

	for _, tc := range []struct {
		name string
		err  error
	}{
		{name: "managed-uncertain-with-cancel", err: errors.Join(errAgentInputUnknown, ptyd.ErrNoAnswer, context.Canceled)},
		{name: "unmanaged-maybe-sent-with-cancel", err: errors.Join(markMaybeSent(ptyd.ErrNoAnswer), context.Canceled)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _, term := managedInputFixture(t)
			s.attempts = newAttemptCache()
			s.PTY = fakePTYWithHello(t, func() *ptyd.Response {
				return &ptyd.Response{OK: true, Version: ptyd.Version}
			}, func(req ptyd.Request) ptyd.Response {
				switch req.Op {
				case "get":
					return ptyd.Response{OK: true, Terminal: &term}
				case "screen":
					return ptyd.Response{OK: true, Screen: &dialogScreen}
				default:
					return ptyd.Response{OK: true}
				}
			})

			reqCtx, cancel := context.WithCancel(t.Context())
			defer cancel()

			origInput := interruptInput
			t.Cleanup(func() { interruptInput = origInput })
			var calls atomic.Int32
			interruptInput = func(_ *Server, _ context.Context, _ ptyd.Info, _ []byte, _ func() error) error {
				calls.Add(1)
				cancel()
				return tc.err
			}

			mux := http.NewServeMux()
			s.registerTerminalRoutes(mux)
			attempt := "cancel-uncertain-" + tc.name
			first := boundaryRequest(mux, http.MethodPost, "/api/terminals/"+term.ID+"/cancel-dialog", map[string]any{}, attempt, withSourceContext(reqCtx))
			if first.Code != http.StatusConflict {
				t.Fatalf("first = %d %s, want 409", first.Code, first.Body)
			}
			assertNotSent(t, first, false)
			var resp map[string]any
			if err := json.Unmarshal(first.Body.Bytes(), &resp); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if resp["code"] != "guard" {
				t.Fatalf("code = %v, want guard (%s)", resp["code"], first.Body)
			}

			replay := boundaryRequest(mux, http.MethodPost, "/api/terminals/"+term.ID+"/cancel-dialog", map[string]any{}, attempt)
			if replay.Code != first.Code || replay.Body.String() != first.Body.String() ||
				replay.Header().Get("X-Loom-Duplicate") != "1" || calls.Load() != 1 {
				t.Fatalf("replay = %d %s dup=%q calls=%d, want duplicate replay of %d %s",
					replay.Code, replay.Body, replay.Header().Get("X-Loom-Duplicate"), calls.Load(), first.Code, first.Body)
			}
		})
	}

	for _, stage := range []string{"pty-get", "screen", "hello"} {
		t.Run("prewrite-cancel-"+stage, func(t *testing.T) {
			s, _, term := managedInputFixture(t)
			s.attempts = newAttemptCache()
			reqCtx, cancel := context.WithCancel(t.Context())
			defer cancel()

			var armed, canceled atomic.Bool
			var writes atomic.Int32
			s.PTY = fakePTYWithHello(t, func() *ptyd.Response {
				if stage == "pty-get" && canceled.CompareAndSwap(false, true) {
					cancel()
				}
				if stage == "hello" && armed.Load() && canceled.CompareAndSwap(false, true) {
					cancel()
				}
				return &ptyd.Response{OK: true, Version: ptyd.Version}
			}, func(req ptyd.Request) ptyd.Response {
				switch req.Op {
				case "get":
					return ptyd.Response{OK: true, Terminal: &term}
				case "screen":
					if stage == "screen" && canceled.CompareAndSwap(false, true) {
						cancel()
						return ptyd.Response{OK: false, Error: "context canceled"}
					}
					armed.Store(true)
					return ptyd.Response{OK: true, Screen: &dialogScreen}
				case "input-agent":
					writes.Add(1)
					return ptyd.Response{OK: true}
				default:
					return ptyd.Response{OK: true}
				}
			})

			mux := http.NewServeMux()
			s.registerTerminalRoutes(mux)
			w := boundaryRequest(mux, http.MethodPost, "/api/terminals/"+term.ID+"/cancel-dialog", map[string]any{}, "", withSourceContext(reqCtx))
			if w.Body.Len() != 0 || writes.Load() != 0 {
				t.Fatalf("canceled (%s) = %d %q writes=%d, want empty body & 0 writes", stage, w.Code, w.Body.String(), writes.Load())
			}
		})
	}
}

func TestInterruptTerminalRefusalsTerminalExitedUncertainAndCancel(t *testing.T) {
	rawPost := func(h http.Handler, path, rawBody string, ctx context.Context) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(rawBody))
		if ctx != nil {
			req = req.WithContext(ctx)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}

	unmanagedFixture := func(t *testing.T) (*Server, ptyd.Info, terminalAgentIdentity) {
		t.Helper()
		s, _, term := managedInputFixture(t)
		s.attempts = newAttemptCache()
		term.Agent = nil
		term.PID = os.Getpid()
		target := stubManualModel(t)
		return s, term, target
	}

	t.Run("prewrite-decode-target-unsupported-engine-and-pty-get", func(t *testing.T) {
		s, term, target := unmanagedFixture(t)
		var ptyCalls atomic.Int32
		s.PTY = fakePTYWithHello(t, func() *ptyd.Response {
			return &ptyd.Response{OK: true, Version: ptyd.Version}
		}, func(req ptyd.Request) ptyd.Response {
			ptyCalls.Add(1)
			return ptyd.Response{OK: false, Error: "terminal not found"}
		})
		mux := http.NewServeMux()
		s.registerTerminalRoutes(mux)

		// Malformed JSON -> 400 + notSent:true.
		w := rawPost(mux, "/api/terminals/"+term.ID+"/interrupt", "{bad", nil)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("bad json = %d %s, want 400", w.Code, w.Body)
		}
		assertNotSent(t, w, true)

		// Managed target -> 400 + notSent:true.
		managedTarget := target
		managedTarget.Run = "run-123"
		w = boundaryRequest(mux, http.MethodPost, "/api/terminals/"+term.ID+"/interrupt", map[string]any{"target": managedTarget}, "")
		if w.Code != http.StatusBadRequest {
			t.Fatalf("managed target = %d %s, want 400", w.Code, w.Body)
		}
		assertNotSent(t, w, true)

		// Unsupported engine -> 409 + notSent:true, without hitting ptyd.
		unsupported := target
		unsupported.Engine = "other"
		w = boundaryRequest(mux, http.MethodPost, "/api/terminals/"+term.ID+"/interrupt", map[string]any{"target": unsupported}, "")
		if w.Code != http.StatusConflict {
			t.Fatalf("unsupported engine = %d %s, want 409", w.Code, w.Body)
		}
		assertNotSent(t, w, true)
		if ptyCalls.Load() != 0 {
			t.Fatalf("unsupported engine made %d pty calls, want 0", ptyCalls.Load())
		}

		// PTY.GetContext terminal_not_found -> 404 + notSent:true.
		w = boundaryRequest(mux, http.MethodPost, "/api/terminals/"+term.ID+"/interrupt", map[string]any{"target": target}, "")
		if w.Code != http.StatusNotFound {
			t.Fatalf("missing terminal = %d %s, want 404", w.Code, w.Body)
		}
		assertNotSent(t, w, true)
	})

	for _, tc := range []struct {
		name       string
		ptyErr     string
		wantStatus int
		wantCode   string
		wantMsg    string
		wantDetail string
	}{
		{
			name:       "terminal-exited",
			ptyErr:     "terminal has exited",
			wantStatus: http.StatusConflict,
			wantCode:   "terminal_exited",
			wantMsg:    "终端已退出",
			wantDetail: "terminal has exited",
		},
		{
			name:       "terminal-not-found",
			ptyErr:     "terminal not found",
			wantStatus: http.StatusNotFound,
			wantCode:   "terminal_not_found",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			oldWait := interruptWait
			interruptWait = 10 * time.Millisecond
			t.Cleanup(func() { interruptWait = oldWait })

			s, term, target := unmanagedFixture(t)
			var failOnce atomic.Bool
			failOnce.Store(true)
			var writes atomic.Int32
			stubScreen(t, busyScreen, nil)
			resumeScreen = func(*Server, string) (ptyd.Screen, error) {
				if writes.Load() > 0 {
					return idleScreen, nil
				}
				return busyScreen, nil
			}
			s.PTY = fakePTYWithHello(t, func() *ptyd.Response {
				return &ptyd.Response{OK: true, Version: ptyd.Version}
			}, func(req ptyd.Request) ptyd.Response {
				switch req.Op {
				case "get":
					return ptyd.Response{OK: true, Terminal: &term}
				case "input":
					if failOnce.Swap(false) {
						return ptyd.Response{OK: false, Error: tc.ptyErr}
					}
					writes.Add(1)
					return ptyd.Response{OK: true}
				default:
					return ptyd.Response{OK: true}
				}
			})

			mux := http.NewServeMux()
			s.registerTerminalRoutes(mux)
			first := boundaryRequest(mux, http.MethodPost, "/api/terminals/"+term.ID+"/interrupt", map[string]any{"target": target}, "")
			if first.Code != tc.wantStatus {
				t.Fatalf("first = %d %s, want %d", first.Code, first.Body, tc.wantStatus)
			}
			assertNotSent(t, first, true)
			var resp map[string]any
			if err := json.Unmarshal(first.Body.Bytes(), &resp); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if tc.wantCode != "" && resp["code"] != tc.wantCode {
				t.Fatalf("code = %v, want %q (%s)", resp["code"], tc.wantCode, first.Body)
			}
			if tc.wantMsg != "" && !strings.Contains(first.Body.String(), tc.wantMsg) {
				t.Fatalf("body = %s, want localized %q", first.Body, tc.wantMsg)
			}
			if tc.wantDetail != "" && resp["detail"] != tc.wantDetail {
				t.Fatalf("detail = %v, want %q (%s)", resp["detail"], tc.wantDetail, first.Body)
			}

			retry := boundaryRequest(mux, http.MethodPost, "/api/terminals/"+term.ID+"/interrupt", map[string]any{"target": target}, "")
			if retry.Code != http.StatusOK || writes.Load() != 1 {
				t.Fatalf("retry = %d %s writes=%d, want 200 with 1 write", retry.Code, retry.Body, writes.Load())
			}
		})
	}

	t.Run("uncertain-write-with-cancel-returns-409-guard-without-notsent", func(t *testing.T) {
		s, term, target := unmanagedFixture(t)
		s.PTY = fakePTYWithHello(t, func() *ptyd.Response {
			return &ptyd.Response{OK: true, Version: ptyd.Version}
		}, func(req ptyd.Request) ptyd.Response {
			return ptyd.Response{OK: true, Terminal: &term}
		})
		reqCtx, cancel := context.WithCancel(t.Context())
		defer cancel()

		origInput := interruptInput
		t.Cleanup(func() { interruptInput = origInput })
		var calls atomic.Int32
		interruptInput = func(_ *Server, _ context.Context, _ ptyd.Info, _ []byte, _ func() error) error {
			calls.Add(1)
			cancel()
			return errors.Join(markMaybeSent(ptyd.ErrNoAnswer), context.Canceled)
		}

		mux := http.NewServeMux()
		s.registerTerminalRoutes(mux)
		attempt := "term-int-uncertain"
		first := boundaryRequest(mux, http.MethodPost, "/api/terminals/"+term.ID+"/interrupt", map[string]any{"target": target}, attempt, withSourceContext(reqCtx))
		if first.Code != http.StatusConflict {
			t.Fatalf("first = %d %s, want 409", first.Code, first.Body)
		}
		assertNotSent(t, first, false)
		var resp map[string]any
		if err := json.Unmarshal(first.Body.Bytes(), &resp); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if resp["code"] != "guard" {
			t.Fatalf("code = %v, want guard (%s)", resp["code"], first.Body)
		}

		replay := boundaryRequest(mux, http.MethodPost, "/api/terminals/"+term.ID+"/interrupt", map[string]any{"target": target}, attempt)
		if replay.Code != first.Code || replay.Body.String() != first.Body.String() ||
			replay.Header().Get("X-Loom-Duplicate") != "1" || calls.Load() != 1 {
			t.Fatalf("replay = %d %s dup=%q calls=%d, want duplicate replay of %d %s",
				replay.Code, replay.Body, replay.Header().Get("X-Loom-Duplicate"), calls.Load(), first.Code, first.Body)
		}
	})

	for _, stage := range []string{"pty-get", "chat-check", "hello"} {
		t.Run("prewrite-cancel-"+stage, func(t *testing.T) {
			s, term, target := unmanagedFixture(t)
			reqCtx, cancel := context.WithCancel(t.Context())
			defer cancel()

			var armed, canceled atomic.Bool
			var writes atomic.Int32
			stubScreen(t, busyScreen, nil)
			s.PTY = fakePTYWithHello(t, func() *ptyd.Response {
				if stage == "pty-get" && canceled.CompareAndSwap(false, true) {
					cancel()
				}
				if stage == "hello" && armed.Load() && canceled.CompareAndSwap(false, true) {
					cancel()
				}
				return &ptyd.Response{OK: true, Version: ptyd.Version}
			}, func(req ptyd.Request) ptyd.Response {
				switch req.Op {
				case "get":
					if stage == "chat-check" && canceled.CompareAndSwap(false, true) {
						cancel()
					}
					armed.Store(true)
					return ptyd.Response{OK: true, Terminal: &term}
				case "input":
					writes.Add(1)
					return ptyd.Response{OK: true}
				default:
					return ptyd.Response{OK: true}
				}
			})

			mux := http.NewServeMux()
			s.registerTerminalRoutes(mux)
			w := boundaryRequest(mux, http.MethodPost, "/api/terminals/"+term.ID+"/interrupt", map[string]any{"target": target}, "", withSourceContext(reqCtx))
			if w.Body.Len() != 0 || writes.Load() != 0 {
				t.Fatalf("canceled (%s) = %d %q writes=%d, want empty body & 0 writes", stage, w.Code, w.Body.String(), writes.Load())
			}
		})
	}
}

func TestModelSwitchPreWriteRefusalsNotSentAndTerminalModelCancel(t *testing.T) {
	rawPost := func(h http.Handler, path, rawBody, attempt string, ctx context.Context) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(rawBody))
		if attempt != "" {
			req.Header.Set("X-Loom-Attempt", attempt)
		}
		if ctx != nil {
			req = req.WithContext(ctx)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}

	assertNoRetainedAttempts := func(t *testing.T, s *Server) {
		t.Helper()
		s.attempts.mu.Lock()
		n := len(s.attempts.m)
		s.attempts.mu.Unlock()
		if n != 0 {
			t.Fatalf("retained %d attempt entries after pre-write refusal/cancel, want 0", n)
		}
	}

	t.Run("agent-model-prewrite-refusals-emit-notsent-and-stay-retryable", func(t *testing.T) {
		s, m, _ := managedInputFixture(t)
		s.attempts = newAttemptCache()

		// Add a non-claude (codex) managed run to test Engine != "claude".
		codexRun := model.Manifest{
			ID: store.NewID(), LaunchID: store.NewID(), CWD: m.CWD, NativeHome: m.NativeHome,
			WorkspaceID: m.WorkspaceID, RootSessionID: "root-codex",
			Profile: model.Profile{Name: "Codex", Engine: "codex", Command: "codex"},
		}
		if err := store.Create(codexRun); err != nil {
			t.Fatal(err)
		}

		mux := http.NewServeMux()
		mux.HandleFunc("POST /api/agents/{run}/model", s.idempotent(s.agentModel))

		// 1. Malformed JSON -> 400 + notSent:true.
		w := rawPost(mux, "/api/agents/"+m.ID+"/model", "{bad", "am-bad-json", nil)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("bad json = %d %s, want 400", w.Code, w.Body)
		}
		assertNotSent(t, w, true)
		assertNoRetainedAttempts(t, s)

		// 2. Empty/invalid model ID -> 400 + notSent:true.
		w = boundaryRequest(mux, http.MethodPost, "/api/agents/"+m.ID+"/model", map[string]any{"model": "   "}, "am-bad-model")
		if w.Code != http.StatusBadRequest {
			t.Fatalf("bad model = %d %s, want 400", w.Code, w.Body)
		}
		assertNotSent(t, w, true)
		assertNoRetainedAttempts(t, s)

		// 3. Invalid target -> 400 + notSent:true.
		w = boundaryRequest(mux, http.MethodPost, "/api/agents/"+m.ID+"/model", map[string]any{
			"model":  "claude-sonnet-4-5",
			"target": map[string]any{"engine": "claude"},
		}, "am-bad-target")
		if w.Code != http.StatusBadRequest {
			t.Fatalf("bad target = %d %s, want 400", w.Code, w.Body)
		}
		assertNotSent(t, w, true)
		assertNoRetainedAttempts(t, s)

		// 4. Unknown run -> 404 + notSent:true.
		w = boundaryRequest(mux, http.MethodPost, "/api/agents/nonexistent-run/model", map[string]any{"model": "claude-sonnet-4-5"}, "am-unknown-run")
		if w.Code != http.StatusNotFound {
			t.Fatalf("unknown run = %d %s, want 404", w.Code, w.Body)
		}
		assertNotSent(t, w, true)
		assertNoRetainedAttempts(t, s)

		// 5. Non-claude engine -> 400 + notSent:true.
		w = boundaryRequest(mux, http.MethodPost, "/api/agents/"+codexRun.ID+"/model", map[string]any{"model": "claude-sonnet-4-5"}, "am-non-claude")
		if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "/model") {
			t.Fatalf("non-claude = %d %s, want 400 /model refusal", w.Code, w.Body)
		}
		assertNotSent(t, w, true)
		assertNoRetainedAttempts(t, s)

		// Retrying the same X-Loom-Attempt must NOT replay a cached duplicate.
		retry := boundaryRequest(mux, http.MethodPost, "/api/agents/"+codexRun.ID+"/model", map[string]any{"model": "claude-sonnet-4-5"}, "am-non-claude")
		if retry.Code != http.StatusBadRequest || retry.Header().Get("X-Loom-Duplicate") != "" {
			t.Fatalf("retry = %d dup=%q, want fresh 400 without duplicate header", retry.Code, retry.Header().Get("X-Loom-Duplicate"))
		}
		assertNotSent(t, retry, true)
	})

	t.Run("terminal-model-prewrite-refusals-emit-notsent-and-stay-retryable", func(t *testing.T) {
		s, _, term := managedInputFixture(t)
		s.attempts = newAttemptCache()
		unmanagedTerm := ptyd.Info{ID: "term-unmanaged-model", Alive: true, PID: os.Getpid()}
		validUnmanaged := terminalAgentIdentity{
			Engine:  "claude",
			PID:     42,
			Start:   "42:100",
			Started: time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC),
			Session: "s1",
		}
		validCodex := validUnmanaged
		validCodex.Engine = "codex"

		var getErr atomic.Value
		getErr.Store("")
		s.PTY = fakePTYWithHello(t, func() *ptyd.Response {
			return &ptyd.Response{OK: true, Version: ptyd.Version}
		}, func(req ptyd.Request) ptyd.Response {
			if req.Op == "get" {
				if msg := getErr.Load().(string); msg != "" {
					return ptyd.Response{OK: false, Error: msg}
				}
				return ptyd.Response{OK: true, Terminal: &unmanagedTerm}
			}
			return ptyd.Response{OK: true}
		})

		mux := http.NewServeMux()
		s.registerTerminalRoutes(mux)

		// 1. Malformed JSON -> 400 + notSent:true.
		w := rawPost(mux, "/api/terminals/"+term.ID+"/model", "{bad", "tm-bad-json-1", nil)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("bad json = %d %s, want 400", w.Code, w.Body)
		}
		assertNotSent(t, w, true)
		assertNoRetainedAttempts(t, s)

		// 2. Invalid model ID -> 400 + notSent:true.
		w = boundaryRequest(mux, http.MethodPost, "/api/terminals/"+term.ID+"/model", map[string]any{"model": ""}, "tm-bad-model-1")
		if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "模型名") {
			t.Fatalf("bad model = %d %s, want 400 model error", w.Code, w.Body)
		}
		assertNotSent(t, w, true)
		assertNoRetainedAttempts(t, s)

		// 3. Invalid target -> 400 + notSent:true.
		w = boundaryRequest(mux, http.MethodPost, "/api/terminals/"+term.ID+"/model", map[string]any{
			"model":  "claude-sonnet-4-5",
			"target": map[string]any{"engine": "claude"},
		}, "tm-bad-target-1")
		if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "会话身份") {
			t.Fatalf("bad target = %d %s, want 400 target error", w.Code, w.Body)
		}
		assertNotSent(t, w, true)
		assertNoRetainedAttempts(t, s)

		// 4. PTY.GetContext terminal_not_found -> 404 + code + notSent:true.
		getErr.Store("terminal not found")
		w = boundaryRequest(mux, http.MethodPost, "/api/terminals/"+unmanagedTerm.ID+"/model", map[string]any{
			"model":  "claude-sonnet-4-5",
			"target": validUnmanaged,
		}, "tm-pty-get-404")
		if w.Code != http.StatusNotFound {
			t.Fatalf("pty get 404 = %d %s, want 404", w.Code, w.Body)
		}
		assertNotSent(t, w, true)
		var resp map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if resp["code"] != "terminal_not_found" {
			t.Fatalf("code = %v, want terminal_not_found", resp["code"])
		}
		assertNoRetainedAttempts(t, s)

		// 5. Missing/managed target on unmanaged terminal -> 400 + notSent:true.
		getErr.Store("")
		w = boundaryRequest(mux, http.MethodPost, "/api/terminals/"+unmanagedTerm.ID+"/model", map[string]any{
			"model": "claude-sonnet-4-5",
		}, "tm-no-target-1")
		if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "手动启动会话") {
			t.Fatalf("missing unmanaged target = %d %s, want 400", w.Code, w.Body)
		}
		assertNotSent(t, w, true)
		assertNoRetainedAttempts(t, s)

		w = boundaryRequest(mux, http.MethodPost, "/api/terminals/"+unmanagedTerm.ID+"/model", map[string]any{
			"model":  "claude-sonnet-4-5",
			"target": terminalAgentIdentity{Run: "run-1", Engine: "claude", Session: "s1"},
		}, "tm-managed-target")
		if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "手动启动会话") {
			t.Fatalf("managed target on unmanaged = %d %s, want 400", w.Code, w.Body)
		}
		assertNotSent(t, w, true)
		assertNoRetainedAttempts(t, s)

		// 6. Non-claude unmanaged target -> 400 + notSent:true.
		w = boundaryRequest(mux, http.MethodPost, "/api/terminals/"+unmanagedTerm.ID+"/model", map[string]any{
			"model":  "claude-sonnet-4-5",
			"target": validCodex,
		}, "tm-codex-target")
		if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "/model") {
			t.Fatalf("non-claude unmanaged = %d %s, want 400 /model refusal", w.Code, w.Body)
		}
		assertNotSent(t, w, true)
		assertNoRetainedAttempts(t, s)

		// 7. PTY.GetContext ptyd unavailable -> 503 + notSent:true.
		s.PTY = &ptyd.Client{Socket: t.TempDir() + "/missing.sock"}
		w = boundaryRequest(mux, http.MethodPost, "/api/terminals/"+unmanagedTerm.ID+"/model", map[string]any{
			"model":  "claude-sonnet-4-5",
			"target": validUnmanaged,
		}, "tm-pty-unavail-503")
		if w.Code != http.StatusServiceUnavailable {
			t.Fatalf("ptyd unavailable = %d %s, want 503", w.Code, w.Body)
		}
		assertNotSent(t, w, true)
		assertNoRetainedAttempts(t, s)
	})

	t.Run("terminal-model-canceled-during-pty-get-aborts-cleanly-and-stays-retryable", func(t *testing.T) {
		s, _, term := managedInputFixture(t)
		s.attempts = newAttemptCache()
		reqCtx, cancel := context.WithCancel(t.Context())
		defer cancel()

		validUnmanaged := terminalAgentIdentity{
			Engine:  "claude",
			PID:     42,
			Start:   "42:100",
			Started: time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC),
			Session: "s1",
		}

		var canceled atomic.Bool
		var writes atomic.Int32
		s.PTY = fakePTYWithHello(t, func() *ptyd.Response {
			if canceled.CompareAndSwap(false, true) {
				cancel()
			}
			return &ptyd.Response{OK: true, Version: ptyd.Version}
		}, func(req ptyd.Request) ptyd.Response {
			switch req.Op {
			case "get":
				return ptyd.Response{OK: false, Error: "terminal not found"}
			case "input", "input-agent":
				writes.Add(1)
				return ptyd.Response{OK: true}
			default:
				return ptyd.Response{OK: true}
			}
		})

		mux := http.NewServeMux()
		s.registerTerminalRoutes(mux)
		attempt := "tm-cancel-get-1"
		first := boundaryRequest(mux, http.MethodPost, "/api/terminals/"+term.ID+"/model", map[string]any{
			"model":  "claude-sonnet-4-5",
			"target": validUnmanaged,
		}, attempt, withSourceContext(reqCtx))
		if first.Body.Len() != 0 || writes.Load() != 0 {
			t.Fatalf("canceled terminalModel = %d %q writes=%d, want empty body & 0 writes", first.Code, first.Body.String(), writes.Load())
		}
		assertNoRetainedAttempts(t, s)

		// Same X-Loom-Attempt remains retryable without X-Loom-Duplicate.
		retry := boundaryRequest(mux, http.MethodPost, "/api/terminals/"+term.ID+"/model", map[string]any{
			"model":  "claude-sonnet-4-5",
			"target": validUnmanaged,
		}, attempt)
		if retry.Code != http.StatusNotFound || retry.Header().Get("X-Loom-Duplicate") != "" {
			t.Fatalf("retry after cancel = %d %s dup=%q, want fresh 404", retry.Code, retry.Body, retry.Header().Get("X-Loom-Duplicate"))
		}
		assertNotSent(t, retry, true)
	})
}

func TestTerminalCancelDialogAndInterruptIdempotentViaHandler(t *testing.T) {
	dialogScreen := ptyd.Screen{
		Lines: []string{
			" Select model",
			" ❯ 1. Sonnet",
			" Esc to cancel",
		},
		CursorX: 1,
		CursorY: 1,
	}

	withAttempt := func(id string) reqOpt {
		return func(r *http.Request) {
			if id != "" {
				r.Header.Set("X-Loom-Attempt", id)
			}
		}
	}

	assertNoRetainedAttempts := func(t *testing.T, s *Server) {
		t.Helper()
		s.attempts.mu.Lock()
		n := len(s.attempts.m)
		s.attempts.mu.Unlock()
		if n != 0 {
			t.Fatalf("retained %d attempt entries, want 0", n)
		}
	}

	type routeCase struct {
		name           string
		suffix         string
		activeScreen   ptyd.Screen
		noActionReason string
		makeBody       func(terminalAgentIdentity) map[string]any
	}

	routes := []routeCase{
		{
			name:           "cancel-dialog",
			suffix:         "/cancel-dialog",
			activeScreen:   dialogScreen,
			noActionReason: "no_dialog",
			makeBody:       func(terminalAgentIdentity) map[string]any { return map[string]any{} },
		},
		{
			name:           "interrupt",
			suffix:         "/interrupt",
			activeScreen:   busyScreen,
			noActionReason: "not_working",
			makeBody:       func(target terminalAgentIdentity) map[string]any { return map[string]any{"target": target} },
		},
	}

	setup := func(t *testing.T, rc routeCase) (
		e *env,
		path string,
		body map[string]any,
		active *atomic.Bool,
		ptyErr *atomic.Value,
		ptyCalls *atomic.Int32,
		writes *atomic.Int32,
	) {
		t.Helper()
		oldWait := interruptWait
		interruptWait = 10 * time.Millisecond
		t.Cleanup(func() { interruptWait = oldWait })

		e = newHandlerEnv(t, New)
		target := stubManualModel(t)
		term := ptyd.Info{ID: "term-" + rc.name + "-idem", Alive: true, PID: os.Getpid()}

		active = &atomic.Bool{}
		active.Store(true)
		ptyErr = &atomic.Value{}
		ptyErr.Store("")
		ptyCalls = &atomic.Int32{}
		writes = &atomic.Int32{}

		resumeScreen = func(*Server, string) (ptyd.Screen, error) {
			if active.Load() {
				return rc.activeScreen, nil
			}
			return idleScreen, nil
		}
		e.s.PTY = fakePTYWithHello(t, func() *ptyd.Response {
			return &ptyd.Response{OK: true, Version: ptyd.Version}
		}, func(req ptyd.Request) ptyd.Response {
			ptyCalls.Add(1)
			switch req.Op {
			case "get":
				return ptyd.Response{OK: true, Terminal: &term}
			case "input", "input-agent":
				if msg := ptyErr.Load().(string); msg != "" {
					return ptyd.Response{OK: false, Error: msg}
				}
				writes.Add(1)
				active.Store(false)
				return ptyd.Response{OK: true}
			default:
				return ptyd.Response{OK: true}
			}
		})

		path = "/api/terminals/" + term.ID + rc.suffix
		body = rc.makeBody(target)
		return e, path, body, active, ptyErr, ptyCalls, writes
	}

	for _, rc := range routes {
		t.Run(rc.name, func(t *testing.T) {
			t.Run("200-sent-true-replay", func(t *testing.T) {
				e, path, body, _, _, _, writes := setup(t, rc)
				attempt := "idem-ok-sent-" + rc.name

				first := e.do(http.MethodPost, path, body, bearer, withAttempt(attempt))
				if first.Code != http.StatusOK || !strings.Contains(first.Body.String(), `"sent":true`) {
					t.Fatalf("first = %d %s, want 200 sent:true", first.Code, first.Body)
				}
				if first.Header().Get("X-Loom-Duplicate") != "" || writes.Load() != 1 {
					t.Fatalf("first dup=%q writes=%d, want empty dup & 1 write", first.Header().Get("X-Loom-Duplicate"), writes.Load())
				}

				replay := e.do(http.MethodPost, path, body, bearer, withAttempt(attempt))
				if replay.Code != first.Code || replay.Body.String() != first.Body.String() ||
					replay.Header().Get("X-Loom-Duplicate") != "1" || writes.Load() != 1 {
					t.Fatalf("replay = %d %s dup=%q writes=%d, want cached %d %s dup=1 writes=1",
						replay.Code, replay.Body, replay.Header().Get("X-Loom-Duplicate"), writes.Load(), first.Code, first.Body)
				}
			})

			t.Run("200-sent-false-replay", func(t *testing.T) {
				e, path, body, active, _, _, writes := setup(t, rc)
				active.Store(false)
				attempt := "idem-ok-noop-" + rc.name

				first := e.do(http.MethodPost, path, body, bearer, withAttempt(attempt))
				if first.Code != http.StatusOK || !strings.Contains(first.Body.String(), `"sent":false`) ||
					!strings.Contains(first.Body.String(), rc.noActionReason) || writes.Load() != 0 {
					t.Fatalf("first = %d %s writes=%d, want 200 sent:false (%s) & 0 writes",
						first.Code, first.Body, writes.Load(), rc.noActionReason)
				}

				// Even if the screen becomes active afterwards, replaying the same
				// attempt returns the cached 200 response without writing to the PTY.
				active.Store(true)
				replay := e.do(http.MethodPost, path, body, bearer, withAttempt(attempt))
				if replay.Code != first.Code || replay.Body.String() != first.Body.String() ||
					replay.Header().Get("X-Loom-Duplicate") != "1" || writes.Load() != 0 {
					t.Fatalf("replay = %d %s dup=%q writes=%d, want cached %d %s dup=1 writes=0",
						replay.Code, replay.Body, replay.Header().Get("X-Loom-Duplicate"), writes.Load(), first.Code, first.Body)
				}
			})

			t.Run("uncertain-write-409-guard-replay", func(t *testing.T) {
				e, path, body, _, _, _, _ := setup(t, rc)
				reqCtx, cancel := context.WithCancel(t.Context())
				defer cancel()

				origInput := interruptInput
				t.Cleanup(func() { interruptInput = origInput })
				var calls atomic.Int32
				interruptInput = func(_ *Server, _ context.Context, _ ptyd.Info, _ []byte, _ func() error) error {
					calls.Add(1)
					cancel()
					return errors.Join(markMaybeSent(ptyd.ErrNoAnswer), context.Canceled)
				}

				attempt := "idem-guard-409-" + rc.name
				first := e.do(http.MethodPost, path, body, bearer, withAttempt(attempt), withSourceContext(reqCtx))
				if first.Code != http.StatusConflict {
					t.Fatalf("first = %d %s, want 409", first.Code, first.Body)
				}
				assertNotSent(t, first, false)
				var resp map[string]any
				if err := json.Unmarshal(first.Body.Bytes(), &resp); err != nil {
					t.Fatalf("unmarshal: %v", err)
				}
				if resp["code"] != "guard" {
					t.Fatalf("code = %v, want guard (%s)", resp["code"], first.Body)
				}

				replay := e.do(http.MethodPost, path, body, bearer, withAttempt(attempt))
				if replay.Code != first.Code || replay.Body.String() != first.Body.String() ||
					replay.Header().Get("X-Loom-Duplicate") != "1" || calls.Load() != 1 {
					t.Fatalf("replay = %d %s dup=%q calls=%d, want cached %d %s dup=1 calls=1",
						replay.Code, replay.Body, replay.Header().Get("X-Loom-Duplicate"), calls.Load(), first.Code, first.Body)
				}
			})

			t.Run("prewrite-refusal-retryable", func(t *testing.T) {
				e, path, body, _, ptyErr, _, writes := setup(t, rc)
				ptyErr.Store("terminal has exited")
				attempt := "idem-refusal-" + rc.name

				first := e.do(http.MethodPost, path, body, bearer, withAttempt(attempt))
				if first.Code != http.StatusConflict || writes.Load() != 0 {
					t.Fatalf("first = %d %s writes=%d, want 409 & 0 writes", first.Code, first.Body, writes.Load())
				}
				assertNotSent(t, first, true)
				assertNoRetainedAttempts(t, e.s)

				// Precondition clears: retrying with the same X-Loom-Attempt executes cleanly.
				ptyErr.Store("")
				retry := e.do(http.MethodPost, path, body, bearer, withAttempt(attempt))
				if retry.Code != http.StatusOK || retry.Header().Get("X-Loom-Duplicate") != "" ||
					!strings.Contains(retry.Body.String(), `"sent":true`) || writes.Load() != 1 {
					t.Fatalf("retry = %d %s dup=%q writes=%d, want fresh 200 sent:true & 1 write",
						retry.Code, retry.Body, retry.Header().Get("X-Loom-Duplicate"), writes.Load())
				}

				// Replaying after the successful retry returns the cached 200 response.
				replay := e.do(http.MethodPost, path, body, bearer, withAttempt(attempt))
				if replay.Code != retry.Code || replay.Body.String() != retry.Body.String() ||
					replay.Header().Get("X-Loom-Duplicate") != "1" || writes.Load() != 1 {
					t.Fatalf("replay = %d %s dup=%q writes=%d, want duplicate 200 & 1 write",
						replay.Code, replay.Body, replay.Header().Get("X-Loom-Duplicate"), writes.Load())
				}
			})

			t.Run("prewrite-cancel-retryable", func(t *testing.T) {
				e, path, body, _, _, _, writes := setup(t, rc)
				term := ptyd.Info{ID: "term-" + rc.name + "-idem", Alive: true, PID: os.Getpid()}
				reqCtx, cancel := context.WithCancel(t.Context())
				defer cancel()

				var cancelOnce atomic.Bool
				cancelOnce.Store(true)
				e.s.PTY = fakePTYWithHello(t, func() *ptyd.Response {
					if cancelOnce.Swap(false) {
						cancel()
					}
					return &ptyd.Response{OK: true, Version: ptyd.Version}
				}, func(req ptyd.Request) ptyd.Response {
					switch req.Op {
					case "get":
						return ptyd.Response{OK: true, Terminal: &term}
					case "input", "input-agent":
						writes.Add(1)
						return ptyd.Response{OK: true}
					default:
						return ptyd.Response{OK: true}
					}
				})

				attempt := "idem-cancel-" + rc.name
				first := e.do(http.MethodPost, path, body, bearer, withAttempt(attempt), withSourceContext(reqCtx))
				if first.Body.Len() != 0 || writes.Load() != 0 {
					t.Fatalf("canceled = %d %q writes=%d, want empty body & 0 writes", first.Code, first.Body.String(), writes.Load())
				}
				assertNoRetainedAttempts(t, e.s)

				retry := e.do(http.MethodPost, path, body, bearer, withAttempt(attempt))
				if retry.Code != http.StatusOK || retry.Header().Get("X-Loom-Duplicate") != "" ||
					!strings.Contains(retry.Body.String(), `"sent":true`) || writes.Load() != 1 {
					t.Fatalf("retry after cancel = %d %s dup=%q writes=%d, want fresh 200 & 1 write",
						retry.Code, retry.Body, retry.Header().Get("X-Loom-Duplicate"), writes.Load())
				}
			})

			t.Run("invalid-attempt-header", func(t *testing.T) {
				e, path, body, _, _, ptyCalls, writes := setup(t, rc)
				w := e.do(http.MethodPost, path, body, bearer, withAttempt("bad!"))
				if w.Code != http.StatusBadRequest || ptyCalls.Load() != 0 || writes.Load() != 0 {
					t.Fatalf("invalid attempt = %d %s ptyCalls=%d writes=%d, want 400 & 0 calls",
						w.Code, w.Body, ptyCalls.Load(), writes.Load())
				}
				assertNotSent(t, w, true)
				assertNoRetainedAttempts(t, e.s)
			})

			t.Run("missing-attempt-header-passes-through", func(t *testing.T) {
				e, path, body, active, _, _, writes := setup(t, rc)
				first := e.do(http.MethodPost, path, body, bearer)
				if first.Code != http.StatusOK || first.Header().Get("X-Loom-Duplicate") != "" || writes.Load() != 1 {
					t.Fatalf("first = %d %s dup=%q writes=%d, want 200 & 1 write",
						first.Code, first.Body, first.Header().Get("X-Loom-Duplicate"), writes.Load())
				}
				active.Store(true)
				second := e.do(http.MethodPost, path, body, bearer)
				if second.Code != http.StatusOK || second.Header().Get("X-Loom-Duplicate") != "" || writes.Load() != 2 {
					t.Fatalf("second = %d %s dup=%q writes=%d, want 200 & 2 writes",
						second.Code, second.Body, second.Header().Get("X-Loom-Duplicate"), writes.Load())
				}
				assertNoRetainedAttempts(t, e.s)
			})
		})
	}
}
