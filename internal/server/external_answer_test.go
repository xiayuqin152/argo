package server

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/state"
	"loom/internal/notify"
	"loom/internal/sessions"
)

func TestPersonaStopReceiptNotifications(t *testing.T) {
	f := newAgentNotificationFixture(t, notify.EventAgentDone)
	ms := providers.ManualSession{Engine: "claude", ID: "s", Transcript: filepath.Join(t.TempDir(), "record.jsonl")}
	var watch externalWatch
	stop := strings.Replace(personaStopRecord, "2026-11-01T10:00:01Z", f.at.Format(time.RFC3339Nano), 1)
	writeNativeTranscript(t, ms.Transcript,
		`{"type":"user",`+queueTimestamp(f.at.Add(-2*time.Second))+`"uuid":"u","message":{"content":"start"}}`,
		`{"type":"assistant",`+queueTimestamp(f.at.Add(-time.Second))+`"parentUuid":"u","message":{"stop_reason":"end_turn","content":"Continue?"}}`,
		stop)
	// Keep the acknowledgements beyond the notifier's time-based dedup window.
	observe := func(minute int, parent, text string, stopped bool) {
		t.Helper()
		now := f.at.Add(time.Duration(minute) * time.Minute)
		appendQueueTranscript(t, ms.Transcript, `{"type":"assistant",`+queueTimestamp(now)+`"parentUuid":"`+parent+`","message":{"stop_reason":"end_turn","content":"`+text+`"}}`+"\n")
		lead, err := watch.turns.Snapshot(t.Context(), ms)
		if err != nil {
			t.Fatal(err)
		}
		row := sessions.External{Engine: ms.Engine, ID: ms.ID, Live: true}
		watch.projectReply(&row, lead)
		snap := model.Snapshot{Agents: []model.Agent{lead}}
		v := buildTeam(model.Manifest{Profile: model.Profile{Engine: "claude"}}, "", snap, now, "")
		v.observed = state.Of(snap, time.Time{}, now)
		v.View = (&state.Tracker{}).Update(v.observed, now)
		f.elapsed.Store(int64(now.Sub(f.at)))
		f.publish(v)
		if lead.AutoContinueHeld != stopped || lead.Interrupted {
			t.Errorf("held=%v interrupted=%v, want held=%v only", lead.AutoContinueHeld, lead.Interrupted, stopped)
		}
		if !stopped {
			return
		}
		if row.TurnState != "done" || row.WaitingFor != "" || row.Reply != "" || !row.ReplyAt.IsZero() || v.lastAsk != "" || v.lastDone != "" || v.Reply != "" {
			t.Errorf("Stop repeated the previous reply: state=%s waiting=%q reply=%q at=%v managed=%q", row.TurnState, row.WaitingFor, row.Reply, row.ReplyAt, v.Reply)
		}
		if got := f.records(t); len(got) != 0 {
			t.Errorf("Stop generated %d done notifications", len(got))
		}
	}
	observe(1, "s", "Stopped.", true)
	appendQueueTranscript(t, ms.Transcript, stop+"\n")
	observe(2, "s", "Stopped.", true)
	observe(3, "u", "Late answer.", true)
	appendQueueTranscript(t, ms.Transcript, `{"type":"user",`+queueTimestamp(f.at.Add(4*time.Minute))+`"uuid":"next","message":{"content":"resume"}}`+"\n")
	observe(5, "next", "Ready.", false)
	if got := f.records(t); len(got) != 1 || got[0].Payload.Body != "Ready." {
		t.Errorf("expected one notification for the new prompt, got %d", len(got))
	}
}

