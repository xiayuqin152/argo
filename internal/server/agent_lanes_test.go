package server

import (
	"reflect"
	"testing"

	"loom/internal/agent/model"
)

// FT143-02: the card carries every Agent's lanes of the run, each once.
func TestRunLanesMergesTheRunsAgents(t *testing.T) {
	snap := model.Snapshot{Agents: []model.Agent{
		{ID: "lead", Lanes: []model.LaneUse{{PSM: "ad.a", Env: "ppe_1"}, {Env: "ppe_2"}}},
		{ID: "member", Lanes: []model.LaneUse{{PSM: "ad.b", Env: "ppe_1"}, {Env: "ppe_3"}}},
	}}
	if got := runLanes(snap); !reflect.DeepEqual(got, []string{"ppe_2", "ppe_1", "ppe_3"}) {
		t.Fatalf("lanes %v", got)
	}
	if v := summarize(buildTeam(model.Manifest{ID: "r"}, "", snap, snap.Agents[0].Started, "")); !reflect.DeepEqual(v.Lanes, []string{"ppe_2", "ppe_1", "ppe_3"}) {
		t.Fatalf("card lanes %v", v.Lanes)
	}
}
