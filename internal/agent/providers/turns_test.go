package providers

import (
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
)

// FT93-01: LoadTurns hands over the lead right after each boundary prompt's
// record, for both transcript implementations: the prompt is its latest
// entry, also when that record is the last one (not answered yet).
func TestLoadTurns(t *testing.T) {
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
		turns := Load(m).Agents[0].UserTurns
		if len(turns) != 2 {
			t.Fatalf("%s: user turns %+v", c.engine, turns)
		}
		var got []string
		LoadTurns(m, []string{turns[1].NativeID}, func(i int, lead model.Agent) {
			var ids []string
			for _, e := range lead.Entries {
				ids = append(ids, e.NativeID)
			}
			got = append(got, strings.Join(ids, ","))
		})
		if len(got) != 1 || got[0] != "u1,a1,u2" {
			t.Fatalf("%s: lead at the second prompt %q, want one boundary with u1,a1,u2", c.engine, got)
		}
	}
}
