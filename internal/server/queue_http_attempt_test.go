package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"loom/internal/agent/state"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
	"loom/internal/statefile"
	"loom/internal/workspace"
)

func queueHTTPAttempt(r *http.Request) {
	r.Header.Set(attemptHeader, "ios-review-pty-same-attempt")
}

// Restart the private daemon object from disk while its private PTY remains
// alive. The old background writers are fully joined before the new server.
func restartQueueHTTPFixture(t *testing.T, e *env) {
	t.Helper()
	old := e.s
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	next, err := newServer(old.timing, old.Token, old.WS, &ptyd.Client{Socket: old.PTY.Socket}, old.Web, old.Exe)
	if err != nil {
		t.Fatal(err)
	}
	next.RG, next.worktreeOccupants = old.RG, old.worktreeOccupants
	e.s = next
	t.Cleanup(func() { next.Close() })
}

func TestQueueHTTPAttemptSuccessAndPrewriteFailure(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, failBefore := range []bool{false, true} {
		t.Run(fmt.Sprintf("prewrite-failure-%v", failBefore), func(t *testing.T) {
			var writes atomic.Int32
			e := newEnvUsing(t, func(token string, ws *workspace.Store, client *ptyd.Client, web fs.FS, exe string, extras ...Registrar) (*Server, error) {
				proxy := ptyPersistenceProxy(t, client.Socket, func(ptyd.Request) bool { writes.Add(1); return true })
				return newServer(Timing{LoadEvery: time.Millisecond, PollEvery: time.Hour, QueueEvery: time.Hour, EnterDelay: time.Millisecond}, token, ws, &ptyd.Client{Socket: proxy}, web, exe, extras...)
			})
			fakeAgent(t, e)
			writeExec(t, filepath.Join(filepath.Dir(e.s.Exe), "fakecc"), "#!/bin/sh\nstty raw -echo\nprintf notify-ready\nexec tee \"$HOME/input-$LOOM_RUN_ID\"\n")
			root, _ := e.repos()
			ws := e.workspace(root)
			terminal, m := notificationAgent(t, e, ws, root)
			notificationHook(t, m, "UserPromptSubmit", nil)
			notificationHook(t, m, "Stop", nil)
			waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.State == state.Done })
			stubScreen(t, idleScreen, nil)
			q, err := e.s.queue.get(m.ID)
			if err != nil {
				t.Fatal(err)
			}
			defer e.s.queue.release(m.ID, q)
			path, _ := sessionQueuePath(m.ID)
			body := map[string]any{"text": "synthetic durable success", "submit": true, "source": "ios", "target": managedOrigin(m)}
			url := "/api/agents/" + m.ID + "/queue"
			if failBefore {
				if err := os.Mkdir(path, 0700); err != nil {
					t.Fatal(err)
				}
				w := e.do(http.MethodPost, url, body, bearer, queueHTTPAttempt)
				if w.Code != 500 || writes.Load() != 0 {
					t.Fatalf("prewrite failure typed input: %d writes=%d %s", w.Code, writes.Load(), w.Body)
				}
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			}
			w := e.do(http.MethodPost, url, body, bearer, queueHTTPAttempt)
			var first DeliverResult
			if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &first) != nil || !first.Delivered || writes.Load() != 2 {
				t.Fatalf("first success: %d writes=%d %s", w.Code, writes.Load(), w.Body)
			}
			q.mu.Lock()
			if len(q.hidden) != 1 {
				t.Fatal("successful attempt was not retained")
			}
			id := q.hidden[0].Item.ID
			q.mu.Unlock()
			for _, mode := range []string{"live", "cache-reset", "reload"} {
				if mode != "live" {
					e.s.attempts = newAttemptCache()
				}
				if mode == "reload" {
					q.mu.Lock()
					err = q.load(m.ID)
					q.mu.Unlock()
					if err != nil {
						t.Fatal(err)
					}
				}
				w = e.do(http.MethodPost, url+"?bounded=1", body, bearer, queueHTTPAttempt)
				var res DeliverResult
				if w.Code != 200 || w.Header().Get("X-Loom-Duplicate") != "1" || json.Unmarshal(w.Body.Bytes(), &res) != nil || !res.Delivered || res.Item == nil || res.Item.ID != id || res.Item.DeliveryUnknown != "" || len(res.Queue.Items) != 0 || writes.Load() != 2 {
					t.Fatalf("success replay %s: %d writes=%d %s", mode, w.Code, writes.Load(), w.Body)
				}
			}
			waitNotificationInput(t, e, m.ID, ps+body["text"].(string)+pe+"\r")
			if current := ptyBoundaryInfo(t, e, terminal.ID); agentOf(current).Run != m.ID || agentOf(current).Launch != m.LaunchID {
				t.Fatal("success changed terminal identity")
			}
			t.Logf("SUCCESS_EVIDENCE prewrite_failure=%v original_id=%s writes=2 reload_duplicate=true same_terminal=true", failBefore, id)
		})
	}
}

