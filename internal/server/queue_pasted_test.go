package server

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"loom/internal/agent/providers"
	"loom/internal/agent/state"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
)

// BG129-01: a queued message whose paste went in but whose Enter a
// permission dialog held back stays first in the queue, marked pasted (待确认),
// instead of counting as sent. Nothing else goes in behind it — the next
// paste would join the text left in the input box. 「发送（回车）」 presses only
// the Enter; the transcript showing the user sent it in the terminal clears it
// too.
func TestPastedMessageHoldsTheQueue(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{LoadEvery: 10 * time.Millisecond, PollEvery: 50 * time.Millisecond, QueueEvery: 20 * time.Millisecond, EnterDelay: 300 * time.Millisecond})
	fakeAgent(t, e)
	a, _ := e.repos()
	ws := e.workspace(a)
	run, launch, session, log := queueAgent(t, e, ws, a)
	t.Setenv("LOOM_RUN_ID", run)
	t.Setenv("LOOM_LAUNCH_ID", launch)
	hook := func(name string) {
		sendHook(t, map[string]any{"hook_event_name": name, "session_id": session, "source": "startup"})
	}
	rule := strings.Repeat("─", 40)
	draft := func(text string) *ptyd.Screen {
		return &ptyd.Screen{Lines: []string{rule, "❯ " + text, rule}, CursorX: 2 + 2*len([]rune(text)), CursorY: 1}
	}
	// The screen: the prompt until the next input after dialogOn reached
	// ptyd (the paste; ptyd stamps it on write, the Enter waits 300 ms),
	// then the dialog.
	old := resumeScreen
	t.Cleanup(func() { resumeScreen = old })
	var dialogSince atomic.Pointer[time.Time]
	var after atomic.Pointer[ptyd.Screen] // the screen once the dialog is answered
	resumeScreen = func(s *Server, id string) (ptyd.Screen, error) {
		if s := after.Load(); s != nil {
			return *s, nil
		}
		if since := dialogSince.Load(); since != nil {
			if info, err := s.PTY.Get(id); err == nil && info.InputAt.After(*since) {
				return permissionScreen, nil
			}
		}
		return promptScreen, nil
	}
	dialogOn := func() { now := time.Now(); dialogSince.Store(&now) }
	queue := "/api/agents/" + run + "/queue"
	pasted := func(first string) queueView {
		t.Helper()
		v := waitQueue(t, e, run, func(v queueView) bool { return len(v.Items) > 0 && v.Items[0].Pasted != nil })
		if v.Items[0].Text != first || !strings.Contains(v.Hold, "没有按回车") {
			t.Fatalf("pasted head: %+v", v)
		}
		return v
	}

	hook("SessionStart")
	hook("UserPromptSubmit")
	waitCard(t, e, ws, run, func(c agentCard) bool { return c.State == state.Working })
	var first, second DeliverResult
	e.api(http.MethodPost, queue, map[string]any{"text": "先别删", "submit": true, "when": "queue"}, &first)
	e.api(http.MethodPost, queue, map[string]any{"text": "再跑测试", "submit": true, "when": "queue"}, &second)
	dialogOn()
	hook("Stop")
	v := pasted("先别删")
	if len(v.Items) != 2 {
		t.Fatalf("queue after the held Enter: %+v", v.Items)
	}
	typed := ps + "先别删" + pe
	stayLog(t, log, typed, 150*time.Millisecond) // the next one is not pasted behind it

	// The dialog is answered; the text is still in the box. Nothing may
	// write in front of it, and 「立即发送」 of the next one is refused.
	after.Store(draft("先别删"))
	if w := e.do(http.MethodPost, queue, map[string]any{"text": "插一句", "submit": true, "when": "now"}, bearer); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "输入框") {
		t.Fatalf("now behind a pasted message: %d %s", w.Code, w.Body)
	}
	for _, tc := range []struct {
		method, path string
		body         any
	}{
		{http.MethodPost, queue + "/" + second.Item.ID + "/send", nil},
		{http.MethodPut, queue + "/" + first.Item.ID, map[string]any{"text": "改过"}},
		{http.MethodPut, queue, map[string]any{"order": []string{second.Item.ID, first.Item.ID}}},
	} {
		if w := e.do(tc.method, tc.path, tc.body, bearer); w.Code != http.StatusConflict {
			t.Fatalf("%s %s behind a pasted message: %d %s", tc.method, tc.path, w.Code, w.Body)
		}
	}
	// BG200-01: after the user's click was decided, the box changed. Only
	// the message itself gets the Enter, never the user's own draft.
	for _, tc := range []struct{ box, want string }{
		{"先别删，再补一句", "不一样"},
		{"我自己写的半句", "已经没有"},
	} {
		after.Store(draft(tc.box))
		if w := e.do(http.MethodPost, queue+"/"+first.Item.ID+"/send", nil, bearer); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), tc.want) {
			t.Fatalf("send with %q in the box: %d %s", tc.box, w.Code, w.Body)
		}
	}
	after.Store(draft("先别删"))
	stayLog(t, log, typed, 100*time.Millisecond)
	// 「发送（回车）」: the Enter only, no second paste.
	if w := e.do(http.MethodPost, queue+"/"+first.Item.ID+"/send", nil, bearer); w.Code != http.StatusOK {
		t.Fatalf("send the pasted one: %d %s", w.Code, w.Body)
	}
	typed += "\r"
	waitLog(t, log, typed)
	if v := getQueue(t, e, run); len(v.Items) != 1 || v.Items[0].ID != second.Item.ID || v.Items[0].Pasted != nil {
		t.Fatalf("after its Enter: %+v", v.Items)
	}

	// Again, and this time the user edits it and presses Enter in the
	// terminal (BG200-02): a record the user did not type changes nothing;
	// their prompt, whatever its text, means it left the box, and the queue
	// goes on and says so.
	after.Store(nil)
	hook("UserPromptSubmit")
	waitCard(t, e, ws, run, func(c agentCard) bool { return c.State == state.Working })
	dialogOn()
	hook("Stop")
	pasted("再跑测试")
	typed += ps + "再跑测试" + pe
	waitLog(t, log, typed)
	e.api(http.MethodPost, queue, map[string]any{"text": "第三条", "submit": true, "when": "queue"}, nil)
	stayLog(t, log, typed, 100*time.Millisecond)
	after.Store(draft(""))
	m, err := store.Manifest(run)
	if err != nil {
		t.Fatal(err)
	}
	path := providers.ClaudeRunTranscript(m)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString(`{"type":"user","message":{"role":"user","content":"<task-notification>\n<task-id>b1</task-id>"},"origin":{"kind":"task-notification"}}` + "\n")
	f.Sync()
	stayLog(t, log, typed, 150*time.Millisecond)
	f.WriteString(`{"type":"user","message":{"role":"user","content":"再跑测试，顺便看下日志"},"promptId":"p2"}` + "\n")
	f.Close()
	v = waitQueue(t, e, run, func(v queueView) bool { return v.PastedOut != nil })
	if v.PastedOut.Text != "再跑测试" || !v.PastedOut.Edited {
		t.Fatalf("after the user's own Enter: %+v", v.PastedOut)
	}
	waitLog(t, log, typed+ps+"第三条"+pe+"\r")
}

