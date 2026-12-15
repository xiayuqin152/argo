package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
)

func queueScopeFixture(t *testing.T) (*Server, model.Manifest, map[string]ptyd.Info, chan string) {
	t.Helper()
	s, m, info := openingQueueFixture(t)
	terms := map[string]ptyd.Info{m.ID: info}
	list := queueAgentTerminals
	queueAgentTerminals = func(*Server) (map[string]ptyd.Info, error) { return terms, nil }
	t.Cleanup(func() { queueAgentTerminals = list })
	stubScreen(t, ptyd.Screen{Lines: []string{"› ", "", "  ? for shortcuts"}, CursorX: 2}, nil)
	writes := make(chan string, 12)
	writeInput := queueWriteAgentInput
	queueWriteAgentInput = func(_ *Server, _ ptyd.Info, data []byte, _ bool) error {
		writes <- string(data)
		return nil
	}
	t.Cleanup(func() { queueWriteAgentInput = writeInput })
	return s, m, terms, writes
}

func rebindQueueScope(t *testing.T, s *Server, m model.Manifest, session string) {
	t.Helper()
	path := m.Transcript
	if session != m.RootSessionID {
		path = filepath.Join(filepath.Dir(path), "rollout-"+session+".jsonl")
		write(t, path, `{"type":"session_meta","payload":{"id":"`+session+`","cwd":"`+m.CWD+`"}}`+"\n")
	}
	if err := store.Write(m.ID, "binding.json", providers.Binding{SessionID: session, Transcript: path}); err != nil {
		t.Fatal(err)
	}
	s.agents.refreshRev(m.ID)
}

func TestQueueClearRetainsOwnershipAcrossReloads(t *testing.T) {
	for _, command := range []string{"/new", "/clear"} {
		t.Run(command[1:], func(t *testing.T) {
			s, m, terms, writes := queueScopeFixture(t)
			var handoffs []string
			s.Native = nativeHandoffFunc(func(_ context.Context, msg NativeMessage) (bool, error) {
				if providers.CodexSlashCommand(msg.Text) {
					return false, nil
				}
				handoffs = append(handoffs, msg.Target.Session)
				return true, nil
			})
			for _, item := range []struct{ id, text string }{{"original", "before clear"}, {"command", command}} {
				if _, err := s.Deliver(m.ID, item.text, DeliverOptions{ID: item.id, When: "now", Submit: true, User: true}); err != nil {
					t.Fatal(err)
				}
			}
			if len(writes) != 2 || <-writes != string(bracketedPaste(command)) || <-writes != "\r" {
				t.Fatal("clear command did not reach the synthetic PTY exactly once")
			}
			reload := func() {
				t.Helper()
				s.agents = newAgentHub(s)
				s.queue.untext()
				s.queue = newQueueHub(s)
				t.Cleanup(s.queue.untext)
				s.queue.recover()
			}
			reload()
			reload()
			const pending = "first prompt in the cleared composer"
			res, err := s.Deliver(m.ID, pending, DeliverOptions{ID: "after-clear", When: "now", Submit: true, User: true})
			if err != nil || !res.Delivered || !slices.Equal(handoffs, []string{m.RootSessionID}) || len(writes) != 2 || <-writes != string(bracketedPaste(pending)) || <-writes != "\r" {
				t.Fatalf("post-clear prompt used the retired thread: delivered=%t native targets=%v PTY writes=%d err=%v", res.Delivered, handoffs, len(writes), err)
			}
			appendQueueTranscript(t, m.Transcript, queuePromptRecords(pending, "retired", time.Time{})+queueTurnRecord("task_complete", "retired"))
			var saved queueDoc
			if err := store.Read(m.ID, queueFileName, &saved); err != nil {
				t.Fatal(err)
			}
			old, err := s.queue.targetOf(m.ID, terms)
			if err != nil || !justSubmitted(saved, old, time.Now()) {
				t.Fatalf("retired thread released the post-clear submit: %v", err)
			}

			const replacement = "synthetic-replacement"
			rebindQueueScope(t, s, m, replacement)
			path := providers.RunTranscript(m)
			appendQueueTranscript(t, path, queuePromptRecords(pending, "fresh", time.Time{})+queueTurnRecord("task_complete", "retired"))
			if !justSubmitted(saved, old, time.Now()) {
				t.Fatal("rebind and unrelated completion released the new submit")
			}
			appendQueueTranscript(t, path, queueTurnRecord("task_complete", "fresh"))
			if justSubmitted(saved, old, time.Now()) {
				t.Fatal("missed the first completion in the new rollout")
			}
			if s.codexSessionCleared(m.ID, replacement, m.LaunchID) {
				t.Fatal("replacement thread inherited the old clear")
			}
			if _, err := s.Deliver(m.ID, "send to the replacement", DeliverOptions{ID: "new-native", When: "now", Submit: true, User: true}); err != nil || !slices.Equal(handoffs, []string{m.RootSessionID, replacement}) || len(writes) != 0 {
				t.Fatalf("replacement did not take over native delivery: targets=%v, PTY=%d, err=%v", handoffs, len(writes), err)
			}
			reload()
			rebindQueueScope(t, s, m, m.RootSessionID)
			target, err := s.queue.targetOf(m.ID, terms)
			if err != nil || target.session != m.RootSessionID || s.codexSessionCleared(m.ID, target.session, m.LaunchID) {
				t.Fatalf("returning to the original thread revived the completed clear: session=%s err=%v", target.session, err)
			}
			var recovered runQueue
			if err := recovered.load(m.ID); err != nil || len(recovered.doc.Items) != 2 || !recovered.doc.Items[0].nativeAccepted() || recovered.doc.Items[0].Target.Session != m.RootSessionID || recovered.doc.Items[0].Text != "before clear" || !recovered.doc.Items[1].nativeAccepted() || recovered.doc.Items[1].Target.Session != replacement {
				t.Fatalf("persisted handoffs changed owners: %+v, err=%v", recovered.doc.Items, err)
			}
		})
	}
}