func TestExternalWaitingPerRecord(t *testing.T) {
	s, _, home, root := completionScanFixture(t)
	now := time.Now()
	a := sessions.External{Engine: "claude", ID: "same", Live: true, CWD: root, Status: "waiting",
		StatusAt: now.Add(time.Second), Transcript: filepath.Join(home, "a.jsonl")}
	b := a
	b.StatusAt, b.Transcript = now.Add(2*time.Second), filepath.Join(home, "b.jsonl")
	s.external = &externalWatch{observe: func(context.Context) (sessions.ExternalReport, error) {
		return sessions.ExternalReport{Sessions: []sessions.External{a, b}}, nil
	}}
	// Configure the target first so only explicit polls observe the records.
	opts := notify.Options{ConfigFile: filepath.Join(home, "notify.json"), Now: func() time.Time { return now },
		Client: &http.Client{Transport: agentNotificationTransport{}}}
	config, err := notify.New(opts)
	if err != nil {
		t.Fatal(err)
	}
	_, err = config.SetTargets(nil, []notify.TargetRequest{{
		Name: "test", Kind: notify.KindJSON, URL: "https://notify.invalid/", Events: []string{notify.EventAgentQuestion},
	}})
	config.Close()
	if err != nil {
		t.Fatal(err)
	}
	opts.External = s.ObserveExternalSessions
	n, err := notify.New(opts)
	if err != nil {
		t.Fatal(err)
	}
	defer n.Close()
	for range 3 {
		n.PollExternalOnce()
	}
	history := n.History("", "", 0, time.Time{})
	if got := history.Total; got != 2 {
		t.Errorf("two waits after three polls: got %d notifications, want 2", got)
	}
	for _, r := range history.Records {
		if r.Payload.Run != externalRun(a.Engine, a.ID) {
			t.Errorf("record identity changed the public run: %q", r.Payload.Run)
		}
	}
	a.StatusAt = b.StatusAt
	n.PollExternalOnce()
	if got := n.History("", "", 0, time.Time{}).Total; got != 3 {
		t.Errorf("new wait sharing a timestamp: got %d notifications, want 3", got)
	}
}

func TestCodexMixedUserBlocksDeliveryAndNativeAnswer(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	ms := providers.ManualSession{ID: "mixed", Engine: "codex", Transcript: filepath.Join(t.TempDir(), "rollout.jsonl")}
	const prompt = "Check layout\nand colors"
	const before = `{"type":"session_meta","payload":{"id":"mixed"}}` + "\n" +
		`{"type":"response_item","metadata":{"compaction_output":true},"payload":{"type":"message","id":"summary","role":"user","content":[{"type":"input_text","text":"Check layout\nand colors"}]}}` + "\n" +
		`{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"UserMessage","content":[{"type":"text","text":"<send_user_message_question_reply>blue</send_user_message_question_reply>"}]}}}` + "\n"
	write(t, ms.Transcript, before)
	mark := pastedMark{Engine: ms.Engine, Path: ms.Transcript}
	seen, edited, next, err := scanCodexPasted(&mark, prompt, nil)
	if err != nil || seen || edited || next != int64(len(before)) {
		t.Fatalf("control records consumed the draft: seen=%v edited=%v offset=%d err=%v", seen, edited, next, err)
	}
	mark.Offset = next

	const sent = `{"type":"response_item","payload":{"type":"message","id":"u","role":"user","content":[{"type":"input_text","text":"<environment_context>env</environment_context>"},{"type":"input_text","text":"Check layout"},{"type":"input_text","text":"<subagent_notification>ready</subagent_notification>"},{"type":"input_text","text":"and colors"}]}}` + "\n"
	write(t, ms.Transcript, before+sent+
		`{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"AgentMessage","id":"note","phase":"commentary","content":[{"type":"Text","text":"Checking colors"}]}}}`+"\n"+
		`{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"AgentMessage","id":"q","phase":"final_answer","delivery":"async","content":[{"type":"Text","text":"Question echo"}]}}}`+"\n"+
		`{"type":"event_msg","metadata":{"compaction_output":true},"payload":{"type":"item_completed","item":{"type":"AgentMessage","id":"internal","phase":"final_answer","content":[{"type":"Text","text":"Private summary"}]}}}`+"\n"+
		`{"type":"event_msg","timestamp":"2026-12-15T13:14:15Z","payload":{"type":"item_completed","item":{"type":"AgentMessage","id":"a","phase":"final_answer","content":[{"type":"Text","text":"Checked"},{"type":"Text","text":"both."}]}}}`+"\n")
	if seen, edited, next, err := scanCodexPasted(&mark, prompt, nil); err != nil || !seen || edited || next != int64(len(before+sent)) {
		t.Fatalf("multi-block delivery: seen=%v edited=%v offset=%d err=%v", seen, edited, next, err)
	}
	s := Server{external: &externalWatch{}}
	v, err := s.nativeAnswer(context.Background(), ms)
	if err != nil || v.Prompt == nil || v.Prompt.NativeID != "u" || v.Prompt.Text != prompt || !v.Final || v.Text != "Checked\nboth." {
		t.Errorf("native answer: prompt=%+v text=%q final=%v err=%v", v.Prompt, v.Text, v.Final, err)
	}
	if len(v.Process) != 1 || v.Process[0].Text != "Checking colors" {
		t.Errorf("missing progress in process: %+v", v.Process)
	}
	row := sessions.External{Engine: ms.Engine, ID: ms.ID, Transcript: ms.Transcript, Live: true}
	s.external.observeReply(context.Background(), &row)
	if row.TurnState != "done" || row.Reply != "Checked both." || row.ReplyAt.IsZero() {
		t.Errorf("live session state=%s reply=%q at=%v", row.TurnState, row.Reply, row.ReplyAt)
	}
}

