package server

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/argocli"
	"loom/internal/control"
	"loom/internal/ptyd"
	"loom/internal/workspace"
)

func TestTerminalCreationCancellationDuringPreparation(t *testing.T) {
	for _, mode := range []string{"ordinary", "new"} {
		t.Run(mode, func(t *testing.T) {
			s := &Server{Token: testToken, WS: workspace.OpenAt(filepath.Join(t.TempDir(), "workspaces.json"))}
			_, ws, err := s.WS.CreateProject("fixture", t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if mode == "ordinary" {
				s.TerminalEnv = func() []string { cancel(); return nil }
				s.PTY = &ptyd.Client{Spawn: func() error {
					t.Fatal("tried to start ptyd after cancellation")
					return nil
				}}
			} else {
				s.WS.SetLinked(func(p workspace.Project) []workspace.Root { cancel(); return p.Roots })
				s.TerminalNew = func(context.Context, control.Caller, string, string, string, bool) (any, error) {
					t.Fatal("sent terminal.new after cancellation")
					return nil, nil
				}
			}
			mux := http.NewServeMux()
			mux.HandleFunc("POST /api/terminals", s.createTerminal)
			body, err := json.Marshal(terminalRequest{WS: ws.ID, UI: mode == "new"})
			if err != nil {
				t.Fatal(err)
			}
			out, err := s.cliRequest(ctx, mux, argocli.Request{Method: "POST", Path: "/api/terminals", Body: body}, cliCaller{taskUnowned: true})
			if !errors.Is(err, context.Canceled) || out.Status != 0 {
				t.Fatalf("got %+v, %v", out, err)
			}
		})
	}
}

func TestTerminalSendCanceledBeforePaste(t *testing.T) {
	// A canceled request must stop before touching the PTY or caching success.
	s := &Server{ctx: t.Context(), attempts: newAttemptCache()}
	mux := http.NewServeMux()
	s.registerTerminalRoutes(mux)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/terminals/term/input",
		strings.NewReader(`{"data":"fixture","guard":true,"submit":true,"user":false}`))
	r.Header.Set(attemptHeader, "canceled-before-paste")
	w := &recorder{header: make(http.Header)}
	mux.ServeHTTP(w, r)
	if w.status != 0 || w.body.Len() != 0 || len(s.attempts.m) != 0 {
		t.Fatalf("canceled request returned %d %s, cached attempts = %d", w.status, w.body.String(), len(s.attempts.m))
	}
}

// Check the bytes directly: the HTTP request can disappear after the
// first paste, even when the writer received its acknowledgement.
func TestTerminalSendCanceledAfterPaste(t *testing.T) {
	for _, stage := range []string{"text", "deadline", "image", "shutdown"} {
		t.Run(stage, func(t *testing.T) {
			serverCtx, shutdown := context.WithCancel(t.Context())
			defer shutdown()
			s := &Server{ctx: serverCtx, timing: Timing{EnterDelay: time.Second, ImagePasteGap: time.Second}}
			requestCtx := t.Context()
			if stage == "deadline" {
				var stop context.CancelFunc
				requestCtx, stop = context.WithTimeout(requestCtx, 100*time.Millisecond)
				defer stop()
			}
			ctx, cancel := context.WithCancel(requestCtx)
			defer cancel()
			text := "fixture"
			body := terminalInput{Data: &text, Guard: true, Submit: true}
			want := text
			if stage == "image" {
				body.Images = []string{"one.png", "two.png"}
				want = string(bracketedPaste("one.png "))
			}
			var writes []string
			start := time.Now()
			err := s.writeTerminalParts(ctx, "term", "", body, func(data []byte, _ error) error {
				writes = append(writes, string(data))
				switch stage {
				case "shutdown":
					shutdown()
				case "text", "image":
					cancel()
				}
				return nil
			})
			var partial postPasteErr
			if !slices.Equal(writes, []string{want}) || !errors.As(err, &partial) {
				t.Fatalf("writes=%q err=%v", writes, err)
			}
			if stage == "shutdown" {
				if err.Error() != "Argo 正在退出" {
					t.Fatal(err)
				}
			} else if !errors.Is(err, ctx.Err()) {
				t.Fatalf("got %v, want %v", err, ctx.Err())
			}
			if time.Since(start) >= time.Second {
				t.Error("waited the full follow-up delay")
			}
		})
	}
}

