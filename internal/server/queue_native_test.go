package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/codexqueue"
	"loom/internal/ptyd"
	"loom/internal/statefile"
)

type nativeHandoffFunc func(context.Context, NativeMessage) (bool, error)

func (f nativeHandoffFunc) DeliverNative(ctx context.Context, m NativeMessage) (bool, error) {
	return f(ctx, m)
}

func reopenNativeQueue(t *testing.T, c *codexAgent) {
	t.Helper()
	q, err := c.e.s.queue.get(c.run)
	if err != nil {
		t.Fatal(err)
	}
	q.mu.Lock()
	q.loaded = false
	q.mu.Unlock()
	c.e.s.queue.release(c.run, q)
	c.e.s.attempts = newAttemptCache()
}

func TestNativeHandoffReadOnlyAcrossAttemptsAndIdentity(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, state := range []string{nativeAccepted, nativeUnknown} {
		t.Run(state, func(t *testing.T) {
			c := startCodexAgent(t, true, func(tm *Timing) { tm.QueueEvery = time.Hour })
			c.working()
			c.waitState("working")
			if state == nativeUnknown {
				t.Setenv("QUEUE_FAIL", "synthetic lost ACK")
			}
			sub, unsubscribe := c.e.s.agents.subscribe()
			defer unsubscribe()
			attempt := func(r *http.Request) { r.Header.Set(attemptHeader, "native-attempt-001") }
			url := "/api/agents/" + c.run + "/queue"
			m, err := store.Manifest(c.run)
			if err != nil {
				t.Fatal(err)
			}
			original := managedOrigin(m)
			const text = "synthetic original body\nwith an exact second line"
			body := map[string]any{"text": text, "submit": true, "source": "ios", "target": original}
			var res DeliverResult
			for round := 0; round < 3; round++ {
				if round == 2 {
					reopenNativeQueue(t, c)
					if err := store.Write(c.run, "binding.json", providers.Binding{SessionID: "replacement-thread"}); err != nil {
						t.Fatal(err)
					}
				}
				w := c.e.do(http.MethodPost, url, body, bearer, attempt)
				if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &res) != nil {
					t.Fatalf("POST %d: %d %s", round, w.Code, w.Body)
				}
				if res.Delivered || res.Item == nil || res.Item.Text != text || res.Item.Native == nil || res.Item.Native.State != state || res.Item.Target == nil || !res.Item.Target.Matches(original) {
					t.Fatalf("handoff replay %d: %+v", round, res)
				}
				for tick := 0; tick < 3; tick++ {
					c.e.s.queue.deliverAll()
				}
			}
			bare := false
			for len(sub.C) > 0 {
				ev := <-sub.C
				if ev.Run == c.run && ev.Revision == "" && !ev.Removed {
					bare = true
				}
			}
			if !bare {
				t.Fatal("handoff lacked a non-deduplicated queue refresh event")
			}
			v := c.queue()
			if len(v.Items) != 1 || v.Pending != 0 || v.NativeHistory != 1 || v.Items[0].Text != text || v.Items[0].Native.State != state {
				t.Fatalf("retained state: %+v", v)
			}
			if pending, history := c.e.s.queue.counts(c.run); pending != 0 || history != 1 {
				t.Fatal("pending and history counts overlap")
			}
			id := res.Item.ID
			for _, action := range []struct {
				method, path string
				body         any
			}{
				{http.MethodPut, "/" + id, map[string]any{"text": "replacement"}},
				{http.MethodPut, "/" + id, map[string]any{"submit": false}},
				{http.MethodPost, "/" + id + "/send", nil},
				{http.MethodDelete, "/" + id, nil},
				{http.MethodDelete, "", map[string]any{"ids": []string{id}}},
			} {
				if w := c.e.do(action.method, url+action.path, action.body, bearer); w.Code != http.StatusConflict {
					t.Fatalf("legacy %s %s: %d %s", action.method, action.path, w.Code, w.Body)
				}
			}
			w := c.e.do(http.MethodPost, url+"/flush", nil, bearer)
			want := http.StatusOK
			if state == nativeUnknown {
				want = http.StatusConflict
			}
			if w.Code != want {
				t.Fatalf("flush %s: %d %s", state, w.Code, w.Body)
			}
			if state == nativeAccepted {
				var flushed DeliverResult
				if json.Unmarshal(w.Body.Bytes(), &flushed) != nil || flushed.Delivered {
					t.Fatalf("history flush claimed new delivery: %s", w.Body)
				}
			}
			// A normal item still cannot move the history row or clear it in bulk.
			q, err := c.e.s.queue.get(c.run)
			if err != nil {
				t.Fatal(err)
			}
			q.mu.Lock()
			q.doc.HeldAt = time.Now().UTC()
			q.doc.Items = append(q.doc.Items, queueItem{ID: "pending", Text: "synthetic pending", Submit: true})
			err = q.save(c.run)
			q.mu.Unlock()
			c.e.s.queue.release(c.run, q)
			if err != nil {
				t.Fatal(err)
			}
			if w := c.e.do(http.MethodPut, url, map[string]any{"order": []string{"pending", id}}, bearer); w.Code != http.StatusConflict {
				t.Fatalf("history reordered: %d %s", w.Code, w.Body)
			}
			if w := c.e.do(http.MethodDelete, url, map[string]any{"ids": []string{"pending", id}}, bearer); w.Code != http.StatusConflict {
				t.Fatalf("history cleared: %d %s", w.Code, w.Body)
			}
			if len(c.queue().Items) != 2 {
				t.Fatal("rejected batch partially removed input")
			}
			if calls := c.nativeCalls(); len(calls) != 1 || c.ptyInput() != "" {
				t.Fatalf("history resubmitted: native=%q PTY=%q", calls, c.ptyInput())
			}
			if w := c.e.do(http.MethodDelete, url+"/"+id+"/native", nil, bearer); w.Code != http.StatusOK {
				t.Fatalf("explicit hide: %d %s", w.Code, w.Body)
			}
			if v := c.queue(); len(v.Items) != 1 || v.Items[0].ID != "pending" || v.NativeHistory != 0 {
				t.Fatalf("hide touched another item: %+v", v)
			}
			if calls := c.nativeCalls(); len(calls) != 1 || c.ptyInput() != "" {
				t.Fatal("hiding a record performed native or PTY input")
			}
		})
	}
}

