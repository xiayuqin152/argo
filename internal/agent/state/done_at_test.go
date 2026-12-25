package state

import (
	"testing"
	"time"

	"loom/internal/agent/model"
)

func TestDoneAtIncludesLatestMemberAndWorkflowEnd(t *testing.T) {
	t0 := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	at := func(d time.Duration) time.Time { return t0.Add(d) }
	snap := model.Snapshot{
		Agents: []model.Agent{
			{ID: "lead", Status: model.Done, StatusAt: at(time.Minute)},
			{ID: "done-member", ParentID: "lead", Status: model.Done, StatusAt: at(2 * time.Minute)},
			{ID: "complete-member", ParentID: "lead", Status: model.Complete, StatusAt: at(5 * time.Minute)},
			{ID: "active-member", ParentID: "lead", Status: model.Active, StatusAt: at(20 * time.Minute)},
			{ID: "waiting-member", ParentID: "lead", Status: model.Waiting, StatusAt: at(25 * time.Minute)},
			{ID: "runner", ParentID: "lead", Kind: "task:codex", Status: model.Complete, StatusAt: at(35 * time.Minute)},
			{ID: "external", ParentID: "lead", Kind: "external:codex", Status: model.Done, StatusAt: at(36 * time.Minute)},
		},
		Workflows: []model.Workflow{
			{ID: "wf-done", Status: model.WorkflowCompleted, Started: at(time.Minute), Updated: at(6 * time.Minute)},
			{ID: "wf-run", Status: model.WorkflowRunning, Started: at(time.Minute), Updated: at(30 * time.Minute)},
		},
	}
	// A running workflow keeps the run working, so only check the completed
	// workflow's end after marking it terminal.
	running := Of(snap, time.Time{}, at(40*time.Minute))
	if running.State != Working {
		t.Fatalf("running workflow: %+v, want working", running)
	}
	snap.Workflows = snap.Workflows[:1]
	r := Of(snap, time.Time{}, at(40*time.Minute))
	if r.State != Done || !r.At.Equal(at(6*time.Minute)) {
		t.Fatalf("done result = %+v, want done at latest workflow end %v", r, at(6*time.Minute))
	}

	snap.Workflows = nil
	r = Of(snap, time.Time{}, at(40*time.Minute))
	if r.State != Done || !r.At.Equal(at(5*time.Minute)) {
		t.Fatalf("done result = %+v, want done at latest member end %v", r, at(5*time.Minute))
	}

	// Reset ignores member/workflow evidence before resetAt.
	reset := at(8 * time.Minute)
	r = Of(snap, reset, at(40*time.Minute))
	if r.State != Done || !r.At.Equal(reset) {
		t.Fatalf("reset done = %+v, want done at reset %v", r, reset)
	}
}

func TestMemberEndingAfterSeenMakesCompletedTurnUnread(t *testing.T) {
	t0 := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	at := func(d time.Duration) time.Time { return t0.Add(d) }
	snap := model.Snapshot{Agents: []model.Agent{
		{ID: "lead", Status: model.Done, StatusAt: at(2 * time.Minute)},
		{ID: "sub", ParentID: "lead", Status: model.Active, StatusAt: at(3 * time.Minute)},
	}}
	var tr Tracker
	if v := tr.Update(Of(snap, time.Time{}, at(3*time.Minute)), at(3*time.Minute)); v.State != Working {
		t.Fatalf("working with member: %+v", v)
	}
	tr.Seen(at(4 * time.Minute)) // user looks while the member is still running

	// The member finishes later; the lead's own final record is older than
	// SeenAt, but the turn as a whole finished after it.
	snap.Agents[1].Status = model.Complete
	snap.Agents[1].StatusAt = at(6 * time.Minute)
	raw := Of(snap, time.Time{}, at(7*time.Minute))
	if !raw.At.Equal(at(6 * time.Minute)) {
		t.Fatalf("raw done At = %v, want member end %v", raw.At, at(6*time.Minute))
	}
	tr.Update(raw, at(7*time.Minute))
	v := tr.Update(raw, at(9*time.Minute)) // debounce elapsed
	if v.State != Done || !v.Unread || v.Attention != 2 || !v.StateStartedAt.Equal(at(6*time.Minute)) {
		t.Fatalf("done after member end should be unread: %+v", v)
	}

	// A fresh Tracker after a daemon restart computes the same turn from disk.
	var fresh Tracker
	fresh.SeenAt = at(4 * time.Minute)
	if v := fresh.Update(Of(snap, time.Time{}, at(10*time.Minute)), at(10*time.Minute)); !v.Unread || !v.StateStartedAt.Equal(at(6*time.Minute)) {
		t.Fatalf("reloaded tracker lost unread: %+v", v)
	}
	// Looking after the real end clears it.
	fresh.Seen(at(11 * time.Minute))
	if v := fresh.Update(Of(snap, time.Time{}, at(12*time.Minute)), at(12*time.Minute)); v.Unread {
		t.Fatalf("seen after member end still unread: %+v", v)
	}
}