func TestCodexMixedUserBlocksQueueEchoes(t *testing.T) {
	const prompt = "Check layout\nand colors"
	const blocks = `[{"type":"input_text","text":"Check layout"},{"type":"input_text","text":"<environment_context>private</environment_context>"},{"type":"input_text","text":"and colors"}]`
	records := func(turn string) string {
		return `{"type":"event_msg","payload":{"type":"task_started","turn_id":"` + turn + `"}}` + "\n" +
			`{"type":"response_item","payload":{"type":"message","role":"user","id":"r-` + turn + `","content":` + blocks + `}}` + "\n" +
			`{"type":"event_msg","payload":{"type":"item_completed","turn_id":"` + turn + `","item":{"type":"UserMessage","id":"p-` + turn + `","content":` + strings.ReplaceAll(blocks, "input_text", "text") + `}}}` + "\n"
	}
	done := func(turn string) string {
		return `{"type":"event_msg","payload":{"type":"task_complete","turn_id":"` + turn + `"}}` + "\n"
	}
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	mark := pastedMark{Engine: "codex", Path: path}
	previous := queueInput{Path: path, Key: queuePromptKey(prompt)}
	current := queueInput{Path: path, Key: previous.Key, Previous: []int64{0}}
	earlier := records("old") + done("old")
	write(t, path, earlier)
	if seen, edited, _, err := scanCodexPasted(&mark, prompt, []queueInput{previous}); err != nil || seen || edited || current.codexSubmitEnded() {
		t.Fatalf("previous dual echo consumed a new draft: seen=%v edited=%v err=%v", seen, edited, err)
	}
	appendQueueTranscript(t, path, records("new")+done("other"))
	if seen, edited, _, err := scanCodexPasted(&mark, prompt, []queueInput{previous}); err != nil || !seen || edited || current.codexSubmitEnded() {
		t.Fatalf("own delivery or foreign completion misclassified: seen=%v edited=%v err=%v", seen, edited, err)
	}
	appendQueueTranscript(t, path, done("new"))
	if !current.codexSubmitEnded() {
		t.Fatal("matching native turn completion missing")
	}
}

func TestCodexEventAnswerProgressOnly(t *testing.T) {
	ms := providers.ManualSession{ID: "progress", Engine: "codex", Transcript: filepath.Join(t.TempDir(), "rollout.jsonl")}
	write(t, ms.Transcript, `{"type":"session_meta","payload":{"id":"progress"}}
{"type":"response_item","payload":{"type":"message","id":"u","role":"user","content":[{"type":"input_text","text":"Check colors"}]}}
{"type":"response_item","payload":{"type":"message","id":"note","role":"assistant","phase":"commentary","content":[{"type":"output_text","text":"Blue?"}]}}
{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"AgentMessage","id":"note","phase":"commentary","content":[{"type":"Text","text":"Blue?"}]}}}
{"type":"event_msg","timestamp":"2026-12-15T13:14:15Z","payload":{"type":"task_complete"}}
`)
	s := Server{external: &externalWatch{}}
	ctx := context.Background()
	v, err := s.nativeAnswer(ctx, ms)
	if err != nil || v.Final || v.Text != "" || len(v.Process) != 1 || v.Process[0].Text != "Blue?" {
		t.Errorf("progress-only turn: %+v err=%v", v, err)
	}
	row := sessions.External{Engine: ms.Engine, ID: ms.ID, Transcript: ms.Transcript, Live: true}
	s.external.observeReply(ctx, &row)
	if row.TurnState != "done" || row.Reply != "" || row.WaitingFor != "" {
		t.Errorf("progress became a reply or pending question: state=%s reply=%q waiting=%q", row.TurnState, row.Reply, row.WaitingFor)
	}
}

