package server

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
)

// The public read models carry the explicit launch mode as leader (bool,
// default false). The UI must not infer it; old manifests without the field
// read as false.
func TestLeaderIsExposedInTeamCardAndTerminalMetadata(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	for _, leader := range []bool{false, true} {
		m := model.Manifest{
			Version: 1, ID: store.NewID(), Created: time.Now().UTC(), CWD: filepath.Join(e.home, "repo"),
			Profile: model.Profile{Name: "Claude Code", Engine: "claude", Command: "claude"}, Leader: leader,
		}
		if err := store.Create(m); err != nil {
			t.Fatal(err)
		}
		team := buildTeam(m, "term-"+m.ID, model.Snapshot{}, time.Now(), "")
		if team.Leader != leader {
			t.Fatalf("leader=%v: teamView.Leader=%v", leader, team.Leader)
		}
		if card := summarize(team); card.Leader != leader {
			t.Fatalf("leader=%v: agentCard.Leader=%v", leader, card.Leader)
		}
		meta, _ := json.Marshal(agentMeta{Run: m.ID, Profile: m.Profile.Name, Engine: m.Profile.Engine, Leader: m.Leader})
		view := e.s.terminalView(ptyd.Info{ID: "term-" + m.ID, CWD: m.CWD, Agent: meta})
		if view.Agent == nil || view.Agent.Leader != leader {
			t.Fatalf("leader=%v: terminalAgent=%+v", leader, view.Agent)
		}
	}
	// A manifest written before the field existed stays false.
	legacy := model.Manifest{Version: 1, ID: store.NewID(), Created: time.Now().UTC(), CWD: filepath.Join(e.home, "legacy"), Profile: model.Profile{Name: "Claude Code", Engine: "claude", Command: "claude"}}
	b, err := json.Marshal(legacy)
	if err != nil || strings.Contains(string(b), `"leader"`) {
		t.Fatalf("legacy manifest JSON: %s %v", b, err)
	}
	if err := store.Create(legacy); err != nil {
		t.Fatal(err)
	}
	if v := buildTeam(legacy, "term", model.Snapshot{}, time.Now(), ""); v.Leader {
		t.Fatal("legacy manifest inferred leader=true")
	}
}
