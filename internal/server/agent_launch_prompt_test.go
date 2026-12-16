package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/handoff"
	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
)

func TestCreateAgentPersistsOpeningPromptBeforeTerminal(t *testing.T) {
	s, action, _, previous, p := savedLaunchFixture(t, "codex")
	s.Exe = "/bin/false"
	s.queue = newQueueHub(s)
	t.Cleanup(s.queue.untext)
	// Exercise the 64 KiB launch preset with JSON escapes and the ordinary
	// queue sanitizer. The fixture stops before any terminal can be created.
	want := strings.Repeat("\"\\\n\t", (64<<10)/4)
	body, err := json.Marshal(agentRequest{WS: action.WS, CWD: previous.CWD, Profile: p.Name, Prompt: "\x1b[201~" + want})
	if err != nil {
		t.Fatal(err)
	}
	var launched model.Manifest
	stop := errors.New("fixture stopped before terminal creation")
	s.AgentEnv = func(m model.Manifest) ([]string, error) {
		launched = m
		var doc queueDoc
		if err := store.Read(m.ID, queueFileName, &doc); err != nil {
			t.Fatalf("opening prompt was absent from the queue before terminal creation: %v", err)
		}
		if len(doc.Items) != 1 || doc.Items[0].Text != want || !doc.Items[0].Submit || doc.Items[0].Source != "quick-command" {
			t.Fatal("queue did not retain the complete sanitized opening prompt")
		}
		return nil, stop
	}
	w := httptest.NewRecorder()
	s.createAgent(w, httptest.NewRequest(http.MethodPost, "/api/agents", bytes.NewReader(body)))
	if w.Code != http.StatusInternalServerError || !strings.Contains(w.Body.String(), stop.Error()) || launched.ID == "" {
		t.Fatalf("launch did not reach the fixture stop: %d %s", w.Code, w.Body)
	}
	// A pending worktree launch reuses the run ID on retry.
	req := agentRequest{WS: launched.WorkspaceID, CWD: launched.CWD, Prompt: want}
	if _, err := s.startAgent(t.Context(), launched.ID, true, req, s.fixtureLaunch(req.CWD, launched.Profile, launched.Profile.Command)); !errors.Is(err, stop) {
		t.Fatalf("launch retry: %v", err)
	}
}

func TestCreateAgentOpeningImages(t *testing.T) {
	const first, second = "/tmp/one.png", "/tmp/two shots.png"
	for _, tc := range []struct {
		name   string
		prompt string
		images []string
		want   []string
	}{
		{"image-only", "", []string{first}, []string{ps + first + " " + pe, "\r"}},
		{"blank caption", " \t", []string{first}, []string{ps + first + " " + pe, "\r"}},
		{"mixed", "\x1b[201~看看\r\n这两张", []string{first, second}, []string{ps + first + " " + pe, ps + second + " " + pe, ps + "看看\n这两张" + pe, "\r"}},
		{"no-opening", "", nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, m, terms, writes := queueScopeFixture(t)
			s.ctx, s.Exe = t.Context(), "/bin/false"
			// Stop after the opening is persisted, before creating a real PTY.
			var run string
			stop := errors.New("fixture stopped before terminal creation")
			s.AgentEnv = func(m model.Manifest) ([]string, error) {
				run = m.ID
				return nil, stop
			}
			req := agentRequest{WS: m.WorkspaceID, CWD: m.CWD, Profile: m.Profile.Name, Prompt: tc.prompt, Images: tc.images}
			w := boundaryRequest(http.HandlerFunc(s.createAgent), http.MethodPost, "/api/agents", req, "")
			if w.Code != http.StatusInternalServerError || !strings.Contains(w.Body.String(), stop.Error()) || run == "" {
				t.Fatalf("unexpected launch: %d %s", w.Code, w.Body)
			}
			if tc.want == nil {
				if s.queue.hasLiveOrDiskQueue(run) {
					t.Fatal("empty launch created a queue")
				}
				return
			}
			saved := loadSavedQueue(t, run)
			if !saved.starting || len(saved.doc.Items) != 1 {
				t.Fatalf("opening after restart: %+v", saved.doc)
			}
			it := saved.doc.Items[0]
			if it.ID != openingPromptID(run) || !it.Submit || it.Source != "quick-command" || !slices.Equal(it.Images, tc.images) {
				t.Fatalf("opening item: %+v", it)
			}

			reloadQueueHub(t, s)
			terms[run] = ptyd.Info{ID: "new-terminal", Alive: true, AwaitingViewer: true}
			if n, err := s.queue.deliverReady(run, terms); err != nil || n != 0 || len(writes) != 0 {
				t.Fatalf("delivered before viewer: %d, %v", n, err)
			}
			terms[run] = ptyd.Info{ID: "new-terminal", Alive: true, CLIStartedAt: time.Now()}
			if n, err := s.queue.deliverReady(run, terms); err != nil || n != 1 {
				t.Fatalf("first delivery: %d, %v", n, err)
			}
			var got []string
			for len(writes) > 0 {
				got = append(got, <-writes)
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("PTY writes %q, want %q", got, tc.want)
			}
			// A retry after a persisted receipt must not recreate the opening.
			sent := loadSavedQueue(t, run)
			if err := sent.beginStart(run, it); err != nil || len(sent.doc.Items) != 0 || !slices.Equal(sent.doc.Sent, []string{it.ID}) {
				t.Fatalf("opening after retry: %+v (%v)", sent.doc, err)
			}
		})
	}
}

