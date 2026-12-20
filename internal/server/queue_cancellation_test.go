package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"loom/internal/ptyd"
)

func TestQueueCancelBeforeDelivery(t *testing.T) {
	for _, mode := range []string{"direct", "queued", "send", "enter", "native", "launch", "queued-launch"} {
		t.Run(mode, func(t *testing.T) {
			s, m, terms, writes := queueScopeFixture(t)
			queued := mode == "queued" || mode == "queued-launch"
			launch := mode == "launch" || mode == "queued-launch"
			s.ctx, s.attempts = t.Context(), newAttemptCache()
			mux := http.NewServeMux()
			s.registerQueue(mux)
			path := "/api/agents/" + m.ID + "/queue"
			post := map[string]any{"text": "message", "when": "now", "submit": true}
			if queued {
				post["when"] = "queue"
			}
			if mode == "send" || mode == "enter" {
				it := queueItem{ID: "pending", Text: "message", Submit: true}
				if mode == "enter" {
					it.Pasted = &pastedMark{Engine: "codex", Launch: m.LaunchID, Session: m.RootSessionID}
				}
				q, err := s.queue.get(m.ID)
				if err != nil {
					t.Fatal(err)
				}
				defer s.queue.release(m.ID, q)
				q.mu.Lock()
				err = q.appendItem(m.ID, it)
				q.mu.Unlock()
				if err != nil {
					t.Fatal(err)
				}
				path += "/pending/send"
			}
			var calls atomic.Int32
			if mode == "native" || launch || queued {
				s.Native = nativeHandoffFunc(func(context.Context, NativeMessage) (bool, error) {
					calls.Add(1)
					return true, nil
				})
			}
			term := terms[m.ID].ID
			s.submitLocks = map[string]*submitLock{term: {}}
			var unlock func()
			if launch {
				// A cold target takes the same run lock before preparing the
				// handoff. Warm it so we block at the actual delivery boundary.
				if _, err := s.queue.targetOf(m.ID, terms); err != nil {
					t.Fatal(err)
				}
				unlock = s.agents.lockRun(m.ID)
			} else {
				unlock = s.lockSubmit(term)
			}
			unlock = sync.OnceFunc(unlock)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan struct{})
			go func() {
				defer close(done)
				boundaryRequest(mux, "POST", path, post, "same-attempt", withSourceContext(ctx))
			}()
			defer func() { unlock(); <-done }()
			eventually(t, "delivery waiting on "+mode, func() bool {
				if launch {
					s.agents.manifestMu.Lock()
					defer s.agents.manifestMu.Unlock()
					return s.agents.manifestLocks[m.ID].users == 2
				}
				s.submitMu.Lock()
				defer s.submitMu.Unlock()
				return s.submitLocks[term].waiters == 2
			})
			if launch {
				var before runQueue
				if err := before.load(m.ID); err != nil {
					t.Fatal(err)
				}
				if len(before.doc.Items) != 1 || before.doc.Items[0].Native == nil || before.doc.Items[0].Native.State != nativeUnknown {
					t.Fatalf("missing pre-handoff claim: %+v", before.doc.Items)
				}
			}
			cancel()
			select {
			case <-done:
			case <-time.After(time.Second):
				t.Fatal("canceled delivery waited for lock release")
			}
			var saved runQueue
			if err := saved.load(m.ID); err != nil {
				t.Fatal(err)
			}
			if len(writes) != 0 || calls.Load() != 0 || len(saved.doc.Sent) != 0 || len(saved.hidden) != 0 {
				t.Fatalf("canceled delivery left writes=%d handoffs=%d queue=%+v hidden=%+v", len(writes), calls.Load(), saved.doc, saved.hidden)
			}
			if queued || mode == "send" || mode == "enter" {
				if len(saved.doc.Items) != 1 || saved.doc.Native != nil {
					t.Fatalf("lost pending message or recorded a failure: %+v", saved.doc)
				}
				it := saved.doc.Items[0]
				if it.Native != nil || it.DeliveryUnknown != "" || (it.Pasted != nil) != (mode == "enter") {
					t.Fatalf("changed pending message: %+v", it)
				}
			} else if len(saved.doc.Items) != 0 {
				t.Fatalf("stale delivery claim: %+v", saved.doc.Items)
			}

			unlock()
			if queued {
				// The original POST committed before the canceled drain.
				// Its retry must only read the receipt, leaving delivery to the queue.
				w := boundaryRequest(mux, "POST", path, post, "same-attempt")
				if w.Code != http.StatusOK || w.Header().Get("X-Loom-Duplicate") != "1" || calls.Load() != 0 {
					t.Fatalf("pending retry: %d %s, handoffs=%d", w.Code, w.Body, calls.Load())
				}
				if n, err := s.queue.deliverReady(m.ID, terms); err != nil || n != 1 || calls.Load() != 1 {
					t.Fatalf("drain: n=%d err=%v handoffs=%d", n, err, calls.Load())
				}
			} else if launch || mode == "native" {
				w := boundaryRequest(mux, "POST", path, post, "same-attempt")
				if w.Code != http.StatusOK || w.Header().Get("X-Loom-Duplicate") != "" || calls.Load() != 1 {
					t.Fatalf("unstarted retry: %d %s, handoffs=%d", w.Code, w.Body, calls.Load())
				}
			}
		})
	}
}

