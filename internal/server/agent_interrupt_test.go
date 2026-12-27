package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"loom/internal/agent/providers"
	"loom/internal/agent/state"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
)

var busyScreen = ptyd.Screen{Lines: []string{"✻ Working… (esc to interrupt)", "❯ "}, CursorX: 2, CursorY: 1}

// interruptFixture is a working fake Claude Agent whose input is logged.
func interruptFixture(t *testing.T) (e *env, ws, run, log string, hook func(string)) {
	t.Helper()
	e = newEnvWith(t, Timing{LoadEvery: 10 * time.Millisecond, PollEvery: 50 * time.Millisecond, QueueEvery: 20 * time.Millisecond, EnterDelay: 5 * time.Millisecond})
	fakeAgent(t, e)
	a, _ := e.repos()
	ws = e.workspace(a)
	run, launch, session, log := queueAgent(t, e, ws, a)
	t.Setenv("LOOM_RUN_ID", run)
	t.Setenv("LOOM_LAUNCH_ID", launch)
	hook = func(name string) { sendHook(t, map[string]any{"hook_event_name": name, "session_id": session}) }
	hook("UserPromptSubmit")
	waitCard(t, e, ws, run, func(c agentCard) bool { return c.State == state.Working })
	return e, ws, run, log, hook
}

func postInterrupt(t *testing.T, e *env, run string) (int, interruptResult, string) {
	t.Helper()
	w := e.do(http.MethodPost, "/api/agents/"+run+"/interrupt", nil, bearer)
	var res interruptResult
	if w.Code == http.StatusOK {
		if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
			t.Fatal(err)
		}
	}
	return w.Code, res, w.Body.String()
}