func TestNativeHandoffPersistenceFailureDoesNotResend(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, phase := range []string{"before", "after-accepted", "after-unknown"} {
		t.Run(phase, func(t *testing.T) {
			c := startCodexAgent(t, true, func(tm *Timing) { tm.QueueEvery = time.Hour })
			c.waitState("done")
			dir, _ := store.Dir(c.run)
			path, _ := sessionQueuePath(c.run)
			ordinary := filepath.Join(dir, queueFileName)
			calls := 0
			const text = "synthetic durable handoff body"
			c.e.s.Native = nativeHandoffFunc(func(_ context.Context, m NativeMessage) (bool, error) {
				calls++
				b, err := os.ReadFile(path)
				var persisted sessionQueueDoc
				if err != nil || json.Unmarshal(b, &persisted) != nil || persisted.Version != sessionQueueState.Current || len(persisted.Items) != 1 {
					t.Fatalf("native called before durable state: %s %v", b, err)
				}
				it := persisted.Items[0]
				if it.Item.Text != text || it.Item.Native == nil || it.Item.Native.State != nativeUnknown || it.Item.Target == nil || !it.Item.Target.Matches(*m.Target) || it.NativeHome != m.Home || it.Terminal == "" {
					t.Fatalf("native lost original input identity: %+v", it)
				}
				if b, err := os.ReadFile(ordinary); err != nil || bytes.Contains(b, []byte(text)) {
					t.Fatalf("old queue could replay input: %s %v", b, err)
				}
				if phase != "before" {
					if err := os.Rename(ordinary, ordinary+".saved"); err != nil {
						t.Fatal(err)
					}
					if err := os.Mkdir(ordinary, 0700); err != nil {
						t.Fatal(err)
					}
					if err := store.Write(c.run, "binding.json", providers.Binding{SessionID: "new-thread-after-side-effect"}); err != nil {
						t.Fatal(err)
					}
				}
				if phase == "after-unknown" {
					return false, fmt.Errorf("%w: synthetic lost ACK", codexqueue.ErrOutcomeUnknown)
				}
				return true, nil
			})
			// Warm the queue before simulating a write failure, not a read failure.
			q, err := c.e.s.queue.get(c.run)
			if err != nil {
				t.Fatal(err)
			}
			defer c.e.s.queue.release(c.run, q)
			if phase == "before" {
				if err := os.Mkdir(ordinary, 0700); err != nil {
					t.Fatal(err)
				}
			}
			attempt := func(r *http.Request) { r.Header.Set(attemptHeader, "native-failure-attempt") }
			url := "/api/agents/" + c.run + "/queue"
			body := map[string]any{"text": text, "submit": true, "source": "ios", "when": "now"}
			w := c.e.do(http.MethodPost, url, body, bearer, attempt)
			if w.Code/100 == 2 || !strings.Contains(w.Body.String(), "queue.json") {
				t.Fatalf("persistence failure hidden: %d %s", w.Code, w.Body)
			}
			wantCalls := 1
			if phase == "before" {
				wantCalls = 0
			}
			if calls != wantCalls {
				t.Fatalf("native calls after %s failure = %d", phase, calls)
			}
			if err := os.Remove(ordinary); err != nil {
				t.Fatal(err)
			}
			if phase == "before" {
				return
			}
			if err := os.Rename(ordinary+".saved", ordinary); err != nil {
				t.Fatal(err)
			}
			for round := 0; round < 2; round++ {
				if round == 1 {
					reopenNativeQueue(t, c)
				}
				w = c.e.do(http.MethodPost, url, body, bearer, attempt)
				var replay DeliverResult
				if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &replay) != nil || replay.Delivered || replay.Item == nil || replay.Item.Native == nil || replay.Item.Native.State != nativeUnknown || replay.Item.Text != text || replay.Item.Target.Session != c.thread {
					t.Fatalf("unknown lost after save failure/restart: %d %s", w.Code, w.Body)
				}
				for i := 0; i < 3; i++ {
					c.e.s.queue.deliverAll()
				}
			}
			if calls != 1 || c.ptyInput() != "" {
				t.Fatalf("save failure repeated side effect: %d %q", calls, c.ptyInput())
			}
		})
	}
}

func TestNativeHandoffVersionAndMigration(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{QueueEvery: time.Hour})
	const run = "native-version"
	testRun(t, run)
	path, _ := sessionQueuePath(run)
	legacyBytes := []byte(`{"version":1,"items":[{"position":0,"item":{"id":"old-pending","text":"synthetic pending","submit":true,"target":{"run":"native-version","engine":"codex","session":"old-thread"}}}]}`)
	if err := os.WriteFile(path, legacyBytes, 0600); err != nil {
		t.Fatal(err)
	}
	q, err := e.s.queue.get(run)
	if err != nil {
		t.Fatal(err)
	}
	defer e.s.queue.release(run, q)
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.doc.Items) != 1 || q.doc.Items[0].Text != "synthetic pending" || q.doc.Items[0].Native != nil {
		t.Fatalf("v1 pending migration changed input: %+v", q.doc.Items)
	}
	q.doc.Items[0].Native = &nativeHandoff{State: nativeUnknown, Note: nativePreparingNote, home: "/synthetic-native-home", terminal: "synthetic-terminal"}
	if err := q.save(run); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, version := range []int{1, 2, 3} {
		old := *sessionQueueState
		old.Current = version
		old.Steps = nil
		d, err := old.Load(path)
		if err != nil || !d.ReadOnly {
			t.Fatalf("v%d reader accepted new send semantics: %+v %v", version, d, err)
		}
		var ro *statefile.ReadOnlyError
		if err := old.Write(path, sessionQueueDoc{Version: version}); !errors.As(err, &ro) {
			t.Fatalf("v%d writer overwrote new handoff state: %v", version, err)
		}
		if after, _ := os.ReadFile(path); !bytes.Equal(before, after) {
			t.Fatalf("v%d reader/writer changed durable handoff state", version)
		}
	}
	if err := q.load(run); err != nil {
		t.Fatal(err)
	}
	if movable(q.doc.Items[0]) || q.doc.Items[0].Native.home != "/synthetic-native-home" || q.doc.Items[0].Native.terminal != "synthetic-terminal" {
		t.Fatalf("handoff lost identity or became movable: %+v", q.doc.Items[0])
	}
	wire, err := json.Marshal(e.s.queue.view(run, q, target{}))
	if err != nil || bytes.Contains(wire, []byte("/synthetic-native-home")) || bytes.Contains(wire, []byte("synthetic-terminal")) {
		t.Fatalf("wire exposed local native metadata: %s %v", wire, err)
	}
}