func TestQueueCancelReacquiringPastedHead(t *testing.T) {
	s, m, terms, writes := queueScopeFixture(t)
	s.ctx = t.Context()
	q := mustRunQueue(t, s.queue, m.ID)
	defer s.queue.release(m.ID, q)
	target, err := s.queue.targetOf(m.ID, terms)
	if err != nil {
		t.Fatal(err)
	}
	it := queueItem{ID: "draft", Text: "fixture", Submit: true, Pasted: pastedMarkOf(target)}
	appendQueueItem(t, q, m.ID, it)
	appendQueueTranscript(t, m.Transcript, queuePromptRecords(it.Text, "typed", time.Time{}))
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	t.Cleanup(swapResumeScreen(func(*Server, string) (ptyd.Screen, error) {
		once.Do(func() { close(started); <-release })
		return ptyd.Screen{Lines: []string{"› ", "", "  ? for shortcuts"}, CursorX: 2}, nil
	}))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	mux := http.NewServeMux()
	s.registerQueue(mux)
	done := make(chan struct{})
	go func() {
		defer close(done)
		boundaryRequest(mux, "POST", "/api/agents/"+m.ID+"/queue/draft/send", nil, "", withSourceContext(ctx))
	}()
	select {
	case <-started:
	case <-done:
		t.Fatal("did not scan pasted transcript")
	case <-time.After(time.Second):
		close(release)
		t.Fatal("missing draft observation")
	}
	if !q.mu.TryLock() {
		close(release)
		<-done
		t.Fatal("queue locked during scan")
	}
	defer func() { q.mu.Unlock(); <-done }()
	cancel()
	close(release)
	select {
	case <-done:
		if len(writes) != 0 || q.pastedHead() == nil || len(q.doc.Sent) != 0 {
			t.Fatal("canceled scan changed the draft")
		}
	case <-time.After(time.Second):
		t.Fatal("canceled scan waited to reacquire the queue")
	}
}

func TestQueueWithdrawDuringPasteScan(t *testing.T) {
	s, m, terms, writes := queueScopeFixture(t)
	dest, err := s.queue.targetOf(m.ID, terms)
	if err != nil {
		t.Fatal(err)
	}
	q := mustRunQueue(t, s.queue, m.ID)
	defer s.queue.release(m.ID, q)
	appendQueueItem(t, q, m.ID, queueItem{ID: "draft", Text: "same", Submit: true, Pasted: pastedMarkOf(dest)})
	appendQueueItem(t, q, m.ID, queueItem{ID: "tail", Text: "same", Submit: true})
	appendQueueTranscript(t, m.Transcript, queuePromptRecords("same", "manual", time.Time{}))
	mux := http.NewServeMux()
	s.registerQueue(mux)
	idle := currentResumeScreen()
	started, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var scanning atomic.Bool
	t.Cleanup(swapResumeScreen(func(s *Server, id string) (ptyd.Screen, error) {
		if scanning.CompareAndSwap(false, true) {
			close(started)
			<-release
		}
		return idle(s, id)
	}))
	var n int
	go func() {
		defer close(done)
		n, err = s.queue.deliverReady(m.ID, terms)
	}()
	select {
	case <-started:
	case <-done:
		t.Fatalf("did not scan draft: %v", err)
	case <-time.After(time.Second):
		close(release)
		<-done
		t.Fatal("no scan")
	}
	w := boundaryRequest(mux, "DELETE", "/api/agents/"+m.ID+"/queue/draft", nil, "")
	close(release)
	<-done
	if w.Code != 200 {
		t.Fatalf("withdraw: %d %s", w.Code, w.Body)
	}
	doc := loadSavedQueue(t, m.ID).doc
	if err != nil || n != 0 || len(writes) != 0 || len(doc.Sent) != 0 || len(doc.Items) != 1 || doc.Items[0].ID != "tail" {
		t.Fatalf("withdrawal sent another item: n=%d writes=%d sent=%v err=%v", n, len(writes), doc.Sent, err)
	}
}

