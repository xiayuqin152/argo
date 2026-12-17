package server

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/state"
	"loom/internal/agent/store"
	"loom/internal/procid"
	"loom/internal/ptyd"
	"loom/internal/sessions"
)

func TestR30RepaintRecoversPromptlessScreenAndGuardsPostPaste(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{LoadEvery: time.Millisecond, PollEvery: time.Hour, QueueEvery: time.Hour, EnterDelay: time.Millisecond, KnownEnterDelay: time.Millisecond})
	root, _ := e.repos()
	ws := e.workspace(root)

	var term terminalView
	e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": ws, "cwd": root, "command": []string{"/bin/sh", "-c", "sleep 60"}}, &term)

	origScreen := resumeScreen
	origRepaint := repaintTerminal
	origSettle := repaintSettleMax
	origCooldown := repaintCooldown
	t.Cleanup(func() {
		resumeScreen = origScreen
		repaintTerminal = origRepaint
		repaintSettleMax = origSettle
		repaintCooldown = origCooldown
	})
	repaintSettleMax = 80 * time.Millisecond
	repaintCooldown = 500 * time.Millisecond

	rule := strings.Repeat("─", 40)
	repairedClaude := ptyd.Screen{Lines: []string{rule, "❯ ", rule, "  status"}, CursorX: 2, CursorY: 1}
	promptlessDialog := ptyd.Screen{Lines: []string{"Esc to cancel"}, CursorX: 0, CursorY: 0}
	blankScreen := ptyd.Screen{Lines: []string{"", ""}, CursorX: 0, CursorY: 0}

	// 1. screenTakesInputFor Stage 1 repaints once on promptless screen and recovers.
	var repainted atomic.Bool
	var repaintCalls atomic.Int32
	repaintTerminal = func(_ *Server, _ string) error {
		repaintCalls.Add(1)
		repainted.Store(true)
		return nil
	}
	resumeScreen = func(_ *Server, _ string) (ptyd.Screen, error) {
		if repainted.Load() {
			return repairedClaude, nil
		}
		return blankScreen, nil
	}
	if err := e.s.screenTakesInputFor(term.ID, "claude", errAgentWaiting, false, true); err != nil {
		t.Fatalf("Stage 1 failed to recover after repaint: %v", err)
	}
	if repaintCalls.Load() != 1 {
		t.Fatalf("Stage 1 repaint calls = %d, want 1", repaintCalls.Load())
	}

	// 2. Cooldown prevents immediate second repaint on the same terminal.
	repainted.Store(false)
	if err := e.s.screenTakesInputFor(term.ID, "claude", errAgentWaiting, false, true); err == nil {
		t.Fatal("expected cooldown to skip immediate second repaint on blank screen")
	}
	if repaintCalls.Load() != 1 {
		t.Fatalf("cooldown broken: repaint calls = %d, want 1", repaintCalls.Load())
	}

	// 3. Stage 2 errAgentWaitingEnter NEVER repaints (even with cooldown cleared).
	repaintCooldown = 0
	repainted.Store(false)
	repaintCalls.Store(0)
	if err := e.s.screenTakesInputFor(term.ID, "claude", errAgentWaitingEnter, false, true); err == nil {
		t.Fatal("Stage 2 errAgentWaitingEnter accepted blank screen")
	}
	if repaintCalls.Load() != 0 {
		t.Fatalf("Stage 2 errAgentWaitingEnter repainted %d times, want 0", repaintCalls.Load())
	}

	// 4. screenDialogBlock: allowRepaint=true recovers promptless false dialog; allowRepaint=false never repaints.
	info, err := e.s.PTY.Get(term.ID)
	if err != nil {
		t.Fatal(err)
	}
	tgt := target{engine: "claude", info: info}
	resumeScreen = func(_ *Server, _ string) (ptyd.Screen, error) {
		if repainted.Load() {
			return repairedClaude, nil
		}
		return promptlessDialog, nil
	}
	repainted.Store(false)
	repaintCalls.Store(0)
	if perm, dialog := e.s.queue.screenDialogBlock(tgt, true, false); perm || !dialog || repaintCalls.Load() != 0 {
		t.Fatalf("post-paste screenDialogBlock = (perm=%v dialog=%v calls=%d), want dialog=true calls=0", perm, dialog, repaintCalls.Load())
	}
	if perm, dialog := e.s.queue.screenDialogBlock(tgt, true, true); perm || dialog || repaintCalls.Load() != 1 {
		t.Fatalf("pre-paste screenDialogBlock = (perm=%v dialog=%v calls=%d), want dialog=false calls=1", perm, dialog, repaintCalls.Load())
	}

	// 5. draftHold repaints once and clears stale draft.
	staleDraft := ptyd.Screen{Lines: []string{rule, "❯ stale", rule}, CursorX: 9, CursorY: 1}
	repainted.Store(false)
	repaintCalls.Store(0)
	resumeScreen = func(_ *Server, _ string) (ptyd.Screen, error) {
		if repainted.Load() {
			return repairedClaude, nil
		}
		return staleDraft, nil
	}
	if hold := e.s.queue.draftHold(tgt); hold != "" || repaintCalls.Load() != 1 {
		t.Fatalf("draftHold after repaint = (%q, calls=%d), want empty hold and 1 repaint", hold, repaintCalls.Load())
	}

	// 6. Same-screen backoff: a persistent real draft repaints at most once even after cooldown elapses.
	repaintCooldown = 10 * time.Millisecond
	realDraft := ptyd.Screen{Lines: []string{rule, "❯ real user typing", rule}, CursorX: 20, CursorY: 1}
	repaintCalls.Store(0)
	resumeScreen = func(_ *Server, _ string) (ptyd.Screen, error) {
		return realDraft, nil
	}
	time.Sleep(15 * time.Millisecond)
	if hold := e.s.queue.draftHold(tgt); hold == "" || repaintCalls.Load() != 1 {
		t.Fatalf("first draftHold on real draft = (%q, calls=%d), want hold and 1 repaint", hold, repaintCalls.Load())
	}
	time.Sleep(15 * time.Millisecond)
	if hold := e.s.queue.draftHold(tgt); hold == "" || repaintCalls.Load() != 1 {
		t.Fatalf("second draftHold after cooldown on unchanged real draft = (%q, calls=%d), want hold and NO extra SIGWINCH", hold, repaintCalls.Load())
	}
}