func TestQueueHTTPAttemptSemanticsAndCallerScope(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{QueueEvery: time.Hour})
	const run = "attempt-scope"
	testRun(t, run)
	url := "/api/agents/" + run + "/queue"
	body := map[string]any{"text": "synthetic scheduled input", "submit": true, "source": "ios", "when": "auto", "notBefore": time.Now().UTC().Add(time.Hour)}
	w := e.do(http.MethodPost, url+"?bounded=1", body, bearer, queueHTTPAttempt)
	var first DeliverResult
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &first) != nil || first.Item == nil {
		t.Fatalf("first: %d %s", w.Code, w.Body)
	}
	for _, reset := range []bool{false, true} {
		if reset {
			e.s.attempts = newAttemptCache()
			q, err := e.s.queue.get(run)
			if err != nil {
				t.Fatal(err)
			}
			q.mu.Lock()
			err = q.load(run)
			q.mu.Unlock()
			e.s.queue.release(run, q)
			if err != nil {
				t.Fatal(err)
			}
		}
		for field, value := range map[string]any{"text": "changed", "submit": false, "source": "other", "when": "queue", "notBefore": time.Now().UTC().Add(2 * time.Hour), "readonly": true, "target": terminalAgentIdentity{Run: run, Engine: "codex", Session: "different"}} {
			other := make(map[string]any, len(body)+1)
			for k, v := range body {
				other[k] = v
			}
			other[field] = value
			if w := e.do(http.MethodPost, url, other, bearer, queueHTTPAttempt); w.Code != 409 {
				t.Fatalf("semantic conflict %s reset=%v: %d %s", field, reset, w.Code, w.Body)
			}
		}
		// Explicit/default auto and a time-zone spelling are the same semantics.
		same := make(map[string]any, len(body))
		for k, v := range body {
			same[k] = v
		}
		delete(same, "when")
		same["notBefore"] = body["notBefore"].(time.Time).In(time.FixedZone("synthetic", 8*60*60))
		w = e.do(http.MethodPost, url, same, bearer, queueHTTPAttempt)
		var res DeliverResult
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &res) != nil || res.Item == nil || res.Item.ID != first.Item.ID || len(res.Queue.Later) != 1 {
			t.Fatalf("normalized replay: %d %s", w.Code, w.Body)
		}
	}
	trustedCaller := func(r *http.Request) {
		*r = *r.WithContext(context.WithValue(r.Context(), cliCallerKey{}, cliCaller{Agent: true, Run: run, Workspace: "ws1"}))
	}
	w = e.do(http.MethodPost, url, body, bearer, queueHTTPAttempt, trustedCaller)
	var agent DeliverResult
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &agent) != nil || agent.Item == nil || agent.Item.ID == first.Item.ID || len(agent.Queue.Later) != 2 {
		t.Fatalf("trusted caller was conflated: %d %s", w.Code, w.Body)
	}
	// A second run under the same header has its own scope.
	testRun(t, "attempt-other-run")
	w = e.do(http.MethodPost, "/api/agents/attempt-other-run/queue", body, bearer, queueHTTPAttempt)
	var other DeliverResult
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &other) != nil || other.Item == nil || other.Item.ID == first.Item.ID {
		t.Fatalf("run ownership conflated: %d %s", w.Code, w.Body)
	}
	path, _ := sessionQueuePath(run)
	raw, err := os.ReadFile(path)
	if err != nil || bytes.Contains(raw, []byte(testToken)) || bytes.Contains(w.Body.Bytes(), []byte(`"fingerprint"`)) || bytes.Contains(w.Body.Bytes(), []byte(`"expires_at"`)) {
		t.Fatal("private attempt metadata or auth token escaped")
	}
	if w := e.do(http.MethodDelete, url+"/"+first.Item.ID, nil, bearer); w.Code != 200 {
		t.Fatalf("withdraw scheduled: %d %s", w.Code, w.Body)
	}
	e.s.attempts = newAttemptCache()
	w = e.do(http.MethodPost, url, body, bearer, queueHTTPAttempt)
	var withdrawn DeliverResult
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &withdrawn) != nil || withdrawn.Item == nil || withdrawn.Item.ID != first.Item.ID || withdrawn.Delivered || len(withdrawn.Queue.Later) != 1 || withdrawn.Note == "" {
		t.Fatalf("withdrawn attempt was rescheduled: %d %s", w.Code, w.Body)
	}
}

