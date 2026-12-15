package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"testing"
	"time"

	"loom/internal/agent/store"
	"loom/internal/ptyd"
)

func appendQueueTranscript(t *testing.T, path, lines string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.WriteString(lines)
	if closeErr := f.Close(); err != nil || closeErr != nil {
		t.Fatalf("append transcript: %v, close: %v", err, closeErr)
	}
}

func queuePromptRecords(text, turn string, at time.Time) string {
	stamp := ""
	if !at.IsZero() {
		stamp = fmt.Sprintf(`"timestamp":%q,`, at.Format(time.RFC3339Nano))
	}
	return fmt.Sprintf(`{%s"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":%q}]}}`+"\n"+
		`{%s"type":"event_msg","payload":{"type":"item_completed","turn_id":%q,"item":{"id":%q,"type":"UserMessage","content":[{"type":"text","text":%q}]}}}`+"\n", stamp, text, stamp, turn, "prompt-"+turn, text)
}

func TestPastedReceiptIgnoresEarlierNativeHandoff(t *testing.T) {
	const draft = "pasted draft"
	for _, tc := range []struct {
		name, native, box, manual string
		hidden                    bool
	}{
		{"same-text-draft-visible", draft, draft, draft, false},
		{"different-text-draft-cleared", "earlier native text", "", "edited by the user", false},
		{"hidden-handoff-draft-cleared", "hidden native text", "", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, m, info := openingQueueFixture(t)
			terms := map[string]ptyd.Info{m.ID: info}
			q, err := s.queue.get(m.ID)
			if err != nil {
				t.Fatal(err)
			}
			defer s.queue.release(m.ID, q)
			s.Native = nativeHandoffFunc(func(context.Context, NativeMessage) (bool, error) { return true, nil })
			target, err := s.queue.targetOf(m.ID, terms)
			if err != nil {
				t.Fatal(err)
			}
			q.mu.Lock()
			handled, _, err := s.queue.nativeDeliver(m.ID, q, target, queueItem{ID: "native", Text: tc.native, Submit: true})
			if err == nil && handled {
				if tc.hidden {
					q.retainQueueAttempt(q.doc.Items[0], false, "")
					q.doc.Items = nil
				}
				q.doc.Items = append(q.doc.Items,
					queueItem{ID: "draft", Text: draft, Submit: true, Pasted: pastedMarkOf(target)},
					queueItem{ID: "tail", Text: "fresh queued message", Submit: true})
				err = q.save(m.ID)
			}
			q.mu.Unlock()
			if err != nil || !handled {
				t.Fatalf("prepare accepted handoff: handled=%v %v", handled, err)
			}
			stubScreen(t, ptyd.Screen{Lines: []string{"› " + tc.box, "", "  ? for shortcuts"}, CursorX: 2 + len(tc.box)}, nil)
			appendQueueTranscript(t, m.Transcript, queuePromptRecords(tc.native, "earlier-native-turn", time.Time{}))
			n, err := s.queue.deliverReady(m.ID, terms)
			var saved runQueue
			if loadErr := saved.load(m.ID); loadErr != nil {
				t.Fatal(loadErr)
			}
			if n != 0 || err != nil || slices.Contains(saved.doc.Sent, "draft") || saved.doc.PastedOut != nil {
				t.Fatalf("prior native input confirmed the draft: delivered=%d err=%v sent=%v pastedOut=%+v", n, err, saved.doc.Sent, saved.doc.PastedOut)
			}
			if tc.hidden {
				if len(saved.hidden) != 1 || saved.hidden[0].Item.Text != "" || saved.hidden[0].NativeInput == nil {
					t.Fatal("hidden receipt must retain only its correlation, not its text")
				}
				previous := queueAgentTerminals
				queueAgentTerminals = func(*Server) (map[string]ptyd.Info, error) { return terms, nil }
				t.Cleanup(func() { queueAgentTerminals = previous })
				w := httptest.NewRecorder()
				r := httptest.NewRequest(http.MethodDelete, "/api/agents/fixture/queue/draft", nil)
				r.SetPathValue("run", m.ID)
				r.SetPathValue("id", "draft")
				s.deleteQueueItem(w, r)
				if w.Code != http.StatusOK || indexOf(q.doc.Items, "draft") >= 0 || slices.Contains(q.doc.Sent, "draft") {
					t.Fatalf("cancel cleared draft: HTTP %d items=%+v sent=%v", w.Code, q.doc.Items, q.doc.Sent)
				}
				return
			}
			stubScreen(t, ptyd.Screen{Lines: []string{"› ", "", "  ? for shortcuts"}, CursorX: 2}, nil)
			appendQueueTranscript(t, m.Transcript, queuePromptRecords(tc.manual, "manual-turn", time.Time{}))
			if n, err := s.queue.deliverReady(m.ID, terms); err != nil || n != 1 {
				t.Fatalf("manual submission was lost: delivered=%d err=%v", n, err)
			}
			if out := q.doc.PastedOut; out == nil || out.ID != "draft" || out.Edited != (tc.manual != draft) {
				t.Fatalf("manual submission receipt: %+v", out)
			}
		})
	}
}

