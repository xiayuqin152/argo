package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/state"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
)

// AG-03: while the Agent waits on a permission prompt, nothing the user
// sends explicitly "now" may reach the terminal. In Claude Code's permission
// menu a paste plus Enter picks the highlighted default ("Yes"), so 「立即发送」,
// 「全部立即发送」 and when:"now" are all refused with 409 and the fake CLI's
// raw input stays exactly what it was.
func TestImmediateSendRefusedWhileTheAgentWaits(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{LoadEvery: 10 * time.Millisecond, PollEvery: 50 * time.Millisecond, QueueEvery: 20 * time.Millisecond, EnterDelay: 5 * time.Millisecond})
	fakeAgent(t, e)
	a, _ := e.repos()
	ws := e.workspace(a)
	run, launch, session, log := queueAgent(t, e, ws, a)
	t.Setenv("LOOM_RUN_ID", run)
	t.Setenv("LOOM_LAUNCH_ID", launch)
	hook := func(name string, extra map[string]any) {
		m := map[string]any{"hook_event_name": name, "session_id": session}
		for k, v := range extra {
			m[k] = v
		}
		sendHook(t, m)
	}
	refused := func(method, target string, body any) {
		t.Helper()
		w := e.do(method, target, body, bearer)
		var got struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &got)
		if w.Code != http.StatusConflict || got.Error != waitingRefusal {
			t.Fatalf("%s %s while waiting: %d %s", method, target, w.Code, w.Body)
		}
	}

	hook("SessionStart", map[string]any{"source": "startup"})
	hook("UserPromptSubmit", nil)
	hook("PermissionRequest", map[string]any{"tool_name": "Bash", "tool_input": map[string]any{"command": "rm -rf build"}})
	waitCard(t, e, ws, run, func(c agentCard) bool { return c.State == state.Waiting })

	// The automatic path queues (unchanged); the explicit ones are refused.
	var queued DeliverResult
	e.api(http.MethodPost, "/api/agents/"+run+"/queue", map[string]any{"text": "继续，改用 X", "submit": true, "source": "composer"}, &queued)
	if queued.Delivered || queued.Item == nil || queued.Queue.State != state.Waiting {
		t.Fatalf("auto while waiting: %+v", queued)
	}
	refused(http.MethodPost, "/api/agents/"+run+"/queue", map[string]any{"text": "插话", "submit": true, "when": "now"})
	refused(http.MethodPost, "/api/agents/"+run+"/queue/"+queued.Item.ID+"/send", nil)
	refused(http.MethodPost, "/api/agents/"+run+"/queue/flush", nil)
	stayLog(t, log, "", 150*time.Millisecond)
	if v := getQueue(t, e, run); len(v.Items) != 1 || v.Items[0].ID != queued.Item.ID {
		t.Fatalf("a refused send changed the queue: %+v", v)
	}

	// Answered and working again: "now" is the user's override of working.
	hook("PostToolUse", map[string]any{"tool_name": "Bash"})
	waitCard(t, e, ws, run, func(c agentCard) bool { return c.State == state.Working })
	var now DeliverResult
	e.api(http.MethodPost, "/api/agents/"+run+"/queue", map[string]any{"text": "插话", "submit": true, "when": "now"}, &now)
	if !now.Delivered {
		t.Fatalf("now while working: %+v", now)
	}
	waitLog(t, log, ps+"插话"+pe+"\r")
	if !strings.Contains(waitingRefusal, "改为排队") {
		t.Fatal("the refusal must tell the user what to do instead")
	}
}

