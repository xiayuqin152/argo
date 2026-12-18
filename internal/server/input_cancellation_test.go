package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
)

func TestTerminalCanceledPasteReplaysConflict(t *testing.T) {
	s := &Server{ctx: t.Context(), attempts: newAttemptCache()}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	// The duplicate calls expire under the cache mutex. Release the paste
	// only once that request is looking up the in-flight attempt.
	s.attempts.now = func() time.Time {
		if len(s.attempts.m) != 0 {
			cancel()
		}
		return time.Now()
	}
	pasted := make(chan struct{})
	var inputs atomic.Int32
	s.PTY = fakePTYForSubmitTest(t, func(req ptyd.Request) ptyd.Response {
		if req.Op == "input" && inputs.Add(1) == 1 {
			close(pasted)
			<-ctx.Done()
		}
		return ptyd.Response{OK: true, Terminal: &ptyd.Info{ID: req.ID, Alive: true}}
	})
	mux := http.NewServeMux()
	s.registerTerminalRoutes(mux)
	post := func(ctx context.Context) *httptest.ResponseRecorder {
		return boundaryRequest(mux, "POST", "/api/terminals/t/input", map[string]any{"data": "one", "submit": true}, "same-attempt", withSourceContext(ctx))
	}
	first := make(chan *httptest.ResponseRecorder, 1)
	go func() { first <- post(ctx) }()
	select {
	case <-pasted:
	case w := <-first:
		t.Fatalf("no paste: %d %s", w.Code, w.Body)
	}
	waiter, leader := post(t.Context()), <-first
	if ctx.Err() != context.Canceled || leader.Code != http.StatusConflict {
		t.Fatalf("first attempt = %d %s, err = %v", leader.Code, leader.Body, ctx.Err())
	}
	assertNotSent(t, leader, false)
	for _, w := range []*httptest.ResponseRecorder{waiter, post(t.Context())} {
		if w.Code != http.StatusConflict || w.Header().Get("X-Loom-Duplicate") != "1" ||
			w.Body.String() != leader.Body.String() || !strings.Contains(w.Body.String(), "终端") || inputs.Load() != 1 {
			t.Fatalf("replay = %d %s, inputs = %d", w.Code, w.Body, inputs.Load())
		}
	}
}

func TestTerminalAttemptAfterWriteError(t *testing.T) {
	for _, tc := range []struct {
		name, stage, reply string
		retry              bool
	}{
		{"unconfirmed", "input", "fixture: partial write", false},
		{"refused", "input", "terminal has exited", true},
		{"hello-rejected", "hello", "fixture: handshake refused", true},
		{"hello-disconnect", "hello", "", true},
		{"enter-hello-disconnect", "after-paste", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &Server{ctx: t.Context(), attempts: newAttemptCache()}
			var hellos, count atomic.Int32
			s.PTY = fakePTYWithHello(t, func() *ptyd.Response {
				if tc.stage == "hello" && hellos.Add(1) == 1 || tc.stage == "after-paste" && count.Load() == 1 {
					if tc.reply == "" {
						return nil
					}
					return &ptyd.Response{Error: tc.reply}
				}
				return &ptyd.Response{OK: true, Version: ptyd.Version}
			}, func(req ptyd.Request) ptyd.Response {
				if req.Op == "get" && tc.stage == "after-paste" {
					return ptyd.Response{OK: true, Terminal: &ptyd.Info{ID: req.ID, Alive: true}}
				}
				if req.Op != "input" || string(req.Data) != "one" {
					t.Errorf("unexpected PTY operation %q %q", req.Op, req.Data)
				}
				if count.Add(1) == 1 && tc.stage == "input" {
					return ptyd.Response{Error: tc.reply}
				}
				return ptyd.Response{OK: true}
			})
			mux := http.NewServeMux()
			s.registerTerminalRoutes(mux)
			post := func() *httptest.ResponseRecorder {
				return boundaryRequest(mux, "POST", "/api/terminals/t/input", map[string]any{"data": "one", "submit": tc.stage == "after-paste"}, "same-attempt")
			}
			first, next := post(), post()
			if first.Code < 400 || tc.stage != "hello" && first.Code != http.StatusConflict {
				t.Fatalf("first write: %d %s", first.Code, first.Body)
			}
			assertNotSent(t, first, tc.retry)
			if tc.retry {
				wantWrites := int32(2)
				if tc.stage == "hello" {
					wantWrites = 1
				}
				if next.Code != http.StatusOK || count.Load() != wantWrites || next.Header().Get("X-Loom-Duplicate") != "" {
					t.Fatalf("retry: %d %s, writes=%d", next.Code, next.Body, count.Load())
				}
			} else if next.Code != first.Code || next.Body.String() != first.Body.String() ||
				next.Header().Get("X-Loom-Duplicate") != "1" || count.Load() != 1 {
				t.Fatalf("replay: %d %s, writes=%d", next.Code, next.Body, count.Load())
			}
		})
	}
}

func TestManagedModelConfirmationBoundToLaunch(t *testing.T) {
	stubModelCachePrompt(t)
	s, m, term := managedInputFixture(t)
	var enters atomic.Int32
	s.PTY = fakePTYForSubmitTest(t, func(req ptyd.Request) ptyd.Response {
		switch req.Op {
		case "get":
			return ptyd.Response{OK: true, Terminal: &term}
		case "input-agent":
			if req.Run != m.ID || req.Launch != m.LaunchID || string(req.Data) != "\r" {
				t.Errorf("unexpected confirmation: %+v", req)
			}
			enters.Add(1)
		default:
			t.Errorf("unexpected request: %s", req.Op)
		}
		return ptyd.Response{Error: "fixture: interrupted write"}
	})
	command := newModelSwitchTarget(managedOrigin(m), "previous", providers.RunTranscript(m))
	if _, confirmed := s.confirmClaudeModelSwitch(t.Context(), "term", command, true); confirmed || enters.Load() != 0 {
		t.Fatal("pressed Enter in a different launch")
	}
	command.launch = m.LaunchID
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/agents/run/model", nil)
	out, ok, canceled := waitClaudeModelOutput(r, func() (string, bool) { return "", false }, func(allow bool) (string, bool) {
		return s.confirmClaudeModelSwitch(ctx, "term", command, allow)
	})
	if !ok || canceled || !strings.Contains(out, "核对") || enters.Load() != 1 {
		t.Fatalf("unknown confirmation: out=%q ok=%v canceled=%v enters=%d", out, ok, canceled, enters.Load())
	}
}

