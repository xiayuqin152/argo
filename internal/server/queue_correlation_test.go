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

func appendQueueItem(t *testing.T, q *runQueue, run string, item queueItem) {
	t.Helper()
	q.mu.Lock()
	err := q.appendItem(run, item)
	q.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
}

func appendQueueTranscript(t testing.TB, path, lines string) {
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

func queueTimestamp(at time.Time) string {
	if at.IsZero() {
		return ""
	}
	return fmt.Sprintf(`"timestamp":%q,`, at.Format(time.RFC3339Nano))
}

func queuePromptRecords(text, turn string, at time.Time) string {
	stamp := queueTimestamp(at)
	return fmt.Sprintf(`{%s"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":%q}]}}`+"\n"+
		`{%s"type":"event_msg","payload":{"type":"item_completed","turn_id":%q,"item":{"id":%q,"type":"UserMessage","content":[{"type":"text","text":%q}]}}}`+"\n", stamp, text, stamp, turn, "prompt-"+turn, text)
}

func queueTurnRecord(kind, turn string) string {
	return queueTurnRecordAt(kind, turn, time.Time{})
}

func queueTurnRecordAt(kind, turn string, at time.Time) string {
	return fmt.Sprintf(`{%s"type":"event_msg","payload":{"type":%q,"turn_id":%q}}`+"\n", queueTimestamp(at), kind, turn)
}

func checkSubmitEnded(t *testing.T, path string, in *queueInput, lines string, want bool, failure string) {
	t.Helper()
	appendQueueTranscript(t, path, lines)
	if in.codexSubmitEnded() != want {
		t.Fatal(failure)
	}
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
			q := mustRunQueue(t, s.queue, m.ID)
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
			saved := loadSavedQueue(t, m.ID)
			if n != 0 || err != nil || slices.Contains(saved.doc.Sent, "draft") || saved.doc.PastedOut != nil {
				t.Fatalf("prior native input confirmed the draft: delivered=%d err=%v sent=%v pastedOut=%+v", n, err, saved.doc.Sent, saved.doc.PastedOut)
			}
			if tc.hidden {
				if len(saved.hidden) != 1 || saved.hidden[0].Item.Text != "" || saved.hidden[0].NativeInput == nil {
					t.Fatal("hidden receipt must retain only its correlation, not its text")
				}
				stubQueueTerminals(t, terms)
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

// The last poll and terminal close can fall between the two records of a
// prompt. Only a new submission can consume the draft left without Enter.
func TestQueueDraftAcrossResume(t *testing.T) {
	response, prompt, _ := strings.Cut(queuePromptRecords("same", "old", time.Time{}), "\n")
	response += "\n"
	old := queueTurnRecord("task_started", "old")
	image := strings.Replace(prompt, `"content":[`, `"content":[{"type":"image"},`, 1)
	file := []string{"one.png"}
	manual := queueTurnRecord("task_started", "manual")
	echo := queuePromptRecords("same", "manual", time.Time{})
	for _, tc := range []struct {
		name, before, poll, close string
		prior                     []queueItem
		images                    []string
		sent                      bool
	}{
		{"first-rollout", "", "{}\n", response, nil, nil, true},
		{"split-keyboard", old + response, prompt, "", nil, nil, false},
		{"same-pty", "", old + response + prompt, manual + echo, []queueItem{{Text: "same"}}, nil, true},
		{"image-first", "", old + image + response, manual + echo, []queueItem{{Text: "same", Images: file}}, nil, true},
		{"legacy-caption", "", old + image, manual + echo, []queueItem{{Text: "same", Images: file}}, nil, true},
		{"caption-first", "", old + response + image, "", []queueItem{{Text: "same", Images: file}}, file, false},
		{"image-only", "", old + strings.Replace(image, `"text":"same"`, `"text":""`, 1), "", []queueItem{{Images: file}}, file, false},
		{"late-first", "", old + response + prompt + manual + echo, "", []queueItem{{Text: "same"}, {Text: "same"}}, nil, false},
		{"manual-between-polls", "", manual, echo, nil, nil, true},
		{"no-echo", "", "", "", nil, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, m, terms, writes := queueScopeFixture(t)
			s.ctx = t.Context()
			opt := DeliverOptions{User: true, Submit: true, When: "now"}
			for _, it := range tc.prior {
				opt.Images = it.Images
				if r, err := s.Deliver(m.ID, it.Text, opt); err != nil || !r.Delivered {
					t.Fatalf("earlier Enter: %+v err=%v", r, err)
				}
			}
			if tc.name == "legacy-caption" {
				// The previous queue format recorded only the last caption.
				q := loadSavedQueue(t, m.ID)
				q.doc.inputs = nil
				q.doc.SubmittedInput.File, q.doc.SubmittedInput.Image = transcriptID{}, false
				if err := q.save(m.ID); err != nil {
					t.Fatal(err)
				}
				reloadQueueHub(t, s)
			}
			if tc.name == "first-rollout" {
				if err := os.Truncate(m.Transcript, 0); err != nil {
					t.Fatal(err)
				}
			}
			appendQueueTranscript(t, m.Transcript, tc.before)
			send := queueWriteAgentInput
			queueWriteAgentInput = func(s *Server, ctx context.Context, info ptyd.Info, data []byte, user bool, check func() error) error {
				if string(data) == "\r" {
					return markNotSent(ptyd.ErrUnavailable)
				}
				return send(s, ctx, info, data, user, check)
			}
			opt.ID, opt.Images = "draft", tc.images
			text := "same"
			if tc.name == "image-only" {
				text = ""
			}
			r, err := s.Deliver(m.ID, text, opt)
			queueWriteAgentInput = send
			if err != nil || !r.Pasted || r.Delivered {
				t.Fatalf("paste: %+v err=%v", r, err)
			}
			written := len(writes)
			reloadQueueHub(t, s)
			appendQueueTranscript(t, m.Transcript, tc.poll)
			if n, err := s.queue.deliverReady(m.ID, terms); err != nil || n != 0 || loadSavedQueue(t, m.ID).pastedHead() == nil {
				t.Fatalf("stale echo consumed draft: n=%d err=%v", n, err)
			}
			appendQueueTranscript(t, m.Transcript, tc.close)
			next := m
			next.ID, next.LaunchID, next.Resume = store.NewID(), store.NewID(), true
			if err := store.Create(next); err != nil {
				t.Fatal(err)
			}
			reloadQueueHub(t, s)
			n, err := s.queue.adopt(next.ID, []string{m.ID})
			src, dst := loadSavedQueue(t, m.ID).doc, loadSavedQueue(t, next.ID).doc
			if err != nil || len(src.Items) != 0 || slices.Contains(src.Sent, "draft") != tc.sent || (n == 0) != tc.sent || n != len(dst.Items) {
				t.Fatalf("wrong close receipt: moved=%d sent=%v err=%v", n, src.Sent, err)
			}
			if !tc.sent {
				it := dst.Items[0]
				if it.ID != "draft" || it.Text != text || !slices.Equal(it.Images, tc.images) || it.DeliveryUnknown == "" || it.Pasted != nil {
					t.Fatalf("unconfirmed draft lost or retryable: %+v", it)
				}
			}
			reloadQueueHub(t, s)
			info := terms[m.ID]
			info.Agent, _ = json.Marshal(agentMeta{Run: next.ID, Engine: "codex", Launch: next.LaunchID})
			terms[next.ID] = info
			if n, err := s.queue.deliverReady(next.ID, terms); err != nil || n != 0 || len(writes) != written {
				t.Fatalf("replayed draft: n=%d writes=%d err=%v", n, len(writes)-written, err)
			}
		})
	}
}

func TestQueueClaudePriorInputCannotClaimManualPrompt(t *testing.T) {
	path := t.TempDir() + "/transcript.jsonl"
	write(t, path, "{}\n")
	in := queueInputAt("launch", path, "unfinished")
	mark := pastedMark{Engine: "claude", Path: path, Offset: in.Offset}
	appendQueueTranscript(t, path, "{\"type\":\"user\",\"message\":{\"role\":\"user\",\"content\":\"manual\"}}\n")
	seen, edited, _, err := mark.scanPrompt("manual", []queueInput{*in})
	if !seen || edited || err != nil {
		t.Fatalf("earlier input claimed the manual prompt: seen=%v edited=%v err=%v", seen, edited, err)
	}
}

func TestClaudePastedCommandOnce(t *testing.T) {
	queued := `{"type":"attachment","uuid":"wrapper","attachment":{"type":"queued_command","origin":{"kind":"human"},"commandMode":"prompt","prompt":"same","source_uuid":"a"}}` + "\n"
	user := userRecord("a", "same") + "\n"
	for _, tc := range []struct{ name, first, second string }{
		{"queued-first", queued, user},
		{"user-first", user, queued},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const run = "pasted"
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			testRun(t, run)
			path := t.TempDir() + "/claude.jsonl"
			write(t, path, "{}\n")
			in := queueInputAt("", path, "same")
			var q runQueue
			q.doc.inputs = []queueInput{*in}
			q.doc.Items = []queueItem{{ID: "draft", Text: "same", Submit: true,
				Pasted: &pastedMark{Engine: "claude", Path: path, File: in.File, Offset: in.Offset}}}
			check := func(t *testing.T, q *runQueue, want bool) {
				t.Helper()
				it := q.pastedHead()
				m := *it.Pasted
				next, seen, edited, err := q.scanPasted(t.Context(), target{}, m, it.Text, q.earlierInputs(target{}, m))
				if err != nil || seen != want || edited || next.Offset != statStamp(path).size {
					t.Errorf("seen=%v edited=%v next=%d err=%v, want seen=%v at EOF", seen, edited, next.Offset, err, want)
				}
				*it.Pasted = next
			}
			appendQueueTranscript(t, path, tc.first)
			check(t, &q, false)
			if err := q.save(run); err != nil {
				t.Fatal(err)
			}
			reloaded := loadSavedQueue(t, run)
			appendQueueTranscript(t, path, tc.second)
			t.Run("live", func(t *testing.T) { check(t, &q, false) })
			t.Run("reloaded", func(t *testing.T) { check(t, reloaded, false) })
			appendQueueTranscript(t, path, userRecord("b", "same")+"\n")
			check(t, &q, true)
			check(t, reloaded, true)
		})
	}
}