func TestCreateAgentRejectsInvalidOpening(t *testing.T) {
	s, m, _ := openingQueueFixture(t)
	s.launches = newLaunchHub(s)
	wt := failedLaunchWorktree(t, m.CWD)
	for _, tc := range []struct {
		name   string
		prompt string
		images []string
	}{
		{"empty path", "", []string{" "}},
		{"paste escape", "caption", []string{"/tmp/one.png", "/tmp/" + pasteEnd + ".png"}},
		{"too long", "", []string{strings.Repeat("a", queueMaxImagePath+1)}},
		{"too many", "", slices.Repeat([]string{"/tmp/one.png"}, uploadMaxFiles+1)},
		{"oversize caption", strings.Repeat("x", queueMaxText+1), []string{"/tmp/one.png"}},
		{"blank without images", " \t", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := boundaryRequest(http.HandlerFunc(s.createAgent), http.MethodPost, "/api/agents", map[string]any{
				"ws": m.WorkspaceID, "cwd": wt, "profile": m.Profile.Name, "afterSetup": true,
				"prompt": tc.prompt, "images": tc.images,
			}, "")
			if w.Code != http.StatusBadRequest || len(s.launches.recs) != 0 {
				t.Fatalf("invalid launch: %d %s", w.Code, w.Body)
			}
		})
	}
}

func TestCreateAgentStopsWhenOpeningPromptCannotBeSaved(t *testing.T) {
	s, action, _, previous, p := savedLaunchFixture(t, "codex")
	s.Exe = "/bin/false"
	s.queue = newQueueHub(s)
	t.Cleanup(s.queue.untext)
	id := store.NewID()
	if err := store.CreatePending(id); err != nil {
		t.Fatal(err)
	}
	m := model.Manifest{ID: id, Version: 1, Created: time.Now(), Profile: p, CWD: previous.CWD, WorkspaceID: action.WS}
	if err := store.Promote(m); err != nil {
		t.Fatal(err)
	}
	q := mustRunQueue(t, s.queue, id)
	defer s.queue.release(id, q)
	dir, err := store.Dir(id)
	if err != nil {
		t.Fatal(err)
	}
	blocked := filepath.Join(dir, queueFileName)
	if err := os.Mkdir(blocked, 0700); err != nil {
		t.Fatal(err)
	}
	s.AgentEnv = func(model.Manifest) ([]string, error) {
		t.Fatal("launch continued after the opening prompt save failed")
		return nil, nil
	}
	if _, err := s.startAgent(t.Context(), id, true, agentRequest{WS: action.WS, CWD: m.CWD, Prompt: "keep the opening prompt"}, s.fixtureLaunch(m.CWD, p, p.Path)); err == nil || len(q.doc.Items) != 0 || q.starting {
		t.Fatalf("failed save left a live startup or queued item: %v", err)
	}
}