func managedInputFixture(t *testing.T) (*Server, model.Manifest, ptyd.Info) {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	home := t.TempDir()
	m := model.Manifest{ID: store.NewID(), LaunchID: store.NewID(), CWD: home, NativeHome: home,
		WorkspaceID: "ws", RootSessionID: "root", Profile: model.Profile{Engine: "claude"}}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	s := agentEventStreamFixture(t)
	s.continues, s.ends, s.trust = newContinueEngine(s), newEndRecorder(s), newTrustNotices()
	s.queue = newQueueHub(s)
	t.Cleanup(s.queue.close)
	meta, err := json.Marshal(agentMeta{Run: m.ID, Launch: m.LaunchID, Engine: "claude"})
	if err != nil {
		t.Fatal(err)
	}
	term := ptyd.Info{ID: "term", WS: m.WorkspaceID, Alive: true, Agent: meta}
	return s, m, term
}

func TestGuardedInputCanceledDuringRebuild(t *testing.T) {
	s, m, _ := managedInputFixture(t)
	file := filepath.Join(m.NativeHome, "projects", "p", m.RootSessionID+".jsonl")
	put := func(text string) {
		write(t, file, `{"type":"user","timestamp":"2026-11-02T10:00:00Z","uuid":"u1","message":{"role":"user","content":"`+text+`"}}`+"\n")
	}
	put(strings.Repeat("x", 8192))
	notificationHook(t, m, "SessionStart", map[string]any{"source": "startup", "transcript_path": file})
	notificationHook(t, m, "UserPromptSubmit", nil)
	e, err := s.agents.load(m.ID)
	if err != nil {
		t.Fatal(err)
	}
	e.mu.Unlock()
	put("short")

	started, release := holdWholeLoad(t, m.ID, 0)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	guarded := func(ctx context.Context) error {
		return s.writeUnlessWaiting(ctx, m.ID, "", time.Time{}, errAgentWaiting, func() error {
			t.Error("wrote to a canceled request or an open question")
			return nil
		})
	}
	done := make(chan error, 1)
	go func() { done <- guarded(ctx) }()
	timed(t, "rebuild", time.Second, func() { <-started })
	cancel()
	timed(t, "cancel during rebuild", time.Second, func() { err = <-done })
	if err != context.Canceled {
		t.Fatalf("guard returned %v", err)
	}
	// The read belongs to the run. It must still observe a later question.
	askQuestion(t, m, "new-ask")
	release()
	if err := guarded(t.Context()); err != errAgentWaiting {
		t.Fatalf("guard after rebuild returned %v", err)
	}
}

func TestManagedModelCanceledDelivery(t *testing.T) {
	for _, stage := range []string{"list", "startup", "pasted", "unconfirmed", "rebound", "submitted", "enter-unknown"} {
		t.Run(stage, func(t *testing.T) {
			s, m, term := managedInputFixture(t)
			notificationHook(t, m, "UserPromptSubmit", map[string]any{"prompt": "fixture"})
			notificationHook(t, m, "Stop", nil)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			const command = "/model claude-sonnet-4-6"
			cancelOnEnter := stage == "submitted" || stage == "enter-unknown"
			var inputs atomic.Int32
			returned := make(chan struct{})
			if stage == "startup" {
				q, err := s.queue.get(m.ID)
				if err != nil {
					t.Fatal(err)
				}
				q.starting, q.startWaitDone = true, true
				s.queue.release(m.ID, q)
			}
			s.PTY = fakePTYForSubmitTest(t, func(req ptyd.Request) ptyd.Response {
				reply := ptyd.Response{OK: true, Terminal: &term, Terminals: []ptyd.Info{term}, Screen: &idleScreen}
				if stage == "list" && req.Op == "list" {
					cancel()
				}
				if stage == "startup" && req.Op == "screen" {
					cancel()
					select {
					case <-returned:
					case <-time.After(time.Second):
						t.Error("canceled /model still waiting for startup screen")
					}
				}
				if req.Op == "input-agent" {
					if inputs.Add(1) == 1 {
						if string(req.Data) != string(bracketedPaste(command)) {
							t.Errorf("unexpected paste %q", req.Data)
						}
						if stage == "rebound" {
							if err := store.Write(m.ID, "binding.json", providers.Binding{SessionID: "replacement"}); err != nil {
								t.Error(err)
							}
						}
						if !cancelOnEnter {
							cancel()
						}
						if stage == "unconfirmed" {
							return ptyd.Response{Error: "fixture: interrupted write"}
						}
					} else if string(req.Data) != "\r" {
						t.Errorf("unexpected follow-up %q", req.Data)
					} else if cancelOnEnter {
						cancel()
						if stage == "enter-unknown" {
							return ptyd.Response{Error: "fixture: lost Enter receipt"}
						}
					}
				}
				return reply
			})
			mux := http.NewServeMux()
			s.registerAgentRoutes(mux)
			base := "/api/agents/" + m.ID
			body := map[string]string{"model": "claude-sonnet-4-6"}
			w := boundaryRequest(mux, "POST", base+"/model", body, "", withSourceContext(ctx))
			close(returned)
			var saved runQueue
			if err := saved.load(m.ID); err != nil {
				t.Fatal(err)
			}
			if ctx.Err() != context.Canceled {
				t.Fatal("cancel point missed")
			}
			if stage == "list" || stage == "startup" {
				if inputs.Load() != 0 || len(saved.doc.Items) != 0 || len(saved.doc.Sent) != 0 {
					t.Fatalf("input before paste: %d, queue %+v", inputs.Load(), saved.doc)
				}
				return
			}
			assertNotSent(t, w, false)
			wantInputs := int32(1)
			if cancelOnEnter {
				wantInputs++
			}
			if stage != "submitted" && w.Code != http.StatusConflict || inputs.Load() != wantInputs {
				t.Fatalf("cancel = %d %s, inputs = %d", w.Code, w.Body, inputs.Load())
			}
			// A retry must not type over an earlier command or its draft.
			w = boundaryRequest(mux, "POST", base+"/model", body, "")
			if w.Code != http.StatusConflict || inputs.Load() != wantInputs {
				t.Fatalf("duplicate = %d %s, inputs = %d", w.Code, w.Body, inputs.Load())
			}
			if stage == "submitted" {
				if len(saved.doc.Items) != 0 || len(saved.doc.Sent) != 1 || saved.doc.SubmittedAt.IsZero() {
					t.Fatalf("lost submission receipt: %+v", saved.doc)
				}
				return
			}
			if stage == "unconfirmed" || stage == "rebound" || stage == "enter-unknown" {
				if len(saved.doc.Items) != 1 || saved.doc.Items[0].Text != command || saved.doc.Items[0].DeliveryUnknown == "" || saved.doc.Items[0].Pasted != nil || !saved.doc.SubmittedAt.IsZero() {
					t.Fatalf("unsafe retry receipt: %+v", saved.doc)
				}
				return
			}
			p := saved.pastedHead()
			if p == nil || p.Text != command || p.DeliveryUnknown != "" || !saved.doc.SubmittedAt.IsZero() {
				t.Fatalf("missing or incorrect paste receipt: %+v", saved.doc)
			}
			if n, err := s.queue.deliverReady(m.ID, map[string]ptyd.Info{m.ID: term}); err != nil || n != 0 || inputs.Load() != 1 {
				t.Fatalf("automatic delivery = %d, %v, inputs = %d", n, err, inputs.Load())
			}
			rule := strings.Repeat("─", 40)
			stubScreen(t, ptyd.Screen{Lines: []string{rule, "❯ " + command, rule}, CursorY: 1}, nil)
			w = boundaryRequest(mux, "POST", base+"/queue/"+p.ID+"/send", nil, "")
			if w.Code != http.StatusOK || inputs.Load() != 2 {
				t.Fatalf("manual send = %d %s, inputs = %d", w.Code, w.Body, inputs.Load())
			}
		})
	}
}

