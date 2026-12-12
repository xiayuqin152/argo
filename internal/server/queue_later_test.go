package server

import (
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/state"
	"loom/internal/agent/store"
)

// FT23-02: 「稍后发送」 keeps a message in the run's own file until its time,
// then hands it to the normal queue: an idle Agent gets it at once, one that
// waits on a question keeps it queued, one stopped by an error gets it (the
// user chose that moment, as with 「续跑」). A failed hand-over keeps it scheduled
// and delivers it once on the next look; the user can cancel it before.
func TestScheduledMessagesWaitForTheirTime(t *testing.T) {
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
	later := func(text string, at time.Time) DeliverResult {
		t.Helper()
		var res DeliverResult
		e.api(http.MethodPost, "/api/agents/"+run+"/queue", map[string]any{"text": text, "submit": true, "source": "composer", "notBefore": at.Format(time.RFC3339Nano)}, &res)
		return res
	}

	for _, tc := range []struct {
		name string
		at   time.Time
	}{
		{"in the past", time.Now().Add(-time.Second)},
		{"more than 7 days ahead", time.Now().Add(8 * 24 * time.Hour)},
	} {
		if w := e.do(http.MethodPost, "/api/agents/"+run+"/queue", map[string]any{"text": "x", "notBefore": tc.at.Format(time.RFC3339)}, bearer); w.Code != http.StatusBadRequest {
			t.Fatalf("%s: %d %s", tc.name, w.Code, w.Body)
		}
	}

	// Idle Agent, but not yet time: nothing is written; it is listed apart
	// from the queue, counted on the card and kept on disk.
	cancel := later("取消我", time.Now().Add(2*time.Hour))
	at := time.Now().Add(time.Hour)
	r := later("早上跑全量", at)
	if r.Delivered || r.Item == nil || len(r.Queue.Later) != 2 || len(r.Queue.Items) != 0 {
		t.Fatalf("scheduled: %+v", r)
	}
	var disk laterDoc
	if err := store.Read(run, laterFileName, &disk); err != nil || disk.Version != laterVersion || len(disk.Items) != 2 {
		t.Fatalf("on disk: %+v %v", disk, err)
	}
	if c := cardOf(t, e, ws, run); c.Queued != 2 {
		t.Fatalf("card queued: %d", c.Queued)
	}
	var v queueView
	e.api(http.MethodDelete, "/api/agents/"+run+"/queue/"+cancel.Item.ID, nil, &v)
	if len(v.Later) != 1 {
		t.Fatalf("cancel: %+v", v)
	}
	// Drive the existing promotion clock explicitly: disk/API reads above
	// may take arbitrarily long under load, without making the message due.
	promote := func(now time.Time) (int, error) {
		t.Helper()
		q, err := e.s.queue.get(run)
		if err != nil {
			t.Fatal(err)
		}
		defer e.s.queue.release(run, q)
		q.mu.Lock()
		defer q.mu.Unlock()
		return e.s.queue.promoteDue(run, q, now)
	}
	if n, err := promote(at.Add(-time.Nanosecond)); n != 0 || err != nil {
		t.Fatalf("before its time: promoted %d, error %v", n, err)
	}

	// Its time comes while the queue file cannot be written: it stays
	// scheduled, nothing is typed; once writable it goes out exactly once.
	dir, _ := store.Dir(run)
	defer os.Chmod(dir, 0700)
	if err := os.Chmod(dir, 0500); err != nil {
		t.Fatal(err)
	}
	if n, err := promote(at); n != 0 || err == nil {
		t.Fatalf("unwritable queue: promoted %d, error %v", n, err)
	}
	if v := getQueue(t, e, run); len(v.Later) != 1 || len(v.Items) != 0 {
		t.Fatalf("failed promotion changed the queue: %+v", v)
	}
	if b, err := os.ReadFile(log); err != nil || len(b) != 0 {
		t.Fatalf("typed before promotion: %q (%v)", b, err)
	}
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if n, err := promote(at); n != 1 || err != nil {
		t.Fatalf("retry at its time: promoted %d, error %v", n, err)
	}
	waitLog(t, log, ps+"早上跑全量"+pe+"\r")
	if v := getQueue(t, e, run); len(v.Later) != 0 || len(v.Items) != 0 {
		t.Fatalf("after delivery: %+v", v)
	}

	// Due while the Agent waits on a permission prompt: it joins the queue
	// and waits there; it is never typed into the prompt.
	hook := func(name string, extra map[string]any) {
		m := map[string]any{"hook_event_name": name, "session_id": session}
		for k, v := range extra {
			m[k] = v
		}
		sendHook(t, m)
	}
	hook("SessionStart", map[string]any{"source": "startup"})
	hook("UserPromptSubmit", nil)
	hook("PermissionRequest", map[string]any{"tool_name": "Bash", "tool_input": map[string]any{"command": "make test"}})
	waitCard(t, e, ws, run, func(c agentCard) bool { return c.State == state.Waiting })
	later("继续", time.Now().Add(100*time.Millisecond))
	waitQueue(t, e, run, func(v queueView) bool {
		return len(v.Later) == 0 && len(v.Items) == 1 && strings.Contains(v.Hold, "等你回答")
	})
	stayLog(t, log, ps+"早上跑全量"+pe+"\r", 100*time.Millisecond)

	// The turn then fails (a quota error): the scheduled 「继续」 goes out
	// as 「续跑」 would.
	hook("StopFailure", map[string]any{"error": "rate_limit", "error_details": "429"})
	waitLog(t, log, ps+"早上跑全量"+pe+"\r"+ps+"继续"+pe+"\r")
}

