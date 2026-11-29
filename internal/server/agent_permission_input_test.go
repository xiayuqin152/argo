package server

import (
	"loom/internal/agent/model"
	"loom/internal/agent/state"
	"testing"
	"time"
)

func TestPermissionInputClearsOnlyPermission(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		name, kind string
		input      time.Time
		open       bool // the dialog is still on screen
		want       state.State
	}{
		{"answered", "permission", now.Add(time.Second), false, state.Working},
		{"keys while the dialog stays", "permission", now.Add(time.Second), true, state.Waiting},
		{"no input", "permission", now, false, state.Waiting},
		{"question", "question", now.Add(time.Second), false, state.Waiting},
	} {
		t.Run(tc.name, func(t *testing.T) {
			original := model.Snapshot{Agents: []model.Agent{{Status: model.Active, StatusAt: now, Ask: &model.Ask{Kind: tc.kind, At: now}}}}
			got := answeredPermissions(original, tc.input, tc.open)
			if r := state.Of(got, time.Time{}, now.Add(2*time.Second)); r.State != tc.want {
				t.Fatalf("got %+v, want %s", r, tc.want)
			}
			if original.Agents[0].Ask == nil {
				t.Fatal("changed the cached snapshot")
			}
		})
	}
}