func stubManualModel(t *testing.T) terminalAgentIdentity {
	t.Helper()
	ms := providers.ManualSession{Engine: "claude", ID: "test", PID: os.Getpid(), ProcessStart: providers.ProcessStart(os.Getpid()), Transcript: filepath.Join(t.TempDir(), "test.jsonl")}
	write(t, ms.Transcript, `{"type":"user","sessionId":"test"}`+"\n")
	origin := ms.Identity()
	fg, bind := chatForegroundProcesses, unmanagedBindManualSession
	t.Cleanup(func() { chatForegroundProcesses, unmanagedBindManualSession = fg, bind })
	chatForegroundProcesses = func(int) []providers.ForegroundProcess {
		return []providers.ForegroundProcess{{Name: "claude", PID: ms.PID, Start: ms.ProcessStart}}
	}
	unmanagedBindManualSession = func(*Server, context.Context, string, []providers.ForegroundProcess, string) (providers.ManualSession, bool, bool) {
		return ms, true, false
	}
	oldLive, oldInput, oldWait := chatLiveUnmanagedIdentity, terminalInputUnmanaged, modelSwitchWait
	t.Cleanup(func() {
		chatLiveUnmanagedIdentity, terminalInputUnmanaged, modelSwitchWait = oldLive, oldInput, oldWait
	})
	modelSwitchWait = 0
	chatLiveUnmanagedIdentity = func(*Server, ptyd.Info) (string, string, string, terminalAgentIdentity, string) {
		return "claude", "claude", "Claude", origin, ms.Transcript
	}
	terminalInputUnmanaged = func(*Server, context.Context, ptyd.Info) (*terminalUnmanaged, *unmanagedNative) {
		return &terminalUnmanaged{Engine: "claude", identity: origin}, &unmanagedNative{Session: ms}
	}
	stubScreen(t, idleScreen, nil)
	return origin
}

func TestModelConfirmationCanceledDuringHello(t *testing.T) {
	stubModelCachePrompt(t)
	origin := stubManualModel(t)
	for _, mode := range []string{"manual", "managed"} {
		t.Run(mode, func(t *testing.T) {
			s := &Server{ctx: t.Context(), submitLocks: map[string]*submitLock{"term": {}}}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			info := ptyd.Info{ID: "term", Alive: true, PID: os.Getpid()}
			_, _, _, _, path := chatLiveUnmanagedIdentity(s, info)
			command := newModelSwitchTarget(origin, "", path)
			if mode == "managed" {
				_, m, managed := managedInputFixture(t)
				info = managed
				command = newModelSwitchTarget(managedOrigin(m), m.LaunchID, providers.RunTranscript(m))
			}
			returned := make(chan struct{})
			var checked atomic.Bool
			s.PTY = fakePTYWithHello(t, func() *ptyd.Response {
				if checked.Load() { // the Enter connection, after the launch check
					cancel()
					select {
					case <-returned:
					case <-time.After(time.Second):
						t.Error("canceled confirmation waited for hello")
					}
					return nil
				}
				return &ptyd.Response{OK: true, Version: ptyd.Version}
			}, func(req ptyd.Request) ptyd.Response {
				if req.Op != "get" {
					t.Errorf("unexpected confirmation input: %s", req.Op)
				}
				checked.Store(true)
				return ptyd.Response{OK: true, Terminal: &info}
			})
			msg, confirmed := s.confirmClaudeModelSwitch(ctx, "term", command, true)
			close(returned)
			if ctx.Err() == nil || confirmed || msg != "" || s.submitLocks["term"].waiters != 0 {
				t.Fatalf("cancel=%v confirmed=%v msg=%q lock=%+v", ctx.Err(), confirmed, msg, s.submitLocks["term"])
			}
		})
	}
}

