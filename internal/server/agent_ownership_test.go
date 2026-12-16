package server

import (
	"fmt"
	"strings"
	"testing"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/sessions"
)

func ownershipMatch(s *Server, m model.Manifest, offset int64) sessions.SearchMatch {
	hits := sessions.SearchResult{Sessions: []sessions.SearchSession{{Source: "s", Matches: []sessions.SearchMatch{{Offset: offset}}}}}
	s.markLiveMatches(&hits, map[string]liveOwner{"s": {run: m.ID, transcript: m.Transcript}})
	return hits.Sessions[0].Matches[0]
}

// All records deliberately lack timestamps. A hit must open the input that
// owns the record, including when it has left the live entry window.
func TestAnswerOwnership(t *testing.T) {
	for _, engine := range []string{"claude", "codex"} {
		t.Run(engine, func(t *testing.T) {
			f := newResumeOriginFixture(t, engine)
			s, m := f.server, f.old
			s.agents, s.external = newAgentHub(s), &externalWatch{}
			if err := store.Write(m.ID, "binding.json", providers.Binding{SessionID: m.RootSessionID, Transcript: m.Transcript}); err != nil {
				t.Fatal(err)
			}
			const first = "q:1"
			var head, late, padding, extra string
			if engine == "claude" {
				head = `{"type":"user","uuid":"q:1","message":{"content":"one"}}
{"type":"assistant","uuid":"call","parentUuid":"q:1","message":{"content":[{"type":"tool_use","id":"t","name":"Read","input":{"file_path":"test.go"}}]}}
{"type":"attachment","uuid":"wrap","attachment":{"type":"queued_command","commandMode":"prompt","source_uuid":"q:2","prompt":"two"}}
{"type":"assistant","uuid":"y","parentUuid":"wrap","message":{"content":"current","stop_reason":"end_turn"}}
{"type":"user","uuid":"result","parentUuid":"call","message":{"content":[{"type":"tool_result","tool_use_id":"t","content":"ok"}]}}
{"type":"progress","uuid":"bridge","parentUuid":"result","data":{}}
`
				late = `{"type":"assistant","uuid":"x","parentUuid":"bridge","message":{"content":"earlier","stop_reason":"end_turn"}}` + "\n"
				padding = `{"type":"assistant","parentUuid":"q:2","message":{"content":"busy"}}` + "\n"
				extra = `{"type":"assistant","uuid":"z","parentUuid":"x","message":{"content":"addendum"}}` + "\n"
			} else {
				head = fmt.Sprintf(`{"type":"session_meta","payload":{"id":%q}}`+"\n", m.RootSessionID) +
					queueTurnRecord("task_started", "old") +
					`{"type":"response_item","payload":{"type":"message","role":"user","id":"q:1","content":"one"}}
` + queueTurnRecord("turn_aborted", "old") + queueTurnRecord("task_started", "new") +
					`{"type":"response_item","payload":{"type":"message","role":"user","id":"u","content":"start"}}
{"type":"response_item","payload":{"type":"message","role":"user","id":"q:2","content":"steer"}}
{"type":"response_item","payload":{"type":"message","role":"assistant","id":"y","content":"current"}}
` + queueTurnRecord("task_complete", "new")
				late = `{"type":"event_msg","payload":{"type":"item_completed","turn_id":"old","item":{"type":"AgentMessage","id":"x","phase":"final_answer","content":[{"type":"Text","text":"earlier"}]}}}` + "\n"
				padding = `{"type":"response_item","payload":{"type":"message","role":"assistant","phase":"commentary","content":"busy"}}` + "\n"
				extra = `{"type":"response_item","payload":{"type":"message","role":"assistant","turn_id":"old","content":"addendum"}}` + "\n"
			}
			write(t, m.Transcript, head+late)
			pick := func(id, text string, final bool) {
				t.Helper()
				got, err := s.agents.answer(t.Context(), m.ID, turnPick{Prompt: id})
				if err != nil || got.Prompt == nil || got.Prompt.NativeID != id || got.Text != text || got.Final != final {
					t.Fatalf("copy %s = %+v, err=%v", id, got, err)
				}
				if engine == "claude" && id == first && (len(got.Process) != 1 || len(got.Process[0].Steps) != 1 || !got.Process[0].Steps[0].Ended) {
					t.Fatalf("lost tool result: %+v", got.Process)
				}
			}
			pick(first, "earlier", engine == "claude")
			pick("q:2", "current", true)
			if engine == "codex" {
				pick("u", "", false)
			}
			ms := providers.ManualSession{Engine: engine, ID: m.RootSessionID, Transcript: m.Transcript}
			v, err := s.nativeAnswer(t.Context(), ms)
			if err != nil || v.Text != "current" || !v.Final || len(v.Process) != 0 {
				t.Fatalf("latest = %+v, err=%v", v, err)
			}
			a, err := s.external.turns.Snapshot(t.Context(), ms)
			if err != nil || doneReply(a) != "current" || finishedReply(a) != "current" || len(model.TurnNotes(a)) != 1 {
				t.Fatalf("notes = %+v, reply = %q, err=%v", model.TurnNotes(a), doneReply(a), err)
			}
			appendQueueTranscript(t, m.Transcript, strings.Repeat(padding, 101))
			pick(first, "earlier", engine == "claude")
			if got := ownershipMatch(s, m, int64(len(head))).Prompt; got != first {
				t.Fatalf("historical match opens %q", got)
			}
			appendQueueTranscript(t, m.Transcript, extra)
			pick(first, "earlier\n\naddendum", engine == "claude")
			if engine == "claude" {
				appendQueueTranscript(t, m.Transcript, `{"type":"user","uuid":"cut","parentUuid":"z","message":{"content":"[Request interrupted by user]"}}`+"\n")
				pick(first, "earlier\n\naddendum", false)
				if a, err := s.external.turns.Snapshot(t.Context(), ms); err != nil || a.Interrupted {
					t.Fatalf("old Esc interrupted current reply: interrupted=%t, err=%v", a.Interrupted, err)
				}
			}
		})
	}
}