func TestR30WaitChatDraftDimAndVisibleEmptyCaret(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnvWith(t, Timing{LoadEvery: time.Millisecond, PollEvery: time.Hour, QueueEvery: time.Hour, EnterDelay: time.Millisecond})
	root, _ := e.repos()
	ws := e.workspace(root)
	term, m := notificationAgent(t, e, ws, root)
	expected := managedOrigin(m)

	origScreen := resumeScreen
	origRepaint := repaintTerminal
	origSettle := repaintSettleMax
	t.Cleanup(func() {
		resumeScreen = origScreen
		repaintTerminal = origRepaint
		repaintSettleMax = origSettle
	})
	repaintSettleMax = 40 * time.Millisecond
	repaintTerminal = func(*Server, string) error { return nil }

	rule := strings.Repeat("─", 40)

	// 1. Visible cursor at empty prompt caret (x=2) with dim ghost text on OLD ptyd (DimRows == nil) passes.
	resumeScreen = func(*Server, string) (ptyd.Screen, error) {
		return ptyd.Screen{
			Lines:        []string{rule, "❯ Try \"fix lint errors\"", rule, "  status"},
			CursorX:      2,
			CursorY:      1,
			CursorHidden: false,
		}, nil
	}
	if err := e.s.waitChatDraft(term.ID, expected); err != nil {
		t.Fatalf("visible empty caret with ghost suggestion rejected: %v", err)
	}

	// 2. Hidden cursor with wrapped dim ghost suggestion (DimRows populated) passes.
	resumeScreen = func(*Server, string) (ptyd.Screen, error) {
		return ptyd.Screen{
			Lines:        []string{rule, "❯ Try \"fix lint errors in", "  internal/server\"", rule, "  status"},
			CursorX:      0,
			CursorY:      0,
			CursorHidden: true,
			DimRows:      []int{1, 2},
		}, nil
	}
	if err := e.s.waitChatDraft(term.ID, expected); err != nil {
		t.Fatalf("hidden cursor with wrapped dim ghost rejected: %v", err)
	}

	// 3. Real user draft with hidden cursor still refuses after deadline.
	resumeScreen = func(*Server, string) (ptyd.Screen, error) {
		return ptyd.Screen{
			Lines:        []string{rule, "❯ my real unsent draft", rule, "  status"},
			CursorX:      0,
			CursorY:      0,
			CursorHidden: true,
		}, nil
	}
	if err := e.s.waitChatDraft(term.ID, expected); err == nil {
		t.Fatal("real draft with hidden cursor was not rejected")
	}
}