func TestCodexNativeAnswerRetainsLateCommentary(t *testing.T) {
	const start = `{"type":"event_msg","timestamp":"2026-01-01T00:00:00Z","payload":{"type":"task_started","turn_id":"turn"}}` + "\n"
	const before = `{"type":"response_item","timestamp":"2026-01-01T00:00:01Z","payload":{"type":"message","id":"u","role":"user","content":"Check colors"}}` + "\n" +
		`{"type":"event_msg","timestamp":"2026-01-01T00:00:02Z","payload":{"type":"item_completed","item":{"type":"AgentMessage","id":"p1","phase":"commentary","content":"Checking colors"}}}` + "\n" +
		`{"type":"event_msg","timestamp":"2026-01-01T00:00:03Z","payload":{"type":"item_completed","item":{"type":"AgentMessage","id":"a","phase":"final_answer","content":"Colors confirmed"}}}` + "\n"
	const late = `{"type":"event_msg","timestamp":"2026-01-01T00:00:05Z","payload":{"type":"item_completed","item":{"type":"AgentMessage","id":"p2","phase":"commentary","content":"Late verification"}}}` + "\n"
	const complete = `{"type":"event_msg","timestamp":"2026-01-01T00:00:04Z","payload":{"type":"task_complete"}}` + "\n"
	const abort = `{"type":"event_msg","timestamp":"2026-01-01T00:00:04Z","payload":{"type":"turn_aborted"}}` + "\n"
	for _, tc := range []struct {
		name, start, tail string
		progress          string
		final             bool
	}{
		{"awaiting completion", start, "", "Checking colors", false},
		{"late progress during turn", start, late, "Checking colors|Late verification", false},
		{"late progress after completion", start, complete + late, "Checking colors|Late verification", true},
		{"late progress after abort", start, abort + late, "Checking colors|Late verification", false},
		{"legacy final with late progress", "", late, "Checking colors|Late verification", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ms := providers.ManualSession{ID: "progress", Engine: "codex", Transcript: filepath.Join(t.TempDir(), "rollout.jsonl")}
			write(t, ms.Transcript, `{"type":"session_meta","payload":{"id":"progress"}}`+"\n"+tc.start+before+tc.tail)
			s := Server{external: &externalWatch{}}
			v, err := s.nativeAnswer(context.Background(), ms)
			var progress []string
			for _, part := range v.Process {
				progress = append(progress, part.Text)
			}
			if err != nil || v.Text != "Colors confirmed" || v.Final != tc.final || strings.Join(progress, "|") != tc.progress {
				t.Errorf("answer=%q final=%v process=%q err=%v", v.Text, v.Final, progress, err)
			}
		})
	}
}