// AG-04: plan continuation gives way to the user's own messages. With one
// queued, or one just delivered that the Agent has not picked up yet, the
// stopped turn writes no 「继续」 and consumes nothing.
func TestPlanContinueGivesWayToQueuedMessages(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	c := e.s.continues
	if _, err := c.updateSettings(boolPtr(true), nil, nil); err != nil {
		t.Fatal(err)
	}
	testRun(t, "runq")
	plan := &model.Plan{Items: []model.PlanItem{{Text: "a", Status: model.PlanPending}}, Done: 0, Total: 1}
	t0 := time.Now().Add(-time.Minute).UTC()
	team := doneView(t0, plan)
	team.Revision = "rev-1"
	writes := stubContinue(t, ptyd.Info{ID: "termq", Alive: true}, nil, team, nil)
	if err := store.Write("runq", queueFileName, queueDoc{Items: []queueItem{{ID: "u1", Text: "改用 X", Submit: true}}}); err != nil {
		t.Fatal(err)
	}
	c.handleDone("ws1", "runq")
	st, _ := c.stateFor("runq")
	if len(*writes) != 0 || st.Plan.Sent != 0 || st.Plan.Status != "queued" || !st.Plan.LastDoneAt.IsZero() {
		t.Fatalf("queued message: writes=%q state=%+v", *writes, st.Plan)
	}

	// The queue delivered it a moment ago (same revision, no new state): the
	// Agent has not started on it, so 「继续」 must still wait.
	q, err := e.s.queue.get("runq")
	if err != nil {
		t.Fatal(err)
	}
	q.mu.Lock()
	q.doc = queueDoc{Items: []queueItem{}, SubmittedAt: time.Now()}
	q.mu.Unlock()
	c.handleDone("ws1", "runq")
	if len(*writes) != 0 {
		t.Fatalf("「继续」 written after a just-delivered message: %q", *writes)
	}
	// A revision without fresh completion evidence must not release the queue.
	team.Revision = "rev-2"
	continueTeamView = func(*Server, string, string) (teamView, error) { return team, nil }
	c.handleDone("ws1", "runq")
	if len(*writes) != 0 {
		t.Fatal("unrelated revision triggered continuation")
	}
	// A completed turn can fall between polls, leaving StateStartedAt unchanged.
	// (The write itself checks again under the queue's lock:
	// TestDeliverUserFirstGivesWayUnderTheQueueLock.)
	team.evidenceAt = time.Now().UTC()
	c.handleDone("ws1", "runq")
	e.s.queue.release("runq", q)
	if len(*writes) != 1 || !strings.Contains((*writes)[0], notMyStop) {
		t.Fatalf("after the user's turn: %q", *writes)
	}
}

// AG-04 race: the delivery loop and plan continuation react to the same
// state change in separate goroutines. Here the loop holds the run's queue
// while it writes the user's message (the test plays the loop: it holds the
// lock, then records the submit as write() does). Continuation must wait for
// that and then give way; it must never type 「继续」 into the gap. The
// outcome does not depend on scheduling: whenever the continuation runs, it
// either waits on the lock or sees the delivered message.
func TestPlanContinueCannotInterleaveWithTheQueue(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	c := e.s.continues
	if _, err := c.updateSettings(boolPtr(true), nil, nil); err != nil {
		t.Fatal(err)
	}
	testRun(t, "runr")
	plan := &model.Plan{Items: []model.PlanItem{{Text: "a", Status: model.PlanPending}}, Done: 0, Total: 1}
	team := doneView(time.Now().Add(-time.Minute).UTC(), plan)
	team.Revision = "rev-1"
	writes := stubContinue(t, ptyd.Info{ID: "termr", Alive: true}, nil, team, nil)
	q, err := e.s.queue.get("runr")
	if err != nil {
		t.Fatal(err)
	}
	defer e.s.queue.release("runr", q)
	q.mu.Lock() // the loop is mid-delivery: the queue was non-empty a moment ago
	done := make(chan struct{})
	go func() { c.handleDone("ws1", "runr"); close(done) }()
	select {
	case <-done:
		t.Fatalf("continuation finished while the queue was being delivered: writes=%q", *writes)
	case <-time.After(300 * time.Millisecond):
	}
	q.doc.Items = []queueItem{}
	q.doc.SubmittedAt = time.Now()
	q.mu.Unlock()
	<-done
	if len(*writes) != 0 {
		t.Fatalf("「继续」 interleaved with the user's message: %q", *writes)
	}
	if st, _ := c.stateFor("runr"); st.Plan.Status != "queued" {
		t.Fatalf("state = %+v", st.Plan)
	}
}