func TestSessionForkPasteCanBeWithdrawnBeforeReadiness(t *testing.T) {
	f := newResumeOriginFixture(t, "codex")
	s := viewerR2Server(t, f, nil)
	f.request.Readonly = true
	p := f.prepare(t, true)
	stop := errors.New("fixture stopped before terminal creation")
	s.AgentEnv = func(model.Manifest) ([]string, error) { return nil, stop }
	if _, refused := s.launchPlan(p); refused == nil || !errors.Is(refused.err, stop) {
		t.Fatalf("launch did not reach fixture stop: %+v", refused)
	}
	var saved runQueue
	if err := saved.load(p.m.ID); err != nil || !saved.starting || len(saved.doc.Items) != 1 {
		t.Fatalf("missing fork opening before terminal creation: %+v (%v)", saved.doc, err)
	}
	it := saved.doc.Items[0]
	if it.Source != "fork" || it.Text != handoff.ReadonlyPrefix || it.Submit {
		t.Fatalf("expected a paste without Enter: %+v", it)
	}

	stubQueueTerminals(t, nil)
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodDelete, "/queue/"+it.ID, nil)
	r.SetPathValue("run", p.m.ID)
	r.SetPathValue("id", it.ID)
	s.deleteQueueItem(w, r)
	var reloaded runQueue
	if err := reloaded.load(p.m.ID); w.Code != http.StatusOK || err != nil || len(reloaded.doc.Items) != 0 || len(reloaded.doc.Sent) != 0 {
		t.Fatalf("withdrawal after failed launch: %d %s, %+v (%v)", w.Code, w.Body, reloaded.doc, err)
	}
}

func TestOpeningPromptQueueRecoversAfterReadinessFailure(t *testing.T) {
	t.Run("ordinary", func(t *testing.T) { checkOpeningPromptQueueRecovery(t, false) })
	t.Run("viewer", func(t *testing.T) { checkOpeningPromptQueueRecovery(t, true) })
}

func openingQueueFixture(t *testing.T) (*Server, model.Manifest, ptyd.Info) {
	t.Helper()
	f := newResumeOriginFixture(t, "codex")
	s, m := f.server, f.old
	m.LaunchID = "fixture-launch"
	if err := store.Write(m.ID, "manifest.json", m); err != nil {
		t.Fatal(err)
	}
	s.agents = newAgentHub(s)
	s.continues, s.trust = newContinueEngine(s), newTrustNotices()
	s.loadEvery.Store(int64(time.Hour))
	s.queue = newQueueHub(s)
	t.Cleanup(s.queue.untext)
	if err := store.Write(m.ID, "binding.json", providers.Binding{SessionID: m.RootSessionID, Transcript: m.Transcript}); err != nil {
		t.Fatal(err)
	}
	meta, _ := json.Marshal(agentMeta{Run: m.ID, Engine: "codex", Launch: m.LaunchID})
	return s, m, ptyd.Info{ID: "fixture-terminal", Alive: true, Agent: meta}
}