func TestNativeHistoryPendingControlsAndCleanup(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, outcome := range []string{nativeAccepted, nativeUnknown} {
		t.Run(outcome, func(t *testing.T) {
			c := startCodexAgent(t, true, func(tm *Timing) { tm.QueueEvery = time.Hour })
			if outcome == nativeUnknown {
				t.Setenv("QUEUE_FAIL", "synthetic uncertain handoff")
			}
			c.working()
			c.waitState("working")
			res := c.post(map[string]any{"text": "synthetic [history-cleanup-marker]", "submit": true})
			if res.Item == nil || res.Item.Native == nil {
				t.Fatalf("no history: %+v", res)
			}
			c.done()
			c.waitState("done")
			stubScreen(t, ptyd.Screen{Lines: []string{"", "› "}, CursorX: 2, CursorY: 1}, nil)
			q, err := c.e.s.queue.get(c.run)
			if err != nil {
				t.Fatal(err)
			}
			q.mu.Lock()
			q.doc.SubmittedAt = time.Now().Add(-2 * queueSettle)
			q.doc.Items[0].Source = debateSource
			err = q.save(c.run)
			q.mu.Unlock()
			c.e.s.queue.release(c.run, q)
			if err != nil {
				t.Fatal(err)
			}
			if err := c.e.s.debates.dropQueued(c.run, "[history-cleanup-marker]"); err != nil {
				t.Fatal(err)
			}
			if v := c.queue(); len(v.Items) != 1 || v.Items[0].Native.State != outcome {
				t.Fatalf("automatic cleanup removed history: %+v", v)
			}
			m, _ := store.Manifest(c.run)
			origin := managedOrigin(m)
			release, err := c.e.s.holdModelSwitch(m, &origin)
			if outcome == nativeAccepted {
				if err != nil {
					t.Fatalf("history counted as unsent model-switch input: %v", err)
				}
				release()
			} else if err == nil {
				release()
				t.Fatal("uncertainty did not hold the model switch")
			}
			var interrupted struct {
				Held int `json:"held"`
			}
			c.e.api(http.MethodPost, "/api/agents/"+c.run+"/interrupt", nil, &interrupted)
			if interrupted.Held != 0 {
				t.Fatalf("interrupt counted history as pending: %+v", interrupted)
			}
			if len(c.nativeCalls()) != 1 || c.ptyInput() != "" {
				t.Fatal("history controls repeated input")
			}
		})
	}
}

func TestNativeHandoffDistinctAttemptsKeepSameText(t *testing.T) {
	if isolate(t) {
		return
	}
	c := startCodexAgent(t, true, func(tm *Timing) { tm.QueueEvery = time.Hour })
	c.working()
	c.waitState("working")
	var ids []string
	for _, id := range []string{"native-distinct-one", "native-distinct-two"} {
		w := c.e.do(http.MethodPost, "/api/agents/"+c.run+"/queue", map[string]any{"text": "synthetic identical explicit text", "submit": true}, bearer, func(r *http.Request) { r.Header.Set(attemptHeader, id) })
		var res DeliverResult
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &res) != nil || res.Item == nil || !res.Item.nativeAccepted() {
			t.Fatalf("explicit attempt lost: %d %s", w.Code, w.Body)
		}
		ids = append(ids, res.Item.ID)
	}
	if ids[0] == ids[1] || len(c.nativeCalls()) != 2 || c.queue().NativeHistory != 2 || c.ptyInput() != "" {
		t.Fatal("distinct attempts were matched by text or duplicated")
	}
}

func TestNativeHandoffCapacityPreservesUnknownBody(t *testing.T) {
	if isolate(t) {
		return
	}
	c := startCodexAgent(t, true, func(tm *Timing) { tm.QueueEvery = time.Hour })
	c.working()
	c.waitState("working")
	q, err := c.e.s.queue.get(c.run)
	if err != nil {
		t.Fatal(err)
	}
	q.mu.Lock()
	m, _ := store.Manifest(c.run)
	origin := managedOrigin(m)
	for i := 0; i < queueMaxItems; i++ {
		q.doc.Items = append(q.doc.Items, queueItem{ID: fmt.Sprintf("history-%d", i), Text: "synthetic retained body", Submit: true, Target: &origin, Native: &nativeHandoff{State: nativeUnknown, Note: nativePreparingNote}})
	}
	err = q.save(c.run)
	q.mu.Unlock()
	c.e.s.queue.release(c.run, q)
	if err != nil {
		t.Fatal(err)
	}
	w := c.e.do(http.MethodPost, "/api/agents/"+c.run+"/queue", map[string]any{"text": "synthetic new input", "submit": true}, bearer)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("capacity limit silently evicted history: %d %s", w.Code, w.Body)
	}
	v := c.queue()
	if len(v.Items) != queueMaxItems || v.NativeHistory != queueMaxItems || v.Items[0].Text != "synthetic retained body" || v.Items[0].Native.State != nativeUnknown || len(c.nativeCalls()) != 0 || c.ptyInput() != "" {
		t.Fatalf("full queue lost unknown input: %+v", v)
	}
	if w := c.e.do(http.MethodDelete, "/api/agents/"+c.run+"/queue/"+v.Items[0].ID+"/native", nil, bearer); w.Code != http.StatusOK {
		t.Fatalf("hide did not free visible capacity: %d %s", w.Code, w.Body)
	}
	w = c.e.do(http.MethodPost, "/api/agents/"+c.run+"/queue", map[string]any{"text": "synthetic new input", "submit": true}, bearer)
	var queued DeliverResult
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &queued) != nil || queued.Item == nil || queued.Item.Native != nil {
		t.Fatalf("hidden anti-replay state consumed visible capacity: %d %s", w.Code, w.Body)
	}
	v = c.queue()
	if len(v.Items) != queueMaxItems || v.NativeHistory != queueMaxItems-1 || v.Pending != 1 || len(c.nativeCalls()) != 0 {
		t.Fatalf("hide did not release exactly one visible slot: %+v", v)
	}
}