func TestQueueHTTPAttemptCapacityExpiryAndOldReader(t *testing.T) {
	if isolate(t) {
		return
	}
	s, mux, run := boundedQueueFixture(t)
	body := queuePostBody{Submit: true, Source: "ios", NotBefore: time.Now().UTC().Add(time.Hour)}
	text := "synthetic capacity input"
	body.Text = &text
	request := httptest.NewRequest("POST", "/api/agents/"+run+"/queue", nil)
	request.SetPathValue("run", run)
	meta, err := s.prepareQueueAttempt(request, body, "capacity-existing-attempt")
	if err != nil {
		t.Fatal(err)
	}
	q, err := s.queue.get(run)
	if err != nil {
		t.Fatal(err)
	}
	defer s.queue.release(run, q)
	q.mu.Lock()
	for i := 0; i < attemptMax; i++ {
		m := *meta.Metadata
		m.Key = fmt.Sprintf("synthetic-capacity-%04d", i)
		m.ItemID = fmt.Sprintf("item-%04d", i)
		it := queueItem{ID: m.ItemID, Text: text, attempt: &m, DeliveryUnknown: "synthetic uncertain input"}
		q.retainQueueAttempt(it, false, "")
	}
	// The first protected slot is addressable through the actual HTTP key.
	q.hidden[0].Attempt = meta.Metadata
	q.hidden[0].Item.ID = meta.Metadata.ItemID
	if err := q.save(run); err != nil {
		t.Fatal(err)
	}
	q.mu.Unlock()
	url := "/api/agents/" + run + "/queue"
	if w := boundaryRequest(mux, "POST", url, body, "capacity-new-attempt"); w.Code != 409 {
		t.Fatalf("full protection accepted a new attempt: %d %s", w.Code, w.Body)
	}
	for round := 0; round < 2; round++ {
		if round == 1 {
			q.mu.Lock()
			err = q.load(run)
			q.mu.Unlock()
			if err != nil {
				t.Fatal(err)
			}
			s.attempts = newAttemptCache()
		}
		w := boundaryRequest(mux, "POST", url, body, "capacity-existing-attempt")
		var res DeliverResult
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &res) != nil || res.Item == nil || res.Item.ID != meta.Metadata.ItemID || res.Delivered || res.Item.DeliveryUnknown == "" {
			t.Fatalf("capacity evicted protection: %d %s", w.Code, w.Body)
		}
	}
	q.mu.Lock()
	// Expiry of an active unknown never makes it replayable.
	active := q.hidden[0].restoreItem()
	expired := *active.attempt
	expired.ExpiresAt = time.Now().UTC().Add(-time.Second)
	active.attempt = &expired
	q.doc.Items = []queueItem{active}
	q.hidden = q.hidden[1:]
	// Expire one hidden slot; admission can reuse it, without eviction.
	old := *q.hidden[0].Attempt
	old.ExpiresAt = time.Now().UTC().Add(-time.Second)
	q.hidden[0].Attempt = &old
	if err := q.save(run); err != nil {
		t.Fatal(err)
	}
	if len(q.hidden) != attemptMax-2 {
		t.Fatal("expired slot was not reclaimed")
	}
	path, _ := sessionQueuePath(run)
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
			t.Fatalf("old reader v%d did not refuse: %v %+v", version, err, d)
		}
		var ro *statefile.ReadOnlyError
		if err := old.Write(path, sessionQueueDoc{Version: version}); !errors.As(err, &ro) {
			t.Fatalf("old writer v%d changed attempt state: %v", version, err)
		}
	}
	after, _ := os.ReadFile(path)
	if !bytes.Equal(before, after) {
		t.Fatal("old reader modified attempt checkpoint")
	}
	q.mu.Unlock()
	w := boundaryRequest(mux, "POST", url, body, "capacity-existing-attempt")
	var res DeliverResult
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &res) != nil || res.Item == nil || res.Item.ID != active.ID || res.Item.DeliveryUnknown == "" || res.Delivered {
		t.Fatalf("expired visible unknown replayed: %d %s", w.Code, w.Body)
	}
	w = boundaryRequest(mux, "POST", url, body, "capacity-new-attempt")
	if w.Code != 200 {
		t.Fatalf("expired slot not reusable: %d %s", w.Code, w.Body)
	}
}

