package server

import (
	"testing"
	"time"

	"loom/internal/agent/model"
)

// buildTeam exposes only the provider-filtered native user prompts in order.
// Repeated text stays two turns because the native message ids differ.
func TestTeamViewExposesUserTurnsForTheRail(t *testing.T) {
	t.Parallel()
	long := "hello"
	snap := model.Snapshot{Revision: "rev", Agents: []model.Agent{{
		ID: "root",
		UserTurns: []model.Entry{
			{NativeID: "u1", Text: long},
			{NativeID: "u2", Text: long},
			{NativeID: "u3", Text: "other"},
			{NativeID: "u4", Text: "继续", Auto: &model.AutoInput{Reason: model.AutoErrorResume, Error: "503"}},
		},
	}}}
	m := model.Manifest{ID: "run", RootSessionID: "root", Profile: model.Profile{Engine: "claude", Command: "claude"}}
	v := buildTeam(m, "term", snap, time.Now().UTC(), "")
	if len(v.UserTurns) != 4 {
		t.Fatalf("userTurns = %#v", v.UserTurns)
	}
	if v.UserTurns[0].NativeID != "u1" || v.UserTurns[1].NativeID != "u2" {
		t.Fatalf("native ids = %q, %q", v.UserTurns[0].NativeID, v.UserTurns[1].NativeID)
	}
	if v.UserTurns[0].Text != long || v.UserTurns[2].Text != "other" {
		t.Fatal("native prompt text was not preserved")
	}
	if a, u := v.UserTurns[3], v.UserTurns[2]; a.By != "argo" || a.Reason != model.AutoErrorResume || a.Error != "503" || u.By != "" {
		t.Fatalf("by argo = %+v, user = %+v", a, u)
	}
}

// BG87-01: the record keeps every write; the view carries the newest
// autoInputsShown and the count of all.
func TestTeamViewBoundsAutoInputsAndCountsAll(t *testing.T) {
	t.Parallel()
	t0 := time.Date(2026, 11, 6, 2, 0, 0, 0, time.UTC)
	snap := model.Snapshot{Agents: []model.Agent{{ID: "root"}}}
	for i := range autoInputsShown + 10 {
		snap.AutoInputs = append(snap.AutoInputs, model.AutoInput{At: t0.Add(time.Duration(i) * time.Minute), Text: "继续"})
	}
	m := model.Manifest{ID: "run", RootSessionID: "root", Profile: model.Profile{Engine: "claude", Command: "claude"}}
	v := buildTeam(m, "term", snap, time.Now().UTC(), "")
	if v.AutoInputCount != autoInputsShown+10 || len(v.AutoInputs) != autoInputsShown || !v.AutoInputs[len(v.AutoInputs)-1].At.Equal(snap.AutoInputs[len(snap.AutoInputs)-1].At) {
		t.Fatalf("count %d, shown %d", v.AutoInputCount, len(v.AutoInputs))
	}
}
