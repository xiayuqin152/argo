package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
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

// Bug 01: if a crash or failed queue-later.json write leaves a stale scheduled
// copy after promotion, cancelling or hiding the promoted item must retire it
// durably across reloads, in-process eviction, and native handoffs without ever
// replaying or misreporting a second DELETE as delivered:true.
func TestScheduledBug01CancelAfterStaleLaterFile(t *testing.T) {
	if isolate(t) {
		return
	}

	t.Run("reload after crash between saves", func(t *testing.T) {
		e := newEnvWith(t, Timing{LoadEvery: 10 * time.Millisecond, PollEvery: 50 * time.Millisecond, QueueEvery: time.Hour, EnterDelay: 5 * time.Millisecond})
		fakeAgent(t, e)
		a, _ := e.repos()
		ws := e.workspace(a)
		run, launch, session, logFile := queueAgent(t, e, ws, a)
		t.Setenv("LOOM_RUN_ID", run)
		t.Setenv("LOOM_LAUNCH_ID", launch)
		hook := func(name string, extra map[string]any) {
			m := map[string]any{"hook_event_name": name, "session_id": session}
			for k, v := range extra {
				m[k] = v
			}
			sendHook(t, m)
		}
		hook("SessionStart", map[string]any{"source": "startup"})
		hook("UserPromptSubmit", nil)
		hook("PermissionRequest", map[string]any{"tool_name": "Bash", "tool_input": map[string]any{"command": "echo test"}})
		waitCard(t, e, ws, run, func(c agentCard) bool { return c.State == state.Waiting })

		at := time.Now().Add(time.Hour).UTC()
		var sched DeliverResult
		e.api(http.MethodPost, "/api/agents/"+run+"/queue", map[string]any{
			"text": "synthetic scheduled payload", "submit": true, "source": "composer", "notBefore": at.Format(time.RFC3339Nano),
		}, &sched)
		if sched.Item == nil {
			t.Fatalf("schedule failed: %+v", sched)
		}
		dir, err := store.Dir(run)
		if err != nil {
			t.Fatal(err)
		}
		staleLater, err := os.ReadFile(filepath.Join(dir, laterFileName))
		if err != nil {
			t.Fatal(err)
		}

		// Promote the item, then restore stale queue-later.json to simulate a
		// crash between q.save(run) and q.saveLater(run).
		q, err := e.s.queue.get(run)
		if err != nil {
			t.Fatal(err)
		}
		q.mu.Lock()
		n, perr := e.s.queue.promoteDue(run, q, at)
		q.mu.Unlock()
		e.s.queue.release(run, q)
		if n != 1 || perr != nil {
			t.Fatalf("promote: n=%d err=%v", n, perr)
		}
		if err := store.WriteFile(run, laterFileName, staleLater); err != nil {
			t.Fatal(err)
		}

		// Reload from disk.
		q, err = e.s.queue.get(run)
		if err != nil {
			t.Fatal(err)
		}
		q.mu.Lock()
		if err := q.load(run); err != nil {
			q.mu.Unlock()
			t.Fatal(err)
		}
		q.mu.Unlock()
		e.s.queue.release(run, q)

		// Cancel via DELETE must succeed with 200 and empty both stores.
		var v queueView
		e.api(http.MethodDelete, "/api/agents/"+run+"/queue/"+sched.Item.ID, nil, &v)
		if len(v.Items) != 0 || len(v.Later) != 0 {
			t.Fatalf("after cancel: %+v", v)
		}

		// Transition to Done and trigger delivery: 0 deliveries, both stores empty.
		hook("Stop", nil)
		waitCard(t, e, ws, run, func(c agentCard) bool { return c.State == state.Done })
		e.s.queue.deliverAll()
		if b, err := os.ReadFile(logFile); err != nil || len(b) != 0 {
			t.Fatalf("cancelled scheduled item was delivered: %q (%v)", b, err)
		}
		if got := getQueue(t, e, run); len(got.Items) != 0 || len(got.Later) != 0 {
			t.Fatalf("stores not empty after delivery: %+v", got)
		}
		if _, err := os.Stat(filepath.Join(dir, laterFileName)); !os.IsNotExist(err) {
			t.Fatalf("stale queue-later.json survived: %v", err)
		}

		// Second DELETE must return plain 404 (not delivered:true).
		w := e.do(http.MethodDelete, "/api/agents/"+run+"/queue/"+sched.Item.ID, nil, bearer)
		var body map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &body)
		if w.Code != http.StatusNotFound || body["delivered"] != nil {
			t.Fatalf("second DELETE: %d %v", w.Code, body)
		}
	})

	t.Run("in-process eviction without restart", func(t *testing.T) {
		e := newEnvWith(t, Timing{LoadEvery: 10 * time.Millisecond, PollEvery: 50 * time.Millisecond, QueueEvery: time.Hour, EnterDelay: 5 * time.Millisecond})
		fakeAgent(t, e)
		a, _ := e.repos()
		ws := e.workspace(a)
		run, launch, session, logFile := queueAgent(t, e, ws, a)
		t.Setenv("LOOM_RUN_ID", run)
		t.Setenv("LOOM_LAUNCH_ID", launch)
		sendHook(t, map[string]any{"hook_event_name": "SessionStart", "session_id": session, "source": "startup"})
		sendHook(t, map[string]any{"hook_event_name": "UserPromptSubmit", "session_id": session})
		sendHook(t, map[string]any{"hook_event_name": "PermissionRequest", "session_id": session, "tool_name": "Bash", "tool_input": map[string]any{"command": "echo test"}})
		waitCard(t, e, ws, run, func(c agentCard) bool { return c.State == state.Waiting })

		at := time.Now().Add(time.Hour).UTC()
		var sched DeliverResult
		e.api(http.MethodPost, "/api/agents/"+run+"/queue", map[string]any{
			"text": "synthetic eviction payload", "submit": true, "source": "composer", "notBefore": at.Format(time.RFC3339Nano),
		}, &sched)
		dir, _ := store.Dir(run)
		staleLater, err := os.ReadFile(filepath.Join(dir, laterFileName))
		if err != nil {
			t.Fatal(err)
		}

		q, err := e.s.queue.get(run)
		if err != nil {
			t.Fatal(err)
		}
		q.mu.Lock()
		if n, perr := e.s.queue.promoteDue(run, q, at); n != 1 || perr != nil {
			q.mu.Unlock()
			t.Fatalf("promote: n=%d err=%v", n, perr)
		}
		// Simulate an in-memory dual-store duplicate before DELETE (no reload).
		var disk laterDoc
		if err := json.Unmarshal(staleLater, &disk); err != nil {
			q.mu.Unlock()
			t.Fatal(err)
		}
		q.later = slices.Clone(disk.Items)
		q.mu.Unlock()
		e.s.queue.release(run, q)
		if err := store.WriteFile(run, laterFileName, staleLater); err != nil {
			t.Fatal(err)
		}

		// DELETE must remove from BOTH q.doc.Items and q.later, and release evicts
		// the empty runQueue from h.runs in-process.
		var v queueView
		e.api(http.MethodDelete, "/api/agents/"+run+"/queue/"+sched.Item.ID, nil, &v)
		if len(v.Items) != 0 || len(v.Later) != 0 {
			t.Fatalf("cancel left residual item: %+v", v)
		}
		e.s.queue.mu.Lock()
		_, resident := e.s.queue.runs[run]
		e.s.queue.mu.Unlock()
		if resident {
			t.Fatal("empty queue was not evicted from h.runs")
		}

		// Restore stale queue-later.json on disk, then re-enter via live delivery
		// without restarting the server.
		if err := store.WriteFile(run, laterFileName, staleLater); err != nil {
			t.Fatal(err)
		}
		sendHook(t, map[string]any{"hook_event_name": "Stop", "session_id": session})
		waitCard(t, e, ws, run, func(c agentCard) bool { return c.State == state.Done })
		terms, err := e.s.agentTerminals()
		if err != nil {
			t.Fatal(err)
		}
		if n, err := e.s.queue.deliverReady(run, terms); n != 0 || err != nil {
			t.Fatalf("deliverReady after eviction: n=%d err=%v", n, err)
		}
		if b, err := os.ReadFile(logFile); err != nil || len(b) != 0 {
			t.Fatalf("stale item delivered after eviction: %q (%v)", b, err)
		}
		if _, err := os.Stat(filepath.Join(dir, laterFileName)); !os.IsNotExist(err) {
			t.Fatalf("stale queue-later.json not scrubbed on reload: %v", err)
		}
	})

	t.Run("native delivered scheduled item single and bulk hide", func(t *testing.T) {
		c := startCodexAgent(t, true, func(tm *Timing) { tm.QueueEvery = time.Hour })
		c.working()
		c.waitState("working")

		at := time.Now().Add(time.Hour).UTC()
		r1 := c.post(map[string]any{"text": "synthetic native sched one", "submit": true, "source": "composer", "notBefore": at.Format(time.RFC3339Nano)})
		r2 := c.post(map[string]any{"text": "synthetic native sched two", "submit": true, "source": "composer", "notBefore": at.Add(time.Minute).Format(time.RFC3339Nano)})
		if r1.Item == nil || r2.Item == nil {
			t.Fatalf("schedule native items: %+v %+v", r1, r2)
		}
		dir, err := store.Dir(c.run)
		if err != nil {
			t.Fatal(err)
		}
		staleLater, err := os.ReadFile(filepath.Join(dir, laterFileName))
		if err != nil {
			t.Fatal(err)
		}

		q, err := c.e.s.queue.get(c.run)
		if err != nil {
			t.Fatal(err)
		}
		q.mu.Lock()
		n, perr := c.e.s.queue.promoteDue(c.run, q, at.Add(2*time.Minute))
		q.mu.Unlock()
		c.e.s.queue.release(c.run, q)
		if n != 2 || perr != nil {
			t.Fatalf("promote: n=%d err=%v", n, perr)
		}
		c.e.s.queue.deliverAll()
		c.waitNative("synthetic native sched two")
		if len(c.nativeCalls()) != 2 {
			t.Fatalf("native calls = %d, want 2", len(c.nativeCalls()))
		}

		// Schedule a real future item that must still be protected by bulk hide's 409.
		r3 := c.post(map[string]any{"text": "synthetic real pending future", "submit": true, "source": "composer", "notBefore": time.Now().Add(4 * time.Hour).UTC().Format(time.RFC3339Nano)})
		if r3.Item == nil {
			t.Fatalf("schedule future item: %+v", r3)
		}

		// Simulate pre-existing stale duplicates in q.later without RetiredLater.
		var staleDoc laterDoc
		if err := json.Unmarshal(staleLater, &staleDoc); err != nil {
			t.Fatal(err)
		}
		q, err = c.e.s.queue.get(c.run)
		if err != nil {
			t.Fatal(err)
		}
		q.mu.Lock()
		q.doc.RetiredLater = nil
		q.later = append(slices.Clone(q.later), staleDoc.Items...)
		if err := q.save(c.run); err != nil {
			q.mu.Unlock()
			t.Fatal(err)
		}
		if err := q.saveLater(c.run); err != nil {
			q.mu.Unlock()
			t.Fatal(err)
		}
		q.mu.Unlock()
		c.e.s.queue.release(c.run, q)

		// Single hide of r1 must scrub stale r1 from q.later and retire r1.ID.
		var v queueView
		c.e.api(http.MethodDelete, "/api/agents/"+c.run+"/queue/"+r1.Item.ID+"/native", nil, &v)
		if indexOf(v.Items, r1.Item.ID) >= 0 || indexOf(v.Later, r1.Item.ID) >= 0 {
			t.Fatalf("single hide left r1 behind: %+v", v)
		}

		// Bulk hide must STILL reject a real pending scheduled item (r3) with 409.
		if w := c.e.do(http.MethodDelete, "/api/agents/"+c.run+"/queue/native", map[string]any{"ids": []string{r3.Item.ID}}, bearer); w.Code != http.StatusConflict {
			t.Fatalf("bulk hide of real scheduled item: %d %s", w.Code, w.Body)
		}

		// Bulk hide of r2 must NOT be blocked by the stale duplicate of r2 in q.later.
		c.e.api(http.MethodDelete, "/api/agents/"+c.run+"/queue/native", map[string]any{"ids": []string{r2.Item.ID}}, &v)
		if indexOf(v.Items, r2.Item.ID) >= 0 || indexOf(v.Later, r2.Item.ID) >= 0 || indexOf(v.Later, r3.Item.ID) < 0 {
			t.Fatalf("bulk hide did not scrub stale r2 cleanly: %+v", v)
		}

		// Even after q.hidden expires and stale queue-later.json is restored, neither
		// r1 nor r2 may ever replay.
		q, err = c.e.s.queue.get(c.run)
		if err != nil {
			t.Fatal(err)
		}
		q.mu.Lock()
		q.hidden = nil
		if err := q.save(c.run); err != nil {
			q.mu.Unlock()
			t.Fatal(err)
		}
		q.mu.Unlock()
		c.e.s.queue.release(c.run, q)
		if err := store.WriteFile(c.run, laterFileName, staleLater); err != nil {
			t.Fatal(err)
		}
		q, err = c.e.s.queue.get(c.run)
		if err != nil {
			t.Fatal(err)
		}
		q.mu.Lock()
		if err := q.load(c.run); err != nil {
			q.mu.Unlock()
			t.Fatal(err)
		}
		n, perr = c.e.s.queue.promoteDue(c.run, q, at.Add(3*time.Minute))
		q.mu.Unlock()
		c.e.s.queue.release(c.run, q)
		if n != 0 || perr != nil {
			t.Fatalf("retired hidden native items promoted again: n=%d err=%v", n, perr)
		}
		c.e.s.queue.deliverAll()
		if len(c.nativeCalls()) != 2 {
			t.Fatalf("native calls = %d, want still 2", len(c.nativeCalls()))
		}
	})

	t.Run("saveLater failure rollback and laterDirty retry", func(t *testing.T) {
		e := newEnvWith(t, Timing{QueueEvery: time.Hour})
		const runRollback = "later-rollback"
		testRun(t, runRollback)
		at := time.Now().Add(time.Hour).UTC()
		var sched DeliverResult
		e.api(http.MethodPost, "/api/agents/"+runRollback+"/queue", map[string]any{
			"text": "synthetic pure later", "submit": true, "notBefore": at.Format(time.RFC3339Nano),
		}, &sched)
		dir, _ := store.Dir(runRollback)
		laterPath := filepath.Join(dir, laterFileName)
		if err := os.Remove(laterPath); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(laterPath, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(laterPath, "blocker"), []byte("x"), 0600); err != nil {
			t.Fatal(err)
		}
		defer os.RemoveAll(laterPath)

		// Pure q.later-only cancel must roll back cleanly on saveLater failure.
		if w := e.do(http.MethodDelete, "/api/agents/"+runRollback+"/queue/"+sched.Item.ID, nil, bearer); w.Code < 400 || !strings.Contains(w.Body.String(), laterFileName) {
			t.Fatalf("pure later cancel with unwritable file: %d %s", w.Code, w.Body)
		}
		var diskDoc queueDoc
		if err := store.Read(runRollback, queueFileName, &diskDoc); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		if slices.Contains(diskDoc.RetiredLater, sched.Item.ID) {
			t.Fatalf("failed pure later cancel leaked RetiredLater onto disk: %+v", diskDoc.RetiredLater)
		}
		if v := getQueue(t, e, runRollback); len(v.Later) != 1 || v.Later[0].ID != sched.Item.ID {
			t.Fatalf("failed pure later cancel altered memory: %+v", v)
		}

		// Promotion with saveLater failure keeps q pinned via laterDirty and retries on deliverAll.
		const runDirty = "later-dirty-retry"
		testRun(t, runDirty)
		var sched2 DeliverResult
		e.api(http.MethodPost, "/api/agents/"+runDirty+"/queue", map[string]any{
			"text": "synthetic dirty retry", "submit": true, "notBefore": at.Format(time.RFC3339Nano),
		}, &sched2)
		dir2, _ := store.Dir(runDirty)
		laterPath2 := filepath.Join(dir2, laterFileName)
		stale2, err := os.ReadFile(laterPath2)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(laterPath2); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(laterPath2, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(laterPath2, "blocker"), []byte("x"), 0600); err != nil {
			t.Fatal(err)
		}
		defer os.RemoveAll(laterPath2)

		q, err := e.s.queue.get(runDirty)
		if err != nil {
			t.Fatal(err)
		}
		q.mu.Lock()
		n, perr := e.s.queue.promoteDue(runDirty, q, at)
		dirty := q.laterDirty
		q.mu.Unlock()
		e.s.queue.release(runDirty, q)
		if n != 1 || perr != nil || !dirty {
			t.Fatalf("promote with saveLater failure: n=%d err=%v dirty=%v", n, perr, dirty)
		}
		// Cancel the promoted item while queue-later.json is still blocked: returns 200
		// (mixed/committed) and keeps q resident via laterDirty.
		e.api(http.MethodDelete, "/api/agents/"+runDirty+"/queue/"+sched2.Item.ID, nil, nil)
		e.s.queue.mu.Lock()
		_, pinned := e.s.queue.runs[runDirty]
		e.s.queue.mu.Unlock()
		if !pinned {
			t.Fatal("laterDirty queue was evicted before saveLater retry succeeded")
		}
		// Unblock queue-later.json (putting the stale file back) and run deliverAll.
		if err := os.RemoveAll(laterPath2); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(laterPath2, stale2, 0600); err != nil {
			t.Fatal(err)
		}
		e.s.queue.deliverAll()
		if _, err := os.Stat(laterPath2); !os.IsNotExist(err) {
			t.Fatalf("deliverAll did not retry saveLater and remove stale file: %v", err)
		}
	})
}