// Esc is the first side effect, even if the follow-up later fails.
func TestQueueInterruptReceipt(t *testing.T) {
	for _, stage := range []string{"accepted", "lost-esc", "refused-paste", "new-turn", "idle-before-esc", "question-before-esc"} {
		t.Run(stage, func(t *testing.T) {
			s, m, _, writes := queueScopeFixture(t)
			s.ctx = t.Context()
			(&codexAgent{e: &env{t: t}, transcript: m.Transcript}).working()
			idle, send := currentResumeScreen(), queueWriteAgentInput
			stubScreen(t, ptyd.Screen{Lines: []string{"Working (esc to interrupt)"}}, nil)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			opt := DeliverOptions{ID: "follow", User: true, When: "interrupt", Submit: true}
			observed := false
			queueWriteAgentInput = func(s *Server, ctx context.Context, info ptyd.Info, data []byte, user bool, check func() error) error {
				if string(data) != "\x1b" {
					if stage == "refused-paste" {
						return markNotSent(ptyd.ErrUnavailable)
					}
					return send(s, ctx, info, data, user, check)
				}
				switch stage {
				case "idle-before-esc":
					swapResumeScreen(idle)
				case "question-before-esc":
					(&codexAgent{e: &env{t: t}, transcript: m.Transcript}).askSync()
				}
				if err := send(s, ctx, info, data, user, check); err != nil {
					return err
				}
				if q := loadSavedQueue(t, m.ID); len(q.doc.Items) != 1 || q.doc.Items[0].DeliveryUnknown == "" {
					t.Error("Esc reached the terminal before a claim")
				}
				cancel()
				if stage == "lost-esc" {
					return errAgentInputUnknown
				}
				swapResumeScreen(idle)
				appendQueueTranscript(t, m.Transcript, queueTurnRecord("turn_aborted", "t1"))
				if stage == "accepted" {
					// Esc landed. A retry during the unlocked wait must see the
					// in-flight claim and leave the follow-up to the first writer.
					swapResumeScreen(func(s *Server, id string) (ptyd.Screen, error) {
						swapResumeScreen(idle)
						wait, stop := context.WithTimeout(t.Context(), time.Second)
						defer stop()
						replay, err := s.deliverContext(wait, m.ID, "follow", opt)
						observed = err == nil && !replay.Delivered && replay.Item != nil && replay.Item.DeliveryUnknown != ""
						return idle(s, id)
					})
				}
				if stage == "new-turn" {
					appendQueueTranscript(t, m.Transcript, queueTurnRecord("task_started", "t2"))
				}
				return nil
			}
			first, err := s.deliverContext(ctx, m.ID, "follow", opt)
			if stage == "idle-before-esc" || stage == "question-before-esc" {
				if !isNotSent(err) || len(writes) != 0 || len(loadSavedQueue(t, m.ID).doc.Items) != 0 {
					t.Fatalf("interrupted changed prompt: err=%v writes=%d", err, len(writes))
				}
				if stage == "question-before-esc" {
					return
				}
				if retry, err := s.Deliver(m.ID, "follow", opt); err != nil || !retry.Delivered || len(writes) != 2 {
					t.Fatalf("retry after refused Esc: delivered=%v err=%v writes=%d", retry.Delivered, err, len(writes))
				}
				return
			}
			ok := stage == "accepted"
			if (err == nil) != ok || first.Delivered != ok || ctx.Err() == nil || len(writes) == 0 || <-writes != "\x1b" {
				t.Fatalf("wrong interrupt outcome: delivered=%v err=%v writes=%d", first.Delivered, err, len(writes))
			}
			if ok && (!observed || len(writes) != 2 || <-writes != string(bracketedPaste("follow")) || <-writes != "\r") {
				t.Fatalf("follow-up ownership: observed=%v writes=%d", observed, len(writes))
			}
			reloadQueueHub(t, s)
			retry, err := s.Deliver(m.ID, "follow", opt)
			if err != nil || retry.Delivered != ok || !ok && (retry.Note == "" || retry.Pasted) || len(writes) != 0 {
				t.Fatalf("interrupt replay: delivered=%v err=%v writes=%d", retry.Delivered, err, len(writes))
			}
		})
	}
}