func TestClaudePastedSnapshot(t *testing.T) {
	path := t.TempDir() + "/claude.jsonl"
	write(t, path, "{}\n")
	in := queueInputAt("launch", path, "same")
	prior := []queueInput{*in}
	mark := pastedMark{Engine: "claude", Path: path, File: in.File, Offset: in.Offset}
	appendQueueTranscript(t, path, userRecord("a", "same"))
	if seen, _, next, err := mark.scanPrompt("same", prior); err != nil || seen || next != in.Offset {
		t.Fatalf("partial line: seen=%v next=%d err=%v", seen, next, err)
	}
	appendQueueTranscript(t, path, "\n"+userRecord("b", "changed")+"\n")
	t.Cleanup(func() {
		if mark.progress == nil || mark.progress.next != in.Offset || len(mark.progress.items) != 0 || len(mark.progress.earlier[in.Key].offsets) != 1 {
			t.Error("a reader modified the shared snapshot")
		}
	})
	for range 2 {
		t.Run("reader", func(t *testing.T) {
			t.Parallel()
			m := mark
			for range 2 { // The edited receipt waits for the composer to clear.
				if seen, edited, _, err := m.scanPrompt("same", prior); err != nil || !seen || !edited {
					t.Fatalf("edited receipt: seen=%v edited=%v err=%v", seen, edited, err)
				}
			}
		})
	}
}

