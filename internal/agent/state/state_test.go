package state

import (
	"testing"
	"time"

	"loom/internal/agent/model"
)

var t0 = time.Date(2026, 10, 31, 12, 0, 0, 0, time.UTC)

func at(s float64) time.Time { return t0.Add(time.Duration(s * float64(time.Second))) }

func TestWorkingToDoneIsDebouncedWaitingAndErrorAreImmediate(t *testing.T) {
	var tr Tracker
	if v := tr.Update(Result{State: Working, At: at(0)}, at(0)); v.State != Working || !v.StateStartedAt.Equal(at(0)) {
		t.Fatalf("start: %+v", v)
	}
	if v := tr.Update(Result{State: Done, At: at(1)}, at(1)); v.State != Working || !v.Settling {
		t.Fatalf("done shown before 1.5s: %+v", v)
	}
	// Working again inside the window cancels the pending done.
	if v := tr.Update(Result{State: Working, At: at(0)}, at(2)); v.State != Working || v.Settling {
		t.Fatalf("bounce: %+v", v)
	}
	tr.Update(Result{State: Done, At: at(3)}, at(3))
	if v := tr.Update(Result{State: Done, At: at(3)}, at(4.4)); v.State != Working {
		t.Fatalf("done at 1.4s: %+v", v)
	}
	v := tr.Update(Result{State: Done, At: at(3)}, at(4.5))
	if v.State != Done || !v.StateStartedAt.Equal(at(3)) || !v.Unread || v.Attention != 2 || v.Text != "已完成" {
		t.Fatalf("done at 1.5s: %+v", v)
	}
	tr.Update(Result{State: Working, At: at(5)}, at(5))
	if v := tr.Update(Result{State: Waiting, At: at(6)}, at(6)); v.State != Waiting || v.Attention != 5 || v.Text != "等你回答" {
		t.Fatalf("waiting: %+v", v)
	}
	tr.Update(Result{State: Working, At: at(7)}, at(7))
	if v := tr.Update(Result{State: Error, Upstream: true, At: at(8)}, at(8)); v.State != Error || v.Attention != 4 || v.Text != "上游出错" {
		t.Fatalf("error: %+v", v)
	}
}

func TestSeenUnreadAndAttentionOrder(t *testing.T) {
	var tr Tracker
	tr.Update(Result{State: Done, At: at(0)}, at(0))
	if v := tr.Update(Result{State: Done, At: at(0)}, at(1)); !v.Unread || v.Attention != 2 {
		t.Fatalf("unseen done: %+v", v)
	}
	if v := tr.Update(Result{State: Done, At: at(0)}, t0.Add(UnreadFor+time.Second)); v.Attention != 0 || !v.Unread {
		t.Fatalf("unseen done after 30 minutes ranks as idle: %+v", v)
	}
	tr.Seen(at(2))
	if v := tr.Update(Result{State: Done, At: at(0)}, at(3)); v.Unread || v.Attention != 0 {
		t.Fatalf("seen: %+v", v)
	}
	var idle Tracker
	if v := idle.Update(Result{State: Done}, at(0)); v.Unread || v.Text != "空闲" || v.Attention != 0 {
		t.Fatalf("idle: %+v", v)
	}
	if rank := Attention(Waiting, false, at(0), at(0)); rank != 0 {
		t.Fatalf("viewed waiting question still ranks as a reminder: %d", rank)
	}
	order := []int{Attention(Waiting, true, at(0), at(0)), Attention(Error, false, at(0), at(0)), Attention(Done, true, at(0), at(0)), Attention(Working, false, at(0), at(0)), Attention(Done, false, at(0), at(0))}
	for i := 1; i < len(order); i++ {
		if order[i] >= order[i-1] {
			t.Fatalf("attention order %v", order)
		}
	}
}

