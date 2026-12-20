package server

import (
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

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/debate"
	"loom/internal/usagestats"
)

func switchApprovalSession(t *testing.T, e *env, m model.Manifest, source string) {
	t.Helper()
	sid := "91111111-2222-4333-8444-555555555555"
	path := writeClaudeSession(t, e.home, m.CWD, sid, "unrelated task", "new conversation")
	extra := map[string]any{"source": source, "session_id": sid, "transcript_path": path}
	notificationHook(t, m, "SessionStart", extra)
	notificationHook(t, m, "UserPromptSubmit", extra)
	notificationHook(t, m, "Stop", extra)
	if got := providers.BindExplicit(m).SessionID; got != sid {
		t.Fatalf("native hook did not replace session: %q", got)
	}
	waitCard(t, e, m.WorkspaceID, m.ID, func(c agentCard) bool { return c.State == "done" })
}

func TestManagedApprovalSessionIdentity(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, action := range []string{"approve", "reject"} {
		for _, change := range []string{"clear", "resume", "original"} {
			for _, when := range []string{"before-decision", "after-queue"} {
				if change == "original" && when == "before-decision" {
					continue
				}
				t.Run(action+"/"+change+"/"+when, func(t *testing.T) {
					e := notificationEnvWith(t, Timing{LoadEvery: time.Millisecond, PollEvery: 20 * time.Millisecond, QueueEvery: time.Hour, EnterDelay: time.Millisecond})
					root, _ := e.repos()
					ws := e.workspace(root)
					term, m := notificationAgent(t, e, ws, root)
					notificationHook(t, m, "SessionStart", map[string]any{"source": "startup"})
					notificationHook(t, m, "UserPromptSubmit", nil)
					waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.State == "working" })
					r := agentCLI(t, e, cliCaller{Run: m.ID, Terminal: term.ID, Workspace: ws, Agent: true}, "PUT", "/api/agents/lead-prompt", map[string]any{"text": "fixture operation"})
					if r.Status != http.StatusAccepted {
						t.Fatalf("create approval: %d %s", r.Status, r.Body)
					}
					var receipt struct{ ID string }
					decodeAgentResponse(t, r, &receipt)
					item, err := e.s.approvals.get(receipt.ID)
					if err != nil {
						t.Fatal(err)
					}
					if !item.Origin.Valid() || item.Origin.Session != m.RootSessionID {
						t.Errorf("managed approval did not capture the creating conversation: %+v", item)
					}
					if when == "before-decision" {
						switchApprovalSession(t, e, m, change)
						if pending := e.s.approvals.pending(); len(pending) != 0 {
							t.Fatalf("pending approval survived %s session switch: %+v", change, pending)
						}
						w := e.do("POST", "/api/agent-approvals/"+receipt.ID+"/"+action, nil, e.pageCookie(), origin("http://"+e.host))
						if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "已过期") {
							t.Fatalf("decision after %s session switch must refuse expired approval: %d %s", change, w.Code, w.Body)
						}
						var lp struct{ Text string }
						e.api("GET", "/api/agents/lead-prompt", nil, &lp)
						if lp.Text == "fixture operation" {
							t.Fatalf("expired approval executed stale side effect after %s", change)
						}
						item, err = e.s.approvals.get(receipt.ID)
						if err != nil || item.Status != approvalExpired || item.FinishedAt.IsZero() {
							t.Fatalf("expired approval audit: %+v %v", item, err)
						}
						if len(getQueue(t, e, m.ID).Items) != 0 {
							t.Error("expired approval queued feedback")
						}
						input := filepath.Join(e.home, "input-"+m.ID)
						assertWakeAbsent(t, input, receipt.ID)
						var audit agentApprovalView
						e.api("GET", "/api/agent-approvals/"+receipt.ID, nil, &audit)
						if audit.Status != approvalExpired || audit.ID != receipt.ID {
							t.Fatalf("audit view lost expired status: %+v", audit)
						}
						return
					}
					w := e.do("POST", "/api/agent-approvals/"+receipt.ID+"/"+action, nil, e.pageCookie(), origin("http://"+e.host))
					if w.Code != http.StatusOK {
						t.Fatalf("decision: %d %s", w.Code, w.Body)
					}
					if when == "after-queue" {
						v := getQueue(t, e, m.ID)
						want := 1
						if action == "approve" {
							want = 2
						}
						if len(v.Items) != want {
							t.Fatalf("working original session did not keep feedback queued: %+v", v)
						}
						// Reopen the queue exactly as a daemon restart does.
						q, err := e.s.queue.get(m.ID)
						if err != nil {
							t.Fatal(err)
						}
						q.mu.Lock()
						q.loaded = false
						q.doc = queueDoc{}
						q.mu.Unlock()
						e.s.queue.release(m.ID, q)
						if change == "original" {
							notificationHook(t, m, "Stop", nil)
							waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.State == "done" })
						} else {
							switchApprovalSession(t, e, m, change)
						}
					}
					e.s.queue.deliverAll()
					input := filepath.Join(e.home, "input-"+m.ID)
					if change == "original" {
						waitWakeText(t, input, receipt.ID)
						if action == "approve" {
							notificationHook(t, m, "UserPromptSubmit", nil)
							waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.State == "working" })
							notificationHook(t, m, "Stop", nil)
							waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.State == "done" })
							e.s.queue.deliverAll()
							waitWakeText(t, input, "已执行")
						}
					} else {
						assertWakeAbsent(t, input, receipt.ID)
						item, _ = e.s.approvals.get(receipt.ID)
						if !strings.Contains(item.FeedbackError, "结果不自动回传") {
							t.Errorf("discard reason missing from approval audit: %+v", item)
						}
						if len(getQueue(t, e, m.ID).Items) != 0 {
							t.Error("old automatic feedback was not withdrawn")
						}
						var audit agentApprovalView
						e.api("GET", "/api/agent-approvals/"+receipt.ID, nil, &audit)
						if audit.FeedbackError != item.FeedbackError || audit.ID != receipt.ID {
							t.Fatalf("audit view lost the feedback disposition: %+v", audit)
						}
					}
				})
			}
		}
	}
}