func TestR30ChatLifecycleWireContractAndBoundedBudget(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnvWith(t, Timing{LoadEvery: time.Millisecond, PollEvery: time.Hour, QueueEvery: time.Hour, EnterDelay: time.Millisecond})
	root, _ := e.repos()
	ws := e.workspace(root)

	// 1. Direct truth-table verification for all 7 rows of chatLifecycleOf.
	code137 := 137
	code0 := 0
	liveTerm, liveM := notificationAgent(t, e, ws, root)
	liveInfo, err := e.s.PTY.Get(liveTerm.ID)
	if err != nil {
		t.Fatal(err)
	}
	lcLive := e.s.chatLifecycleOf(liveInfo, "claude")
	if !lcLive.Alive || lcLive.Exited || lcLive.Released || lcLive.AwaitingViewer || lcLive.ExitCode != nil {
		t.Fatalf("row 1 live managed = %+v", lcLive)
	}
	awaitInfo := liveInfo
	awaitInfo.AwaitingViewer = true
	lcAwait := e.s.chatLifecycleOf(awaitInfo, "codex")
	if !lcAwait.Alive || lcAwait.Exited || lcAwait.Released || !lcAwait.AwaitingViewer || lcAwait.ExitCode != nil {
		t.Fatalf("row 2 awaitingViewer managed = %+v", lcAwait)
	}
	deadInfo := liveInfo
	deadInfo.Alive = false
	deadInfo.ExitCode = &code137
	lcDead := e.s.chatLifecycleOf(deadInfo, "claude")
	if lcDead.Alive || !lcDead.Exited || lcDead.Released || lcDead.AwaitingViewer || lcDead.ExitCode == nil || *lcDead.ExitCode != 137 {
		t.Fatalf("row 3 dead managed = %+v", lcDead)
	}
	releasedInfo := ptyd.Info{ID: "rel1", Alive: true, EndedAgent: liveInfo.Agent}
	lcRelNoCLI := e.s.chatLifecycleOf(releasedInfo, "")
	if lcRelNoCLI.Alive || !lcRelNoCLI.Exited || !lcRelNoCLI.Released || lcRelNoCLI.AwaitingViewer {
		t.Fatalf("row 4 released bare shell = %+v", lcRelNoCLI)
	}
	lcRelNewCLI := e.s.chatLifecycleOf(releasedInfo, "claude")
	if !lcRelNewCLI.Alive || lcRelNewCLI.Exited || lcRelNewCLI.Released {
		t.Fatalf("row 5 released with new unmanaged CLI = %+v", lcRelNewCLI)
	}
	lcPlainLive := e.s.chatLifecycleOf(ptyd.Info{ID: "sh1", Alive: true}, "")
	if !lcPlainLive.Alive || lcPlainLive.Exited || lcPlainLive.Released {
		t.Fatalf("row 6 live plain shell = %+v", lcPlainLive)
	}
	lcPlainDead := e.s.chatLifecycleOf(ptyd.Info{ID: "sh2", Alive: false, ExitCode: &code0}, "")
	if lcPlainDead.Alive || !lcPlainDead.Exited || lcPlainDead.Released || lcPlainDead.ExitCode == nil || *lcPlainDead.ExitCode != 0 {
		t.Fatalf("row 7 dead plain shell = %+v", lcPlainDead)
	}

	// 2. HTTP /chat, ?identity=1, /chat/navigation, and ?bounded=1 (<= 1 MiB!) for live vs exited managed run.
	path := providers.ClaudeTranscriptPath(providers.NativeHome(liveM), root, liveM.RootSessionID)
	bigPayload := strings.Repeat("a", 50000)
	var lines strings.Builder
	for i := 0; i < 30; i++ {
		lines.WriteString(`{"type":"assistant","uuid":"a` + string(rune('a'+i%26)) + `","message":{"content":[{"type":"text","text":"` + bigPayload + `"}]}}` + "\n")
	}
	write(t, path, lines.String())

	// Live endpoints emit alive:true and omit exited/released/awaitingViewer/exitCode.
	for _, endpoint := range []string{
		"/api/terminals/" + liveTerm.ID + "/chat",
		"/api/terminals/" + liveTerm.ID + "/chat?identity=1",
		"/api/terminals/" + liveTerm.ID + "/chat/navigation",
		"/api/terminals/" + liveTerm.ID + "/chat?bounded=1",
	} {
		w := e.do(http.MethodGet, endpoint, nil, bearer)
		if w.Code != http.StatusOK {
			t.Fatalf("%s = %d %s", endpoint, w.Code, w.Body)
		}
		if strings.Contains(endpoint, "bounded=1") && w.Body.Len() > sessions.BoundedChatBytes {
			t.Fatalf("live bounded body = %d > %d", w.Body.Len(), sessions.BoundedChatBytes)
		}
		var body map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if body["alive"] != true {
			t.Fatalf("%s alive = %#v, want true", endpoint, body["alive"])
		}
		for _, omitted := range []string{"exited", "released", "awaitingViewer", "exitCode"} {
			if _, ok := body[omitted]; ok {
				t.Fatalf("%s unexpectedly set %s = %#v", endpoint, omitted, body[omitted])
			}
		}
	}

	// Mark current launch exited in runtime.json with exit code 42.
	exitedAt := time.Now().UTC()
	code42 := 42
	if err := store.Write(liveM.ID, "runtime.json", model.Runtime{
		LaunchID: liveM.LaunchID,
		Exited:   &exitedAt,
		ExitCode: &code42,
	}); err != nil {
		t.Fatal(err)
	}
	for _, endpoint := range []string{
		"/api/terminals/" + liveTerm.ID + "/chat",
		"/api/terminals/" + liveTerm.ID + "/chat?identity=1",
		"/api/terminals/" + liveTerm.ID + "/chat/navigation",
		"/api/terminals/" + liveTerm.ID + "/chat?bounded=1",
	} {
		w := e.do(http.MethodGet, endpoint, nil, bearer)
		if w.Code != http.StatusOK {
			t.Fatalf("exited %s = %d %s", endpoint, w.Code, w.Body)
		}
		if strings.Contains(endpoint, "bounded=1") && w.Body.Len() > sessions.BoundedChatBytes {
			t.Fatalf("exited bounded body = %d > %d (strict 1 MiB invariant violated)", w.Body.Len(), sessions.BoundedChatBytes)
		}
		var body map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if body["alive"] != false || body["exited"] != true || body["exitCode"] != float64(42) {
			t.Fatalf("exited %s lifecycle = %+v", endpoint, body)
		}
		if !strings.Contains(endpoint, "identity=1") {
			items, ok := body["items"].([]any)
			if !ok || len(items) == 0 {
				t.Fatalf("exited %s dropped readable transcript history: %+v", endpoint, body)
			}
		}
	}

	// Exited managed run with missing transcript returns waiting without fresh/writable.
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	var deadMissing map[string]any
	e.api(http.MethodGet, "/api/terminals/"+liveTerm.ID+"/chat", nil, &deadMissing)
	if deadMissing["alive"] != false || deadMissing["exited"] != true || deadMissing["waiting"] != "当前终端或 CLI 已退出" || deadMissing["fresh"] != nil || deadMissing["writable"] != nil {
		t.Fatalf("exited missing transcript = %+v", deadMissing)
	}

	// 3. RC-6: origin.Valid() with empty path unlocks composer on live terminal, waits on dead terminal.
	var liveShell terminalView
	e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": ws, "cwd": root, "command": []string{"/bin/sh", "-c", "sleep 60"}}, &liveShell)
	origLive := chatLiveUnmanagedIdentity
	t.Cleanup(func() { chatLiveUnmanagedIdentity = origLive })
	boundOrigin := terminalAgentIdentity{
		Engine:  "claude",
		Session: "empty-path-session-1",
		PID:     os.Getpid(),
		Start:   procid.Start(os.Getpid()),
		Started: time.Now().UTC(),
	}
	chatLiveUnmanagedIdentity = func(*Server, ptyd.Info) (string, string, string, terminalAgentIdentity, string) {
		return "claude", "claude", "Claude", boundOrigin, ""
	}
	var emptyPathChat map[string]any
	e.api(http.MethodGet, "/api/terminals/"+liveShell.ID+"/chat", nil, &emptyPathChat)
	if emptyPathChat["fresh"] != true || emptyPathChat["alive"] != true || emptyPathChat["waiting"] != nil || emptyPathChat["identity"] == nil {
		t.Fatalf("live origin.Valid() with empty path = %+v, want fresh=true alive=true identity without waiting", emptyPathChat)
	}
	var emptyPathBounded sessions.BoundedChatPage
	e.api(http.MethodGet, "/api/terminals/"+liveShell.ID+"/chat?bounded=1", nil, &emptyPathBounded)
	if !emptyPathBounded.Fresh || emptyPathBounded.Alive == nil || !*emptyPathBounded.Alive || !emptyPathBounded.Identity.Valid() {
		t.Fatalf("live bounded origin.Valid() with empty path = %+v", emptyPathBounded)
	}

	// 4. terminalView exposes awaitingViewer when Info.AwaitingViewer is true.
	vAwait := e.s.terminalViewCachedWithPID(context.Background(), awaitInfo, 0, nil, time.Now())
	if !vAwait.AwaitingViewer {
		t.Fatal("terminalView.AwaitingViewer was false when info.AwaitingViewer was true")
	}
	rawTV, _ := json.Marshal(vAwait)
	if !strings.Contains(string(rawTV), `"awaitingViewer":true`) {
		t.Fatalf("terminalView JSON missing awaitingViewer: %s", rawTV)
	}
}