func TestResetIgnoresEarlierEvidence(t *testing.T) {
	stuck := model.Snapshot{Agents: []model.Agent{{ID: "root", Status: model.Active, StatusAt: at(0), Ask: &model.Ask{Kind: "question", At: at(1)}}}}
	var tr Tracker
	if v := tr.Update(Of(stuck, tr.ResetAt, at(2)), at(2)); v.State != Waiting {
		t.Fatalf("before reset: %+v", v)
	}
	tr.Reset(at(3))
	v := tr.Update(Of(stuck, tr.ResetAt, at(4)), at(4))
	if v.State != Done || v.Unread || !v.StateStartedAt.Equal(at(3)) {
		t.Fatalf("after reset: %+v", v)
	}
	// New evidence counts again.
	stuck.Agents[0].StatusAt = at(5)
	if v := tr.Update(Of(stuck, tr.ResetAt, at(5)), at(5)); v.State != Working {
		t.Fatalf("new prompt after reset: %+v", v)
	}
}

func TestOfMapsNativeStatuses(t *testing.T) {
	cases := []struct {
		lead model.Agent
		want State
		text string
	}{
		{model.Agent{Status: model.Active, StatusAt: at(1)}, Working, "运行中"},
		{model.Agent{Status: model.Done, StatusAt: at(1)}, Done, "已完成"},
		{model.Agent{Status: model.Done, StatusAt: at(1), Interrupted: true}, Done, "已中断"},
		{model.Agent{Status: model.Stopped, StatusAt: at(1)}, Done, "已中断"},
		{model.Agent{Status: model.Failed, StatusAt: at(1)}, Error, "出错"},
		{model.Agent{Status: model.Failed, StatusAt: at(1), Upstream: true}, Error, "上游出错"},
		{model.Agent{Status: model.Unknown}, Done, "空闲"},
		// A question of an agent that ended cannot be answered.
		{model.Agent{Status: model.Stopped, StatusAt: at(1), Ask: &model.Ask{At: at(0)}}, Done, "已中断"},
	}
	for i, c := range cases {
		r := Of(model.Snapshot{Agents: []model.Agent{c.lead}}, time.Time{}, at(2))
		if r.State != c.want || Text(r) != c.text {
			t.Fatalf("case %d: %+v %q", i, r, Text(r))
		}
	}
	// A member's question makes the run wait.
	s := model.Snapshot{Agents: []model.Agent{{Status: model.Active, StatusAt: at(1)}, {ParentID: "x", Status: model.Active, Ask: &model.Ask{At: at(1)}}}}
	if Of(s, time.Time{}, at(2)).State != Waiting {
		t.Fatal("member question is not waiting")
	}
}

func TestDetachedTaskMembersDoNotOccupyLeadCLI(t *testing.T) {
	for _, kind := range []string{"task:dscc", "task:gemcc", "external:gemcc", "external:altcc", "worker"} {
		t.Run(kind, func(t *testing.T) {
			s := model.Snapshot{Agents: []model.Agent{
				{ID: "lead", Status: model.Done, StatusAt: at(2)},
				{ID: "member", Kind: kind, Status: model.Active, StatusAt: at(1)},
			}}
			want := Done
			if kind == "worker" {
				want = Working
			}
			if got := Of(s, time.Time{}, at(3)); got.State != want {
				t.Fatalf("idle CLI with running member: %+v, want %s", got, want)
			}
			s.Agents[0].Status = model.Active
			if got := Of(s, time.Time{}, at(3)); got.State != Working {
				t.Fatalf("working CLI: %+v", got)
			}
			s.Agents[1].Ask = &model.Ask{At: at(2)}
			if kind == "worker" {
				want = Waiting
			} else {
				want = Working
			}
			if got := Of(s, time.Time{}, at(3)); got.State != want {
				t.Fatalf("member question: %+v, want %s", got, want)
			}
			if s.Agents[1].Status != model.Active {
				t.Fatal("state derivation changed member card")
			}
		})
	}
}