// AG-04, the error side: the page's automatic resume claim with a message
// queued delivers that message instead of 「继续」, recorded as the claim.
func TestAutoResumeDeliversQueuedMessageInsteadOfContinue(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{LoadEvery: 10 * time.Millisecond, PollEvery: 50 * time.Millisecond, QueueEvery: 20 * time.Millisecond, EnterDelay: 5 * time.Millisecond})
	fakeAgent(t, e)
	a, _ := e.repos()
	ws := e.workspace(a)
	run, launch, session, log := queueAgent(t, e, ws, a)
	t.Setenv("LOOM_RUN_ID", run)
	t.Setenv("LOOM_LAUNCH_ID", launch)
	sendHook(t, map[string]any{"hook_event_name": "UserPromptSubmit", "session_id": session})
	sendHook(t, map[string]any{"hook_event_name": "StopFailure", "session_id": session, "error": "rate_limit"})
	card := waitCard(t, e, ws, run, func(c agentCard) bool { return c.State == state.Error })
	var queued DeliverResult
	e.api(http.MethodPost, "/api/agents/"+run+"/queue", map[string]any{"text": "先别继续，改用 X", "submit": true, "source": "composer"}, &queued)
	if queued.Delivered || queued.Item == nil {
		t.Fatalf("message while errored: %+v", queued)
	}
	stubScreen(t, idleScreen, nil)
	var r resumeResult
	e.api(http.MethodPost, "/api/agents/"+run+"/resume", map[string]any{"auto": true, "error": card.ErrorAt}, &r)
	if !r.Sent || r.Reason != "queued" {
		t.Fatalf("auto resume with a queued message: %+v", r)
	}
	waitLog(t, log, ps+"先别继续，改用 X"+pe+"\r")
	stayLog(t, log, ps+"先别继续，改用 X"+pe+"\r", 100*time.Millisecond)
	if v := getQueue(t, e, run); len(v.Items) != 0 {
		t.Fatalf("queue after the claim: %+v", v)
	}
	// The claim is consumed like a 「继续」: a second automatic claim for the
	// same error is a duplicate and writes nothing.
	e.api(http.MethodPost, "/api/agents/"+run+"/resume", map[string]any{"auto": true, "error": card.ErrorAt}, &r)
	if r.Sent || r.Reason != "duplicate" {
		t.Fatalf("second claim: %+v", r)
	}
}

// AG-04: with nothing queued the automatic claim writes its sentence as
// before. The sentence goes through Deliver with UserFirst, which looks at
// the queue again under its lock right before the write: a message queued
// after the claim's own look goes first and nothing is typed.
func TestDeliverUserFirstGivesWayUnderTheQueueLock(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{LoadEvery: 10 * time.Millisecond, PollEvery: 50 * time.Millisecond, QueueEvery: time.Hour, EnterDelay: 5 * time.Millisecond})
	fakeAgent(t, e)
	a, _ := e.repos()
	ws := e.workspace(a)
	run, launch, session, log := queueAgent(t, e, ws, a)
	t.Setenv("LOOM_RUN_ID", run)
	t.Setenv("LOOM_LAUNCH_ID", launch)
	sendHook(t, map[string]any{"hook_event_name": "UserPromptSubmit", "session_id": session})
	sendHook(t, map[string]any{"hook_event_name": "StopFailure", "session_id": session, "error": "rate_limit"})
	waitCard(t, e, ws, run, func(c agentCard) bool { return c.State == state.Error })
	stubScreen(t, idleScreen, nil)
	var queued DeliverResult
	e.api(http.MethodPost, "/api/agents/"+run+"/queue", map[string]any{"text": "改用 X", "submit": true, "source": "composer"}, &queued)
	if queued.Delivered || queued.Item == nil {
		t.Fatalf("message while errored: %+v", queued)
	}
	const sentence = "上一轮因「rate_limit」中断（不是我让你停的），请从中断处接着做"
	var first errUserFirst
	if _, err := resumeDeliver(e.s, run, sentence, true); !errors.As(err, &first) {
		t.Fatalf("automatic 续跑 with a message queued: %v", err)
	}
	// The user's own 续跑 button is written all the same.
	if res, err := resumeDeliver(e.s, run, sentence, false); err != nil || !res.Delivered {
		t.Fatalf("plain now: %+v %v", res, err)
	}
	waitLog(t, log, ps+sentence+pe+"\r")
	if b, _ := os.ReadFile(log); strings.Count(string(b), sentence) != 1 {
		t.Fatalf("sentence written %d times", strings.Count(string(b), sentence))
	}
}