func TestTerminalSendCanceledDuringAgentRead(t *testing.T) {
	if isolate(t) {
		return
	}
	m := model.Manifest{ID: store.NewID(), CWD: t.TempDir(), RootSessionID: "root", Profile: model.Profile{Engine: "claude"}}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	s := &Server{ctx: t.Context(), submitLocks: map[string]*submitLock{"term": {}}}
	s.agents = newAgentHub(s)
	entry, err := s.agents.entry(m.ID)
	if err != nil {
		t.Fatal(err)
	}
	started, release := holdWholeLoad(t, m.ID, 0)
	defer release()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	submit := func() error {
		defer s.lockSubmit("term")()
		return s.writeUnlessWaiting(ctx, m.ID, "term", time.Time{}, errAgentWaiting, func() error {
			return errors.New("unexpected guarded write")
		})
	}
	go func() { done <- submit() }()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("the guard did not request the first read")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled guard: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("the guard still waits for the transcript")
	}
	timed(t, "next submit", time.Second, func() { s.lockSubmit("term")() })
	s.dropSubmitLock("term")
	if submitLockCount(s) != 0 {
		t.Fatal("an abandoned submit retained its lock")
	}
	release()
	select {
	case <-entry.ready:
	case <-time.After(3 * time.Second):
		t.Fatal("cancelled guard held the run lock across the shared read")
	}
}

func TestTerminalSendCompactCancellationReceipt(t *testing.T) {
	now := time.Now()
	u := &terminalUnmanaged{
		identity: terminalAgentIdentity{Engine: "codex", PID: 42, Start: "start", Started: now, Session: "session"},
		Usage:    &usageView{Context: 230000},
	}
	s := &Server{submitLocks: map[string]*submitLock{"term": {}}}
	defer s.lockSubmit("term")()
	for _, err := range []error{context.Canceled, context.DeadlineExceeded, markNotSent(context.Canceled), markNotSent(ptyd.ErrNoAnswer)} {
		p, why := s.beginCompact("term", u, now)
		if p == nil {
			t.Fatalf("pre-paste cancellation blocked retry: %s", why)
		}
		s.noteCompactWrite("term", p, errAgentWaiting, err)
	}
	p, why := s.beginCompact("term", u, now)
	if p == nil {
		t.Fatalf("pre-paste timeout blocked retry: %s", why)
	}
	s.noteCompactWrite("term", p, errAgentWaiting, nil)
	s.noteCompactWrite("term", p, errAgentWaitingEnter, context.Canceled)
	if again, _ := s.beginCompact("term", u, now); again != nil || !p.pasted || p.entered {
		t.Fatal("cancelled Enter lost the pending paste or recorded submission")
	}
}

func TestTerminalReadCancellation(t *testing.T) {
	for _, method := range []string{"read", "wait"} {
		t.Run(method, func(t *testing.T) {
			base := t.TempDir()
			wsStore := workspace.OpenAt(filepath.Join(base, "workspaces.json"))
			_, ws, err := wsStore.CreateProject("fixture", base)
			if err != nil {
				t.Fatal(err)
			}
			info := ptyd.Info{ID: "fixture", WS: ws.ID, Alive: true}
			fake := newFakeSignalPTYD(t, info, info, nil)
			fake.mu.Lock()
			fake.end = 1
			fake.mu.Unlock()
			s := &Server{WS: wsStore, PTY: &ptyd.Client{Socket: fake.ln.Addr().String()}}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				caller := control.Request{Terminal: info.ID}
				if method == "read" {
					_, err := s.terminalRead(ctx, caller, TerminalReadParams{ID: info.ID})
					done <- err
				} else {
					_, err := s.terminalWait(ctx, caller, TerminalWaitParams{ID: info.ID, For: "text", Pattern: "never"})
					done <- err
				}
			}()
			<-fake.snapshots
			cancel()
			select {
			case err := <-done:
				if !errors.Is(err, context.Canceled) {
					t.Errorf("cancel returned %v", err)
				}
			case <-time.After(time.Second):
				t.Error("cancelled terminal " + method + " retained its replay stream")
				fake.mu.Lock()
				for conn := range fake.conns {
					conn.Close()
				}
				fake.mu.Unlock()
				<-done
			}
		})
	}
}

