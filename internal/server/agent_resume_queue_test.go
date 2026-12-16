package server

import (
	"encoding/json"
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
	"loom/internal/agent/state"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
)

func queuedResumeFixture(t *testing.T) (*env, terminalView, model.Manifest, agentCard) {
	t.Helper()
	e := notificationEnvWith(t, Timing{LoadEvery: time.Millisecond, PollEvery: time.Hour, QueueEvery: time.Hour, EnterDelay: time.Millisecond})
	root, _ := e.repos()
	ws := e.workspace(root)
	term, m := notificationAgent(t, e, ws, root)
	notificationHook(t, m, "UserPromptSubmit", nil)
	notificationHook(t, m, "StopFailure", map[string]any{"error": "rate_limit"})
	card := waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.State == state.Error })
	var queued DeliverResult
	e.api(http.MethodPost, "/api/agents/"+m.ID+"/queue", map[string]any{
		"text": "phone instruction", "submit": true, "source": "ios", "when": "auto", "target": managedOrigin(m),
	}, &queued)
	if queued.Delivered || queued.Item == nil {
		t.Fatalf("message while errored: %+v", queued)
	}
	return e, term, m, card
}

func TestQueuedResumeKeepsCodexLaunch(t *testing.T) {
	for _, text := range []string{"continue task", "/new"} {
		t.Run(strings.TrimPrefix(text, "/"), func(t *testing.T) {
			s, m, terms, writes := queueScopeFixture(t)
			old := resumeTerminal
			current := terms[m.ID]
			resumeTerminal = func(*Server, string) (ptyd.Info, error) { return current, nil }
			t.Cleanup(func() { resumeTerminal = old })
			now := time.Now().UTC()
			appendQueueTranscript(t, m.Transcript, queueTurnRecordAt("task_started", "failed", now)+
				`{`+queueTimestamp(now)+`"type":"event_msg","payload":{"type":"task_complete","turn_id":"failed","error":{"codex_error_info":"server_overloaded","message":"overloaded"}}}`+"\n")
			item := queueItem{ID: "queued", Text: text, Submit: true, Source: "composer"}
			if err := store.Write(m.ID, queueFileName, queueDoc{Items: []queueItem{item}}); err != nil {
				t.Fatal(err)
			}
			restarted, err := json.Marshal(agentMeta{Run: m.ID, Engine: "codex", Launch: m.LaunchID + "-other"})
			if err != nil {
				t.Fatal(err)
			}
			current.Agent = restarted
			res, err := s.claimResume(m.ID, resumeClaim{Auto: true})
			if err != nil || res.Sent || res.Reason != "stale" || len(writes) > 0 {
				t.Fatalf("stale error reached a new launch: %+v, err=%v", res, err)
			}
			current = terms[m.ID]
			res, err = s.claimResume(m.ID, resumeClaim{Auto: true})
			if err != nil || !res.Sent || res.Reason != "queued" || len(writes) != 2 || <-writes != string(bracketedPaste(text)) || <-writes != "\r" {
				t.Fatalf("queued resume: %+v, err=%v", res, err)
			}
			doc := loadSavedQueue(t, m.ID).doc
			if text == "/new" {
				if fork, err := s.nativeForkManifest(m); err == nil || !strings.Contains(err.Error(), "正在切换会话") {
					t.Fatalf("queued /new allowed a fork of the retired thread %q: %v", fork.ForkSourceID, err)
				}
			} else if in := doc.SubmittedInput; in == nil || in.Launch != m.LaunchID || !providers.SameSessionDir(in.Path, m.Transcript) {
				t.Fatalf("queued resume lost the submission boundary: %+v", in)
			}
		})
	}
}