func TestR30AwaitingViewerQueueingAndStartingSelfHeal(t *testing.T) {
	if isolate(t) {
		return
	}
	stubScreen(t, idleScreen, nil)
	timing := fastTiming()
	timing.QueueEvery = time.Hour
	e := newEnvWith(t, timing)
	fakeAgent(t, e)
	root, _ := e.repos()
	ws := e.workspace(root)
	run, _, _, logPath := queueAgent(t, e, ws, root)
	terms, err := e.s.agentTerminals()
	if err != nil {
		t.Fatal(err)
	}
	realInfo := terms[run]

	// 1. AwaitingViewer && Alive: when:"auto" queues with note instead of 409; when:"now" still refuses 409.
	awaitInfo := realInfo
	awaitInfo.AwaitingViewer = true
	awaitTerms := map[string]ptyd.Info{run: awaitInfo}
	q, err := e.s.queue.get(run)
	if err != nil {
		t.Fatal(err)
	}
	tAwait, err := e.s.queue.targetOf(run, awaitTerms)
	if err != nil || !tAwait.awaitingViewer || tAwait.hold == "" {
		t.Fatalf("targetOf(AwaitingViewer) = (%+v, %v), want awaitingViewer=true and non-empty hold", tAwait, err)
	}
	e.s.queue.release(run, q)

	// Test through queueHub directly with synthetic AwaitingViewer target via Deliver:
	// Temporarily wrap PTY? Simpler: exercise Deliver with a fake ptyd socket that sets AwaitingViewer=true,
	// AND verify maybeClearTimedOutStarting + deliverReady directly on real run!
	t.Run("maybeClearTimedOutStarting", func(t *testing.T) {
		q, err := e.s.queue.get(run)
		if err != nil {
			t.Fatal(err)
		}
		defer e.s.queue.release(run, q)

		// While AwaitingViewer=true, starting stays latched even when startWaitDone=true.
		q.mu.Lock()
		q.starting = true
		q.startWaitDone = true
		if e.s.queue.maybeClearTimedOutStarting(q, tAwait) || !q.starting {
			q.mu.Unlock()
			t.Fatal("maybeClearTimedOutStarting cleared starting while AwaitingViewer=true")
		}
		// While startWaitDone=false (waitReady still running), starting stays latched.
		q.startWaitDone = false
		tReady, err := e.s.queue.targetOf(run, terms)
		if err != nil {
			q.mu.Unlock()
			t.Fatal(err)
		}
		if e.s.queue.maybeClearTimedOutStarting(q, tReady) || !q.starting {
			q.mu.Unlock()
			t.Fatal("maybeClearTimedOutStarting cleared starting before waitReady finished")
		}
		// Once startWaitDone=true and live screen proves prompt open, self-heals!
		q.startWaitDone = true
		if !e.s.queue.maybeClearTimedOutStarting(q, tReady) || q.starting || q.startWaitDone {
			q.mu.Unlock()
			t.Fatal("maybeClearTimedOutStarting failed to self-heal on live prompt")
		}
		// Dead run with startWaitDone=true also clears starting so q unpins from h.runs.
		q.starting = true
		q.startWaitDone = true
		deadT := tReady
		deadT.info.Alive = false
		deadT.hold = "Agent 的终端已退出"
		if !e.s.queue.maybeClearTimedOutStarting(q, deadT) || q.starting {
			q.mu.Unlock()
			t.Fatal("maybeClearTimedOutStarting failed to clear starting on dead run")
		}
		q.mu.Unlock()
	})

	// 2. End-to-end deliverReady self-heals timed-out q.starting and delivers queued opening message.
	q, err = e.s.queue.get(run)
	if err != nil {
		t.Fatal(err)
	}
	q.mu.Lock()
	q.starting = true
	q.startWaitDone = true
	q.doc.Items = []queueItem{{ID: "opening-1", Text: "self healed opening", Submit: true, Created: time.Now().UTC()}}
	if err := q.save(run); err != nil {
		q.mu.Unlock()
		t.Fatal(err)
	}
	q.mu.Unlock()
	e.s.queue.release(run, q)

	n, err := e.s.queue.deliverReady(run, terms)
	if err != nil || n != 1 {
		t.Fatalf("deliverReady self-heal = (%d, %v), want (1, nil)", n, err)
	}
	waitLog(t, logPath, ps+"self healed opening"+pe+"\r")
}

