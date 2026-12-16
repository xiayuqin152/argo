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
	t.Run("session", func(t *testing.T) { checkMobileDraftRebind(t, false) })
	t.Run("same-id-other-home", func(t *testing.T) { checkMobileDraftRebind(t, true) })
}

func checkMobileDraftRebind(t *testing.T, changeHome bool) {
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
	replacement := providers.Binding{SessionID: "replacement-session"}
	if changeHome {
		replacement.SessionID = m.RootSessionID
		replacement.Transcript = providers.ClaudeTranscriptPath(t.TempDir(), m.CWD, m.RootSessionID)
		write(t, replacement.Transcript, "{}\n")
		// The phone draft must keep its source even after a daemon reload.
		q, err := e.s.queue.get(m.ID)
		if err != nil {
			t.Fatal(err)
		}
		q.mu.Lock()
		q.loaded = false
		q.mu.Unlock()
		e.s.queue.release(m.ID, q)
	}
	oldScreen := resumeScreen
	t.Cleanup(func() { resumeScreen = oldScreen })
	var switched sync.Once
	resumeScreen = func(*Server, string) (ptyd.Screen, error) {
		// Change the native binding during the automatic resume's idle check,
		// after the phone message was accepted for the original conversation.
		switched.Do(func() {
			if err := store.Write(m.ID, "binding.json", replacement); err != nil {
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
	// A human draft is recoverable, unlike obsolete automatic feedback.
	view := getQueue(t, e, m.ID)
	if len(view.Items) != 1 || !view.Items[0].detached() || view.Items[0].Text != "old conversation only" || view.Hold != detachedQueueHold {
		t.Fatalf("original phone draft lost or left sendable: %+v", view)
	}
	url := "/api/agents/" + m.ID + "/queue"
	var flushed DeliverResult
	e.api(http.MethodPost, url+"/flush", nil, &flushed)
	if flushed.Delivered || len(flushed.Queue.Items) != 1 || !flushed.Queue.Items[0].detached() {
		t.Fatalf("flush consumed a draft from another session: %+v", flushed)
	}
	if input, err := os.ReadFile(filepath.Join(e.home, "input-"+m.ID)); err != nil || len(input) != 0 {
		t.Fatalf("flush sent input to a replacement: %q, %v", input, err)
	}
	if changeHome {
		// Bulk withdrawal uses the confirmed IDs even if another draft
		// arrived under the same native ID after the user opened the list.
		e.api(http.MethodPost, url, map[string]any{
			"text": "new home only", "submit": true, "source": "ios", "when": "queue", "target": managedOrigin(m),
		}, nil)
		e.api(http.MethodDelete, url, map[string]any{"ids": []string{view.Items[0].ID}}, nil)
		if after := getQueue(t, e, m.ID); len(after.Items) != 1 || after.Items[0].Text != "new home only" || after.Items[0].detached() {
			t.Fatalf("bulk withdrawal crossed homes: %+v", after)
		}
		return
	}
	e.api(http.MethodDelete, url+"/"+view.Items[0].ID, nil, nil)
	if after := getQueue(t, e, m.ID); len(after.Items) != 0 || after.Hold != "" || after.Notice == detachedQueueHold {
		t.Fatalf("explicit withdrawal did not remove the original draft: %+v", after)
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

// Paste-only items with an identity target (paste-image, dropped files:
// submit=false) append into the user's active terminal draft instead of
// being held back by draftHold, both on direct delivery and on an explicit
// 「立即发送」 from the queue dialog. Dialogs still hold them back.
func TestPasteImageAppendsIntoTerminalDraft(t *testing.T) {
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

	draft := ptyd.Screen{Lines: []string{"", "❯ 先修复下这个吧"}, CursorX: 18, CursorY: 1}
	stubScreen(t, draft, nil)

	const imgPath = "/tmp/uploads/paste-20261130-163448.png "
	var direct DeliverResult
	e.api(http.MethodPost, "/api/agents/"+m.ID+"/queue", map[string]any{
		"text": imgPath, "submit": false, "source": "paste-image", "when": "auto", "target": managedOrigin(m),
	}, &direct)
	if !direct.Delivered || len(direct.Queue.Items) != 0 {
		t.Fatalf("paste-image into active draft must deliver directly: %+v", direct)
	}
	want := ps + imgPath + pe
	waitNotificationInput(t, e, m.ID, want)

	// While a permission dialog is waiting, paste-image still queues safely.
	notificationHook(t, m, "PermissionRequest", map[string]any{"tool_name": "Bash", "tool_input": map[string]any{"command": "make"}})
	waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.State == state.Waiting })
	const secondPath = "/tmp/uploads/paste-second.png "
	var queued DeliverResult
	e.api(http.MethodPost, "/api/agents/"+m.ID+"/queue", map[string]any{
		"text": secondPath, "submit": false, "source": "paste-image", "when": "auto", "target": managedOrigin(m),
	}, &queued)
	if queued.Delivered || queued.Item == nil {
		t.Fatalf("paste-image during waiting dialog must queue: %+v", queued)
	}

	// Once the dialog finishes, clicking 「立即发送」 on the queued paste-only
	// item still appends into the user's draft rather than failing with 409.
	notificationHook(t, m, "Stop", nil)
	waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.State == state.Done })
	var sent DeliverResult
	e.api(http.MethodPost, "/api/agents/"+m.ID+"/queue/"+queued.Item.ID+"/send", nil, &sent)
	if !sent.Delivered || len(sent.Queue.Items) != 0 {
		t.Fatalf("explicit send of queued paste-image into draft failed: %+v", sent)
	}
	waitNotificationInput(t, e, m.ID, want+ps+secondPath+pe)
}

func TestMobileDeliveryPasteOnlyNotHeldByDraftHold(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnvWith(t, Timing{LoadEvery: time.Millisecond, PollEvery: time.Hour, QueueEvery: time.Hour, EnterDelay: time.Millisecond})
	root, _ := e.repos()
	ws := e.workspace(root)
	_, m := notificationAgent(t, e, ws, root)

	// Hold the run in waiting so both items enqueue first.
	notificationHook(t, m, "PermissionRequest", map[string]any{"tool_name": "Bash", "tool_input": map[string]any{"command": "ls"}})
	waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.State == state.Waiting })

	draft := ptyd.Screen{Lines: []string{"", "❯ unfinished draft"}, CursorX: 18, CursorY: 1}
	stubScreen(t, draft, nil)

	const imgPath = "/tmp/uploads/queued-paste.png "
	var pasteQueued DeliverResult
	e.api(http.MethodPost, "/api/agents/"+m.ID+"/queue", map[string]any{
		"text": imgPath, "submit": false, "source": "paste-image", "when": "auto", "target": managedOrigin(m),
	}, &pasteQueued)
	if pasteQueued.Delivered || pasteQueued.Item == nil {
		t.Fatalf("paste-image during permission dialog should queue: %+v", pasteQueued)
	}
	var submitQueued DeliverResult
	e.api(http.MethodPost, "/api/agents/"+m.ID+"/queue", map[string]any{
		"text": "queued submit message", "submit": true, "source": "ios", "when": "auto", "target": managedOrigin(m),
	}, &submitQueued)
	if submitQueued.Delivered || submitQueued.Item == nil {
		t.Fatalf("submit message during permission dialog should queue: %+v", submitQueued)
	}

	// Dialog clears while terminal still has a draft.
	notificationHook(t, m, "Stop", nil)
	waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.State == state.Done })

	// Queue view must NOT report draftHold when head is submit=false.
	q := getQueue(t, e, m.ID)
	if strings.Contains(q.Hold, "还没发出") {
		t.Fatalf("queue view held submit=false head with draftHold: %+v", q)
	}

	// deliverAll delivers the submit=false paste-image item immediately,
	// while keeping the following submit=true item held by draftHold.
	e.s.queue.deliverAll()
	waitNotificationInput(t, e, m.ID, ps+imgPath+pe)

	q = getQueue(t, e, m.ID)
	if len(q.Items) != 1 || q.Items[0].ID != submitQueued.Item.ID || !strings.Contains(q.Hold, "还没发出") {
		t.Fatalf("submit=true item should remain held by draftHold: %+v", q)
	}
}