func resumeResponse(t *testing.T, ch <-chan *httptest.ResponseRecorder) resumeResult {
	t.Helper()
	select {
	case w := <-ch:
		if w.Code != http.StatusOK {
			t.Fatalf("resume response: %d %s", w.Code, w.Body)
		}
		var result resumeResult
		if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		return result
	case <-time.After(3 * time.Second):
		t.Fatalf("queued resume stalled:\n%s", strings.Join(goroutinesIn("claimResume", "writeUnlessWaiting", "sendContinue"), "\n\n"))
		return resumeResult{}
	}
}

func startQueuedResume(e *env, m model.Manifest, card agentCard, automatic bool) <-chan *httptest.ResponseRecorder {
	ch := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		ch <- e.do(http.MethodPost, "/api/agents/"+m.ID+"/resume", map[string]any{"auto": automatic, "error": card.ErrorAt}, bearer)
	}()
	return ch
}

// Schedule the real HTTP handlers in the order that used to deadlock:
// resume owns the run at its first screen read; desktop submit then owns
// the terminal and needs that run; resume proceeds to the queue and needs
// the terminal. A completed desktop request is also valid: the resume must
// allow it to finish while checking the screen, without retaining the run.
func TestQueuedResumeAndDesktopSubmitComplete(t *testing.T) {
	if isolate(t) {
		return
	}
	e, term, m, card := queuedResumeFixture(t)
	old := resumeScreen
	t.Cleanup(func() { resumeScreen = old })
	atScreen, releaseScreen := make(chan struct{}), make(chan struct{})
	var first atomic.Bool
	resumeScreen = func(*Server, string) (ptyd.Screen, error) {
		if first.CompareAndSwap(false, true) {
			close(atScreen)
			<-releaseScreen
		}
		return idleScreen, nil
	}
	resumed := startQueuedResume(e, m, card, true)
	select {
	case <-atScreen:
	case <-time.After(3 * time.Second):
		close(releaseScreen)
		t.Fatal("resume did not reach idle screen")
	}
	desktop := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		desktop <- e.do(http.MethodPost, "/api/terminals/"+term.ID+"/input", map[string]any{
			"data": ps + "desktop command" + pe, "submit": true,
		}, bearer)
	}()
	// Wait for actual overlap, not a sleep-dependent guess. On the broken
	// version the desktop is blocked in writeUnlessWaiting; on the fixed
	// version it completes before the screen read is released.
	var desktopResult *httptest.ResponseRecorder
	deadline := time.Now().Add(3 * time.Second)
	for desktopResult == nil {
		select {
		case desktopResult = <-desktop:
		default:
		}
		if len(goroutinesIn("writeUnlessWaiting")) > 0 {
			break
		}
		if time.Now().After(deadline) {
			close(releaseScreen)
			t.Fatal("desktop did not reach its guarded write")
		}
		time.Sleep(time.Millisecond)
	}
	close(releaseScreen)
	result := resumeResponse(t, resumed)
	if !result.Sent || result.Reason != "queued" {
		t.Fatalf("queued resume: %+v", result)
	}
	if desktopResult == nil {
		select {
		case desktopResult = <-desktop:
		case <-time.After(3 * time.Second):
			t.Fatal("desktop submit stalled")
		}
	}
	if desktopResult.Code != http.StatusOK {
		t.Fatalf("desktop submit: %d %s", desktopResult.Code, desktopResult.Body)
	}
	want := ps + "desktop command" + pe + "\r" + ps + "phone instruction" + pe + "\r"
	waitNotificationInput(t, e, m.ID, want)
	if q := getQueue(t, e, m.ID); len(q.Items) != 0 {
		t.Fatalf("queue after resume: %+v", q)
	}
	if duplicate := resumeResponse(t, startQueuedResume(e, m, card, true)); duplicate.Sent || duplicate.Reason != "duplicate" {
		t.Fatalf("repeated resume: %+v", duplicate)
	}
	waitNotificationInput(t, e, m.ID, want)
}