// AG-06 「打断并发送」: Esc first, then — once the CLI shows an empty prompt —
// the message as one paste plus Enter. The delivery loop must not slip a
// queued message into the gap, even when the stopped turn's done arrives
// before the prompt is back.
func TestInterruptAndSend(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{LoadEvery: 10 * time.Millisecond, PollEvery: 50 * time.Millisecond, QueueEvery: 20 * time.Millisecond, EnterDelay: 5 * time.Millisecond})
	fakeAgent(t, e)
	a, _ := e.repos()
	ws := e.workspace(a)
	run, launch, session, log := queueAgent(t, e, ws, a)
	t.Setenv("LOOM_RUN_ID", run)
	t.Setenv("LOOM_LAUNCH_ID", launch)
	hook := func(name string) { sendHook(t, map[string]any{"hook_event_name": name, "session_id": session}) }
	busy := ptyd.Screen{Lines: []string{"✻ Working… (esc to interrupt)", "❯ "}, CursorX: 2, CursorY: 1}
	// The fake CLI: busy until it reads Esc; then its interrupted turn ends
	// (done at once) and the prompt comes back a little later.
	var escAt time.Time
	old := resumeScreen
	t.Cleanup(func() { resumeScreen = old })
	gapDone := false
	resumeScreen = func(s *Server, id string) (ptyd.Screen, error) {
		b, _ := os.ReadFile(log)
		if !strings.Contains(string(b), "\x1b") {
			return busy, nil
		}
		if escAt.IsZero() {
			escAt = time.Now()
			hook("Stop")
		}
		// The prompt comes back only after loomd has seen the turn end and
		// the delivery loop has had its look at the queue.
		if !gapDone {
			if v, err := s.agents.team(run, id); err != nil || v.State != state.Done {
				return busy, nil
			}
			gapDone = true
			escAt = time.Now()
		}
		if time.Since(escAt) < 200*time.Millisecond {
			return busy, nil
		}
		return idleScreen, nil
	}
	post := func(body map[string]any) *httptest.ResponseRecorder {
		t.Helper()
		return e.do(http.MethodPost, "/api/agents/"+run+"/queue", body, bearer)
	}

	hook("UserPromptSubmit")
	waitCard(t, e, ws, run, func(c agentCard) bool { return c.State == state.Working })
	if w := post(map[string]any{"text": "排队的", "submit": true}); w.Code != http.StatusOK {
		t.Fatalf("queue: %d %s", w.Code, w.Body)
	}
	w := post(map[string]any{"text": "停，改用 X", "submit": true, "when": "interrupt", "source": "composer"})
	var res DeliverResult
	if err := json.Unmarshal(w.Body.Bytes(), &res); w.Code != http.StatusOK || err != nil || !res.Delivered {
		t.Fatalf("interrupt and send: %d %s", w.Code, w.Body)
	}
	want := "\x1b" + ps + "停，改用 X" + pe + "\r"
	waitLog(t, log, want)
	// The queued message waits for the new turn (it is not pasted into the
	// gap nor right behind the interrupting message).
	stayLog(t, log, want, 150*time.Millisecond)
	if v := getQueue(t, e, run); len(v.Items) != 1 || v.Items[0].Text != "排队的" {
		t.Fatalf("queue after interrupt: %+v", v)
	}
}