func TestNativeHandoffAutomaticContinueRecordsAcceptance(t *testing.T) {
	if isolate(t) {
		return
	}
	c := startCodexAgent(t, true, func(tm *Timing) { tm.QueueEvery = time.Hour })
	c.working()
	c.done()
	c.waitState("done")
	stubScreen(t, ptyd.Screen{Lines: []string{"", "› "}, CursorX: 2, CursorY: 1}, nil)
	if r := c.e.s.continues.sendContinue(c.run, teamView{}, "synthetic automatic continuation"); !r.Sent {
		t.Fatalf("accepted input not recorded by resume bookkeeping: %+v", r)
	}
	if v := c.queue(); len(v.Items) != 1 || !v.Items[0].nativeAccepted() || v.Pending != 0 {
		t.Fatalf("continuation claimed native chat completion: %+v", v)
	}
	if r := c.e.s.continues.sendContinue(c.run, teamView{}, "synthetic automatic continuation"); r.Sent {
		t.Fatalf("same stopped turn resumed twice: %+v", r)
	}
	if len(c.nativeCalls()) != 1 || c.ptyInput() != "" {
		t.Fatal("automatic resume repeated native input")
	}
}

func TestNativeHandoffQueuedResumeAccounting(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, state := range []string{nativeAccepted, nativeUnknown} {
		t.Run(state, func(t *testing.T) {
			c := startCodexAgent(t, false, func(tm *Timing) { tm.QueueEvery = time.Hour })
			c.working()
			c.waitState("working")
			queued := c.post(map[string]any{"text": "synthetic queued resume", "submit": true, "when": "queue"})
			if queued.Item == nil || queued.Item.Native != nil {
				t.Fatalf("queued fixture: %+v", queued)
			}
			t.Setenv("QUEUE_SUPPORTED", "1")
			if err := os.Chtimes(filepath.Join(filepath.Dir(c.e.s.Exe), "fakecodex"), time.Now(), time.Now().Add(time.Second)); err != nil {
				t.Fatal(err)
			}
			if state == nativeUnknown {
				t.Setenv("QUEUE_FAIL", "synthetic lost ACK")
			}
			q, target, _, err := c.e.s.queueOf(c.run)
			if err != nil {
				t.Fatal(err)
			}
			q.mu.Lock()
			n, resumeErr := c.e.s.resumeWithQueue(q, target)
			receipts := len(q.doc.Sent)
			q.mu.Unlock()
			c.e.s.queue.release(c.run, q)

			e, err := c.e.s.agents.entry(c.run)
			if err != nil {
				t.Fatal(err)
			}
			result := recordQueuedResume(e, "synthetic-error", time.Now(), n, resumeErr)
			e.mu.Lock()
			count, mark := e.marks.AutoResumeCount, e.marks.Resume
			e.mu.Unlock()
			v := c.queue()
			if len(c.nativeCalls()) != 1 || c.ptyInput() != "" || receipts != 0 {
				t.Fatalf("native input repeated or receipt forged: calls=%d pty=%q receipts=%d", len(c.nativeCalls()), c.ptyInput(), receipts)
			}
			if state == nativeAccepted {
				if n != 1 || resumeErr != nil || !result.Sent || count != 1 || mark == nil || !mark.Sent {
					t.Fatalf("accepted handoff not recorded once: n=%d err=%v result=%+v count=%d mark=%+v", n, resumeErr, result, count, mark)
				}
				if len(v.Items) != 1 || !v.Items[0].nativeAccepted() || v.Pending != 0 || v.NativeHistory != 1 {
					t.Fatalf("accepted handoff became a completed chat turn: %+v", v)
				}
			} else {
				if n != 0 || resumeErr == nil || result.Sent || count != 0 || mark != nil && mark.Sent {
					t.Fatalf("unknown handoff consumed the claim: n=%d err=%v result=%+v count=%d mark=%+v", n, resumeErr, result, count, mark)
				}
				if len(v.Items) != 1 || v.Items[0].Native == nil || v.Items[0].Native.State != nativeUnknown {
					t.Fatalf("unknown handoff was not retained: %+v", v)
				}
			}
		})
	}
}