func TestR30DeliverAwaitingViewerAutoQueuesAndDeadChatRefuses409(t *testing.T) {
	if isolate(t) {
		return
	}
	m := model.Manifest{
		ID:       store.NewID(),
		Version:  1,
		Created:  time.Now().UTC(),
		LaunchID: "launch-1",
		Profile:  model.Profile{Name: "Codex", Engine: "codex"},
	}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	agentJSON, _ := json.Marshal(agentMeta{Run: m.ID, Launch: m.LaunchID, Profile: "Codex", Engine: "codex"})

	// Fake ptyd socket serving List/Get with configurable terminal Info.
	var currentInfo atomic.Pointer[ptyd.Info]
	currentInfo.Store(&ptyd.Info{
		ID:             "t-await",
		WS:             "ws1",
		Alive:          true,
		AwaitingViewer: true,
		Agent:          agentJSON,
	})
	sock := filepath.Join(t.TempDir(), ptyd.SocketName)
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				var hello ptyd.Request
				if kind, payload, err := ptyd.ReadFrame(conn); err != nil || kind != ptyd.FrameJSON || json.Unmarshal(payload, &hello) != nil {
					return
				}
				_ = ptyd.WriteJSON(conn, ptyd.Response{OK: true, Version: ptyd.Version, PID: os.Getpid()})
				for {
					kind, payload, err := ptyd.ReadFrame(conn)
					if err != nil || kind != ptyd.FrameJSON {
						return
					}
					var req ptyd.Request
					if json.Unmarshal(payload, &req) != nil {
						return
					}
					info := *currentInfo.Load()
					switch req.Op {
					case "list":
						_ = ptyd.WriteJSON(conn, ptyd.Response{OK: true, Terminals: []ptyd.Info{info}})
					case "get":
						_ = ptyd.WriteJSON(conn, ptyd.Response{OK: true, Terminal: &info})
					default:
						_ = ptyd.WriteJSON(conn, ptyd.Response{OK: false, Error: "unexpected op " + req.Op})
					}
				}
			}()
		}
	}()

	s := &Server{
		ctx: context.Background(),
		PTY: &ptyd.Client{Socket: sock},
	}
	s.agents = newAgentHub(s)
	s.queue = newQueueHub(s)
	t.Cleanup(func() { s.queue.untext() })

	// 1. AwaitingViewer && Alive + when:"auto" queues cleanly with note instead of 409.
	res, err := s.Deliver(m.ID, "first chat msg", DeliverOptions{Submit: true, When: "auto", User: true, Source: "chat"})
	if err != nil || res.Delivered || res.Item == nil || res.Note == "" {
		t.Fatalf("Deliver(auto, AwaitingViewer) = (%+v, %v), want queued with note", res, err)
	}
	// when:"now" still refuses with 409/notSent.
	if _, err := s.Deliver(m.ID, "now msg", DeliverOptions{Submit: true, When: "now", User: true, Source: "chat"}); err == nil || !isNotSent(err) {
		t.Fatalf("Deliver(now, AwaitingViewer) err = %v, want notSent refusal", err)
	}

	// 2. Dead terminal + Chat UI when:"auto" refuses even when an earlier item sits in the dead queue.
	currentInfo.Store(&ptyd.Info{
		ID:    "t-await",
		WS:    "ws1",
		Alive: false,
		Agent: agentJSON,
	})
	if _, err := s.Deliver(m.ID, "dead chat msg", DeliverOptions{Submit: true, When: "auto", User: true, Source: "chat"}); err == nil || !isNotSent(err) {
		t.Fatalf("Deliver(auto, chat, dead with existing item) err = %v, want notSent refusal", err)
	}
}