// AG-06: when the CLI does not come back to an empty prompt (Claude Code
// puts a prompt it had not started answering back into its input box),
// nothing is pasted after the key; the user is told to look at the terminal.
// Unsupported CLIs and a waiting question are refused before any key.
func TestInterruptAndSendRefusals(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{LoadEvery: 10 * time.Millisecond, PollEvery: 50 * time.Millisecond, QueueEvery: 20 * time.Millisecond, EnterDelay: 5 * time.Millisecond})
	fakeAgent(t, e)
	a, _ := e.repos()
	ws := e.workspace(a)
	run, launch, session, log := queueAgent(t, e, ws, a)
	t.Setenv("LOOM_RUN_ID", run)
	t.Setenv("LOOM_LAUNCH_ID", launch)
	hook := func(name string, extra map[string]any) {
		m := map[string]any{"hook_event_name": name, "session_id": session}
		for k, v := range extra {
			m[k] = v
		}
		sendHook(t, m)
	}
	oldWait := interruptWait
	interruptWait = 300 * time.Millisecond
	t.Cleanup(func() { interruptWait = oldWait })
	stubScreen(t, ptyd.Screen{Lines: []string{"✻ Working… (esc to interrupt)", "❯ HOLD 上一条提示"}, CursorX: 12, CursorY: 1}, nil)
	body := map[string]any{"text": "停", "submit": true, "when": "interrupt"}

	hook("UserPromptSubmit", nil)
	waitCard(t, e, ws, run, func(c agentCard) bool { return c.State == state.Working })
	w := e.do(http.MethodPost, "/api/agents/"+run+"/queue", body, bearer)
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "消息没有发送") {
		t.Fatalf("prompt never came back: %d %s", w.Code, w.Body)
	}
	stayLog(t, log, "\x1b", 100*time.Millisecond)

	hook("PermissionRequest", map[string]any{"tool_name": "Bash", "tool_input": map[string]any{"command": "make"}})
	waitCard(t, e, ws, run, func(c agentCard) bool { return c.State == state.Waiting })
	w = e.do(http.MethodPost, "/api/agents/"+run+"/queue", body, bearer)
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), waitingRefusal) {
		t.Fatalf("interrupt while waiting: %d %s", w.Code, w.Body)
	}
	stayLog(t, log, "\x1b", 100*time.Millisecond)

	if got := interruptKey("gemini"); got != "" {
		t.Fatalf("unmeasured CLI got key %q", got)
	}
	if interruptKey("claude") != "\x1b" || interruptKey("codex") != "\x1b" {
		t.Fatal("Claude Code and Codex stop a turn on Esc")
	}
}