func TestAnswerOwnershipAnonymous(t *testing.T) {
	s, m, _ := openingQueueFixture(t)
	// This legacy transcript first identifies the turn at its end.
	head := fmt.Sprintf(`{"type":"session_meta","payload":{"id":%q}}`+"\n", m.RootSessionID) +
		`{"type":"response_item","payload":{"type":"message","role":"user","id":"q","content":"first"}}
{"type":"response_item","payload":{"type":"message","role":"assistant","id":"a","content":"partial"}}
` + queueTurnRecord("turn_aborted", "t")
	write(t, m.Transcript, head+`{"type":"response_item","payload":{"type":"message","role":"user","content":"anonymous"}}
{"type":"response_item","payload":{"type":"message","role":"assistant","content":"second"}}
{"type":"response_item","payload":{"type":"message","role":"assistant","turn_id":"t","content":"late"}}
`)
	v, err := s.agents.answer(t.Context(), m.ID, turnPick{N: 1})
	if err != nil || v.Text != "partial\n\nlate" || v.Final {
		t.Fatalf("aborted legacy answer = %+v, err=%v", v, err)
	}
	v, err = s.agents.answer(t.Context(), m.ID, turnPick{})
	if err != nil || v.Text != "second" || v.Turn != 0 || v.Prompt == nil || v.Prompt.Text != "anonymous" {
		t.Fatalf("anonymous answer = %+v, err=%v", v, err)
	}
	if hit := ownershipMatch(s, m, int64(len(head))); hit.Prompt != "" || hit.Offset != int64(len(head)) {
		t.Fatalf("anonymous match = %+v", hit)
	}
}