func TestQueueClearPasteWaitsForNewRollout(t *testing.T) {
	for _, action := range []string{"poll", "enter", "switch-again"} {
		t.Run(action, func(t *testing.T) {
			s, m, terms, writes := queueScopeFixture(t)
			if _, err := s.Deliver(m.ID, "/clear", DeliverOptions{When: "now", Submit: true, User: true}); err != nil {
				t.Fatal(err)
			}
			q, err := s.queue.get(m.ID)
			if err != nil {
				t.Fatal(err)
			}
			defer s.queue.release(m.ID, q)
			draft := queueItem{ID: "fresh", Text: "same", Submit: true}
			q.mu.Lock()
			err = q.keepPasted(m.ID, draft, &pastedMark{Launch: m.LaunchID, Engine: "codex"})
			q.mu.Unlock()
			if err != nil {
				t.Fatal(err)
			}
			appendQueueTranscript(t, m.Transcript, queuePromptRecords(draft.Text, "retired", time.Time{}))
			if n, err := s.queue.deliverReady(m.ID, terms); n != 0 || err != nil || q.doc.PastedOut != nil {
				t.Fatalf("old rollout confirmed a new draft: n=%d err=%v", n, err)
			}
			stale, err := s.queue.targetOf(m.ID, terms)
			if err != nil {
				t.Fatal(err)
			}
			rebindQueueScope(t, s, m, "new-thread")
			if action == "switch-again" {
				if n, err := s.queue.deliverReady(m.ID, terms); n != 0 || err != nil {
					t.Fatal(n, err)
				}
				rebindQueueScope(t, s, m, "later-thread")
			}
			appendQueueTranscript(t, providers.RunTranscript(m), queuePromptRecords(draft.Text, "fresh", time.Time{}))
			if action == "enter" {
				q.mu.Lock()
				sent, err := s.queue.enterPasted(q, stale, q.doc.Items[0])
				q.mu.Unlock()
				if !sent || err != nil {
					t.Fatalf("manual send missed the new receipt: sent=%v err=%v", sent, err)
				}
			} else if n, err := s.queue.deliverReady(m.ID, terms); err != nil || (n == 1) != (action == "poll") {
				t.Fatalf("poll after rebind: n=%d err=%v", n, err)
			}
			if q.doc.CodexClear != nil || len(writes) != 2 {
				t.Fatalf("stale clear or repeated input: clear=%v writes=%d", q.doc.CodexClear, len(writes))
			}
			if action == "switch-again" {
				if len(q.doc.Items) != 1 || !q.doc.Items[0].Parked || q.doc.Items[0].Pasted.Session != "new-thread" || q.doc.PastedOut != nil {
					t.Fatal("draft lost its owner after a second rebind")
				}
			} else if out := q.doc.PastedOut; out == nil || out.ID != draft.ID || out.Edited {
				t.Fatalf("missing exact receipt: %+v", out)
			}
		})
	}
}

