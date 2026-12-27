package providers

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
)

func nativeTurnFixture(t *testing.T, engine string) (ManualSession, func(...map[string]any)) {
	t.Helper()
	s := ManualSession{Engine: engine, ID: "5f0c6a7e-3333-4000-8000-000000000122", Transcript: filepath.Join(t.TempDir(), "record.jsonl")}
	appendRecords := func(records ...map[string]any) {
		t.Helper()
		f, err := os.OpenFile(s.Transcript, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		for _, r := range records {
			if err := json.NewEncoder(f).Encode(r); err != nil {
				t.Fatal(err)
			}
		}
	}
	if engine == "codex" {
		appendRecords(map[string]any{"type": "session_meta", "payload": map[string]any{"id": s.ID}})
	}
	return s, appendRecords
}

func TestCodexMixedUserBlocksLive(t *testing.T) {
	s, add := nativeTurnFixture(t, "codex")
	var tails NativeTurns
	snapshot := func() model.Agent {
		t.Helper()
		a, err := tails.Snapshot(context.Background(), s)
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	add(call("q", "request_user_input_async", object{"questions": []any{object{"title": "Which color?"}}}, 1),
		native("event_msg", object{"type": "task_complete"}, 2),
		ledgerTurnRecord("codex", "blank", " \n ", 3))
	if a := snapshot(); a.Status != model.Done || a.Ask == nil {
		t.Errorf("blank user block resumed a completed turn: status=%s ask=%+v", a.Status, a.Ask)
	}

	add(native("response_item", object{"type": "message", "role": "user", "id": "u", "content": []any{
		object{"type": "input_text", "text": "<environment_context>cwd=/work</environment_context>"},
		object{"type": "input_text", "text": "Use blue"},
		object{"type": "input_text", "text": "<send_user_message_question_reply>blue</send_user_message_question_reply>"},
		object{"type": "input_text", "text": "on the chart"},
	}}, 4))
	if a := snapshot(); a.Status != model.Active || a.Ask != nil || len(a.UserTurns) != 1 || a.UserTurns[0].NativeID != "u" || a.UserTurns[0].Text != "Use blue\non the chart" {
		t.Fatalf("mixed async reply: status=%s ask=%+v turns=%+v", a.Status, a.Ask, a.UserTurns)
	}
	add(native("event_msg", object{"type": "item_completed", "item": object{
		"type": "AgentMessage", "id": "a", "phase": "final_answer", "content": []any{object{"type": "Text", "text": "Updated"}},
	}}, 5))
	if a := snapshot(); a.Status != model.Done || len(a.Entries) == 0 || a.Entries[len(a.Entries)-1].Text != "Updated" {
		t.Fatalf("event-only answer: status=%s entries=%+v", a.Status, a.Entries)
	}
	add(native("response_item", object{"type": "message", "role": "user", "id": "picture", "content": []any{
		object{"type": "input_text", "text": "<image>"}, object{"type": "local_image", "path": "/work/a.png"}, object{"type": "input_text", "text": "</image>"},
	}}, 6))
	if a := snapshot(); a.Status != model.Active || len(a.UserTurns) != 1 {
		t.Fatalf("image-only turn: status=%s turns=%+v", a.Status, a.UserTurns)
	}
}

func TestCodexQuotedAsyncReplyAcrossBlocks(t *testing.T) {
	const example = `<send_user_message_question_reply>[{"questionItemId":["request_user_input_async","second",0],"answer":"quoted example"}]</send_user_message_question_reply>`
	user := func(id string, second int, texts ...string) object {
		blocks := make([]any, 0, len(texts))
		for _, text := range texts {
			blocks = append(blocks, object{"type": "input_text", "text": text})
		}
		return native("response_item", object{"type": "message", "role": "user", "id": id, "content": blocks}, second)
	}
	for _, tc := range []struct {
		name   string
		blocks []string
	}{
		{"backticks", []string{"Log example:\n```text", example, "```\nExplain this."}},
		{"tildes", []string{"Log example:\n~~~~text", "~~~", example, "~~~~"}},
		{"blockquote", []string{"Log example:", "> " + example}},
		{"indented code", []string{"Log example:\n", "    " + example}},
		{"incomplete envelope", []string{strings.TrimSuffix(example, codexQuestionReplyClose)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ms, add := nativeTurnFixture(t, "codex")
			var tails NativeTurns
			ctx := context.Background()
			ask := func(id string, second int) object {
				return call(id, "request_user_input_async", object{"questions": []any{object{"title": "Use blue?"}}}, second)
			}
			add(ask("first", 1), ask("second", 2), user("late-first", 3, strings.Replace(example, `"second"`, `"first"`, 1)))
			add(user("literal", 4, tc.blocks...))
			want := strings.Join(tc.blocks, "\n")
			a, err := tails.Snapshot(ctx, ms)
			if err != nil || a.Ask == nil || a.Ask.ID != "second" || len(a.UserTurns) != 1 || a.UserTurns[0].Text != want {
				t.Errorf("quoted reply changed the live turn: ask=%+v turns=%+v err=%v", a.Ask, a.UserTurns, err)
			}
			if seen, edited, _, err := SawPromptOrAny("codex", ms.Transcript, 0, want); err != nil || !seen || edited {
				t.Errorf("quoted reply lost from delivery: seen=%v edited=%v err=%v", seen, edited, err)
			}
			add(user("actual-reply", 5, example))
			a, err = tails.Snapshot(ctx, ms)
			if err != nil || a.Ask != nil || len(a.UserTurns) != 1 {
				t.Errorf("native reply transition: ask=%+v turns=%+v err=%v", a.Ask, a.UserTurns, err)
			}
		})
	}
}

func TestCodexEventAnswerSettlesUserReply(t *testing.T) {
	for name, parse := range map[string]func(*codexCollector, string, string) error{"wire": (*codexCollector).parse, "object": codexParseReference} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "rollout.jsonl")
			event := native("event_msg", object{"type": "item_completed", "item": object{
				"type": "AgentMessage", "id": "a", "phase": "final", "content": "Updated",
			}}, 4)
			writeLines(t, path, codexMeta("root", "", ""),
				native("event_msg", object{"type": "task_started", "turn_id": "t"}, 1),
				call("q", "request_user_input_async", object{"questions": []any{object{"title": "Which color?"}}}, 2),
				ledgerTurnRecord("codex", "u", "Use blue", 3), event)
			c := newCodexCollector(model.Agent{ID: "root"})
			if err := parse(c, path, "root"); err != nil {
				t.Fatal(err)
			}
			if a := c.agents["root"]; a.Status != model.Active || a.Ask != nil {
				t.Errorf("final event after user answer: status=%s ask=%+v", a.Status, a.Ask)
			}
			if entries := c.agents["root"].Entries; len(entries) == 0 || entries[len(entries)-1].Text != "Updated" {
				t.Errorf("string event answer missing: %+v", entries)
			}
		})
	}
}

