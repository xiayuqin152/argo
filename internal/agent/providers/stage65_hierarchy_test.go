package providers

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
	"loom/internal/control"
)

func strPtr(s string) *string { return &s }
func intPtr(v int) *int       { return &v }

func TestStage65SubtreeWorktreeStackingAndMerge(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	for _, k := range []string{"GIT_AUTHOR_NAME", "GIT_COMMITTER_NAME"} {
		t.Setenv(k, "fixture")
	}
	for _, k := range []string{"GIT_AUTHOR_EMAIL", "GIT_COMMITTER_EMAIL"} {
		t.Setenv(k, "fixture@example.invalid")
	}

	wsDir := filepath.Join(dir, "ws", "repos", "app")
	mainRepo := filepath.Join(wsDir, "main")
	if err := os.MkdirAll(mainRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	gitFixture(t, mainRepo, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(mainRepo, "base.txt"), []byte("root\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitFixture(t, mainRepo, "add", "base.txt")
	gitFixture(t, mainRepo, "commit", "-qm", "init main")
	mainReal, _ := filepath.EvalSymlinks(mainRepo)

	// 1. Plan & create L1 worktree from main checkout.
	l1Plan, err := planTaskWorktree(mainRepo, "feat/l1", "", "")
	if err != nil {
		t.Fatalf("plan L1 worktree: %v", err)
	}
	if err := createTaskWorktree(l1Plan); err != nil {
		t.Fatalf("create L1 worktree: %v", err)
	}
	if err := l1Plan.recordCheckout(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(l1Plan.Path, "l1.txt"), []byte("from-l1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitFixture(t, l1Plan.Path, "add", "l1.txt")
	gitFixture(t, l1Plan.Path, "commit", "-qm", "l1 commit")
	l1Head := gitFixture(t, l1Plan.Path, "rev-parse", "HEAD")

	// 2. Plan & create L2 worktree FROM L1's linked worktree (no explicit --base).
	// Must anchor Repo to mainReal, place sibling under repos/app/worktrees/feat-l2,
	// and stack Base="feat/l1" @ l1Head!
	l2Plan, err := planTaskWorktree(l1Plan.Path, "feat/l2", "", "")
	if err != nil {
		t.Fatalf("plan L2 worktree from L1: %v", err)
	}
	if l2Plan.Repo != mainReal {
		t.Fatalf("L2 Repo = %q, want main checkout %q", l2Plan.Repo, mainReal)
	}
	wantL2Dest := filepath.Join(filepath.Dir(mainReal), "worktrees", "feat-l2")
	if l2Plan.Path != wantL2Dest {
		t.Fatalf("L2 Path = %q, want sibling %q", l2Plan.Path, wantL2Dest)
	}
	if l2Plan.Base != "feat/l1" || l2Plan.BaseCommit != l1Head {
		t.Fatalf("L2 Base/BaseCommit = %q/%q, want feat/l1 / %q", l2Plan.Base, l2Plan.BaseCommit, l1Head)
	}
	if err := createTaskWorktree(l2Plan); err != nil {
		t.Fatalf("create L2 worktree: %v", err)
	}
	if err := l2Plan.recordCheckout(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(l2Plan.Path, "l2.txt"), []byte("from-l2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitFixture(t, l2Plan.Path, "add", "l2.txt")
	gitFixture(t, l2Plan.Path, "commit", "-qm", "l2 commit")

	// 3. Running L1 sub-leader with AutonomyShell merges direct child L2 into L1's own worktree
	// (self-busy exempt!), while refusing mainRepo and refusing non-child sibling tasks.
	now := time.Now().UTC()
	pid := os.Getpid()
	pstart := ProcessStart(pid)
	l1Meta := TaskMeta{
		ID: "t-l1", TaskID: "t-l1", Run: "run-team", CLI: "claude", Engine: "claude",
		Role: "sub-leader", Autonomy: AutonomyShell, ParentTaskID: strPtr(""), Level: intPtr(1),
		Workdir: l1Plan.Path, WriteRoot: l1Plan.Path, Worktree: l1Plan,
		Status: TaskRunning, PID: pid, ProcessStart: pstart, Created: now,
	}
	l2Meta := TaskMeta{
		ID: "t-l2", TaskID: "t-l2", Run: "run-team", CLI: "claude", Engine: "claude",
		Role: "coder", Autonomy: AutonomyShell, ParentTaskID: strPtr("t-l1"), Level: intPtr(2),
		Workdir: l2Plan.Path, WriteRoot: l2Plan.Path, Worktree: l2Plan,
		Status: TaskDone, Outcome: OutcomeReportedDone, Created: now.Add(time.Second), Finished: &now,
		Report: &TaskReport{Status: "done", Summary: "l2 done", Verified: []VerifiedStep{{Cmd: "true", OK: true}}},
	}
	writeTaskFixture(t, l1Meta, "l1 prompt")
	writeTaskFixture(t, l2Meta, "l2 prompt")
	t.Setenv("LOOM_RUN_ID", "run-team")

	// L1 must NEVER merge directly into mainRepo (even with AutonomyFull).
	if _, err := MergeTask("t-l2", mainRepo); err == nil {
		t.Fatal("expected L1 merge into mainRepo to be refused")
	}

	// Running L1 (AutonomyShell) merges direct child t-l2 into l1Plan.Path cleanly!
	res, err := MergeTask("t-l2", l1Plan.Path)
	if err != nil {
		t.Fatalf("running L1 merging direct child L2 into own worktree failed: %v", err)
	}
	if res.Target != "feat/l1" || res.Commit == "" {
		t.Fatalf("unexpected L2->L1 merge result: %+v", res)
	}
	if _, statErr := os.Stat(filepath.Join(l1Plan.Path, "l2.txt")); statErr != nil {
		t.Fatalf("l2.txt missing from L1 worktree after merge: %v", statErr)
	}

	// Verify TaskBoard --parent and LeadChildren filters + MergePreflightWithOptions.
	l1ChildrenRows, err := TaskBoard(BoardFilter{Parent: "t-l1"}, false)
	if err != nil || len(l1ChildrenRows) != 1 || l1ChildrenRows[0].Family != "t-l2" {
		t.Fatalf("TaskBoard(Parent=t-l1) = %+v, %v", l1ChildrenRows, err)
	}
	leadChildrenRows, err := TaskBoard(BoardFilter{Run: "run-team", LeadChildren: true}, false)
	if err != nil || len(leadChildrenRows) != 1 || leadChildrenRows[0].Family != "t-l1" {
		t.Fatalf("TaskBoard(LeadChildren) = %+v, %v", leadChildrenRows, err)
	}
	allRows, err := TaskBoard(BoardFilter{Run: "run-team"}, false)
	if err != nil || len(allRows) != 2 {
		t.Fatalf("TaskBoard(Run) = %+v, %v", allRows, err)
	}

	// Finish L1 and have L0 (unaffiliated / Lead) merge L1 into an integration worktree.
	l1Meta.Status, l1Meta.PID, l1Meta.ProcessStart, l1Meta.Finished = TaskDone, 0, "", &now
	writeTaskFixture(t, l1Meta, "l1 prompt")
	t.Setenv("LOOM_RUN_ID", "")

	integPlan, err := planTaskWorktree(mainRepo, "integ/release", "main", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := createTaskWorktree(integPlan); err != nil {
		t.Fatal(err)
	}
	pf := MergePreflightWithOptions(allRows, PreflightOptions{Into: "integ/release", LeadChildren: true})
	if pf.Supported && len(pf.Rows) != 0 {
		// Note: allRows still had l1 State="running" before re-reading board!
	}
	allRowsAfter, _ := TaskBoard(BoardFilter{Run: "run-team"}, false)
	pf2 := MergePreflightWithOptions(allRowsAfter, PreflightOptions{Into: "integ/release", LeadChildren: true})
	if pf2.Supported && (len(pf2.Rows) != 1 || pf2.Rows[0].Family != "t-l1" || len(pf2.Rows[0].Conflicts) != 0) {
		t.Fatalf("MergePreflightWithOptions(LeadChildren) = %+v", pf2)
	}
	l0Res, err := MergeTask("t-l1", integPlan.Path)
	if err != nil {
		t.Fatalf("L0 merge L1 into integ failed: %v", err)
	}
	if l0Res.Commit == "" {
		t.Fatalf("missing commit on L0 merge: %+v", l0Res)
	}
	for _, wantFile := range []string{"l1.txt", "l2.txt"} {
		if _, statErr := os.Stat(filepath.Join(integPlan.Path, wantFile)); statErr != nil {
			t.Fatalf("%s missing in integration worktree after L1->L0 merge: %v", wantFile, statErr)
		}
	}
}

func TestStage65SubtreeAuthScopingCascadeStopCompletionGuardAndReparent(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	now := time.Now().UTC()
	pid := os.Getpid()
	pstart := ProcessStart(pid)

	if err := store.Create(model.Manifest{
		ID: "lead-run", Leader: true, WorkspaceID: "ws-1", Created: now,
		Profile: model.Profile{Engine: "claude"}, NativeHome: dir,
		RootSessionID: "sess-lead", Transcript: filepath.Join(dir, "lead.jsonl"),
	}); err != nil {
		t.Fatal(err)
	}

	// Build hierarchy:
	// L0 (lead-run)
	//  ├── l1-a (running, caller = os.Getpid())
	//  │    └── l2-a (done with unacked message)
	//  │         └── l3-a (queued)
	//  └── l1-b (running, sibling subtree!)
	//       └── l2-b (done with unacked message, sibling's child!)
	msgFor := func(id string) *TaskCoordination {
		return &TaskCoordination{
			Sequence:       1,
			NativeComplete: true,
			Messages: []TaskMessage{{
				TaskFrame: TaskFrame{Version: TaskProtocolVersion, Kind: "result", Summary: "summary " + id,
					Report: &TaskReport{Status: "done", Summary: "ok", Verified: []VerifiedStep{{Cmd: "true", OK: true}}}},
				ID: id + ":r0:1", Seq: 1, At: now,
			}},
		}
	}
	l1a := TaskMeta{
		ID: "l1-a", TaskID: "l1-a", Run: "lead-run", CLI: "claude", Engine: "claude", Role: "sub-leader",
		Autonomy: AutonomyFull, ProtocolVersion: TaskProtocolVersion,
		ParentTaskID: strPtr(""), Level: intPtr(1), Workdir: dir,
		Status: TaskRunning, PID: pid, ProcessStart: pstart, Created: now,
	}
	l2a := TaskMeta{
		ID: "l2-a", TaskID: "l2-a", Run: "lead-run", CLI: "claude", Engine: "claude", Role: "sub-leader",
		Autonomy: AutonomyFull, ProtocolVersion: TaskProtocolVersion,
		ParentTaskID: strPtr("l1-a"), Level: intPtr(2), Workdir: dir,
		Status: TaskDone, Outcome: OutcomeReportedDone, Created: now.Add(time.Second), Finished: &now,
		Coordination: msgFor("l2-a"),
	}
	l3a := TaskMeta{
		ID: "l3-a", TaskID: "l3-a", Run: "lead-run", CLI: "claude", Engine: "claude", Role: "coder",
		Autonomy: AutonomyFull, ProtocolVersion: TaskProtocolVersion,
		ParentTaskID: strPtr("l2-a"), Level: intPtr(3), Workdir: dir,
		Status: TaskQueued, Created: now.Add(2 * time.Second),
	}
	l1b := TaskMeta{
		ID: "l1-b", TaskID: "l1-b", Run: "lead-run", CLI: "claude", Engine: "claude", Role: "sub-leader",
		Autonomy: AutonomyFull, ProtocolVersion: TaskProtocolVersion,
		ParentTaskID: strPtr(""), Level: intPtr(1), Workdir: dir,
		Status: TaskQueued, Created: now.Add(3 * time.Second),
	}
	l2b := TaskMeta{
		ID: "l2-b", TaskID: "l2-b", Run: "lead-run", CLI: "claude", Engine: "claude", Role: "coder",
		Autonomy: AutonomyFull, ProtocolVersion: TaskProtocolVersion,
		ParentTaskID: strPtr("l1-b"), Level: intPtr(2), Workdir: dir,
		Status: TaskDone, Outcome: OutcomeReportedDone, Created: now.Add(4 * time.Second), Finished: &now,
		Coordination: msgFor("l2-b"),
	}
	for _, m := range []TaskMeta{l1a, l2a, l3a, l1b, l2b} {
		writeTaskFixture(t, m, "prompt "+m.ID)
	}
	t.Setenv("LOOM_RUN_ID", "lead-run")

	// 1. Subtree isolation while calling as l1-a:
	// l1-a CAN observe/ack its own descendant l2-a, CANNOT ack/stop/events sibling l1-b or l2-b!
	if _, err := EventsTask("l2-a", 0, 0); err != nil {
		t.Fatalf("l1-a EventsTask on own child l2-a failed: %v", err)
	}
	if _, err := EventsTask("l2-b", 0, 0); err == nil || !strings.Contains(err.Error(), "subtree") {
		t.Fatalf("l1-a EventsTask on sibling child l2-b = %v, want subtree refusal", err)
	}
	if _, err := AckTask("l2-b", "l2-b:r0:1", ""); err == nil || !strings.Contains(err.Error(), "subtree") {
		t.Fatalf("l1-a AckTask on sibling child l2-b = %v, want subtree refusal", err)
	}
	if err := StopTask("l1-b"); err == nil || !strings.Contains(err.Error(), "subtree") {
		t.Fatalf("l1-a StopTask on sibling l1-b = %v, want subtree refusal", err)
	}
	if _, err := ReparentTask("l2-b", "l1-a"); err == nil || !strings.Contains(err.Error(), "subtree") {
		t.Fatalf("l1-a ReparentTask on sibling child l2-b = %v, want subtree refusal", err)
	}
	if _, err := ReparentTask("l2-a", "lead"); err == nil || !strings.Contains(err.Error(), "subtree") {
		t.Fatalf("l1-a ReparentTask to lead = %v, want subtree refusal", err)
	}

	// 2. `--children` inbox & active selection from l1-a only returns direct child l2-a (not l2-b or l3-a)!
	// Even WITHOUT `--children`, l1-a calling ReadTaskInbox cannot see sibling l2-b!
	unscopedInbox, err := ReadTaskInbox("", 50, "")
	if err != nil || len(unscopedInbox.Items) != 1 || unscopedInbox.Items[0].ExecutionID != "l2-a" {
		t.Fatalf("l1-a ReadTaskInbox(unscoped) leaked sibling items: %+v, %v", unscopedInbox, err)
	}
	inboxView, err := ReadTaskInboxWithOptions(TaskInboxOptions{Limit: 50, Children: true})
	if err != nil || len(inboxView.Items) != 1 || inboxView.Items[0].ExecutionID != "l2-a" {
		t.Fatalf("l1-a ReadTaskInboxWithOptions(Children:true) = %+v, %v", inboxView, err)
	}
	if inboxView.Items[0].Level == nil || *inboxView.Items[0].Level != 2 {
		t.Fatalf("inbox item missing Level=2: %+v", inboxView.Items[0])
	}
	// Ack l2-a from l1-a succeeds!
	if _, err := AckTask("l2-a", "l2-a:r0:1", ""); err != nil {
		t.Fatalf("l1-a AckTask on own child l2-a failed: %v", err)
	}

	// 3. Hierarchy Contract Header in TaskInput:
	inL1 := TaskInput(Role{Name: "sub-leader", Desc: "子负责人"}, l1a, "do work")
	if !strings.Contains(inL1, "当前层级 L1；直属上级：Lead（L0）") || !strings.Contains(inL1, "子负责人职责") {
		t.Fatalf("L1 TaskInput missing contract header:\n%s", inL1)
	}
	inL3 := TaskInput(Role{Name: "coder"}, l3a, "leaf work")
	if !strings.Contains(inL3, "当前已是 L3 叶节点，禁止继续拆派下级任务") {
		t.Fatalf("L3 TaskInput missing leaf prohibition:\n%s", inL3)
	}

	// 4. Release l1-a process identity -> act as L0 / operator:
	l1a.PID, l1a.ProcessStart = 0, ""
	writeTaskFixture(t, l1a, "prompt l1-a")
	t.Setenv("LOOM_RUN_ID", "")

	// Claude Stop hook guard on L0 run: blocks once because l1-a/l1-b/l3-a are active!
	stopPayload, _ := json.Marshal(map[string]any{"hook_event_name": "Stop", "stop_hook_active": false})
	if reason, block := StopHookBlockReason("lead-run", stopPayload); !block || !strings.Contains(reason, "l1-a") {
		t.Fatalf("StopHookBlockReason = (%q, %v), want block mentioning l1-a", reason, block)
	}
	stopPayload2, _ := json.Marshal(map[string]any{"hook_event_name": "Stop", "stop_hook_active": true})
	if _, block := StopHookBlockReason("lead-run", stopPayload2); block {
		t.Fatal("StopHookBlockReason must NOT loop when stop_hook_active=true")
	}

	// Completion guard in finishTask: if l1-a finishes claiming done while l3-a is still queued,
	// finishTask records ActiveChildren=["l3-a"] and taskOutcome downgrades to OutcomePartial!
	eventsPath, _ := TaskFile("l1-a", "events.jsonl")
	doneFrame := "```argo-task\n" +
		`{"v":1,"kind":"result","report":{"status":"done","summary":"premature done","changed":[],"commits":[],"verified":[{"cmd":"true","ok":true}],"assumptions":[],"blockers":[]}}` +
		"\n```"
	streamLines := jsonLines(t, claudeStream(doneFrame, false)...)
	if err := os.WriteFile(eventsPath, []byte(streamLines), 0o600); err != nil {
		t.Fatal(err)
	}
	l1aDone := mustRead(t, "l1-a")
	l1aDone.Report = &TaskReport{Status: "done", Summary: "premature done", Verified: []VerifiedStep{{Cmd: "true", OK: true}}}
	finishTask(&l1aDone, nil)
	if !slices.Equal(l1aDone.ActiveChildren, []string{"l3-a"}) {
		t.Fatalf("finishTask ActiveChildren = %v, want [l3-a]", l1aDone.ActiveChildren)
	}
	if got := taskOutcome(l1aDone); got != OutcomePartial {
		t.Fatalf("taskOutcome with ActiveChildren = %q, want %q", got, OutcomePartial)
	}

	// ReparentTask: L0 reparents l2-b under l1-a (stays L2), refuses cycle, refuses >L3!
	rep, err := ReparentTask("l2-b", "l1-a")
	if err != nil || rep.ParentTaskID == nil || *rep.ParentTaskID != "l1-a" || *rep.Level != 2 {
		t.Fatalf("ReparentTask(l2-b -> l1-a) = %+v, %v", rep, err)
	}
	if _, err := ReparentTask("l1-a", "l3-a"); err == nil {
		t.Fatal("expected cycle ReparentTask(l1-a -> l3-a) to fail")
	}
	// Reparenting l2-a (which has child l3-a) under l2-b (L2) would push l3-a to L4 -> must refuse!
	if _, err := ReparentTask("l2-a", "l2-b"); err == nil || !strings.Contains(err.Error(), "L3") {
		t.Fatalf("expected >L3 ReparentTask refusal, got %v", err)
	}

	// Cascade Stop vs KeepChildren:
	// Add a queued child under l1-b to test KeepChildren=true first, then Cascade!
	l2bActive := TaskMeta{
		ID: "l2-b-active", TaskID: "l2-b-active", Run: "lead-run", CLI: "claude", Engine: "claude",
		Autonomy: AutonomyFull, ProtocolVersion: TaskProtocolVersion,
		ParentTaskID: strPtr("l1-b"), Level: intPtr(2), Workdir: dir,
		Status: TaskQueued, Created: now.Add(5 * time.Second),
	}
	writeTaskFixture(t, l2bActive, "p")
	if _, err := StopTaskWithOptions("l1-b", StopTaskOptions{KeepChildren: true}); err != nil {
		t.Fatalf("StopTaskWithOptions(KeepChildren:true): %v", err)
	}
	if mustRead(t, "l1-b").Status != TaskCancelled || mustRead(t, "l2-b-active").Status != TaskQueued {
		t.Fatalf("KeepChildren=true did not preserve child: l1-b=%s l2-b-active=%s", mustRead(t, "l1-b").Status, mustRead(t, "l2-b-active").Status)
	}
	// Now cascade stop on l1-a stops deepest leaf l3-a too!
	stopped, err := StopTaskCascade("l1-a")
	if err != nil {
		t.Fatalf("StopTaskCascade(l1-a): %v", err)
	}
	if !slices.Contains(stopped, "l3-a") || mustRead(t, "l3-a").Status != TaskCancelled {
		t.Fatalf("cascade stop did not cancel l3-a: stopped=%v status=%s", stopped, mustRead(t, "l3-a").Status)
	}
}

func TestStage65WaitingParentSlotReleaseTierReservationAndTaskTelemetry(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	now := time.Now().UTC()
	pid := os.Getpid()
	pstart := ProcessStart(pid)

	// 1. Waiting-parent slot release when Total == 1:
	parent := TaskMeta{
		ID: "wait-parent", TaskID: "wait-parent", Run: "r1", CLI: "claude", Engine: "claude",
		Autonomy: AutonomyFull, Status: TaskRunning,
		PID: pid, ProcessStart: pstart, RunnerPID: pid, RunnerStart: pstart, Created: now,
	}
	child := TaskMeta{
		ID: "queued-child", TaskID: "queued-child", Run: "r1", CLI: "claude", Engine: "claude",
		Autonomy: AutonomyFull, ParentTaskID: strPtr("wait-parent"), Level: intPtr(2),
		Status: TaskQueued, Created: now.Add(time.Second),
	}
	writeTaskFixture(t, parent, "parent")
	writeTaskFixture(t, child, "child")

	limits := defaultTaskLimits()
	limits.Total = 1
	limits.Per = map[string]int{"claude": 1}

	// Without waiting lease, Total=1 holds child:
	actBefore := activeTasks([]TaskMeta{parent}, now)
	if reason, _ := limits.limitHold(actBefore, child); reason != QueueLimitTotal {
		t.Fatalf("before lease: limitHold = %q, want %q", reason, QueueLimitTotal)
	}

	// Acquire waiting lease as verified parent -> slot released for child!
	callerMeta, targets := resolveWaitingCallerTask([]string{"queued-child"})
	if callerMeta == nil || callerMeta.ID != "wait-parent" || len(targets) != 1 {
		t.Fatalf("resolveWaitingCallerTask = (%+v, %v)", callerMeta, targets)
	}
	lease := acquireWaitingLease(callerMeta, targets)
	if lease == nil {
		t.Fatal("acquireWaitingLease returned nil")
	}
	actDuring := activeTasks([]TaskMeta{parent}, now)
	if reason, msg := limits.limitHold(actDuring, child); reason != "" {
		t.Fatalf("during waiting lease: limitHold = (%q, %q), want fit", reason, msg)
	}
	// Host CPU/Mem gate still applies unchanged!
	limits.MaxCPU = 0.75
	if reason, _ := limits.usageHold(TaskUsage{CPU: 82, Mem: 30}); reason != QueueCPU {
		t.Fatalf("host CPU gate bypassed: got %q, want %q", reason, QueueCPU)
	}
	capView := TaskCapacityOf([]TaskMeta{parent, child}, limits, KeepFull{}, now)
	if capView.Waiting != 1 || capView.Active != 0 || capView.Rows[0].Free != 1 {
		t.Fatalf("TaskCapacityOf during waiting lease = %+v", capView)
	}
	lease.release()
	actAfter := activeTasks([]TaskMeta{parent}, now)
	if reason, _ := limits.limitHold(actAfter, child); reason != QueueLimitTotal {
		t.Fatalf("after lease release: limitHold = %q, want %q", reason, QueueLimitTotal)
	}

	// 2. Frontier-tier reservation (`TierReserved: {"frontier": 2}`, `Total: 4`):
	tierLim := defaultTaskLimits()
	tierLim.Total = 4
	tierLim.TierReserved = map[string]int{"frontier": 2}
	tierLim.TierLimits = map[string]int{"frontier": 3}
	activeWorkers := []TaskMeta{
		{CLI: "claude", Engine: "claude", Tier: "eng", TierRank: 2},
		{CLI: "claude", Engine: "claude", Tier: "eng", TierRank: 2},
	}
	// 3rd rank-2 worker is held so 2 slots remain reserved for frontier!
	if reason, _ := tierLim.limitHold(activeWorkers, TaskMeta{CLI: "claude", Engine: "claude", Tier: "eng", TierRank: 2}); reason != QueueTierReserved {
		t.Fatalf("3rd rank-2 worker reason = %q, want %q", reason, QueueTierReserved)
	}
	// Rank-1 frontier reviewer/sub-leader draws from its own reservation and fits!
	if reason, msg := tierLim.limitHold(activeWorkers, TaskMeta{CLI: "codex", Engine: "codex", Tier: "opus-top", TierRank: 1}); reason != "" {
		t.Fatalf("rank-1 frontier task held: (%q, %q)", reason, msg)
	}

	// 3. Background task streaming usage dedup (Claude split assistant + result & Codex cached input):
	claudeTask := TaskMeta{
		ID: "u-claude", TaskID: "u-claude", Run: "r1", CLI: "claude", Engine: "claude",
		Model: "claude-sonnet-5-5", Status: TaskDone, Created: now, Finished: &now,
	}
	claudeDir := writeTaskFixture(t, claudeTask, "p")
	claudeEvents := strings.Join([]string{
		`{"type":"assistant","message":{"id":"msg-1","model":"claude-sonnet-5-5","usage":{"input_tokens":100,"output_tokens":10,"cache_read_input_tokens":500,"cache_creation_input_tokens":50},"content":[{"type":"text","text":"part1"}]}}`,
		`{"type":"assistant","message":{"id":"msg-1","model":"claude-sonnet-5-5","usage":{"input_tokens":100,"output_tokens":45,"cache_read_input_tokens":500,"cache_creation_input_tokens":50},"content":[{"type":"tool_use","id":"tu1","name":"Bash","input":{"command":"true"}}]}}`,
		`{"type":"assistant","parent_tool_use_id":"sub-1","message":{"id":"msg-sub","model":"claude-haiku-5-5","usage":{"input_tokens":30,"output_tokens":20,"cache_read_input_tokens":0,"cache_creation_input_tokens":0},"content":[{"type":"text","text":"sub"}]}}`,
		`{"type":"result","is_error":false,"usage":{"input_tokens":9999,"output_tokens":9999}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(claudeDir, "events.jsonl"), []byte(claudeEvents), 0o600); err != nil {
		t.Fatal(err)
	}
	tmClaude := &taskMember{readOnly: true}
	if err := tmClaude.refreshContents(context.Background(), "u-claude", "lead", true); err != nil {
		t.Fatalf("tmClaude.refreshContents: %v", err)
	}
	telC := tmClaude.agent.Usage.Telemetry
	if telC == nil || telC.Requests != 2 || telC.InputTokens != 130 || telC.OutputTokens != 65 || telC.CacheReadTokens != 500 || telC.CacheCreationTokens != 50 {
		t.Fatalf("Claude task telemetry = %+v, want req=2 in=130 out=65 read=500 write=50", telC)
	}
	if len(tmClaude.agent.Usage.ByModel) != 2 {
		t.Fatalf("Claude task ByModel = %+v, want 2 models", tmClaude.agent.Usage.ByModel)
	}

	codexTask := TaskMeta{
		ID: "u-codex", TaskID: "u-codex", Run: "r1", CLI: "codex", Engine: "codex",
		Model: "gpt-5-codex", Status: TaskDone, Created: now, Finished: &now,
	}
	codexDir := writeTaskFixture(t, codexTask, "p")
	codexEvents := `{"type":"turn.completed","usage":{"input_tokens":1000,"cached_input_tokens":700,"output_tokens":200}}` + "\n"
	if err := os.WriteFile(filepath.Join(codexDir, "events.jsonl"), []byte(codexEvents), 0o600); err != nil {
		t.Fatal(err)
	}
	tmCodex := &taskMember{readOnly: true}
	if err := tmCodex.refreshContents(context.Background(), "u-codex", "lead", true); err != nil {
		t.Fatalf("tmCodex.refreshContents: %v", err)
	}
	telX := tmCodex.agent.Usage.Telemetry
	if telX == nil || telX.Requests != 1 || telX.InputTokens != 300 || telX.OutputTokens != 200 || telX.CacheReadTokens != 700 || tmCodex.agent.Usage.Context != 1200 {
		t.Fatalf("Codex task telemetry = %+v context=%d", telX, tmCodex.agent.Usage.Context)
	}
}

func TestStage65BlindReviewTreeSHAAndContextSnapshots(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	for _, k := range []string{"GIT_AUTHOR_NAME", "GIT_COMMITTER_NAME"} {
		t.Setenv(k, "fixture")
	}
	for _, k := range []string{"GIT_AUTHOR_EMAIL", "GIT_COMMITTER_EMAIL"} {
		t.Setenv(k, "fixture@example.invalid")
	}

	rec := filepath.Join(dir, "rec")
	for _, cliName := range []string{"claude", "codex"} {
		fakeCLI(t, filepath.Join(dir, cliName), rec, jsonLines(t, claudeStream(reportBlock, false)...), reportBlock, "", 0)
	}
	runner := testRunner(t, dir)

	repo := newGitRepo(t)
	wtPlan, err := planTaskWorktree(repo, "feat/impl", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := createTaskWorktree(wtPlan); err != nil {
		t.Fatal(err)
	}
	if err := wtPlan.recordCheckout(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtPlan.Path, "service.go"), []byte("package app\nfunc Add(a, b int) int { return a + b }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitFixture(t, wtPlan.Path, "add", "service.go")
	gitFixture(t, wtPlan.Path, "commit", "-qm", "implement Add")

	now := time.Now().UTC()
	exitZero := 0
	implMeta := TaskMeta{
		ID: "impl-1", TaskID: "impl-1", Name: "实现加法模块", Run: "team-r",
		CLI: "claude", Engine: "claude", Role: "coder", Autonomy: AutonomyFull,
		ProtocolVersion: TaskProtocolVersion, Workdir: wtPlan.Path, Worktree: wtPlan,
		Status: TaskDone, Outcome: OutcomeReportedDone, Created: now, Finished: &now,
		Report: &TaskReport{
			Status:   "done",
			Summary:  "AUTHOR_SELF_PRAISE_DO_NOT_LEAK_9912",
			Changed:  []string{"service.go"},
			Verified: []VerifiedStep{{Cmd: "AUTHOR_FAKE_CMD_DO_NOT_LEAK", OK: true}},
		},
		Check:      &TaskCheck{Command: "go test ./...", State: CheckStatePassed, ExitCode: &exitZero, Started: now, Finished: &now},
		Crosscheck: []VerifiedCrosscheck{{Cmd: "AUTHOR_FAKE_CMD_DO_NOT_LEAK", Found: CrossOK, ExitCode: &exitZero}},
		Guard:      &TaskGuard{Total: 1, Hits: []GuardHit{{Rule: GuardSkip, Path: "service_test.go", Line: 14, Text: "AUTHOR_GUARD_LINE_TEXT"}}},
	}
	writeTaskFixture(t, implMeta, "AUTHOR_ORIGINAL_PROMPT_SECRET_7741")
	t.Setenv("LOOM_RUN_ID", "team-r")

	// 1. Context-file guards: symlinks, non-regular FIFOs, secret filenames, and secret contents MUST fail closed!
	ctxGood := filepath.Join(dir, "architecture-spec.md")
	if err := os.WriteFile(ctxGood, []byte("CONTEXT_BODY_NEVER_INLINED_8833\nDesign constraints.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	symPath := filepath.Join(dir, "link-spec.md")
	if err := os.Symlink(ctxGood, symPath); err != nil {
		t.Fatal(err)
	}
	envSecretPath := filepath.Join(dir, ".env")
	if err := os.WriteFile(envSecretPath, []byte("PORT=8080\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	inlineSecretPath := filepath.Join(dir, "notes.txt")
	const rawLeakToken = "sk-proj-abcdefghijklmnopqrstuvwxyz123456"
	if err := os.WriteFile(inlineSecretPath, []byte("key is "+rawLeakToken+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	fifoPath := filepath.Join(dir, "pipe.md")
	if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatal(err)
	}

	jsonSecretPath := filepath.Join(dir, "app-config.json")
	if err := os.WriteFile(jsonSecretPath, []byte(`{"api_key":"live_9f8e7d6c5b4a1234true"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	otherTaskPrompt, _ := TaskFile("impl-1", "prompt.md")
	for _, badFile := range []string{symPath, envSecretPath, inlineSecretPath, fifoPath, jsonSecretPath, otherTaskPrompt} {
		_, berr := StartTaskSpec(TaskSpec{CLI: "claude", Workdir: dir, Autonomy: AutonomyReadonly, Prompt: "check", ContextFiles: []string{badFile}}, runner)
		var ce *control.Error
		if !errors.As(berr, &ce) || ce.Code != control.CodeUsage {
			t.Fatalf("expected CodeUsage for bad --context-file %s, got %v", badFile, berr)
		}
		if strings.Contains(berr.Error(), rawLeakToken) {
			t.Fatalf("error echoed raw secret token: %v", berr)
		}
	}

	// 2. Start blind review (`ReviewTask: "impl-1"`) with valid `--context-file`:
	revTask := tasker{t}.await(StartTaskSpec(TaskSpec{
		CLI:          "claude",
		ReviewTask:   "impl-1",
		ContextFiles: []string{ctxGood},
		Prompt:       "重点核查整数溢出边界",
	}, runner))
	if revTask.Autonomy != AutonomyReadonly {
		t.Fatalf("blind review Autonomy = %q, want readonly", revTask.Autonomy)
	}
	if revTask.ReviewTarget == nil || revTask.ReviewTarget.TaskID != "impl-1" || revTask.ReviewTarget.TreeSHA == "" {
		t.Fatalf("missing ReviewTarget on blind review task: %+v", revTask.ReviewTarget)
	}
	if len(revTask.ContextFiles) != 1 {
		t.Fatalf("expected 1 ContextFile, got %+v", revTask.ContextFiles)
	}
	snapStat, err := os.Stat(revTask.ContextFiles[0].Snapshot)
	if err != nil || snapStat.Mode().Perm() != 0o400 {
		t.Fatalf("snapshot mode = %v (err=%v), want 0400", snapStat, err)
	}
	// Mutate/delete source file -> 0400 snapshot stays immutable!
	if err := os.Remove(ctxGood); err != nil {
		t.Fatal(err)
	}
	snapBytes, err := os.ReadFile(revTask.ContextFiles[0].Snapshot)
	if err != nil || !strings.Contains(string(snapBytes), "CONTEXT_BODY_NEVER_INLINED_8833") {
		t.Fatalf("snapshot corrupted after source removal: %q %v", snapBytes, err)
	}

	// Verify saved prompt.md has ZERO author leakage and ZERO raw context-file body!
	revPromptPath, _ := TaskFile(revTask.ID, "prompt.md")
	revPromptBytes, err := os.ReadFile(revPromptPath)
	if err != nil {
		t.Fatal(err)
	}
	revPrompt := string(revPromptBytes)
	for _, forbidden := range []string{
		"AUTHOR_ORIGINAL_PROMPT_SECRET_7741",
		"AUTHOR_SELF_PRAISE_DO_NOT_LEAK_9912",
		"AUTHOR_FAKE_CMD_DO_NOT_LEAK",
		"AUTHOR_GUARD_LINE_TEXT",
		"CONTEXT_BODY_NEVER_INLINED_8833",
	} {
		if strings.Contains(revPrompt, forbidden) {
			t.Fatalf("blind review prompt leaked %q:\n%s", forbidden, revPrompt)
		}
	}
	for _, required := range []string{"service.go", "重点核查整数溢出边界", revTask.ContextFiles[0].Snapshot, "权限 0400"} {
		if !strings.Contains(revPrompt, required) {
			t.Fatalf("blind review prompt missing %q:\n%s", required, revPrompt)
		}
	}

	// 3. TreeSHA review freshness & `--require-reviewed` merge gate:
	integPlan, err := planTaskWorktree(repo, "integ/gate", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := createTaskWorktree(integPlan); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LOOM_RUN_ID", "")

	// Unreviewed merge with RequireReviewed:true MUST refuse!
	if _, err := MergeTaskWithOptions("impl-1", integPlan.Path, MergeOptions{RequireReviewed: true}); err == nil || !strings.Contains(err.Error(), "尚未审查验收") {
		t.Fatalf("expected unreviewed gate refusal, got %v", err)
	}
	// Accept review -> records TreeSHA!
	accepted, err := SetTaskReview("impl-1", ReviewChange{State: ReviewAccepted})
	if err != nil || accepted.TreeSHA == "" {
		t.Fatalf("SetTaskReview accepted = %+v, %v", accepted, err)
	}
	// Commit-message amend keeps exact same tree SHA -> MUST remain fresh!
	gitFixture(t, wtPlan.Path, "commit", "--amend", "-qm", "reworded commit message")
	if stale, reason := TaskReviewFreshness(&accepted, wtPlan); stale {
		t.Fatalf("commit-message amend falsely marked TreeSHA stale: %s", reason)
	}
	// Actual file edit + commit changes tree SHA -> MUST turn stale and block RequireReviewed merge!
	if err := os.WriteFile(filepath.Join(wtPlan.Path, "service.go"), []byte("package app\nfunc Add(a, b int) int { return a + b + 1 }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitFixture(t, wtPlan.Path, "add", "service.go")
	gitFixture(t, wtPlan.Path, "commit", "-qm", "sneaky post-review edit")
	stale, reason := TaskReviewFreshness(&accepted, wtPlan)
	if !stale || !strings.Contains(reason, "tree") {
		t.Fatalf("expected stale TreeSHA after code change, got stale=%v reason=%q", stale, reason)
	}
	boardRows, err := TaskBoard(BoardFilter{Run: "team-r"}, false)
	if err != nil {
		t.Fatal(err)
	}
	foundStaleRow := false
	for _, r := range boardRows {
		if r.Family == "impl-1" && r.ReviewStale {
			foundStaleRow = true
		}
	}
	if !foundStaleRow {
		t.Fatalf("TaskBoard did not surface ReviewStale on impl-1: %+v", boardRows)
	}
	if _, err := MergeTaskWithOptions("impl-1", integPlan.Path, MergeOptions{RequireReviewed: true}); err == nil || !strings.Contains(err.Error(), "已失效") {
		t.Fatalf("expected stale review merge refusal, got %v", err)
	}

	// Re-accept current tree -> MergeTaskWithOptions(RequireReviewed:true) succeeds!
	if _, err := SetTaskReview("impl-1", ReviewChange{State: ReviewAccepted}); err != nil {
		t.Fatal(err)
	}
	mergedRes, err := MergeTaskWithOptions("impl-1", integPlan.Path, MergeOptions{RequireReviewed: true})
	if err != nil || mergedRes.Commit == "" {
		t.Fatalf("MergeTaskWithOptions after re-acceptance failed: %+v %v", mergedRes, err)
	}
	finalRev, err := ReadTaskReview("impl-1")
	if err != nil || finalRev == nil || finalRev.State != ReviewMerged || finalRev.TreeSHA == "" {
		t.Fatalf("final review after merge = %+v, %v", finalRev, err)
	}
}