func checkOpeningPromptQueueRecovery(t *testing.T, awaitViewer bool) {
	t.Helper()
	s, m, info := openingQueueFixture(t)
	info.AwaitingViewer = awaitViewer
	terms := map[string]ptyd.Info{m.ID: info}
	stubQueueTerminals(t, terms)
	q := mustRunQueue(t, s.queue, m.ID)
	defer s.queue.release(m.ID, q)
	if err := q.beginStart(m.ID, queueItem{Text: "first prompt", Submit: true, Source: "quick-command"}); err != nil {
		t.Fatal(err)
	}
	var delivered []string
	s.Native = nativeHandoffFunc(func(_ context.Context, msg NativeMessage) (bool, error) {
		delivered = append(delivered, msg.Text)
		return true, nil
	})
	var screen ptyd.Screen
	old := resumeScreen
	resumeScreen = func(*Server, string) (ptyd.Screen, error) { return screen, nil }
	t.Cleanup(func() { resumeScreen = old })
	res, err := s.Deliver(m.ID, "second prompt", DeliverOptions{Submit: true, Source: "chat", User: true})
	if err != nil || res.Delivered || res.Queue.Pending != 2 || len(delivered) != 0 {
		t.Fatalf("follow-up before readiness: %+v, %v, handoffs: %q", res, err, delivered)
	}
	var recovered runQueue
	if err := recovered.load(m.ID); err != nil || !recovered.starting || !recovered.startWaitDone {
		t.Fatalf("reloaded queue lost its startup hold: %v", err)
	}
	for _, when := range []string{"now", "interrupt"} {
		if _, err := s.Deliver(m.ID, "unsafe before readiness", DeliverOptions{When: when, Submit: true, User: true}); err == nil {
			t.Fatalf("%s bypassed startup", when)
		}
	}
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/api/agents/"+m.ID+"/queue/flush", nil)
	r.SetPathValue("run", m.ID)
	s.sendQueue(w, r, "")
	if w.Code != http.StatusConflict || len(delivered) != 0 {
		t.Fatalf("flush bypassed startup: %d %s %q", w.Code, w.Body, delivered)
	}
	drain := func(want int) {
		t.Helper()
		if n, err := s.queue.deliverReady(m.ID, terms); err != nil || n != want {
			t.Fatalf("delivered %d items, want %d: %v", n, want, err)
		}
	}
	drain(0)
	q.finishStart(false)
	if awaitViewer {
		screen = ptyd.Screen{Lines: []string{"› "}, CursorX: 2}
		drain(0) // a waiting viewer owns the hold even with a prompt-shaped screen
		info.AwaitingViewer = false
		info.CLIStartedAt = time.Now()
		info.InputAt = info.CLIStartedAt.Add(time.Millisecond)
		terms[m.ID] = info
		screen = ptyd.Screen{}
	}
	drain(0) // completion of the wait alone is insufficient
	screen = ptyd.Screen{Lines: []string{"› "}, CursorX: 2}
	drain(2)
	drain(0)
	if !slices.Equal(delivered, []string{"first prompt", "second prompt"}) {
		t.Fatalf("native handoffs in order: %q", delivered)
	}
	var reloaded runQueue
	if err := reloaded.load(m.ID); err != nil || len(reloaded.doc.Items) != 2 || pendingCount(reloaded.doc.Items) != 0 {
		t.Fatalf("delivery receipts were not durable: %+v (%v)", reloaded.doc.Items, err)
	}
}

