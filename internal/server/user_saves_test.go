package server

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
	"loom/internal/review"
)

// FT50-02: the Agent's change list marks the files the user also saved in
// Argo's editor after the Agent started, with the time of the last save;
// a save before the start is not one.
func TestAgentChangesMarkTheUsersSaves(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	a, _ := e.repos()
	ws := e.workspace(a)
	early, later := filepath.Join(a, "src/early.go"), filepath.Join(a, "src/main.go")
	review.EditorSaved(early) // before the Agent
	time.Sleep(20 * time.Millisecond)
	turn := time.Now().UTC().Truncate(time.Second)
	at := func(d time.Duration) string { return turn.Add(d).Format(time.RFC3339) }
	line := func(v any) string { b, _ := json.Marshal(v); return string(b) + "\n" }
	body := line(map[string]any{"timestamp": at(0), "type": "response_item", "payload": map[string]any{"type": "message", "role": "user", "id": "u1", "content": []any{map[string]any{"type": "input_text", "text": "改一下"}}}}) +
		line(map[string]any{"timestamp": at(time.Second), "type": "event_msg", "payload": map[string]any{"type": "item_completed", "item": map[string]any{"type": "FileChange", "status": "completed",
			"changes": map[string]any{later: map[string]any{"type": "update", "unified_diff": "@@\n-a\n+b\n"}, early: map[string]any{"type": "update", "unified_diff": "@@\n-a\n+c\n"}}}}})
	m, _, _ := codexAgentTerminal(t, e, ws, a, "01c08f44-4c96-7df0-9d4a-e4d99c22aecc", body)
	if err := store.Write(m.ID, "runtime.json", model.Runtime{PID: 1, Started: time.Now()}); err != nil { // its launch
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond)
	review.EditorSaved(later)
	var team struct {
		Changes []struct {
			Path    string     `json:"path"`
			SavedAt *time.Time `json:"savedAt"`
		} `json:"changes"`
	}
	e.api(http.MethodGet, "/api/agents/"+m.ID, nil, &team)
	saved := map[string]*time.Time{}
	for _, c := range team.Changes {
		saved[c.Path] = c.SavedAt
	}
	if len(saved) != 2 || saved[later] == nil || time.Since(*saved[later]) > time.Minute || saved[early] != nil {
		t.Fatalf("changes %+v", team.Changes)
	}
}