// Exercises postQueue through the actual HTTP router/idempotent middleware.
// No caller-chosen DeliverOptions.ID is supplied anywhere in the scenario.
func TestQueueHTTPAttemptAfterInputFailure(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, stage := range []string{"paste-unknown", "enter-unknown", "enter-accepted", "paste-held"} {
		for _, mode := range []string{"live", "cache-reset", "reload", "server-restart", "receipt-prefix", "remove-first"} {
			t.Run(stage+"/"+mode, func(t *testing.T) { queueHTTPBoundary(t, stage, false, mode) })
		}
	}
}

// A distinct request is allowed to queue behind unknown; removing unknown
// must release that later message exactly once. This is a positive control.
func TestQueueHTTPDistinctAttemptSameTextFIFO(t *testing.T) {
	if isolate(t) {
		return
	}
	queueHTTPBoundary(t, "enter-unknown", true, "reload")
}

func queueHTTPBoundary(t *testing.T, stage string, distinct bool, mode string) {
	t.Helper()
	var writes atomic.Int32
	var injected atomic.Bool
	fault := make(chan error, 1)
	timing := Timing{LoadEvery: time.Millisecond, PollEvery: time.Hour, QueueEvery: time.Hour, EnterDelay: time.Millisecond}
	e := newEnvUsing(t, func(token string, ws *workspace.Store, client *ptyd.Client, web fs.FS, exe string, extras ...Registrar) (*Server, error) {
		proxy := ptyPersistenceProxy(t, client.Socket, func(req ptyd.Request) bool {
			writes.Add(1)
			isPasteStage := strings.HasPrefix(stage, "paste-")
			if isPasteStage == (string(req.Data) == "\r") || !injected.CompareAndSwap(false, true) {
				return true
			}
			dir, err := store.Dir(req.Run)
			path := filepath.Join(dir, sessionQueueFile)
			if err == nil {
				err = os.Rename(path, path+".http-checkpoint")
				if errors.Is(err, os.ErrNotExist) {
					err = nil
				}
			}
			if err == nil {
				err = os.Mkdir(path, 0700)
			}
			fault <- err
			return stage == "enter-accepted" || stage == "paste-held"
		})
		return newServer(timing, token, ws, &ptyd.Client{Socket: proxy}, web, exe, extras...)
	})
	fakeAgent(t, e)
	writeExec(t, filepath.Join(filepath.Dir(e.s.Exe), "fakecc"), "#!/bin/sh\nstty raw -echo\nprintf notify-ready\nexec tee \"$HOME/input-$LOOM_RUN_ID\"\n")
	root, _ := e.repos()
	ws := e.workspace(root)
	terminal, m := notificationAgent(t, e, ws, root)
	identity := managedOrigin(m)
	notificationHook(t, m, "UserPromptSubmit", nil)
	notificationHook(t, m, "Stop", nil)
	waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.State == state.Done })
	stubScreen(t, idleScreen, nil)
	if stage == "paste-held" {
		old := resumeScreen
		t.Cleanup(func() { resumeScreen = old })
		resumeScreen = func(_ *Server, _ string) (ptyd.Screen, error) {
			if injected.Load() {
				return permissionScreen, nil
			}
			return idleScreen, nil
		}
	}
	const text = "synthetic HTTP same-attempt persistence input"
	body := map[string]any{"text": text, "submit": true, "source": "ios", "when": "auto", "target": identity}
	path := "/api/agents/" + m.ID + "/queue"
	first := e.do(http.MethodPost, path, body, bearer, queueHTTPAttempt)
	if !injected.Load() {
		t.Fatalf("fixture did not reach the PTY: HTTP=%d body=%s", first.Code, first.Body)
	}
	if err := <-fault; err != nil {
		t.Fatal(err)
	}
	want := ps + text + pe
	wantWrites := int32(1)
	if !strings.HasPrefix(stage, "paste-") {
		want += "\r"
		wantWrites = 2
	}
	waitNotificationInput(t, e, m.ID, want)
	if first.Code != http.StatusInternalServerError || writes.Load() != wantWrites {
		t.Fatalf("fixture expected post-input HTTP 500: HTTP=%d writes=%d body=%s", first.Code, writes.Load(), first.Body)
	}
	// Restore the durable pre-input checkpoint, then really reload it. Both
	// volatile Sent and the failed operation's volatile unknown state vanish.
	dir, _ := store.Dir(m.ID)
	checkpoint := filepath.Join(dir, sessionQueueFile)
	if err := os.Remove(checkpoint); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(checkpoint+".http-checkpoint", checkpoint); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	if mode == "server-restart" {
		restartQueueHTTPFixture(t, e)
	}
	q, err := e.s.queue.get(m.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer e.s.queue.release(m.ID, q)
	q.mu.Lock()
	if mode == "reload" || mode == "remove-first" {
		err = q.load(m.ID)
	}
	q.mu.Unlock()
	if mode != "live" {
		e.s.attempts = newAttemptCache()
	}
	if err != nil {
		t.Fatal(err)
	}
	before := getQueue(t, e, m.ID)
	if len(before.Items) != 1 || before.Items[0].DeliveryUnknown == "" || before.Items[0].Text != text {
		t.Fatalf("pre-input unknown checkpoint missing: %+v", before)
	}
	unknownID := before.Items[0].ID
	if mode == "receipt-prefix" {
		// Crash prefix: queue.json committed its sent ID, while the session
		// file still has only the pre-input unknown and its attempt binding.
		var ordinary queueDoc
		if err := store.Read(m.ID, queueFileName, &ordinary); err != nil {
			t.Fatal(err)
		}
		ordinary.Sent = append(ordinary.Sent, unknownID)
		if err := store.Write(m.ID, queueFileName, ordinary); err != nil {
			t.Fatal(err)
		}
		q.mu.Lock()
		err = q.load(m.ID)
		q.mu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
	}
	if stage == "paste-held" {
		stubScreen(t, idleScreen, nil)
	}
	requestText := text
	attempt := reqOpt(queueHTTPAttempt)
	if distinct {
		// Same text under a different explicit attempt remains a new input.
		body["text"] = requestText
		attempt = func(r *http.Request) { r.Header.Set(attemptHeader, "ios-review-distinct-later-attempt") }
	}
	if mode == "remove-first" {
		if w := e.do(http.MethodDelete, path+"/"+unknownID, nil, bearer); w.Code != 200 {
			t.Fatalf("remove first: %d %s", w.Code, w.Body)
		}
		q.mu.Lock()
		err = q.load(m.ID)
		q.mu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
		e.s.attempts = newAttemptCache()
	}

	second := e.do(http.MethodPost, path, body, bearer, attempt)
	var result DeliverResult
	if second.Code != http.StatusOK || json.Unmarshal(second.Body.Bytes(), &result) != nil {
		t.Fatalf("retry request: HTTP=%d body=%s", second.Code, second.Body)
	}
	afterRetry := getQueue(t, e, m.ID)
	e.s.queue.deliverAll()
	e.s.queue.deliverAll()
	if writes.Load() != wantWrites {
		t.Fatalf("unknown failed to block FIFO: before=%d after=%d", wantWrites, writes.Load())
	}
	if mode != "remove-first" {
		if w := e.do(http.MethodPost, path+"/"+unknownID+"/send", nil, bearer); w.Code != http.StatusConflict {
			t.Fatalf("manual unknown replay: %d %s", w.Code, w.Body)
		}
		if w := e.do(http.MethodDelete, path+"/"+unknownID, nil, bearer); w.Code != http.StatusOK {
			t.Fatalf("remove unknown: %d %s", w.Code, w.Body)
		}
	}
	if !distinct {
		for _, reset := range []bool{false, true} {
			if reset {
				q.mu.Lock()
				err = q.load(m.ID)
				q.mu.Unlock()
				if err != nil {
					t.Fatal(err)
				}
				e.s.attempts = newAttemptCache()
			}
			replay := e.do(http.MethodPost, path+"?bounded=1", body, bearer, queueHTTPAttempt)
			var res DeliverResult
			if replay.Code != 200 || json.Unmarshal(replay.Body.Bytes(), &res) != nil || res.Item == nil || res.Item.ID != unknownID || res.Item.DeliveryUnknown == "" || res.Delivered || len(res.Queue.Items) != 0 || replay.Header().Get("X-Loom-Duplicate") != "1" {
				t.Fatalf("removed unknown replay: %d %s", replay.Code, replay.Body)
			}
		}
	}
	e.s.queue.deliverAll()
	e.s.queue.deliverAll()
	if writes.Load() > wantWrites {
		want += ps + requestText + pe + "\r"
	}
	waitNotificationInput(t, e, m.ID, want)
	current := ptyBoundaryInfo(t, e, terminal.ID)
	if agentOf(current).Run != m.ID || agentOf(current).Launch != m.LaunchID {
		t.Fatalf("original terminal identity changed: %+v", current)
	}
	t.Logf("HTTP_EVIDENCE stage=%s distinct=%v mode=%s first=%d retry=%d duplicate=%q unknownID=%s receiptID=%s items_after_retry=%d writes_before_retry=%d writes_after_remove=%d raw_receiver_verified=true", stage, distinct, mode, first.Code, second.Code, second.Header().Get("X-Loom-Duplicate"), unknownID, result.Item.ID, len(afterRetry.Items), wantWrites, writes.Load())
	if distinct {
		if len(afterRetry.Items) != 2 || afterRetry.Items[1].Text != requestText || afterRetry.Items[1].DeliveryUnknown != "" || writes.Load() != wantWrites+2 || len(getQueue(t, e, m.ID).Items) != 0 {
			t.Fatalf("distinct FIFO/removal did not deliver exactly once: %+v writes=%d", afterRetry, writes.Load())
		}
		return
	}
	wantItems := 1
	if mode == "remove-first" {
		wantItems = 0
	}
	if len(afterRetry.Items) != wantItems || result.Item.ID != unknownID || result.Delivered || writes.Load() != wantWrites {
		t.Fatalf("HTTP_SAME_ATTEMPT_DUPLICATE stage=%s first=%d retry=%d items_after_retry=%d unknownID=%s receiptID=%s writes_before_retry=%d writes_after_remove=%d", stage, first.Code, second.Code, len(afterRetry.Items), unknownID, result.Item.ID, wantWrites, writes.Load())
	}
}