func TestQueueClearFenceEndsOnNewLaunchOfSameRun(t *testing.T) {
	s, m, terms, writes := queueScopeFixture(t)
	if _, err := s.Deliver(m.ID, "/clear", DeliverOptions{When: "now", Submit: true, User: true}); err != nil {
		t.Fatal(err)
	}
	if len(writes) != 2 || <-writes != string(bracketedPaste("/clear")) || <-writes != "\r" {
		t.Fatal("clear command did not reach the synthetic PTY exactly once")
	}
	var handoffs []string
	s.Native = nativeHandoffFunc(func(_ context.Context, msg NativeMessage) (bool, error) {
		handoffs = append(handoffs, msg.Target.Session)
		return true, nil
	})
	for _, launch := range []string{"fixture-launch-two", "fixture-launch-three"} {
		m.LaunchID = launch
		if err := store.Write(m.ID, "manifest.json", m); err != nil {
			t.Fatal(err)
		}
		info := terms[m.ID]
		info.Agent, _ = json.Marshal(agentMeta{Run: m.ID, Engine: "codex", Launch: launch})
		terms[m.ID] = info
		s.agents = newAgentHub(s)
		s.queue.untext()
		s.queue = newQueueHub(s)
		t.Cleanup(s.queue.untext)
		if _, err := s.Deliver(m.ID, launch, DeliverOptions{When: "now", Submit: true, User: true}); err != nil {
			t.Fatal(err)
		}
	}
	if !slices.Equal(handoffs, []string{m.RootSessionID, m.RootSessionID}) || len(writes) != 0 {
		t.Fatalf("a clear from an earlier launch leaked into the relaunched run: targets=%v PTY=%d", handoffs, len(writes))
	}
}

func TestQueueClearParksPreviouslyInterruptedMessages(t *testing.T) {
	s, m, terms, writes := queueScopeFixture(t)
	q, err := s.queue.get(m.ID)
	if err != nil {
		t.Fatal(err)
	}
	q.mu.Lock()
	q.doc.HeldAt, q.doc.HeldSession = time.Now(), m.RootSessionID
	err = q.appendItem(m.ID, queueItem{ID: "held", Text: "synthetic old interrupted instruction", Submit: true, Created: q.doc.HeldAt.Add(-time.Second)})
	q.mu.Unlock()
	s.queue.release(m.ID, q)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Deliver(m.ID, "/new", DeliverOptions{When: "now", Submit: true, User: true}); err != nil {
		t.Fatal(err)
	}
	if len(writes) != 2 || <-writes != string(bracketedPaste("/new")) || <-writes != "\r" {
		t.Fatal("clear command did not reach the synthetic PTY exactly once")
	}
	if n, err := s.queue.deliverReady(m.ID, terms); n != 0 || err != nil || len(writes) != 0 {
		t.Fatalf("interrupted message reached the cleared composer: n=%d PTY=%d err=%v", n, len(writes), err)
	}
	var recovered runQueue
	if err := recovered.load(m.ID); err != nil || len(recovered.doc.Items) != 1 || !recovered.doc.Items[0].Parked || recovered.doc.Items[0].ID != "held" {
		t.Fatalf("interrupted message was not durably parked: %+v, err=%v", recovered.doc.Items, err)
	}
}