// CMP-Q: the delivery loop does not paste into a draft the user left in the
// CLI's own input box (a paste plus Enter would send both); it says why and
// delivers once the box is empty. The check runs before every paste, so a
// draft typed between two queued pastes stops the second one.
func TestQueueWaitsForTheUsersDraft(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, fastTiming())
	fakeAgent(t, e)
	a, _ := e.repos()
	ws := e.workspace(a)
	run, launch, session, log := queueAgent(t, e, ws, a)
	t.Setenv("LOOM_RUN_ID", run)
	t.Setenv("LOOM_LAUNCH_ID", launch)
	hook := func(name string) { sendHook(t, map[string]any{"hook_event_name": name, "session_id": session}) }
	draft := ptyd.Screen{Lines: []string{"", "❯ 我还没写完"}, CursorX: 10, CursorY: 1}
	var screen atomic.Value
	screen.Store(draft)
	oldScreen, send := resumeScreen, queueWriteAgentInput
	t.Cleanup(func() { resumeScreen, queueWriteAgentInput = oldScreen, send })
	resumeScreen = func(*Server, string) (ptyd.Screen, error) {
		return screen.Load().(ptyd.Screen), nil
	}
	// A draft can appear after the first paste, regardless of how many
	// checks the daemon handshake needed before writing it.
	queueWriteAgentInput = func(s *Server, ctx context.Context, info ptyd.Info, data []byte, user bool, check func() error) error {
		err := send(s, ctx, info, data, user, check)
		if err == nil && string(data) == ps+"A"+pe {
			screen.Store(draft)
		}
		return err
	}

	hook("UserPromptSubmit")
	waitCard(t, e, ws, run, func(c agentCard) bool { return c.State == state.Working })
	e.api(http.MethodPost, "/api/agents/"+run+"/queue", map[string]any{"text": "排队的消息", "submit": true}, nil)
	hook("Stop")
	waitCard(t, e, ws, run, func(c agentCard) bool { return c.State == state.Done })
	stayLog(t, log, "", 300*time.Millisecond)
	if v := getQueue(t, e, run); len(v.Items) != 1 || !strings.Contains(v.Hold, "还没发出") {
		t.Fatalf("hold with a draft: %+v", v)
	}
	screen.Store(idleScreen)
	waitLog(t, log, ps+"排队的消息"+pe+"\r")

	// Two paste-only messages: the user starts typing after the first one.
	hook("UserPromptSubmit")
	hook("Stop")
	waitCard(t, e, ws, run, func(c agentCard) bool { return c.State == state.Done })
	screen.Store(draft)
	e.api(http.MethodPost, "/api/agents/"+run+"/queue", map[string]any{"text": "A", "when": "queue"}, nil)
	e.api(http.MethodPost, "/api/agents/"+run+"/queue", map[string]any{"text": "B", "when": "queue"}, nil)
	screen.Store(idleScreen)
	want := ps + "排队的消息" + pe + "\r" + ps + "A" + pe
	waitLog(t, log, want)
	stayLog(t, log, want, 300*time.Millisecond)
	if v := getQueue(t, e, run); len(v.Items) != 1 || v.Items[0].Text != "B" {
		t.Fatalf("second paste after the user started typing: %+v", v)
	}
}

// AG-11: a reference pasted into a working Agent's terminal (copy-as-
// reference, a dropped file: no Enter) goes into the CLI's input box at once,
// ahead of the question the user types next. A complete message still
// queues while it works, and a paste still waits while a question is open.
func TestPasteOnlyMessageGoesInWhileWorking(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, fastTiming())
	fakeAgent(t, e)
	a, _ := e.repos()
	ws := e.workspace(a)
	run, launch, session, log := queueAgent(t, e, ws, a)
	t.Setenv("LOOM_RUN_ID", run)
	t.Setenv("LOOM_LAUNCH_ID", launch)
	hook := func(name string, extra map[string]any) {
		m := map[string]any{"hook_event_name": name, "session_id": session}
		for k, v := range extra {
			m[k] = v
		}
		sendHook(t, m)
	}
	post := func(body map[string]any) DeliverResult {
		var r DeliverResult
		e.api(http.MethodPost, "/api/agents/"+run+"/queue", body, &r)
		return r
	}
	ref := func(text string) map[string]any { return map[string]any{"text": text, "source": "reference"} }
	hook("UserPromptSubmit", nil)
	waitCard(t, e, ws, run, func(c agentCard) bool { return c.State == state.Working })
	if r := post(ref("@src/login.go#12-20 ")); !r.Delivered {
		t.Fatalf("reference while working: %+v", r)
	}
	want := ps + "@src/login.go#12-20 " + pe
	waitLog(t, log, want)
	// A question is open: the paste waits (its text would land in the dialog).
	hook("PermissionRequest", map[string]any{"tool_name": "Bash", "tool_input": map[string]any{"command": "make"}})
	waitCard(t, e, ws, run, func(c agentCard) bool { return c.State == state.Waiting })
	held := post(ref("@src/other.go "))
	if held.Delivered || held.Item == nil {
		t.Fatalf("paste into a waiting question: %+v", held)
	}
	e.api(http.MethodDelete, "/api/agents/"+run+"/queue/"+held.Item.ID, nil, nil)
	// Working again: a complete message queues, and a paste then keeps its
	// place behind it.
	hook("PostToolUse", map[string]any{"tool_name": "Bash"})
	waitCard(t, e, ws, run, func(c agentCard) bool { return c.State == state.Working })
	for _, body := range []map[string]any{{"text": "这段为什么会空指针？", "submit": true, "source": "composer"}, ref("@src/after.go ")} {
		if r := post(body); r.Delivered {
			t.Fatalf("%v while working with a queue: %+v", body, r)
		}
	}
	stayLog(t, log, want, 150*time.Millisecond)
}

