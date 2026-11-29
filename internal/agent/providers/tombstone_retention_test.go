package providers

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"loom/internal/agent/model"
)

func retentionTask(s *model.Snapshot, metadata map[string]TaskMeta, id, family, parent, status string, at time.Time) {
	t := TaskMeta{ID: id, TaskID: family, Run: "team", Status: status, Created: at, ParentTaskID: &parent}
	metadata[id] = t
	parentID := "root"
	if parent != "" {
		parentID = TaskMemberID(parent)
	}
	s.Agents = append(s.Agents, model.Agent{ID: TaskMemberID(id), ParentID: parentID, Kind: "task:codex", Status: taskStatus(status), StatusAt: at})
}

func retentionWaiting(metadata map[string]TaskMeta, id string, acked bool) {
	t := metadata[id]
	t.Outcome = OutcomeBlocked
	t.Report = &TaskReport{Status: "blocked", Summary: "需要 Lead 决定"}
	t.Coordination = &TaskCoordination{Sequence: 1, Messages: []TaskMessage{{Seq: 1, TaskFrame: TaskFrame{Kind: "blocked", Blockers: []string{"需要 Lead 决定"}}}}}
	if acked {
		t.Coordination.AckedThrough = 1
	}
	metadata[id] = t
}

func TestTombstoneRetentionWaitingAndAncestry(t *testing.T) {
	base := time.Date(2026, 11, 16, 0, 0, 0, 0, time.UTC)
	s := model.Snapshot{Agents: []model.Agent{{ID: "root", Status: model.Active}}}
	metadata := map[string]TaskMeta{}
	retentionTask(&s, metadata, "blocked-acked", "blocked-acked", "", TaskDone, base)
	retentionTask(&s, metadata, "blocked-unacked", "blocked-unacked", "", TaskDone, base)
	retentionWaiting(metadata, "blocked-acked", true)
	retentionWaiting(metadata, "blocked-unacked", false)
	retentionTask(&s, metadata, "parent", "parent", "", TaskDone, base)
	retentionTask(&s, metadata, "parent-next", "parent", "", TaskDone, base.Add(time.Second))
	retentionTask(&s, metadata, "child", "child", "parent", TaskRunning, base)
	retentionTask(&s, metadata, "grandchild", "grandchild", "child", TaskQueued, base)
	for i := range 300 {
		retentionTask(&s, metadata, fmt.Sprint("newer-", i), fmt.Sprint("newer-", i), "", TaskDone, base.Add(time.Duration(i+10)*time.Second))
	}
	pruneTombstones(&s, metadata, "")
	for _, id := range []string{"blocked-acked", "blocked-unacked", "parent", "parent-next", "child", "grandchild"} {
		if agentByID(&s, TaskMemberID(id)) == nil {
			t.Errorf("required member was pruned: %s", id)
		}
	}
	if a := agentByID(&s, "task:child"); a == nil || a.ParentID != "task:parent" {
		t.Fatalf("recorded L2 parent changed: %+v", a)
	}
	if len(s.Agents) != 1+6+maxTombstones {
		t.Fatalf("retained=%d, want mandatory 7 + history budget %d", len(s.Agents), maxTombstones)
	}
	if got := s.MemberRetention; got == nil || *got != (model.MemberRetention{Total: 305, Retained: 133}) {
		t.Fatalf("coverage=%+v", got)
	}
}