// Bug 06: RetiredLater is bounded independently of Sent (32), so 32+ ordinary
// sends rolling Sent over can never resurrect a stale queue-later.json copy —
// including pre-existing v1.0.88 stale files that start only in Sent.
func TestScheduledBug06RetiredSurvivesSentRollover(t *testing.T) {
	if isolate(t) {
		return
	}

	t.Run("promoted plain scheduled item survives 32 plus sends", func(t *testing.T) {
		e := newEnvWith(t, Timing{QueueEvery: time.Hour})
		const run = "bug06-rollover"
		testRun(t, run)

		at := time.Now().Add(time.Hour).UTC()
		var sched DeliverResult
		e.api(http.MethodPost, "/api/agents/"+run+"/queue", map[string]any{
			"text": "synthetic rollover payload", "submit": true, "notBefore": at.Format(time.RFC3339Nano),
		}, &sched)
		dir, _ := store.Dir(run)
		staleLater, err := os.ReadFile(filepath.Join(dir, laterFileName))
		if err != nil {
			t.Fatal(err)
		}

		q, err := e.s.queue.get(run)
		if err != nil {
			t.Fatal(err)
		}
		defer e.s.queue.release(run, q)
		q.mu.Lock()
		defer q.mu.Unlock()
		if n, err := e.s.queue.promoteDue(run, q, at); n != 1 || err != nil {
			t.Fatalf("promote: n=%d err=%v", n, err)
		}
		if err := q.completePTY(run, *sched.Item, true, ""); err != nil {
			t.Fatal(err)
		}
		// Simulate crash leaving stale queue-later.json on disk, then perform 40 sends
		// so Sent rolls past sentKeep (32).
		if err := store.WriteFile(run, laterFileName, staleLater); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < sentKeep+8; i++ {
			q.markSent(fmt.Sprintf("ordinary-send-%02d", i))
		}
		if err := q.save(run); err != nil {
			t.Fatal(err)
		}
		if slices.Contains(q.doc.Sent, sched.Item.ID) {
			t.Fatalf("expected %s to have rolled out of Sent", sched.Item.ID)
		}
		if !slices.Contains(q.doc.RetiredLater, sched.Item.ID) {
			t.Fatalf("expected %s to remain in RetiredLater: %+v", sched.Item.ID, q.doc.RetiredLater)
		}

		if err := q.load(run); err != nil {
			t.Fatal(err)
		}
		if n, err := e.s.queue.promoteDue(run, q, at.Add(time.Minute)); n != 0 || err != nil || len(q.doc.Items) != 0 || len(q.later) != 0 {
			t.Fatalf("stale item re-enqueued after Sent rollover: n=%d err=%v items=%+v later=%+v", n, err, q.doc.Items, q.later)
		}
		if _, err := os.Stat(filepath.Join(dir, laterFileName)); !os.IsNotExist(err) {
			t.Fatalf("stale queue-later.json was not scrubbed: %v", err)
		}
	})

	t.Run("pre-existing v1.0.88 stale file only in Sent survives 32 plus sends", func(t *testing.T) {
		e := newEnvWith(t, Timing{QueueEvery: time.Hour})
		const run = "bug06-legacy-stale"
		testRun(t, run)

		oldItem := queueItem{ID: "legacy-sched-01", Text: "synthetic legacy scheduled", Submit: true, NotBefore: time.Now().Add(-time.Minute).UTC()}
		if err := store.Write(run, queueFileName, queueDoc{Sent: []string{oldItem.ID}}); err != nil {
			t.Fatal(err)
		}
		if err := store.Write(run, laterFileName, laterDoc{Version: laterVersion, Items: []queueItem{oldItem}}); err != nil {
			t.Fatal(err)
		}
		dir, _ := store.Dir(run)
		staleLater, err := os.ReadFile(filepath.Join(dir, laterFileName))
		if err != nil {
			t.Fatal(err)
		}

		// Loading heals the pre-existing file by promoting its ID into RetiredLater.
		q, err := e.s.queue.get(run)
		if err != nil {
			t.Fatal(err)
		}
		q.mu.Lock()
		if len(q.later) != 0 || !slices.Contains(q.doc.RetiredLater, oldItem.ID) {
			q.mu.Unlock()
			t.Fatalf("load did not retire pre-existing stale item: later=%+v retired=%+v", q.later, q.doc.RetiredLater)
		}
		// Roll Sent past 32 with subsequent sends.
		for i := 0; i < sentKeep+8; i++ {
			q.markSent(fmt.Sprintf("subsequent-send-%02d", i))
		}
		if err := q.save(run); err != nil {
			q.mu.Unlock()
			t.Fatal(err)
		}
		q.mu.Unlock()
		e.s.queue.release(run, q)

		// Even if stale queue-later.json reappears, reload + promoteDue must never re-enqueue.
		if err := store.WriteFile(run, laterFileName, staleLater); err != nil {
			t.Fatal(err)
		}
		q, err = e.s.queue.get(run)
		if err != nil {
			t.Fatal(err)
		}
		defer e.s.queue.release(run, q)
		q.mu.Lock()
		defer q.mu.Unlock()
		if n, err := e.s.queue.promoteDue(run, q, time.Now()); n != 0 || err != nil || len(q.doc.Items) != 0 || len(q.later) != 0 {
			t.Fatalf("legacy stale item re-enqueued after 32+ sends: n=%d err=%v items=%+v later=%+v", n, err, q.doc.Items, q.later)
		}
	})
}

