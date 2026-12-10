package server

import (
	"errors"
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
	"loom/internal/ptyd"
)

// Bug #14: Server.Deliver must honor q.interrupting on When:"now", direct
// When:"auto", and pasteWhileWorking paths, while keeping opt.UserFirst ahead
// of the now-interrupt check so automatic resumes preserve errUserFirst.
func TestDeliverHonorsInterruptingOnNowAndDirectAuto(t *testing.T) {
	if isolate(t) {
		return
	}
	stubScreen(t, idleScreen, nil)
	e := newEnvWith(t, Timing{LoadEvery: time.Millisecond, PollEvery: 20 * time.Millisecond, QueueEvery: time.Hour, EnterDelay: time.Millisecond, KnownEnterDelay: time.Millisecond})
	fakeAgent(t, e)
	a, _ := e.repos()
	ws := e.workspace(a)
	run, launch, session, inputLog := queueAgent(t, e, ws, a)
	t.Setenv("LOOM_RUN_ID", run)
	t.Setenv("LOOM_LAUNCH_ID", launch)

	sendHook(t, map[string]any{"hook_event_name": "SessionStart", "session_id": session, "source": "startup"})
	sendHook(t, map[string]any{"hook_event_name": "Stop", "session_id": session})
	waitCard(t, e, ws, run, func(c agentCard) bool { return c.State == state.Done })

	q, err := e.s.queue.get(run)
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
		e.s.queue.release(run, q)
	}()

	// 1. When:"now" must be refused with errHeld (notSent) and write nothing.
	if _, err := e.s.Deliver(run, "concurrent-now", DeliverOptions{Submit: true, Source: "chat", When: "now", User: true}); err == nil {
		t.Fatal("When:now succeeded while q.interrupting == true")
	} else {
		var held errHeld
		if !errors.As(err, &held) || !strings.Contains(held.Error(), "打断并发送") {
			t.Fatalf("When:now error = %v, want errHeld about interrupt", err)
		}
	}

	// 2. Automatic resume (When:"now", UserFirst:true) must preserve errUserFirst.
	if _, err := e.s.Deliver(run, "auto-resume", DeliverOptions{Submit: true, Source: "resume", When: "now", UserFirst: true}); err == nil {
		t.Fatal("UserFirst When:now succeeded while q.interrupting == true")
	} else {
		var uf errUserFirst
		if !errors.As(err, &uf) {
			t.Fatalf("UserFirst When:now error = %T %v, want errUserFirst", err, err)
		}
	}

	// 3. Direct When:"auto" (idle run, empty queue) must enqueue instead of writing into the interrupt gap.
	res, err := e.s.Deliver(run, "concurrent-auto", DeliverOptions{Submit: true, Source: "chat", When: "auto", User: true})
	if err != nil {
		t.Fatalf("When:auto while interrupting failed: %v", err)
	}
	if res.Delivered || res.Item == nil {
		t.Fatalf("When:auto wrote directly during interrupt gap: %+v", res)
	}

	// Clear queued item to test pasteWhileWorking independently on a working run.
	q.mu.Lock()
	q.doc.Items = nil
	if err := q.save(run); err != nil {
		q.mu.Unlock()
		t.Fatal(err)
	}
	q.mu.Unlock()

	sendHook(t, map[string]any{"hook_event_name": "UserPromptSubmit", "session_id": session})
	waitCard(t, e, ws, run, func(c agentCard) bool { return c.State == state.Working })
	res2, err := e.s.Deliver(run, "paste-during-interrupt", DeliverOptions{Submit: false, Source: "reference", When: "auto", User: true})
	if err != nil {
		t.Fatalf("paste-only When:auto while interrupting failed: %v", err)
	}
	if res2.Delivered || res2.Item == nil {
		t.Fatalf("pasteWhileWorking wrote directly during interrupt gap: %+v", res2)
	}

	if b, _ := os.ReadFile(inputLog); len(b) != 0 {
		t.Fatalf("concurrent Deliver calls wrote into PTY during interrupt gap: %q", b)
	}
}