func TestManualModelAttemptAfterInput(t *testing.T) {
	origin := stubManualModel(t)
	for _, tc := range []struct {
		name    string
		stop    int32
		unknown bool
		message string
	}{
		{"pasted", 1, false, "回车没有按"},
		{"paste-unknown", 1, true, "未确认"},
		{"submitted", 2, false, "已提交"},
		{"enter-unknown", 2, true, "未确认"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &Server{ctx: t.Context(), attempts: newAttemptCache()}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var writes atomic.Int32
			s.PTY = fakePTYForSubmitTest(t, func(req ptyd.Request) ptyd.Response {
				if req.Op == "input" {
					n := writes.Add(1)
					if n == 1 && string(req.Data) != string(bracketedPaste("/model sonnet")) || n == 2 && string(req.Data) != "\r" {
						t.Errorf("write %d: %q", n, req.Data)
					}
					if n == tc.stop {
						cancel()
						if tc.unknown {
							return ptyd.Response{Error: "lost write receipt"}
						}
					}
				}
				return ptyd.Response{OK: true, Terminal: &ptyd.Info{ID: req.ID, Alive: true, PID: os.Getpid()}, Screen: &idleScreen}
			})
			mux := http.NewServeMux()
			s.registerTerminalRoutes(mux)
			post := func(ctx context.Context) *httptest.ResponseRecorder {
				return boundaryRequest(mux, "POST", "/api/terminals/term/model", map[string]any{"model": "sonnet", "target": origin}, "model-attempt", withSourceContext(ctx))
			}
			first, again := post(ctx), post(t.Context())
			if first.Code != http.StatusConflict || !strings.Contains(first.Body.String(), tc.message) || again.Code != first.Code ||
				again.Body.String() != first.Body.String() || again.Header().Get("X-Loom-Duplicate") != "1" || writes.Load() != tc.stop {
				t.Fatalf("first=%d %s replay=%d %s writes=%d", first.Code, first.Body, again.Code, again.Body, writes.Load())
			}
			assertNotSent(t, again, false)
		})
	}
}