func TestMobileDeliveryPasteAttachmentDirectInErrorAndBehindQueuedSubmit(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnvWith(t, Timing{LoadEvery: time.Millisecond, PollEvery: time.Hour, QueueEvery: time.Hour, EnterDelay: time.Millisecond})
	root, _ := e.repos()
	ws := e.workspace(root)
	_, m := notificationAgent(t, e, ws, root)

	// Put run in Working with a queued Submit:true follow-up message.
	notificationHook(t, m, "UserPromptSubmit", nil)
	waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.State == state.Working })

	var followUp DeliverResult
	e.api(http.MethodPost, "/api/agents/"+m.ID+"/queue", map[string]any{
		"text": "follow up task", "submit": true, "source": "composer", "when": "auto",
	}, &followUp)
	if followUp.Delivered || followUp.Item == nil {
		t.Fatalf("expected follow-up to queue while working: %+v", followUp)
	}

	// paste-image (submit=false) must deliver directly even with the queued follow-up.
	const img1 = "/tmp/uploads/direct-behind-submit.png "
	var pasted DeliverResult
	e.api(http.MethodPost, "/api/agents/"+m.ID+"/queue", map[string]any{
		"text": img1, "submit": false, "source": "paste-image", "when": "auto",
	}, &pasted)
	if !pasted.Delivered || len(pasted.Queue.Items) != 1 || pasted.Queue.Items[0].ID != followUp.Item.ID {
		t.Fatalf("paste-image should deliver directly past queued submit: %+v", pasted)
	}
	waitNotificationInput(t, e, m.ID, ps+img1+pe)

	// In Error state, drop (submit=false) must also deliver directly.
	notificationHook(t, m, "StopFailure", map[string]any{"error": "rate_limit", "error_details": "429"})
	waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.State == state.Error })
	const img2 = "/tmp/uploads/direct-in-error.png "
	var dropped DeliverResult
	e.api(http.MethodPost, "/api/agents/"+m.ID+"/queue", map[string]any{
		"text": img2, "submit": false, "source": "drop", "when": "auto",
	}, &dropped)
	if !dropped.Delivered {
		t.Fatalf("drop in Error state should deliver directly: %+v", dropped)
	}
	waitNotificationInput(t, e, m.ID, ps+img1+pe+ps+img2+pe)
}