func TestNativeHandoffReplayRefreshesCachedPendingAndScheduledAttempt(t *testing.T) {
	if isolate(t) {
		return
	}
	c := startCodexAgent(t, false, func(tm *Timing) { tm.QueueEvery = time.Hour })
	c.working()
	c.waitState("working")
	url := "/api/agents/" + c.run + "/queue"
	attempt := func(r *http.Request) { r.Header.Set(attemptHeader, "native-cached-pending") }
	body := map[string]any{"text": "synthetic cached pending body", "submit": true, "when": "queue"}
	w := c.e.do(http.MethodPost, url, body, bearer, attempt)
	var pending DeliverResult
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &pending) != nil || pending.Item == nil || pending.Item.Native != nil {
		t.Fatalf("pending fixture: %d %s", w.Code, w.Body)
	}
	t.Setenv("QUEUE_SUPPORTED", "1")
	if err := os.Chtimes(filepath.Join(filepath.Dir(c.e.s.Exe), "fakecodex"), time.Now(), time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	c.e.api(http.MethodPost, url+"/"+pending.Item.ID+"/send", nil, nil)
	w = c.e.do(http.MethodPost, url, body, bearer, attempt)
	var accepted DeliverResult
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &accepted) != nil || accepted.Item == nil || !accepted.Item.nativeAccepted() || accepted.Item.ID != pending.Item.ID || w.Header().Get("X-Loom-Duplicate") != "1" {
		t.Fatalf("cached pending hid native acceptance: %d %s", w.Code, w.Body)
	}
	if len(c.nativeCalls()) != 1 || c.ptyInput() != "" {
		t.Fatal("reading the current outcome repeated a native handoff")
	}

	scheduledAttempt := func(r *http.Request) { r.Header.Set(attemptHeader, "native-scheduled-attempt") }
	scheduledBody := map[string]any{"text": "synthetic scheduled body", "submit": true, "notBefore": time.Now().Add(time.Minute).UTC()}
	var scheduled DeliverResult
	w = c.e.do(http.MethodPost, url, scheduledBody, bearer, scheduledAttempt)
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &scheduled) != nil || scheduled.Item == nil {
		t.Fatalf("scheduled fixture: %d %s", w.Code, w.Body)
	}
	reopenNativeQueue(t, c)
	w = c.e.do(http.MethodPost, url, scheduledBody, bearer, scheduledAttempt)
	var replay DeliverResult
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &replay) != nil || replay.Item == nil || replay.Item.ID != scheduled.Item.ID || len(replay.Queue.Later) != 1 {
		t.Fatalf("scheduled attempt duplicated on restart: %d %s", w.Code, w.Body)
	}
	q, err := c.e.s.queue.get(c.run)
	if err != nil {
		t.Fatal(err)
	}
	q.mu.Lock()
	_, err = c.e.s.queue.promoteDue(c.run, q, time.Now().Add(2*time.Minute))
	q.mu.Unlock()
	c.e.s.queue.release(c.run, q)
	if err != nil {
		t.Fatal(err)
	}
	c.e.s.queue.deliverAll()
	reopenNativeQueue(t, c)
	w = c.e.do(http.MethodPost, url, scheduledBody, bearer, scheduledAttempt)
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &replay) != nil || replay.Item == nil || !replay.Item.nativeAccepted() || replay.Item.ID != scheduled.Item.ID || len(c.nativeCalls()) != 2 {
		t.Fatalf("scheduled native handoff lost its original attempt: %d %s", w.Code, w.Body)
	}
}

func TestNativeHandoffMigrationCommitBoundaries(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, phase := range []string{"session-committed", "ordinary-failed", "both-committed", "session-failed"} {
		t.Run(phase, func(t *testing.T) {
			run := "native-migration-" + phase
			testRun(t, run)
			const message = "synthetic pending body at the two-file boundary"
			original := queueItem{ID: "attempt-two-files", Text: message, Submit: true, Source: "ios"}
			q := &runQueue{doc: queueDoc{Items: []queueItem{original}}}
			if err := q.save(run); err != nil {
				t.Fatal(err)
			}
			prepared := original
			prepared.Target = &terminalAgentIdentity{Run: run, Engine: "codex", Session: "synthetic-thread"}
			prepared.Native = &nativeHandoff{State: nativeUnknown, Note: nativePreparingNote, home: "/synthetic/home", terminal: "synthetic-terminal"}
			prepared.DeliveryUnknown = nativePreparingNote
			q.doc.Items = []queueItem{prepared}
			assertRecovered := func(wantNative bool) {
				t.Helper()
				var recovered runQueue
				if err := recovered.load(run); err != nil {
					t.Fatal(err)
				}
				if len(recovered.doc.Items) != 1 || recovered.doc.Items[0].Text != message {
					t.Fatalf("committed prefix lost original body: %+v", recovered.doc.Items)
				}
				if wantNative && (recovered.doc.Items[0].Native == nil || recovered.doc.Items[0].Native.State != nativeUnknown) {
					t.Fatalf("ordinary copy won over non-replayable native state: %+v", recovered.doc.Items[0])
				}
			}
			path, _ := sessionQueuePath(run)
			if phase == "session-failed" {
				if err := os.Mkdir(path, 0700); err != nil {
					t.Fatal(err)
				}
			}
			stopped := errors.New("synthetic stop at " + phase)
			callbacks := 0
			err := q.saveSession(run, func() error {
				callbacks++
				// Entering the ordinary callback must already be a recoverable
				// native prefix, even if the ordinary write never starts.
				assertRecovered(true)
				if phase == "session-committed" || phase == "ordinary-failed" {
					return stopped
				}
				doc := q.doc
				doc.Items = withoutSession(doc.Items)
				if err := store.Write(run, queueFileName, doc); err != nil {
					return err
				}
				assertRecovered(true)
				return stopped
			})
			if phase == "session-failed" {
				if err == nil || !strings.Contains(err.Error(), sessionQueueFile) || callbacks != 0 {
					t.Fatalf("session failure was not explicit or ordinary file was touched: %v callbacks=%d", err, callbacks)
				}
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			} else if !errors.Is(err, stopped) || callbacks != 1 {
				t.Fatalf("commit checkpoint not reached: %v callbacks=%d", err, callbacks)
			}
			assertRecovered(phase != "session-failed")
			dir, _ := store.Dir(run)
			ordinary, readErr := os.ReadFile(filepath.Join(dir, queueFileName))
			if readErr != nil {
				t.Fatal(readErr)
			}
			ordinaryHasBody := bytes.Contains(ordinary, []byte(message))
			if ordinaryHasBody == (phase == "both-committed") {
				t.Fatalf("unexpected ordinary commit state for %s: %s", phase, ordinary)
			}
		})
	}
}

