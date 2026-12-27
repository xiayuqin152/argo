package providers

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"loom/internal/agent/model"
)

func writeJSONL(t *testing.T, records []any, tail string) string {
	t.Helper()
	var b strings.Builder
	for _, r := range records {
		line, _ := json.Marshal(r)
		b.Write(line)
		b.WriteByte('\n')
	}
	b.WriteString(tail)
	path := filepath.Join(t.TempDir(), "s.jsonl")
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// FT2-02: the full native text, whatever chunk boundary cuts a record or a
// multi-byte character, never a record that only mentions the id, never a
// record still being written, past a record too large to buffer.
func TestAnswerTexts(t *testing.T) {
	long := "## 结论\n\n" + strings.Repeat("限流根因在 `rate.go:42`，", 1300) // > 12000 runes
	claude := writeJSONL(t, []any{
		map[string]any{"type": "user", "uuid": "u1", "message": map[string]any{"role": "user", "content": "查一下"}},
		map[string]any{"type": "assistant", "uuid": "a1", "message": map[string]any{"content": []any{map[string]any{"type": "text", "text": long}}}},
		map[string]any{"type": "user", "uuid": "t1", "parentUuid": "a1", "message": map[string]any{"content": []any{map[string]any{"type": "tool_result", "content": "a1 a2"}}}},
		map[string]any{"type": "user", "uuid": "big", "toolUseResult": strings.Repeat("x", 100<<10)},
		map[string]any{"type": "assistant", "uuid": "a2", "message": map[string]any{"content": "尾"}},
	}, `{"type":"assistant","uuid":"a3","message":{"content":"写到一半`)
	codex := writeJSONL(t, []any{
		map[string]any{"type": "response_item", "payload": map[string]any{"type": "message", "role": "assistant", "id": "m1", "content": []any{map[string]any{"type": "output_text", "text": long}}}},
		map[string]any{"type": "event_msg", "payload": map[string]any{"type": "item_completed", "item": map[string]any{"type": "AgentMessage", "id": "m2", "content": []any{map[string]any{"type": "Text", "text": "第二段"}}}}},
	}, "")
	cases := []struct {
		engine, path string
		ids          []string
		want         map[string]string
	}{
		{"claude", claude, []string{"a1", "a2", "a3", "u1"}, map[string]string{"a1": long, "a2": "尾"}},
		{"codex", codex, []string{"m1", "m2"}, map[string]string{"m1": long, "m2": "第二段"}},
	}
	defer func(c, m int) { answerChunk, answerMaxRecord = c, m }(answerChunk, answerMaxRecord)
	for _, size := range []struct{ chunk, max int }{{7, 32 << 20}, {1000, 32 << 20}, {256 << 10, 32 << 20}, {500, 60 << 10}} {
		answerChunk, answerMaxRecord = size.chunk, size.max
		for _, c := range cases {
			got, err := AnswerTexts(context.Background(), c.engine, c.path, c.ids)
			if err != nil {
				t.Fatal(err)
			}

			if len(got) != len(c.want) {
				t.Fatalf("%s chunk %d max %d: ids %v, want %v", c.engine, size.chunk, size.max, keys(got), keys(c.want))
			}
			for id, text := range c.want {
				if got[id] != text {
					t.Fatalf("%s chunk %d max %d: %s = %.40q…, want %.40q…", c.engine, size.chunk, size.max, id, got[id], text)
				}
			}
		}
	}
}

func TestCodexAnswerSkipsControlRecords(t *testing.T) {
	// An ignored echo or summary must not shadow the same ID in a backward read.
	records := []any{
		native("response_item", object{"type": "message", "id": "question", "role": "user", "content": []any{object{"type": "input_text", "text": "Check"}}}, 1),
		native("event_msg", object{"type": "item_completed", "item": object{"type": "AgentMessage", "id": "answer", "phase": "final", "content": []any{object{"type": "Text", "text": "Done"}}}}, 2),
		native("event_msg", object{"type": "item_completed", "item": object{"type": "AgentMessage", "id": "answer", "delivery": "async", "content": []any{object{"type": "Text", "text": "Question echo"}}}}, 3),
		native("event_msg", object{"type": "item_completed", "item": object{"type": "AgentMessage", "id": "answer", "content": []any{object{"type": "Text", "text": "Private summary"}}}}, 4),
	}
	records[3].(object)["metadata"] = object{"compaction_output": true}
	path := writeJSONL(t, records, "")
	got, err := AnswerTexts(context.Background(), "codex", path, []string{"question", "answer"})
	if err != nil || len(got) != 1 || got["answer"] != "Done" {
		t.Errorf("answer by ID = %v, err=%v", got, err)
	}
	for _, rec := range records[2:] {
		o := rec.(object)
		if entries, _ := SessionRecord("codex", o); len(entries) != 0 {
			t.Errorf("control event became a session entry: %+v", entries)
		}
		if msg, ok := SearchMessageOf("codex", o); ok {
			t.Errorf("indexed control event: %+v", msg)
		}
		if msg, ok := SearchMessageFromJSON("codex", []byte(jsonLine(t, o))); ok {
			t.Errorf("indexed wire control event: %+v", msg)
		}
	}
}

func TestCodexAnswerRecordIdentity(t *testing.T) {
	s, add := nativeTurnFixture(t, "codex")
	answer := func(id, text string) object {
		return native("response_item", object{"type": "message", "role": "assistant", "phase": "final_answer", "id": id, "content": text}, 1)
	}
	legacy := strings.Repeat("字", 12500) + "X"
	add(answer("a", "one"), answer("", legacy))
	var turns NativeTurns
	a, err := turns.Snapshot(t.Context(), s)
	if err != nil {
		t.Fatal(err)
	}
	add(ledgerTurnRecord("codex", "u", "Again?", 2), answer("a", "two"))
	if got, ok, err := AnswerText(t.Context(), "codex", s.Transcript, a.Entries, 0); err != nil || !ok || got != "one\n\n"+legacy {
		t.Errorf("selected answer changed after replay: %.10q ok=%v err=%v", got, ok, err)
	}
	// Same record length and clipped preview. The original is gone.
	data, err := os.ReadFile(s.Transcript)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.Transcript, []byte(strings.Replace(string(data), legacy, legacy[:len(legacy)-1]+"Y", 1)), 0600); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := AnswerText(t.Context(), "codex", s.Transcript, a.Entries[1:], 0); err != nil || ok {
		t.Errorf("rewritten legacy record accepted: ok=%v err=%v", ok, err)
	}
	data[a.Entries[1].AnswerRecord().Start-1] = ' '
	if err := os.WriteFile(s.Transcript, data, 0600); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := AnswerText(t.Context(), "codex", s.Transcript, a.Entries[1:], 0); err != nil || ok {
		t.Errorf("joined records accepted: ok=%v err=%v", ok, err)
	}
}

