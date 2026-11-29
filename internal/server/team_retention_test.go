package server

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
)

func TestTeamRetentionCoverageAndRoundIdentity(t *testing.T) {
	base := time.Date(2026, 11, 16, 0, 0, 0, 0, time.UTC)
	metadata := map[string]providers.TaskMeta{}
	for i, id := range []string{"first", "middle", "latest"} {
		metadata[id] = providers.TaskMeta{ID: id, TaskID: "first", Status: providers.TaskDone, Created: base.Add(time.Duration(i) * time.Second)}
	}
	snap := model.Snapshot{Agents: []model.Agent{
		{ID: "root", Status: model.Active},
		{ID: "task:first", ParentID: "root", Status: model.Complete},
		{ID: "task:latest", ParentID: "root", Status: model.Complete},
		{ID: "native-child", ParentID: "task:first", Status: model.Active},
	}, MemberRetention: &model.MemberRetention{Total: 300, Retained: 2, OmittedHistory: 1}}
	cards := taskCardsWithMetadata(snap, metadata)
	if c := cards["first"]; c.Round != 1 || c.Rounds != 3 || c.Latest != "latest" {
		t.Fatalf("historical identity changed: %+v", c)
	}
	if c := cards["latest"]; c.Round != 3 || c.Rounds != 3 || c.Latest != "latest" {
		t.Fatalf("pruned round was forgotten: %+v", c)
	}
	byID := map[string]model.Agent{}
	for _, a := range snap.Agents {
		byID[a.ID] = a
	}
	parent, depth := memberHierarchy("root", byID, snap.Agents[3])
	if parent == nil || *parent != "task:first" || depth == nil || *depth != 2 {
		t.Fatalf("real L2 provenance lost: parent=%v depth=%v", parent, depth)
	}
	// Every response used by the UI carries the same window semantics.
	view := teamView{MemberRetention: snap.MemberRetention}
	for _, response := range []any{view, summarize(view), summarizeMembers(summarize(view))} {
		data, err := json.Marshal(response)
		if err != nil {
			t.Fatal(err)
		}
		var decoded struct {
			MemberRetention *model.MemberRetention `json:"memberRetention"`
		}
		if err := json.Unmarshal(data, &decoded); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(decoded.MemberRetention, snap.MemberRetention) {
			t.Fatalf("coverage lost in %T: %s", response, data)
		}
	}
}

func TestTeamRetentionHistoricalMemberNeverBecomesLatest(t *testing.T) {
	metadata := map[string]providers.TaskMeta{
		"old": {ID: "old", TaskID: "old", Status: providers.TaskDone, Created: time.Unix(1, 0)},
		"new": {ID: "new", TaskID: "old", Status: providers.TaskDone, Created: time.Unix(2, 0)},
	}
	// A partial member projection still knows that the selected round has a successor.
	snap := model.Snapshot{Agents: []model.Agent{{ID: "root"}, {ID: "task:old", ParentID: "root"}}}
	cards := taskCardsWithMetadata(snap, metadata)
	if c := cards["old"]; c.Latest != "new" || c.Rounds != 2 {
		t.Fatalf("history was promoted to latest: %+v", c)
	}
}