// A failed queue-later rewrite can leave a due copy on disk after the ordinary
// queue has already committed its sent receipt. Reloading must not promote that
// stale copy into deliverReady for a second send.
func TestScheduledPromotionDoesNotReplaySentItem(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{QueueEvery: time.Hour})
	const run = "later-sent-restart"
	testRun(t, run)
	it := queueItem{ID: "already-sent", Text: "只发一次", Submit: true, NotBefore: time.Now().Add(-time.Minute).UTC()}
	if err := store.Write(run, queueFileName, queueDoc{Sent: []string{it.ID}}); err != nil {
		t.Fatal(err)
	}
	if err := store.Write(run, laterFileName, laterDoc{Version: laterVersion, Items: []queueItem{it}}); err != nil {
		t.Fatal(err)
	}
	q, err := e.s.queue.get(run)
	if err != nil {
		t.Fatal(err)
	}
	defer e.s.queue.release(run, q)
	q.mu.Lock()
	defer q.mu.Unlock()
	n, err := e.s.queue.promoteDue(run, q, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if n != 0 || len(q.doc.Items) != 0 || len(q.later) != 0 {
		t.Fatalf("sent scheduled message promoted again: n=%d items=%+v later=%+v", n, q.doc.Items, q.later)
	}
	// The stale scheduled copy is cleaned up rather than reappearing on the
	// next restart.
	if err := q.load(run); err != nil {
		t.Fatal(err)
	}
	if len(q.doc.Items) != 0 || len(q.later) != 0 {
		t.Fatalf("sent scheduled message survived cleanup: items=%+v later=%+v", q.doc.Items, q.later)
	}
}

// A scheduled file a newer loomd wrote (another version) is neither
// delivered nor rewritten, and new scheduled messages are refused (D68).
func TestScheduledFileOfAnotherVersionIsLeftAlone(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	testRun(t, "runl")
	body := []byte(`{"version": 2, "items": [{"id": "x1", "text": "hi", "submit": true, "not_before": "2026-01-01T00:00:00Z"}]}` + "\n")
	if err := store.WriteFile("runl", laterFileName, body); err != nil {
		t.Fatal(err)
	}
	q, err := e.s.queue.get("runl")
	if err != nil {
		t.Fatal(err)
	}
	defer e.s.queue.release("runl", q)
	q.mu.Lock()
	n, perr := e.s.queue.promoteDue("runl", q, time.Now())
	q.mu.Unlock()
	if n != 0 || perr != nil || !strings.Contains(q.laterErr, "第 2 版") {
		t.Fatalf("promote: %d %v %q", n, perr, q.laterErr)
	}
	if _, err := e.s.Deliver("runl", "later", DeliverOptions{NotBefore: time.Now().Add(time.Hour)}); err == nil || !strings.Contains(err.Error(), "第 2 版") {
		t.Fatalf("schedule onto an unknown file: %v", err)
	}
	dir, _ := store.Dir("runl")
	if got, _ := os.ReadFile(dir + "/" + laterFileName); string(got) != string(body) {
		t.Fatalf("file rewritten: %s", got)
	}
}

