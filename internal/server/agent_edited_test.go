package server

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
)

// D73/FT16-04: the Agent card says when the run has changed a file, so the
// page can offer automatic checkpoints once; a run without changes omits it.
func TestAgentCardEdited(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	m := model.Manifest{Version: 1, ID: store.NewID(), Created: time.Now(), CWD: filepath.Join(e.home, "repo"),
		Profile: model.Profile{Name: "Claude Code", Engine: "claude", Command: "claude"}}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		snap model.Snapshot
		want bool
	}{
		{model.Snapshot{}, false},
		{model.Snapshot{Agents: []model.Agent{{ID: "main", Changes: []model.Change{{Path: "a.txt", Kind: "update", Added: 1}}}}}, true},
	} {
		raw, err := json.Marshal(summarize(buildTeam(m, "term-"+m.ID, tc.snap, time.Now(), "")))
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(string(raw), `"edited":true`); got != tc.want {
			t.Fatalf("edited in %s = %v, want %v", raw, got, tc.want)
		}
	}
}