func TestOfSubagentHookAtAndRunningWorkflows(t *testing.T) {
	now := t0.Add(20 * time.Minute)
	leadDone := model.Agent{ID: "lead", Status: model.Done, StatusAt: t0.Add(1 * time.Minute)}

	// Active subagent whose StatusAt/Seen are older than ChildTTL stays Working
	// when HookAt is within ChildTTL.
	subHook := model.Agent{
		ID:       "sub",
		ParentID: "lead",
		Status:   model.Active,
		StatusAt: t0,
		Seen:     t0,
		HookAt:   now.Add(-time.Minute),
	}
	if got := Of(model.Snapshot{Agents: []model.Agent{leadDone, subHook}}, time.Time{}, now); got.State != Working {
		t.Fatalf("active subagent with recent HookAt = %+v, want Working", got)
	}

	// Silent non-workflow subagent past ChildTTL (no recent HookAt) falls back to Done.
	subHook.HookAt = now.Add(-ChildTTL - time.Second)
	if got := Of(model.Snapshot{Agents: []model.Agent{leadDone, subHook}}, time.Time{}, now); got.State != Done {
		t.Fatalf("silent subagent past ChildTTL = %+v, want Done", got)
	}

	// Running workflow keeps run Working independent of 5m ChildTTL.
	wfOld := model.Workflow{ID: "wf_1", Status: model.WorkflowRunning, Started: t0, Updated: t0.Add(2 * time.Minute)}
	snapWf := model.Snapshot{
		Agents:    []model.Agent{leadDone},
		Workflows: []model.Workflow{wfOld},
	}
	if got := Of(snapWf, time.Time{}, now); got.State != Working || !got.At.Equal(t0) {
		t.Fatalf("running workflow past ChildTTL = %+v, want Working at %v", got, t0)
	}

	// Reset after workflow's latest activity ignores it until newer activity arrives.
	resetAt := t0.Add(5 * time.Minute)
	if got := Of(snapWf, resetAt, now); got.State != Done {
		t.Fatalf("workflow before resetAt = %+v, want Done", got)
	}
	snapWf.Workflows[0].Updated = resetAt.Add(time.Minute)
	if got := Of(snapWf, resetAt, now); got.State != Working || !got.At.Equal(resetAt) {
		t.Fatalf("workflow with activity after resetAt = %+v, want Working", got)
	}

	// Stopped lead does NOT stay Working even if a workflow struct still says running.
	leadStopped := model.Agent{ID: "lead", Status: model.Stopped, StatusAt: now}
	if got := Of(model.Snapshot{Agents: []model.Agent{leadStopped}, Workflows: []model.Workflow{wfOld}}, time.Time{}, now); got.State != Done || !got.Interrupted {
		t.Fatalf("stopped lead with workflow = %+v, want Done(interrupted)", got)
	}

	// Settled workflow returns Done.
	wfDone := model.Workflow{ID: "wf_1", Status: model.WorkflowCompleted, Started: t0, Updated: now}
	if got := Of(model.Snapshot{Agents: []model.Agent{leadDone}, Workflows: []model.Workflow{wfDone}}, time.Time{}, now); got.State != Done {
		t.Fatalf("completed workflow = %+v, want Done", got)
	}
}

func TestTextPrioritizesBackgroundCommandsOverInterrupted(t *testing.T) {
	r := Result{State: Done, Interrupted: true, Background: 2, At: at(1)}
	if got := Text(r); got != "回合结束 · 后台 2 个命令运行中" {
		t.Fatalf("Text(%+v) = %q, want %q", r, got, "回合结束 · 后台 2 个命令运行中")
	}
	r.Background = 0
	if got := Text(r); got != "已中断" {
		t.Fatalf("Text(%+v) = %q, want %q", r, got, "已中断")
	}
}