func TestNativeTurnsBoundedIncrementalAndRotation(t *testing.T) {
	for _, engine := range []string{"claude", "codex"} {
		t.Run(engine, func(t *testing.T) {
			s, appendRecords := nativeTurnFixture(t, engine)
			now := time.Now().UTC().Truncate(time.Second)
			records := func(role, text, id string, at time.Time, final bool) map[string]any {
				if engine == "claude" {
					stop := ""
					if final {
						stop = "end_turn"
					}
					return map[string]any{"type": role, "uuid": id, "sessionId": s.ID, "timestamp": at.Format(time.RFC3339Nano), "message": map[string]any{"role": role, "content": text, "stop_reason": stop}}
				}
				phase := ""
				if final {
					phase = "final_answer"
				}
				return map[string]any{"type": "response_item", "timestamp": at.Format(time.RFC3339Nano), "payload": map[string]any{"type": "message", "id": id, "role": role, "phase": phase, "content": []any{map[string]any{"type": "output_text", "text": text}}}}
			}
			// Sparse prefix proves that bootstrap is bounded even for giant files.
			f, err := os.OpenFile(s.Transcript, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.Seek(64<<20, 0); err != nil {
				t.Fatal(err)
			}
			// O_APPEND ignores Seek for writes: use Truncate to create a sparse body.
			if err := f.Truncate(64 << 20); err != nil {
				t.Fatal(err)
			}
			f.Close()
			appendRecords(records("user", "first prompt", "u1", now, false), records("assistant", strings.Repeat("长回答", 6000), "a1", now.Add(time.Second), true))
			var tails NativeTurns
			lead, err := tails.Snapshot(context.Background(), s)
			if err != nil {
				t.Fatal(err)
			}
			// A Codex tail bootstrap waits for the authoritative task_complete.
			if engine == "codex" {
				appendRecords(map[string]any{"type": "event_msg", "timestamp": now.Add(2 * time.Second).Format(time.RFC3339Nano), "payload": map[string]any{"type": "task_complete"}})
				lead, err = tails.Snapshot(context.Background(), s)
			}
			if err != nil || lead.Status != model.Done {
				t.Fatalf("completion: %s %v", lead.Status, err)
			}
			key := s.Engine + "\x00" + s.ID + "\x00" + s.Transcript
			cached := tails.tails[key]
			read := cached.bytesRead
			if read > NativeTurnBytes+1024 {
				t.Fatalf("unbounded bootstrap: %d", read)
			}
			for i := 0; i < 3; i++ {
				if _, err := tails.Snapshot(context.Background(), s); err != nil {
					t.Fatal(err)
				}
			}
			if tails.tails[key] != cached || tails.tails[key].bytesRead != read {
				t.Fatal("quiet transcript was reread")
			}
			full, err := AnswerTextsTail(context.Background(), engine, s.Transcript, []string{"a1"})
			if err != nil || len(full["a1"]) != len(strings.Repeat("长回答", 6000)) {
				t.Fatal("full answer was clipped", err)
			}
			appendRecords(records("user", "next prompt", "u2", now.Add(3*time.Second), false))
			lead, err = tails.Snapshot(context.Background(), s)
			if err != nil || lead.Status != model.Active || tails.tails[key].bytesRead-read > 1024 {
				t.Fatal("append was not incremental", lead.Status, err)
			}
			// An incomplete record must not announce completion.
			line, _ := json.Marshal(records("assistant", "second answer", "a2", now.Add(4*time.Second), true))
			f, _ = os.OpenFile(s.Transcript, os.O_APPEND|os.O_WRONLY, 0600)
			f.Write(line)
			f.Close()
			lead, _ = tails.Snapshot(context.Background(), s)
			if lead.Status != model.Active {
				t.Fatal("partial record completed a turn")
			}
			partial := tails.tails[key].bytesRead
			if _, err := tails.Snapshot(t.Context(), s); err != nil || tails.tails[key].bytesRead != partial {
				t.Fatalf("unchanged partial record reread %d bytes: %v", tails.tails[key].bytesRead-partial, err)
			}
			f, _ = os.OpenFile(s.Transcript, os.O_APPEND|os.O_WRONLY, 0600)
			f.WriteString("\n")
			f.Close()
			if engine == "codex" {
				appendRecords(map[string]any{"type": "event_msg", "timestamp": now.Add(5 * time.Second).Format(time.RFC3339Nano), "payload": map[string]any{"type": "task_complete"}})
			}
			lead, _ = tails.Snapshot(context.Background(), s)
			if lead.Status != model.Done {
				t.Fatal("complete appended answer missing")
			}
			replacement := s.Transcript + ".new"
			if engine == "codex" {
				b, _ := json.Marshal(map[string]any{"type": "session_meta", "payload": map[string]any{"id": s.ID}})
				os.WriteFile(replacement, append(b, '\n'), 0600)
			} else {
				os.WriteFile(replacement, nil, 0600)
			}
			os.Rename(replacement, s.Transcript)
			appendRecords(records("user", "replacement", "u3", now.Add(6*time.Second), false))
			lead, err = tails.Snapshot(context.Background(), s)
			if err != nil || lead.Status != model.Active || len(lead.UserTurns) != 1 {
				t.Fatal("replacement retained old turn", err)
			}
		})
	}
}

func TestNativeTurnsRestoredMtime(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	// Exercise each reader independently so a slower first read in another
	// reader cannot hide a rewrite in the same filesystem clock tick.
	for _, reader := range []string{"native", "managed", "manual"} {
		t.Run(reader, func(t *testing.T) {
			s, _ := nativeTurnFixture(t, "codex")
			mtime := time.Unix(1700000000, 0)
			var tails NativeTurns
			var loader Loader
			var manual ManualTails
			t.Cleanup(manual.Close)
			for _, want := range []string{"old", "new"} {
				writeLines(t, s.Transcript, codexMeta(s.ID, "", ""), native("response_item", object{
					"type": "message", "role": "assistant", "id": "a", "phase": "final_answer",
					"content": []any{object{"type": "output_text", "text": want}},
				}, 1))
				if err := os.Chtimes(s.Transcript, mtime, mtime); err != nil {
					t.Fatal(err)
				}
				var agent model.Agent
				switch reader {
				case "native":
					if _, ready := tails.Cached(s); ready {
						t.Error("published cached reply after equal-size in-place rewrite")
					}
					var err error
					agent, err = tails.Snapshot(t.Context(), s)
					if err != nil {
						t.Fatal(err)
					}
				case "managed":
					m := model.Manifest{ID: "rewrite", NativeHome: filepath.Dir(s.Transcript), Profile: model.Profile{Engine: s.Engine}, RootSessionID: s.ID, Transcript: s.Transcript}
					if want == "new" {
						if _, ok := loader.Refresh(m); ok {
							t.Error("managed refresh accepted rewritten transcript")
						}
					}
					agent = loader.Load(m).Agents[0]
				case "manual":
					agent = waitManual(t, &manual, s).Agents[0]
				}
				if len(agent.Entries) != 1 || agent.Entries[0].Text != want {
					t.Fatalf("snapshot, want %q: %+v", want, agent.Entries)
				}
			}
		})
	}
}

func TestCodexNativeCachesFollowIdentity(t *testing.T) {
	for name, write := range map[string]func(*testing.T, string, ...any){"rewrite": writeLines, "replace": replaceFile} {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			s := ManualSession{Engine: "codex", ID: "one", Transcript: filepath.Join(home, "rollout.jsonl")}
			index := filepath.Join(home, "session_index.jsonl")
			mtime := time.Unix(1700000000, 0)
			update := func(id, title string) {
				t.Helper()
				write(t, s.Transcript, codexMeta(id, "", ""))
				write(t, index, object{"id": s.ID, "thread_name": title})
				for _, path := range []string{s.Transcript, index} {
					if err := os.Chtimes(path, mtime, mtime); err != nil {
						t.Fatal(err)
					}
				}
			}
			update("one", "old")
			var tails NativeTurns
			if _, err := tails.Snapshot(t.Context(), s); err != nil {
				t.Fatal(err)
			}
			if got := codexThreadTitle(home, s.ID); got != "old" {
				t.Fatalf("initial title = %q", got)
			}
			update("two", "new")
			if _, err := tails.Snapshot(t.Context(), s); err == nil {
				t.Error("old session accepted a different thread")
			}
			if meta, ok := readCodexRoot(s.Transcript); !ok || meta.ID != "two" {
				t.Errorf("stale root ID = %q", meta.ID)
			}
			if got := codexThreadTitle(home, s.ID); got != "new" {
				t.Errorf("stale native title = %q", got)
			}
		})
	}
}