// Hold the actual frame on the shared observation connection. A canceled
// request must free that connection even if it was building the last row.
func TestTerminalObservationCancellation(t *testing.T) {
	for _, tc := range []struct{ source, op string }{
		{"agents", "list"}, {"team", "list"}, {"seen", "list"}, {"team-dialog", "screen"},
		{"snapshots", "list"}, {"list", "screen"},
		{"detail", "screen"}, {"terminal.list", "screen"}, {"terminal.wait", "screen"},
		{"poll", "screen"}, {"auto-continue", "screen"},
		{"managed", "screen"}, {"confirm", "get"}, {"attention", "screen"},
		{"dialog", "screen"}, {"repaint", "repaint"},
	} {
		t.Run(tc.source, func(t *testing.T) {
			dir := t.TempDir()
			ws := workspace.OpenAt(filepath.Join(dir, "workspaces.json"))
			_, project, err := ws.CreateProject("fixture", dir)
			if err != nil {
				t.Fatal(err)
			}
			info := ptyd.Info{ID: "term", WS: project.ID, PID: 123, Alive: true, OutputAt: time.Now().Add(-time.Hour)}
			s := &Server{ctx: t.Context(), WS: ws, timing: Timing{PollEvery: time.Hour}}
			s.agents, s.continues, s.trust = newAgentHub(s), newContinueEngine(s), newTrustNotices()
			s.continues.loaded, s.continues.settings.Errors = true, tc.source == "auto-continue"
			s.continues.states["run"] = &continueState{}
			s.wakes = &terminalWakes{s: s}
			s.ends = newEndRecorder(s)
			s.ends.scannedAt = 4242
			ready := make(chan struct{})
			close(ready)
			s.signalWatch = map[string]*signalWatch{info.ID: {ready: ready}}
			e := &agentRun{manifest: model.Manifest{ID: "run", CWD: dir, Profile: model.Profile{Engine: "claude"}},
				ready: ready, loadedAt: time.Now(), workingAt: map[int]bool{4242: true}}
			if tc.source == "managed" || tc.source == "confirm" || tc.source == "team-dialog" {
				info.Agent = []byte(`{"run":"run","engine":"claude"}`)
				s.loadEvery.Store(int64(time.Hour))
				s.agents.runs["run"] = e
				e.snap.Agents = []model.Agent{{ID: "lead", Status: model.Done, StatusAt: time.Now()}}
				if tc.source != "confirm" {
					e.snap.Agents[0].Ask = &model.Ask{Kind: "question", ID: "ask", At: time.Now().Add(-time.Minute)}
					e.snap.IdlePromptAt = time.Now()
				}
			} else {
				// Supply the foreground process and binding without inspecting the host.
				s.terminalObservations.foreground(info, func(int) []providers.ForegroundProcess {
					return []providers.ForegroundProcess{{Name: "codex", CWD: dir}}
				})
				orig := unmanagedBindManualSession
				defer func() { unmanagedBindManualSession = orig }()
				unmanagedBindManualSession = func(*Server, context.Context, string, []providers.ForegroundProcess, string) (providers.ManualSession, bool, bool) {
					return providers.ManualSession{}, false, false
				}
			}
			fake := newFakeSignalPTYD(t, info, info, nil)
			s.PTY = &ptyd.Client{Socket: fake.ln.Addr().String()}
			closeObservation, err := s.PTY.Observe()
			if err != nil {
				t.Fatal(err)
			}
			defer closeObservation()
			blocked := fake.stallNext(tc.op)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			w := httptest.NewRecorder()
			r := httptest.NewRequestWithContext(ctx, http.MethodGet, "/fixture", nil)
			r.SetPathValue("id", info.ID)
			r.SetPathValue("run", "run")
			req := control.Request{Terminal: info.ID}
			read := func() error {
				switch tc.source {
				case "snapshots":
					_, err := s.AgentSnapshots(ctx)
					return err
				case "agents":
					s.listAgents(w, r)
				case "team", "team-dialog":
					s.agentTeam(w, r)
				case "seen":
					s.agentSeen(w, r)
				case "attention":
					s.races.scanned, s.races.watching = true, true
					s.attention(w, r)
				case "dialog":
					ids := []string{"seen"}
					s.terminalObservations.waiting(info.ID, ids, ids)
					u := &terminalUnmanaged{Engine: "codex", State: "waiting"}
					ask := &model.Ask{Kind: "question", ID: "q", Items: []model.AskItem{{Text: "one"}, {Text: "two"}}}
					snap := &model.Snapshot{Agents: []model.Agent{{ID: "lead", Status: model.Active, Ask: ask}}}
					if s.observeManualWaiting(ctx, info, u, snap) || len(s.terminalObservations.waiting(info.ID, ids, nil)) != 0 {
						t.Error("canceled dialog replaced the acknowledged question")
					}
				case "repaint":
					before := ptyd.Screen{Lines: []string{"original"}}
					if sc, ok := s.repaintAndRescreenContext(ctx, info.ID, before); ok || !screensEqual(sc, before) {
						t.Error("canceled repaint changed the screen")
					}
				case "terminal.list":
					_, err := s.terminalReadList(ctx, req)
					return err
				case "terminal.wait":
					_, err := s.terminalWait(ctx, req, TerminalWaitParams{ID: info.ID, For: "idle"})
					return err
				case "detail":
					s.getTerminal(w, r)
				case "poll", "auto-continue":
					s.bg.Wait()
				default:
					s.listTerminals(w, r)
				}
				return nil
			}
			stop := cancel
			if tc.source == "poll" || tc.source == "auto-continue" {
				_, stop = s.agents.subscribe()
				defer stop()
			}
			done := make(chan error, 1)
			go func() { done <- read() }()
			receiveCompletion(t, blocked)
			if tc.op == "repaint" {
				probe, finish := context.WithTimeout(t.Context(), time.Second)
				defer finish()
				if got, pid, err := s.PTY.GetWithPIDContext(probe, info.ID); err != nil || got.ID != info.ID || pid != 4242 {
					t.Fatalf("repaint blocked observation: terminal=%q pid=%d err=%v", got.ID, pid, err)
				}
			}
			stop()
			next, finish := context.WithTimeout(t.Context(), time.Second)
			defer finish()
			list, pid, err := s.PTY.ListWithPIDContext(next)
			if err != nil || pid != 4242 || len(list) != 1 || list[0].ID != info.ID {
				t.Errorf("canceled %s held the observation connection: pid=%d list=%v err=%v", tc.op, pid, list, err)
				closeObservation()
				receiveCompletion(t, done)
				return
			}
			err = receiveCompletion(t, done)
			if tc.source == "terminal.list" || tc.source == "terminal.wait" || tc.source == "snapshots" {
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("canceled read returned %v", err)
				}
			}
			if _, cached := s.peekManualScreen(info); cached || !e.idlePrompt.at.IsZero() || !e.workingAt[pid] || w.Body.Len() != 0 || w.Header().Get("ETag") != "" {
				t.Fatalf("canceled view stored or returned a result: cached=%v idle=%v working=%v body=%s", cached, e.idlePrompt, e.workingAt, w.Body)
			}
		})
	}
}