func TestDebateCodexReviewerIdentity(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, change := range []string{"new", "resume", "cached-rebind"} {
		t.Run(change, func(t *testing.T) {
			e := newEnvWith(t, Timing{LoadEvery: time.Millisecond, PollEvery: 20 * time.Millisecond, QueueEvery: time.Hour, EnterDelay: time.Millisecond, DebateGrace: time.Nanosecond})
			fakeAgent(t, e)
			e.s.Native = nil
			svc, err := usagestats.New(usagestats.Options{StateFile: filepath.Join(e.home, "usage-state.json"), ConfigFile: filepath.Join(e.home, "usage-config.json"), Homes: []usagestats.Home{}})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(svc.Close)
			e.s.SessionUsage = svc.UsageOfFiles
			bin := filepath.Dir(e.s.Exe)
			writeExec(t, filepath.Join(bin, "fakecc"), debateFakeCLI)
			writeExec(t, filepath.Join(bin, "fakecodex"), strings.ReplaceAll(debateFakeCLI, "❯", "›"))
			cfg := map[string]any{"profiles": []map[string]string{
				{"name": "Fake CC", "engine": "claude", "command": "fakecc", "native_home": filepath.Join(e.home, ".claude")},
				{"name": "Fake Codex", "engine": "codex", "command": "fakecodex", "native_home": filepath.Join(e.home, ".codex")},
			}}
			b, _ := json.Marshal(cfg)
			write(t, filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom", "config.json"), string(b))
			root, _ := e.repos()
			ws := e.workspace(root)
			_, man, af := e.managedSide(ws, root)
			af.turn("implementation", "done")
			d := e.startDebate(ws, map[string]any{"author": map[string]any{"run": man.ID}, "reviewer": "Fake Codex", "brief": debateBrief})
			e.api("POST", e.debatePath(ws, d.ID)+"/confirm", map[string]any{}, nil)
			h := e.s.debates
			h.step(d.ID)
			cur, _ := h.store.Get(d.ID)
			rf := &debateFake{t: t, inbox: filepath.Join(e.home, "inbox-"+cur.Reviewer.Run)}
			first := rf.waitMessage(1)
			if !strings.Contains(first, d.Marker(1)) {
				t.Fatalf("bootstrap task missing: %q", first)
			}
			const sid = "71111111-2222-4333-8444-555555555555"
			transcript := filepath.Join(e.home, ".codex", "sessions", "2026", "11", "11", "rollout-fixture-"+sid+".jsonl")
			var records strings.Builder
			for _, r := range []map[string]any{
				{"type": "session_meta", "payload": map[string]any{"id": sid, "cwd": root}},
				{"type": "response_item", "payload": map[string]any{"type": "message", "role": "user", "id": "bootstrap-user", "content": []any{map[string]any{"type": "input_text", "text": first}}}},
				{"type": "response_item", "payload": map[string]any{"type": "message", "role": "assistant", "id": "bootstrap-answer", "phase": "final_answer", "content": []any{map[string]any{"type": "output_text", "text": reviewRound}}}},
				{"type": "event_msg", "payload": map[string]any{"type": "task_complete"}},
			} {
				r["timestamp"] = time.Now().UTC().Format(time.RFC3339Nano)
				b, _ := json.Marshal(r)
				fmt.Fprintln(&records, string(b))
			}
			write(t, transcript, records.String())
			if err := store.Write(cur.Reviewer.Run, "binding.json", providers.Binding{SessionID: sid, Transcript: transcript}); err != nil {
				t.Fatal(err)
			}
			if change == "cached-rebind" {
				deadline := time.Now().Add(5 * time.Second)
				for {
					snap, err := h.snap(cur.Reviewer)
					if err != nil {
						t.Fatal(err)
					}
					if snap.Ready && turnOf(snap.Lead, d.Marker(1)) >= 0 {
						break
					}
					if time.Now().After(deadline) {
						t.Fatal("first snapshot never loaded")
					}
					time.Sleep(10 * time.Millisecond)
				}
				_, release := holdWholeLoad(t, cur.Reviewer.Run, 0)
				defer release()
				next := filepath.Join(filepath.Dir(transcript), "rollout-replacement.jsonl")
				write(t, next, strings.ReplaceAll(records.String(), first, "unrelated task"))
				if err := store.Write(cur.Reviewer.Run, "binding.json", providers.Binding{SessionID: "unrelated-session", Transcript: next}); err != nil {
					t.Fatal(err)
				}
				_, ready, _, err := h.reply(context.Background(), cur, *cur.Awaiting(), time.Now())
				if err != nil || ready {
					t.Fatalf("stale snapshot was read as replacement: ready=%v err=%v", ready, err)
				}
				stored, _ := h.store.Get(d.ID)
				if stored.Reviewer.Origin.Valid() {
					t.Fatalf("old cached marker established replacement identity: %+v", stored.Reviewer)
				}
				if err := store.Write(cur.Reviewer.Run, "binding.json", providers.Binding{SessionID: sid, Transcript: transcript}); err != nil {
					t.Fatal(err)
				}
				release()
			}
			deadline := time.Now().Add(5 * time.Second)
			for time.Now().Before(deadline) {
				h.step(d.ID)
				cur, _ = h.store.Get(d.ID)
				if cur.Reviewer.Origin.Valid() {
					break
				}
				time.Sleep(20 * time.Millisecond)
			}
			if !cur.Reviewer.Origin.Valid() || cur.Reviewer.Origin.Session != sid {
				snap, err := h.snap(cur.Reviewer)
				t.Fatalf("first Codex native identity was never persisted: %+v; ready=%v state=%s observed=%+v turns=%+v err=%v held=%s", cur.Reviewer, snap.Ready, snap.State, snap.Origin, snap.Lead.UserTurns, err, h.heldOf(d.ID))
			}
			h.store.Close()
			h.store, _ = debate.Open(h.publish)
			cur, _ = h.store.Get(d.ID)
			if !cur.Reviewer.Origin.Valid() || cur.Reviewer.Origin.Session != sid {
				t.Fatal("reviewer binding did not survive reopen")
			}
			// Complete the first round and queue a return relay while Codex is
			// busy on the user's own turn. This is a real queued relay, not just
			// a snapshot predicate: changing native session must withdraw it.
			h.step(d.ID)
			toAuthor := af.waitMessage(1)
			af.turn(toAuthor, "[F1][接受] 已加锁")
			c := &codexAgent{e: e, run: cur.Reviewer.Run, transcript: transcript}
			c.record("event_msg", map[string]any{"type": "task_started", "turn_id": "user-turn"})
			waitCard(t, e, ws, cur.Reviewer.Run, func(card agentCard) bool { return card.State == "working" })
			deadline = time.Now().Add(5 * time.Second)
			for time.Now().Before(deadline) {
				h.step(d.ID)
				if e.s.queue.count(cur.Reviewer.Run) == 1 {
					break
				}
				time.Sleep(20 * time.Millisecond)
			}
			if e.s.queue.count(cur.Reviewer.Run) != 1 {
				t.Fatalf("return relay never queued: %+v", e.debate(ws, d.ID))
			}
			if err := store.Write(cur.Reviewer.Run, "binding.json", providers.Binding{SessionID: "replacement-" + change}); err != nil {
				t.Fatal(err)
			}
			if _, err := h.snap(cur.Reviewer); err == nil {
				t.Fatal("read side accepted a replacement conversation")
			}
			if why := h.queueHold(target{run: cur.Reviewer.Run, session: "replacement-" + change}, debateQueueID(cur.ID, 1)); why == "" {
				t.Fatal("write side accepted a replacement conversation")
			}
			h.step(d.ID)
			h.step(d.ID)
			cur, _ = h.store.Get(d.ID)
			if cur.Status != debate.StatusInterrupted || e.s.queue.count(cur.Reviewer.Run) != 0 {
				t.Fatalf("replacement session did not interrupt/withdraw relay: status=%s queue=%+v", cur.Status, getQueue(t, e, cur.Reviewer.Run))
			}
			if len(cur.Disputes) == 0 {
				t.Fatal("interruption lost the review audit")
			}
			rf.quiet(1, 150*time.Millisecond)
		})
	}
}

func TestManagedApprovalWithoutNativeIdentity(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, action := range []string{"approve", "reject"} {
		t.Run(action, func(t *testing.T) {
			c := startCodexAgent(t, true, func(timing *Timing) { timing.QueueEvery = time.Hour })
			e := c.e
			dir, _ := store.Dir(c.run)
			if err := os.Remove(filepath.Join(dir, "binding.json")); err != nil {
				t.Fatal(err)
			}
			m, _ := store.Manifest(c.run)
			if managedOrigin(m).Valid() {
				t.Fatal("fixture still has native identity")
			}

			response := agentCLI(t, e, cliCaller{Run: c.run, Workspace: c.ws, Agent: true}, "PUT", "/api/agents/lead-prompt", map[string]any{"text": "no feedback identity"})
			var receipt struct{ ID, Message, FeedbackError string }
			decodeAgentResponse(t, response, &receipt)
			if response.Status != http.StatusAccepted || !strings.Contains(receipt.FeedbackError, "结果不自动回传") || !strings.Contains(receipt.Message, "argo-cli api GET /api/agent-approvals/"+receipt.ID) {
				t.Fatalf("missing native identity blocked approval or omitted query guidance: %d %+v", response.Status, receipt)
			}
			if err := store.Write(c.run, "binding.json", providers.Binding{SessionID: c.thread, Transcript: c.transcript}); err != nil {
				t.Fatal(err)
			}
			w := e.do("POST", "/api/agent-approvals/"+receipt.ID+"/"+action, nil, e.pageCookie(), origin("http://"+e.host))
			if w.Code != http.StatusOK {
				t.Fatalf("decision failed: %d %s", w.Code, w.Body)
			}
			e.s.queue.deliverAll()
			item, err := e.s.approvals.get(receipt.ID)
			if err != nil || item.Origin.Valid() || item.FeedbackError != receipt.FeedbackError || len(getQueue(t, e, c.run).Items) != 0 {
				t.Fatalf("missing origin rebound later: %+v %v", item, err)
			}
			for _, path := range []string{c.queueLog, c.ptyLog} {
				b, err := os.ReadFile(path)
				if err != nil && !errors.Is(err, os.ErrNotExist) {
					t.Fatal(err)
				}
				if strings.Contains(string(b), receipt.ID) {
					t.Fatalf("unbound approval reached a later conversation: %q", b)
				}
			}
		})
	}
}

func TestManagedApprovalIdentityBeforeEnter(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, action := range []string{"approve", "reject"} {
		t.Run(action, func(t *testing.T) {
			e := notificationEnvWith(t, Timing{LoadEvery: time.Millisecond, PollEvery: 20 * time.Millisecond, QueueEvery: time.Hour, KnownEnterDelay: 500 * time.Millisecond})
			root, _ := e.repos()
			ws := e.workspace(root)
			_, m := notificationAgent(t, e, ws, root)
			notificationHook(t, m, "SessionStart", map[string]any{"source": "startup"})
			notificationHook(t, m, "UserPromptSubmit", nil)
			waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.State == "working" })
			r := agentCLI(t, e, cliCaller{Run: m.ID, Workspace: ws, Agent: true}, "PUT", "/api/agents/lead-prompt", map[string]any{"text": "original operation"})
			var receipt struct{ ID string }
			decodeAgentResponse(t, r, &receipt)
			w := e.do("POST", "/api/agent-approvals/"+receipt.ID+"/"+action, nil, e.pageCookie(), origin("http://"+e.host))
			if w.Code != http.StatusOK {
				t.Fatalf("decision failed: %d %s", w.Code, w.Body)
			}
			notificationHook(t, m, "Stop", nil)
			waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.State == "done" })
			done := make(chan struct{})
			go func() { e.s.queue.deliverAll(); close(done) }()
			input := filepath.Join(e.home, "input-"+m.ID)
			waitWakeText(t, input, receipt.ID)
			// A native hook/binding can change independently of the submit mutex.
			// Rebind exactly after paste: only the paste may exist, never Enter.
			if err := store.Write(m.ID, "binding.json", providers.Binding{SessionID: "replacement-before-enter"}); err != nil {
				t.Fatal(err)
			}
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("delivery did not finish")
			}
			b, err := os.ReadFile(input)
			if err != nil || strings.Contains(string(b), "\r") || strings.Contains(string(b), "\n") {
				t.Fatalf("replacement conversation got Enter: %q %v", b, err)
			}
			e.s.queue.deliverAll()
			item, _ := e.s.approvals.get(receipt.ID)
			if !strings.Contains(item.FeedbackError, "结果不自动回传") || len(getQueue(t, e, m.ID).Items) != 0 {
				t.Fatalf("post-paste discard lost audit/queue state: %+v", item)
			}
		})
	}
}