// Hold the same submit lock a desktop paste/Enter owns, and wait until the
// queued writer has actually reached it before changing the terminal state.
func pauseQueuedResume(t *testing.T, e *env, term terminalView, m model.Manifest, card agentCard) (<-chan *httptest.ResponseRecorder, func()) {
	t.Helper()
	unlock := e.s.lockSubmit(term.ID)
	var once sync.Once
	release := func() { once.Do(unlock) }
	t.Cleanup(release)
	resumed := startQueuedResume(e, m, card, true)
	for deadline := time.Now().Add(3 * time.Second); ; time.Sleep(time.Millisecond) {
		e.s.submitMu.Lock()
		lock := e.s.submitLocks[term.ID]
		waiting := lock != nil && lock.waiters == 2
		e.s.submitMu.Unlock()
		if waiting {
			return resumed, release
		}
		if time.Now().After(deadline) {
			t.Fatal("queued writer did not wait for submit")
		}
	}
}

// A queued resume owns the error even while the terminal is busy. Both a
// manual click and another automatic claim return duplicate without waiting
// for the terminal. A simultaneous plan continuation must not hold the run
// while it waits for this same queue (the third edge of the old lock cycle).
func TestQueuedResumeOwnsClaimWhileWaitingForSubmit(t *testing.T) {
	if isolate(t) {
		return
	}
	e, term, m, card := queuedResumeFixture(t)
	stubScreen(t, idleScreen, nil)
	v, err := e.s.agents.team(m.ID, term.ID)
	if err != nil {
		t.Fatal(err)
	}
	resumed, release := pauseQueuedResume(t, e, term, m, card)
	plan := make(chan resumeResult, 1)
	go func() { plan <- e.s.continues.sendContinue(m.ID, v, "plan continuation") }()
	for deadline := time.Now().Add(3 * time.Second); ; time.Sleep(time.Millisecond) {
		waiting := false
		for _, stack := range goroutinesIn("sendContinue") {
			if strings.Contains(stack, "(*queueHub).get") {
				waiting = true
			}
		}
		if waiting {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("plan continuation did not reach the occupied queue")
		}
	}
	for _, automatic := range []bool{false, true} {
		duplicate := resumeResponse(t, startQueuedResume(e, m, card, automatic))
		if duplicate.Sent || duplicate.Reason != "duplicate" {
			t.Fatalf("concurrent claim (auto=%v): %+v", automatic, duplicate)
		}
	}
	waitNotificationInput(t, e, m.ID, "")
	release()
	if result := resumeResponse(t, resumed); !result.Sent || result.Reason != "queued" {
		t.Fatalf("queued resume: %+v", result)
	}
	select {
	case result := <-plan:
		if result.Sent || result.Reason != "queued" {
			t.Fatalf("plan did not yield to the queued input: %+v", result)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("plan continuation stalled")
	}
	waitNotificationInput(t, e, m.ID, ps+"phone instruction"+pe+"\r")
	var marks agentMarks
	if err := store.Read(m.ID, marksFile, &marks); err != nil || marks.Resume == nil || !marks.Resume.Sent || marks.AutoResumeCount != 1 {
		t.Fatalf("one successful error claim: %+v, %v", marks, err)
	}
}

// Nothing accepted before waiting for the submit lock grants permission to
// a different native session or a newly occupied prompt. Refusals retain
// the queued message and leave the error unconsumed; clearing the condition
// and reloading the persisted queue permits exactly one later send.
func TestQueuedResumeRechecksAfterWaitingForSubmit(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, name := range []string{"session", "draft", "permission", "question", "exited"} {
		t.Run(name, func(t *testing.T) {
			e, term, m, card := queuedResumeFixture(t)
			var screen atomic.Value
			screen.Store(idleScreen)
			old := resumeScreen
			t.Cleanup(func() { resumeScreen = old })
			resumeScreen = func(*Server, string) (ptyd.Screen, error) { return screen.Load().(ptyd.Screen), nil }
			before := getQueue(t, e, m.ID)
			resumed, release := pauseQueuedResume(t, e, term, m, card)
			switch name {
			case "session":
				if err := store.Write(m.ID, "binding.json", providers.Binding{SessionID: "replacement-session"}); err != nil {
					t.Fatal(err)
				}
			case "draft":
				screen.Store(ptyd.Screen{Lines: []string{"", "❯ desktop draft"}, CursorX: 15, CursorY: 1})
			case "permission":
				screen.Store(permissionScreen)
			case "question":
				screen.Store(ptyd.Screen{Lines: []string{"❯ please run the command", " ☐ Pick", "Which one should I use?", "❯ 1. Alpha", "     first", "  4. Type something.", "  5. Chat about this", "Enter to select · ↑/↓ to navigate · Esc to cancel"}})
			case "exited":
				// Only the private fake CLI created by this test is terminated.
				if err := e.s.PTY.Kill(term.ID); err != nil {
					t.Fatal(err)
				}
			}
			release()
			result := resumeResponse(t, resumed)
			wantReason := "failed"
			if name == "exited" {
				wantReason = "exited"
			}
			if result.Sent || result.Reason != wantReason {
				t.Fatalf("unsafe queued resume: %+v", result)
			}
			if name == "session" && !strings.Contains(result.Message, errWakeOrigin.Error()) {
				t.Fatalf("missing changed-session refusal: %+v", result)
			}
			waitNotificationInput(t, e, m.ID, "")
			a, err := e.s.agents.entry(m.ID)
			if err != nil {
				t.Fatal(err)
			}
			a.mu.Lock()
			owned, count, mark := a.resuming, a.marks.AutoResumeCount, a.marks.Resume
			a.mu.Unlock()
			if owned || count != 0 || mark != nil && mark.Sent {
				t.Fatalf("failed claim consumed or not released: owner=%v count=%d mark=%+v", owned, count, mark)
			}
			var marks agentMarks
			if err := store.Read(m.ID, marksFile, &marks); err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
			if marks.AutoResumeCount != 0 || marks.Resume != nil && marks.Resume.Sent {
				t.Fatalf("failed claim persisted as consumed: %+v", marks)
			}
			// Reload the disk queue as after a restart; it must retain the
			// original message ID and native identity, with no send receipt.
			q, err := e.s.queue.get(m.ID)
			if err != nil {
				t.Fatal(err)
			}
			q.mu.Lock()
			q.loaded = false
			q.doc = queueDoc{}
			q.mu.Unlock()
			e.s.queue.release(m.ID, q)
			q, err = e.s.queue.get(m.ID)
			if err != nil {
				t.Fatal(err)
			}
			q.mu.Lock()
			retained := len(q.doc.Items) == 1 && q.doc.Items[0].ID == before.Items[0].ID && q.doc.Items[0].Target != nil && q.doc.Items[0].Target.Matches(*before.Items[0].Target) && len(q.doc.Sent) == 0
			q.mu.Unlock()
			e.s.queue.release(m.ID, q)
			if !retained {
				t.Fatal("refused queue entry or native identity was lost on reload")
			}
			if name == "exited" {
				return
			}
			if name == "session" {
				if err := store.Write(m.ID, "binding.json", providers.Binding{SessionID: m.RootSessionID}); err != nil {
					t.Fatal(err)
				}
			}
			screen.Store(idleScreen)
			advanceAutoResume(t, e.s.agents, m.ID, time.Now().Add(-autoResumeWait-time.Second))
			if retry := resumeResponse(t, startQueuedResume(e, m, card, true)); !retry.Sent || retry.Reason != "queued" {
				t.Fatalf("retry after recovery: %+v", retry)
			}
			if duplicate := resumeResponse(t, startQueuedResume(e, m, card, false)); duplicate.Sent || duplicate.Reason != "duplicate" {
				t.Fatalf("repeated claim after recovery: %+v", duplicate)
			}
			waitNotificationInput(t, e, m.ID, ps+"phone instruction"+pe+"\r")
			if q := getQueue(t, e, m.ID); len(q.Items) != 0 {
				t.Fatalf("queue after retry: %+v", q)
			}
		})
	}
}