func BenchmarkClaudePastedPoll(b *testing.B) {
	row := `{"type":"response_item","payload":{"type":"function_call_output","output":"` + strings.Repeat("x", 940) + `"}}` + "\n"
	history := []byte("{}\n" + strings.Repeat(row, 8192))
	for _, phase := range []string{"first", "idle", "append", "append-no-prior"} {
		b.Run(phase, func(b *testing.B) {
			path := b.TempDir() + "/claude.jsonl"
			if err := os.WriteFile(path, history, 0600); err != nil {
				b.Fatal(err)
			}
			mark := pastedMark{Engine: "claude", Path: path, Offset: 3, File: statStamp(path).transcriptID()}
			prior := []queueInput{{Path: path, Key: queuePromptKey("old"), Offset: 3}}
			if phase == "append-no-prior" {
				prior = nil
			}
			var q runQueue
			end := int64(len(history))
			poll := func() pastedMark {
				next, seen, edited, err := q.scanPasted(b.Context(), target{}, mark, "draft", prior)
				if err != nil || seen || edited || next.Offset != end {
					b.Fatalf("seen=%v edited=%v next=%d, want %d, err=%v", seen, edited, next.Offset, end, err)
				}
				return next
			}
			if phase != "first" {
				mark = poll()
			}
			if strings.HasPrefix(phase, "append") {
				appendQueueTranscript(b, path, row)
				end += int64(len(row))
			}
			// Each iteration starts at the same snapshot, with the same delta.
			b.ReportAllocs()
			for b.Loop() {
				poll()
			}
		})
	}
}