// BG129-01: the automatic resume of an errored run gives way to a pasted
// message too: neither it nor 「继续」 is typed behind its text.
func TestAutoResumeWaitsBehindAPastedMessage(t *testing.T) {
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
	e.api(http.MethodPost, "/api/agents/"+run+"/queue", map[string]any{"text": "先别继续", "submit": true, "source": "composer"}, nil)
	q, err := e.s.queue.get(run)
	if err != nil {
		t.Fatal(err)
	}
	q.mu.Lock()
	q.doc.Items[0].Pasted = &pastedMark{At: time.Now()}
	q.mu.Unlock()
	e.s.queue.release(run, q)
	stubScreen(t, idleScreen, nil)
	var r resumeResult
	e.api(http.MethodPost, "/api/agents/"+run+"/resume", map[string]any{"auto": true, "error": card.ErrorAt}, &r)
	if r.Sent || !strings.Contains(r.Message, "没有按回车") {
		t.Fatalf("auto resume behind a pasted message: %+v", r)
	}
	stayLog(t, log, "", 100*time.Millisecond)
}

// BG244-02: a folded paste is told by its number, read off the first screen
// that shows the box: another paste of as many lines in its place does not
// get the Enter; the paste itself does.
func TestPastedFoldedPasteNeedsItsNumber(t *testing.T) {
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
	sendHook(t, map[string]any{"hook_event_name": "SessionStart", "session_id": session, "source": "startup"})
	sendHook(t, map[string]any{"hook_event_name": "UserPromptSubmit", "session_id": session})
	waitCard(t, e, ws, run, func(c agentCard) bool { return c.State == state.Working })
	var lines []string
	for i := range 40 {
		lines = append(lines, "line "+string(rune('a'+i%26)))
	}
	text := strings.Join(lines, "\n")
	rule := strings.Repeat("─", 40)
	var screen atomic.Pointer[ptyd.Screen]
	box := func(n string) {
		screen.Store(&ptyd.Screen{Lines: []string{rule, "❯ [Pasted text #" + n + " +39 lines]", rule}, CursorX: 28, CursorY: 1})
	}
	old := resumeScreen
	t.Cleanup(func() { resumeScreen = old })
	resumeScreen = func(*Server, string) (ptyd.Screen, error) { return *screen.Load(), nil }
	box("1")
	var item DeliverResult
	e.api(http.MethodPost, "/api/agents/"+run+"/queue", map[string]any{"text": text, "submit": true, "when": "queue"}, &item)
	q, err := e.s.queue.get(run)
	if err != nil {
		t.Fatal(err)
	}
	q.mu.Lock()
	q.doc.Items[0].Pasted = &pastedMark{At: time.Now(), Engine: "claude"}
	q.mu.Unlock()
	e.s.queue.release(run, q)
	sendHook(t, map[string]any{"hook_event_name": "Stop", "session_id": session})
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		q.mu.Lock()
		got := q.doc.Items[0].Pasted.Placeholder
		q.mu.Unlock()
		if got == "[Pasted text #1 +39 lines]" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("placeholder recorded: %q", got)
		}
	}
	send := "/api/agents/" + run + "/queue/" + item.Item.ID + "/send"
	box("2") // the user's own paste of as many lines
	if w := e.do(http.MethodPost, send, nil, bearer); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "已经没有") {
		t.Fatalf("send with another folded paste: %d %s", w.Code, w.Body)
	}
	stayLog(t, log, "", 100*time.Millisecond)
	box("1")
	if w := e.do(http.MethodPost, send, nil, bearer); w.Code != http.StatusOK {
		t.Fatalf("send its own paste: %d %s", w.Code, w.Body)
	}
	waitLog(t, log, "\r")
}

