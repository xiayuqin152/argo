package server

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"loom/internal/agent/providers"
	"loom/internal/agent/state"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
)

// iOS sends the native identity read from /chat with every ordinary message.
// An upstream-error resume must deliver that queued message without taking
// the run mutex a second time through the queue's identity check.
func TestMobileQueuedMessageAutoResume(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnvWith(t, Timing{LoadEvery: time.Millisecond, PollEvery: time.Hour, QueueEvery: time.Hour, EnterDelay: time.Millisecond})
	root, _ := e.repos()
	ws := e.workspace(root)
	_, m := notificationAgent(t, e, ws, root)
	notificationHook(t, m, "UserPromptSubmit", nil)
	notificationHook(t, m, "StopFailure", map[string]any{"error": "rate_limit"})
	card := waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.State == state.Error })
	origin := managedOrigin(m)
	var queued DeliverResult
	e.api(http.MethodPost, "/api/agents/"+m.ID+"/queue", map[string]any{
		"text": "mobile instruction", "submit": true, "source": "ios", "when": "auto", "target": origin,
	}, &queued)
	if queued.Delivered || queued.Item == nil {
		t.Fatalf("message while errored: %+v", queued)
	}
	stubScreen(t, idleScreen, nil)
	var result resumeResult
	e.api(http.MethodPost, "/api/agents/"+m.ID+"/resume", map[string]any{"auto": true, "error": card.ErrorAt}, &result)
	if !result.Sent || result.Reason != "queued" {
		t.Fatalf("resume with native-bound message: %+v", result)
	}
	want := ps + "mobile instruction" + pe + "\r"
	waitNotificationInput(t, e, m.ID, want)
	if q := getQueue(t, e, m.ID); len(q.Items) != 0 {
		t.Fatalf("queue after resume: %+v", q)
	}
	e.api(http.MethodPost, "/api/agents/"+m.ID+"/resume", map[string]any{"auto": true, "error": card.ErrorAt}, &result)
	if result.Sent || result.Reason != "duplicate" {
		t.Fatalf("repeated resume: %+v", result)
	}
	waitNotificationInput(t, e, m.ID, want)
}

func TestMobileQueuedMessageResumeRejectsChangedSession(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnvWith(t, Timing{LoadEvery: time.Millisecond, PollEvery: time.Hour, QueueEvery: time.Hour, EnterDelay: time.Millisecond})
	root, _ := e.repos()
	ws := e.workspace(root)
	_, m := notificationAgent(t, e, ws, root)
	notificationHook(t, m, "UserPromptSubmit", nil)
	notificationHook(t, m, "StopFailure", map[string]any{"error": "rate_limit"})
	card := waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.State == state.Error })
	e.api(http.MethodPost, "/api/agents/"+m.ID+"/queue", map[string]any{
		"text": "old conversation only", "submit": true, "source": "ios", "when": "auto", "target": managedOrigin(m),
	}, nil)
	oldScreen := resumeScreen
	t.Cleanup(func() { resumeScreen = oldScreen })
	var switched sync.Once
	resumeScreen = func(*Server, string) (ptyd.Screen, error) {
		// Change the native binding during the automatic resume's idle check,
		// after the phone message was accepted for the original conversation.
		switched.Do(func() {
			if err := store.Write(m.ID, "binding.json", providers.Binding{SessionID: "replacement-session"}); err != nil {
				t.Fatal(err)
			}
		})
		return idleScreen, nil
	}
	var result resumeResult
	e.api(http.MethodPost, "/api/agents/"+m.ID+"/resume", map[string]any{"auto": true, "error": card.ErrorAt}, &result)
	if result.Sent || result.Reason != "failed" || !strings.Contains(result.Message, errWakeOrigin.Error()) {
		t.Fatalf("resume accepted obsolete target: %+v", result)
	}
	if input, err := os.ReadFile(filepath.Join(e.home, "input-"+m.ID)); err != nil || len(input) != 0 {
		t.Fatalf("replacement session received input: %q, %v", input, err)
	}
	e.s.queue.deliverAll()
	if q := getQueue(t, e, m.ID); len(q.Items) != 0 || q.Notice == "" {
		t.Fatalf("obsolete message not withdrawn: %+v", q)
	}
}

// A phone send must not append to and submit a draft left in the computer's
// CLI. Keep the message queued until the original input box is empty.
func TestMobileSendPreservesTerminalDraft(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnvWith(t, Timing{LoadEvery: time.Millisecond, PollEvery: time.Hour, QueueEvery: time.Hour, EnterDelay: time.Millisecond})
	root, _ := e.repos()
	ws := e.workspace(root)
	_, m := notificationAgent(t, e, ws, root)
	notificationHook(t, m, "UserPromptSubmit", nil)
	notificationHook(t, m, "Stop", nil)
	waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.State == state.Done })
	stubScreen(t, ptyd.Screen{Lines: []string{"", "❯ unfinished draft"}, CursorX: 18, CursorY: 1}, nil)
	var result DeliverResult
	e.api(http.MethodPost, "/api/agents/"+m.ID+"/queue", map[string]any{
		"text": "phone message", "submit": true, "source": "ios", "when": "auto", "target": managedOrigin(m),
	}, &result)
	if result.Delivered || result.Item == nil || !strings.Contains(result.Queue.Hold, "还没发出") {
		t.Fatalf("phone send must wait for terminal draft: %+v", result)
	}
	path := filepath.Join(e.home, "input-"+m.ID)
	if input, err := os.ReadFile(path); err != nil || len(input) != 0 {
		t.Fatalf("terminal draft received input: %q, %v", input, err)
	}
	stubScreen(t, idleScreen, nil)
	e.s.queue.deliverAll()
	waitNotificationInput(t, e, m.ID, ps+"phone message"+pe+"\r")
	if q := getQueue(t, e, m.ID); len(q.Items) != 0 {
		t.Fatalf("queue after draft cleared: %+v", q)
	}
}