// The managed self-wake CLI uses the ordinary queue endpoint with notBefore.
// Its scheduled input must carry the same identity as approval feedback.
func TestManagedWakeSessionIdentity(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, change := range []string{"clear", "resume", "original"} {
		t.Run(change, func(t *testing.T) {
			e := notificationEnvWith(t, Timing{LoadEvery: time.Millisecond, PollEvery: 20 * time.Millisecond, QueueEvery: time.Hour})
			root, _ := e.repos()
			ws := e.workspace(root)
			_, m := notificationAgent(t, e, ws, root)
			notificationHook(t, m, "SessionStart", map[string]any{"source": "startup"})
			notificationHook(t, m, "UserPromptSubmit", nil)
			waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.State == "working" })
			r := agentCLI(t, e, cliCaller{Run: m.ID, Workspace: ws, Agent: true}, "POST", "/api/agents/"+m.ID+"/queue", map[string]any{"text": "original self-wake", "source": "wake", "submit": true, "notBefore": time.Now().Add(time.Hour)})
			if r.Status != http.StatusOK {
				t.Fatalf("schedule self-wake: %d %s", r.Status, r.Body)
			}
			q, err := e.s.queue.get(m.ID)
			if err != nil {
				t.Fatal(err)
			}
			q.mu.Lock()
			if err := q.load(m.ID); err != nil {
				t.Fatal(err)
			}
			if len(q.later) != 1 || q.later[0].Target == nil || q.later[0].Target.Session != m.RootSessionID {
				t.Errorf("self-wake lost creation identity: %+v", q.later)
			}
			if n, err := e.s.queue.promoteDue(m.ID, q, time.Now().Add(2*time.Hour)); err != nil || n != 1 {
				t.Fatalf("due self-wake: %d %v", n, err)
			}
			q.mu.Unlock()
			e.s.queue.release(m.ID, q)
			if change == "original" {
				notificationHook(t, m, "Stop", nil)
				waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.State == "done" })
			} else {
				switchApprovalSession(t, e, m, change)
			}
			e.s.queue.deliverAll()
			input := filepath.Join(e.home, "input-"+m.ID)
			if change == "original" {
				waitWakeText(t, input, "original self-wake")
			} else {
				assertWakeAbsent(t, input, "original self-wake")
				v := getQueue(t, e, m.ID)
				if len(v.Items) != 0 || !strings.Contains(v.Notice, "会话") {
					t.Fatalf("old self-wake was not visibly discarded: %+v", v)
				}
			}
		})
	}
}