func TestR30TerminalExitedNotSentPreVsPostPaste(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{LoadEvery: time.Millisecond, PollEvery: time.Hour, QueueEvery: time.Hour, EnterDelay: 120 * time.Millisecond, KnownEnterDelay: 120 * time.Millisecond})
	root, _ := e.repos()
	ws := e.workspace(root)

	// 1. Pre-paste terminal_exited -> HTTP 409 WITH notSent:true.
	var deadTerm terminalView
	e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": ws, "cwd": root, "command": []string{"/bin/sh", "-c", "exit 0"}}, &deadTerm)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if info, err := e.s.PTY.Get(deadTerm.ID); err == nil && !info.Alive {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	w := e.do(http.MethodPost, "/api/terminals/"+deadTerm.ID+"/input", map[string]any{"data": "hello", "submit": false}, bearer)
	if w.Code != http.StatusConflict {
		t.Fatalf("pre-paste terminal_exited = %d %s, want 409", w.Code, w.Body)
	}
	assertNotSent(t, w, true)

	// 2. Post-paste terminal_exited (process exits right after receiving paste in raw mode, before Enter) -> HTTP 409 WITHOUT notSent:true.
	var exitOnRead terminalView
	e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": ws, "cwd": root, "command": []string{"/bin/sh", "-c", "stty raw -echo; echo READY; dd bs=1 count=1 >/dev/null 2>&1; exit 0"}}, &exitOnRead)
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if sc, err := e.s.PTY.Screen(exitOnRead.ID); err == nil && strings.Contains(strings.Join(sc.Lines, "\n"), "READY") {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	w = e.do(http.MethodPost, "/api/terminals/"+exitOnRead.ID+"/input", map[string]any{"data": "x", "submit": true}, bearer)
	if w.Code != http.StatusConflict {
		t.Fatalf("post-paste terminal_exited = %d %s, want 409", w.Code, w.Body)
	}
	assertNotSent(t, w, false)
}

func TestR30StaleErrorChatAutoResume(t *testing.T) {
	if isolate(t) {
		return
	}
	stubScreen(t, idleScreen, nil)
	e := newEnvWith(t, fastTiming())
	fakeAgent(t, e)
	root, _ := e.repos()
	ws := e.workspace(root)
	run, launch, session, logPath := queueAgent(t, e, ws, root)
	t.Setenv("LOOM_RUN_ID", run)
	t.Setenv("LOOM_LAUNCH_ID", launch)

	sendHook(t, map[string]any{"hook_event_name": "SessionStart", "session_id": session})
	sendHook(t, map[string]any{"hook_event_name": "UserPromptSubmit", "session_id": session})
	sendHook(t, map[string]any{"hook_event_name": "StopFailure", "session_id": session, "error": "rate_limit", "last_assistant_message": "429"})
	waitCard(t, e, ws, run, func(c agentCard) bool { return c.State == state.Error })

	// Non-chat sources ("composer") still queue on state.Error; interactive chat
	// sources ("chat", "ios") resume on a clean idle prompt (see also
	// TestMobileIOSErrorAutoResumeAtIdlePrompt).
	var composerRes DeliverResult
	e.api(http.MethodPost, "/api/agents/"+run+"/queue", map[string]any{
		"text": "from composer", "submit": true, "when": "auto", "source": "composer",
	}, &composerRes)
	if composerRes.Delivered || composerRes.Item == nil {
		t.Fatalf("composer auto on state.Error = %+v, want queued", composerRes)
	}
	// Withdraw composer item so queue is empty for interactive Chat UI test.
	e.api(http.MethodDelete, "/api/agents/"+run+"/queue/"+composerRes.Item.ID, nil, nil)

	// Interactive Chat UI send with dialog on screen still queues instead of writing into dialog.
	stubScreen(t, ptyd.Screen{Lines: []string{"❯ ", "Do you want to proceed?", "❯ 1. Yes", "  2. No"}, CursorX: 0, CursorY: 2}, nil)
	var dialogRes DeliverResult
	e.api(http.MethodPost, "/api/agents/"+run+"/queue", map[string]any{
		"text": "chat while dialog", "submit": true, "when": "auto", "source": "chat",
	}, &dialogRes)
	if dialogRes.Delivered || dialogRes.Item == nil {
		t.Fatalf("chat auto on state.Error with dialog = %+v, want queued", dialogRes)
	}
	e.api(http.MethodDelete, "/api/agents/"+run+"/queue/"+dialogRes.Item.ID, nil, nil)

	// Interactive Chat UI send on clean idle prompt delivers directly!
	stubScreen(t, idleScreen, nil)
	var chatRes DeliverResult
	e.api(http.MethodPost, "/api/agents/"+run+"/queue", map[string]any{
		"text": "resume from chat", "submit": true, "when": "auto", "source": "chat",
	}, &chatRes)
	if !chatRes.Delivered {
		t.Fatalf("chat auto on state.Error with clean idle screen = %+v, want Delivered=true", chatRes)
	}
	waitLog(t, logPath, ps+"resume from chat"+pe+"\r")

	// A rapid second Chat UI send before the first turn updates state/rev queues instead of colliding!
	var rapidRes DeliverResult
	e.api(http.MethodPost, "/api/agents/"+run+"/queue", map[string]any{
		"text": "rapid follow-up", "submit": true, "when": "auto", "source": "chat",
	}, &rapidRes)
	if rapidRes.Delivered || rapidRes.Item == nil {
		t.Fatalf("rapid second chat auto during justSubmitted = %+v, want queued", rapidRes)
	}
}

