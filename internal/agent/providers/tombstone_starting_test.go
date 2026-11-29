package providers

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"loom/internal/agent/model"
)

func TestTombstoneRetentionStartingFamilyWindow(t *testing.T) {
	for _, state := range []string{TaskStarting, TaskRunning, TaskQueued, "waiting", TaskDone} {
		t.Run(state, func(t *testing.T) {
			base := time.Date(2026, 11, 17, 0, 0, 0, 0, time.UTC)
			s := model.Snapshot{Agents: []model.Agent{{ID: "root", Status: model.Active}}}
			metadata := map[string]TaskMeta{}
			add := func(id, family, parent, status string) {
				retentionTask(&s, metadata, id, family, parent, status, base.Add(time.Duration(len(metadata))*time.Second))
			}
			add("ancestor-old", "ancestor", "", TaskDone)
			add("ancestor-new", "ancestor", "", TaskDone)
			add("phase-old", "phase", "ancestor-old", TaskRunning)
			status := state
			if state == "waiting" {
				status = TaskDone
			}
			add("phase-new", "phase", "ancestor-old", status)
			if state == "waiting" {
				retentionWaiting(metadata, "phase-new", true)
			}
			add("child", "child", "phase-old", TaskStarting)
			add("running", "running", "phase-old", TaskRunning)
			add("queued", "queued", "phase-old", TaskQueued)
			add("waiting", "waiting", "phase-old", TaskDone)
			retentionWaiting(metadata, "waiting", true)
			add("selected-old", "selected", "ancestor-old", TaskDone)
			retentionWaiting(metadata, "selected-old", false)
			add("selected-new", "selected", "ancestor-old", TaskDone)
			for family := range 130 {
				for round := range 3 {
					add(fmt.Sprintf("history-%d-%d", family, round), fmt.Sprint("history-", family), "", TaskDone)
				}
			}
			original := slices.Clone(s.Agents)
			pruneTombstones(&s, metadata, "")
			for _, id := range []string{"ancestor-old", "ancestor-new", "phase-old", "phase-new", "child", "running", "queued", "waiting"} {
				if agentByID(&s, TaskMemberID(id)) == nil {
					t.Fatalf("window dropped required execution %s in %s", id, state)
				}
			}
			if child := agentByID(&s, "task:child"); child.ParentID != "task:phase-old" || child.Status != model.Pending {
				t.Fatalf("starting child lost its exact parent or pending state: %+v", child)
			}
			if agentByID(&s, "task:phase-new").Status != taskStatus(status) {
				t.Fatal("latest family inherited the older running execution state")
			}
			if agentByID(&s, "task:selected-old") != nil || agentByID(&s, "task:selected-new") != nil {
				t.Fatal("obsolete waiting history escaped the optional window")
			}
			if len(s.Agents) != 1+8+maxTombstones || *s.MemberRetention != (model.MemberRetention{Total: 137, Retained: 134, OmittedHistory: 261}) {
				t.Fatalf("window changed: executions=%d coverage=%+v", len(s.Agents)-1, s.MemberRetention)
			}
			selected := model.Snapshot{Agents: original}
			pruneTombstones(&selected, metadata, "task:selected-old")
			for _, id := range []string{"selected-old", "selected-new", "ancestor-old", "ancestor-new"} {
				if agentByID(&selected, TaskMemberID(id)) == nil {
					t.Fatalf("selected detail lost execution/latest/ancestor: %s", id)
				}
			}
			if len(selected.Agents) != 1+10+maxTombstones || *selected.MemberRetention != (model.MemberRetention{Total: 137, Retained: 135, OmittedHistory: 260}) {
				t.Fatalf("selected detail changed the optional budget: %+v", selected.MemberRetention)
			}
		})
	}
}
