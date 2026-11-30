package server

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/store"
)

// Use the same presence messages as open pages, without retaining draft text.
func pageDraft(t *testing.T, s *Server, terminal string) func() {
	t.Helper()
	h := s.debates
	sub := &debateSub{hub: h, sink: discardDebateSink{}}
	h.mu.Lock()
	h.subs[sub] = true
	h.mu.Unlock()
	t.Cleanup(sub.Close)
	raw, _ := json.Marshal(map[string]any{"drafts": []string{terminal}})
	sub.Inbound(raw)
	return func() { sub.Inbound(json.RawMessage(`{"drafts":[]}`)) }
}

func TestQueueAutomaticPageDraft(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, source := range []string{"approval", "wake", "automation"} {
		t.Run(source, func(t *testing.T) {
			e := notificationEnvWith(t, Timing{LoadEvery: time.Millisecond, PollEvery: 20 * time.Millisecond, QueueEvery: time.Hour, EnterDelay: time.Millisecond})
			root, _ := e.repos()
			ws := e.workspace(root)
			term, m := notificationAgent(t, e, ws, root)
			notificationHook(t, m, "SessionStart", map[string]any{"source": "startup"})
			notificationHook(t, m, "UserPromptSubmit", nil)
			notificationHook(t, m, "Stop", nil)
			waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.State == "done" })
			stubScreen(t, idleScreen, nil)
			clear := pageDraft(t, e.s, term.ID)
			origin := managedOrigin(m)
			opt := DeliverOptions{Submit: true, When: "auto", Source: source, Target: &origin}
			if source == "automation" {
				opt.Target = nil
			}
			if _, err := e.s.Deliver(m.ID, "automatic feedback", opt); err != nil {
				t.Fatal(err)
			}
			e.s.queue.deliverAll()
			q := getQueue(t, e, m.ID)
			if len(q.Items) != 1 || !strings.Contains(q.Hold, "页面输入框") {
				t.Fatalf("draft must hold feedback: %+v", q)
			}
			log := filepath.Join(e.home, "input-"+m.ID)
			assertWakeAbsent(t, log, "automatic feedback")
			if _, err := e.s.Deliver(m.ID, "user message", DeliverOptions{Submit: true, When: "queue", Source: "composer", User: true}); err != nil {
				t.Fatal(err)
			}
			waitWakeText(t, log, "user message")
			assertWakeAbsent(t, log, "automatic feedback")
			notificationHook(t, m, "UserPromptSubmit", nil)
			waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.State == "working" })
			notificationHook(t, m, "Stop", nil)
			waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.State == "done" })
			clear()
			e.s.queue.deliverAll()
			waitWakeText(t, log, "automatic feedback")
		})
	}
}

func TestQueueNativePageDraft(t *testing.T) {
	if isolate(t) {
		return
	}
	c := startCodexAgent(t, true, func(timing *Timing) { timing.QueueEvery = time.Hour })
	c.working()
	c.waitState("working")
	info, err := c.e.s.agentTerminal(c.run)
	if err != nil {
		t.Fatal(err)
	}
	clear := pageDraft(t, c.e.s, info.ID)
	m, err := store.Manifest(c.run)
	if err != nil {
		t.Fatal(err)
	}
	origin := managedOrigin(m)
	if _, err := c.e.s.Deliver(c.run, "native feedback", DeliverOptions{Submit: true, When: "queue", Source: "approval", Target: &origin}); err != nil {
		t.Fatal(err)
	}
	c.e.s.queue.deliverAll()
	if calls := c.nativeCalls(); len(calls) != 0 {
		t.Fatalf("native queue bypassed page draft: %v", calls)
	}
	clear()
	c.e.s.queue.deliverAll()
	c.waitNative("native feedback")
}

func TestTerminalWakePageDraft(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, engine := range []string{"claude", "codex"} {
		t.Run(engine, func(t *testing.T) {
			e := newEnvWith(t, Timing{QueueEvery: time.Hour, PollEvery: time.Hour, KnownEnterDelay: time.Millisecond})
			root, _ := e.repos()
			term, log := wakeTerminal(t, e, e.workspace(root), root, engine)
			at := time.Now().Add(time.Hour)
			if _, err := e.s.wakes.add(term.ID, wakeOrigin(t, e, term.ID), "wake feedback", "wake", at); err != nil {
				t.Fatal(err)
			}
			clear := pageDraft(t, e.s, term.ID)
			e.s.wakes.deliverDue(at)
			if got := e.s.wakes.list(term.ID)[0]; got.Status != "pending" {
				t.Fatalf("wake should wait: %+v", got)
			}
			assertWakeAbsent(t, log, "wake feedback")
			clear()
			e.s.wakes.deliverDue(at.Add(time.Second))
			waitWakeText(t, log, "wake feedback")
		})
	}
}