func TestSameStateNewerAtUpdatesNonWorkingTransitions(t *testing.T) {
	// Done(0) -> Done(T1): idle transitions to completed and unread.
	var tr Tracker
	if v := tr.Update(Result{State: Done}, at(0)); v.Text != "空闲" || v.Unread || !v.StateStartedAt.IsZero() {
		t.Fatalf("initial idle: %+v", v)
	}
	if v := tr.Update(Result{State: Done, At: at(5)}, at(5)); v.Text != "已完成" || !v.Unread || !v.StateStartedAt.Equal(at(5)) || v.Attention != 2 {
		t.Fatalf("fast first turn Done(0)->Done(5): %+v", v)
	}
	// Older or zero raw.At does not regress completed back to idle.
	if v := tr.Update(Result{State: Done}, at(6)); v.Text != "已完成" || !v.StateStartedAt.Equal(at(5)) {
		t.Fatalf("zero raw.At regressed: %+v", v)
	}
	if v := tr.Update(Result{State: Done, At: at(3)}, at(6)); v.Text != "已完成" || !v.StateStartedAt.Equal(at(5)) {
		t.Fatalf("older raw.At regressed: %+v", v)
	}

	// Seen(T2) -> Done(T3): fast follow-up turn marks unread again.
	tr.Seen(at(6))
	if v := tr.Update(Result{State: Done, At: at(5)}, at(7)); v.Unread {
		t.Fatalf("expected seen: %+v", v)
	}
	if v := tr.Update(Result{State: Done, At: at(8)}, at(8)); !v.Unread || !v.StateStartedAt.Equal(at(8)) || v.Attention != 2 {
		t.Fatalf("fast follow-up turn Done(8): %+v", v)
	}

	// Reset(T4) -> Done(T4) stays seen -> Done(T5) marks unread.
	tr.Reset(at(10))
	if v := tr.Update(Result{State: Done, At: at(10)}, at(11)); v.Unread || !v.StateStartedAt.Equal(at(10)) {
		t.Fatalf("same-time after reset: %+v", v)
	}
	if v := tr.Update(Result{State: Done, At: at(12)}, at(12)); !v.Unread || !v.StateStartedAt.Equal(at(12)) {
		t.Fatalf("newer turn after reset: %+v", v)
	}

	// Working -> Working keeps original StateStartedAt.
	var work Tracker
	if v := work.Update(Result{State: Working, At: at(1)}, at(1)); !v.StateStartedAt.Equal(at(1)) {
		t.Fatalf("working start: %+v", v)
	}
	if v := work.Update(Result{State: Working, At: at(5)}, at(5)); !v.StateStartedAt.Equal(at(1)) {
		t.Fatalf("working->working should preserve StateStartedAt: %+v", v)
	}

	// Monotonicity when t.since > t.shown.At (debounced Working(10) -> Done(9)).
	var mono Tracker
	mono.Update(Result{State: Working, At: at(10)}, at(10))
	mono.Update(Result{State: Done, At: at(9)}, at(11))
	v := mono.Update(Result{State: Done, At: at(9)}, at(13))
	if v.State != Done || !v.StateStartedAt.Equal(at(10)) {
		t.Fatalf("debounced Working(10)->Done(9): %+v", v)
	}
	if v := mono.Update(Result{State: Done, At: at(9.5)}, at(14)); !v.StateStartedAt.Equal(at(10)) {
		t.Fatalf("monotonicity violated on Done(9.5): %+v", v)
	}
	if v := mono.Update(Result{State: Done, At: at(15)}, at(15)); !v.StateStartedAt.Equal(at(15)) {
		t.Fatalf("expected StateStartedAt advance to 15: %+v", v)
	}

	// Error -> Error and Waiting -> Waiting advance StateStartedAt and mark unread.
	var errTr Tracker
	errTr.Update(Result{State: Error, At: at(1)}, at(1))
	errTr.Seen(at(2))
	if v := errTr.Update(Result{State: Error, At: at(3)}, at(3)); !v.StateStartedAt.Equal(at(3)) || !v.Unread {
		t.Fatalf("Error->Error newer At: %+v", v)
	}
	var waitTr Tracker
	waitTr.Update(Result{State: Waiting, At: at(1)}, at(1))
	waitTr.Seen(at(2))
	if v := waitTr.Update(Result{State: Waiting, At: at(4)}, at(4)); !v.StateStartedAt.Equal(at(4)) || !v.Unread || v.Attention != 5 {
		t.Fatalf("Waiting->Waiting newer At: %+v", v)
	}
}