func TestManagedModelAttemptAfterInput(t *testing.T) {
	permScreen := ptyd.Screen{
		Lines: []string{
			" git status",
			"╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌",
			" Do you want to proceed?",
			" ❯ 1. Yes",
			"   2. Yes, and don't ask again for git status",
			"   3. No",
			" Esc to cancel",
		},
		CursorX: 1,
		CursorY: 3,
	}
	// A non-permission dialog (DialogShown==true, ClaudePermissionShown==false)
	// triggers errNoEnter{dialogNoEnter} after paste.
	nonPermDialog := ptyd.Screen{Lines: []string{
		"❯ ",
		"Esc to cancel",
	}}
	for _, tc := range []struct {
		name       string
		wantWrites int32
		wantStatus int
		message    string
		resume     bool
	}{
		{"pasted", 1, http.StatusConflict, "已粘贴", false},
		{"paste-unknown", 1, http.StatusConflict, "投递结果未知", false},
		{"submitted", 2, http.StatusConflict, "已提交", false},
		{"wait-canceled", 2, http.StatusConflict, "已提交", false},
		{"enter-unknown", 2, http.StatusConflict, "投递结果未知", false},
		{"no-enter", 1, http.StatusConflict, "回车没有发送", false},
		{"no-enter-canceled", 1, http.StatusConflict, "回车没有发送", false},
		{"post-ack-canceled", 2, http.StatusConflict, "未自动续跑", true},
		{"post-ack-claim-error", 2, http.StatusNotFound, "没有这个 Agent", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, m, term := managedInputFixture(t)
			s.attempts = newAttemptCache()
			transcriptPath := providers.ClaudeTranscriptPath(m.NativeHome, m.CWD, m.RootSessionID)
			write(t, transcriptPath, `{"type":"user","timestamp":"2026-11-02T10:00:00Z","uuid":"u1","message":{"role":"user","content":"fixture"}}`+"\n")
			notificationHook(t, m, "SessionStart", map[string]any{"source": "startup", "transcript_path": transcriptPath})
			notificationHook(t, m, "UserPromptSubmit", map[string]any{"prompt": "fixture"})
			notificationHook(t, m, "Stop", nil)

			oldWait, oldModelScreen, oldResumeScreen, oldResumeTerminal := modelSwitchWait, modelSwitchScreen, resumeScreen, resumeTerminal
			t.Cleanup(func() {
				modelSwitchWait, modelSwitchScreen, resumeScreen, resumeTerminal = oldWait, oldModelScreen, oldResumeScreen, oldResumeTerminal
			})
			modelSwitchWait = 5 * time.Second

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			const command = "/model claude-sonnet-4-6"
			var writes atomic.Int32

			if tc.name == "wait-canceled" {
				modelSwitchScreen = func(_ *ptyd.Client, _ context.Context, _ string) (ptyd.Screen, error) {
					cancel()
					return idleScreen, nil
				}
			}
			if tc.name == "no-enter-canceled" {
				resumeScreen = func(*Server, string) (ptyd.Screen, error) {
					if writes.Load() == 1 {
						cancel()
						return nonPermDialog, nil
					}
					return idleScreen, nil
				}
			}
			if tc.name == "post-ack-claim-error" {
				resumeTerminal = func(*Server, string) (ptyd.Info, error) {
					return ptyd.Info{}, errNoAgent
				}
			}

			var postAckLocked atomic.Bool
			var postAckDone chan struct{}
			if tc.name == "post-ack-canceled" {
				postAckDone = make(chan struct{})
				t.Cleanup(func() {
					if postAckLocked.Load() {
						<-postAckDone
					}
				})
			}

			s.PTY = fakePTYForSubmitTest(t, func(req ptyd.Request) ptyd.Response {
				screen := idleScreen
				if tc.name == "no-enter" && req.Op == "screen" && writes.Load() == 1 {
					screen = nonPermDialog
				}
				reply := ptyd.Response{OK: true, Terminal: &term, Terminals: []ptyd.Info{term}, Screen: &screen}
				if tc.name == "post-ack-canceled" && req.Op == "get" && writes.Load() == 2 && postAckLocked.CompareAndSwap(false, true) {
					unlock := s.agents.lockRun(m.ID)
					go func() {
						defer close(postAckDone)
						defer unlock()
						deadline := time.Now().Add(3 * time.Second)
						for time.Now().Before(deadline) {
							var saved runQueue
							if err := saved.load(m.ID); err == nil && saved.doc.SubmittedAt.IsZero() {
								break
							}
							time.Sleep(time.Millisecond)
						}
						cancel()
					}()
				}
				if req.Op == "input-agent" {
					n := writes.Add(1)
					if n == 1 {
						if string(req.Data) != string(bracketedPaste(command)) {
							t.Errorf("unexpected paste %q", req.Data)
						}
						switch tc.name {
						case "pasted":
							cancel()
						case "paste-unknown":
							cancel()
							return ptyd.Response{Error: "lost write receipt"}
						}
					} else if n == 2 {
						if string(req.Data) != "\r" {
							t.Errorf("unexpected enter %q", req.Data)
						}
						switch tc.name {
						case "submitted":
							cancel()
						case "enter-unknown":
							cancel()
							return ptyd.Response{Error: "lost write receipt"}
						case "post-ack-canceled", "post-ack-claim-error":
							ts := time.Now().UTC().Add(time.Second).Format(time.RFC3339Nano)
							line := `{"type":"system","subtype":"local_command","content":"<local-command-stdout>Set model to claude-sonnet-4-6 for this session only</local-command-stdout>","timestamp":"` + ts + `"}` + "\n"
							f, err := os.OpenFile(transcriptPath, os.O_APPEND|os.O_WRONLY, 0600)
							if err != nil {
								t.Errorf("open transcript: %v", err)
							} else {
								if _, err := f.WriteString(line); err != nil {
									t.Errorf("append transcript: %v", err)
								}
								_ = f.Close()
							}
						}
					} else {
						t.Errorf("unexpected write %d: %q", n, req.Data)
					}
				}
				return reply
			})

			mux := http.NewServeMux()
			s.registerTerminalRoutes(mux)
			reqBody := map[string]any{"model": "claude-sonnet-4-6"}
			if tc.resume {
				reqBody["resume"] = true
			}
			post := func(ctx context.Context) *httptest.ResponseRecorder {
				return boundaryRequest(mux, http.MethodPost, "/api/terminals/"+term.ID+"/model", reqBody, "managed-model-attempt", withSourceContext(ctx))
			}
			first := post(ctx)
			if tc.name == "post-ack-canceled" || tc.name == "post-ack-claim-error" {
				var saved runQueue
				if err := saved.load(m.ID); err != nil {
					t.Fatal(err)
				}
				if !saved.doc.SubmittedAt.IsZero() {
					t.Fatalf("expected ackCommand to clear SubmittedAt, got %+v", saved.doc)
				}
			}
			again := post(t.Context())
			if first.Code != tc.wantStatus || !strings.Contains(first.Body.String(), tc.message) ||
				again.Code != first.Code || again.Body.String() != first.Body.String() ||
				again.Header().Get("X-Loom-Duplicate") != "1" || writes.Load() != tc.wantWrites {
				t.Fatalf("first=%d %s replay=%d %s dup=%q writes=%d",
					first.Code, first.Body, again.Code, again.Body, again.Header().Get("X-Loom-Duplicate"), writes.Load())
			}
			assertNotSent(t, first, false)
			assertNotSent(t, again, false)
		})
	}

	t.Run("pre-write-dialog-retryable", func(t *testing.T) {
		s, m, term := managedInputFixture(t)
		s.attempts = newAttemptCache()
		transcriptPath := providers.ClaudeTranscriptPath(m.NativeHome, m.CWD, m.RootSessionID)
		write(t, transcriptPath, `{"type":"user","timestamp":"2026-11-02T10:00:00Z","uuid":"u1","message":{"role":"user","content":"fixture"}}`+"\n")
		notificationHook(t, m, "SessionStart", map[string]any{"source": "startup", "transcript_path": transcriptPath})
		notificationHook(t, m, "UserPromptSubmit", map[string]any{"prompt": "fixture"})
		notificationHook(t, m, "Stop", nil)

		oldWait := modelSwitchWait
		t.Cleanup(func() { modelSwitchWait = oldWait })
		modelSwitchWait = 5 * time.Second

		var dialogOpen atomic.Bool
		dialogOpen.Store(true)
		var writes atomic.Int32
		s.PTY = fakePTYForSubmitTest(t, func(req ptyd.Request) ptyd.Response {
			screen := idleScreen
			if dialogOpen.Load() {
				screen = permScreen
			}
			if req.Op == "input-agent" && writes.Add(1) == 2 {
				ts := time.Now().UTC().Add(time.Second).Format(time.RFC3339Nano)
				line := `{"type":"system","subtype":"local_command","content":"<local-command-stdout>Set model to claude-sonnet-4-6 for this session only</local-command-stdout>","timestamp":"` + ts + `"}` + "\n"
				f, err := os.OpenFile(transcriptPath, os.O_APPEND|os.O_WRONLY, 0600)
				if err == nil {
					_, _ = f.WriteString(line)
					_ = f.Close()
				}
			}
			return ptyd.Response{OK: true, Terminal: &term, Terminals: []ptyd.Info{term}, Screen: &screen}
		})
		mux := http.NewServeMux()
		s.registerTerminalRoutes(mux)
		reqBody := map[string]any{"model": "claude-sonnet-4-6"}
		first := boundaryRequest(mux, http.MethodPost, "/api/terminals/"+term.ID+"/model", reqBody, "dialog-retry-attempt")
		if first.Code != http.StatusConflict || !strings.Contains(first.Body.String(), `"code":"dialog"`) || writes.Load() != 0 {
			t.Fatalf("pre-write dialog: %d %s writes=%d", first.Code, first.Body, writes.Load())
		}
		dialogOpen.Store(false)
		retry := boundaryRequest(mux, http.MethodPost, "/api/terminals/"+term.ID+"/model", reqBody, "dialog-retry-attempt")
		if retry.Code != http.StatusOK || retry.Header().Get("X-Loom-Duplicate") != "" || writes.Load() != 2 || !strings.Contains(retry.Body.String(), `"switched":true`) {
			t.Fatalf("retry after dialog cleared: %d %s dup=%q writes=%d", retry.Code, retry.Body, retry.Header().Get("X-Loom-Duplicate"), writes.Load())
		}
	})
}