func TestQueueDoesNotDeliverOldScheduledTargetToClearedComposer(t *testing.T) {
	s, m, terms, writes := queueScopeFixture(t)
	const message = "synthetic scheduled message for the original conversation"
	id := "scheduled-original"
	old := managedOrigin(m)
	due := time.Now().Add(time.Hour)
	if _, err := s.Deliver(m.ID, message, DeliverOptions{ID: id, Submit: true, User: true, Source: "ios", NotBefore: due, Target: &old}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Deliver(m.ID, "/new", DeliverOptions{When: "now", Submit: true, User: true}); err != nil {
		t.Fatal(err)
	}
	if len(writes) != 2 || <-writes != string(bracketedPaste("/new")) || <-writes != "\r" {
		t.Fatal("clear command did not reach the synthetic PTY exactly once")
	}
	q, err := s.queue.get(m.ID)
	if err != nil {
		t.Fatal(err)
	}
	q.mu.Lock()
	n, err := s.queue.promoteDue(m.ID, q, due)
	q.mu.Unlock()
	s.queue.release(m.ID, q)
	if n != 1 || err != nil {
		t.Fatalf("scheduled promotion: n=%d err=%v", n, err)
	}
	if n, err := s.queue.deliverReady(m.ID, terms); n != 0 || err != nil || len(writes) != 0 {
		t.Fatalf("original target released to the cleared composer: n=%d PTY writes=%d err=%v", n, len(writes), err)
	}
	rebindQueueScope(t, s, m, "synthetic-rebound")
	if n, err := s.queue.deliverReady(m.ID, terms); n != 0 || err != nil || len(writes) != 0 {
		t.Fatalf("old scheduled item was sent to replacement: n=%d PTY writes=%d err=%v", n, len(writes), err)
	}
	var recovered runQueue
	if err := recovered.load(m.ID); err != nil {
		t.Fatal(err)
	}
	i := indexOf(recovered.doc.Items, id)
	if i < 0 || !recovered.doc.Items[i].Parked || recovered.doc.Items[i].Text != message || *recovered.doc.Items[i].Target != old {
		t.Fatalf("old scheduled body or target was lost: %+v", recovered.doc.Items)
	}
}

func TestQueueKeepsDetachedPasteAndDeliversPendingToNewBinding(t *testing.T) {
	s, m, terms, writes := queueScopeFixture(t)
	target, err := s.queue.targetOf(m.ID, terms)
	if err != nil {
		t.Fatal(err)
	}
	const body = "synthetic draft in the old composer"
	q, err := s.queue.get(m.ID)
	if err != nil {
		t.Fatal(err)
	}
	q.mu.Lock()
	err = q.keepPasted(m.ID, queueItem{ID: "old-draft", Submit: true, Text: body}, pastedMarkOf(target))
	q.mu.Unlock()
	s.queue.release(m.ID, q)
	if err != nil {
		t.Fatal(err)
	}
	const replacement = "synthetic-rebound"
	rebindQueueScope(t, s, m, replacement)
	appendQueueTranscript(t, providers.RunTranscript(m), queuePromptRecords(body, "unrelated-new-turn", time.Time{}))

	var nativeTarget string
	s.Native = nativeHandoffFunc(func(_ context.Context, msg NativeMessage) (bool, error) {
		nativeTarget = msg.Target.Session
		return true, nil
	})
	if _, err := s.Deliver(m.ID, "synthetic pending follow-up", DeliverOptions{ID: "pending", When: "queue", Submit: true, User: true}); err != nil {
		t.Fatal(err)
	}
	if nativeTarget != replacement || len(writes) != 0 {
		t.Fatalf("old draft held the replacement conversation: native target=%q PTY writes=%d", nativeTarget, len(writes))
	}
	var recovered runQueue
	if err := recovered.load(m.ID); err != nil {
		t.Fatal(err)
	}
	i := indexOf(recovered.doc.Items, "old-draft")
	if i < 0 || !recovered.doc.Items[i].Parked || recovered.doc.Items[i].Text != body || recovered.doc.Items[i].Pasted.Session != m.RootSessionID || recovered.doc.PastedOut != nil {
		t.Fatalf("old draft was replayed, consumed or changed: %+v", recovered.doc.Items)
	}
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/queue/old-draft/send", nil)
	r.SetPathValue("run", m.ID)
	s.sendQueue(w, r, "old-draft")
	if w.Code != http.StatusConflict || len(writes) != 0 {
		t.Fatalf("old draft entered a replacement composer: HTTP %d PTY writes=%d", w.Code, len(writes))
	}
}

func TestQueueRebindKeepsUnknownHandoffAndUnboundSchedule(t *testing.T) {
	s, m, terms, writes := queueScopeFixture(t)
	var targets []string
	s.Native = nativeHandoffFunc(func(_ context.Context, msg NativeMessage) (bool, error) {
		targets = append(targets, msg.Target.Session)
		if len(targets) == 1 {
			return false, errors.New("synthetic native acknowledgement lost")
		}
		return true, nil
	})
	const original = "synthetic uncertain native message"
	res, err := s.Deliver(m.ID, original, DeliverOptions{ID: "unknown", Submit: true, User: true, When: "now"})
	if err != nil || res.Item == nil || res.Item.Native == nil || res.Item.Native.State != nativeUnknown {
		t.Fatalf("original native outcome: %+v, err=%v", res, err)
	}
	due := time.Now().Add(time.Hour)
	if _, err := s.Deliver(m.ID, "synthetic run-scoped scheduled message", DeliverOptions{ID: "later", Submit: true, User: true, NotBefore: due}); err != nil {
		t.Fatal(err)
	}
	const replacement = "synthetic-rebound"
	rebindQueueScope(t, s, m, replacement)
	s.queue.untext()
	s.queue = newQueueHub(s)
	t.Cleanup(s.queue.untext)
	q, err := s.queue.get(m.ID)
	if err != nil {
		t.Fatal(err)
	}
	q.mu.Lock()
	n, err := s.queue.promoteDue(m.ID, q, due)
	q.mu.Unlock()
	s.queue.release(m.ID, q)
	if n != 1 || err != nil {
		t.Fatalf("scheduled promotion: n=%d err=%v", n, err)
	}
	if n, err := s.queue.deliverReady(m.ID, terms); n != 0 || err != nil || !slices.Equal(targets, []string{m.RootSessionID}) || len(writes) != 0 {
		t.Fatalf("uncertain handoff lost its FIFO protection: n=%d native targets=%v PTY=%d err=%v", n, targets, len(writes), err)
	}
	var recovered runQueue
	if err := recovered.load(m.ID); err != nil || len(recovered.doc.Items) != 2 || recovered.doc.Items[0].Text != original || recovered.doc.Items[0].Target == nil || recovered.doc.Items[0].Target.Session != m.RootSessionID || recovered.doc.Items[0].Native == nil || recovered.doc.Items[0].Native.State != nativeUnknown || recovered.doc.Items[1].Target != nil {
		t.Fatalf("rebind changed ownership or native acknowledgement: %+v, err=%v", recovered.doc.Items, err)
	}
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodDelete, "/queue/unknown/native", nil)
	r.SetPathValue("run", m.ID)
	r.SetPathValue("id", "unknown")
	s.hideNativeQueueItem(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("hide original uncertain receipt: HTTP %d %s", w.Code, w.Body)
	}
	if n, err := s.queue.deliverReady(m.ID, terms); n != 1 || err != nil || !slices.Equal(targets, []string{m.RootSessionID, replacement}) || len(writes) != 0 {
		t.Fatalf("unbound schedule did not follow the run exactly once: n=%d native targets=%v PTY=%d err=%v", n, targets, len(writes), err)
	}
}