func TestQueuePendingEchoAcrossSentWindow(t *testing.T) {
	s, m, _, writes := queueScopeFixture(t)
	send := func(text string) {
		t.Helper()
		if r, err := s.Deliver(m.ID, text, DeliverOptions{Submit: true, When: "now", User: true}); err != nil || !r.Delivered || len(writes) != 2 {
			t.Fatalf("send %s: delivered=%v writes=%d err=%v", text, r.Delivered, len(writes), err)
		}
		<-writes
		<-writes
	}
	send("delayed")
	for i := range sentKeep {
		// The echo lags the writer by one more submission.
		if i > 1 {
			appendQueueTranscript(t, m.Transcript, queuePromptRecords("same", fmt.Sprint(i), time.Time{}))
		}
		send("same")
	}
	send("delayed")
	doc := loadSavedQueue(t, m.ID).doc
	if len(doc.inputs) > 4 || len(doc.SubmittedInput.Previous) != 1 {
		t.Fatalf("continuous delivery kept %d boundaries, %d delayed", len(doc.inputs), len(doc.SubmittedInput.Previous))
	}
	end := func(turn string) string {
		return queuePromptRecords("delayed", turn, time.Time{}) + queueTurnRecord("task_complete", turn)
	}
	checkSubmitEnded(t, m.Transcript, doc.SubmittedInput, end("old"), false, "expired echo freed the queue")
	checkSubmitEnded(t, m.Transcript, doc.SubmittedInput, end("mine"), true, "lost new completion")
}

func TestQueueKeepsMessageWhenTerminalLaunchIsStale(t *testing.T) {
	s, m, info := openingQueueFixture(t)
	current := info.Agent
	info.Agent, _ = json.Marshal(agentMeta{Run: m.ID, Engine: "codex", Launch: "old-launch"})
	q := mustRunQueue(t, s.queue, m.ID)
	defer s.queue.release(m.ID, q)
	appendQueueItem(t, q, m.ID, queueItem{ID: "next", Text: "next message", Submit: true})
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
	q := mustRunQueue(t, s.queue, m.ID)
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
		start := queueTurnRecordAt("task_started", turn, finishedAt)
		complete := queueTurnRecordAt("task_complete", turn, finishedAt)
		appendQueueTranscript(t, m.Transcript, start+queuePromptRecords(text, turn, finishedAt)+complete)
		return true, nil
	})
	q := mustRunQueue(t, s.queue, m.ID)
	defer s.queue.release(m.ID, q)
	appendQueueItem(t, q, m.ID, queueItem{ID: "fast", Text: text, Submit: true})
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
		name  string
		at    time.Time
		image bool
	}{
		{"timestamp-missing", time.Time{}, false},
		{"same-second", time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), false},
		{"image-before-caption", time.Time{}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, m, _, _ := queueScopeFixture(t)
			s.ctx = t.Context()
			const text = "first queued turn"
			for i := range 2 {
				opt := DeliverOptions{User: true, Submit: true, When: "now"}
				if i == 0 && tc.image {
					opt.Images = []string{"one.png"}
				}
				res, err := s.Deliver(m.ID, text, opt)
				if err != nil || !res.Delivered {
					t.Fatalf("submit: %+v, %v", res, err)
				}
				reloadQueueHub(t, s)
			}
			in := loadSavedQueue(t, m.ID).doc.SubmittedInput
			record := func(kind, turn string) string {
				return queueTurnRecordAt(kind, turn, tc.at)
			}
			prompt := func(turn string) string {
				lines := queuePromptRecords(text, turn, tc.at)
				if turn == "previous" && tc.image {
					response, item, _ := strings.Cut(lines, "\n")
					lines = strings.Replace(item, `"content":[`, `"content":[{"type":"image"},`, 1) + response + "\n"
				}
				return record("task_started", turn) + lines
			}
			previousEnd := record("task_complete", "previous")
			checkSubmitEnded(t, m.Transcript, in, prompt("previous")+previousEnd, false, "the earlier write of the same text released the next message")
			checkSubmitEnded(t, m.Transcript, in, prompt("mine")+previousEnd, false, "a completion from another turn released the queued message")
			checkSubmitEnded(t, m.Transcript, in, record("task_complete", "mine"), true, "matching completion was lost")
			abort := record("task_started", "next") + strings.TrimSuffix(record("turn_aborted", "next"), "\n")
			checkSubmitEnded(t, m.Transcript, in, abort, false, "released while the next turn was active")
			checkSubmitEnded(t, m.Transcript, in, "\n", true, "missed the rest of a partially written abort")
		})
	}
}