// AG-16: 清空 is confirmed with the list the user saw; a message queued
// between the question and the click is not withdrawn with them.
func TestClearWithdrawsOnlyTheConfirmedMessages(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	testRun(t, "runc")
	if err := store.Write("runc", queueFileName, queueDoc{Items: []queueItem{{ID: "a", Text: "a"}, {ID: "b", Text: "b"}, {ID: "c", Text: "新来的"}}}); err != nil {
		t.Fatal(err)
	}
	if err := store.Write("runc", laterFileName, laterDoc{Version: laterVersion, Items: []queueItem{{ID: "l", Text: "l", NotBefore: time.Now().Add(time.Hour)}}}); err != nil {
		t.Fatal(err)
	}
	var v queueView
	e.api(http.MethodDelete, "/api/agents/runc/queue", map[string]any{"ids": []string{"a", "b", "l", "gone"}}, &v)
	if len(v.Items) != 1 || v.Items[0].ID != "c" || len(v.Later) != 0 {
		t.Fatalf("after a confirmed clear: %+v", v)
	}
	// BG76-02: the ids are required; there is no "clear everything" call.
	for _, body := range []any{nil, map[string]any{}} {
		if w := e.do(http.MethodDelete, "/api/agents/runc/queue", body, bearer); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "ids") {
			t.Fatalf("clear without ids %v: %d %s", body, w.Code, w.Body)
		}
	}
	if v := getQueue(t, e, "runc"); len(v.Items) != 1 {
		t.Fatalf("a refused clear changed the queue: %+v", v)
	}
}

// BG76-01: withdrawing says what happened. A message loomd delivered is
// 404 with delivered:true; one it cannot look for because the scheduled
// file is unreadable is 409 with the reason (it may still be waiting there);
// an unknown id is a plain 404.
func TestWithdrawSaysWhatHappenedToTheMessage(t *testing.T) {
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
	hook := func(name string) {
		sendHook(t, map[string]any{"hook_event_name": name, "session_id": session, "source": "startup"})
	}
	hook("SessionStart")
	hook("UserPromptSubmit")
	waitCard(t, e, ws, run, func(c agentCard) bool { return c.State == state.Working })
	var res DeliverResult
	e.api(http.MethodPost, "/api/agents/"+run+"/queue", map[string]any{"text": "等你忙完", "submit": true}, &res)
	if res.Item == nil {
		t.Fatalf("not queued: %+v", res)
	}
	hook("Stop")
	waitLog(t, log, ps+"等你忙完"+pe+"\r")
	withdraw := func(id string) (int, map[string]any) {
		w := e.do(http.MethodDelete, "/api/agents/"+run+"/queue/"+id, nil, bearer)
		var body map[string]any
		json.Unmarshal(w.Body.Bytes(), &body)
		return w.Code, body
	}
	if code, body := withdraw(res.Item.ID); code != http.StatusNotFound || body["delivered"] != true {
		t.Fatalf("withdraw a delivered message: %d %v", code, body)
	}
	if code, body := withdraw("unknown0001"); code != http.StatusNotFound || body["delivered"] != nil {
		t.Fatalf("withdraw an unknown id: %d %v", code, body)
	}

	testRun(t, "runb")
	if err := store.WriteFile("runb", laterFileName, []byte(`{"version": 2, "items": [{"id": "l1", "text": "x"}]}`)); err != nil {
		t.Fatal(err)
	}
	w := e.do(http.MethodDelete, "/api/agents/runb/queue/l1", nil, bearer)
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "第 2 版") {
		t.Fatalf("withdraw beside an unreadable scheduled file: %d %s", w.Code, w.Body)
	}
}