func TestQueueHTTPAttemptWaiterAndConflict(t *testing.T) {
	if isolate(t) {
		return
	}
	c := startCodexAgent(t, true, func(tm *Timing) { tm.QueueEvery = time.Hour })
	c.waitState("done")
	original := c.e.s.Native
	began, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	t.Cleanup(func() { once.Do(func() { close(release) }) })
	var calls atomic.Int32
	c.e.s.Native = nativeHandoffFunc(func(ctx context.Context, m NativeMessage) (bool, error) {
		calls.Add(1)
		close(began)
		<-release
		return original.DeliverNative(ctx, m)
	})
	url := "/api/agents/" + c.run + "/queue"
	body := map[string]any{"text": "synthetic concurrent input", "submit": true, "source": "ios", "when": "now"}
	first, second := make(chan *httptest.ResponseRecorder, 1), make(chan *httptest.ResponseRecorder, 1)
	go func() { first <- c.e.do(http.MethodPost, url, body, bearer, queueHTTPAttempt) }()
	select {
	case <-began:
	case <-time.After(5 * time.Second):
		t.Fatal("native fixture never reached durable checkpoint")
	}
	go func() { second <- c.e.do(http.MethodPost, url, body, bearer, queueHTTPAttempt) }()
	select {
	case w := <-second:
		t.Fatalf("concurrent request did not wait: %d %s", w.Code, w.Body)
	case <-time.After(20 * time.Millisecond):
	}
	changed := map[string]any{"text": "synthetic different input", "submit": true, "source": "ios", "when": "now"}
	if w := c.e.do(http.MethodPost, url, changed, bearer, queueHTTPAttempt); w.Code != 409 {
		t.Fatalf("in-flight semantic conflict: %d %s", w.Code, w.Body)
	}
	once.Do(func() { close(release) })
	a, b := <-first, <-second
	var accepted, duplicate DeliverResult
	if a.Code != 200 || b.Code != 200 || b.Header().Get("X-Loom-Duplicate") != "1" || json.Unmarshal(a.Body.Bytes(), &accepted) != nil || json.Unmarshal(b.Body.Bytes(), &duplicate) != nil || accepted.Item == nil || duplicate.Item == nil || accepted.Item.ID != duplicate.Item.ID || !accepted.Item.nativeAccepted() || !duplicate.Item.nativeAccepted() || calls.Load() != 1 || len(c.nativeCalls()) != 1 || c.ptyInput() != "" {
		t.Fatalf("waiter duplicated input: first=%d %s second=%d %s calls=%d", a.Code, a.Body, b.Code, b.Body, calls.Load())
	}
}

