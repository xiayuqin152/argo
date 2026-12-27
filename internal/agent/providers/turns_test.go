package providers

import (
	"testing"
	"time"

	"loom/internal/agent/model"
)

// Both providers must keep an unanswered last prompt separate from the
// previous answer, including when the native record is at EOF.
func TestLoadAnswerTurns(t *testing.T) {
	at := func(s int) string { return time.Date(2026, 11, 5, 10, 0, s, 0, time.UTC).Format(time.RFC3339Nano) }
	claude := writeJSONL(t, []any{
		map[string]any{"type": "user", "uuid": "u1", "timestamp": at(0), "message": map[string]any{"role": "user", "content": "253 会不会"}},
		map[string]any{"type": "assistant", "uuid": "a1", "timestamp": at(1), "message": map[string]any{"content": []any{map[string]any{"type": "text", "text": "不会"}}}},
		map[string]any{"type": "user", "uuid": "u2", "timestamp": at(2), "message": map[string]any{"role": "user", "content": "190 呢"}},
	}, "")
	msg := func(s int, role, id, kind, text string) any {
		return map[string]any{"timestamp": at(s), "type": "response_item", "payload": map[string]any{"type": "message", "role": role, "id": id, "content": []any{map[string]any{"type": kind, "text": text}}}}
	}
	codex := writeJSONL(t, []any{
		map[string]any{"timestamp": at(0), "type": "session_meta", "payload": map[string]any{"id": "thread", "cwd": "/"}},
		msg(0, "user", "u1", "input_text", "253 会不会"),
		msg(1, "assistant", "a1", "output_text", "不会"),
		msg(2, "user", "u2", "input_text", "190 呢"),
	}, "")
	for _, c := range []struct{ engine, path string }{{"claude", claude}, {"codex", codex}} {
		m := model.Manifest{Version: 1, ID: "turns-" + c.engine, Profile: model.Profile{Engine: c.engine}, RootSessionID: "thread", Transcript: c.path}
		lead := Load(m).Agents[0]
		if len(lead.UserTurns) != 2 {
			t.Fatalf("%s: user turns %+v", c.engine, lead.UserTurns)
		}
		turns := LoadAnswerTurns(m, lead.Source, lead.UserTurns)
		first, last := turns["u1"], turns["u2"]
		if first == nil || len(first.Entries) != 1 || first.Entries[0].NativeID != "a1" || first.Entries[0].Text != "不会" {
			t.Fatalf("%s: first answer %+v", c.engine, first)
		}
		if last == nil || len(last.UserTurns) != 1 || last.UserTurns[0].NativeID != "u2" || len(last.Entries) != 0 {
			t.Fatalf("%s: unanswered prompt %+v", c.engine, last)
		}
	}
}
