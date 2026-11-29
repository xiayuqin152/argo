package server

import (
	"encoding/json"
	"testing"
	"time"

	"loom/internal/agent/model"
)

func TestMemberAPIExposesRecordedHierarchy(t *testing.T) {
	t.Parallel()
	snap := model.Snapshot{Agents: []model.Agent{
		{ID: "lead"},
		{ID: "parent", ParentID: "lead"},
		{ID: "child", ParentID: "parent"},
		{ID: "historical", ParentID: "lead", ParentUnrecorded: true},
		{ID: "known-child", ParentID: "historical"},
		{ID: "orphan", ParentID: "missing"},
		{ID: "cycle-a", ParentID: "cycle-b"},
		{ID: "cycle-b", ParentID: "cycle-a"},
	}}
	v := buildTeam(model.Manifest{ID: "run"}, "", snap, time.Now(), "")
	wantParents := map[string]string{"parent": "lead", "child": "parent", "known-child": "historical"}
	wantDepths := map[string]int{"parent": 1, "child": 2}
	if len(v.Members) != len(snap.Agents)-1 || v.ID != "lead" {
		t.Fatalf("members missing: %+v", v)
	}
	for _, member := range v.Members {
		parent, known := wantParents[member.ID]
		if known && (member.ParentID == nil || *member.ParentID != parent) || !known && member.ParentID != nil {
			t.Errorf("%s parent = %v, want %q known=%v", member.ID, member.ParentID, parent, known)
		}
		depth, known := wantDepths[member.ID]
		if known && (member.Depth == nil || *member.Depth != depth) || !known && member.Depth != nil {
			t.Errorf("%s depth = %v, want %d known=%v", member.ID, member.Depth, depth, known)
		}
		detail, ok := buildMember(model.Manifest{ID: "run"}, snap, member.ID)
		if !ok || detail.Lead {
			t.Fatalf("member detail was misidentified: %+v", detail)
		}
		// JSON null is intentional, so clients can distinguish an unknown
		// parent/depth from the Lead and from an omitted API capability.
		b, err := json.Marshal(member)
		if err != nil {
			t.Fatal(err)
		}
		var raw map[string]any
		if err := json.Unmarshal(b, &raw); err != nil {
			t.Fatal(err)
		}
		if _, ok := raw["parentId"]; !ok {
			t.Fatal("parentId omitted")
		}
		if _, ok := raw["depth"]; !ok {
			t.Fatal("depth omitted")
		}
		if member.ID == "historical" && (raw["parentId"] != nil || raw["depth"] != nil) {
			t.Fatalf("historical JSON claims ancestry: %s", b)
		}
	}
}