func TestCodexNativeAnswerMessageBoundaries(t *testing.T) {
	const meta = `{"type":"session_meta","payload":{"id":"native","source":{"subagent":{"thread_spawn":{"agent_role":"worker"}}}}}` + "\n"
	const prompt = `{"type":"response_item","payload":{"type":"message","role":"user","id":"p","content":"Again?"}}` + "\n"
	const repeat = `{"type":"response_item","payload":{"type":"message","role":"user","content":"Again?"}}` + "\n"
	const picture = `{"type":"response_item","payload":{"type":"message","role":"user","id":"pic","content":[{"type":"local_image","path":"sample.png"}]}}` + "\n"
	const injected = `{"type":"response_item","payload":{"type":"message","role":"user","id":"ctx","content":"<environment_context>hidden</environment_context>"}}` + "\n"
	const legacy = `{"type":"response_item","payload":{"type":"message","role":"assistant","phase":"final_answer","content":"Done"}}` + "\n"
	const event = `{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"AgentMessage","id":"a","phase":"final_answer","content":[{"type":"Text","text":"Done"}]}}}` + "\n"
	const nextTurn = `{"type":"event_msg","payload":{"type":"task_started","turn_id":"two"}}` + "\n"
	const old = `{"type":"response_item","payload":{"type":"message","turn_id":"one","role":"assistant","id":"old","content":"Earlier"}}` + "\n"
	const named = `{"type":"response_item","payload":{"type":"message","id":"a","role":"assistant","content":"Done"}}` + "\n"
	const second = `{"type":"event_msg","payload":{"type":"item_completed","turn_id":"two","item":{"type":"AgentMessage","phase":"final","content":"Done"}}}` + "\n"
	long := strings.Repeat("原文", 7000)
	for _, tc := range []struct{ name, records, want, status string }{
		{"paired", legacy + event, "Done", "done"},
		{"reverse pair", event + legacy, "Done", "done"},
		{"phase from event", named + event, "Done", "done"},
		{"turn from event", old + named + second, "Done", "done"},
		{"turn from anonymous event", old + second + named, "Done", "done"},
		{"missing ID between turns", old + strings.Replace(legacy, "Done", "Part", 1) + second, "Part\n\nDone", "done"},
		{"no ID", strings.Replace(legacy, "Done", long, 1), long, "done"},
		{"independent", legacy + strings.Replace(event, "Done", "More", 1), "Done\n\nMore", "done"},
		{"same source", legacy + legacy, "Done\n\nDone", "done"},
		{"different past clip", strings.Replace(legacy, "Done", long+"X", 1) + strings.Replace(event, "Done", long+"Y", 1), long + "X\n\n" + long + "Y", "done"},
		{"different IDs", strings.Replace(legacy, `"content"`, `"id":"other","content"`, 1) + event, "Done\n\nDone", "done"},
		{"different turns", strings.Replace(nextTurn, "two", "one", 1) + legacy + nextTurn + strings.Replace(event, "Done", "Next", 1), "Next", "active"},
		{"replayed prompt", event + prompt, "Done", "done"},
		{"new prompt without ID", event + repeat, "", "active"},
		{"same answer to new prompt", legacy + repeat + event, "Done", "done"},
		{"image-only prompt", legacy + picture + event, "Done", "done"},
		{"repeated context", injected + legacy + injected + event, "Done", "done"},
		{"replayed pair", legacy + event + repeat + prompt + legacy + event, "", "active"},
		{"reverse replay", event + legacy + repeat + prompt + event + legacy, "", "active"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ms := providers.ManualSession{ID: "native", Engine: "codex", Transcript: filepath.Join(t.TempDir(), "rollout.jsonl")}
			write(t, ms.Transcript, meta+prompt+tc.records)
			s := Server{external: &externalWatch{}}
			v, err := s.nativeAnswer(t.Context(), ms)
			if err != nil || v.Text != tc.want {
				t.Fatalf("answer = %.40q (%d bytes), want %d bytes, err=%v", v.Text, len(v.Text), len(tc.want), err)
			}
			a, err := s.external.turns.Snapshot(t.Context(), ms)
			if err != nil || string(a.Status) != tc.status {
				t.Fatalf("status = %v, want %s, err=%v", a.Status, tc.status, err)
			}
			if tc.want == "" {
				if v.Prompt == nil || v.Prompt.NativeID != "" {
					t.Fatalf("new prompt = %+v", v.Prompt)
				}
				if text, _, err := answerOfTurn(t.Context(), "codex", a, 0); err != nil || text != "Done" {
					t.Errorf("earlier answer = %q, err=%v", text, err)
				}
			}
		})
	}
}