func TestCodexAnswerPairScope(t *testing.T) {
	for name, parse := range map[string]func(*codexCollector, string, string) error{"wire": (*codexCollector).parse, "object": codexParseReference} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "rollout.jsonl")
			item := native("response_item", object{"type": "message", "role": "assistant", "phase": "final_answer", "content": "Done"}, 2)
			event := func(id, turn string) object {
				return native("event_msg", object{"type": "item_completed", "turn_id": turn, "item": object{
					"type": "AgentMessage", "id": id, "phase": "final", "content": []any{object{"type": "Text", "text": "Done"}},
				}}, 2)
			}
			writeLines(t, path, codexMeta("root", "", ""), native("event_msg", object{"type": "task_started", "turn_id": "first"}, 1), item)
			c := newCodexCollector(model.Agent{ID: "root"})
			if err := parse(c, path, "root"); err != nil {
				t.Fatal(err)
			}
			before := (&manualTail{codex: c}).snapshot().Agents[0]
			appendRaw(t, path, jsonLine(t, event("paired", "first"))+"\n"+jsonLine(t, item)+"\n"+jsonLine(t, event("other", "second"))+"\n")
			if err := parse(c, path, "root"); err != nil {
				t.Fatal(err)
			}
			got := c.agents["root"].Entries
			if len(before.Entries) != 1 || before.Entries[0].NativeID != "" || before.Entries[0].Text != "Done" {
				t.Fatalf("standalone answer snapshot = %+v", before.Entries)
			}
			if len(got) != 3 || got[0].NativeID != "paired" || got[1].NativeID != "" || got[2].NativeID != "other" {
				t.Fatalf("entries = %+v", got)
			}
		})
	}
}

func keys(m map[string]string) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}