// Native identity is a delivery constraint, not permission to store a message.
// A missing identity at enqueue time must stay missing across recovery: a
// later session must never claim the scheduled text.
func TestManagedWakeWithoutNativeIdentity(t *testing.T) {
	if isolate(t) {
		return
	}
	c := startCodexAgent(t, true, func(timing *Timing) { timing.QueueEvery = time.Hour })
	e := c.e
	dir, _ := store.Dir(c.run)
	if err := os.Remove(filepath.Join(dir, "binding.json")); err != nil {
		t.Fatal(err)
	}
	r := agentCLI(t, e, cliCaller{Run: c.run, Workspace: c.ws, Agent: true}, "POST", "/api/agents/"+c.run+"/queue", map[string]any{"text": "scheduled before native identity", "source": "wake", "submit": true, "notBefore": time.Now().Add(time.Hour)})
	if r.Status != http.StatusOK {
		t.Fatalf("native identity must not reject enqueue: %d %s", r.Status, r.Body)
	}
	if v := getQueue(t, e, c.run); len(v.Later) != 1 {
		t.Fatalf("accepted message missing from schedule: %+v", v)
	}
	// A later established session exists by the time the message becomes due.
	if err := store.Write(c.run, "binding.json", providers.Binding{SessionID: c.thread, Transcript: c.transcript}); err != nil {
		t.Fatal(err)
	}
	c.done()
	c.waitState("done")
	q, err := e.s.queue.get(c.run)
	if err != nil {
		t.Fatal(err)
	}
	q.mu.Lock()
	// Reopen from disk before promotion, as recovery after a restart does.
	if err := q.load(c.run); err != nil {
		t.Fatal(err)
	}
	if n, err := e.s.queue.promoteDue(c.run, q, time.Now().Add(2*time.Hour)); err != nil || n != 1 {
		t.Fatalf("due message: %d %v", n, err)
	}
	q.mu.Unlock()
	e.s.queue.release(c.run, q)
	e.s.queue.deliverAll()
	v := getQueue(t, e, c.run)
	if len(v.Items) != 0 || len(v.Later) != 0 || !strings.Contains(v.Notice, "原 Agent 会话") || !strings.Contains(v.Notice, "无法确认") {
		t.Fatalf("unbound message was not visibly discarded at delivery: %+v", v)
	}
	e.s.queue.deliverAll() // a discarded item must not be retried into the new session
	if calls := c.nativeCalls(); len(calls) != 0 {
		t.Fatalf("later native session received unbound input: %q", calls)
	}
	if b, err := os.ReadFile(c.ptyLog); err != nil || len(b) != 0 {
		t.Fatalf("later PTY received unbound input: %q %v", b, err)
	}
	q, err = e.s.queue.get(c.run)
	if err != nil {
		t.Fatal(err)
	}
	q.mu.Lock()
	if err := q.load(c.run); err != nil {
		t.Fatal(err)
	}
	if len(q.doc.Items)+len(q.later) != 0 || q.doc.Notice != v.Notice {
		t.Fatalf("recovery lost discard disposition: %+v %+v", q.doc, q.later)
	}
	q.mu.Unlock()
	e.s.queue.release(c.run, q)
}