func TestTombstoneRetentionLatestBeforeHistory(t *testing.T) {
	base := time.Date(2026, 11, 16, 0, 0, 0, 0, time.UTC)
	s := model.Snapshot{Agents: []model.Agent{{ID: "root", Status: model.Active}}}
	metadata := map[string]TaskMeta{}
	for family := range 140 {
		for round := range 4 {
			id := fmt.Sprintf("family-%03d-round-%d", family, round)
			retentionTask(&s, metadata, id, fmt.Sprint("family-", family), "", TaskDone, base.Add(time.Duration(round)*time.Second))
			// A late old execution timestamp must not crowd out current families.
			s.Agents[len(s.Agents)-1].StatusAt = base.Add(time.Duration(100-round) * time.Second)
		}
	}
	original := slices.Clone(s.Agents)
	pruneTombstones(&s, metadata, "")
	kept := make(map[string]bool)
	for _, a := range s.Agents[1:] {
		id := a.ID[len("task:"):]
		if metadata[id].Created != base.Add(3*time.Second) {
			t.Fatalf("historical execution consumed current-family budget: %s", id)
		}
		kept[a.ID] = true
	}
	if len(kept) != maxTombstones {
		t.Fatalf("latest families=%d", len(kept))
	}
	if got := s.MemberRetention; got == nil || *got != (model.MemberRetention{Total: 140, Retained: 128, OmittedHistory: 420}) {
		t.Fatalf("coverage=%+v", got)
	}
	// Input order is not family chronology, including equal timestamp ties.
	slices.Reverse(original[1:])
	reversed := model.Snapshot{Agents: original}
	pruneTombstones(&reversed, metadata, "")
	for _, a := range reversed.Agents[1:] {
		if !kept[a.ID] {
			t.Fatalf("input order changed the retained set: %s", a.ID)
		}
	}
}

func TestTombstoneRetentionSelectedHistoryAndUnknownParents(t *testing.T) {
	base := time.Date(2026, 11, 16, 0, 0, 0, 0, time.UTC)
	s := model.Snapshot{Agents: []model.Agent{{ID: "root", Status: model.Active}}}
	metadata := map[string]TaskMeta{}
	for i := range 300 {
		retentionTask(&s, metadata, fmt.Sprint("round-", i), "family", "", TaskDone, base.Add(time.Duration(i)*time.Second))
	}
	s.Agents = append(s.Agents,
		model.Agent{ID: "unknown", Status: model.Active, ParentID: "missing"},
		model.Agent{ID: "unrecorded", Status: model.Active, ParentID: "task:round-1", ParentUnrecorded: true},
		model.Agent{ID: "cycle-a", Status: model.Active, ParentID: "cycle-b"},
		model.Agent{ID: "cycle-b", Status: model.Done, ParentID: "cycle-a"})
	pruneTombstones(&s, metadata, "task:round-0")
	for _, id := range []string{"task:round-0", "task:round-299", "unknown", "unrecorded", "cycle-a", "cycle-b"} {
		if agentByID(&s, id) == nil {
			t.Errorf("selected member or real dependency missing: %s", id)
		}
	}
	if agentByID(&s, "task:round-1") != nil || agentByID(&s, "missing") != nil {
		t.Fatal("unknown ancestry was inferred")
	}
}

func TestTombstoneRetentionLargeBoundedRoster(t *testing.T) {
	const families, rounds, waiting, running = 1000, 24, 200, 10
	base := time.Date(2026, 11, 16, 0, 0, 0, 0, time.UTC)
	s := model.Snapshot{Agents: make([]model.Agent, 1, 1+families*rounds)}
	s.Agents[0] = model.Agent{ID: "root", Status: model.Active}
	metadata := make(map[string]TaskMeta, families*rounds)
	for f := range families {
		for r := range rounds {
			id := fmt.Sprintf("f%04d-r%02d", f, r)
			status := TaskDone
			if r == rounds-1 && f >= waiting && f < waiting+running {
				status = TaskRunning
			}
			retentionTask(&s, metadata, id, fmt.Sprint("family-", f), "", status, base.Add(time.Duration(r)*time.Second))
			if r == rounds-1 && f < waiting {
				retentionWaiting(metadata, id, f%2 == 0)
			} else {
				task := metadata[id]
				task.Outcome = OutcomeReportedDone
				task.Coordination = &TaskCoordination{Sequence: 1, Messages: []TaskMessage{{Seq: 1, TaskFrame: TaskFrame{Kind: "result"}}}}
				metadata[id] = task
			}
		}
	}
	started := time.Now()
	pruneTombstones(&s, metadata, "")
	t.Logf("input=%d, retained=%d, elapsed=%s", families*rounds, len(s.Agents)-1, time.Since(started))
	if len(s.Agents) != 1+waiting+running+maxTombstones {
		t.Fatalf("unacked history exceeded budget: retained=%d", len(s.Agents))
	}
	for f := range waiting + running {
		id := TaskMemberID(fmt.Sprintf("f%04d-r%02d", f, rounds-1))
		if agentByID(&s, id) == nil {
			t.Fatalf("required latest family missing: %s", id)
		}
	}
	want := model.MemberRetention{Total: families, Retained: waiting + running + maxTombstones, OmittedHistory: families * (rounds - 1)}
	if got := s.MemberRetention; got == nil || *got != want {
		t.Fatalf("coverage=%+v, want=%+v", got, want)
	}
}