func TestAgentModelIdempotentAttempts(t *testing.T) {
	setupManaged := func(t *testing.T) (*Server, model.Manifest, ptyd.Info, string) {
		t.Helper()
		s, m, term := managedInputFixture(t)
		s.attempts = newAttemptCache()
		transcriptPath := providers.ClaudeTranscriptPath(m.NativeHome, m.CWD, m.RootSessionID)
		write(t, transcriptPath, `{"type":"user","timestamp":"2026-11-02T10:00:00Z","uuid":"u1","message":{"role":"user","content":"fixture"}}`+"\n")
		notificationHook(t, m, "SessionStart", map[string]any{"source": "startup", "transcript_path": transcriptPath})
		notificationHook(t, m, "UserPromptSubmit", map[string]any{"prompt": "fixture"})
		notificationHook(t, m, "Stop", nil)
		oldWait, oldResumeTerminal := modelSwitchWait, resumeTerminal
		t.Cleanup(func() {
			modelSwitchWait, resumeTerminal = oldWait, oldResumeTerminal
		})
		modelSwitchWait = 5 * time.Second
		return s, m, term, transcriptPath
	}

	appendModelAck := func(t *testing.T, transcriptPath string) {
		t.Helper()
		ts := time.Now().UTC().Add(time.Second).Format(time.RFC3339Nano)
		line := `{"type":"system","subtype":"local_command","content":"<local-command-stdout>Set model to claude-sonnet-4-6 for this session only</local-command-stdout>","timestamp":"` + ts + `"}` + "\n"
		f, err := os.OpenFile(transcriptPath, os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			t.Errorf("open transcript: %v", err)
			return
		}
		if _, err := f.WriteString(line); err != nil {
			t.Errorf("append transcript: %v", err)
		}
		_ = f.Close()
	}

	for _, tc := range []struct {
		name      string
		body      map[string]any
		wantRes   bool
		wantCalls int32
	}{
		{"ok-resume-false", map[string]any{"model": "claude-sonnet-4-6", "resume": false}, false, 0},
		{"ok-default-resume", map[string]any{"model": "claude-sonnet-4-6"}, true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, m, term, transcriptPath := setupManaged(t)
			var resumeCalls atomic.Int32
			resumeTerminal = func(*Server, string) (ptyd.Info, error) {
				resumeCalls.Add(1)
				return term, nil
			}
			var writes atomic.Int32
			s.PTY = fakePTYForSubmitTest(t, func(req ptyd.Request) ptyd.Response {
				screen := idleScreen
				if req.Op == "input-agent" && writes.Add(1) == 2 {
					appendModelAck(t, transcriptPath)
				}
				return ptyd.Response{OK: true, Terminal: &term, Terminals: []ptyd.Info{term}, Screen: &screen}
			})
			mux := http.NewServeMux()
			s.registerAgentRoutes(mux)
			path := "/api/agents/" + m.ID + "/model"
			first := boundaryRequest(mux, http.MethodPost, path, tc.body, "agent-model-ok-1")
			if first.Code != http.StatusOK || !strings.Contains(first.Body.String(), `"switched":true`) {
				t.Fatalf("first = %d %s", first.Code, first.Body)
			}
			if gotRes := strings.Contains(first.Body.String(), `"resume":`); gotRes != tc.wantRes {
				t.Fatalf("resume field presence = %v, want %v; body = %s", gotRes, tc.wantRes, first.Body)
			}
			replay := boundaryRequest(mux, http.MethodPost, path, tc.body, "agent-model-ok-1")
			if replay.Code != first.Code || replay.Body.String() != first.Body.String() ||
				replay.Header().Get("X-Loom-Duplicate") != "1" || writes.Load() != 2 || resumeCalls.Load() != tc.wantCalls {
				t.Fatalf("replay = %d %s dup=%q writes=%d resumeCalls=%d (want 2/%d)",
					replay.Code, replay.Body, replay.Header().Get("X-Loom-Duplicate"), writes.Load(), resumeCalls.Load(), tc.wantCalls)
			}
		})
	}

	for _, tc := range []struct {
		name       string
		wantStatus int
		message    string
	}{
		{"post-ack-canceled", http.StatusConflict, "未自动续跑"},
		{"post-ack-claim-error", http.StatusNotFound, "没有这个 Agent"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, m, term, transcriptPath := setupManaged(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			if tc.name == "post-ack-claim-error" {
				resumeTerminal = func(*Server, string) (ptyd.Info, error) {
					return ptyd.Info{}, errNoAgent
				}
			}

			var postAckLocked atomic.Bool
			var postAckDone chan struct{}
			if tc.name == "post-ack-canceled" {
				postAckDone = make(chan struct{})
				t.Cleanup(func() {
					if postAckLocked.Load() {
						<-postAckDone
					}
				})
			}

			var writes atomic.Int32
			s.PTY = fakePTYForSubmitTest(t, func(req ptyd.Request) ptyd.Response {
				screen := idleScreen
				if tc.name == "post-ack-canceled" && req.Op == "get" && writes.Load() == 2 && postAckLocked.CompareAndSwap(false, true) {
					unlock := s.agents.lockRun(m.ID)
					go func() {
						defer close(postAckDone)
						defer unlock()
						deadline := time.Now().Add(3 * time.Second)
						for time.Now().Before(deadline) {
							var saved runQueue
							if err := saved.load(m.ID); err == nil && saved.doc.SubmittedAt.IsZero() {
								break
							}
							time.Sleep(time.Millisecond)
						}
						cancel()
					}()
				}
				if req.Op == "input-agent" && writes.Add(1) == 2 {
					appendModelAck(t, transcriptPath)
				}
				return ptyd.Response{OK: true, Terminal: &term, Terminals: []ptyd.Info{term}, Screen: &screen}
			})

			mux := http.NewServeMux()
			s.registerAgentRoutes(mux)
			// Omit resume so default wantResume=true executes lines 265-275.
			reqBody := map[string]any{"model": "claude-sonnet-4-6"}
			post := func(c context.Context) *httptest.ResponseRecorder {
				return boundaryRequest(mux, http.MethodPost, "/api/agents/"+m.ID+"/model", reqBody, "agent-model-retry-1", withSourceContext(c))
			}
			first := post(ctx)
			var saved runQueue
			if err := saved.load(m.ID); err != nil {
				t.Fatal(err)
			}
			if !saved.doc.SubmittedAt.IsZero() {
				t.Fatalf("expected ackCommand to clear SubmittedAt, got %+v", saved.doc)
			}
			again := post(t.Context())
			if first.Code != tc.wantStatus || !strings.Contains(first.Body.String(), tc.message) ||
				again.Code != first.Code || again.Body.String() != first.Body.String() ||
				again.Header().Get("X-Loom-Duplicate") != "1" || writes.Load() != 2 {
				t.Fatalf("first=%d %s replay=%d %s dup=%q writes=%d",
					first.Code, first.Body, again.Code, again.Body, again.Header().Get("X-Loom-Duplicate"), writes.Load())
			}
			assertNotSent(t, first, false)
			assertNotSent(t, again, false)
		})
	}

	t.Run("pre-write-dialog-retryable", func(t *testing.T) {
		s, m, term, transcriptPath := setupManaged(t)
		permScreen := ptyd.Screen{
			Lines: []string{
				" git status",
				"╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌",
				" Do you want to proceed?",
				" ❯ 1. Yes",
				"   2. Yes, and don't ask again for git status",
				"   3. No",
				" Esc to cancel",
			},
			CursorX: 1,
			CursorY: 3,
		}
		var dialogOpen atomic.Bool
		dialogOpen.Store(true)
		var writes atomic.Int32
		s.PTY = fakePTYForSubmitTest(t, func(req ptyd.Request) ptyd.Response {
			screen := idleScreen
			if dialogOpen.Load() {
				screen = permScreen
			}
			if req.Op == "input-agent" && writes.Add(1) == 2 {
				appendModelAck(t, transcriptPath)
			}
			return ptyd.Response{OK: true, Terminal: &term, Terminals: []ptyd.Info{term}, Screen: &screen}
		})
		mux := http.NewServeMux()
		s.registerAgentRoutes(mux)
		path := "/api/agents/" + m.ID + "/model"
		reqBody := map[string]any{"model": "claude-sonnet-4-6", "resume": false}
		first := boundaryRequest(mux, http.MethodPost, path, reqBody, "agent-dialog-retry-1")
		if first.Code != http.StatusConflict || !strings.Contains(first.Body.String(), `"code":"dialog"`) || writes.Load() != 0 {
			t.Fatalf("pre-write dialog: %d %s writes=%d", first.Code, first.Body, writes.Load())
		}
		dialogOpen.Store(false)
		retry := boundaryRequest(mux, http.MethodPost, path, reqBody, "agent-dialog-retry-1")
		if retry.Code != http.StatusOK || retry.Header().Get("X-Loom-Duplicate") != "" || writes.Load() != 2 || !strings.Contains(retry.Body.String(), `"switched":true`) {
			t.Fatalf("retry after dialog cleared: %d %s dup=%q writes=%d", retry.Code, retry.Body, retry.Header().Get("X-Loom-Duplicate"), writes.Load())
		}
		replay := boundaryRequest(mux, http.MethodPost, path, reqBody, "agent-dialog-retry-1")
		if replay.Code != http.StatusOK || replay.Header().Get("X-Loom-Duplicate") != "1" || replay.Body.String() != retry.Body.String() || writes.Load() != 2 {
			t.Fatalf("replay after retry: %d %s dup=%q writes=%d", replay.Code, replay.Body, replay.Header().Get("X-Loom-Duplicate"), writes.Load())
		}
	})

	t.Run("invalid-attempt-header", func(t *testing.T) {
		s, m, term, _ := setupManaged(t)
		var writes atomic.Int32
		s.PTY = fakePTYForSubmitTest(t, func(req ptyd.Request) ptyd.Response {
			if req.Op == "input-agent" {
				writes.Add(1)
			}
			screen := idleScreen
			return ptyd.Response{OK: true, Terminal: &term, Terminals: []ptyd.Info{term}, Screen: &screen}
		})
		mux := http.NewServeMux()
		s.registerAgentRoutes(mux)
		w := boundaryRequest(mux, http.MethodPost, "/api/agents/"+m.ID+"/model", map[string]any{"model": "claude-sonnet-4-6"}, "bad!")
		if w.Code != http.StatusBadRequest || writes.Load() != 0 {
			t.Fatalf("invalid attempt: %d %s writes=%d", w.Code, w.Body, writes.Load())
		}
		assertNotSent(t, w, true)
	})
}