// FT37-01: a whole message sent with an attempt id is typed once, however
// often the page retries it (the response may have been lost), and a refused
// first try does not stop the retry. Entry points: the queue (composer), the
// terminal input (quick commands) and /reply (answers).
func TestAttemptIDTypesAMessageOnce(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, fastTiming())
	fakeAgent(t, e)
	a, _ := e.repos()
	ws := e.workspace(a)
	run, launch, session, log := queueAgent(t, e, ws, a)
	t.Setenv("LOOM_RUN_ID", run)
	t.Setenv("LOOM_LAUNCH_ID", launch)
	hook := func(name string, extra map[string]any) {
		m := map[string]any{"hook_event_name": name, "session_id": session}
		for k, v := range extra {
			m[k] = v
		}
		sendHook(t, m)
	}
	attempt := func(id string) reqOpt { return func(r *http.Request) { r.Header.Set(attemptHeader, id) } }
	post := func(path, id string, body any) *httptest.ResponseRecorder {
		return e.do(http.MethodPost, path, body, bearer, attempt(id))
	}
	queue := "/api/agents/" + run + "/queue"

	// Waiting: "now" is refused (409) and nothing is remembered …
	hook("UserPromptSubmit", nil)
	hook("PermissionRequest", map[string]any{"tool_name": "Bash", "tool_input": map[string]any{"command": "make"}})
	waitCard(t, e, ws, run, func(c agentCard) bool { return c.State == state.Waiting })
	msg := map[string]any{"text": "改用 X", "submit": true, "when": "now"}
	if w := post(queue, "composer-attempt-1", msg); w.Code != http.StatusConflict {
		t.Fatalf("refused first try: %d %s", w.Code, w.Body)
	}
	// … so once it may go in, the same id is typed — once, however often
	// it comes back, also concurrently.
	hook("PostToolUse", map[string]any{"tool_name": "Bash"})
	waitCard(t, e, ws, run, func(c agentCard) bool { return c.State == state.Working })
	codes := make(chan int, 3)
	dups := make(chan string, 3)
	for range 3 {
		go func() {
			w := post(queue, "composer-attempt-1", msg)
			codes <- w.Code
			dups <- w.Header().Get("X-Loom-Duplicate")
		}()
	}
	nDup := 0
	for range 3 {
		if c := <-codes; c != http.StatusOK {
			t.Fatalf("retry: %d", c)
		}
		if <-dups == "1" {
			nDup++
		}
	}
	if nDup != 2 {
		t.Fatalf("duplicates answered = %d, want 2", nDup)
	}
	want := ps + "改用 X" + pe + "\r"
	waitLog(t, log, want)
	stayLog(t, log, want, 150*time.Millisecond)
	// A different id is a different message.
	if w := post(queue, "composer-attempt-2", msg); w.Code != http.StatusOK || w.Header().Get("X-Loom-Duplicate") != "" {
		t.Fatalf("second message: %d %v", w.Code, w.Header())
	}
	want += ps + "改用 X" + pe + "\r"
	waitLog(t, log, want)

	// Quick commands: the terminal input endpoint (its screen check sees the
	// CLI at its prompt).
	stubScreen(t, idleScreen, nil)
	card := cardOf(t, e, ws, run)
	input := "/api/terminals/" + card.Terminal + "/input"
	for range 2 {
		if w := post(input, "quick-cmd-0001", map[string]any{"data": "ls", "submit": true}); w.Code != http.StatusOK {
			t.Fatalf("quick command: %d %s", w.Code, w.Body)
		}
	}
	want += "ls\r"
	waitLog(t, log, want)
	stayLog(t, log, want, 100*time.Millisecond)

	// Answers: /reply claims the question; a retried answer gets the first
	// outcome back (not 「已在别处回答」) and is typed once.
	hook("PreToolUse", map[string]any{"tool_use_id": "ask-1", "tool_name": "AskUserQuestion",
		"tool_input": map[string]any{"questions": []any{map[string]any{"question": "用哪个？", "options": []any{map[string]any{"label": "甲"}, map[string]any{"label": "乙"}}}}}})
	asked := waitCard(t, e, ws, run, func(c agentCard) bool { return c.State == state.Waiting && c.Ask != nil })
	answer := map[string]any{"terminal": card.Terminal, "agent": "", "questionID": asked.Ask.QuestionID, "text": "乙"}
	before, _ := os.ReadFile(log)
	for i := range 2 {
		if w := post("/api/agents/"+run+"/reply", "answer-000001", answer); w.Code != http.StatusOK || (i == 1) != (w.Header().Get("X-Loom-Duplicate") == "1") {
			t.Fatalf("answer %d: %d %s %v", i, w.Code, w.Body, w.Header())
		}
	}
	time.Sleep(150 * time.Millisecond)
	after, _ := os.ReadFile(log)
	if typed := strings.TrimPrefix(string(after), string(before)); typed != "2" { // option 乙 is its number key (WF-09)
		t.Fatalf("answer typed %q, want the key once", typed)
	}

	// A malformed id is refused rather than ignored.
	if w := post(queue, "x y", msg); w.Code != http.StatusBadRequest {
		t.Fatalf("bad attempt id: %d", w.Code)
	}
}