func TestPastedDeliverReadyNotifiesSkipsRedundantSavesAndResolvesTranscript(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{LoadEvery: 10 * time.Millisecond, PollEvery: 50 * time.Millisecond, QueueEvery: time.Hour, EnterDelay: 20 * time.Millisecond})
	fakeAgent(t, e)
	a, _ := e.repos()
	ws := e.workspace(a)
	run, launch, session, _ := queueAgent(t, e, ws, a)
	t.Setenv("LOOM_RUN_ID", run)
	t.Setenv("LOOM_LAUNCH_ID", launch)
	sendHook(t, map[string]any{"hook_event_name": "SessionStart", "session_id": session, "source": "startup"})
	sendHook(t, map[string]any{"hook_event_name": "UserPromptSubmit", "session_id": session})
	waitCard(t, e, ws, run, func(c agentCard) bool { return c.State == state.Working })

	e.api(http.MethodPost, "/api/agents/"+run+"/queue", map[string]any{"text": "single line pasted", "submit": true, "when": "queue"}, nil)

	old := resumeScreen
	t.Cleanup(func() { resumeScreen = old })
	var dialogSince atomic.Pointer[time.Time]
	resumeScreen = func(s *Server, id string) (ptyd.Screen, error) {
		if since := dialogSince.Load(); since != nil {
			if info, err := s.PTY.Get(id); err == nil && info.InputAt.After(*since) {
				return permissionScreen, nil
			}
		}
		return promptScreen, nil
	}
	sendHook(t, map[string]any{"hook_event_name": "Stop", "session_id": session})
	waitCard(t, e, ws, run, func(c agentCard) bool { return c.State == state.Done })

	// A subscription normally starts an immediate poll, which also kicks the
	// queue. Let this test's deliverReady be the only writer and event source.
	e.s.agents.close()
	sub, unsub := e.s.agents.subscribe()
	defer unsub()
	now := time.Now()
	dialogSince.Store(&now)
	terms, err := e.s.agentTerminals()
	if err != nil {
		t.Fatal(err)
	}
	if n, err := e.s.queue.deliverReady(run, terms); n != 0 || err != errPasted {
		t.Fatalf("deliverReady on dialog after paste: n=%d err=%v, want 0 errPasted", n, err)
	}
	// deliverReady must notify SSE subscribers when errPasted happens.
	notified := false
	deadline := time.After(time.Second)
	for !notified {
		select {
		case ev := <-sub.C:
			if ev.Run == run {
				notified = true
			}
		case <-deadline:
			t.Fatal("deliverReady did not notify SSE subscribers on errPasted")
		}
	}

	// Steady polls while pasted head is unchanged must NOT rewrite queue.json.
	dir, err := store.Dir(run)
	if err != nil {
		t.Fatal(err)
	}
	qPath := filepath.Join(dir, queueFileName)
	stBefore, err := os.Stat(qPath)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(15 * time.Millisecond)
	for range 3 {
		if n, err := e.s.queue.deliverReady(run, terms); n != 0 || err != nil {
			t.Fatalf("steady deliverReady: n=%d err=%v", n, err)
		}
	}
	stAfter, err := os.Stat(qPath)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(stBefore, stAfter) || !stBefore.ModTime().Equal(stAfter.ModTime()) {
		t.Fatalf("steady deliverReady spuriously rewrote queue.json: before=%v after=%v", stBefore.ModTime(), stAfter.ModTime())
	}

	// A paste made before binding has neither a path nor a session. Binding
	// the first transcript must lazily resolve the path
	// and detect the sent prompt.
	q, err := e.s.queue.get(run)
	if err != nil {
		t.Fatal(err)
	}
	defer e.s.queue.release(run, q)
	q.mu.Lock()
	q.doc.Items[0].Pasted.Path = ""
	q.doc.Items[0].Pasted.Session = ""
	q.doc.Items[0].Pasted.Offset = 9999
	q.mu.Unlock()

	m, err := store.Manifest(run)
	if err != nil {
		t.Fatal(err)
	}
	newSession := "switched-session-id"
	newPath := providers.ClaudeTranscriptPath(providers.NativeHome(m), m.CWD, newSession)
	if err := store.Write(run, "binding.json", providers.Binding{SessionID: newSession, Transcript: newPath}); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(newPath), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(newPath, []byte(`{"type":"user","message":{"role":"user","content":"single line pasted"}}`+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if n, err := e.s.queue.deliverReady(run, terms); n != 1 || err != nil {
		t.Fatalf("deliverReady after lazy transcript resolution: n=%d err=%v", n, err)
	}
	if v := getQueue(t, e, run); len(v.Items) != 0 || v.PastedOut == nil || v.PastedOut.Edited {
		t.Fatalf("expected verbatim pastedOut after lazy transcript resolve: %+v", v)
	}
}

func TestCodexPastedDraftSurvivesAsyncQuestionReply(t *testing.T) {
	if isolate(t) {
		return
	}
	c := startCodexAgent(t, true, func(tm *Timing) { tm.QueueEvery = time.Hour })
	var composer atomic.Pointer[ptyd.Screen]
	composer.Store(&ptyd.Screen{Lines: []string{"› synthetic queued draft", "", "  ? for shortcuts"}, CursorX: 24})
	oldScreen := resumeScreen
	resumeScreen = func(*Server, string) (ptyd.Screen, error) { return *composer.Load(), nil }
	t.Cleanup(func() { resumeScreen = oldScreen })

	fixturePath := filepath.Join("..", "agent", "providers", "testdata", "codex-async-ask.jsonl")
	raw, err := os.ReadFile(fixturePath)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.SplitAfter(string(raw), "\n")
	if len(lines) < 11 {
		t.Fatalf("fixture has %d lines, want >= 11", len(lines))
	}
	replyBlock := lines[9] + lines[10]
	if !strings.Contains(lines[9], "<send_user_message_question_reply>") || !strings.Contains(lines[10], `"UserMessage"`) {
		t.Fatalf("unexpected fixture lines 10-11:\n%s", replyBlock)
	}

	c.working()
	c.ask()
	c.waitState(string(state.Waiting))

	first := c.post(map[string]any{"text": "synthetic queued draft", "submit": true, "when": "queue"})
	second := c.post(map[string]any{"text": "synthetic follow-up item", "submit": true, "when": "queue"})
	stBefore, err := os.Stat(c.transcript)
	if err != nil {
		t.Fatal(err)
	}
	offsetBefore := stBefore.Size()

	q, err := c.e.s.queue.get(c.run)
	if err != nil {
		t.Fatal(err)
	}
	q.mu.Lock()
	q.doc.Items[0].Pasted = &pastedMark{At: time.Now().UTC(), Engine: "codex", Path: c.transcript, Offset: offsetBefore}
	if err := q.save(c.run); err != nil {
		q.mu.Unlock()
		c.e.s.queue.release(c.run, q)
		t.Fatal(err)
	}
	q.mu.Unlock()
	c.e.s.queue.release(c.run, q)

	// Append real lines 10-11 (async question reply) from testdata/codex-async-ask.jsonl.
	f, err := os.OpenFile(c.transcript, os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(replyBlock); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	stAfterReply, err := os.Stat(c.transcript)
	if err != nil {
		t.Fatal(err)
	}

	terms, err := c.e.s.agentTerminals()
	if err != nil {
		t.Fatal(err)
	}
	if n, err := c.e.s.queue.deliverReady(c.run, terms); n != 0 || err != nil {
		t.Fatalf("deliverReady after async question reply: n=%d err=%v, want 0 nil", n, err)
	}
	v := c.queue()
	if v.PastedOut != nil {
		t.Fatalf("async question reply unexpectedly cleared pasted draft: %+v", v.PastedOut)
	}
	if len(v.Items) != 2 || v.Items[0].ID != first.Item.ID || v.Items[0].Pasted == nil {
		t.Fatalf("pasted draft did not stay at queue head: %+v", v.Items)
	}
	if got := c.ptyInput(); got != "" {
		t.Fatalf("unexpected PTY bytes written: %q", got)
	}
	if calls := c.nativeCalls(); len(calls) != 0 {
		t.Fatalf("unexpected native queue calls: %q", calls)
	}
	q, err = c.e.s.queue.get(c.run)
	if err != nil {
		t.Fatal(err)
	}
	q.mu.Lock()
	gotOffset := q.doc.Items[0].Pasted.Offset
	q.mu.Unlock()
	c.e.s.queue.release(c.run, q)
	if gotOffset != stAfterReply.Size() || gotOffset <= offsetBefore {
		t.Fatalf("pasted transcript offset = %d, want %d (> %d)", gotOffset, stAfterReply.Size(), offsetBefore)
	}

	// A subsequent real manual edit in the terminal clears the pasted draft.
	composer.Store(&ptyd.Screen{Lines: []string{"› ", "", "  ? for shortcuts"}, CursorX: 2})
	manual := `{"timestamp":"2026-11-06T06:16:00.000Z","type":"event_msg","payload":{"type":"item_completed","item":{"type":"UserMessage","content":[{"type":"text","text":"synthetic edited draft"}]}}}` + "\n"
	f, err = os.OpenFile(c.transcript, os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(manual); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if n, err := c.e.s.queue.deliverReady(c.run, terms); n != 1 || err != nil {
		t.Fatalf("deliverReady after manual edit: n=%d err=%v, want 1 nil", n, err)
	}
	v = c.queue()
	if v.PastedOut == nil || v.PastedOut.ID != first.Item.ID || v.PastedOut.Text != "synthetic queued draft" || !v.PastedOut.Edited {
		t.Fatalf("manual edit did not clear pasted draft as edited: %+v", v.PastedOut)
	}
	if len(v.Items) != 1 || v.Items[0].ID != second.Item.ID {
		t.Fatalf("remaining queue after manual edit: %+v", v.Items)
	}
}

func TestPastedQueueWaitsForEditedPromptToLeaveComposer(t *testing.T) {
	s, m, info := openingQueueFixture(t)
	terms := map[string]ptyd.Info{m.ID: info}
	st, err := os.Stat(m.Transcript)
	if err != nil {
		t.Fatal(err)
	}
	q, err := s.queue.get(m.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer s.queue.release(m.ID, q)
	q.mu.Lock()
	q.doc.Items = []queueItem{
		{ID: "pasted", Text: "draft waiting in the composer", Submit: true,
			Pasted: &pastedMark{At: time.Now(), Engine: "codex", Path: m.Transcript, Offset: st.Size()}},
		{ID: "follow-up", Text: "after the pasted draft", Submit: true},
	}
	err = q.save(m.ID)
	q.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	appendPrompt := func(text string) {
		t.Helper()
		f, err := os.OpenFile(m.Transcript, os.O_WRONLY|os.O_APPEND, 0600)
		if err != nil {
			t.Fatal(err)
		}
		_, err = f.WriteString(`{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"UserMessage","content":[{"type":"text","text":"` + text + `"}]}}}` + "\n")
		if closeErr := f.Close(); err != nil || closeErr != nil {
			t.Fatalf("write transcript: %v, close: %v", err, closeErr)
		}
	}
	stubScreen(t, ptyd.Screen{Lines: []string{"› draft waiting in the composer", "", "  ? for shortcuts"}, CursorX: 30}, nil)
	appendPrompt("another message reached the native session")
	if n, err := s.queue.deliverReady(m.ID, terms); n != 0 || err != nil {
		t.Fatalf("an unrelated prompt confirmed the waiting draft: %d %v", n, err)
	}
	target, err := s.queue.targetOf(m.ID, terms)
	if err != nil {
		t.Fatal(err)
	}
	q.mu.Lock()
	lockedSent, _ := q.pastedSentLocked(t.Context(), target)
	q.mu.Unlock()
	if lockedSent {
		t.Fatal("the Enter-only path also saw an unrelated confirmation")
	}
	stubScreen(t, ptyd.Screen{Lines: []string{"› ", "", "  ? for shortcuts"}, CursorX: 2}, nil)
	appendPrompt("draft after the user edited it")
	if n, err := s.queue.deliverReady(m.ID, terms); n != 1 || err != nil {
		t.Fatalf("edited submission with an empty composer: %d %v", n, err)
	}
	var reloaded runQueue
	if err := reloaded.load(m.ID); err != nil {
		t.Fatal(err)
	}
	got := reloaded.doc
	if len(got.Items) != 1 || got.Items[0].ID != "follow-up" || got.PastedOut == nil || got.PastedOut.ID != "pasted" || !got.PastedOut.Edited {
		t.Fatalf("incorrect pasted confirmation and tail: %+v", got)
	}
}