func TestQueueHTTPAttemptAdoptionRetainsSource(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{QueueEvery: time.Hour})
	const src, dst = "attempt-adopt-source", "attempt-adopt-destination"
	testRun(t, src)
	testRun(t, dst)
	url := "/api/agents/" + src + "/queue"
	body := map[string]any{"text": "synthetic moved pending input", "source": "ios", "submit": true, "notBefore": time.Now().UTC().Add(time.Hour)}
	w := e.do(http.MethodPost, url, body, bearer, queueHTTPAttempt)
	var first DeliverResult
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &first) != nil || first.Item == nil {
		t.Fatalf("enqueue before adoption: %d %s", w.Code, w.Body)
	}
	if n, err := e.s.queue.adopt(dst, []string{src}); err != nil || n != 1 {
		t.Fatalf("private same-session queue adoption: n=%d err=%v", n, err)
	}
	e.s.attempts = newAttemptCache()
	w = e.do(http.MethodPost, url, body, bearer, queueHTTPAttempt)
	var replay DeliverResult
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &replay) != nil || replay.Item == nil || replay.Item.ID != first.Item.ID || replay.Delivered || len(replay.Queue.Later) != 0 || replay.Note == "" {
		t.Fatalf("moved attempt was queued twice: %d %s", w.Code, w.Body)
	}
	if n, err := e.s.queue.adopt(dst, []string{src}); err != nil || n != 0 {
		t.Fatalf("retry created a second adoptable instruction: n=%d err=%v", n, err)
	}
}