func TestComposerNotSentClassificationAndPreWriteRefusals(t *testing.T) {
	base := errors.New("boom")
	if isNotSent(base) {
		t.Fatal("unmarked error reported notSent")
	}
	ns := markNotSent(base)
	if !isNotSent(ns) {
		t.Fatal("markNotSent did not set notSent")
	}
	ms := markMaybeSent(ns)
	if isNotSent(ms) {
		t.Fatal("markMaybeSent failed to override markNotSent")
	}
	if isNotSent(markNotSent(ms)) {
		t.Fatal("markNotSent overrode markMaybeSent")
	}
	if !errors.Is(markNotSent(errDialog), errDialog) {
		t.Fatal("markNotSent broke errors.Is(errDialog)")
	}
	rec := httptest.NewRecorder()
	writeError(rec, http.StatusConflict, ns)
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body["notSent"] != true {
		t.Fatalf("writeError(notSent) = %s, want notSent:true", rec.Body.String())
	}
	rec2 := httptest.NewRecorder()
	writeError(rec2, http.StatusConflict, ms)
	body = map[string]any{}
	if err := json.Unmarshal(rec2.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if _, ok := body["notSent"]; ok {
		t.Fatalf("writeError(maybeSent) unexpectedly set notSent: %s", rec2.Body.String())
	}
}