func TestScheduledAdoptFromDeduplicatesAcrossItemsAndLater(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{QueueEvery: time.Hour})
	const src, dst = "adopt-dedup-src", "adopt-dedup-dst"
	testRun(t, src)
	testRun(t, dst)

	dup := queueItem{ID: "dup-sched-1", Text: "synthetic duplicate item", Submit: true, Source: "composer", NotBefore: time.Now().Add(time.Hour).UTC()}
	onlyLater := queueItem{ID: "only-later-1", Text: "synthetic unique later", Submit: true, Source: "composer", NotBefore: time.Now().Add(2 * time.Hour).UTC()}

	qs, err := e.s.queue.get(src)
	if err != nil {
		t.Fatal(err)
	}
	qs.mu.Lock()
	qs.doc.Items = []queueItem{dup}
	qs.later = []queueItem{dup, onlyLater}
	qs.mu.Unlock()
	e.s.queue.release(src, qs)

	n, err := e.s.queue.adopt(dst, []string{src})
	if err != nil || n != 2 {
		t.Fatalf("adopt: n=%d err=%v", n, err)
	}
	v := getQueue(t, e, dst)
	if len(v.Items) != 1 || v.Items[0].ID != dup.ID || len(v.Later) != 1 || v.Later[0].ID != onlyLater.ID {
		t.Fatalf("adopt duplicated across Items and Later: %+v", v)
	}
	vs := getQueue(t, e, src)
	if len(vs.Items) != 0 || len(vs.Later) != 0 {
		t.Fatalf("src retained stale duplicate: %+v", vs)
	}
}