// Bug #15: queueHub.deliverAll must not evict newly created or concurrently
// touched runQueue entries (e.g. q.starting=true or q.codexClearedSession)
// against a stale agentTerminals() snapshot, while genuinely removed runs are
// still evicted on a subsequent pass without leaking h.runs.
func TestDeliverAllDoesNotEvictConcurrentNewOrTouchedRun(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	h := newQueueHub(e.s)

	staleRun := store.NewID()
	newRun := store.NewID()
	reusedRun := store.NewID()
	for _, id := range []string{staleRun, newRun, reusedRun} {
		if err := store.Create(model.Manifest{ID: id, Profile: model.Profile{Engine: "codex"}}); err != nil {
			t.Fatal(err)
		}
	}

	// Populate staleRun and reusedRun before deliverAll snapshots h.gen.
	qs, err := h.get(staleRun)
	if err != nil {
		t.Fatal(err)
	}
	qs.mu.Lock()
	qs.starting = true
	qs.mu.Unlock()
	h.release(staleRun, qs)

	qr, err := h.get(reusedRun)
	if err != nil {
		t.Fatal(err)
	}
	qr.mu.Lock()
	qr.codexClearedSession = "old-thread"
	qr.mu.Unlock()
	h.release(reusedRun, qr)

	origTerms := queueAgentTerminals
	t.Cleanup(func() { queueAgentTerminals = origTerms })

	inList := make(chan struct{})
	resumeList := make(chan struct{})
	var interceptOnce atomic.Bool
	queueAgentTerminals = func(s *Server) (map[string]ptyd.Info, error) {
		if interceptOnce.CompareAndSwap(false, true) {
			close(inList)
			<-resumeList
			// Stale listing taken before newRun/reusedRun were created/mutated.
			return map[string]ptyd.Info{}, nil
		}
		return map[string]ptyd.Info{}, nil
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		h.deliverAll()
	}()

	<-inList
	// While deliverAll is in agentTerminals():
	// (1) brand-new viewer-protected launch sets starting=true and releases (users==0)
	qn, err := h.get(newRun)
	if err != nil {
		t.Fatal(err)
	}
	qn.mu.Lock()
	qn.starting = true
	qn.mu.Unlock()
	h.release(newRun, qn)

	// (2) reused resident entry gets updated and released (users==0)
	qr2, err := h.get(reusedRun)
	if err != nil {
		t.Fatal(err)
	}
	qr2.mu.Lock()
	qr2.codexClearedSession = "reused-thread"
	qr2.mu.Unlock()
	h.release(reusedRun, qr2)

	close(resumeList)
	<-done

	h.mu.Lock()
	_, hasStale := h.runs[staleRun]
	gotNew := h.runs[newRun]
	gotReused := h.runs[reusedRun]
	h.mu.Unlock()

	if hasStale {
		t.Fatal("staleRun untouched before snapshot was not evicted")
	}
	if gotNew == nil || !gotNew.starting {
		t.Fatalf("newRun evicted or wiped starting guard during stale deliverAll: %+v", gotNew)
	}
	if gotReused == nil || gotReused.codexClearedSession != "reused-thread" {
		t.Fatalf("reusedRun evicted or wiped codexClearedSession during stale deliverAll: %+v", gotReused)
	}

	// Next deliverAll pass with newRun/reusedRun still absent and untouched must
	// evict them cleanly so h.runs never leaks dead entries.
	h.deliverAll()
	h.mu.Lock()
	remaining := len(h.runs)
	h.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("subsequent deliverAll leaked %d absent runs", remaining)
	}
}