func TestCodexAnswerNoticeCollision(t *testing.T) {
	const id = "answer"
	answer := native("response_item", object{"type": "message", "id": id, "role": "assistant", "content": "Final text"}, 2)
	notice := native("response_item", object{"type": "function_call", "name": "send_message_to_user_async", "call_id": id, "arguments": `{"message":"Status update"}`}, 3)
	path := writeJSONL(t, []any{answer, notice}, "")
	got, err := AnswerTexts(t.Context(), "codex", path, []string{id})
	if err != nil || got[id] != "Final text" {
		t.Fatalf("notice displaced native answer: %q %v", got[id], err)
	}
}

func TestCodexAnswerEmptyRepresentation(t *testing.T) {
	s, add := nativeTurnFixture(t, "codex")
	add(native("response_item", object{"type": "message", "role": "assistant", "id": "a", "content": []any{object{"type": "encrypted_content"}}}, 1),
		native("response_item", object{"type": "message", "role": "assistant", "id": "a", "content": "\x1b[31m"}, 1),
		native("event_msg", object{"type": "item_completed", "item": object{"type": "AgentMessage", "id": "a", "phase": "final", "content": "visible"}}, 2))
	var turns NativeTurns
	a, err := turns.Snapshot(t.Context(), s)
	if err != nil || len(a.Entries) != 1 || a.Entries[0].Text != "visible" || !a.Entries[0].NativeFinalAnswer {
		t.Fatalf("empty representation hid visible final: %v %+v", err, a.Entries)
	}
}

func TestCodexAnswerReplayAcrossPhases(t *testing.T) {
	s, add := nativeTurnFixture(t, "codex")
	text := strings.Repeat("original ", 1600)
	note := native("response_item", object{"type": "message", "id": ":a:1", "role": "assistant", "phase": "commentary", "content": text}, 1)
	final := native("event_msg", object{"type": "item_completed", "turn_id": "one", "item": object{
		"type": "AgentMessage", "id": ":a:1", "phase": "final_answer", "content": []any{object{"type": "Text", "text": text}},
	}}, 2)
	var turns NativeTurns
	add(note, note)
	before, err := turns.Snapshot(t.Context(), s)
	if err != nil || len(before.Entries) != 1 || !before.Entries[0].Commentary {
		t.Fatalf("progress entries=%d err=%v", len(before.Entries), err)
	}
	add(final, note, final)
	a, err := turns.Snapshot(t.Context(), s)
	if err != nil || len(a.Entries) != 2 || !a.Entries[0].Commentary || !a.Entries[1].NativeFinalAnswer || a.Entries[1].AnswerRecord().TurnID != "one" {
		t.Fatalf("progress and answer entries=%d err=%v", len(a.Entries), err)
	}
	got, ok, err := AnswerText(t.Context(), "codex", s.Transcript, a.Entries[1:], 0)
	if err != nil || !ok || got != text {
		t.Fatalf("final record readback: got %d bytes, ok=%v err=%v", len(got), ok, err)
	}
}

func TestCodexAnswerSnapshotIsolation(t *testing.T) {
	for _, id := range []string{"named", ""} {
		t.Run("id="+id, func(t *testing.T) {
			s, add := nativeTurnFixture(t, "codex")
			text := strings.Repeat("x", 14000)
			add(native("response_item", object{"type": "message", "role": "assistant", "id": id, "content": text}, 1))
			var turns NativeTurns
			a, err := turns.Snapshot(t.Context(), s)
			if err != nil || len(a.Entries) != 1 || a.Entries[0].AnswerRecord().TextHash == "" {
				t.Fatalf("missing original record: %v", err)
			}
			rec := a.Entries[0].AnswerRecord()
			rec.Start++
			rec.TextHash = "changed"
			a.Entries[0].SetAnswerRecord(rec)
			cached, ok := turns.Cached(s)
			if !ok {
				t.Fatal("missing cache")
			}
			got, ok, err := AnswerText(t.Context(), "codex", s.Transcript, cached.Entries, NativeTurnBytes)
			if err != nil || !ok || got != text {
				t.Fatalf("caller mutated cached answer identity: ok=%v err=%v", ok, err)
			}
		})
	}
}