func TestCodexNativeAnswerOutsideLiveWindow(t *testing.T) {
	s, m, _ := openingQueueFixture(t)
	long := strings.Repeat("原文", 7000)
	appendQueueTranscript(t, m.Transcript, `{"type":"response_item","payload":{"type":"message","role":"user","id":"u:1","content":"First?"}}
{"type":"response_item","payload":{"type":"message","role":"assistant","turn_id":"one","content":[{"type":"output_text","text":"First"},{"type":"text","text":"part"}]}}
{"type":"response_item","payload":{"type":"message","role":"assistant","content":"`+long+`"}}
{"type":"event_msg","payload":{"type":"item_completed","turn_id":"one","item":{"type":"AgentMessage","id":"a:1","phase":"final","content":"`+long+`"}}}
{"type":"response_item","payload":{"type":"message","role":"user","id":"u:2","content":"Second?"}}
{"type":"response_item","payload":{"type":"message","role":"assistant","id":"a:1","content":"replayed ID"}}
`+strings.Repeat(`{"type":"response_item","payload":{"type":"message","role":"assistant","phase":"commentary","content":"Later"}}
`, 101))
	for _, pick := range []turnPick{{N: 1}, {Prompt: "u:1"}} {
		v, err := s.agents.answer(t.Context(), m.ID, pick)
		if err != nil || v.Prompt == nil || v.Prompt.NativeID != "u:1" || !v.Final ||
			v.Turn != 1 || v.Turns != 2 || v.Text != "First\npart\n\n"+long {
			t.Fatalf("historical pick %+v: prompt=%+v turn=%d/%d final=%v text=%.40q (%d bytes), err=%v", pick, v.Prompt, v.Turn, v.Turns, v.Final, v.Text, len(v.Text), err)
		}
	}
}

func TestExternalReplyCompletionAndNativeAnswer(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, engine := range []string{"claude", "codex"} {
		t.Run(engine, func(t *testing.T) {
			e := newEnv(t)
			root := sessionRoot(t, e, "reply")
			ws := e.workspace(root)
			id := "5f0c6a7e-3333-4000-8000-000000000123"
			now := time.Now().UTC().Add(-time.Minute).Truncate(time.Second)
			file := filepath.Join(e.home, ".claude", "projects", strings.ReplaceAll(root, "/", "-"), id+".jsonl")
			if engine == "codex" {
				file = filepath.Join(e.home, ".codex", "sessions", "2026", "11", "11", "rollout-"+id+".jsonl")
			}
			write(t, file, "")
			appendRow := func(typ string, p map[string]any, at time.Time) {
				t.Helper()
				r := map[string]any{"type": typ, "timestamp": at.Format(time.RFC3339Nano)}
				for k, v := range p {
					r[k] = v
				}
				f, err := os.OpenFile(file, os.O_APPEND|os.O_WRONLY, 0600)
				if err != nil {
					t.Fatal(err)
				}
				defer f.Close()
				if err := json.NewEncoder(f).Encode(r); err != nil {
					t.Fatal(err)
				}
			}
			user := func(text string, at time.Time) {
				if engine == "claude" {
					appendRow("user", map[string]any{"sessionId": id, "cwd": root, "uuid": at.String(), "message": map[string]any{"role": "user", "content": text}}, at)
				} else {
					appendRow("event_msg", map[string]any{"payload": map[string]any{"type": "task_started", "turn_id": at.String()}}, at)
					appendRow("response_item", map[string]any{"payload": map[string]any{"type": "message", "role": "user", "id": at.String(), "content": []any{map[string]any{"type": "input_text", "text": text}}}}, at)
				}
			}
			answer := func(text string, at time.Time) {
				if engine == "claude" {
					appendRow("assistant", map[string]any{"sessionId": id, "cwd": root, "uuid": at.String(), "message": map[string]any{"role": "assistant", "stop_reason": "end_turn", "content": text}}, at)
				} else {
					appendRow("response_item", map[string]any{"payload": map[string]any{"type": "message", "role": "assistant", "id": at.String(), "phase": "final_answer", "content": []any{map[string]any{"type": "output_text", "text": text}}}}, at)
					appendRow("event_msg", map[string]any{"payload": map[string]any{"type": "task_complete"}}, at.Add(time.Millisecond))
				}
			}
			if engine == "codex" {
				appendRow("session_meta", map[string]any{"payload": map[string]any{"id": id, "cwd": root}}, now)
			}
			user("Please finish", now)
			row := sessions.External{Engine: engine, ID: id, CLI: "fake-cc", CWD: root, Transcript: file, Live: true}
			e.s.external.observeReply(context.Background(), &row)
			if row.TurnState != "working" || row.Reply != "" {
				t.Fatalf("premature completion: %+v", row)
			}
			full := "Completed. token=secret-value\n\n" + strings.Repeat("long answer\n", 2000)
			answer(full, now.Add(time.Second))
			row.Reply = ""
			e.s.external.observeReply(context.Background(), &row)
			if row.TurnState != "done" || row.Reply == "" || strings.Contains(row.Reply, "secret-value") {
				t.Fatalf("missing or unmasked summary: %+v", row)
			}
			e.s.external.mu.Lock()
			e.s.external.ready = true
			e.s.external.report = sessions.ExternalReport{Sessions: []sessions.External{row}}
			e.s.external.mu.Unlock()
			a, q, err := e.s.externalAttention()
			if err != nil || len(a) != 1 || len(q) != 0 || a[0].State != state.Done || a[0].LastReply != row.Reply {
				t.Fatal("completion not in native notification projection", a, q, err)
			}
			// Stable observation / same completion does not get a fresh identity.
			again, _, _ := e.s.externalAttention()
			if !again[0].StateStartedAt.Equal(a[0].StateStartedAt) {
				t.Fatal("completion identity changed")
			}
			var v answerView
			e.api("GET", "/api/sessions/"+id+"/answer?ws="+ws+"&engine="+engine, nil, &v)
			if v.Text != full || !v.Final || v.Prompt == nil {
				t.Fatalf("answer lost native text or turn: %+v", v)
			}
			other := e.workspace(sessionRoot(t, e, "other"))
			path := "/api/sessions/" + id + "/answer?ws=" + other + "&engine=" + engine
			if w := e.do("GET", path, nil, bearer); w.Code != http.StatusNotFound {
				t.Fatal("answer escaped workspace scope", w.Code)
			}
			e.api("GET", path+"&external=1", nil, &v)
			if v.Text != full {
				t.Fatal("explicit external read failed")
			}
			// A new question may still carry the previous native completion.
			row.Status = "waiting"
			row.Reply = ""
			e.s.external.observeReply(context.Background(), &row)
			if row.Reply != "" || row.TurnState == "done" {
				t.Fatal("permission wait announced completed reply")
			}
			row.Status = "busy"
			row.StatusAt = now.Add(10 * time.Second)
			e.s.external.observeReply(context.Background(), &row)
			if row.TurnState == "done" || row.Reply != "" {
				t.Fatal("new registry turn reused old answer")
			}
			row.Status = ""
			row.StatusAt = time.Time{}
			user("New question", now.Add(11*time.Second))
			answer("Do you want me to continue?", now.Add(12*time.Second))
			row.Reply = ""
			e.s.external.observeReply(context.Background(), &row)
			if row.Reply != "" {
				t.Fatal("question treated as completed summary")
			}
			os.Remove(file)
			e.s.external.observeReply(context.Background(), &row)
			if row.ReadError == "" || strings.Contains(row.ReadError, e.home) {
				t.Fatal("missing transcript hidden or path leaked")
			}
		})
	}
}