func TestNativeHandoffHiddenAttemptDurability(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, outcome := range []string{nativeAccepted, nativeUnknown} {
		t.Run(outcome, func(t *testing.T) {
			c := startCodexAgent(t, true, func(tm *Timing) { tm.QueueEvery = time.Hour })
			c.working()
			c.waitState("working")
			if outcome == nativeUnknown {
				t.Setenv("QUEUE_FAIL", "synthetic lost ACK before hide")
			}
			body := map[string]any{"text": "synthetic hidden body", "submit": true, "source": "ios"}
			url := "/api/agents/" + c.run + "/queue"
			attempt := func(r *http.Request) { r.Header.Set(attemptHeader, "native-hidden-attempt") }
			w := c.e.do(http.MethodPost, url, body, bearer, attempt)
			var first DeliverResult
			if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &first) != nil || first.Item == nil || first.Item.Native == nil || first.Item.Native.State != outcome || first.Item.Target == nil || len(c.nativeCalls()) != 1 {
				t.Fatalf("first handoff: %d %s calls=%d", w.Code, w.Body, len(c.nativeCalls()))
			}
			id, target := first.Item.ID, *first.Item.Target
			if w := c.e.do(http.MethodDelete, url+"/"+id+"/native", nil, bearer); w.Code != http.StatusOK {
				t.Fatalf("hide: %d %s", w.Code, w.Body)
			}
			replay := func(requestBody map[string]any) DeliverResult {
				t.Helper()
				w := c.e.do(http.MethodPost, url, requestBody, bearer, attempt)
				var res DeliverResult
				if w.Code != http.StatusOK || w.Header().Get("X-Loom-Duplicate") != "1" || json.Unmarshal(w.Body.Bytes(), &res) != nil || res.Delivered || res.Item == nil || res.Item.ID != id || res.Item.Text != body["text"] || res.Item.Native == nil || res.Item.Native.State != outcome || res.Item.Target == nil || !res.Item.Target.Matches(target) || len(res.Queue.Items) != 0 || res.Queue.NativeHistory != 0 {
					t.Fatalf("hidden replay changed outcome: %d %s", w.Code, w.Body)
				}
				if len(c.nativeCalls()) != 1 || c.ptyInput() != "" {
					t.Fatalf("hidden replay repeated input: native=%d PTY=%q", len(c.nativeCalls()), c.ptyInput())
				}
				return res
			}
			replay(body) // same process, before the short attempt cache is rebuilt
			reopenNativeQueue(t, c)
			replay(body) // durable queue and a fresh attempt cache
			restartQueueHTTPFixture(t, c.e)
			replay(body) // a new private daemon, same original terminal/native session
			changed := map[string]any{"text": "synthetic different body under the same attempt", "submit": true, "source": "other", "target": map[string]any{"run": c.run, "engine": "codex", "session": "different-thread"}}
			if w := c.e.do(http.MethodPost, url, changed, bearer, attempt); w.Code != http.StatusConflict {
				t.Fatalf("changed request replayed: %d %s", w.Code, w.Body)
			}
			if len(c.nativeCalls()) != 1 || c.ptyInput() != "" {
				t.Fatal("conflicting hidden retry performed input")
			}
			w = c.e.do(http.MethodPost, url, body, bearer, func(r *http.Request) { r.Header.Set(attemptHeader, "native-hidden-distinct") })
			var distinct DeliverResult
			if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &distinct) != nil || distinct.Item == nil || distinct.Item.ID == id || distinct.Item.Native == nil || distinct.Item.Native.State != outcome || len(c.nativeCalls()) != 2 {
				t.Fatalf("distinct identical text was coalesced: %d %s calls=%d", w.Code, w.Body, len(c.nativeCalls()))
			}
		})
	}
}

func TestNativeHandoffHiddenReceiptRetention(t *testing.T) {
	if isolate(t) {
		return
	}
	const run = "native-hidden-retention"
	testRun(t, run)
	now := time.Now().UTC()
	rows := []sessionQueueItem{{
		Item:     queueItem{ID: "attempt-expired", Text: "synthetic expired body", Native: &nativeHandoff{State: nativeUnknown}},
		HiddenAt: now.Add(-attemptTTL - time.Second),
	}}
	for i := 0; i <= attemptMax; i++ {
		rows = append(rows, sessionQueueItem{
			Item:     queueItem{ID: fmt.Sprintf("attempt-%04d", i), Text: fmt.Sprintf("synthetic retained %04d", i), Native: &nativeHandoff{State: nativeAccepted}},
			HiddenAt: now.Add(time.Duration(i) * time.Millisecond),
		})
	}
	q := &runQueue{hidden: rows}
	if err := q.save(run); err != nil {
		t.Fatal(err)
	}
	if len(q.hidden) != attemptMax+1 || q.hidden[0].Item.ID != "attempt-0000" {
		t.Fatalf("hidden retention evicted a live protection: count=%d first=%+v", len(q.hidden), q.hidden[0].Item)
	}
	var recovered runQueue
	if err := recovered.load(run); err != nil {
		t.Fatal(err)
	}
	if len(recovered.doc.Items) != 0 || len(recovered.hidden) != attemptMax+1 || recovered.hidden[0].Item.ID != "attempt-0000" {
		t.Fatalf("reloaded hidden retention is visible or unbounded: items=%d hidden=%d", len(recovered.doc.Items), len(recovered.hidden))
	}
	path, _ := sessionQueuePath(run)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, dropped := range []string{"synthetic expired body"} {
		if bytes.Contains(raw, []byte(dropped)) {
			t.Fatalf("expired hidden body retained: %q", dropped)
		}
	}
	for _, kept := range []string{"synthetic retained 0000", "synthetic retained 0001", fmt.Sprintf("synthetic retained %04d", attemptMax)} {
		if !bytes.Contains(raw, []byte(kept)) {
			t.Fatalf("live hidden anti-replay body missing: %q", kept)
		}
	}
}