func TestTombstoneRetentionDeepHistoryBudget(t *testing.T) {
	s := model.Snapshot{Agents: []model.Agent{{ID: "root", Status: model.Active}}}
	for i := range 2000 {
		parent := "root"
		if i > 0 {
			parent = fmt.Sprint("native-", i-1)
		}
		s.Agents = append(s.Agents, model.Agent{ID: fmt.Sprint("native-", i), ParentID: parent, Status: model.Complete, StatusAt: time.Unix(int64(i), 0)})
	}
	pruneTombstones(&s, nil, "")
	if len(s.Agents) != 1+maxTombstones {
		t.Fatalf("deep optional ancestors exceeded budget: %d", len(s.Agents))
	}
	for _, a := range s.Agents[1:] {
		if agentByID(&s, a.ParentID) == nil {
			t.Fatalf("optional member has a pruned parent: %s", a.ID)
		}
	}
}

func TestTombstoneRetentionLoaderAndSelectedDetail(t *testing.T) {
	l, m, _ := memberCancelFixture(t, "codex")
	parent := ""
	blocked := TaskMeta{ID: "old-blocked", TaskID: "old-blocked", Run: m.ID, ParentTaskID: &parent, Status: TaskDone,
		Outcome: OutcomeBlocked, Coordination: &TaskCoordination{NativeComplete: true},
		Report: &TaskReport{Status: "blocked", Summary: "等待回复"}, Created: time.Unix(1, 0)}
	writeTaskFixture(t, blocked, "pending reply")
	l.state.tasks.tasks[blocked.ID] = &taskMember{readOnly: true}
	for i := range 150 {
		id := fmt.Sprintf("new-%03d", i)
		meta := TaskMeta{ID: id, TaskID: id, Run: m.ID, ParentTaskID: &parent, Status: TaskDone, Created: time.Date(2027, 1, 1, 0, 0, i, 0, time.UTC)}
		writeTaskFixture(t, meta, "recent result")
		l.state.tasks.tasks[id] = &taskMember{readOnly: true}
	}
	s := l.Load(m)
	if agentByID(&s, TaskMemberID(blocked.ID)) == nil || s.MemberRetention == nil {
		t.Fatal("Loader did not pass current task coordination to retention")
	}
	if agentByID(&s, TaskMemberID("exact-execution")) != nil {
		t.Fatal("old history unexpectedly consumed latest-family budget")
	}
	selected, metadata, err := l.LoadMember(context.Background(), m, TaskMemberID("exact-execution"))
	if err != nil {
		t.Fatal(err)
	}
	if a := agentByID(&selected, TaskMemberID("exact-execution")); a == nil || lastAssistant(*a) != "exact-execution" {
		t.Fatalf("requested historical detail was pruned: %+v", a)
	}
	if agentByID(&selected, TaskMemberID("later-execution")) == nil || metadata["later-execution"].TaskID != "shared-family" {
		t.Fatal("selected history lost its real latest family representative")
	}
	stored, err := ReadTask(blocked.ID)
	if err != nil || stored.Status != TaskDone || stored.Outcome != OutcomeBlocked || stored.Report.Summary != "等待回复" {
		t.Fatalf("projection changed task state: %+v, err=%v", stored, err)
	}
}