func TestManualScreenCancellationIsPerReader(t *testing.T) {
	info := ptyd.Info{ID: "term", OutputAt: time.Now()}
	started := make(chan struct{})
	var reads atomic.Int32
	s := &Server{PTY: viewerWirePeer(t, false, func(conn net.Conn, req ptyd.Request) {
		if reads.Add(1) == 1 {
			close(started)
			ptyd.ReadFrame(conn) // Wait for the owner to disconnect.
			return
		}
		ptyd.WriteJSON(conn, ptyd.Response{OK: true, Screen: &ptyd.Screen{Lines: []string{"fresh"}}})
	})}
	read := func(ctx context.Context) <-chan error {
		done := make(chan error, 1)
		go func() {
			sc, err := s.manualScreenContext(ctx, info)
			if err == nil && (len(sc.Lines) != 1 || sc.Lines[0] != "fresh") {
				err = errors.New("unexpected screen")
			}
			done <- err
		}()
		return done
	}
	join := func(ctx context.Context) <-chan error {
		wait := &endRetryContext{Context: ctx, waiting: make(chan struct{})}
		done := read(wait)
		receiveCompletion(t, wait.waiting)
		return done
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	owner := read(ctx)
	receiveCompletion(t, started)
	abandoned, leave := context.WithCancel(t.Context())
	waiter := join(abandoned)
	leave()
	if err := receiveCompletion(t, waiter); !errors.Is(err, context.Canceled) {
		t.Errorf("waiter: %v", err)
	}
	live := join(t.Context())
	cancel()
	if err := receiveCompletion(t, owner); !errors.Is(err, context.Canceled) {
		t.Errorf("owner: %v", err)
	}
	if err := receiveCompletion(t, live); err != nil || reads.Load() != 2 {
		t.Errorf("live reader: %v, reads=%d", err, reads.Load())
	}
}

func TestSnapshotCancellationWhileWaiting(t *testing.T) {
	for _, phase := range []string{"first read", "run lock", "manifest lock", "exit mark", "manual binding"} {
		t.Run(phase, func(t *testing.T) {
			s := &Server{}
			s.agents = newAgentHub(s)
			e := &agentRun{ready: make(chan struct{})}
			read := func(ctx context.Context) error {
				_, err := s.agentSnapshotContext(ctx, "run")
				return err
			}
			switch phase {
			case "first read":
				s.agents.runs["run"] = e
				e.loading.Store(&agentRead{done: e.ready})
				defer close(e.ready)
			case "run lock", "exit mark", "manual binding":
				s.agents.runs["run"] = e
				close(e.ready)
				e.mu.Lock()
				defer e.mu.Unlock()
				if phase == "exit mark" {
					e.marks.ExitMarked = true
					read = func(ctx context.Context) error {
						s.agents.ptyExitedContext(ctx, "run")
						return ctx.Err()
					}
				}
				if phase == "manual binding" {
					info := ptyd.Info{ID: "term", Alive: true, PID: 123}
					s.signalWatch = map[string]*signalWatch{info.ID: {ready: e.ready}}
					s.terminalObservations.noteManualSession(info, "claude", 1, "", providers.ManualSession{ID: "prior"})
					read = func(ctx context.Context) error {
						s.unmanagedPollRead(ctx, info, []providers.ForegroundProcess{{Name: "claude", CWD: "/fixture"}})
						if got := s.terminalObservations.entry(info.ID); !got.sessionOK || got.session.ID != "prior" {
							return errors.New("canceled binding probe replaced a prior session")
						}
						return ctx.Err()
					}
				}
			case "manifest lock":
				defer s.agents.lockRun("run")()
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			wait := &endRetryContext{Context: ctx, waiting: make(chan struct{})}
			done := make(chan error, 1)
			go func() { done <- read(wait) }()
			receiveCompletion(t, wait.waiting)
			cancel()
			if err := receiveCompletion(t, done); !errors.Is(err, context.Canceled) {
				t.Errorf("snapshot: %v", err)
			}
			if phase == "manifest lock" && s.agents.manifestLocks["run"].users != 1 {
				t.Error("canceled snapshot retained the manifest lock")
			}
		})
	}
}

func TestCLIRequestCancellationReapsChild(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	c := control.NewServer()
	defer c.Close()
	s := &Server{Token: "fixture"}
	mux := http.NewServeMux()
	ready, reaped := make(chan struct{}), make(chan error, 1)
	mux.HandleFunc("GET /api/terminals", func(w http.ResponseWriter, r *http.Request) {
		cmd := exec.CommandContext(r.Context(), "/bin/sh", "-c", "printf 'ready\\n'; read line")
		stdin, err := cmd.StdinPipe()
		if err != nil {
			t.Error(err)
			return
		}
		defer stdin.Close()
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			t.Error(err)
			return
		}
		if err := cmd.Start(); err != nil {
			t.Error(err)
			return
		}
		line, err := bufio.NewReader(stdout).ReadString('\n')
		if err != nil || line != "ready\n" {
			t.Errorf("child handshake %q %v", line, err)
		}
		close(ready)
		err = cmd.Wait()
		if cmd.ProcessState == nil {
			t.Error("child was not waited")
		}
		reaped <- err
	})
	c.Handle("fixture.terminal", func(ctx context.Context, _ control.Request) (any, error) {
		return s.cliRequest(ctx, mux, argocli.Request{Method: "GET", Path: "/api/terminals"}, cliCaller{})
	})
	socket, err := control.SocketPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Listen(socket); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- control.Call(ctx, "fixture.terminal", nil, nil) }()
	select {
	case <-ready:
	case <-time.After(2 * time.Second):
		t.Fatal("private child did not start")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("client cancel: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("client did not exit")
	}
	select {
	case err := <-reaped:
		if err == nil {
			t.Errorf("child cancellation: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("HTTP context did not cancel and reap owned child")
	}
}