func TestQueueHTTPNativeCapacityWithoutHeader(t *testing.T) {
	if isolate(t) {
		return
	}
	c := startCodexAgent(t, true, func(tm *Timing) { tm.QueueEvery = time.Hour })
	c.waitState("done")
	q, err := c.e.s.queue.get(c.run)
	if err != nil {
		t.Fatal(err)
	}
	defer c.e.s.queue.release(c.run, q)
	q.mu.Lock()
	for i := 0; i < attemptMax; i++ {
		q.retainQueueAttempt(queueItem{ID: fmt.Sprintf("legacy-capacity-%04d", i), Text: "synthetic legacy protection", Native: &nativeHandoff{State: nativeAccepted}}, false, "")
	}
	if err := q.save(c.run); err != nil {
		t.Fatal(err)
	}
	q.mu.Unlock()
	url := "/api/agents/" + c.run + "/queue"
	body := map[string]any{"text": "synthetic native capacity input", "submit": true, "when": "now"}
	w := c.e.do(http.MethodPost, url, body, bearer)
	if w.Code != 409 || len(c.nativeCalls()) != 0 || c.ptyInput() != "" {
		t.Fatalf("native capacity allowed input without header: %d %s", w.Code, w.Body)
	}
	q.mu.Lock()
	if len(q.hidden) != attemptMax {
		t.Fatal("capacity evicted a live native outcome")
	}
	q.hidden[0].HiddenAt = time.Now().UTC().Add(-attemptTTL - time.Second)
	if err := q.save(c.run); err != nil {
		t.Fatal(err)
	}
	q.mu.Unlock()
	w = c.e.do(http.MethodPost, url, body, bearer)
	var res DeliverResult
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &res) != nil || res.Item == nil || !res.Item.nativeAccepted() || res.Delivered || len(c.nativeCalls()) != 1 || c.ptyInput() != "" {
		t.Fatalf("expired native protection slot was not reusable: %d %s", w.Code, w.Body)
	}
}

