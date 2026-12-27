package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/paths"
	"loom/internal/ptyd"
)

// The caller releases the reference when the test no longer needs the live queue.
func mustRunQueue(t *testing.T, h *queueHub, run string) *runQueue {
	t.Helper()
	q, err := h.get(run)
	if err != nil {
		t.Fatal(err)
	}
	return q
}

func loadSavedQueue(t *testing.T, run string) *runQueue {
	t.Helper()
	var q runQueue
	if err := q.load(run); err != nil {
		t.Fatal(err)
	}
	return &q
}

func reloadQueueHub(t *testing.T, s *Server) {
	t.Helper()
	s.queue.untext()
	s.queue = newQueueHub(s)
	t.Cleanup(s.queue.untext)
}

func stubQueueTerminals(t *testing.T, terms map[string]ptyd.Info) {
	t.Helper()
	old := queueAgentTerminals
	queueAgentTerminals = func(*Server) (map[string]ptyd.Info, error) { return terms, nil }
	t.Cleanup(func() { queueAgentTerminals = old })
}

func queueScopeFixture(t *testing.T) (*Server, model.Manifest, map[string]ptyd.Info, chan string) {
	t.Helper()
	s, m, info := openingQueueFixture(t)
	info.WS = m.WorkspaceID
	terms := map[string]ptyd.Info{m.ID: info}
	stubQueueTerminals(t, terms)
	stubScreen(t, ptyd.Screen{Lines: []string{"› ", "", "  ? for shortcuts"}, CursorX: 2}, nil)
	writes := make(chan string, 12)
	writeInput := queueWriteAgentInput
	queueWriteAgentInput = func(_ *Server, _ context.Context, _ ptyd.Info, data []byte, _ bool, check func() error) error {
		if err := check(); err != nil {
			return markNotSent(err)
		}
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

func sendQueueClear(t *testing.T, s *Server, run, command string, writes <-chan string) {
	t.Helper()
	if _, err := s.Deliver(run, command, DeliverOptions{When: "now", Submit: true, User: true}); err != nil {
		t.Fatal(err)
	}
	if len(writes) != 2 || <-writes != string(bracketedPaste(command)) || <-writes != "\r" {
		t.Fatal("clear command did not reach the synthetic PTY exactly once")
	}
}

func promoteScheduledItem(t *testing.T, h *queueHub, run string, due time.Time) {
	t.Helper()
	q := mustRunQueue(t, h, run)
	q.mu.Lock()
	n, err := h.promoteDue(run, q, due)
	q.mu.Unlock()
	h.release(run, q)
	if n != 1 || err != nil {
		t.Fatalf("scheduled promotion: n=%d err=%v", n, err)
	}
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
				reloadQueueHub(t, s)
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
			q := mustRunQueue(t, s.queue, m.ID)
			defer s.queue.release(m.ID, q)
			draft := queueItem{ID: "fresh", Text: "same", Submit: true}
			q.mu.Lock()
			err := q.keepPasted(m.ID, draft, &pastedMark{Launch: m.LaunchID, Engine: "codex"})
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
				sent, _, err := s.queue.enterPasted(context.Background(), q, stale, q.doc.Items[0])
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
	sendQueueClear(t, s, m.ID, "/clear", writes)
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
		reloadQueueHub(t, s)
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
	q := mustRunQueue(t, s.queue, m.ID)
	q.mu.Lock()
	q.doc.HeldAt, q.doc.HeldSession = time.Now(), m.RootSessionID
	err := q.appendItem(m.ID, queueItem{ID: "held", Text: "synthetic old interrupted instruction", Submit: true, Created: q.doc.HeldAt.Add(-time.Second)})
	q.mu.Unlock()
	s.queue.release(m.ID, q)
	if err != nil {
		t.Fatal(err)
	}
	sendQueueClear(t, s, m.ID, "/new", writes)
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
	sendQueueClear(t, s, m.ID, "/new", writes)
	promoteScheduledItem(t, s.queue, m.ID, due)
	if n, err := s.queue.deliverReady(m.ID, terms); n != 0 || err != nil || len(writes) != 0 {
		t.Fatalf("original target released to the cleared composer: n=%d PTY writes=%d err=%v", n, len(writes), err)
	}
	rebindQueueScope(t, s, m, "synthetic-rebound")
	if n, err := s.queue.deliverReady(m.ID, terms); n != 0 || err != nil || len(writes) != 0 {
		t.Fatalf("old scheduled item was sent to replacement: n=%d PTY writes=%d err=%v", n, len(writes), err)
	}
	recovered := loadSavedQueue(t, m.ID)
	i := indexOf(recovered.doc.Items, id)
	if i < 0 || !recovered.doc.Items[i].Parked || recovered.doc.Items[i].Text != message || *recovered.doc.Items[i].Target != old {
		t.Fatalf("old scheduled body or target was lost: %+v", recovered.doc.Items)
	}
}

func rebindQueueHome(t *testing.T, s *Server, m *model.Manifest, change string) string {
	t.Helper()
	home := filepath.Join(t.TempDir(), "codex")
	rel, err := filepath.Rel(m.NativeHome, m.Transcript)
	if err != nil {
		t.Fatal(err)
	}
	b := providers.Binding{SessionID: m.RootSessionID, Transcript: filepath.Join(home, rel)}
	if change == "copy" {
		data, err := os.ReadFile(m.Transcript)
		if err != nil {
			t.Fatal(err)
		}
		write(t, b.Transcript, string(data))
		// A binding in another home is usable only once that home was
		// recorded for the launch. Retain the original manifest transcript.
		m.NativeHome = home
		if err := store.Write(m.ID, "manifest.json", m); err != nil {
			t.Fatal(err)
		}
	} else if err := os.Symlink(m.NativeHome, home); err != nil {
		t.Fatal(err)
	}
	if err := store.Write(m.ID, "binding.json", b); err != nil {
		t.Fatal(err)
	}
	s.agents.refreshRev(m.ID)
	return home
}

func TestQueueClearFenceKeepsOnlyTheClearedHome(t *testing.T) {
	s, m, _, writes := queueScopeFixture(t)
	original := managedOrigin(m)
	if _, err := s.Deliver(m.ID, "/clear", DeliverOptions{When: "now", Submit: true, User: true, Target: &original}); err != nil {
		t.Fatal(err)
	}
	if len(writes) != 2 || <-writes != string(bracketedPaste("/clear")) || <-writes != "\r" {
		t.Fatal("missing clear command")
	}
	s.queue.untext()
	s.queue = newQueueHub(s)
	t.Cleanup(s.queue.untext)
	if err := store.Write(m.ID, "binding.json", providers.Binding{SessionID: m.RootSessionID}); err != nil {
		t.Fatal(err)
	}
	if !s.codexSessionCleared(m.ID, m.RootSessionID, m.LaunchID) {
		t.Fatal("a missing rollout released the old thread")
	}
	rebindQueueHome(t, s, &m, "alias")
	if !s.codexSessionCleared(m.ID, m.RootSessionID, m.LaunchID) {
		t.Fatal("an alias of the cleared thread lost its fence on reload")
	}
	home := rebindQueueHome(t, s, &m, "copy")
	var delivered string
	s.Native = nativeHandoffFunc(func(_ context.Context, msg NativeMessage) (bool, error) {
		delivered = msg.Home
		return true, nil
	})
	origin := managedOrigin(m)
	if _, err := s.Deliver(m.ID, "new home", DeliverOptions{When: "now", Submit: true, User: true, Target: &origin}); err != nil || !paths.SameDir(delivered, home) || len(writes) != 0 {
		t.Fatalf("another home inherited the old clear: native=%q PTY=%d err=%v", delivered, len(writes), err)
	}
	var recovered runQueue
	if err := recovered.load(m.ID); err != nil || recovered.doc.CodexClear != nil {
		t.Fatalf("stale clear after recovery: %+v, %v", recovered.doc.CodexClear, err)
	}
}

func TestQueueScheduledTargetKeepsNativeHome(t *testing.T) {
	for _, change := range []string{"copy", "alias"} {
		t.Run(change, func(t *testing.T) {
			s, m, terms, writes := queueScopeFixture(t)
			due := time.Now().Add(time.Hour)
			origin := managedOrigin(m)
			const message = "scheduled for the original home"
			res, err := s.Deliver(m.ID, message, DeliverOptions{ID: "old", Submit: true, Source: "ios", User: true, Target: &origin, NotBefore: due})
			if err != nil {
				t.Fatal(err)
			}
			if data, err := json.Marshal(res); err != nil || bytes.Contains(data, []byte(m.NativeHome)) {
				t.Fatalf("private home in delivery response: %s, %v", data, err)
			}
			home := rebindQueueHome(t, s, &m, change)
			s.queue.untext()
			s.queue = newQueueHub(s)
			t.Cleanup(s.queue.untext)
			var handoffs []NativeMessage
			s.Native = nativeHandoffFunc(func(_ context.Context, msg NativeMessage) (bool, error) {
				handoffs = append(handoffs, msg)
				return true, nil
			})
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
			if _, err := s.queue.deliverReady(m.ID, terms); err != nil || len(writes) != 0 {
				t.Fatalf("unexpected fallback: PTY=%d err=%v", len(writes), err)
			}
			want := message
			if change == "copy" {
				var recovered runQueue
				if err := recovered.load(m.ID); err != nil || len(recovered.doc.Items) != 1 || !recovered.doc.Items[0].detached() || recovered.doc.Items[0].Text != message {
					t.Fatalf("old scheduled message was not parked: %+v, %v", recovered.doc.Items, err)
				}
				want = "for the new home"
				if _, err := s.Deliver(m.ID, want, DeliverOptions{ID: "new", Submit: true, When: "now", Target: &origin}); err != nil {
					t.Fatal(err)
				}
			}
			if len(handoffs) != 1 || handoffs[0].Text != want || !paths.SameDir(handoffs[0].Home, home) || len(writes) != 0 {
				t.Fatalf("wrong handoff: %+v PTY=%d", handoffs, len(writes))
			}
			if change == "alias" {
				// The receipt must still identify the accepted home after the
				// profile changes its directory alias.
				var active runQueue
				if err := active.load(m.ID); err != nil {
					t.Fatal(err)
				}
				if held, known := submittedCodexHold(active.doc, target{manifest: m}); !known || !held {
					t.Fatalf("the current alias lost its submission hold: %v, %v", held, known)
				}
				if err := os.Rename(home, home+"-old"); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(t.TempDir(), home); err != nil {
					t.Fatal(err)
				}
				var saved runQueue
				if err := saved.load(m.ID); err != nil || len(saved.doc.Items) != 1 || saved.doc.Items[0].Native == nil || !paths.SameDir(saved.doc.Items[0].Native.home, m.NativeHome) {
					t.Fatalf("native receipt followed a replaced alias: %+v, %v", saved.doc.Items, err)
				}
				for _, cursor := range []*queueInput{saved.doc.Items[0].Native.input, saved.doc.SubmittedInput} {
					if cursor == nil || !paths.SameDir(cursor.Path, m.Transcript) {
						t.Fatalf("receipt cursor left the accepted rollout: %+v", cursor)
					}
				}
				if held, known := submittedCodexHold(saved.doc, target{manifest: m}); !known || held {
					t.Fatalf("the replaced alias inherited the submission hold: %v, %v", held, known)
				}
			}
		})
	}
}

func TestQueueLegacyNativeEchoRequiresOriginalHome(t *testing.T) {
	home := t.TempDir()
	origin := terminalAgentIdentity{Run: "old", Engine: "codex", Session: "one"}
	var q runQueue
	q.doc.Items = []queueItem{{Text: "same text", Target: &origin, Native: &nativeHandoff{State: nativeAccepted, home: home}}}
	composer := target{session: origin.Session}
	rollout := func(dir string) pastedMark {
		return pastedMark{Engine: origin.Engine, Path: filepath.Join(dir, "sessions", "rollout-one.jsonl")}
	}
	other := t.TempDir()
	if len(q.nativeInputs(composer, rollout(home))) != 1 || len(q.nativeInputs(composer, rollout(other))) != 0 {
		t.Fatal("a pre-cursor handoff must suppress echoes only in the original home")
	}

	// The previous release saved the raw rollout path, including aliases.
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(home, alias); err != nil {
		t.Fatal(err)
	}
	item := q.doc.Items[0]
	item.Native.input = &queueInput{Path: rollout(alias).Path, Key: queuePromptKey(item.Text)}
	check := func(dir string, wantSeen bool, previous ...int64) {
		t.Helper()
		mark := rollout(dir)
		seen, _, _, err := scanCodexPasted(&mark, item.Text, q.earlierInputs(composer, mark))
		if err != nil || seen != wantSeen {
			t.Errorf("paste in %s: seen=%v, err=%v", dir, seen, err)
		}
		in := q.submissionInput("new", queueInputAt("", mark.Path, item.Text))
		if in == nil || !slices.Equal(in.Previous, previous) {
			t.Errorf("submission in %s: %+v, want previous %v", dir, in, previous)
		}
	}
	for _, dir := range []string{home, other} {
		write(t, rollout(dir).Path, queuePromptRecords(item.Text, "old-turn", time.Time{}))
	}
	check(home, false, 0)
	check(other, true)
	expired := sessionQueueDoc{Hidden: []sessionQueueItem{queueSessionItem(item)}}
	expired.expireHidden(time.Now())
	// A changed alias must not move the old receipt to the copy.
	if err := os.Rename(alias, alias+"-old"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other, alias); err != nil {
		t.Fatal(err)
	}
	check(other, true)
	q.retainQueueAttempt(item, true, "")
	q.doc.Items = nil
	check(other, true)
	q.hidden, q.doc.inputs = nil, expired.Inputs
	check(other, true)
	check(home, false, 0)
}

func TestQueueKeepsDetachedPasteAndDeliversPendingToNewBinding(t *testing.T) {
	s, m, terms, writes := queueScopeFixture(t)
	target, err := s.queue.targetOf(m.ID, terms)
	if err != nil {
		t.Fatal(err)
	}
	const body = "synthetic draft in the old composer"
	q := mustRunQueue(t, s.queue, m.ID)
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
	recovered := loadSavedQueue(t, m.ID)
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
	reloadQueueHub(t, s)
	promoteScheduledItem(t, s.queue, m.ID, due)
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

func TestQueueReadAfterCLIExit(t *testing.T) {
	s, m, _, writes := queueScopeFixture(t)
	now := time.Now()
	if err := store.Write(m.ID, "runtime.json", model.Runtime{LaunchID: m.LaunchID, Exited: &now}); err != nil {
		t.Fatal(err)
	}
	q := mustRunQueue(t, s.queue, m.ID)
	defer s.queue.release(m.ID, q)
	appendQueueItem(t, q, m.ID, queueItem{ID: "pending", Text: "later", Submit: true})
	mux := http.NewServeMux()
	s.registerQueue(mux)
	for _, suffix := range []string{"", "/pending"} {
		w := boundaryRequest(mux, "GET", "/api/agents/"+m.ID+"/queue"+suffix, nil, "")
		var v struct{ Ended bool }
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &v) != nil || !v.Ended || len(writes) != 0 {
			t.Fatalf("exited CLI, live PTY: %s %d %s", suffix, w.Code, w.Body)
		}
	}
}

func TestQueueRecheckDuringHandshake(t *testing.T) {
	for _, stage := range []string{"resume", "before-paste", "before-enter", "dialog", "image-dialog", "partial-image"} {
		t.Run(stage, func(t *testing.T) {
			s, m, _, writes := queueScopeFixture(t)
			s.ctx = t.Context()
			send := queueWriteAgentInput
			queueWriteAgentInput = func(s *Server, ctx context.Context, info ptyd.Info, data []byte, user bool, check func() error) error {
				switch {
				case stage == "resume":
					stubScreen(t, ptyd.Screen{Lines: []string{"› user edit", "", "  ? for shortcuts"}, CursorX: 11}, nil)
				case stage == "partial-image" && len(writes) == 1:
					return ptyd.ErrUnavailable
				case stage == "dialog" && string(data) == "\r", stage == "image-dialog" && len(writes) == 1:
					stubScreen(t, ptyd.Screen{Lines: []string{"› 1. Yes, proceed (y)", "  2. No (esc)"}}, nil)
				case stage == "before-paste", stage == "before-enter" && string(data) == "\r":
					(&codexAgent{e: &env{t: t}, transcript: m.Transcript}).askSync()
				}
				return send(s, ctx, info, data, user, check)
			}
			if stage == "resume" || stage == "before-paste" {
				if _, err := resumeDeliver(s, m.ID, "continue", true); !isNotSent(err) || len(writes) != 0 {
					t.Fatalf("resume wrote into occupied prompt: err=%v writes=%d", err, len(writes))
				}
				return
			}
			if stage == "image-dialog" {
				s.attempts = newAttemptCache()
				mux := http.NewServeMux()
				s.registerQueue(mux)
				body := map[string]any{"text": "first", "images": []string{"one.png", "two.png"}, "submit": true, "when": "now"}
				w := boundaryRequest(mux, "POST", "/api/agents/"+m.ID+"/queue", body, "image-dialog")
				if w.Code != 409 || !strings.Contains(w.Body.String(), "dialog_enter") || len(writes) != 1 || len(loadSavedQueue(t, m.ID).doc.Items) != 0 {
					t.Fatalf("mid-image dialog: HTTP %d writes=%d body=%s", w.Code, len(writes), w.Body)
				}
				assertNotSent(t, w, false)
				reloadQueueHub(t, s)
				again := boundaryRequest(mux, "POST", "/api/agents/"+m.ID+"/queue", body, "image-dialog")
				if again.Code != 200 || again.Header().Get("X-Loom-Duplicate") != "1" || len(writes) != 1 || <-writes != string(bracketedPaste("one.png ")) {
					t.Fatalf("partial paste replay: HTTP %d writes=%d", again.Code, len(writes))
				}
				return
			}
			opt := DeliverOptions{ID: openingPromptID(m.ID), Submit: true, When: "queue", User: true}
			if stage == "partial-image" {
				opt.Images = []string{"one.png", "two.png"}
			}
			res, err := s.Deliver(m.ID, "first", opt)
			if err != nil || res.Delivered || res.Pasted != (stage == "before-enter") || res.Note == "" || len(writes) != 1 {
				t.Fatalf("wrong paste receipt: delivered=%v pasted=%v note=%q writes=%d err=%v", res.Delivered, res.Pasted, res.Note, len(writes), err)
			}
			if stage == "partial-image" && (res.Item == nil || res.Item.DeliveryUnknown == "" || !slices.Equal(res.Item.Images, opt.Images)) {
				t.Fatalf("partial image lost its original body: %+v", res.Item)
			}
			reloadQueueHub(t, s)
			retry, err := s.Deliver(m.ID, "first", opt)
			if err != nil || retry.Delivered || retry.Note != res.Note || len(writes) != 1 || len(retry.Queue.Sent) != 0 {
				t.Fatalf("paste retried or marked sent: %+v err=%v writes=%d", retry, err, len(writes))
			}
			if stage == "dialog" {
				q := loadSavedQueue(t, m.ID)
				if err := q.beginStart(m.ID, queueItem{Text: "first", Submit: true}); err != nil || len(q.doc.Items) != 0 {
					t.Fatalf("requeued consumed opening: err=%v items=%v", err, q.doc.Items)
				}
			}
		})
	}
}

func TestQueueResumeKeepsPageDraft(t *testing.T) {
	s, m, terms, writes := queueScopeFixture(t)
	dest, err := s.queue.targetOf(m.ID, terms)
	if err != nil {
		t.Fatal(err)
	}
	s.setDebates(&debateHub{subs: map[*debateSub]bool{}})
	clear := pageDraft(t, s, dest.info.ID)
	q := mustRunQueue(t, s.queue, m.ID)
	defer s.queue.release(m.ID, q)
	origin := managedOrigin(m)
	appendQueueItem(t, q, m.ID, queueItem{ID: "held", Text: "feedback", Target: &origin, Source: "approval", Submit: true})
	appendQueueItem(t, q, m.ID, queueItem{ID: "user", Text: "user", Submit: true})
	var calls []string
	s.Native = nativeHandoffFunc(func(_ context.Context, msg NativeMessage) (bool, error) {
		calls = append(calls, msg.Text)
		return true, nil
	})
	q.mu.Lock()
	n, err := s.resumeWithQueue(q, dest)
	q.mu.Unlock()
	if err != nil || n != 1 || !slices.Equal(calls, []string{"user"}) {
		t.Fatalf("resume bypassed page draft: calls=%v n=%d err=%v", calls, n, err)
	}
	clear()
	if n, err := s.queue.deliverReady(m.ID, terms); err != nil || n != 1 || !slices.Equal(calls, []string{"user", "feedback"}) || len(writes) != 0 {
		t.Fatalf("feedback after draft cleared: calls=%v n=%d err=%v", calls, n, err)
	}
}

func TestQueueUnknownBehindPending(t *testing.T) {
	s, m, terms, writes := queueScopeFixture(t)
	q := mustRunQueue(t, s.queue, m.ID)
	defer s.queue.release(m.ID, q)
	appendQueueItem(t, q, m.ID, queueItem{ID: "first", Text: "first", Submit: true})
	calls := 0
	s.Native = nativeHandoffFunc(func(context.Context, NativeMessage) (bool, error) {
		calls++
		return false, errors.New("lost acknowledgement")
	})
	opt := DeliverOptions{ID: "second", Submit: true, When: "now", User: true}
	for range 2 {
		res, err := s.Deliver(m.ID, "second", opt)
		if err != nil || res.Item == nil || res.Item.DeliveryUnknown == "" || res.Note != unknownDeliveryHold(*res.Item) || res.Queue.Hold != res.Note {
			t.Errorf("missing unknown receipt: hold=%q note=%q err=%v", res.Queue.Hold, res.Note, err)
		}
		n, err := s.queue.deliverReady(m.ID, terms)
		if err != nil || n != 0 || calls != 1 || len(writes) != 0 || loadSavedQueue(t, m.ID).doc.Native != nil {
			t.Fatalf("unknown handoff scheduled a retry: n=%d calls=%d err=%v", n, calls, err)
		}
	}
}

func TestQueuePauseAfterUncertainInterrupt(t *testing.T) {
	s, m, terms, writes := queueScopeFixture(t)
	s.attempts = newAttemptCache()
	if res, err := s.Deliver(m.ID, "prior", DeliverOptions{User: true, Submit: true, When: "now"}); err != nil || !res.Delivered || len(writes) != 2 {
		t.Fatalf("prior input: %+v err=%v", res, err)
	}
	<-writes
	<-writes
	(&codexAgent{e: &env{t: t}, transcript: m.Transcript}).working()
	s.agents.refreshRev(m.ID)
	idle, input := currentResumeScreen(), interruptInput
	t.Cleanup(func() { interruptInput = input })
	stubScreen(t, busyScreen, nil)
	keys := 0
	interruptInput = func(*Server, context.Context, ptyd.Info, []byte, func() error) error {
		keys++
		return errAgentInputUnknown
	}
	q := mustRunQueue(t, s.queue, m.ID)
	defer s.queue.release(m.ID, q)
	appendQueueItem(t, q, m.ID, queueItem{ID: "first", Text: "first", Submit: true})
	mux := http.NewServeMux()
	s.registerAgentRoutes(mux)
	for range 2 {
		if w := boundaryRequest(mux, "POST", "/api/agents/"+m.ID+"/interrupt", nil, "same-interrupt"); w.Code < 400 || keys != 1 || !loadSavedQueue(t, m.ID).heldNow() {
			t.Fatalf("lost Esc ack: HTTP %d keys=%d held=%v", w.Code, keys, q.heldNow())
		}
	}
	swapResumeScreen(idle)
	if err := store.AppendAutoInput(m.ID, model.AutoInput{At: q.doc.HeldAt.Add(-time.Second), Text: "continue", Reason: model.AutoErrorResume}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"auto", "prior", "manual"} {
		text := "prior"
		if id == "auto" {
			text = "continue"
		}
		records := queuePromptRecords(text, id, time.Now())
		appendQueueTranscript(t, m.Transcript, strings.Replace(records, `"role":"user"`, `"role":"user","id":"`+id+`"`, 1))
		s.agents.refreshRev(m.ID)
		n, err := s.queue.deliverReady(m.ID, terms)
		if err != nil || loadSavedQueue(t, m.ID).heldNow() != (id != "manual") || id != "manual" && (n != 0 || len(writes) != 0) {
			t.Fatalf("pause after %s: n=%d writes=%d err=%v", id, n, len(writes), err)
		}
	}
}

func TestQueueConfirmAfterEdit(t *testing.T) {
	for _, outcome := range []string{"accepted", "lost-ack"} {
		t.Run(outcome, func(t *testing.T) {
			s, m, info := managedInputFixture(t)
			path := providers.ClaudeTranscriptPath(m.NativeHome, m.CWD, m.RootSessionID)
			write(t, path, "{}\n")
			if err := store.Write(m.ID, "binding.json", providers.Binding{SessionID: m.RootSessionID, Transcript: path}); err != nil {
				t.Fatal(err)
			}
			terms := map[string]ptyd.Info{m.ID: info}
			stubQueueTerminals(t, terms)
			s.attempts = newAttemptCache()
			mux := http.NewServeMux()
			s.registerQueue(mux)
			endpoint := "/api/agents/" + m.ID + "/queue"
			post := func() DeliverResult {
				t.Helper()
				body := map[string]any{"text": "draft", "submit": true, "when": "now"}
				w := boundaryRequest(mux, "POST", endpoint, body, "draft-attempt")
				var r DeliverResult
				if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &r) != nil || r.Item == nil {
					t.Fatalf("attempt: HTTP %d %s", w.Code, w.Body)
				}
				return r
			}
			send := queueWriteAgentInput
			t.Cleanup(func() { queueWriteAgentInput = send })
			var input, box string
			refuseEnter := false
			queueWriteAgentInput = func(_ *Server, _ context.Context, _ ptyd.Info, data []byte, _ bool, check func() error) error {
				rule := strings.Repeat("─", 40)
				stubScreen(t, ptyd.Screen{Lines: []string{rule, "❯ " + box, rule}, CursorX: 2 + len(box), CursorY: 1}, nil)
				if err := check(); err != nil {
					return markNotSent(err)
				}
				if string(data) == "\r" && refuseEnter {
					return markNotSent(ptyd.ErrUnavailable)
				}
				input += string(data)
				if box != "" && outcome == "lost-ack" {
					return errAgentInputUnknown
				}
				return nil
			}
			if r, err := s.Deliver(m.ID, "draft", DeliverOptions{When: "now", User: true, Submit: true}); err != nil || !r.Delivered {
				t.Fatalf("earlier Enter: %+v err=%v", r, err)
			}
			input, refuseEnter = "", true
			draft := post()
			if !draft.Pasted || draft.Delivered || input != string(bracketedPaste("draft")) {
				t.Fatalf("precondition: %+v input=%q", draft, input)
			}

			// The earlier Enter echoes after the draft is pasted. The user
			// edits the box during the handshake of the confirmation request.
			q := loadSavedQueue(t, m.ID)
			q.doc.HeldAt = time.Now().UTC()
			if err := q.save(m.ID); err != nil {
				t.Fatal(err)
			}
			reloadQueueHub(t, s)
			appendQueueTranscript(t, path, userRecord("prior", "draft")+"\n")
			input, box, refuseEnter = "", "draft edited", false
			url := endpoint + "/" + draft.Item.ID + "/send"
			if w := boundaryRequest(mux, "POST", url, nil, ""); w.Code != 409 || input != "" || !loadSavedQueue(t, m.ID).heldNow() {
				t.Fatalf("edited draft acknowledged or submitted: HTTP %d input=%q", w.Code, input)
			}
			box = "draft"
			w := boundaryRequest(mux, "POST", url, nil, "")
			if outcome == "accepted" {
				if w.Code != 200 || input != "\r" || loadSavedQueue(t, m.ID).heldNow() {
					t.Fatalf("manual confirmation: HTTP %d input=%q", w.Code, input)
				}
				return
			}
			if w.Code != 500 || input != "\r" {
				t.Fatalf("lost Enter: HTTP %d input=%q %s", w.Code, input, w.Body)
			}
			input = ""
			reloadQueueHub(t, s)
			s.attempts = newAttemptCache()
			retry := post()
			if retry.Pasted || retry.Delivered || retry.Item.Pasted != nil || retry.Item.DeliveryUnknown == "" || retry.Item.ID != draft.Item.ID {
				t.Errorf("unknown Enter still offers confirmation: pasted=%v item=%+v", retry.Pasted, retry.Item)
			}
			n, err := s.queue.deliverReady(m.ID, terms)
			if w := boundaryRequest(mux, "POST", url, nil, ""); w.Code != 409 || n != 0 || err != nil || len(input) != 0 {
				t.Fatalf("retried unknown Enter: HTTP %d n=%d err=%v input=%q", w.Code, n, err, input)
			}
		})
	}
}

func TestQueueRejectedSendKeepsPause(t *testing.T) {
	s, m, _, writes := queueScopeFixture(t)
	q := mustRunQueue(t, s.queue, m.ID)
	defer s.queue.release(m.ID, q)
	q.doc.HeldAt = time.Now().UTC()
	appendQueueItem(t, q, m.ID, queueItem{ID: "held", Text: "held", Submit: true})
	mux := http.NewServeMux()
	s.registerQueue(mux)
	url := "/api/agents/" + m.ID + "/queue/"
	if _, err := s.Deliver(m.ID, "held", DeliverOptions{ID: "held", User: true, Submit: true}); err != nil || !loadSavedQueue(t, m.ID).heldNow() {
		t.Errorf("duplicate released pause: %v", err)
	}
	if w := boundaryRequest(mux, "POST", url+"missing/send", nil, ""); w.Code != 404 || !loadSavedQueue(t, m.ID).heldNow() {
		t.Errorf("missing item released pause: HTTP %d", w.Code)
	}
	if w := boundaryRequest(mux, "POST", url+"held/send", nil, ""); w.Code != 200 || loadSavedQueue(t, m.ID).heldNow() || len(writes) != 2 {
		t.Fatalf("explicit send: HTTP %d writes=%d", w.Code, len(writes))
	}
}

func TestQueueChecksTranscriptAfterEachHello(t *testing.T) {
	for n, stage := range []string{"first-image", "second-image", "caption", "enter"} {
		t.Run(stage, func(t *testing.T) {
			s, m, _, writes := queueScopeFixture(t)
			s.ctx = t.Context()
			write(t, m.Transcript+".new", readFile(t, m.Transcript))
			send := queueWriteAgentInput
			queueWriteAgentInput = func(s *Server, ctx context.Context, info ptyd.Info, data []byte, user bool, check func() error) error {
				// Replace the file during this handshake, before the input check.
				if len(writes) == n {
					if err := os.Rename(m.Transcript+".new", m.Transcript); err != nil {
						t.Error(err)
						return err
					}
				}
				return send(s, ctx, info, data, user, check)
			}
			res, err := s.Deliver(m.ID, "caption", DeliverOptions{When: "now", Submit: true, User: true, Images: []string{"a.png", "b.png"}})
			doc := loadSavedQueue(t, m.ID).doc
			if len(writes) != n || res.Delivered || len(doc.Sent) != 0 {
				t.Fatalf("writes=%d delivered=%v sent=%v err=%v", len(writes), res.Delivered, doc.Sent, err)
			}
			if n == 0 {
				if !errors.Is(err, errWakeOrigin) || !isNotSent(err) || len(doc.Items) != 0 {
					t.Fatalf("first paste was not refused cleanly: %v %+v", err, doc.Items)
				}
			} else if len(doc.Items) != 1 || doc.Items[0].DeliveryUnknown == "" || doc.Items[0].Text != "caption" || len(doc.Items[0].Images) != 2 {
				t.Fatalf("partial paste lost its receipt: %+v", doc.Items)
			}
		})
	}
}

func TestQueuePastedEchoRequiresOriginalFileAfterReload(t *testing.T) {
	s, m, terms, writes := queueScopeFixture(t)
	send := queueWriteAgentInput
	queueWriteAgentInput = func(s *Server, ctx context.Context, info ptyd.Info, data []byte, user bool, check func() error) error {
		if string(data) == "\r" {
			return markNotSent(errDialog)
		}
		// This identical prompt predates the first byte of the new paste.
		appendQueueTranscript(t, m.Transcript, queuePromptRecords("same", "earlier", time.Time{}))
		return send(s, ctx, info, data, user, check)
	}
	res, err := s.Deliver(m.ID, "same", DeliverOptions{When: "now", Submit: true, User: true})
	if err != nil || !res.Pasted || res.Delivered || len(writes) != 1 || <-writes != string(bracketedPaste("same")) {
		t.Fatalf("expected one unsubmitted paste: %+v err=%v", res, err)
	}
	reloadQueueHub(t, s)
	write(t, m.Transcript+".new", readFile(t, m.Transcript)+queuePromptRecords("same", "other", time.Time{}))
	if err := os.Rename(m.Transcript+".new", m.Transcript); err != nil {
		t.Fatal(err)
	}
	n, err := s.queue.deliverReady(m.ID, terms)
	doc := loadSavedQueue(t, m.ID).doc
	if err != nil || n != 0 || len(writes) != 0 || doc.PastedOut != nil || len(doc.Sent) != 0 || len(doc.Items) != 1 || !doc.Items[0].detached() {
		t.Fatalf("replacement acknowledged the draft: n=%d err=%v doc=%+v", n, err, doc)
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
			send := queueWriteAgentInput
			queueWriteAgentInput = func(s *Server, ctx context.Context, info ptyd.Info, data []byte, user bool, check func() error) error {
				if err := send(s, ctx, info, data, user, check); err != nil {
					return err
				}
				if string(data) != "\r" {
					return store.Write(m.ID, "binding.json", providers.Binding{SessionID: "synthetic-moved"})
				}
				return nil
			}
			q := mustRunQueue(t, s.queue, m.ID)
			q.mu.Lock()
			err := q.appendItem(m.ID, item)
			q.mu.Unlock()
			s.queue.release(m.ID, q)
			if err != nil {
				t.Fatal(err)
			}
			n, err := s.queue.deliverReady(m.ID, terms)
			recovered := loadSavedQueue(t, m.ID)
			if n != 0 || !errors.Is(err, errAgentInputUnknown) || len(writes) != 1 || <-writes != string(bracketedPaste(body)) {
				t.Fatalf("partial write did not retain an uncertain receipt: n=%d PTY writes=%d persisted items=%d err=%v", n, len(writes), len(recovered.doc.Items), err)
			}
			if len(recovered.doc.Items) != 1 || recovered.doc.Items[0].Text != body || recovered.doc.Items[0].DeliveryUnknown == "" || !reflect.DeepEqual(recovered.doc.Items[0].Target, item.Target) {
				t.Fatalf("original partial input was lost: %+v", recovered.doc.Items)
			}
		})
	}
}