func TestTerminalAttemptLastImage(t *testing.T) {
	for _, tc := range []struct {
		name, text string
		submit     bool
		status     int
	}{
		{"image only", "", false, http.StatusOK},
		{"empty paste", pasteStart + pasteEnd, false, http.StatusOK},
		{"text pending", "message", false, http.StatusConflict},
		{"enter pending", "", true, http.StatusConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &Server{ctx: t.Context(), attempts: newAttemptCache(), timing: Timing{ImagePasteGap: time.Second}}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var writes atomic.Int32
			s.PTY = fakePTYForSubmitTest(t, func(req ptyd.Request) ptyd.Response {
				if req.Op == "input" {
					writes.Add(1)
					if string(req.Data) != string(bracketedPaste("one.png ")) {
						t.Errorf("unexpected input %q", req.Data)
					}
					cancel()
				}
				return ptyd.Response{OK: true, Terminal: &ptyd.Info{ID: req.ID, Alive: true}}
			})
			mux := http.NewServeMux()
			s.registerTerminalRoutes(mux)
			post := func(ctx context.Context) *httptest.ResponseRecorder {
				return boundaryRequest(mux, "POST", "/api/terminals/term/input", map[string]any{"images": []string{"one.png"}, "data": tc.text, "submit": tc.submit}, "image-attempt", withSourceContext(ctx))
			}
			first, again := post(ctx), post(t.Context())
			if first.Code != tc.status || again.Code != tc.status || again.Header().Get("X-Loom-Duplicate") != "1" || writes.Load() != 1 {
				t.Fatalf("first=%d %s replay=%d %s writes=%d", first.Code, first.Body, again.Code, again.Body, writes.Load())
			}
			assertNotSent(t, again, false)
		})
	}
}