func TestQueueHTTPAttemptLegacyFingerprintRefused(t *testing.T) {
	if isolate(t) {
		return
	}
	s, mux, run := boundedQueueFixture(t)
	it := queueItem{ID: nativeAttemptID("legacy-fingerprint-attempt"), Text: "synthetic legacy body", Submit: true, Native: &nativeHandoff{State: nativeUnknown, Note: nativePreparingNote}, DeliveryUnknown: nativePreparingNote}
	path, _ := sessionQueuePath(run)
	raw, err := json.Marshal(sessionQueueDoc{Version: 3, Items: []sessionQueueItem{{Item: it}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	url := "/api/agents/" + run + "/queue"
	body := map[string]any{"text": it.Text, "submit": true}
	for _, hide := range []bool{false, true} {
		if hide {
			if w := boundaryRequest(mux, "DELETE", url+"/"+it.ID+"/native", nil, ""); w.Code != 200 {
				t.Fatalf("hide legacy history: %d %s", w.Code, w.Body)
			}
			s.attempts = newAttemptCache()
		}
		w := boundaryRequest(mux, "POST", url, body, "legacy-fingerprint-attempt")
		if w.Code != 409 || !strings.Contains(w.Body.String(), "请求指纹") {
			t.Fatalf("legacy attempt guessed request semantics: %d %s", w.Code, w.Body)
		}
	}
}

func TestQueueHTTPAttemptPreservesNoteOnSteerPastedAndUnknown(t *testing.T) {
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
	sendHook(t, map[string]any{"hook_event_name": "PermissionRequest", "session_id": session, "tool_name": "Bash", "tool_input": map[string]any{"command": "ls"}})
	waitCard(t, e, ws, run, func(c agentCard) bool { return c.State == state.Waiting })

	url := "/api/agents/" + run + "/queue"
	// 1. Queued steer with X-Loom-Attempt must preserve its Note instead of wiping it.
	steerAttempt := func(r *http.Request) { r.Header.Set(attemptHeader, "steer-note-preserved-attempt") }
	w := e.do(http.MethodPost, url, map[string]any{"text": "steer while waiting", "submit": true, "when": "steer"}, bearer, steerAttempt)
	var steerRes DeliverResult
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &steerRes) != nil {
		t.Fatalf("steer with attempt: %d %s", w.Code, w.Body)
	}
	if steerRes.Delivered || steerRes.Steered || !strings.Contains(steerRes.Note, "没有插话") {
		t.Fatalf("steer attempt wiped Note: %+v", steerRes)
	}
	// Withdraw so the queue is clear for the pasted check.
	e.api(http.MethodDelete, url+"/"+steerRes.Item.ID, nil, nil)

	// 2. errPasted with X-Loom-Attempt preserves errPasted.msg on both initial
	// response and cache-cleared duplicate replay.
	sendHook(t, map[string]any{"hook_event_name": "Stop", "session_id": session})
	waitCard(t, e, ws, run, func(c agentCard) bool { return c.State == state.Done })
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
	now := time.Now()
	dialogSince.Store(&now)
	pastedAttempt := func(r *http.Request) { r.Header.Set(attemptHeader, "pasted-note-preserved-attempt") }
	pastedBody := map[string]any{"text": "pasted with attempt", "submit": true, "when": "auto"}
	w = e.do(http.MethodPost, url, pastedBody, bearer, pastedAttempt)
	var pastedRes DeliverResult
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &pastedRes) != nil {
		t.Fatalf("pasted with attempt: %d %s", w.Code, w.Body)
	}
	if pastedRes.Delivered || !pastedRes.Pasted || pastedRes.Note != errPasted.msg {
		t.Fatalf("initial pasted attempt lost Note: %+v", pastedRes)
	}
	e.s.attempts = newAttemptCache()
	w = e.do(http.MethodPost, url, pastedBody, bearer, pastedAttempt)
	var replayRes DeliverResult
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &replayRes) != nil {
		t.Fatalf("pasted replay: %d %s", w.Code, w.Body)
	}
	if replayRes.Delivered || !replayRes.Pasted || replayRes.Note != errPasted.msg {
		t.Fatalf("duplicate pasted attempt lost Note: %+v", replayRes)
	}

	// 3. attemptResult supplies unknownDeliveryHold default note for DeliveryUnknown items.
	unknownItem := queueItem{ID: "unk-1", Text: "uncertain", DeliveryUnknown: "write timeout"}
	row := queueSessionItem(unknownItem)
	unkRes := row.attemptResult(queueView{}, "")
	if unkRes.Note != unknownDeliveryHold(unknownItem) {
		t.Fatalf("unknown attemptResult Note = %q, want %q", unkRes.Note, unknownDeliveryHold(unknownItem))
	}
}