func TestQueueNativeAcceptedPruningSelfHealAndBulkClear(t *testing.T) {
	if isolate(t) {
		return
	}
	c := startCodexAgent(t, true)
	c.waitState("done")
	c.working()
	c.waitState("working")

	// Seed a legacy queue already full with 100 accepted native items + 1 unknown item check later.
	q, err := c.e.s.queue.get(c.run)
	if err != nil {
		t.Fatal(err)
	}
	q.mu.Lock()
	q.doc.Items = make([]queueItem, 0, queueMaxItems)
	for i := 0; i < queueMaxItems; i++ {
		q.doc.Items = append(q.doc.Items, queueItem{
			ID:      fmt.Sprintf("acc-%03d", i),
			Text:    fmt.Sprintf("accepted body %03d", i),
			Submit:  true,
			Created: time.Now().UTC(),
			Native:  &nativeHandoff{State: nativeAccepted, Note: nativeAcceptedNote},
		})
	}
	if err := q.save(c.run); err != nil {
		q.mu.Unlock()
		t.Fatal(err)
	}
	q.mu.Unlock()
	c.e.s.queue.release(c.run, q)

	// Sending a new message self-heals the 100-item legacy queue and trims visible
	// accepted native records down to nativeAcceptedMax (20), retaining evicted items in q.hidden.
	w := c.e.do(http.MethodPost, "/api/agents/"+c.run+"/queue", map[string]any{"text": "post-legacy", "submit": true}, bearer)
	if w.Code != http.StatusOK {
		t.Fatalf("post after 100 accepted items failed: %d %s", w.Code, w.Body)
	}
	var res DeliverResult
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if res.Item == nil || !res.Item.nativeAccepted() {
		t.Fatalf("expected accepted item, got %+v", res)
	}
	if got := len(res.Queue.Items); got != nativeAcceptedMax {
		t.Fatalf("visible accepted native items = %d, want %d", got, nativeAcceptedMax)
	}
	if res.Queue.Pending != 0 || res.Queue.NativeHistory != nativeAcceptedMax {
		t.Fatalf("counts pending=%d history=%d, want 0/%d", res.Queue.Pending, res.Queue.NativeHistory, nativeAcceptedMax)
	}

	// Agent MaxPending (3) must NOT be blocked by accepted native records.
	// Use Submit:false with When:"queue" so it stays as a pending item alongside the accepted rows.
	if _, err := c.e.s.Deliver(c.run, "agent-wake-1", DeliverOptions{Submit: false, When: "queue", MaxPending: agentPendingMax}); err != nil {
		t.Fatalf("MaxPending blocked by accepted native items: %v", err)
	}

	// DELETE /api/agents/{run}/queue/native clears only explicitly listed accepted IDs
	// and rejects batches containing pending or unknown items with 409.
	cur := getQueue(t, c.e, c.run)
	var acceptedIDs []string
	var pendingID string
	for _, it := range cur.Items {
		if it.nativeAccepted() {
			acceptedIDs = append(acceptedIDs, it.ID)
		} else {
			pendingID = it.ID
		}
	}
	if len(acceptedIDs) == 0 || pendingID == "" {
		t.Fatalf("expected both accepted and pending items: %+v", cur.Items)
	}
	// Missing ids -> 400 with notSent:true.
	w = c.e.do(http.MethodDelete, "/api/agents/"+c.run+"/queue/native?bounded=1", map[string]any{}, bearer)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("missing ids status = %d %s, want 400", w.Code, w.Body)
	}
	assertNotSent(t, w, true)

	// Batch containing pending ID -> 409 with notSent:true, nothing removed.
	w = c.e.do(http.MethodDelete, "/api/agents/"+c.run+"/queue/native?bounded=1", map[string]any{"ids": []string{acceptedIDs[0], pendingID}}, bearer)
	if w.Code != http.StatusConflict {
		t.Fatalf("mixed pending batch status = %d %s, want 409", w.Code, w.Body)
	}
	assertNotSent(t, w, true)

	// Batch containing only accepted IDs -> 200, removes listed accepted rows, keeps pending row.
	w = c.e.do(http.MethodDelete, "/api/agents/"+c.run+"/queue/native?bounded=1", map[string]any{"ids": acceptedIDs}, bearer)
	if w.Code != http.StatusOK {
		t.Fatalf("clear accepted batch status = %d %s, want 200", w.Code, w.Body)
	}
	after := getQueue(t, c.e, c.run)
	if len(after.Items) != 1 || after.Items[0].ID != pendingID {
		t.Fatalf("after bulk clear items = %+v, want only %s", after.Items, pendingID)
	}
}

func TestQueueNativeUnknownCountAndCompactHiddenAttemptReplay(t *testing.T) {
	if isolate(t) {
		return
	}
	c := startCodexAgent(t, true)
	c.waitState("done")
	c.working()
	c.waitState("working")

	bigText := strings.Repeat("payload-body-", 2000)
	reqBody := map[string]any{"text": bigText, "submit": true}
	mux := http.NewServeMux()
	c.e.s.registerQueue(mux)
	w := boundaryRequest(mux, "POST", "/api/agents/"+c.run+"/queue", reqBody, "compact-attempt-01")
	if w.Code != http.StatusOK {
		t.Fatalf("first attempt status = %d %s", w.Code, w.Body)
	}
	var first DeliverResult
	if err := json.Unmarshal(w.Body.Bytes(), &first); err != nil || first.Item == nil {
		t.Fatalf("first attempt decode: %v %s", err, w.Body)
	}

	// Hide the accepted item so it moves into q.hidden; queue-session.json must NOT
	// rewrite the oversized text body, while replay still reconstructs exact text.
	w = boundaryRequest(mux, "DELETE", "/api/agents/"+c.run+"/queue/"+first.Item.ID+"/native", nil, "")
	if w.Code != http.StatusOK {
		t.Fatalf("hide native status = %d %s", w.Code, w.Body)
	}
	path, _ := sessionQueuePath(c.run)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte("payload-body-payload-body-")) {
		t.Fatalf("queue-session.json retained oversized hidden text body (%d bytes)", len(raw))
	}

	// Drop in-memory attempt cache and replay the same attempt: text must be reconstructed exactly.
	c.e.s.attempts = newAttemptCache()
	w = boundaryRequest(mux, "POST", "/api/agents/"+c.run+"/queue", reqBody, "compact-attempt-01")
	if w.Code != http.StatusOK || w.Header().Get("X-Loom-Duplicate") != "1" {
		t.Fatalf("compact hidden replay = %d dup=%q %s", w.Code, w.Header().Get("X-Loom-Duplicate"), w.Body)
	}
	var replay DeliverResult
	if err := json.Unmarshal(w.Body.Bytes(), &replay); err != nil || replay.Item == nil || replay.Item.Text != bigText {
		t.Fatalf("replayed text mismatch: got len=%d want len=%d", len(replay.Item.Text), len(bigText))
	}

	// Verify unknownCount and card.NativeUnknown reflect unknown native rows.
	q, err := c.e.s.queue.get(c.run)
	if err != nil {
		t.Fatal(err)
	}
	q.mu.Lock()
	q.doc.Items = append(q.doc.Items, queueItem{
		ID: "unk-1", Text: "x", Submit: true,
		Native:          &nativeHandoff{State: nativeUnknown, Note: nativePreparingNote},
		DeliveryUnknown: nativePreparingNote,
	})
	_ = q.save(c.run)
	q.mu.Unlock()
	c.e.s.queue.release(c.run, q)
	card := cardOf(t, c.e, c.ws, c.run)
	if card.NativeUnknown != 1 {
		t.Fatalf("card.NativeUnknown = %d, want 1", card.NativeUnknown)
	}
}