// The key goes in once, the call returns the stopped state, and what was
// queued waits until the user sends again — then in order.
func TestInterruptStopsTheTurnAndHoldsTheQueue(t *testing.T) {
	if isolate(t) {
		return
	}
	e, _, run, log, hook := interruptFixture(t)
	// The fake CLI stays busy on screen; the turn ends when it reads Esc.
	stubScreen(t, busyScreen, nil)
	if w := e.do(http.MethodPost, "/api/agents/"+run+"/queue", map[string]any{"text": "排队的", "submit": true}, bearer); w.Code != http.StatusOK {
		t.Fatalf("queue: %d %s", w.Code, w.Body)
	}
	go func() {
		for i := 0; i < 500; i++ {
			if b, _ := os.ReadFile(log); strings.Contains(string(b), "\x1b") {
				hook("Stop")
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	code, res, body := postInterrupt(t, e, run)
	if code != http.StatusOK || !res.Sent || !res.Stopped || res.State != state.Done || res.TurnStartedAt.IsZero() || res.Held != 1 {
		t.Fatalf("interrupt: %d %s", code, body)
	}
	stayLog(t, log, "\x1b", 200*time.Millisecond)
	if v := getQueue(t, e, run); len(v.Items) != 1 || v.Hold != heldAfterInterrupt {
		t.Fatalf("queue after interrupt: %+v", v)
	}
	// Stopped already: no second key.
	if code, res, body := postInterrupt(t, e, run); code != http.StatusOK || res.Sent || res.Reason != "not_working" {
		t.Fatalf("second interrupt: %d %s", code, body)
	}
	if w := e.do(http.MethodPost, "/api/agents/"+run+"/queue", map[string]any{"text": "新的", "submit": true}, bearer); w.Code != http.StatusOK {
		t.Fatalf("new message: %d %s", w.Code, w.Body)
	}
	waitLog(t, log, "\x1b"+ps+"排队的"+pe+"\r")
	if v := getQueue(t, e, run); len(v.Items) != 1 || v.Items[0].Text != "新的" || v.Hold == heldAfterInterrupt {
		t.Fatalf("queue after the new message: %+v", v)
	}
}

func TestInterruptWritesNothingUnlessATurnRuns(t *testing.T) {
	if isolate(t) {
		return
	}
	e, _, run, log, _ := interruptFixture(t)
	oldWait := interruptWait
	interruptWait = 300 * time.Millisecond
	t.Cleanup(func() { interruptWait = oldWait })

	// The card said working when the user clicked, but the turn has ended on
	// screen (the state lags): Esc on an empty prompt is not sent.
	stubScreen(t, idleScreen, nil)
	if code, res, body := postInterrupt(t, e, run); code != http.StatusOK || res.Sent || res.Reason != "idle" {
		t.Fatalf("idle prompt: %d %s", code, body)
	}
	stayLog(t, log, "", 50*time.Millisecond)

	// A failed write sends nothing, holds nothing and can be retried.
	stubScreen(t, busyScreen, nil)
	oldInput := interruptInput
	interruptInput = func(*Server, context.Context, ptyd.Info, []byte, func() error) error { return errors.New("ptyd down") }
	e.do(http.MethodPost, "/api/agents/"+run+"/queue", map[string]any{"text": "排队的", "submit": true}, bearer)
	if code, _, body := postInterrupt(t, e, run); code != http.StatusInternalServerError {
		t.Fatalf("failed write: %d %s", code, body)
	}
	interruptInput = oldInput
	if v := getQueue(t, e, run); v.Hold == heldAfterInterrupt {
		t.Fatalf("a failed write held the queue: %+v", v)
	}

	// The turn does not stop: the key went in, the answer says so, and a
	// click while one is in flight is refused instead of typing Esc twice.
	done := make(chan interruptResult, 1)
	go func() { _, res, _ := postInterrupt(t, e, run); done <- res }()
	waitLog(t, log, "\x1b")
	if code, _, body := postInterrupt(t, e, run); code != http.StatusConflict || !strings.Contains(body, "正在打断") {
		t.Fatalf("concurrent interrupt: %d %s", code, body)
	}
	if res := <-done; !res.Sent || res.Stopped || res.Reason != "timeout" {
		t.Fatalf("timeout: %+v", res)
	}
	if code, res, body := postInterrupt(t, e, run); code != http.StatusOK || !res.Sent {
		t.Fatalf("retry after timeout: %d %s", code, body)
	}
	waitLog(t, log, "\x1b\x1b")
}

func TestInterruptKeyByEngine(t *testing.T) {
	for engine, want := range map[string]string{"claude": "\x1b", "codex": "\x1b", "other": "", "gemini": "", "": ""} {
		if got := interruptKey(engine); got != want {
			t.Errorf("interruptKey(%q) = %q, want %q", engine, got, want)
		}
	}
}

// A queue held by 「打断」 does not go to Codex's own queue either (that
// would start the stopped Agent again); the next message releases it there.
func TestHeldQueueSkipsCodexNativeQueue(t *testing.T) {
	if isolate(t) {
		return
	}
	c := startCodexAgent(t, true)
	c.working()
	c.waitState("working")
	if err := store.Write(c.run, queueFileName, queueDoc{Items: []queueItem{{ID: "held", Text: "held", Submit: true}}, HeldAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	c.e.s.queue.kick(c.run)
	time.Sleep(200 * time.Millisecond)
	if n := len(c.nativeCalls()); n != 0 {
		t.Fatalf("held message went to Codex's queue: %q", c.nativeCalls())
	}
	c.post(map[string]any{"text": "next", "submit": true})
	c.waitNative("held")
}

// interruptNow stops the fixture's working turn: the fake CLI's turn ends
// (Stop) once it has read the Esc.
func interruptNow(t *testing.T, e *env, run, log string, hook func(string)) interruptResult {
	t.Helper()
	stubScreen(t, busyScreen, nil)
	go func() {
		for i := 0; i < 500; i++ {
			if b, _ := os.ReadFile(log); strings.Contains(string(b), "\x1b") {
				hook("Stop")
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	code, res, body := postInterrupt(t, e, run)
	if code != http.StatusOK || !res.Stopped {
		t.Fatalf("interrupt: %d %s", code, body)
	}
	return res
}

func queueOne(t *testing.T, e *env, run, text string) {
	t.Helper()
	if w := e.do(http.MethodPost, "/api/agents/"+run+"/queue", map[string]any{"text": text, "submit": true}, bearer); w.Code != http.StatusOK {
		t.Fatalf("queue: %d %s", w.Code, w.Body)
	}
}

// BG22-02: an automatic delivery — cmd/loomd's SCM/CI failure report, same
// options — only joins a queue held by 「打断」; the user's own next message
// releases it.
func TestAutomaticDeliveryKeepsTheInterruptHold(t *testing.T) {
	if isolate(t) {
		return
	}
	e, _, run, log, hook := interruptFixture(t)
	queueOne(t, e, run, "排队的")
	if res := interruptNow(t, e, run, log, hook); res.Held != 1 {
		t.Fatalf("held: %+v", res)
	}
	if _, err := e.s.Deliver(run, "CI 失败", DeliverOptions{When: "queue", Submit: true, Source: "automation"}); err != nil {
		t.Fatal(err)
	}
	stayLog(t, log, "\x1b", 200*time.Millisecond)
	if v := getQueue(t, e, run); len(v.Items) != 2 || v.Hold != heldAfterInterrupt {
		t.Fatalf("queue after the automatic message: %+v", v)
	}
	if w := e.do(http.MethodPost, "/api/agents/"+run+"/queue", map[string]any{"text": "继续", "submit": true, "source": "composer"}, bearer); w.Code != http.StatusOK {
		t.Fatalf("user message: %d %s", w.Code, w.Body)
	}
	waitLog(t, log, "\x1b"+ps+"排队的"+pe+"\r")
}

// BG38-01: with nothing queued 「打断」 holds nothing, so a later failure
// report reaches the stopped Agent like any idle one.
func TestEmptyQueueInterruptIsNotHeld(t *testing.T) {
	if isolate(t) {
		return
	}
	e, _, run, log, hook := interruptFixture(t)
	if res := interruptNow(t, e, run, log, hook); res.Held != 0 {
		t.Fatalf("held: %+v", res)
	}
	if _, err := e.s.Deliver(run, "CI 失败", DeliverOptions{When: "queue", Submit: true, Source: "automation"}); err != nil {
		t.Fatal(err)
	}
	waitLog(t, log, "\x1b"+ps+"CI 失败"+pe+"\r")
}

// say appends one record to the run's Claude transcript, the way the CLI
// writes what reached it; session "" is the run's current one.
func say(t *testing.T, run, session, line string) {
	t.Helper()
	m, err := store.Manifest(run)
	if err != nil {
		t.Fatal(err)
	}
	if session == "" {
		session = providers.BindExplicit(m).SessionID
	}
	path := providers.ClaudeTranscriptPath(providers.NativeHome(m), m.CWD, session)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(line + "\n"); err != nil {
		t.Fatal(err)
	}
}

func userRecord(id, text string) string {
	b, _ := json.Marshal(map[string]any{"type": "user", "uuid": id, "timestamp": time.Now().UTC().Format(time.RFC3339Nano), "message": map[string]any{"role": "user", "content": text}})
	return string(b)
}

// BG38-01, BG68-01: what the user really sends in the terminal itself — a
// prompt that reaches the CLI as a user turn — releases the hold. Keys alone
// do not: an empty Enter, Enter inside a pasted block, or a slash command
// (/clear) that never becomes a prompt.
func TestUserTurnReleasesTheInterruptHold(t *testing.T) {
	if isolate(t) {
		return
	}
	e, _, run, log, hook := interruptFixture(t)
	queueOne(t, e, run, "排队的")
	interruptNow(t, e, run, log, hook)
	terms, _ := e.s.agentTerminals()
	conn, _, err := e.dial("/api/terminals/"+terms[run].ID+"/io?t="+testToken, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	keys := "\r" + ps + "第一行\r第二行" + pe + "/clear\r"
	if conn.Write(context.Background(), websocket.MessageBinary, []byte(keys)) != nil {
		t.Fatal("terminal socket write")
	}
	waitLog(t, log, "\x1b"+keys)
	say(t, run, "", userRecord("c1", "<command-name>/clear</command-name>"))
	time.Sleep(300 * time.Millisecond)
	if v := getQueue(t, e, run); v.Hold != heldAfterInterrupt {
		t.Fatalf("keys released the hold: %+v", v)
	}
	say(t, run, "", userRecord("u1", "接着做"))
	// Released; the held message follows the turn that prompt started.
	waitQueue(t, e, run, func(v queueView) bool { return v.Hold != heldAfterInterrupt })
	stayLog(t, log, "\x1b"+keys, 100*time.Millisecond)
	hook("Stop")
	waitLog(t, log, "\x1b"+keys+ps+"排队的"+pe+"\r")
}

// BG68-01: after /clear the held instructions belong to a conversation that
// is gone. The user's next prompt releases the hold, but those messages are
// parked — never sent on their own — until the user sends them (立即发送) or
// withdraws them.
func TestClearedSessionParksTheHeldMessages(t *testing.T) {
	if isolate(t) {
		return
	}
	e, _, run, log, hook := interruptFixture(t)
	queueOne(t, e, run, "旧指令")
	interruptNow(t, e, run, log, hook)
	m, _ := store.Manifest(run)
	fresh := store.UUID()
	if err := store.Write(run, "binding.json", providers.Binding{SessionID: fresh, Transcript: providers.ClaudeTranscriptPath(providers.NativeHome(m), m.CWD, fresh)}); err != nil {
		t.Fatal(err)
	}
	say(t, run, fresh, userRecord("n1", "新会话的第一句"))
	v := waitQueue(t, e, run, func(v queueView) bool { return len(v.Items) == 1 && v.Items[0].Parked })
	if !strings.Contains(v.Hold, "会话已清空") {
		t.Fatalf("parked hold: %+v", v)
	}
	// A new message of the user's goes out; the parked one stays.
	queueOne(t, e, run, "新的")
	sendHook(t, map[string]any{"hook_event_name": "Stop", "session_id": fresh})
	waitLog(t, log, "\x1b"+ps+"新的"+pe+"\r")
	stayLog(t, log, "\x1b"+ps+"新的"+pe+"\r", 200*time.Millisecond)
	if w := e.do(http.MethodPost, "/api/agents/"+run+"/queue/"+v.Items[0].ID+"/send", nil, bearer); w.Code != http.StatusOK {
		t.Fatalf("send the parked one: %d %s", w.Code, w.Body)
	}
	waitLog(t, log, "\x1b"+ps+"新的"+pe+"\r"+ps+"旧指令"+pe+"\r")
}

// 「立即发送」 is the user's explicit go-ahead: it releases the hold too.
func TestSendNowReleasesTheInterruptHold(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{LoadEvery: 10 * time.Millisecond, PollEvery: 50 * time.Millisecond, QueueEvery: 20 * time.Millisecond, EnterDelay: 5 * time.Millisecond})
	fakeAgent(t, e)
	a, _ := e.repos()
	run, _, _, log := queueAgent(t, e, e.workspace(a), a)
	if err := store.Write(run, queueFileName, queueDoc{Items: []queueItem{{ID: "held", Text: "暂停的", Submit: true}}, HeldAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	if w := e.do(http.MethodPost, "/api/agents/"+run+"/queue/held/send", nil, bearer); w.Code != http.StatusOK {
		t.Fatalf("send now: %d %s", w.Code, w.Body)
	}
	waitLog(t, log, ps+"暂停的"+pe+"\r")
	var doc queueDoc
	if err := store.Read(run, queueFileName, &doc); err != nil || !doc.HeldAt.IsZero() {
		t.Fatalf("hold after 立即发送: %+v %v", doc, err)
	}
}

// BG79-01: Argo's own 「继续」 — plan continuation and the automatic resume
// after an upstream error — is not the user carrying on: it is not typed
// into a run whose queue 「打断」 holds, so it cannot release the hold either.
func TestAutomaticContinueLeavesAHeldRunAlone(t *testing.T) {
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
	if err := store.Write(run, queueFileName, queueDoc{Items: []queueItem{{ID: "held", Text: "暂停的", Submit: true}}, HeldAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	stubScreen(t, idleScreen, nil)
	for _, name := range []string{"UserPromptSubmit", "StopFailure"} {
		sendHook(t, map[string]any{"hook_event_name": name, "session_id": session, "error": "rate_limit"})
	}
	card := waitCard(t, e, ws, run, func(c agentCard) bool { return c.State == state.Error })
	plan := planContinue(t, e, run)
	var auto resumeResult
	e.api(http.MethodPost, "/api/agents/"+run+"/resume", map[string]any{"auto": true, "error": card.ErrorAt}, &auto)
	for name, r := range map[string]resumeResult{"error resume": auto, "plan continuation": plan} {
		if r.Sent || r.Reason != "held" {
			t.Errorf("%s: %+v", name, r)
		}
	}
	stayLog(t, log, "", 100*time.Millisecond)
	if v := getQueue(t, e, run); v.Hold != heldAfterInterrupt {
		t.Fatalf("hold after the automatic attempts: %+v", v)
	}
}

// Merged with AG-04 (an automatic 「继续」 sends the queued messages first):
// messages parked after /clear (BG68-01) are the user's to send, so neither
// the error auto-resume nor plan continuation types them, and both say why.
func TestAutomaticContinueLeavesParkedMessagesAlone(t *testing.T) {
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
	if err := store.Write(run, queueFileName, queueDoc{Items: []queueItem{{ID: "old", Text: "旧指令", Submit: true, Parked: true}}}); err != nil {
		t.Fatal(err)
	}
	stubScreen(t, idleScreen, nil)
	for _, name := range []string{"UserPromptSubmit", "StopFailure"} {
		sendHook(t, map[string]any{"hook_event_name": name, "session_id": session, "error": "rate_limit"})
	}
	card := waitCard(t, e, ws, run, func(c agentCard) bool { return c.State == state.Error })
	var auto resumeResult
	e.api(http.MethodPost, "/api/agents/"+run+"/resume", map[string]any{"auto": true, "error": card.ErrorAt}, &auto)
	plan := planContinue(t, e, run)
	for name, r := range map[string]resumeResult{"error resume": auto, "plan continuation": plan} {
		if r.Sent || r.Message != parkedContinue {
			t.Errorf("%s: %+v", name, r)
		}
	}
	stayLog(t, log, "", 100*time.Millisecond)
	// With a message of the user's behind it, that one answers the
	// auto-resume; the parked one stays.
	if w := e.do(http.MethodPost, "/api/agents/"+run+"/queue", map[string]any{"text": "新的", "submit": true, "when": "queue"}, bearer); w.Code != http.StatusOK {
		t.Fatalf("queue: %d %s", w.Code, w.Body)
	}
	e.api(http.MethodPost, "/api/agents/"+run+"/resume", map[string]any{"auto": true, "error": card.ErrorAt}, &auto)
	if !auto.Sent || auto.Reason != "queued" {
		t.Fatalf("auto-resume with a live message: %+v", auto)
	}
	waitLog(t, log, ps+"新的"+pe+"\r")
	if v := getQueue(t, e, run); len(v.Items) != 1 || v.Items[0].ID != "old" {
		t.Fatalf("queue: %+v", v)
	}
}

// BG411-01: 「打断」 that lands after the automatic 「继续」 checked the queue
// and before it types — set here from the last check before the write, the
// empty-prompt look at the screen — still stops it: nothing is typed and the
// answer says held. Plan continuation and the error auto-resume both.
func TestAutomaticContinueRechecksTheHoldBeforeWriting(t *testing.T) {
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
	for _, name := range []string{"UserPromptSubmit", "StopFailure"} {
		sendHook(t, map[string]any{"hook_event_name": name, "session_id": session, "error": "rate_limit"})
	}
	card := waitCard(t, e, ws, run, func(c agentCard) bool { return c.State == state.Error })
	// holdNow is 「打断」 landing now, the way interruptAgent sets it: under
	// the queue lock when it is free; when the writer holds it (a lock
	// order that keeps it across the checks) the hold is already ruled out
	// by that order, and it is set in place to prove the last look still
	// catches it.
	holdNow := func() {
		h := e.s.queue
		h.mu.Lock()
		q := h.runs[run]
		h.mu.Unlock()
		if q == nil {
			if err := store.Write(run, queueFileName, queueDoc{HeldAt: time.Now().UTC()}); err != nil {
				t.Error(err)
			}
			return
		}
		if q.mu.TryLock() {
			defer q.mu.Unlock()
		}
		q.doc.HeldAt = time.Now().UTC()
	}
	for name, attempt := range map[string]func() resumeResult{
		"plan continuation": func() resumeResult { return planContinue(t, e, run) },
		"error resume": func() resumeResult {
			var r resumeResult
			e.api(http.MethodPost, "/api/agents/"+run+"/resume", map[string]any{"auto": true, "error": card.ErrorAt}, &r)
			return r
		},
	} {
		armed := true // the first screen read is the empty-prompt check before the write
		r := func() resumeResult {
			defer swapResumeScreen(func(*Server, string) (ptyd.Screen, error) {
				if armed {
					armed = false
					holdNow()
				}
				return idleScreen, nil
			})()
			return attempt()
		}()
		if r.Sent || r.Reason != "held" {
			t.Errorf("%s: %+v", name, r)
		}
		stayLog(t, log, "", 100*time.Millisecond)
		releaseForTest(t, e, run)
	}
	// 「打断」 holds only when messages are queued (BG38-01): the error
	// auto-resume would send those instead of 「继续」 (AG-04); they wait too.
	if w := e.do(http.MethodPost, "/api/agents/"+run+"/queue", map[string]any{"text": "排队的", "submit": true, "when": "queue"}, bearer); w.Code != http.StatusOK {
		t.Fatalf("queue: %d %s", w.Code, w.Body)
	}
	armed := true
	var r resumeResult
	func() {
		defer swapResumeScreen(func(*Server, string) (ptyd.Screen, error) {
			if armed {
				armed = false
				holdNow()
			}
			return idleScreen, nil
		})()
		e.api(http.MethodPost, "/api/agents/"+run+"/resume", map[string]any{"auto": true, "error": card.ErrorAt}, &r)
	}()
	if r.Sent || r.Reason != "held" {
		t.Errorf("error resume with a queued message: %+v", r)
	}
	stayLog(t, log, "", 100*time.Millisecond)
}

// releaseForTest clears the run's interrupt hold, as the user's next message would.
func releaseForTest(t *testing.T, e *env, run string) {
	t.Helper()
	q, err := e.s.queue.get(run)
	if err != nil {
		t.Fatal(err)
	}
	defer e.s.queue.release(run, q)
	q.mu.Lock()
	defer q.mu.Unlock()
	q.doc.HeldAt = time.Time{}
	if err := q.save(run); err != nil {
		t.Fatal(err)
	}
}

// BG87-02: a queue that cannot be read may be held; Argo's automatic
// 「继续」 is not typed then, and the failure is reported instead.
func TestAutomaticContinueStopsOnAnUnreadableQueue(t *testing.T) {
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
	dir, _ := store.Dir(run)
	stubScreen(t, idleScreen, nil)
	for _, name := range []string{"UserPromptSubmit", "StopFailure"} {
		sendHook(t, map[string]any{"hook_event_name": name, "session_id": session, "error": "rate_limit"})
	}
	card := waitCard(t, e, ws, run, func(c agentCard) bool { return c.State == state.Error })
	write(t, filepath.Join(dir, queueFileName), "{not json")
	plan := planContinue(t, e, run)
	var auto resumeResult
	e.api(http.MethodPost, "/api/agents/"+run+"/resume", map[string]any{"auto": true, "error": card.ErrorAt}, &auto)
	for name, r := range map[string]resumeResult{"plan continuation": plan, "error resume": auto} {
		if r.Sent || r.Reason != "failed" || !strings.Contains(r.Message, "排队") {
			t.Errorf("%s: %+v", name, r)
		}
	}
	stayLog(t, log, "", 100*time.Millisecond)
}

// planContinue runs the plan-continuation write once, with the team view
// the engine reads it under.
func planContinue(t *testing.T, e *env, run string) resumeResult {
	t.Helper()
	terms, err := e.s.agentTerminals()
	if err != nil {
		t.Fatal(err)
	}
	v, err := e.s.agents.team(run, terms[run].ID)
	if err != nil {
		t.Fatal(err)
	}
	return e.s.continues.sendContinue(run, v, "继续")
}