func (b *externalWatch) observeReply(ctx context.Context, row *sessions.External) {
	prior, _, _ := b.snapshot()
	b.readReply(ctx, row, prior)
}

func TestExternalReadErrorAfterReconnect(t *testing.T) {
	prev := sessions.External{Engine: "claude", ID: "s", PID: 42, ProcessStart: "first", Live: true,
		Transcript: filepath.Join(t.TempDir(), "missing.jsonl"), TurnState: "waiting", TurnAt: time.Unix(1, 0), WaitingFor: "Continue?", CacheTokens: 17}
	for _, change := range []string{"unchanged", "subscriber", "restart", "ended", "resume", "other record", "busy", "shell", "waiting"} {
		t.Run(change, func(t *testing.T) {
			known := prev
			row := sessions.External{Engine: prev.Engine, ID: prev.ID, PID: prev.PID, ProcessStart: prev.ProcessStart, Live: true, Transcript: prev.Transcript}
			switch change {
			case "restart":
				row.ProcessStart = "second"
			case "ended":
				row.Live = false
			case "resume":
				known.Live, known.TurnState, known.WaitingFor, known.EndedError = false, "error", "", "previous exit"
			case "other record":
				row.Transcript = filepath.Join(t.TempDir(), "missing.jsonl")
			case "busy", "shell", "waiting":
				row.Status = change
			}
			b := &externalWatch{s: &Server{agents: &agentHub{}}, report: sessions.ExternalReport{Observation: 1, Sessions: []sessions.External{known}}}
			if change == "subscriber" {
				b.subs = map[chan struct{}]string{make(chan struct{}, 1): "w"}
			}
			prior := b.publishLive(sessions.ExternalReport{Observation: 2, Sessions: []sessions.External{row}})
			if fast, _, _ := b.snapshot(); change == "subscriber" && fast.Sessions[0].TurnState != "" {
				t.Fatal("fast publication used an unverified answer")
			}
			b.readReply(t.Context(), &row, prior)
			if row.ReadError == "" {
				t.Fatal("missing read error")
			}
			if change == "unchanged" || change == "subscriber" {
				if row.TurnState != prev.TurnState || row.TurnAt != prev.TurnAt || row.WaitingFor != prev.WaitingFor {
					t.Error("lost the same source's waiting question")
				}
			} else if row.TurnState != "" || row.WaitingFor != "" || row.EndedError != "" || row.Status == "" && row.CacheTokens != 0 {
				t.Errorf("stale turn after %s: %+v", change, row)
			}
		})
	}
}