func TestQueueFlushNativeHandoffOmitsNotSent(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Run("transport-error-unknown", func(t *testing.T) {
		c := startCodexAgent(t, true, func(tm *Timing) { tm.QueueEvery = time.Hour })
		c.working()
		c.waitState("working")

		q, err := c.e.s.queue.get(c.run)
		if err != nil {
			t.Fatal(err)
		}
		q.mu.Lock()
		q.doc.Items = []queueItem{{ID: "flush-unk-0", Text: "synthetic flush unknown", Submit: true, Created: time.Now().UTC()}}
		err = q.save(c.run)
		q.mu.Unlock()
		c.e.s.queue.release(c.run, q)
		if err != nil {
			t.Fatal(err)
		}

		t.Setenv("QUEUE_FAIL", "synthetic flush transport failure")
		w := c.e.do(http.MethodPost, "/api/agents/"+c.run+"/queue/flush", nil, bearer)
		if w.Code != http.StatusConflict {
			t.Fatalf("flush status = %d %s, want 409", w.Code, w.Body)
		}
		assertNotSent(t, w, false)
		if len(c.nativeCalls()) != 1 {
			t.Fatalf("native calls = %d, want 1", len(c.nativeCalls()))
		}
		cur := getQueue(t, c.e, c.run)
		if len(cur.Items) != 1 || cur.Items[0].Native == nil || cur.Items[0].Native.State != nativeUnknown {
			t.Fatalf("queue after unknown flush = %+v, want nativeUnknown item", cur.Items)
		}
	})

	t.Run("accepted-then-prewrite-refusal", func(t *testing.T) {
		c := startCodexAgent(t, true, func(tm *Timing) { tm.QueueEvery = time.Hour })
		c.working()
		c.waitState("working")

		q, err := c.e.s.queue.get(c.run)
		if err != nil {
			t.Fatal(err)
		}
		q.mu.Lock()
		q.doc.Items = []queueItem{
			{ID: "flush-acc-0", Text: "synthetic flush accepted", Submit: true, Created: time.Now().UTC()},
			{ID: "flush-blk-1", Text: "synthetic flush blocked", Submit: true, Created: time.Now().UTC(), DeliveryUnknown: "synthetic prior unknown"},
		}
		err = q.save(c.run)
		q.mu.Unlock()
		c.e.s.queue.release(c.run, q)
		if err != nil {
			t.Fatal(err)
		}

		w := c.e.do(http.MethodPost, "/api/agents/"+c.run+"/queue/flush", nil, bearer)
		if w.Code != http.StatusConflict {
			t.Fatalf("flush status = %d %s, want 409", w.Code, w.Body)
		}
		assertNotSent(t, w, false)
		if len(c.nativeCalls()) != 1 {
			t.Fatalf("native calls = %d, want 1", len(c.nativeCalls()))
		}
		cur := getQueue(t, c.e, c.run)
		if len(cur.Items) != 2 || !cur.Items[0].nativeAccepted() || cur.Items[1].DeliveryUnknown == "" {
			t.Fatalf("queue after partial flush = %+v, want item 0 accepted and item 1 unknown", cur.Items)
		}
	})
}

func TestQueueChangedSkipsTeamScanWithoutResumedSuccessor(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnv(t)
	a, _ := e.repos()
	ws := e.workspace(a)
	term1, m1 := notificationAgent(t, e, ws, a)
	term2, m2 := notificationAgent(t, e, ws, a) // non-resumed sibling in same ws

	sub, cancel := e.s.agents.subscribe()
	defer cancel()

	// Both single-terminal and non-resumed-sibling changed() publish target bare event without scanning teams.
	e.s.queue.changed(m1.ID, map[string]ptyd.Info{m1.ID: {ID: term1.ID, WS: ws}, m2.ID: {ID: term2.ID, WS: ws}})
	gotTarget := false
	deadline := time.After(time.Second)
	for !gotTarget {
		select {
		case ev := <-sub.C:
			if ev.Revision != "" {
				continue // ignore initial poll state events
			}
			if ev.Run == m1.ID && ev.WS == ws {
				gotTarget = true
			} else {
				t.Fatalf("unexpected bare event: %+v", ev)
			}
		case <-deadline:
			t.Fatal("target run bare event not published")
		}
	}
	timeout := time.After(50 * time.Millisecond)
	for {
		select {
		case ev := <-sub.C:
			if ev.Revision == "" && ev.Run == m2.ID {
				t.Fatalf("non-resumed sibling unexpectedly received bare queue event: %+v", ev)
			}
		case <-timeout:
			return
		}
	}
}