func TestQueueKeepsMessageWhenTerminalLaunchIsStale(t *testing.T) {
	s, m, info := openingQueueFixture(t)
	current := info.Agent
	info.Agent, _ = json.Marshal(agentMeta{Run: m.ID, Engine: "codex", Launch: "old-launch"})
	q, err := s.queue.get(m.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer s.queue.release(m.ID, q)
	q.mu.Lock()
	err = q.appendItem(m.ID, queueItem{ID: "next", Text: "next message", Submit: true})
	q.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	s.Native = nativeHandoffFunc(func(context.Context, NativeMessage) (bool, error) {
		calls++
		return true, nil
	})
	if n, err := s.queue.deliverReady(m.ID, map[string]ptyd.Info{m.ID: info}); n != 0 || calls != 0 {
		t.Fatalf("stale launch authorized delivery: n=%d calls=%d err=%v", n, calls, err)
	}
	info.Agent = current
	if n, err := s.queue.deliverReady(m.ID, map[string]ptyd.Info{m.ID: info}); n != 1 || calls != 1 || err != nil {
		t.Fatalf("current launch lost the queued message: n=%d calls=%d err=%v", n, calls, err)
	}
}

func TestQueueNativeRechecksLaunchBeforeHandoff(t *testing.T) {
	s, m, info := openingQueueFixture(t)
	target, err := s.queue.targetOf(m.ID, map[string]ptyd.Info{m.ID: info})
	if err != nil {
		t.Fatal(err)
	}
	m.LaunchID = "replacement-launch"
	if err := store.Write(m.ID, "manifest.json", m); err != nil {
		t.Fatal(err)
	}
	q, err := s.queue.get(m.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer s.queue.release(m.ID, q)
	s.Native = nativeHandoffFunc(func(context.Context, NativeMessage) (bool, error) {
		t.Error("launch changed after target selection: native handoff reached the replacement")
		return true, nil
	})
	q.mu.Lock()
	handled, _, err := s.queue.nativeDeliver(m.ID, q, target, queueItem{ID: "next", Text: "next message", Submit: true})
	q.mu.Unlock()
	if handled || err == nil {
		t.Fatalf("stale native handoff result: handled=%v err=%v", handled, err)
	}
}

func TestQueueSeesCompletionBeforeNativeAck(t *testing.T) {
	s, m, info := openingQueueFixture(t)
	terms := map[string]ptyd.Info{m.ID: info}
	const text = "fast queue message"
	const turn = "fast-turn"
	var finishedAt time.Time
	s.Native = nativeHandoffFunc(func(context.Context, NativeMessage) (bool, error) {
		finishedAt = time.Now().UTC()
		start := fmt.Sprintf(`{"timestamp":%q,"type":"event_msg","payload":{"type":"task_started","turn_id":%q}}`+"\n", finishedAt.Format(time.RFC3339Nano), turn)
		complete := fmt.Sprintf(`{"timestamp":%q,"type":"event_msg","payload":{"type":"task_complete","turn_id":%q}}`+"\n", finishedAt.Format(time.RFC3339Nano), turn)
		appendQueueTranscript(t, m.Transcript, start+queuePromptRecords(text, turn, finishedAt)+complete)
		return true, nil
	})
	q, err := s.queue.get(m.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer s.queue.release(m.ID, q)
	q.mu.Lock()
	err = q.appendItem(m.ID, queueItem{ID: "fast", Text: text, Submit: true})
	q.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if n, err := s.queue.deliverReady(m.ID, terms); n != 1 || err != nil {
		t.Fatalf("send: n=%d err=%v", n, err)
	}
	s.agents.refreshRev(m.ID)
	target, err := s.queue.targetOf(m.ID, terms)
	if err != nil || !target.evidenceAt.Equal(finishedAt) {
		t.Fatalf("expected the production observer to record completion at %s: view=%+v evidence=%s err=%v", finishedAt, target.view, target.evidenceAt, err)
	}
	q.mu.Lock()
	hold := autoHold(target, q.doc, time.Now())
	q.mu.Unlock()
	if hold != "" {
		t.Fatalf("turn completed before ack but the next message stayed held: %s", hold)
	}
}

func TestQueueSubmitMatchesOwnTurnWithoutPreciseTimestamps(t *testing.T) {
	for _, tc := range []struct {
		name string
		at   time.Time
	}{
		{"timestamp-missing", time.Time{}},
		{"same-second", time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, m, _ := openingQueueFixture(t)
			const text = "first queued turn"
			in := queueInputOf(m, text)
			if in == nil {
				t.Fatal("missing transcript cursor")
			}
			in.Previous = []int64{in.Offset}
			record := func(kind, turn string) string {
				stamp := ""
				if !tc.at.IsZero() {
					stamp = fmt.Sprintf(`"timestamp":%q,`, tc.at.Format(time.RFC3339Nano))
				}
				return fmt.Sprintf(`{%s"type":"event_msg","payload":{"type":%q,"turn_id":%q}}`+"\n", stamp, kind, turn)
			}
			appendQueueTranscript(t, m.Transcript, record("task_started", "previous")+queuePromptRecords(text, "previous", tc.at)+record("task_complete", "previous"))
			if in.codexSubmitEnded() {
				t.Fatal("the earlier write of the same text released the next message")
			}
			appendQueueTranscript(t, m.Transcript, record("task_started", "mine")+queuePromptRecords(text, "mine", tc.at)+record("task_complete", "previous"))
			if in.codexSubmitEnded() {
				t.Fatal("a completion from another turn released the queued message")
			}
			appendQueueTranscript(t, m.Transcript, record("task_complete", "mine"))
			if !in.codexSubmitEnded() {
				t.Fatal("matching completion was lost")
			}
		})
	}
}

func TestQueueLegacyCodexCompletion(t *testing.T) {
	const mine = `{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"查看附件"}]}}` + "\n"
	const other = `{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"另一个问题"}]}}` + "\n"
	const start = `{"type":"event_msg","payload":{"type":"task_started","turn_id":"t"}}` + "\n"
	const end = `{"type":"event_msg","payload":{"type":"task_complete"}}` + "\n"
	const taggedEnd = `{"type":"event_msg","payload":{"type":"task_complete","turn_id":"t"}}` + "\n"
	for _, tc := range []struct {
		name, records  string
		previous, want bool
	}{
		{"untagged", mine + end, false, true},
		{"other prompt", other + end, false, false},
		{"new prompt before end", mine + other + end, false, false},
		{"cross turn", mine + start + end, false, false},
		{"tagged end", mine + taggedEnd, false, false},
		{"untagged end of tagged turn", start + mine + end, false, false},
		{"same text from previous write", mine + end, true, false},
		{"repeat", mine + end + mine + end, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, m, _ := openingQueueFixture(t)
			in := queueInputOf(m, "查看附件")
			if tc.previous {
				in.Previous = []int64{in.Offset}
			}
			appendQueueTranscript(t, m.Transcript, tc.records)
			if got := in.codexSubmitEnded(); got != tc.want {
				t.Fatalf("settled=%v, want %v", got, tc.want)
			}
		})
	}
}