// Bug #18: when pastedSent detects that the user pressed Enter in the terminal,
// deliverReady must break out instead of continuing with the stale pre-Enter
// target, refresh agentHub's revision, and stamp SubmittedAt/SubmittedRev so
// queued message M2 never fires on top of the user's just-started turn.
func TestDeliverReadyPastedOutBreaksAndMarksSubmittedAgainstStaleTarget(t *testing.T) {
	if isolate(t) {
		return
	}
	stubScreen(t, idleScreen, nil)
	// Long LoadEvery ensures deliverReady's initial targetOf returns the cached
	// pre-Enter state.Done snapshot, reproducing the production 1s cache window.
	e := newEnvWith(t, Timing{LoadEvery: 10 * time.Second, PollEvery: time.Hour, QueueEvery: time.Hour, EnterDelay: time.Millisecond, KnownEnterDelay: time.Millisecond})
	fakeAgent(t, e)
	a, _ := e.repos()
	ws := e.workspace(a)
	run, launch, session, inputLog := queueAgent(t, e, ws, a)
	t.Setenv("LOOM_RUN_ID", run)
	t.Setenv("LOOM_LAUNCH_ID", launch)

	m, err := store.Manifest(run)
	if err != nil {
		t.Fatal(err)
	}
	transcript := providers.ClaudeRunTranscript(m)
	if err := os.MkdirAll(filepath.Dir(transcript), 0700); err != nil {
		t.Fatal(err)
	}
	t0 := time.Now().UTC().Add(-2 * time.Second).Format(time.RFC3339Nano)
	write(t, transcript, `{"type":"user","uuid":"u0","timestamp":"`+t0+`","message":{"role":"user","content":"initial"}}`+"\n")
	sendHook(t, map[string]any{"hook_event_name": "SessionStart", "session_id": session, "source": "startup", "transcript_path": transcript})
	sendHook(t, map[string]any{"hook_event_name": "Stop", "session_id": session, "transcript_path": transcript})

	terms, err := e.s.agentTerminals()
	if err != nil {
		t.Fatal(err)
	}
	// Prime agentHub snapshot cache at state.Done (e.loadedAt = now, LoadEvery = 10s).
	if entry, err := e.s.agents.entry(run); err == nil {
		entry.mu.Lock()
		entry.loadedAt = time.Time{}
		entry.mu.Unlock()
	}
	staleTarget, err := e.s.queue.targetOf(run, terms)
	if err != nil {
		t.Fatal(err)
	}
	if staleTarget.view.State != state.Done {
		t.Fatalf("initial state = %v, want state.Done", staleTarget.view.State)
	}

	st, err := os.Stat(transcript)
	if err != nil {
		t.Fatal(err)
	}
	q, err := e.s.queue.get(run)
	if err != nil {
		t.Fatal(err)
	}
	q.mu.Lock()
	q.doc.Items = []queueItem{
		{
			ID:     "m1",
			Text:   "first pasted message",
			Submit: true,
			Pasted: &pastedMark{At: time.Now().UTC(), Engine: "claude", Path: transcript, Offset: st.Size()},
		},
		{
			ID:     "m2",
			Text:   "second queued message",
			Submit: true,
		},
	}
	if err := q.save(run); err != nil {
		q.mu.Unlock()
		e.s.queue.release(run, q)
		t.Fatal(err)
	}
	q.mu.Unlock()
	e.s.queue.release(run, q)

	// User presses Enter in the terminal: Claude appends a timestamped user prompt
	// to the transcript (transitioning live state to Working), while agentHub's
	// 10s LoadEvery cache still holds state.Done (staleTarget.rev).
	t1 := time.Now().UTC().Add(10 * time.Millisecond).Format(time.RFC3339Nano)
	f, err := os.OpenFile(transcript, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{"type":"user","uuid":"u1","timestamp":"` + t1 + `","message":{"role":"user","content":"first pasted message"}}` + "\n"); err != nil {
		f.Close()
		t.Fatal(err)
	}
	f.Close()

	n, err := e.s.queue.deliverReady(run, terms)
	if err != nil {
		t.Fatalf("deliverReady: %v", err)
	}
	if n != 1 {
		t.Fatalf("deliverReady count = %d, want 1 (only pastedOut M1, never M2)", n)
	}

	// M2 must NOT have been written to PTY.
	if b, _ := os.ReadFile(inputLog); len(b) != 0 {
		t.Fatalf("deliverReady wrote M2 into user's just-started turn: %q", b)
	}

	// Verify queue state: M1 cleared with PastedOut, M2 still queued, SubmittedAt/Rev set against staleTarget.rev.
	q, err = e.s.queue.get(run)
	if err != nil {
		t.Fatal(err)
	}
	q.mu.Lock()
	items := append([]queueItem(nil), q.doc.Items...)
	pastedOutRec := q.doc.PastedOut
	subAt := q.doc.SubmittedAt
	subRev := q.doc.SubmittedRev
	q.mu.Unlock()
	e.s.queue.release(run, q)

	if pastedOutRec == nil || pastedOutRec.ID != "m1" {
		t.Fatalf("PastedOut = %+v, want m1", pastedOutRec)
	}
	if len(items) != 1 || items[0].ID != "m2" {
		t.Fatalf("remaining items = %+v, want [m2]", items)
	}
	if subAt.IsZero() || subRev != staleTarget.rev {
		t.Fatalf("SubmittedAt=%v SubmittedRev=%q, want non-zero and %q", subAt, subRev, staleTarget.rev)
	}

	// A second deliverReady call must also hold M2 because refreshRev already updated e.snap to Working.
	n2, err := e.s.queue.deliverReady(run, terms)
	if err != nil {
		t.Fatalf("second deliverReady: %v", err)
	}
	if n2 != 0 {
		t.Fatalf("second deliverReady sent %d items while Working, want 0", n2)
	}
	if b, _ := os.ReadFile(inputLog); len(b) != 0 {
		t.Fatalf("second deliverReady wrote M2 while Working: %q", b)
	}
}

// Bug #36: both interruptAgent and queueHub.interrupt must acquire
// s.lockSubmit(termID) under q.mu before screen checks and Esc PTY writes,
// and release lockSubmit before releasing q.mu and entering the wait loop.
func TestInterruptSerializesWithLockSubmit(t *testing.T) {
	if isolate(t) {
		return
	}
	origScreen := resumeScreen
	origWait := interruptWait
	interruptWait = 250 * time.Millisecond
	t.Cleanup(func() {
		resumeScreen = origScreen
		interruptWait = origWait
	})

	// Working screen (not idle) so interrupt writes Esc and enters the wait loop.
	rule := strings.Repeat("─", 40)
	workingScreen := ptyd.Screen{
		Lines:   []string{"✻ Working… (esc to interrupt)", rule, "❯ ", rule},
		CursorX: 2,
		CursorY: 2,
	}
	resumeScreen = func(*Server, string) (ptyd.Screen, error) { return workingScreen, nil }

	e := newEnvWith(t, Timing{LoadEvery: time.Millisecond, PollEvery: 20 * time.Millisecond, QueueEvery: time.Hour, EnterDelay: time.Millisecond, KnownEnterDelay: time.Millisecond})
	fakeAgent(t, e)
	a, _ := e.repos()
	ws := e.workspace(a)
	run, launch, session, inputLog := queueAgent(t, e, ws, a)
	t.Setenv("LOOM_RUN_ID", run)
	t.Setenv("LOOM_LAUNCH_ID", launch)

	sendHook(t, map[string]any{"hook_event_name": "SessionStart", "session_id": session, "source": "startup"})
	sendHook(t, map[string]any{"hook_event_name": "UserPromptSubmit", "session_id": session})
	waitCard(t, e, ws, run, func(c agentCard) bool { return c.State == state.Working })

	info, err := e.s.agentTerminal(run)
	if err != nil {
		t.Fatal(err)
	}

	// Case 1: interruptAgent waits for lockSubmit, writes Esc, then releases lockSubmit before wait loop.
	t.Run("interruptAgent", func(t *testing.T) {
		unlock := e.s.lockSubmit(info.ID)
		done := make(chan interruptResult, 1)
		errCh := make(chan error, 1)
		go func() {
			res, err := e.s.interruptAgent(run)
			if err != nil {
				errCh <- err
				return
			}
			done <- res
		}()

		// While lockSubmit is held, Esc must NOT be written.
		time.Sleep(60 * time.Millisecond)
		if b, _ := os.ReadFile(inputLog); len(b) != 0 {
			unlock()
			t.Fatalf("interruptAgent wrote Esc while lockSubmit was held: %q", b)
		}

		unlock()
		// Wait for Esc to be written, then verify lockSubmit is NOT held during the wait loop.
		waitLog(t, inputLog, "\x1b")
		lockAcq := make(chan struct{})
		go func() {
			u := e.s.lockSubmit(info.ID)
			u()
			close(lockAcq)
		}()
		select {
		case <-lockAcq:
		case <-time.After(100 * time.Millisecond):
			t.Fatal("interruptAgent kept lockSubmit held during interruptWait loop")
		}

		select {
		case err := <-errCh:
			t.Fatalf("interruptAgent error: %v", err)
		case res := <-done:
			if !res.Sent {
				t.Fatalf("interruptAgent Sent=false: %+v", res)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("interruptAgent did not complete")
		}
	})

	// Case 2: queueHub.interrupt (when:"interrupt") also waits for lockSubmit and releases it before waiting.
	t.Run("queueHubInterrupt", func(t *testing.T) {
		beforeBytes, _ := os.ReadFile(inputLog)
		unlock := e.s.lockSubmit(info.ID)
		done := make(chan error, 1)
		go func() {
			_, err := e.s.Deliver(run, "after-interrupt", DeliverOptions{Submit: true, Source: "chat", When: "interrupt", User: true})
			done <- err
		}()

		time.Sleep(60 * time.Millisecond)
		if cur, _ := os.ReadFile(inputLog); len(cur) != len(beforeBytes) {
			unlock()
			t.Fatalf("queueHub.interrupt wrote Esc while lockSubmit was held: %q", cur[len(beforeBytes):])
		}

		unlock()
		waitLog(t, inputLog, string(beforeBytes)+"\x1b")

		lockAcq := make(chan struct{})
		go func() {
			u := e.s.lockSubmit(info.ID)
			u()
			close(lockAcq)
		}()
		select {
		case <-lockAcq:
		case <-time.After(100 * time.Millisecond):
			t.Fatal("queueHub.interrupt kept lockSubmit held during interruptWait loop")
		}

		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("Deliver(when:interrupt) did not finish")
		}
	})
}

// R07: screenHasDraft / draftHold must catch unsent Claude Ink and Codex drafts
// even when the cursor is hidden or parked above the prompt row, while allowing
// dim ghost placeholders and visible empty prompt carets.
func TestDraftHoldScreenHasDraftHiddenAndParkedCursorCases(t *testing.T) {
	rule := strings.Repeat("─", 40)
	cases := []struct {
		name   string
		engine string
		screen ptyd.Screen
		want   bool
	}{
		{
			name:   "claude-hidden-parked-cursor-draft",
			engine: "claude",
			screen: ptyd.Screen{
				Lines:        []string{rule, "❯ unsent ink draft", rule, "status"},
				CursorX:      0,
				CursorY:      0,
				CursorHidden: true,
			},
			want: true,
		},
		{
			name:   "claude-visible-parked-cursor-draft",
			engine: "claude",
			screen: ptyd.Screen{
				Lines:        []string{rule, "❯ unsent ink draft", rule, "status"},
				CursorX:      0,
				CursorY:      0,
				CursorHidden: false,
			},
			want: true,
		},
		{
			name:   "claude-hidden-dim-placeholder-empty",
			engine: "claude",
			screen: ptyd.Screen{
				Lines:        []string{rule, `❯ Try "fix tests"`, rule, "status"},
				DimRows:      []int{1},
				CursorX:      0,
				CursorY:      0,
				CursorHidden: true,
			},
			want: false,
		},
		{
			name:   "claude-visible-empty-caret-ghost-without-dimrows",
			engine: "claude",
			screen: ptyd.Screen{
				Lines:        []string{rule, `❯ Try "fix tests"`, rule, "status"},
				CursorX:      2,
				CursorY:      1,
				CursorHidden: false,
			},
			want: false,
		},
		{
			name:   "claude-permission-dialog-not-draft",
			engine: "claude",
			screen: ptyd.Screen{
				Lines:        []string{"Do you want to proceed?", "❯ 1. Yes", "  2. No", "Esc to cancel"},
				CursorX:      0,
				CursorY:      0,
				CursorHidden: true,
			},
			want: false,
		},
		{
			name:   "codex-hidden-parked-cursor-draft",
			engine: "codex",
			screen: ptyd.Screen{
				Lines:        []string{"", "› unsent codex draft", "", "  ? for shortcuts"},
				CursorX:      0,
				CursorY:      0,
				CursorHidden: true,
			},
			want: true,
		},
		{
			name:   "codex-hidden-placeholder-empty",
			engine: "codex",
			screen: ptyd.Screen{
				Lines:        []string{"", "› Ask Codex to do anything", "", "  ? for shortcuts"},
				CursorX:      0,
				CursorY:      0,
				CursorHidden: true,
			},
			want: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := screenHasDraft(tc.engine, tc.screen); got != tc.want {
				t.Fatalf("screenHasDraft(%s, %s) = %v, want %v", tc.engine, tc.name, got, tc.want)
			}
		})
	}
}