func TestCodexSteersConsumeEachResponseOnce(t *testing.T) {
	s, m, _ := openingQueueFixture(t)
	q := mustRunQueue(t, s.queue, m.ID)
	defer s.queue.release(m.ID, q)
	start, _ := transcriptEOF(m.Transcript)
	for i, text := range []string{"same", "other", "same", "same", ""} {
		q.doc.Steers = append(q.doc.Steers, steerMark{
			ID: fmt.Sprint(i), Text: text, Engine: "codex", Path: m.Transcript, Offset: start, At: time.Now(),
		})
	}
	check := func(lines string, want ...int) {
		t.Helper()
		appendQueueTranscript(t, m.Transcript, lines)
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
	check(first, 0)
	if err := q.load(m.ID); err != nil {
		t.Fatal(err)
	}
	check(first, 0) // repeated item ID after a reload
	other := queuePromptRecords("other", "two", time.Time{})
	check(other[:20], 0)
	check(other[20:]+queuePromptRecords("same", "three", time.Time{}), 0, 1, 2)
	check(queuePromptRecords("same", "four", time.Time{}), 0, 1, 2, 3)
	check(`{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"UserMessage","content":[{"type":"image"}]}}}`+"\n", 0, 1, 2, 3, 4)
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
			earlier := queueInputOf(m, text, nil)
			appendQueueTranscript(t, m.Transcript, tc.first+queueTurnRecord("task_complete", "old"))
			in := queueInputOf(m, text, nil)
			in.Previous = []int64{earlier.Offset}
			mark := pastedMark{Path: m.Transcript, Offset: in.Offset, Engine: "codex"}
			start := queueTurnRecord("task_started", "new") + strings.ReplaceAll(tc.second, "old", "new")
			checkSubmitEnded(t, m.Transcript, in, start, false, "released before completion")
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
	in := queueInputOf(m, text, nil)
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
	appendQueueTranscript(t, m.Transcript, queueTurnRecordAt("task_started", "active", time.Now().UTC()))
	q := mustRunQueue(t, s.queue, m.ID)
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
	reloadQueueHub(t, s)
	s.attempts = newAttemptCache()
	if post("original-key", true) != first || post("second-key", true) != next || calls != 2 || len(writes) != 0 {
		t.Fatal("retry resubmitted a native handoff")
	}
	q := mustRunQueue(t, s.queue, m.ID)
	defer s.queue.release(m.ID, q)
	in := q.doc.SubmittedInput
	if in == nil || len(in.Previous) != 1 || len(q.hidden) != 1 || q.hidden[0].Item.Text != "" {
		t.Fatal("retry changed hidden native boundary")
	}
	// Expiring the HTTP attempt permits a new message. It does not cancel
	// the first native input, which can still echo after the new one.
	q.hidden[0].Attempt.ExpiresAt = time.Now().Add(-time.Second)
	if err := q.save(m.ID); err != nil {
		t.Fatal(err)
	}
	reloadQueueHub(t, s)
	s.attempts = newAttemptCache()
	if id := post("original-key", false); id == first || id == next || calls != 3 {
		t.Fatalf("expired attempt did not create a new message: %s", id)
	}
	latest := loadSavedQueue(t, m.ID)
	if len(latest.hidden) != 0 {
		t.Fatal("extended the expired attempt")
	}
	firstEnd := queueTurnRecord("task_complete", "first")
	checkSubmitEnded(t, m.Transcript, in, queuePromptRecords("same", "first", time.Time{})+firstEnd, false, "earlier attempt released current submit")
	checkSubmitEnded(t, m.Transcript, in, queuePromptRecords("same", "second", time.Time{})+firstEnd, false, "unrelated end released current submit")
	checkSubmitEnded(t, m.Transcript, in, queueTurnRecord("task_complete", "second"), true, "current attempt stayed held")
	checkSubmitEnded(t, m.Transcript, latest.doc.SubmittedInput, "", false, "expired native echo released the third submit")
	checkSubmitEnded(t, m.Transcript, latest.doc.SubmittedInput, queuePromptRecords("same", "third", time.Time{})+queueTurnRecord("task_complete", "third"), true, "third submit stayed held")
}

func TestQueueClaudeSteerClaimsEachPromptOnce(t *testing.T) {
	s, m, _ := managedInputFixture(t)
	path := providers.ClaudeTranscriptPath(m.NativeHome, m.CWD, m.RootSessionID)
	write(t, path, "{}\n")
	if err := store.Write(m.ID, "binding.json", providers.Binding{SessionID: m.RootSessionID, Transcript: path}); err != nil {
		t.Fatal(err)
	}
	q := mustRunQueue(t, s.queue, m.ID)
	for _, it := range []queueItem{{ID: "a", Text: "same"}, {ID: "b", Text: "same"}, {ID: "p", Images: []string{"i.png"}}, {ID: "d", Text: "different"}} {
		q.recordSteer(it, "claude", path, 3)
	}
	if err := q.save(m.ID); err != nil {
		t.Fatal(err)
	}
	s.queue.release(m.ID, q)
	check := func(line string, want ...string) {
		t.Helper()
		appendQueueTranscript(t, path, line+"\n")
		reloadQueueHub(t, s)
		s.queue.seeSteers(m.ID, nil)
		var got []string
		for _, m := range loadSavedQueue(t, m.ID).doc.Steers {
			if m.Seen {
				got = append(got, m.ID)
			}
		}
		if !slices.Equal(got, want) {
			t.Fatalf("got=%v want=%v", got, want)
		}
	}
	check(`{"type":"attachment","uuid":"wrapper","attachment":{"type":"queued_command","origin":{"kind":"human"},"commandMode":"prompt","prompt":"same","source_uuid":"a"}}`, "a")
	check(userRecord("a", "same"), "a")
	check(userRecord("d", "different"), "a", "d")
	check(`{"type":"user","uuid":"p","message":{"role":"user","content":[{"type":"image","source":{"type":"base64","data":"AA=="}}]}}`, "a", "p", "d")
	check(userRecord("b", "same"), "a", "b", "p", "d")
}

func TestQueueUnconfirmedEnterOwnsItsLateEcho(t *testing.T) {
	s, m, _, writes := queueScopeFixture(t)
	mux := http.NewServeMux()
	s.registerQueue(mux)
	send := queueWriteAgentInput
	queueWriteAgentInput = func(s *Server, ctx context.Context, info ptyd.Info, data []byte, user bool, check func() error) error {
		if err := send(s, ctx, info, data, user, check); err != nil {
			return err
		}
		if string(data) == "\r" {
			return errAgentInputUnknown
		}
		return nil
	}
	opt := DeliverOptions{When: "now", User: true, Submit: true}
	first, err := s.Deliver(m.ID, "same", opt)
	if err != nil || first.Item == nil || first.Item.DeliveryUnknown == "" || len(writes) != 2 {
		t.Fatalf("missing uncertain delivery: %+v writes=%d err=%v", first, len(writes), err)
	}
	queueWriteAgentInput = send
	reloadQueueHub(t, s)
	if w := boundaryRequest(mux, "DELETE", "/api/agents/"+m.ID+"/queue/"+first.Item.ID, nil, ""); w.Code != 200 {
		t.Fatalf("dismiss uncertain receipt: %d %s", w.Code, w.Body)
	}
	reloadQueueHub(t, s)
	if r, err := s.Deliver(m.ID, "same", opt); err != nil || !r.Delivered || len(writes) != 4 {
		t.Fatalf("second message: %+v writes=%d err=%v", r, len(writes), err)
	}
	in := loadSavedQueue(t, m.ID).doc.SubmittedInput
	turn := func(id string) string {
		return queueTurnRecord("task_started", id) + queuePromptRecords("same", id, time.Time{}) + queueTurnRecord("task_complete", id)
	}
	checkSubmitEnded(t, m.Transcript, in, turn("first"), false, "uncertain delivery completed the second message")
	checkSubmitEnded(t, m.Transcript, in, turn("second"), true, "lost second completion")
}

func TestQueueRestoresLegacySubmitAlongsideExpiredNativeInput(t *testing.T) {
	_, m, _, _ := queueScopeFixture(t)
	in := queueInputAt(m.LaunchID, m.Transcript, "last")
	in.File = transcriptID{}
	q := runQueue{doc: queueDoc{SubmittedInput: in}}
	// A previously hidden native handoff leaves a different boundary
	// in the session file when its HTTP receipt expires.
	q.doc.inputs = []queueInput{*queueInputAt(m.LaunchID, m.Transcript, "other")}
	for range 3 {
		if err := q.save(m.ID); err != nil {
			t.Fatal(err)
		}
		reloaded := loadSavedQueue(t, m.ID)
		if got := reloaded.submissionInput("new", in).Previous; !slices.Equal(got, []int64{in.Offset}) {
			t.Fatalf("expected one legacy submission, got %v", got)
		}
		q.doc = reloaded.doc
	}
}
