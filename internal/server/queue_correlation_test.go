package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/providers"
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

func queueTurnRecord(kind, turn string) string {
	return fmt.Sprintf(`{"type":"event_msg","payload":{"type":%q,"turn_id":%q}}`+"\n", kind, turn)
}

func TestPastedReceiptIgnoresEarlierNativeHandoff(t *testing.T) {
	const draft = "pasted draft"
	for _, tc := range []struct {
		name, native, box, manual string
		hidden, preCursor         bool
	}{
		{"same-text-draft-visible", draft, draft, draft, false, false},
		{"different-text-draft-cleared", "earlier native text", "", "edited by the user", false, false},
		{"hidden-handoff-draft-cleared", "hidden native text", "", "", true, false},
		{"native-without-cursor", draft, "", draft, false, true},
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
				if tc.preCursor {
					q.doc.Items[0].Native.input = nil
				}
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
			abort := record("turn_aborted", "next")
			appendQueueTranscript(t, m.Transcript, record("task_started", "next")+strings.TrimSuffix(abort, "\n"))
			if in.codexSubmitEnded() {
				t.Fatal("released while the next turn was active")
			}
			appendQueueTranscript(t, m.Transcript, "\n")
			if !in.codexSubmitEnded() {
				t.Fatal("missed the rest of a partially written abort")
			}
		})
	}
}

func TestCodexSteersConsumeEachResponseOnce(t *testing.T) {
	s, m, _ := openingQueueFixture(t)
	q, err := s.queue.get(m.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer s.queue.release(m.ID, q)
	start, _ := transcriptEOF(m.Transcript)
	for i, text := range []string{"same", "other", "same", "same", ""} {
		q.doc.Steers = append(q.doc.Steers, steerMark{
			ID: fmt.Sprint(i), Text: text, Engine: "codex", Path: m.Transcript, Offset: start, At: time.Now(),
		})
	}
	check := func(want ...int) {
		t.Helper()
		s.queue.seeSteers(m.ID, nil)
		var got []int
		for i, mark := range q.doc.Steers {
			if mark.Seen {
				got = append(got, i)
			}
		}
		if !slices.Equal(got, want) {
			t.Fatalf("seen steers = %v, want %v", got, want)
		}
	}
	first := strings.Replace(queuePromptRecords("same", "one", time.Time{}), `"role":"user"`, `"role":"user","id":"first"`, 1)
	appendQueueTranscript(t, m.Transcript, first)
	check(0)
	if err := q.load(m.ID); err != nil {
		t.Fatal(err)
	}
	appendQueueTranscript(t, m.Transcript, first) // repeated item ID after a reload
	check(0)
	other := queuePromptRecords("other", "two", time.Time{})
	appendQueueTranscript(t, m.Transcript, other[:20])
	check(0)
	appendQueueTranscript(t, m.Transcript, other[20:]+queuePromptRecords("same", "three", time.Time{}))
	check(0, 1, 2)
	appendQueueTranscript(t, m.Transcript, queuePromptRecords("same", "four", time.Time{}))
	check(0, 1, 2, 3)
	appendQueueTranscript(t, m.Transcript, `{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"UserMessage","content":[{"type":"image"}]}}}`+"\n")
	check(0, 1, 2, 3, 4)
}

func TestCodexPreviousEchoEndsWithItsTurn(t *testing.T) {
	const text = "same"
	response, prompt, _ := strings.Cut(queuePromptRecords(text, "old", time.Time{}), "\n")
	response += "\n"
	for _, tc := range []struct{ name, first, second string }{
		{"response-then-prompt", queueTurnRecord("task_started", "old") + response, prompt},
		{"prompt-then-response", queueTurnRecord("task_started", "old") + prompt, response},
		{"missing-start", response, prompt},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, m, _ := openingQueueFixture(t)
			earlier := queueInputOf(m, text)
			appendQueueTranscript(t, m.Transcript, tc.first+queueTurnRecord("task_complete", "old"))
			in := queueInputOf(m, text)
			in.Previous = []int64{earlier.Offset}
			mark := pastedMark{Path: m.Transcript, Offset: in.Offset, Engine: "codex"}
			appendQueueTranscript(t, m.Transcript, queueTurnRecord("task_started", "new")+strings.ReplaceAll(tc.second, "old", "new"))
			if in.codexSubmitEnded() {
				t.Fatal("released before completion")
			}
			appendQueueTranscript(t, m.Transcript, queueTurnRecord("task_complete", "new"))
			if !in.codexSubmitEnded() {
				t.Error("previous single echo consumed the new turn")
			}
			if seen, edited, _, err := scanCodexPasted(&mark, text, []queueInput{*earlier}); err != nil || !seen || edited {
				t.Errorf("new paste after a single echo: seen=%v edited=%v err=%v", seen, edited, err)
			}
		})
	}
}