func TestOpeningPromptSurvivesAgentExit(t *testing.T) {
	s, m, info := openingQueueFixture(t)
	stubScreen(t, ptyd.Screen{Lines: []string{"› "}, CursorX: 2}, nil)
	terms := map[string]ptyd.Info{m.ID: info}
	stubQueueTerminals(t, terms)
	s.Native = nativeHandoffFunc(func(context.Context, NativeMessage) (bool, error) {
		t.Fatal("native handoff reached the exited launch")
		return false, nil
	})
	q := mustRunQueue(t, s.queue, m.ID)
	defer s.queue.release(m.ID, q)
	if err := q.beginStart(m.ID, queueItem{Text: "first prompt", Submit: true, Source: "quick-command"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Deliver(m.ID, "second prompt", DeliverOptions{Submit: true, User: true}); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if err := store.Write(m.ID, "runtime.json", model.Runtime{LaunchID: m.LaunchID, Exited: &now}); err != nil {
		t.Fatal(err)
	}
	q.finishStart(false)
	if n, err := s.queue.deliverReady(m.ID, terms); n != 0 || err != nil {
		t.Fatalf("drain after CLI exit with PTY alive: %d %v", n, err)
	}
	if _, err := s.Deliver(m.ID, "after exit", DeliverOptions{Submit: true, Source: "chat", User: true}); err == nil || !strings.Contains(err.Error(), "已退出") {
		t.Fatalf("immediate send after exit: %v", err)
	}
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/api/agents/"+m.ID+"/queue", nil)
	r.SetPathValue("run", m.ID)
	s.getQueue(w, r)
	var v queueView
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil || w.Code != http.StatusOK || !v.Ended || v.Pending != 2 || len(v.Sent) != 0 {
		t.Fatalf("queue after exit: %d %s (%v)", w.Code, w.Body, err)
	}
	var reloaded runQueue
	if err := reloaded.load(m.ID); err != nil || len(reloaded.doc.Items) != 2 || reloaded.doc.Items[0].Text != "first prompt" || reloaded.doc.Items[1].Text != "second prompt" {
		t.Fatalf("retained queue after exit: %+v (%v)", reloaded.doc.Items, err)
	}
}

func TestOpeningPromptUnknownNativeHandoffKeepsTail(t *testing.T) {
	s, m, info := openingQueueFixture(t)
	stubScreen(t, ptyd.Screen{Lines: []string{"› "}, CursorX: 2}, nil)
	terms := map[string]ptyd.Info{m.ID: info}
	var calls []string
	s.Native = nativeHandoffFunc(func(_ context.Context, msg NativeMessage) (bool, error) {
		calls = append(calls, msg.Text)
		return false, errors.New("fixture lost acknowledgement")
	})
	q := mustRunQueue(t, s.queue, m.ID)
	defer s.queue.release(m.ID, q)
	if err := q.beginStart(m.ID, queueItem{Text: "first prompt", Submit: true, Source: "quick-command"}); err != nil {
		t.Fatal(err)
	}
	appendQueueItem(t, q, m.ID, queueItem{ID: "second", Text: "second prompt", Submit: true})
	q.finishStart(true)
	for range 2 {
		if n, err := s.queue.deliverReady(m.ID, terms); err != nil || n != 0 {
			t.Fatalf("unconfirmed native handoff counted as a send: %d %v", n, err)
		}
	}
	reloaded := loadSavedQueue(t, m.ID)
	items := reloaded.doc.Items
	if !slices.Equal(calls, []string{"first prompt"}) || len(items) != 2 || items[0].Native == nil || items[0].Native.State != nativeUnknown || items[1].ID != "second" || len(reloaded.doc.Sent) != 0 {
		t.Fatalf("unknown head or queued tail was lost: calls=%q items=%+v sent=%v", calls, items, reloaded.doc.Sent)
	}
}

func TestTimedOutOpeningPromptKeepsUnhookedComposerGuard(t *testing.T) {
	screens := newGeminiScreens(t, "3-dialog")
	h := &queueHub{s: &Server{}}
	q := &runQueue{starting: true, startWaitDone: true}
	target := target{engine: "other", prompt: "gemini", name: "Gemini CLI", info: ptyd.Info{ID: "fixture-terminal", Alive: true}}
	target.wait = h.promptWait(target, false)
	if !h.maybeClearTimedOutStarting(q, target) || autoHold(target, q.doc, time.Now()) == "" {
		t.Fatal("timeout bypassed the Gemini dialog guard")
	}
	screens.set("1-empty", "")
	target.wait = h.promptWait(target, false)
	if hold := autoHold(target, q.doc, time.Now()); hold != "" {
		t.Fatalf("Gemini's empty composer stayed held: %s", hold)
	}
}

func TestCreateAgentOpeningPromptOrder(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, scenario := range []string{"slow", "timeout", "viewer", "exit"} {
		t.Run(scenario, func(t *testing.T) {
			oldTimeout, oldIdle, oldSettle := forkReadyTimeout, forkIdle, queueSettle
			t.Cleanup(func() { forkReadyTimeout, forkIdle, queueSettle = oldTimeout, oldIdle, oldSettle })
			queueSettle = 100 * time.Millisecond // the recorder emits no turn events
			if scenario == "slow" {
				forkIdle = 200 * time.Millisecond
			}
			if scenario == "timeout" {
				forkReadyTimeout = 150 * time.Millisecond
			}
			e := newEnvWith(t, fastTiming())
			fakeAgent(t, e)
			writeExec(t, filepath.Join(filepath.Dir(e.s.Exe), "fakecodex"), `#!/bin/sh
stty raw -echo
printf 'starting\r\n'
while [ ! -f "$LOOM_RUN_DIR/ready" ]; do
    [ ! -f "$LOOM_RUN_DIR/exit" ] || exit 17
    sleep .02
done
printf '› '
exec cat > "$LOOM_RUN_DIR/in.log"
`)
			write(t, filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom", "config.json"), `{"profiles":[{"name":"Fake Codex","engine":"codex","command":"fakecodex"}]}`)
			if scenario == "viewer" {
				write(t, e.s.Exe, fmt.Sprintf("#!/bin/sh\nexec %q -test.run=^TestChatModelViewerWrapper$ -- \"$@\"\n", os.Args[0]))
				e.s.AgentEnv = func(model.Manifest) ([]string, error) {
					return []string{"CHAT_MODEL_VIEWER_WRAPPER=1", "CHAT_MODEL_VIEWER_SOCKET=" + e.s.PTY.Socket, "LOOM_REPLY_HOOK_CHILD=1"}, nil
				}
			}
			root, _ := e.repos()
			var term terminalView
			e.api(http.MethodPost, "/api/agents", agentRequest{WS: e.workspace(root), CWD: root, Profile: "Fake Codex", Prompt: "first prompt", AwaitViewer: scenario == "viewer"}, &term)
			run := term.Agent.Run
			dir, err := store.Dir(run)
			if err != nil {
				t.Fatal(err)
			}
			var res DeliverResult
			e.api(http.MethodPost, "/api/agents/"+run+"/queue", map[string]any{"text": "second prompt", "submit": true, "source": "chat"}, &res)
			if res.Delivered || len(res.Queue.Items) != 2 || res.Queue.Items[0].Text != "first prompt" || res.Queue.Items[1].Text != "second prompt" {
				t.Fatalf("follow-up did not queue behind the opening prompt: %+v", res)
			}
			if scenario == "slow" || scenario == "timeout" {
				q := mustRunQueue(t, e.s.queue, run)
				defer e.s.queue.release(run, q)
				eventually(t, "startup without a native prompt retains both messages", func() bool {
					q.mu.Lock()
					defer q.mu.Unlock()
					return q.starting && q.startWaitDone && len(q.doc.Items) == 2
				})
			}
			if scenario == "exit" {
				write(t, filepath.Join(dir, "exit"), "")
				eventually(t, "CLI exits before becoming ready", func() bool {
					info, err := e.s.PTY.Get(term.ID)
					return err == nil && !info.Alive && info.ExitCode != nil && *info.ExitCode == 17
				})
				v := getQueue(t, e, run)
				if !v.Ended || v.Pending != 2 || len(v.Sent) != 0 {
					t.Fatalf("startup exit lost or confirmed queued messages: %+v", v)
				}
				return
			}
			if scenario == "viewer" {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				stream, info, err := e.s.PTY.AttachWithContext(ctx, term.ID, ptyd.AttachOptions{Flow: true})
				if err != nil {
					t.Fatal(err)
				}
				defer stream.Close()
				if !info.AwaitingViewer || !info.CLIStartedAt.IsZero() {
					t.Fatal("CLI started before the viewer")
				}
				for {
					_, ev, err := stream.Next()
					if err != nil {
						t.Fatal(err)
					}
					if ev != nil && ev.Viewer != nil {
						if err := stream.ViewerReady(ev.Viewer); err != nil {
							t.Fatal(err)
						}
						break
					}
				}
			}
			write(t, filepath.Join(dir, "ready"), "")
			want := ps + "first prompt" + pe + "\r" + ps + "second prompt" + pe + "\r"
			stayLog(t, filepath.Join(dir, "in.log"), want, 200*time.Millisecond)
		})
	}
}