func TestCodexAnswerIgnoresForeignTurnEnd(t *testing.T) {
	for name, parse := range map[string]func(*codexCollector, string, string) error{"wire": (*codexCollector).parse, "object": codexParseReference} {
		for _, kind := range []string{"task_complete", "turn_aborted"} {
			t.Run(name+"/"+kind, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "rollout.jsonl")
				writeLines(t, path, codexMeta("root", "", ""),
					native("event_msg", object{"type": "task_started", "turn_id": "current"}, 1),
					call("q", "request_user_input_async", object{"questions": []any{object{"title": "Which color?"}}}, 2),
					ledgerTurnRecord("codex", "u", "Use blue", 3),
					native("event_msg", object{"type": kind, "turn_id": "previous"}, 4),
					native("response_item", object{"type": "message", "role": "assistant", "id": "a", "content": "Working"}, 5))
				c := newCodexCollector(model.Agent{ID: "root"})
				if err := parse(c, path, "root"); err != nil {
					t.Fatal(err)
				}
				a := c.agents["root"]
				if a.Status != model.Active || a.Interrupted || a.Ask == nil || a.Entries[len(a.Entries)-1].AnswerRecord().TurnID != "current" {
					t.Fatalf("foreign end displaced current turn: status=%s interrupted=%v ask=%v", a.Status, a.Interrupted, a.Ask)
				}
				appendRaw(t, path, encoded(t, native("event_msg", object{"type": kind, "turn_id": "current"}, 6)))
				if err := parse(c, path, "root"); err != nil {
					t.Fatal(err)
				}
				if a.Status != model.Done || a.Interrupted != (kind == "turn_aborted") || a.Ask != nil {
					t.Fatalf("own end ignored: status=%s interrupted=%v ask=%v", a.Status, a.Interrupted, a.Ask)
				}
			})
		}
	}
}

func TestCodexConsecutiveResponseItemFallbackAndWireNotDeduplicated(t *testing.T) {
	// String content hits codexCollector.apply fallback; array content hits codexApplyWire.
	fallbackMsg := native("response_item", object{
		"type": "message", "role": "assistant", "id": "m1", "phase": "final_answer", "content": "Same answer",
	}, 2)
	wireMsg := native("response_item", object{
		"type": "message", "role": "assistant", "phase": "final_answer",
		"content": []any{object{"type": "output_text", "text": "Same answer"}},
	}, 3)

	orders := []struct {
		name    string
		records []any
		wantIDs []string
	}{
		{"fallback_then_wire", []any{fallbackMsg, wireMsg}, []string{"m1", ""}},
		{"wire_then_fallback", []any{wireMsg, fallbackMsg}, []string{"", "m1"}},
	}

	for _, tc := range orders {
		for parseName, parse := range map[string]func(*codexCollector, string, string) error{
			"wire":   (*codexCollector).parse,
			"object": codexParseReference,
		} {
			t.Run(tc.name+"/"+parseName, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "rollout.jsonl")
				lines := []any{
					codexMeta("root", "", ""),
					native("event_msg", object{"type": "task_started", "turn_id": "t1"}, 1),
				}
				lines = append(lines, tc.records...)
				writeLines(t, path, lines...)

				c := newCodexCollector(model.Agent{ID: "root"})
				if err := parse(c, path, "root"); err != nil {
					t.Fatal(err)
				}
				snap := (&manualTail{codex: c}).snapshot().Agents[0]
				if len(snap.Entries) != 2 {
					t.Fatalf("snapshot entries = %d (%+v), want 2", len(snap.Entries), snap.Entries)
				}
				for i, wantID := range tc.wantIDs {
					if snap.Entries[i].NativeID != wantID || snap.Entries[i].Text != "Same answer" {
						t.Fatalf("snapshot entry[%d] = %+v, want NativeID=%q Text=%q", i, snap.Entries[i], wantID, "Same answer")
					}
				}

				// Flushing at turn end must keep both entries persisted on a.Entries.
				appendRaw(t, path, encoded(t, native("event_msg", object{"type": "task_complete", "turn_id": "t1"}, 4)))
				if err := parse(c, path, "root"); err != nil {
					t.Fatal(err)
				}
				a := c.agents["root"]
				if len(a.Entries) != 2 {
					t.Fatalf("flushed a.Entries = %d (%+v), want 2", len(a.Entries), a.Entries)
				}
				for i, wantID := range tc.wantIDs {
					if a.Entries[i].NativeID != wantID || a.Entries[i].Text != "Same answer" {
						t.Fatalf("flushed entry[%d] = %+v, want NativeID=%q Text=%q", i, a.Entries[i], wantID, "Same answer")
					}
				}
			})
		}
	}
}