func TestTerminalAttemptCanceledDuringInputStartup(t *testing.T) {
	s := agentEventStreamFixture(t)
	s.attempts = newAttemptCache()
	started := stallGetStartup(s)
	mux := http.NewServeMux()
	s.registerTerminalRoutes(mux)
	post := func(ctx context.Context) *httptest.ResponseRecorder {
		return boundaryRequest(mux, "POST", "/api/terminals/term/input", map[string]string{"data": "message"}, "input-attempt", withSourceContext(ctx))
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- post(ctx) }()
	timed(t, "input startup", time.Second, func() { <-started })
	cancel()
	select {
	case w := <-done:
		if w.Body.Len() != 0 || len(s.attempts.m) != 0 {
			t.Fatalf("canceled before input: %s attempts=%d", w.Body, len(s.attempts.m))
		}
	case <-time.After(time.Second):
		<-done
		t.Fatal("canceled input waited for daemon startup")
	}
	var writes atomic.Int32
	s.PTY = fakePTYForSubmitTest(t, func(req ptyd.Request) ptyd.Response {
		if req.Op == "input" {
			writes.Add(1)
		}
		return ptyd.Response{OK: true}
	})
	if w := post(t.Context()); w.Code != http.StatusOK || w.Header().Get("X-Loom-Duplicate") != "" || writes.Load() != 1 {
		t.Fatalf("retry: %d %s writes=%d", w.Code, w.Body, writes.Load())
	}
}

// Cancel the input connection after the final identity check, while the
// daemon is still answering hello. No key may reach the command line.
func TestControlKeyCanceledDuringHello(t *testing.T) {
	testControlDuringHello(t, false)
}

// A new conversation can reuse the terminal, launch and even transcript path.
func TestControlInputRechecksSessionDuringHello(t *testing.T) {
	testControlDuringHello(t, true)
}

func testControlDuringHello(t *testing.T, rebind bool) {
	for _, action := range []string{"manual-dialog", "managed-dialog", "manual-interrupt", "managed-interrupt", "reply", "manual-input", "managed-input"} {
		t.Run(action, func(t *testing.T) {
			s, m, term := managedInputFixture(t)
			s.submitLocks = map[string]*submitLock{term.ID: {}}
			ready := make(chan struct{})
			close(ready)
			s.signalWatch = map[string]*signalWatch{term.ID: {ready: ready}}
			mux, path, body := http.NewServeMux(), "/"+term.ID, map[string]any{}
			var pathToReplace string
			if strings.HasPrefix(action, "manual") {
				term.Agent = nil
				term.PID = os.Getpid()
				body["target"] = stubManualModel(t)
				if rebind {
					_, _, _, _, pathToReplace = chatLiveUnmanagedIdentity(s, term)
					write(t, pathToReplace+".new", "{}\n")
				}
			}
			var armed, changed atomic.Bool
			var writes atomic.Int32
			screen := busyScreen
			switch action {
			case "manual-input", "managed-input":
				if term.Agent != nil {
					body["target"] = managedOrigin(m)
				}
				body["data"], body["submit"] = "message", true
				screen = promptScreen
				mux.HandleFunc("POST /{id}", s.inputTerminal)
			case "manual-dialog", "managed-dialog":
				screen = ptyd.Screen{Lines: []string{"Options", "esc to close"}}
				mux.HandleFunc("POST /{id}", s.cancelTerminalDialog)
			case "manual-interrupt":
				mux.HandleFunc("POST /{id}", s.interruptTerminal)
			case "managed-interrupt":
				path = "/" + m.ID
				notificationHook(t, m, "UserPromptSubmit", map[string]any{"prompt": "working"})
				mux.HandleFunc("POST /{run}", s.agentInterrupt)
			case "reply":
				path = "/" + m.ID
				askQuestion(t, m, "q1")
				e, err := s.agents.load(m.ID)
				if err != nil {
					t.Fatal(err)
				}
				id := questionIdentity(m, e.snap.Agents[0])
				e.mu.Unlock()
				body = map[string]any{"terminal": term.ID, "questionID": id, "text": "同意"}
				s.attempts = newAttemptCache()
				mux.HandleFunc("POST /{run}", s.idempotent(s.replyToQuestion))
			}
			stubScreen(t, screen, nil)
			resumeScreen = func(*Server, string) (ptyd.Screen, error) {
				if writes.Load() > 0 {
					return idleScreen, nil
				}
				armed.Store(true)
				return screen, nil
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			s.PTY = fakePTYWithHello(t, func() *ptyd.Response {
				if armed.Load() && changed.CompareAndSwap(false, true) {
					if !rebind {
						cancel()
					} else if pathToReplace != "" {
						if err := os.Rename(pathToReplace+".new", pathToReplace); err != nil {
							t.Error(err)
						}
					} else if err := store.Write(m.ID, "binding.json", providers.Binding{SessionID: "resumed"}); err != nil {
						t.Error(err)
					}
				}
				return &ptyd.Response{OK: true, Version: ptyd.Version}
			}, func(req ptyd.Request) ptyd.Response {
				switch req.Op {
				case "get":
					if action == "reply" || action == "manual-interrupt" {
						armed.Store(true)
					}
				case "input", "input-agent":
					writes.Add(1)
				case "list":
				default:
					t.Errorf("unexpected PTY operation %q", req.Op)
				}
				return ptyd.Response{OK: true, Terminal: &term, Terminals: []ptyd.Info{term}}
			})
			w := boundaryRequest(mux, "POST", path, body, "key-attempt", withSourceContext(ctx))
			if !changed.Load() || writes.Load() != 0 || s.submitLocks[term.ID].waiters != 0 || !rebind && ctx.Err() == nil {
				t.Fatalf("cancel=%v writes=%d response=%d %s", ctx.Err(), writes.Load(), w.Code, w.Body)
			}
			if rebind {
				if w.Code != http.StatusConflict {
					t.Fatalf("new session: %d %s", w.Code, w.Body)
				}
				assertNotSent(t, w, true)
				if action == "reply" {
					var claims map[string]string
					if err := store.Read(m.ID, "question-replies.json", &claims); !os.IsNotExist(err) {
						t.Fatalf("stale reply claimed: %v, %v", claims, err)
					}
				}
				return
			}
			if action == "reply" {
				assertNotSent(t, w, true)
				if retry := boundaryRequest(mux, "POST", path, body, "key-attempt"); retry.Code != http.StatusOK || writes.Load() != 1 {
					t.Fatalf("reply retry: %d %s, writes=%d", retry.Code, retry.Body, writes.Load())
				}
			}
		})
	}
}