func TestScheduledSessionItemPromotionDoesNotRetireInOrdinaryQueue(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{QueueEvery: time.Hour})
	const run = "session-later-write-order"
	testRun(t, run)

	origin := terminalAgentIdentity{Run: run, Engine: "claude", Session: "synthetic-session-1"}
	at := time.Now().Add(time.Hour).UTC()
	sessionLater := queueItem{
		ID:        "session-sched-01",
		Text:      "synthetic constrained scheduled payload",
		Submit:    true,
		Source:    "approval",
		Target:    &origin,
		NotBefore: at,
	}
	q, err := e.s.queue.get(run)
	if err != nil {
		t.Fatal(err)
	}
	defer e.s.queue.release(run, q)
	q.mu.Lock()
	defer q.mu.Unlock()
	if err := q.schedule(run, sessionLater); err != nil {
		t.Fatal(err)
	}
	if n, err := e.s.queue.promoteDue(run, q, at); n != 1 || err != nil {
		t.Fatalf("promote session item: n=%d err=%v", n, err)
	}
	var ordinary queueDoc
	if err := store.Read(run, queueFileName, &ordinary); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(ordinary.RetiredLater, sessionLater.ID) {
		t.Fatalf("session-constrained item id must never enter queue.json RetiredLater: %+v", ordinary.RetiredLater)
	}
	if err := q.load(run); err != nil {
		t.Fatal(err)
	}
	if len(q.doc.Items) != 1 || q.doc.Items[0].ID != sessionLater.ID || len(q.later) != 0 {
		t.Fatalf("reloaded promoted session item: items=%+v later=%+v", q.doc.Items, q.later)
	}
}