func TestExternalLiveCachedProjection(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, change := range []string{"unchanged", "busy", "session", "pid", "start", "home", "path", "replacement", "cold"} {
		t.Run(change, func(t *testing.T) {
			e := newEnv(t)
			b := e.s.external
			file := filepath.Join(e.home, "native.jsonl")
			id := "cached-native"
			at := time.Now().UTC().Add(-time.Minute).Format(time.RFC3339Nano)
			record := map[string]any{"type": "assistant", "sessionId": id, "uuid": "answer", "timestamp": at, "message": map[string]any{"role": "assistant", "content": "Finished.", "stop_reason": "end_turn", "usage": map[string]any{"input_tokens": 17}}}
			data, err := json.Marshal(record)
			if err != nil {
				t.Fatal(err)
			}
			write(t, file, string(data)+"\n")
			row := sessions.External{Engine: "claude", ID: id, PID: 42, ProcessStart: "kernel-start", Home: e.home, Transcript: file, Live: true, Status: "idle"}
			known := row
			if change != "cold" {
				b.observeReply(context.Background(), &known)
				if known.Reply == "" || known.CacheExpiresAt.IsZero() {
					t.Fatalf("native projection did not warm: %+v", known)
				}
			} else {
				known.Reply = "old projection without a current parser"
				known.CacheExpiresAt = time.Now().Add(time.Minute)
			}
			b.report = sessions.ExternalReport{Observation: 1, Supported: true, Sessions: []sessions.External{known}}
			b.subs[make(chan struct{}, 1)] = "fixture"
			switch change {
			case "busy":
				row.Status = "busy"
			case "session":
				row.ID = "another-session"
			case "pid":
				row.PID++
			case "start":
				row.ProcessStart = "restarted"
			case "home":
				row.Home = filepath.Join(e.home, "another-home")
			case "path":
				row.Transcript = file + ".another-home"
				write(t, row.Transcript, string(data)+"\n")
			case "replacement":
				info, err := os.Stat(file)
				if err != nil {
					t.Fatal(err)
				}
				write(t, file+".replacement", string(data)+"\n")
				if err := os.Chtimes(file+".replacement", info.ModTime(), info.ModTime()); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(file+".replacement", file); err != nil {
					t.Fatal(err)
				}
			}
			b.publishLive(sessions.ExternalReport{Observation: 2, Supported: true, Sessions: []sessions.External{row}})
			got, _, _ := b.snapshot()
			r := got.Sessions[0]
			if change == "unchanged" {
				if r.Reply != known.Reply || !r.CacheExpiresAt.Equal(known.CacheExpiresAt) || r.CacheTokens != known.CacheTokens {
					t.Fatalf("unchanged fast publication dropped verified projection: %+v", r)
				}
			} else if r.Reply != "" {
				t.Fatalf("fast publication reused a reply after %s: %+v", change, r)
			}
			if change == "busy" {
				if r.TurnState != "" || r.CacheExpiresAt.IsZero() {
					t.Fatalf("registry must override the cached completion: %+v", r)
				}
			} else if change != "unchanged" && !r.CacheExpiresAt.IsZero() {
				t.Fatalf("fast publication borrowed cache from an unverified source after %s: %+v", change, r)
			}
			if change == "cold" {
				if _, ready := b.turns.Cached(providers.ManualSession{Engine: row.Engine, ID: row.ID, Transcript: row.Transcript}); ready {
					t.Fatal("fast publication started a cold parser")
				}
			}
		})
	}
}