func TestR30ManagedStaleWorkflowAndIdlePromptAskClearing(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnvWith(t, Timing{LoadEvery: time.Hour, PollEvery: time.Hour, QueueEvery: time.Hour, EnterDelay: time.Millisecond})
	root, _ := e.repos()
	ws := e.workspace(root)

	// 1. Managed Claude run with stale WorkflowRunning (>10m), lead Done, clean idle screen -> settles to Done.
	termWF, mWF := notificationAgent(t, e, ws, root)
	infoWF, err := e.s.PTY.Get(termWF.ID)
	if err != nil {
		t.Fatal(err)
	}
	// Keep real infoWF.PID (>0) with live children: staleAt predates infoWF.Created
	// (resumed launch), so this launch's own children must not block settling the
	// orphaned workflow from the prior launch.
	staleAt := time.Now().UTC().Add(-15 * time.Minute)
	doneAt := time.Now().UTC().Add(-12 * time.Minute)

	entryWF, err := e.s.agents.entry(mWF.ID)
	if err != nil {
		t.Fatal(err)
	}
	entryWF.mu.Lock()
	entryWF.snap = model.Snapshot{
		Revision: "wf-stale-rev-1",
		Agents: []model.Agent{
			{ID: "lead", Status: model.Done, StatusAt: doneAt},
			{ID: "worker-1", ParentID: "lead", Workflow: "wf-1", Status: model.Active, StatusAt: staleAt},
		},
		Workflows: []model.Workflow{
			{ID: "wf-1", Name: "deploy", Status: model.WorkflowRunning, Started: staleAt, Updated: staleAt},
		},
	}
	entryWF.loadedAt = time.Now()
	if !entryWF.loaded() {
		close(entryWF.ready)
	}
	entryWF.mu.Unlock()

	// Banner on screen keeps workflow Working.
	stubScreen(t, ptyd.Screen{Lines: []string{"* Waiting for 1 workflow to finish…", "❯ "}, CursorX: 2, CursorY: 1}, nil)
	vBanner, _, err := e.s.agents.teamWithInfo(mWF.ID, termWF.ID, &infoWF, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if vBanner.State != state.Working {
		t.Fatalf("with live workflow banner: state = %s, want working", vBanner.State)
	}

	// Clean idle screen settles stale workflow to Done & WorkflowStopped.
	entryWF.mu.Lock()
	entryWF.track = state.Tracker{}
	entryWF.mu.Unlock()
	infoWF.OutputAt = time.Now().UTC() // bust staleWorkflow cache
	stubScreen(t, idleScreen, nil)
	vSettled, _, err := e.s.agents.teamWithInfo(mWF.ID, termWF.ID, &infoWF, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if vSettled.State != state.Done {
		t.Fatalf("stale managed workflow on clean idle screen: state = %s, want done", vSettled.State)
	}
	if len(vSettled.Workflows) != 1 || vSettled.Workflows[0].Status != model.WorkflowStopped {
		t.Fatalf("stale managed workflow view = %+v, want stopped", vSettled.Workflows)
	}

	// 2. Notification(idle_prompt) after stale ask clears Waiting ONLY when screen corroborates clean idle prompt.
	termAsk, mAsk := notificationAgent(t, e, ws, root)
	infoAsk, err := e.s.PTY.Get(termAsk.ID)
	if err != nil {
		t.Fatal(err)
	}
	askAt := time.Now().UTC().Add(-2 * time.Minute)
	idleAt := time.Now().UTC().Add(-30 * time.Second)
	entryAsk, err := e.s.agents.entry(mAsk.ID)
	if err != nil {
		t.Fatal(err)
	}
	entryAsk.mu.Lock()
	entryAsk.snap = model.Snapshot{
		Revision:     "ask-idle-rev-1",
		IdlePromptAt: idleAt,
		Agents: []model.Agent{
			{
				ID:       "lead",
				Status:   model.Waiting,
				StatusAt: askAt,
				Ask:      &model.Ask{ID: "perm-1", Kind: "permission", Text: "Run bash?", At: askAt},
			},
		},
	}
	entryAsk.loadedAt = time.Now()
	if !entryAsk.loaded() {
		close(entryAsk.ready)
	}
	entryAsk.mu.Unlock()

	// Screen read error stays fail-closed (Waiting).
	stubScreen(t, ptyd.Screen{}, errors.New("screen unavailable"))
	vErr, _, err := e.s.agents.teamWithInfo(mAsk.ID, termAsk.ID, &infoAsk, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if vErr.State != state.Waiting || len(vErr.Asks) != 1 {
		t.Fatalf("screen error must keep Waiting: state=%s asks=%d", vErr.State, len(vErr.Asks))
	}

	// Active permission dialog stays Waiting.
	entryAsk.mu.Lock()
	entryAsk.idlePrompt = idlePromptCheck{}
	entryAsk.mu.Unlock()
	stubScreen(t, ptyd.Screen{Lines: []string{"Do you want to proceed?", "❯ 1. Yes", "  2. No"}, CursorX: 0, CursorY: 1}, nil)
	vPerm, _, err := e.s.agents.teamWithInfo(mAsk.ID, termAsk.ID, &infoAsk, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if vPerm.State != state.Waiting || len(vPerm.Asks) != 1 {
		t.Fatalf("permission dialog on screen must keep Waiting: state=%s asks=%d", vPerm.State, len(vPerm.Asks))
	}

	// Dead terminal's frozen last screen must NOT clear waiting asks.
	deadAskInfo := infoAsk
	deadAskInfo.Alive = false
	entryAsk.mu.Lock()
	entryAsk.idlePrompt = idlePromptCheck{}
	entryAsk.mu.Unlock()
	stubScreen(t, idleScreen, nil)
	vDeadAsk, _, err := e.s.agents.teamWithInfo(mAsk.ID, termAsk.ID, &deadAskInfo, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if vDeadAsk.State != state.Waiting || len(vDeadAsk.Asks) != 1 {
		t.Fatalf("dead terminal must keep Waiting: state=%s asks=%d", vDeadAsk.State, len(vDeadAsk.Asks))
	}

	// Clean idle screen on live terminal corroborates idle_prompt -> clears ask and settles to Done!
	entryAsk.mu.Lock()
	entryAsk.idlePrompt = idlePromptCheck{}
	entryAsk.mu.Unlock()
	stubScreen(t, idleScreen, nil)
	vClean, _, err := e.s.agents.teamWithInfo(mAsk.ID, termAsk.ID, &infoAsk, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if vClean.State != state.Done || len(vClean.Asks) != 0 {
		t.Fatalf("clean idle screen after idle_prompt = (state=%s asks=%d), want Done and 0 asks", vClean.State, len(vClean.Asks))
	}
}

func TestR30ProbeDegradedPreservesLiveManualSession(t *testing.T) {
	var obs Server
	selfPID := os.Getpid()
	selfStart := procid.Start(selfPID)
	info := ptyd.Info{ID: "t-codex", PID: selfPID, Alive: true, InputAt: time.Now().UTC()}
	cached := providers.ManualSession{
		Engine:       "codex",
		ID:           "0195c123-4567-7890-abcd-ef0123456789",
		PID:          selfPID,
		ProcessStart: selfStart,
		CWD:          t.TempDir(),
		Transcript:   "/tmp/rollout.jsonl",
		Binding:      "process-fd",
	}
	obs.terminalObservations.noteManualSession(info, "codex", selfPID, selfStart, cached)

	// Advance InputAt so the cache fast-path expires and load() runs.
	info.InputAt = info.InputAt.Add(time.Second)

	// 1. probeDegraded=true preserves exact same live (PID, ProcessStart) binding!
	got, ok := obs.manualSessionProbe(info, "codex", selfPID, selfStart, func() (providers.ManualSession, bool, bool) {
		return providers.ManualSession{}, false, true
	})
	if !ok || got.ID != cached.ID || got.Transcript != cached.Transcript {
		t.Fatalf("probeDegraded=true did not preserve cached binding: (%+v, ok=%v)", got, ok)
	}

	// 2. Different ownerStart incarnation must NOT inherit cached binding even when degraded.
	info.InputAt = info.InputAt.Add(time.Second)
	if _, ok := obs.manualSessionProbe(info, "codex", selfPID, selfStart+"-different", func() (providers.ManualSession, bool, bool) {
		return providers.ManualSession{}, false, true
	}); ok {
		t.Fatal("different process incarnation inherited cached binding")
	}

	// Re-seed cached binding, then verify clean probe (probeDegraded=false, e.g. /new) clears it!
	obs.terminalObservations.noteManualSession(info, "codex", selfPID, selfStart, cached)
	info.InputAt = info.InputAt.Add(time.Second)
	if _, ok := obs.manualSessionProbe(info, "codex", selfPID, selfStart, func() (providers.ManualSession, bool, bool) {
		return providers.ManualSession{}, false, false
	}); ok {
		t.Fatal("clean probe (probeDegraded=false) erroneously preserved stale binding")
	}
	if _, ok := obs.peekManualSession(t.Context(), info.ID, "codex", selfPID, selfStart); ok {
		t.Fatal("clean probe left stale session in cache")
	}
}