func TestQueueRebindAfterPasteKeepsOriginalBody(t *testing.T) {
	for _, scope := range []string{"session", "run"} {
		t.Run(scope, func(t *testing.T) {
			s, m, terms, writes := queueScopeFixture(t)
			const body = "synthetic text pasted just before the conversation switched"
			item := queueItem{ID: "pasted-before-rebind", Text: body, Submit: true}
			if scope == "session" {
				origin := managedOrigin(m)
				item.Target = &origin
			}
			queueWriteAgentInput = func(_ *Server, _ ptyd.Info, data []byte, _ bool) error {
				writes <- string(data)
				if string(data) != "\r" {
					return store.Write(m.ID, "binding.json", providers.Binding{SessionID: "synthetic-moved"})
				}
				return nil
			}
			q, err := s.queue.get(m.ID)
			if err != nil {
				t.Fatal(err)
			}
			q.mu.Lock()
			err = q.appendItem(m.ID, item)
			q.mu.Unlock()
			s.queue.release(m.ID, q)
			if err != nil {
				t.Fatal(err)
			}
			n, err := s.queue.deliverReady(m.ID, terms)
			var recovered runQueue
			if loadErr := recovered.load(m.ID); loadErr != nil {
				t.Fatal(loadErr)
			}
			if n != 0 || !errors.Is(err, errAgentInputUnknown) || len(writes) != 1 || <-writes != string(bracketedPaste(body)) {
				t.Fatalf("partial write did not retain an uncertain receipt: n=%d PTY writes=%d persisted items=%d err=%v", n, len(writes), len(recovered.doc.Items), err)
			}
			if len(recovered.doc.Items) != 1 || recovered.doc.Items[0].Text != body || recovered.doc.Items[0].DeliveryUnknown == "" || !reflect.DeepEqual(recovered.doc.Items[0].Target, item.Target) {
				t.Fatalf("original partial input was lost: %+v", recovered.doc.Items)
			}
		})
	}
}