func TestScheduledPureLaterCancelWriteOrderAndSingleSaveSession(t *testing.T) {
	if isolate(t) {
		return
	}

	t.Run("unwritable dir pure plain later delete and clear never leak RetiredLater", func(t *testing.T) {
		e := newEnvWith(t, Timing{QueueEvery: time.Hour})
		const run = "pure-later-readonly-dir"
		testRun(t, run)
		if err := store.Write(run, queueFileName, queueDoc{Items: []queueItem{}}); err != nil {
			t.Fatal(err)
		}
		at := time.Now().Add(time.Hour).UTC()
		var sched DeliverResult
		e.api(http.MethodPost, "/api/agents/"+run+"/queue", map[string]any{
			"text": "synthetic readonly cancel payload", "submit": true, "notBefore": at.Format(time.RFC3339Nano),
		}, &sched)
		if sched.Item == nil {
			t.Fatalf("schedule failed: %+v", sched)
		}

		dir, err := store.Dir(run)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(dir, 0500); err != nil {
			t.Fatal(err)
		}
		defer os.Chmod(dir, 0700)

		if w := e.do(http.MethodDelete, "/api/agents/"+run+"/queue/"+sched.Item.ID, nil, bearer); w.Code < 400 {
			t.Fatalf("DELETE in unwritable dir succeeded: %d %s", w.Code, w.Body)
		}
		if w := e.do(http.MethodDelete, "/api/agents/"+run+"/queue", map[string]any{"ids": []string{sched.Item.ID}}, bearer); w.Code < 400 {
			t.Fatalf("clearQueue in unwritable dir succeeded: %d %s", w.Code, w.Body)
		}

		if err := os.Chmod(dir, 0700); err != nil {
			t.Fatal(err)
		}
		var diskDoc queueDoc
		if err := store.Read(run, queueFileName, &diskDoc); err != nil {
			t.Fatal(err)
		}
		if slices.Contains(diskDoc.RetiredLater, sched.Item.ID) {
			t.Fatalf("failed pure later cancel leaked RetiredLater into queue.json: %+v", diskDoc.RetiredLater)
		}
		var diskLater laterDoc
		if err := store.Read(run, laterFileName, &diskLater); err != nil || len(diskLater.Items) != 1 || diskLater.Items[0].ID != sched.Item.ID {
			t.Fatalf("queue-later.json altered after failed cancel: %+v %v", diskLater, err)
		}

		// Reload from disk to prove the item survives restart.
		q, err := e.s.queue.get(run)
		if err != nil {
			t.Fatal(err)
		}
		defer e.s.queue.release(run, q)
		q.mu.Lock()
		if err := q.load(run); err != nil {
			q.mu.Unlock()
			t.Fatal(err)
		}
		gotLater := slices.Clone(q.later)
		q.mu.Unlock()
		if len(gotLater) != 1 || gotLater[0].ID != sched.Item.ID {
			t.Fatalf("item lost on reload after failed pure later cancel: %+v", gotLater)
		}
	})

	t.Run("pure plain later cancel beside session queue skips saveSession", func(t *testing.T) {
		e := newEnvWith(t, Timing{QueueEvery: time.Hour})
		const run = "pure-later-skip-session"
		testRun(t, run)

		at := time.Now().Add(time.Hour).UTC()
		var sessSched, plainSched DeliverResult
		e.api(http.MethodPost, "/api/agents/"+run+"/queue", map[string]any{
			"text": "synthetic session later", "images": []string{"/tmp/synthetic-img.png"}, "submit": true, "notBefore": at.Format(time.RFC3339Nano),
		}, &sessSched)
		e.api(http.MethodPost, "/api/agents/"+run+"/queue", map[string]any{
			"text": "synthetic plain later", "submit": true, "notBefore": at.Add(time.Minute).Format(time.RFC3339Nano),
		}, &plainSched)
		if sessSched.Item == nil || plainSched.Item == nil {
			t.Fatalf("schedule failed: sess=%+v plain=%+v", sessSched, plainSched)
		}

		sessPath, err := sessionQueuePath(run)
		if err != nil {
			t.Fatal(err)
		}
		oldTime := time.Now().Add(-time.Hour).Truncate(time.Second)
		if err := os.Chtimes(sessPath, oldTime, oldTime); err != nil {
			t.Fatal(err)
		}
		beforeStat, err := os.Stat(sessPath)
		if err != nil {
			t.Fatal(err)
		}

		var v queueView
		e.api(http.MethodDelete, "/api/agents/"+run+"/queue/"+plainSched.Item.ID, nil, &v)
		if len(v.Later) != 1 || v.Later[0].ID != sessSched.Item.ID {
			t.Fatalf("after pure plain later cancel: %+v", v)
		}

		afterStat, err := os.Stat(sessPath)
		if err != nil {
			t.Fatal(err)
		}
		if !os.SameFile(beforeStat, afterStat) || !beforeStat.ModTime().Equal(afterStat.ModTime()) {
			t.Fatalf("pure plain later cancel unexpectedly rewrote queue-session.json: before=%v after=%v", beforeStat.ModTime(), afterStat.ModTime())
		}

		dir, _ := store.Dir(run)
		if _, err := os.Stat(filepath.Join(dir, laterFileName)); !os.IsNotExist(err) {
			t.Fatalf("queue-later.json was not removed: %v", err)
		}
		var diskDoc queueDoc
		if err := store.Read(run, queueFileName, &diskDoc); err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(diskDoc.RetiredLater, plainSched.Item.ID) {
			t.Fatalf("plain later id not retired in queue.json: %+v", diskDoc.RetiredLater)
		}
	})

	t.Run("mixed clear of session and plain later marks laterDirty on plain write failure", func(t *testing.T) {
		e := newEnvWith(t, Timing{QueueEvery: time.Hour})
		const run = "mixed-later-clear-dirty"
		testRun(t, run)

		at := time.Now().Add(time.Hour).UTC()
		var sessDrop, sessKeep, plainDrop DeliverResult
		e.api(http.MethodPost, "/api/agents/"+run+"/queue", map[string]any{
			"text": "synthetic session drop", "images": []string{"/tmp/synthetic-drop.png"}, "submit": true, "notBefore": at.Format(time.RFC3339Nano),
		}, &sessDrop)
		e.api(http.MethodPost, "/api/agents/"+run+"/queue", map[string]any{
			"text": "synthetic session keep", "images": []string{"/tmp/synthetic-keep.png"}, "submit": true, "notBefore": at.Add(time.Minute).Format(time.RFC3339Nano),
		}, &sessKeep)
		e.api(http.MethodPost, "/api/agents/"+run+"/queue", map[string]any{
			"text": "synthetic plain drop", "submit": true, "notBefore": at.Add(2 * time.Minute).Format(time.RFC3339Nano),
		}, &plainDrop)

		dir, _ := store.Dir(run)
		laterPath := filepath.Join(dir, laterFileName)
		staleLater, err := os.ReadFile(laterPath)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(laterPath); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(laterPath, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(laterPath, "blocker"), []byte("x"), 0600); err != nil {
			t.Fatal(err)
		}
		defer os.RemoveAll(laterPath)

		var v queueView
		e.api(http.MethodDelete, "/api/agents/"+run+"/queue", map[string]any{"ids": []string{sessDrop.Item.ID, plainDrop.Item.ID}}, &v)
		if len(v.Later) != 1 || v.Later[0].ID != sessKeep.Item.ID {
			t.Fatalf("after mixed clear: %+v", v)
		}

		var diskDoc queueDoc
		if err := store.Read(run, queueFileName, &diskDoc); err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(diskDoc.RetiredLater, plainDrop.Item.ID) {
			t.Fatalf("mixed clear did not retire plain item: %+v", diskDoc.RetiredLater)
		}
		var sessDoc sessionQueueDoc
		if err := store.Read(run, sessionQueueFile, &sessDoc); err != nil {
			t.Fatal(err)
		}
		if len(sessDoc.Later) != 1 || sessDoc.Later[0].Item.ID != sessKeep.Item.ID {
			t.Fatalf("mixed clear did not commit session later change: %+v", sessDoc.Later)
		}

		// Queue stays pinned via laterDirty and deliverAll cleans up once unblocked.
		if err := os.RemoveAll(laterPath); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(laterPath, staleLater, 0600); err != nil {
			t.Fatal(err)
		}
		e.s.queue.deliverAll()
		if _, err := os.Stat(laterPath); !os.IsNotExist(err) {
			t.Fatalf("deliverAll did not clear stale queue-later.json after mixed clear: %v", err)
		}
	})
}