func TestCodexPastedEchoAcrossPolls(t *testing.T) {
	_, m, _ := openingQueueFixture(t)
	const text = "same"
	in := queueInputOf(m, text)
	mark := pastedMark{Path: m.Transcript, Offset: in.Offset, Engine: "codex"}
	response, prompt, _ := strings.Cut(queuePromptRecords(text, "native", time.Time{}), "\n")
	check := func(lines string, wantSeen, wantEdited bool) {
		t.Helper()
		appendQueueTranscript(t, m.Transcript, lines)
		seen, edited, next, err := scanCodexPasted(&mark, text, []queueInput{*in})
		if err != nil || seen != wantSeen || edited != wantEdited {
			t.Fatalf("seen=%v edited=%v err=%v, want %v/%v", seen, edited, err, wantSeen, wantEdited)
		}
		if !seen { // a candidate waits at the old cursor until the composer clears
			mark.Offset = next
		}
	}
	check(response+"\n", false, false)
	check(prompt, false, false)
	check(prompt, false, false)
	check(queuePromptRecords("changed", "manual", time.Time{}), true, true)
	check(queuePromptRecords(text, "exact", time.Time{}), true, false)
	check(queuePromptRecords("later", "next", time.Time{}), true, false)
	if err := os.Truncate(m.Transcript, mark.Offset); err != nil {
		t.Fatal(err)
	}
	check("", false, false)
	check(strings.Repeat(queuePromptRecords("edited after truncation", "replacement", time.Time{}), 3), true, true)
}

func TestQueueLegacyCodexCompletion(t *testing.T) {
	const mine = `{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"查看附件"}]}}` + "\n"
	const other = `{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"另一个问题"}]}}` + "\n"
	const start = `{"type":"event_msg","payload":{"type":"task_started","turn_id":"t"}}` + "\n"
	const end = `{"type":"event_msg","payload":{"type":"task_complete"}}` + "\n"
	const abort = `{"type":"event_msg","payload":{"type":"turn_aborted"}}` + "\n"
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
		{"unrelated end before untagged end", mine + taggedEnd + end, false, false},
		{"abort", mine + abort, false, true},
		{"untagged end of tagged turn", start + mine + end, false, false},
		{"same text from previous write", mine + end, true, false},
		{"repeat", mine + end + mine + end, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := queueInput{Path: t.TempDir() + "/events.jsonl", Key: queuePromptKey("查看附件")}
			if tc.previous {
				in.Previous = []int64{in.Offset}
			}
			oneShot := in
			write(t, in.Path, "")
			for line := range strings.Lines(tc.records) {
				appendQueueTranscript(t, in.Path, line)
				in.codexSubmitEnded()
			}
			if got, full := in.codexSubmitEnded(), oneShot.codexSubmitEnded(); got != tc.want || full != tc.want {
				t.Fatalf("incremental=%v full=%v, want %v", got, full, tc.want)
			}
		})
	}
}

func TestCodexUnrelatedEndBetweenNativeEchoes(t *testing.T) {
	const text = "same"
	response, prompt, _ := strings.Cut(queuePromptRecords(text, "native", time.Time{}), "\n")
	response += "\n"
	tagged := strings.Replace(response, `"role":"user"`, `"role":"user","turn_id":"native"`, 1)
	for _, tc := range []struct{ name, first, second string }{
		{"prompt-first", prompt, tagged},
		{"response-first", tagged, prompt},
		{"untagged-response-first", response, prompt},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := queueInput{Path: t.TempDir() + "/rollout.jsonl", Key: queuePromptKey(text), Previous: []int64{0}}
			mark := pastedMark{Path: in.Path, Engine: "codex"}
			earlier := []queueInput{{Path: in.Path, Key: in.Key}}
			write(t, in.Path, tc.first+queueTurnRecord("task_complete", "other"))
			if in.codexSubmitEnded() {
				t.Fatal("unrelated completion released submit")
			}
			appendQueueTranscript(t, in.Path, tc.second+queueTurnRecord("task_complete", "native"))
			if in.codexSubmitEnded() {
				t.Error("unrelated end split one native handoff into two submissions")
			}
			if seen, _, _, err := scanCodexPasted(&mark, text, earlier); err != nil || seen {
				t.Errorf("unrelated end let a native echo confirm the paste: seen=%v err=%v", seen, err)
			}
			appendQueueTranscript(t, in.Path, queuePromptRecords(text, "mine", time.Time{})+queueTurnRecord("turn_aborted", "mine"))
			if !in.codexSubmitEnded() {
				t.Error("lost matching abort")
			}
			if seen, edited, _, err := scanCodexPasted(&mark, text, earlier); err != nil || !seen || edited {
				t.Errorf("lost matching paste: seen=%v edited=%v err=%v", seen, edited, err)
			}
		})
	}
}