// A user-initiated queued paste-image item carries Target for session-binding
// safety, not because it is automatic feedback. A page composer draft must NOT
// hold it back (while still holding automatic approval/wake feedback).
func TestQueuePasteImageNotHeldByPageDraft(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnvWith(t, Timing{LoadEvery: time.Millisecond, PollEvery: 20 * time.Millisecond, QueueEvery: time.Hour, EnterDelay: time.Millisecond})
	root, _ := e.repos()
	ws := e.workspace(root)
	term, m := notificationAgent(t, e, ws, root)
	notificationHook(t, m, "SessionStart", map[string]any{"source": "startup"})
	notificationHook(t, m, "UserPromptSubmit", nil)
	notificationHook(t, m, "Stop", nil)
	waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.State == "done" })
	stubScreen(t, idleScreen, nil)

	clear := pageDraft(t, e.s, term.ID)
	defer clear()
	origin := managedOrigin(m)

	// Enqueue an approval item first (held by page draft), then a queued paste-image
	// item with Target != nil. automaticPageHold must skip the approval item and
	// deliver the user's paste-image item immediately despite the page draft.
	if _, err := e.s.Deliver(m.ID, "approval feedback", DeliverOptions{Submit: true, When: "queue", Source: "approval", Target: &origin}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.Deliver(m.ID, "/tmp/uploads/queued.png ", DeliverOptions{Submit: false, When: "queue", Source: "paste-image", User: true, Target: &origin}); err != nil {
		t.Fatal(err)
	}
	e.s.queue.deliverAll()

	log := filepath.Join(e.home, "input-"+m.ID)
	waitWakeText(t, log, "/tmp/uploads/queued.png ")
	assertWakeAbsent(t, log, "approval feedback")

	q := getQueue(t, e, m.ID)
	if len(q.Items) != 1 || q.Items[0].Source != "approval" || !strings.Contains(q.Hold, "页面输入框") {
		t.Fatalf("only approval should remain held by page draft: %+v", q)
	}
}

// Agent-scheduled queue items with Target != nil and empty (or "cli") source
// must still be held by an active page draft, while user messages can bypass
// them and go first.
func TestQueueAgentScheduledEmptySourceHeldByPageDraft(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, source := range []string{"", "cli"} {
		name := source
		if name == "" {
			name = "empty"
		}
		t.Run(name, func(t *testing.T) {
			e := notificationEnvWith(t, Timing{LoadEvery: time.Millisecond, PollEvery: 20 * time.Millisecond, QueueEvery: time.Hour, EnterDelay: time.Millisecond})
			root, _ := e.repos()
			ws := e.workspace(root)
			term, m := notificationAgent(t, e, ws, root)
			notificationHook(t, m, "SessionStart", map[string]any{"source": "startup"})
			notificationHook(t, m, "UserPromptSubmit", nil)
			notificationHook(t, m, "Stop", nil)
			waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.State == "done" })
			stubScreen(t, idleScreen, nil)

			clear := pageDraft(t, e.s, term.ID)
			origin := managedOrigin(m)
			if _, err := e.s.Deliver(m.ID, "scheduled follow-up", DeliverOptions{Submit: true, When: "auto", Source: source, Target: &origin}); err != nil {
				t.Fatal(err)
			}
			e.s.queue.deliverAll()
			q := getQueue(t, e, m.ID)
			if len(q.Items) != 1 || !strings.Contains(q.Hold, "页面输入框") {
				t.Fatalf("draft must hold agent-scheduled item (source=%q): %+v", source, q)
			}
			log := filepath.Join(e.home, "input-"+m.ID)
			assertWakeAbsent(t, log, "scheduled follow-up")

			// A user-initiated bound item (e.g. ios/chat) is not held by page draft.
			if _, err := e.s.Deliver(m.ID, "user mobile message", DeliverOptions{Submit: true, When: "queue", Source: "ios", User: true, Target: &origin}); err != nil {
				t.Fatal(err)
			}
			waitWakeText(t, log, "user mobile message")
			assertWakeAbsent(t, log, "scheduled follow-up")

			notificationHook(t, m, "UserPromptSubmit", nil)
			waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.State == "working" })
			notificationHook(t, m, "Stop", nil)
			waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.State == "done" })

			clear()
			e.s.queue.deliverAll()
			waitWakeText(t, log, "scheduled follow-up")
		})
	}
}