func TestNativeTurnsReportsMalformedRecords(t *testing.T) {
	s, add := nativeTurnFixture(t, "claude")
	add(map[string]any{"type": "user", "sessionId": s.ID, "uuid": "u", "timestamp": time.Now().UTC().Format(time.RFC3339Nano), "message": map[string]any{"role": "user", "content": "prompt"}})
	f, err := os.OpenFile(s.Transcript, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString("{broken\n")
	f.Close()
	var tails NativeTurns
	if _, err := tails.Snapshot(context.Background(), s); err == nil {
		t.Fatal("malformed native record silently ignored")
	}
}

func TestNativeTurnsCachedAfterFailedRead(t *testing.T) {
	for _, mode := range []string{"cold", "replacement", "append", "cancelled"} {
		t.Run(mode, func(t *testing.T) {
			s, add := nativeTurnFixture(t, "claude")
			add(map[string]any{"type": "assistant", "sessionId": s.ID, "uuid": "answer", "timestamp": "2026-11-12T00:00:00Z", "message": map[string]any{"role": "assistant", "content": "Finished.", "stop_reason": "end_turn"}})
			good, err := os.ReadFile(s.Transcript)
			if err != nil {
				t.Fatal(err)
			}
			var tails NativeTurns
			if mode == "replacement" || mode == "append" {
				if _, err := tails.Snapshot(context.Background(), s); err != nil {
					t.Fatal(err)
				}
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if mode == "cancelled" {
				cancel()
			} else {
				path := s.Transcript
				if mode == "replacement" {
					path += ".replacement"
				}
				if err := os.WriteFile(path, append(append([]byte(nil), good...), []byte("{broken\n")...), 0600); err != nil {
					t.Fatal(err)
				}
				if path != s.Transcript {
					if err := os.Rename(path, s.Transcript); err != nil {
						t.Fatal(err)
					}
				}
			}
			if _, err := tails.Snapshot(ctx, s); err == nil {
				t.Fatal("failed native read was accepted")
			}
			if lead, ready := tails.Cached(s); ready {
				t.Fatalf("failed %s read published cached state %s", mode, lead.Status)
			}
			if err := os.WriteFile(s.Transcript, good, 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := tails.Snapshot(context.Background(), s); err != nil {
				t.Fatal(err)
			}
			if lead, ready := tails.Cached(s); !ready || lead.Status != model.Done {
				t.Fatalf("successful recovery missing: ready=%v status=%s", ready, lead.Status)
			}
		})
	}
}

func TestNativeTurnsCached(t *testing.T) {
	for _, change := range []string{"unchanged", "cold", "session", "engine", "home", "append", "same-size-rewrite", "replacement", "removed", "parser-busy"} {
		t.Run(change, func(t *testing.T) {
			s, add := nativeTurnFixture(t, "claude")
			add(map[string]any{"type": "assistant", "sessionId": s.ID, "uuid": "answer", "timestamp": "2026-11-12T00:00:00Z", "message": map[string]any{"role": "assistant", "content": "Finished.", "stop_reason": "end_turn", "usage": map[string]any{"input_tokens": 17}}})
			var tails NativeTurns
			if change != "cold" {
				if _, err := tails.Snapshot(context.Background(), s); err != nil {
					t.Fatal(err)
				}
			}
			switch change {
			case "session":
				s.ID = "another-session"
			case "engine":
				s.Engine = "codex"
			case "home":
				file := filepath.Join(t.TempDir(), "copy.jsonl")
				data, err := os.ReadFile(s.Transcript)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(file, data, 0600); err != nil {
					t.Fatal(err)
				}
				s.Transcript = file
			case "append":
				add(map[string]any{"type": "user", "sessionId": s.ID, "message": map[string]any{"role": "user", "content": "next"}})
			case "same-size-rewrite":
				info, err := os.Stat(s.Transcript)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.Chtimes(s.Transcript, info.ModTime(), info.ModTime().Add(time.Second)); err != nil {
					t.Fatal(err)
				}
			case "replacement":
				info, err := os.Stat(s.Transcript)
				if err != nil {
					t.Fatal(err)
				}
				data, err := os.ReadFile(s.Transcript)
				if err != nil {
					t.Fatal(err)
				}
				file := s.Transcript + ".replacement"
				if err := os.WriteFile(file, data, 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.Chtimes(file, info.ModTime(), info.ModTime()); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(file, s.Transcript); err != nil {
					t.Fatal(err)
				}
			case "removed":
				if err := os.Remove(s.Transcript); err != nil {
					t.Fatal(err)
				}
			case "parser-busy":
				tails.mu.Lock()
				defer tails.mu.Unlock()
			}
			lead, ready := tails.Cached(s)
			if ready != (change == "unchanged") {
				t.Fatalf("cached readiness after %s = %v", change, ready)
			}
			if ready && (lead.Status != model.Done || lead.Usage.Context != 17 || lead.Usage.Cache == nil) {
				t.Fatalf("verified native result missing: %+v", lead)
			}
			if change == "cold" && len(tails.tails) != 0 {
				t.Fatal("fast cache lookup started a cold reader")
			}
		})
	}
}

func TestNativeTurnsOversizedTailRecords(t *testing.T) {
	now := time.Date(2026, 11, 15, 10, 0, 0, 0, time.UTC)
	appendRaw := func(t *testing.T, path string, data []byte) {
		t.Helper()
		f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write(data); err != nil {
			f.Close()
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
	}
	makeDoneRecord := func(engine, sessionID, id string, at time.Time) []byte {
		var rec map[string]any
		if engine == "claude" {
			rec = map[string]any{
				"type": "assistant", "uuid": id, "sessionId": sessionID,
				"timestamp": at.Format(time.RFC3339Nano),
				"message":   map[string]any{"role": "assistant", "content": "done " + id, "stop_reason": "end_turn"},
			}
		} else {
			rec = map[string]any{
				"type": "event_msg", "timestamp": at.Format(time.RFC3339Nano),
				"payload": map[string]any{"type": "task_complete"},
			}
		}
		b, _ := json.Marshal(rec)
		return append(b, '\n')
	}
	makeActiveRecord := func(engine, sessionID, id string, at time.Time) []byte {
		var rec map[string]any
		if engine == "claude" {
			rec = map[string]any{
				"type": "user", "uuid": id, "sessionId": sessionID,
				"timestamp": at.Format(time.RFC3339Nano),
				"message":   map[string]any{"role": "user", "content": "prompt " + id},
			}
		} else {
			rec = map[string]any{
				"type": "event_msg", "timestamp": at.Format(time.RFC3339Nano),
				"payload": map[string]any{"type": "task_started", "turn_id": id},
			}
		}
		b, _ := json.Marshal(rec)
		return append(b, '\n')
	}

	for _, engine := range []string{"claude", "codex"} {
		t.Run(engine+"/multiChunkInProgressAndCompletion", func(t *testing.T) {
			s, _ := nativeTurnFixture(t, engine)
			key := s.Engine + "\x00" + s.ID + "\x00" + s.Transcript
			var tails NativeTurns

			// Chunk 1: >2 MiB without a trailing newline (giant record still streaming).
			chunk1 := `{"type":"progress","payload":"` + strings.Repeat("a", NativeTurnBytes+64<<10)
			appendRaw(t, s.Transcript, []byte(chunk1))
			if _, err := tails.Snapshot(context.Background(), s); err != nil {
				t.Fatalf("chunk 1 snapshot failed: %v", err)
			}
			if !tails.tails[key].skipLine {
				t.Fatal("expected skipLine=true after >2 MiB partial line without newline")
			}
			bytesAfter1 := tails.tails[key].bytesRead

			// Chunk 2: another 32 KiB fragment still without newline (must not decode fragment!).
			appendRaw(t, s.Transcript, []byte(strings.Repeat("b", 32<<10)))
			if _, err := tails.Snapshot(context.Background(), s); err != nil {
				t.Fatalf("chunk 2 snapshot failed: %v", err)
			}
			if !tails.tails[key].skipLine {
				t.Fatal("expected skipLine=true after second partial chunk")
			}
			if delta := tails.tails[key].bytesRead - bytesAfter1; delta != 32<<10 {
				t.Fatalf("chunk 2 bytesRead delta = %d, want %d", delta, 32<<10)
			}

			// Chunk 3: closes the giant JSON line with `"}` + `\n` and appends a valid completion record.
			tailClose := append([]byte(`"}`+"\n"), makeDoneRecord(engine, s.ID, "a1", now)...)
			appendRaw(t, s.Transcript, tailClose)
			lead, err := tails.Snapshot(context.Background(), s)
			if err != nil {
				t.Fatalf("chunk 3 completion snapshot failed: %v", err)
			}
			if tails.tails[key].skipLine {
				t.Fatal("expected skipLine=false after terminating newline")
			}
			if lead.Status != model.Done {
				t.Fatalf("status after completion = %s, want Done", lead.Status)
			}
		})

		t.Run(engine+"/completeGiantAtEOFQuietNoRereadAndSmallAppend", func(t *testing.T) {
			s, _ := nativeTurnFixture(t, engine)
			key := s.Engine + "\x00" + s.ID + "\x00" + s.Transcript
			var tails NativeTurns

			// Complete >2 MiB record whose only '\n' is at EOF.
			giant := `{"type":"progress","payload":"` + strings.Repeat("z", NativeTurnBytes+64<<10) + "\"}\n"
			appendRaw(t, s.Transcript, []byte(giant))
			if _, err := tails.Snapshot(context.Background(), s); err != nil {
				t.Fatalf("initial snapshot failed: %v", err)
			}
			st := tails.tails[key]
			info, err := os.Stat(s.Transcript)
			if err != nil {
				t.Fatal(err)
			}
			if st.offset != info.Size() || st.skipLine {
				t.Fatalf("after giant EOF record: offset=%d size=%d skipLine=%v", st.offset, info.Size(), st.skipLine)
			}
			bytesRead1 := st.bytesRead

			// Repeated quiet polls must do ZERO disk reads (no reset/2 MiB reread).
			for i := 0; i < 3; i++ {
				if _, err := tails.Snapshot(context.Background(), s); err != nil {
					t.Fatalf("quiet poll %d failed: %v", i, err)
				}
			}
			if st.bytesRead != bytesRead1 {
				t.Fatalf("quiet polls reread disk: bytesRead %d -> %d", bytesRead1, st.bytesRead)
			}

			// Small incremental append must read only the small record, not 2 MiB.
			small := makeActiveRecord(engine, s.ID, "u-small", now)
			appendRaw(t, s.Transcript, small)
			lead, err := tails.Snapshot(context.Background(), s)
			if err != nil {
				t.Fatalf("small append snapshot failed: %v", err)
			}
			if lead.Status != model.Active {
				t.Fatalf("status = %s, want Active", lead.Status)
			}
			if delta := st.bytesRead - bytesRead1; delta != int64(len(small)) {
				t.Fatalf("small append bytesRead delta = %d, want %d", delta, len(small))
			}
		})

		t.Run(engine+"/giantPlusPartialTrailingLine", func(t *testing.T) {
			s, _ := nativeTurnFixture(t, engine)
			key := s.Engine + "\x00" + s.ID + "\x00" + s.Transcript
			var tails NativeTurns

			giant := `{"type":"progress","payload":"` + strings.Repeat("x", NativeTurnBytes+32<<10) + "\"}\n"
			fullRec := makeDoneRecord(engine, s.ID, "a-trail", now)
			splitAt := len(fullRec) / 2
			appendRaw(t, s.Transcript, append([]byte(giant), fullRec[:splitAt]...))

			lead, err := tails.Snapshot(context.Background(), s)
			if err != nil {
				t.Fatalf("snapshot with partial trailing line failed: %v", err)
			}
			if lead.Status == model.Done {
				t.Fatal("partial trailing line prematurely completed turn")
			}
			st := tails.tails[key]
			if st.skipLine {
				t.Fatal("skipLine should be false once giant record's newline was passed")
			}
			bytesBefore := st.bytesRead

			// Complete the trailing line: reads only the trailing record from its line boundary.
			appendRaw(t, s.Transcript, fullRec[splitAt:])
			lead, err = tails.Snapshot(context.Background(), s)
			if err != nil {
				t.Fatalf("completing trailing line failed: %v", err)
			}
			if lead.Status != model.Done {
				t.Fatalf("status after trailing line completion = %s, want Done", lead.Status)
			}
			if delta := st.bytesRead - bytesBefore; delta != int64(len(fullRec)) {
				t.Fatalf("trailing completion reread %d bytes, want %d", delta, len(fullRec))
			}
		})

		t.Run(engine+"/replacementAndTruncationWhileSkipping", func(t *testing.T) {
			// Subcase 1: file replacement while skipLine == true.
			s, _ := nativeTurnFixture(t, engine)
			key := s.Engine + "\x00" + s.ID + "\x00" + s.Transcript
			var tails NativeTurns

			appendRaw(t, s.Transcript, []byte(`{"type":"progress","payload":"`+strings.Repeat("r", NativeTurnBytes+32<<10)))
			if _, err := tails.Snapshot(context.Background(), s); err != nil {
				t.Fatal(err)
			}
			if !tails.tails[key].skipLine {
				t.Fatal("expected skipLine=true before replacement")
			}
			repl := s.Transcript + ".new"
			var replContent []byte
			if engine == "codex" {
				b, _ := json.Marshal(map[string]any{"type": "session_meta", "payload": map[string]any{"id": s.ID}})
				replContent = append(b, '\n')
			}
			replContent = append(replContent, makeActiveRecord(engine, s.ID, "u-repl", now)...)
			if err := os.WriteFile(repl, replContent, 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(repl, s.Transcript); err != nil {
				t.Fatal(err)
			}
			lead, err := tails.Snapshot(context.Background(), s)
			if err != nil {
				t.Fatalf("snapshot after replacement while skipLine=true failed: %v", err)
			}
			if tails.tails[key].skipLine {
				t.Fatal("skipLine was not cleared on file replacement")
			}
			if lead.Status != model.Active {
				t.Fatalf("status after replacement = %s, want Active", lead.Status)
			}

			// Subcase 2: in-place truncation while skipLine == true.
			appendRaw(t, s.Transcript, []byte(`{"type":"progress","payload":"`+strings.Repeat("t", NativeTurnBytes+32<<10)))
			if _, err := tails.Snapshot(context.Background(), s); err != nil {
				t.Fatal(err)
			}
			if !tails.tails[key].skipLine {
				t.Fatal("expected skipLine=true before truncation")
			}
			var truncContent []byte
			if engine == "codex" {
				b, _ := json.Marshal(map[string]any{"type": "session_meta", "payload": map[string]any{"id": s.ID}})
				truncContent = append(b, '\n')
			}
			truncContent = append(truncContent, makeDoneRecord(engine, s.ID, "a-trunc", now.Add(time.Second))...)
			if err := os.WriteFile(s.Transcript, truncContent, 0600); err != nil {
				t.Fatal(err)
			}
			lead, err = tails.Snapshot(context.Background(), s)
			if err != nil {
				t.Fatalf("snapshot after truncation while skipLine=true failed: %v", err)
			}
			if tails.tails[key].skipLine {
				t.Fatal("skipLine was not cleared on truncation")
			}
			if lead.Status != model.Done {
				t.Fatalf("status after truncation = %s, want Done", lead.Status)
			}
		})
	}
}

func TestNativeTurnsStaleRetention12h(t *testing.T) {
	sKeep, addKeep := nativeTurnFixture(t, "claude")
	sOld, addOld := nativeTurnFixture(t, "claude")
	sNew, addNew := nativeTurnFixture(t, "claude")
	rec := func(id string) map[string]any {
		return map[string]any{"type": "assistant", "uuid": "a-" + id, "sessionId": id, "timestamp": "2026-11-12T00:00:00Z", "message": map[string]any{"role": "assistant", "content": "ok", "stop_reason": "end_turn"}}
	}
	addKeep(rec(sKeep.ID))
	addOld(rec(sOld.ID))
	addNew(rec(sNew.ID))

	var tails NativeTurns
	if _, err := tails.Snapshot(context.Background(), sKeep); err != nil {
		t.Fatal(err)
	}
	if _, err := tails.Snapshot(context.Background(), sOld); err != nil {
		t.Fatal(err)
	}
	kKeep := sKeep.Engine + "\x00" + sKeep.ID + "\x00" + sKeep.Transcript
	kOld := sOld.Engine + "\x00" + sOld.ID + "\x00" + sOld.Transcript
	tails.mu.Lock()
	tails.tails[kKeep].used = time.Now().Add(-time.Hour)
	tails.tails[kOld].used = time.Now().Add(-nativeTurnStaleAge - time.Minute)
	tails.mu.Unlock()

	if _, err := tails.Snapshot(context.Background(), sNew); err != nil {
		t.Fatal(err)
	}
	tails.mu.Lock()
	_, keepExists := tails.tails[kKeep]
	_, oldExists := tails.tails[kOld]
	tails.mu.Unlock()
	if !keepExists {
		t.Fatal("external native turn idle for 1h was evicted early under 12h threshold")
	}
	if oldExists {
		t.Fatal("external native turn idle past 12h was not evicted")
	}
}