func TestCodexSteerKeepsBoundRollout(t *testing.T) {
	s, m, terms, _ := queueScopeFixture(t)
	appendQueueTranscript(t, m.Transcript, fmt.Sprintf(`{"timestamp":%q,"type":"event_msg","payload":{"type":"task_started","turn_id":"active"}}`+"\n", time.Now().UTC().Format(time.RFC3339Nano)))
	q, err := s.queue.get(m.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer s.queue.release(m.ID, q)
	for _, text := range []string{"same", "same", "/clear", "same"} {
		when := "steer"
		if text == "/clear" {
			when = "now"
		}
		res, err := s.Deliver(m.ID, text, DeliverOptions{When: when, Submit: true, User: true})
		if err != nil || !res.Delivered || res.Steered != (when == "steer") {
			t.Fatalf("deliver %q: %+v, err=%v", text, res, err)
		}
	}
	appendQueueTranscript(t, m.Transcript, queuePromptRecords("same", "retired", time.Time{}))
	s.queue.seeSteers(m.ID, terms)
	if marks := q.doc.Steers; len(marks) != 3 || !marks[0].Seen || marks[1].Seen || marks[2].Seen || marks[2].Path != "" {
		t.Fatalf("a steer after /clear inherited the retired rollout: %+v", marks)
	}
	rebindQueueScope(t, s, m, "other")
	appendQueueTranscript(t, providers.RunTranscript(m), queuePromptRecords("same", "other", time.Time{}))
	s.queue.seeSteers(m.ID, terms)
	if marks := q.doc.Steers; marks[1].Seen || marks[1].Path != m.Transcript || !marks[2].Seen {
		t.Fatalf("replacement rollout claimed the wrong steer: %+v", marks)
	}
	appendQueueTranscript(t, m.Transcript, queuePromptRecords("same", "mine", time.Time{}))
	s.queue.seeSteers(m.ID, terms)
	if !q.doc.Steers[1].Seen {
		t.Fatal("lost the original rollout receipt")
	}
}

func TestCodexSameTextNativeRetry(t *testing.T) {
	s, m, _, writes := queueScopeFixture(t)
	s.attempts = newAttemptCache()
	mux := http.NewServeMux()
	s.registerQueue(mux)
	url := "/api/agents/" + m.ID + "/queue"
	calls := 0
	s.Native = nativeHandoffFunc(func(context.Context, NativeMessage) (bool, error) { calls++; return true, nil })
	post := func(attempt string, duplicate bool) string {
		t.Helper()
		w := boundaryRequest(mux, http.MethodPost, url, map[string]any{"text": "same", "submit": true, "when": "now", "source": "ios"}, attempt)
		var result DeliverResult
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &result) != nil || result.Item == nil || !result.Item.nativeAccepted() || (w.Header().Get("X-Loom-Duplicate") == "1") != duplicate {
			t.Fatalf("attempt %s duplicate=%v: HTTP %d %s", attempt, duplicate, w.Code, w.Body)
		}
		return result.Item.ID
	}
	first := post("original-key", false)
	if w := boundaryRequest(mux, http.MethodDelete, url+"/"+first+"/native", nil, ""); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	next := post("second-key", false)
	if first == next {
		t.Fatal("same text collapsed distinct attempts")
	}
	s.queue.untext()
	s.queue = newQueueHub(s)
	t.Cleanup(s.queue.untext)
	s.attempts = newAttemptCache()
	if post("original-key", true) != first || post("second-key", true) != next || calls != 2 || len(writes) != 0 {
		t.Fatal("retry resubmitted a native handoff")
	}
	q, err := s.queue.get(m.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer s.queue.release(m.ID, q)
	in := q.doc.SubmittedInput
	if in == nil || len(in.Previous) != 1 || len(q.hidden) != 1 || q.hidden[0].Item.Text != "" {
		t.Fatal("retry changed hidden native boundary")
	}
	appendQueueTranscript(t, m.Transcript, queuePromptRecords("same", "first", time.Time{})+queueTurnRecord("task_complete", "first"))
	if in.codexSubmitEnded() {
		t.Fatal("earlier attempt released current submit")
	}
	appendQueueTranscript(t, m.Transcript, queuePromptRecords("same", "second", time.Time{})+queueTurnRecord("task_complete", "first"))
	if in.codexSubmitEnded() {
		t.Fatal("unrelated end released current submit")
	}
	appendQueueTranscript(t, m.Transcript, queueTurnRecord("task_complete", "second"))
	if !in.codexSubmitEnded() {
		t.Fatal("current attempt stayed held")
	}
}