func TestScheduledAdoptFromDedupRetainsAttemptRetireAndClearsSessionLater(t *testing.T) {
	if isolate(t) {
		return
	}

	t.Run("deduplicated items retain attempt and retire plain later on src", func(t *testing.T) {
		e := newEnvWith(t, Timing{QueueEvery: time.Hour})
		const src, dst = "adopt-dedup-retire-src", "adopt-dedup-retire-dst"
		testRun(t, src)
		testRun(t, dst)

		future := time.Now().Add(time.Hour).UTC()
		expires := time.Now().Add(2 * time.Hour).UTC()
		dupAttemptItem := queueItem{
			ID: "dup-attempt-item", Text: "synthetic dup attempt item", Submit: true, Source: "composer",
			attempt: &queueAttemptMetadata{Key: "synthetic-key-item", Fingerprint: "synthetic-fp-item", ItemID: "dup-attempt-item", ExpiresAt: expires},
		}
		dupAttemptLater := queueItem{
			ID: "dup-attempt-later", Text: "synthetic dup attempt later", Submit: true, Source: "composer", NotBefore: future,
			attempt: &queueAttemptMetadata{Key: "synthetic-key-later", Fingerprint: "synthetic-fp-later", ItemID: "dup-attempt-later", ExpiresAt: expires},
		}
		dupPlainPromoted := queueItem{
			ID: "dup-plain-promoted", Text: "synthetic dup plain promoted", Submit: true, Source: "composer", NotBefore: future,
		}
		dupPlainLater := queueItem{
			ID: "dup-plain-later", Text: "synthetic dup plain later", Submit: true, Source: "composer", NotBefore: future.Add(time.Minute),
		}
		uniqueItem := queueItem{
			ID: "unique-movable-item", Text: "synthetic unique movable", Submit: true, Source: "composer",
		}

		qd, err := e.s.queue.get(dst)
		if err != nil {
			t.Fatal(err)
		}
		qd.mu.Lock()
		qd.doc.Items = []queueItem{dupAttemptItem, dupPlainPromoted}
		qd.later = []queueItem{dupAttemptLater, dupPlainLater}
		if err := qd.save(dst); err != nil {
			qd.mu.Unlock()
			t.Fatal(err)
		}
		if err := qd.saveLater(dst); err != nil {
			qd.mu.Unlock()
			t.Fatal(err)
		}
		qd.mu.Unlock()
		e.s.queue.release(dst, qd)

		qs, err := e.s.queue.get(src)
		if err != nil {
			t.Fatal(err)
		}
		qs.mu.Lock()
		qs.doc.Items = []queueItem{dupAttemptItem, dupPlainPromoted, uniqueItem}
		qs.later = []queueItem{dupAttemptLater, dupPlainLater}
		if err := qs.save(src); err != nil {
			qs.mu.Unlock()
			t.Fatal(err)
		}
		if err := qs.saveLater(src); err != nil {
			qs.mu.Unlock()
			t.Fatal(err)
		}
		qs.mu.Unlock()
		e.s.queue.release(src, qs)

		srcDir, _ := store.Dir(src)
		staleSrcLater, err := os.ReadFile(filepath.Join(srcDir, laterFileName))
		if err != nil {
			t.Fatal(err)
		}

		n, err := e.s.queue.adopt(dst, []string{src})
		if err != nil || n != 1 {
			t.Fatalf("adopt: n=%d err=%v, want n=1 err=nil", n, err)
		}

		var srcDoc queueDoc
		if err := store.Read(src, queueFileName, &srcDoc); err != nil {
			t.Fatal(err)
		}
		if len(srcDoc.Items) != 0 {
			t.Fatalf("src queue.json still has items: %+v", srcDoc.Items)
		}
		for _, id := range []string{dupPlainPromoted.ID, dupPlainLater.ID} {
			if !slices.Contains(srcDoc.RetiredLater, id) {
				t.Fatalf("src RetiredLater missing deduplicated plain item %s: %+v", id, srcDoc.RetiredLater)
			}
		}

		var srcSess sessionQueueDoc
		if err := store.Read(src, sessionQueueFile, &srcSess); err != nil {
			t.Fatal(err)
		}
		if len(srcSess.Items) != 0 || len(srcSess.Later) != 0 {
			t.Fatalf("src queue-session.json still has active rows: items=%+v later=%+v", srcSess.Items, srcSess.Later)
		}
		hiddenIDs := make(map[string]string, len(srcSess.Hidden))
		for _, row := range srcSess.Hidden {
			if row.Attempt != nil {
				hiddenIDs[row.Item.ID] = row.Attempt.Key
			}
		}
		if hiddenIDs[dupAttemptItem.ID] != "synthetic-key-item" || hiddenIDs[dupAttemptLater.ID] != "synthetic-key-later" {
			t.Fatalf("src queue-session.json Hidden dropped deduplicated attempt bindings: %+v", srcSess.Hidden)
		}
		if _, err := os.Stat(filepath.Join(srcDir, laterFileName)); !os.IsNotExist(err) {
			t.Fatalf("src queue-later.json was not removed: %v", err)
		}

		// Restoring stale src/queue-later.json and reloading must scrub dupPlainLater via RetiredLater.
		if err := store.WriteFile(src, laterFileName, staleSrcLater); err != nil {
			t.Fatal(err)
		}
		qs, err = e.s.queue.get(src)
		if err != nil {
			t.Fatal(err)
		}
		defer e.s.queue.release(src, qs)
		qs.mu.Lock()
		if err := qs.load(src); err != nil {
			qs.mu.Unlock()
			t.Fatal(err)
		}
		reloadedLater := slices.Clone(qs.later)
		qs.mu.Unlock()
		if len(reloadedLater) != 0 {
			t.Fatalf("stale deduplicated plain later resurrected on reload: %+v", reloadedLater)
		}
	})

	t.Run("session later item removed from src queue-session.json on save and rollback restores q.later", func(t *testing.T) {
		e := newEnvWith(t, Timing{QueueEvery: time.Hour})
		const src, dst = "adopt-session-later-src", "adopt-session-later-dst"
		testRun(t, src)
		testRun(t, dst)

		future := time.Now().Add(time.Hour).UTC()
		imgLater := queueItem{
			ID: "img-later-1", Text: "synthetic image scheduled", Images: []string{"/tmp/synthetic-adopt.png"},
			Submit: true, Source: "composer", NotBefore: future,
		}
		plainLater := queueItem{
			ID: "plain-later-1", Text: "synthetic plain scheduled",
			Submit: true, Source: "composer", NotBefore: future.Add(time.Minute),
		}

		qs, err := e.s.queue.get(src)
		if err != nil {
			t.Fatal(err)
		}
		qs.mu.Lock()
		qs.later = []queueItem{imgLater, plainLater}
		if err := qs.save(src); err != nil {
			qs.mu.Unlock()
			t.Fatal(err)
		}
		if err := qs.saveLater(src); err != nil {
			qs.mu.Unlock()
			t.Fatal(err)
		}
		qs.mu.Unlock()
		e.s.queue.release(src, qs)

		// 1. If q.save(src) fails, q.later must be restored on src (both memory and disk).
		srcDir, _ := store.Dir(src)
		if err := os.Chmod(srcDir, 0500); err != nil {
			t.Fatal(err)
		}
		n, err := e.s.queue.adopt(dst, []string{src})
		if chErr := os.Chmod(srcDir, 0700); chErr != nil {
			t.Fatal(chErr)
		}
		if err == nil || n != 0 {
			t.Fatalf("adopt with unwritable src: n=%d err=%v, want error", n, err)
		}
		if vs := getQueue(t, e, src); len(vs.Later) != 2 {
			t.Fatalf("src q.later not restored after q.save(src) failure: %+v", vs.Later)
		}
		if vd := getQueue(t, e, dst); len(vd.Later) != 0 {
			t.Fatalf("dst not rolled back after q.save(src) failure: %+v", vd.Later)
		}

		// 2. Successful adopt clears imgLater from src/queue-session.json via q.save(src)
		// (savePlainLater never touches queue-session.json).
		n, err = e.s.queue.adopt(dst, []string{src})
		if err != nil || n != 2 {
			t.Fatalf("adopt: n=%d err=%v, want n=2", n, err)
		}
		var srcSess sessionQueueDoc
		if err := store.Read(src, sessionQueueFile, &srcSess); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		if len(srcSess.Later) != 0 {
			t.Fatalf("src/queue-session.json kept stale moved session later item: %+v", srcSess.Later)
		}
		var dstSess sessionQueueDoc
		if err := store.Read(dst, sessionQueueFile, &dstSess); err != nil {
			t.Fatal(err)
		}
		if len(dstSess.Later) != 1 || dstSess.Later[0].Item.ID != imgLater.ID {
			t.Fatalf("dst/queue-session.json missing adopted image later item: %+v", dstSess.Later)
		}
	})

	t.Run("dst laterErr preserves unmoved src q.later", func(t *testing.T) {
		e := newEnvWith(t, Timing{QueueEvery: time.Hour})
		const src, dst = "adopt-later-err-src", "adopt-later-err-dst"
		testRun(t, src)
		testRun(t, dst)

		if err := store.WriteFile(dst, laterFileName, []byte(`{"version": 2, "items": []}`+"\n")); err != nil {
			t.Fatal(err)
		}
		future := time.Now().Add(time.Hour).UTC()
		imgLater := queueItem{
			ID: "keep-img-later", Text: "synthetic unmoved session later", Images: []string{"/tmp/synthetic-keep.png"},
			Submit: true, Source: "composer", NotBefore: future,
		}
		ordItem := queueItem{
			ID: "move-ord-item", Text: "synthetic moved ordinary", Submit: true, Source: "composer",
		}
		qs, err := e.s.queue.get(src)
		if err != nil {
			t.Fatal(err)
		}
		qs.mu.Lock()
		qs.doc.Items = []queueItem{ordItem}
		qs.later = []queueItem{imgLater}
		if err := qs.save(src); err != nil {
			qs.mu.Unlock()
			t.Fatal(err)
		}
		qs.mu.Unlock()
		e.s.queue.release(src, qs)

		n, err := e.s.queue.adopt(dst, []string{src})
		if err != nil || n != 1 {
			t.Fatalf("adopt with dst.laterErr: n=%d err=%v, want n=1", n, err)
		}
		if vs := getQueue(t, e, src); len(vs.Items) != 0 || len(vs.Later) != 1 || vs.Later[0].ID != imgLater.ID {
			t.Fatalf("src unmoved q.later was wiped when dst.laterErr != empty: %+v", vs)
		}
		var srcSess sessionQueueDoc
		if err := store.Read(src, sessionQueueFile, &srcSess); err != nil {
			t.Fatal(err)
		}
		if len(srcSess.Later) != 1 || srcSess.Later[0].Item.ID != imgLater.ID {
			t.Fatalf("src/queue-session.json wiped unmoved session later: %+v", srcSess.Later)
		}
	})
}