func TestQueueCanceledAfterAcceptance(t *testing.T) {
	for _, mode := range []string{"native", "submit", "copy", "agent"} {
		t.Run(mode, func(t *testing.T) {
			s, m, _, writes := queueScopeFixture(t)
			s.ctx, s.attempts = t.Context(), newAttemptCache()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var calls int
			if mode == "native" {
				s.Native = nativeHandoffFunc(func(context.Context, NativeMessage) (bool, error) {
					calls++
					cancel()
					return true, nil
				})
			} else {
				send := queueWriteAgentInput
				queueWriteAgentInput = func(s *Server, ctx context.Context, info ptyd.Info, data []byte, user bool, check func() error) error {
					err := send(s, ctx, info, data, user, check)
					cancel()
					return err
				}
			}
			mux := http.NewServeMux()
			s.registerQueue(mux)
			post := func(ctx context.Context) *httptest.ResponseRecorder {
				if mode == "agent" {
					ctx = context.WithValue(ctx, cliCallerKey{}, cliCaller{Agent: true, Run: m.ID, Workspace: m.WorkspaceID})
				}
				return boundaryRequest(mux, "POST", "/api/agents/"+m.ID+"/queue",
					map[string]any{"text": "fixture", "submit": mode != "copy", "when": "now"}, "same-attempt", withSourceContext(ctx))
			}
			if w := post(ctx); ctx.Err() == nil || w.Body.Len() != 0 {
				t.Fatalf("cancel=%v body=%s", ctx.Err(), w.Body)
			}
			s.queue = newQueueHub(s)
			t.Cleanup(s.queue.untext)
			s.attempts = newAttemptCache()
			w := post(t.Context())
			var res DeliverResult
			if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil || w.Code != http.StatusOK || w.Header().Get("X-Loom-Duplicate") != "1" {
				t.Fatalf("missing durable receipt: %d %s", w.Code, w.Body)
			}
			if mode == "native" {
				if calls != 1 || len(writes) != 0 || res.Item == nil || !res.Item.nativeAccepted() {
					t.Fatalf("calls=%d writes=%d result=%+v", calls, len(writes), res)
				}
				return
			}
			want := 1
			if mode != "copy" {
				want++
			}
			if !res.Delivered || len(writes) != want || <-writes != string(bracketedPaste("fixture")) || want == 2 && <-writes != "\r" {
				t.Fatalf("writes=%d result=%+v", len(writes), res)
			}
		})
	}
}

// A user steer also needs a durable claim without X-Loom-Attempt. Once
// pasted, finish the Enter or keep the uncertainty across a queue reload.
func TestUserSteerReceiptAfterCancellation(t *testing.T) {
	for _, stage := range []string{"paste-unknown", "enter-unknown", "submitted"} {
		t.Run(stage, func(t *testing.T) {
			s, m, term := managedInputFixture(t)
			notificationHook(t, m, "UserPromptSubmit", map[string]any{"prompt": "working"})
			stubScreen(t, busyScreen, nil)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var writes atomic.Int32
			s.PTY = fakePTYForSubmitTest(t, func(req ptyd.Request) ptyd.Response {
				if req.Op == "input-agent" {
					n := writes.Add(1)
					cancel()
					if n == 1 && string(req.Data) != string(bracketedPaste("follow-up")) || n == 2 && string(req.Data) != "\r" {
						t.Errorf("input %d: %q", n, req.Data)
					}
					if n == 1 && stage == "paste-unknown" || n == 2 && stage == "enter-unknown" {
						return ptyd.Response{Error: "fixture: partial input"}
					}
				}
				return ptyd.Response{OK: true, Terminal: &term, Terminals: []ptyd.Info{term}}
			})
			res, err := s.deliverContext(ctx, m.ID, "follow-up", DeliverOptions{When: "steer", User: true, Submit: true})
			if ctx.Err() == nil || err != nil || res.Item == nil {
				t.Fatalf("steer: %+v cancel=%v err=%v", res, ctx.Err(), err)
			}
			doc := loadSavedQueue(t, m.ID).doc
			if stage == "submitted" {
				if writes.Load() != 2 || !res.Steered || !res.Delivered || len(doc.Items) != 0 || len(doc.Steers) != 1 || doc.Steers[0].ID != res.Item.ID || len(doc.Sent) != 1 {
					t.Fatalf("missing steer receipt: %+v", doc)
				}
				return
			}
			want := int32(2)
			if stage == "paste-unknown" {
				want = 1
			}
			if writes.Load() != want || res.Delivered || res.Steered || len(doc.Items) != 1 || doc.Items[0].DeliveryUnknown == "" || doc.Items[0].ID != res.Item.ID || len(doc.Sent)+len(doc.Steers) > 0 {
				t.Fatalf("lost uncertain steer: %+v, writes=%d", doc, writes.Load())
			}
		})
	}
}
