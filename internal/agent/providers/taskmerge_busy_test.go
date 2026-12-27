package providers

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func deadTestPID(t *testing.T) int {
	t.Helper()
	cmd := exec.Command("sh", "-c", "exit 0")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pid := cmd.Process.Pid
	_ = cmd.Wait()
	return pid
}

// liveTestPID starts a short-lived sibling child process (not os.Getpid() and
// not an ancestor of the test process) so sibling task fixtures appear alive
// without turning the test process itself into that restricted task caller.
func liveTestPID(t *testing.T) (int, string) {
	t.Helper()
	cmd := exec.Command("sleep", "60")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	pid := cmd.Process.Pid
	return pid, ProcessStart(pid)
}

// Regression for providers-race-and-task-merge-miss-live-writers-and-active-checks:
// PickRace --merge (into == "") must refuse to merge into rec.Repo while a live
// writer task, a live --add-dir writer, or an unsettled Argo --check overlaps
// the main checkout, while refreshing dead/crashed tasks so they never wedge.
func TestPickRaceMergeIntoMainCheckoutChecksWritersAddDirsAndChecks(t *testing.T) {
	if isolate(t) {
		return
	}
	e := raceEnv(t)
	rec := e.fixtureRace(t, "rbusy", "alpha", "beta")
	now := time.Now().UTC()
	selfPID, selfStart := liveTestPID(t)
	deadPID := deadTestPID(t)

	otherRepo := newGitRepo(t)
	subDir := filepath.Join(e.repo, "sub")
	if err := os.MkdirAll(subDir, 0700); err != nil {
		t.Fatal(err)
	}

	// 1) Live writer task in main checkout (clean git status) must block PickRace --merge.
	writeTaskFixture(t, TaskMeta{
		ID: "main-writer", CLI: "claude", Engine: "claude", Autonomy: AutonomyFull,
		Workdir: e.repo, WriteRoot: e.repo, Status: TaskRunning,
		PID: selfPID, RunnerPID: selfPID, RunnerStart: selfStart, Created: now,
	}, "p")
	mustRefuse(t, e, rec, "alpha", true, "conflict", "main-writer", manual(rec, "alpha"))
	writeTaskFixture(t, TaskMeta{
		ID: "main-writer", CLI: "claude", Engine: "claude", Autonomy: AutonomyFull,
		Workdir: e.repo, WriteRoot: e.repo, Status: TaskDone, Finished: &now, Created: now,
	}, "p")

	// 2) Legacy live writer task without WriteRoot (only Workdir inside main checkout) must block.
	writeTaskFixture(t, TaskMeta{
		ID: "legacy-writer", CLI: "claude", Engine: "claude", Autonomy: AutonomyShell,
		Workdir: subDir, WriteRoot: "", Status: TaskRunning,
		PID: selfPID, RunnerPID: selfPID, RunnerStart: selfStart, Created: now,
	}, "p")
	mustRefuse(t, e, rec, "alpha", true, "conflict", "legacy-writer")
	writeTaskFixture(t, TaskMeta{
		ID: "legacy-writer", CLI: "claude", Engine: "claude", Autonomy: AutonomyShell,
		Workdir: subDir, WriteRoot: "", Status: TaskDone, Finished: &now, Created: now,
	}, "p")

	// 3) Live Claude writer in another checkout whose --add-dir overlaps main checkout must block.
	writeTaskFixture(t, TaskMeta{
		ID: "adddir-writer", CLI: "claude", Engine: "claude", Autonomy: AutonomyFull,
		Workdir: otherRepo, WriteRoot: otherRepo, AddDirs: []string{subDir}, Status: TaskRunning,
		PID: selfPID, RunnerPID: selfPID, RunnerStart: selfStart, Created: now,
	}, "p")
	mustRefuse(t, e, rec, "alpha", true, "conflict", "adddir-writer")
	writeTaskFixture(t, TaskMeta{
		ID: "adddir-writer", CLI: "claude", Engine: "claude", Autonomy: AutonomyFull,
		Workdir: otherRepo, WriteRoot: otherRepo, AddDirs: []string{subDir}, Status: TaskDone, Finished: &now, Created: now,
	}, "p")

	// 4) Ended task (even readonly with WriteRoot == "" via ConfirmTaskCheck) running an Argo --check in main checkout must block.
	confirmedAt := now
	writeTaskFixture(t, TaskMeta{
		ID: "active-check", CLI: "claude", Engine: "claude", Autonomy: AutonomyReadonly,
		Workdir: e.repo, WriteRoot: "", Status: TaskDone, Outcome: OutcomeReportedDone, Finished: &now,
		RunnerPID: selfPID, RunnerStart: selfStart,
		CheckSpec: &TaskCheckSpec{Command: "go test ./...", Source: CheckSourceRepo, ConfirmedAt: &confirmedAt},
		Check:     &TaskCheck{State: checkRunning, Command: "go test ./...", Started: now},
		Created:   now,
	}, "p")
	mustRefuse(t, e, rec, "alpha", true, "conflict", "active-check")

	// 5) Queued Argo --check in main checkout must also block.
	writeTaskFixture(t, TaskMeta{
		ID: "active-check", CLI: "claude", Engine: "claude", Autonomy: AutonomyReadonly,
		Workdir: e.repo, WriteRoot: "", Status: TaskDone, Outcome: OutcomeReportedDone, Finished: &now,
		RunnerPID: selfPID, RunnerStart: selfStart,
		CheckSpec: &TaskCheckSpec{Command: "go test ./...", Source: CheckSourceRepo, ConfirmedAt: &confirmedAt},
		Check:     &TaskCheck{State: checkRunning, Command: "go test ./...", Queued: &now},
		Created:   now,
	}, "p")
	mustRefuse(t, e, rec, "alpha", true, "conflict", "active-check")

	// Settle the check.
	writeTaskFixture(t, TaskMeta{
		ID: "active-check", CLI: "claude", Engine: "claude", Autonomy: AutonomyReadonly,
		Workdir: e.repo, WriteRoot: "", Status: TaskDone, Outcome: OutcomeReportedDone, Finished: &now,
		CheckSpec: &TaskCheckSpec{Command: "go test ./...", Source: CheckSourceRepo, ConfirmedAt: &confirmedAt},
		Check:     &TaskCheck{State: "passed", Command: "go test ./...", Started: now, Finished: &now},
		Created:   now,
	}, "p")

	// 6) Crashed writer task (meta.json still TaskRunning, dead PID/RunnerPID)
	// plus a live readonly task without check must NOT wedge PickRace --merge.
	writeTaskFixture(t, TaskMeta{
		ID: "crashed-writer", CLI: "claude", Engine: "claude", Autonomy: AutonomyFull,
		Workdir: e.repo, WriteRoot: e.repo, Status: TaskRunning,
		PID: deadPID, RunnerPID: deadPID, RunnerStart: "dead-start", Created: now.Add(-time.Hour),
	}, "p")
	writeTaskFixture(t, TaskMeta{
		ID: "ro-observer", CLI: "claude", Engine: "claude", Autonomy: AutonomyReadonly,
		Workdir: e.repo, WriteRoot: "", Status: TaskRunning,
		PID: selfPID, RunnerPID: selfPID, RunnerStart: selfStart, Created: now,
	}, "p")

	res, err := PickRace(rec.ID, "alpha", true, RemoveOptions{})
	if err != nil || res.Merged == nil {
		t.Fatalf("PickRace --merge after crashed writer should succeed: res=%+v err=%v", res, err)
	}
	refreshed, err := ReadTask("crashed-writer")
	if err != nil || !refreshed.Ended() {
		t.Fatalf("crashed-writer should have been refreshed to ended: %+v err=%v", refreshed, err)
	}
}

// Regression for providers-race-and-task-merge-miss-live-writers-and-active-checks:
// checkMergeInto (used by MergeTask and PickRaceInto --into) must reject
// merging into an integration checkout under active/queued --check runs,
// overlapping --add-dir writers, or legacy empty-WriteRoot writers, and must
// refresh crashed tasks instead of wedging permanently.
func TestMergeTaskAndPickRaceIntoChecksAddDirsActiveChecksAndCrashedWriters(t *testing.T) {
	if isolate(t) {
		return
	}
	e := raceEnv(t)
	dir := filepath.Dir(e.repo)
	for _, k := range []string{"GIT_AUTHOR_NAME", "GIT_COMMITTER_NAME"} {
		t.Setenv(k, "fixture")
	}
	for _, k := range []string{"GIT_AUTHOR_EMAIL", "GIT_COMMITTER_EMAIL"} {
		t.Setenv(k, "fixture@invalid")
	}

	integ := filepath.Join(dir, "integ")
	gitFixture(t, e.repo, "worktree", "add", "-q", "-b", "next", integ)
	integLink := filepath.Join(dir, "integ-link")
	if err := os.Symlink(integ, integLink); err != nil {
		t.Fatal(err)
	}
	otherRepo := newGitRepo(t)

	// Prepare a finished task worktree for MergeTask.
	plan, err := planTaskWorktree(e.repo, "feat/mt", "next", filepath.Join(dir, "wt-mt"))
	if err != nil {
		t.Fatal(err)
	}
	if err := createTaskWorktree(plan); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(plan.Path, "mt.txt"), []byte("mt\n"), 0600); err != nil {
		t.Fatal(err)
	}
	gitFixture(t, plan.Path, "add", "-A")
	gitFixture(t, plan.Path, "commit", "-qm", "mt commit")
	now := time.Now().UTC()
	writeTaskFixture(t, TaskMeta{
		ID: "mt1", CLI: "claude", Engine: "claude", Autonomy: AutonomyFull,
		Workdir: plan.Path, WriteRoot: plan.Path, Worktree: plan,
		Status: TaskDone, Finished: &now, Created: now,
	}, "p")

	// Prepare a finished race for PickRaceInto --into.
	rec := e.fixtureRace(t, "rinto", "alpha", "beta")

	selfPID, selfStart := liveTestPID(t)
	deadPID := deadTestPID(t)

	integState := func() string {
		return gitFixture(t, integ, "rev-parse", "HEAD") + gitFixture(t, integ, "status", "--porcelain", "--untracked-files=all")
	}
	assertBothRefused := func(why, wantID string) {
		t.Helper()
		before := integState()
		for _, op := range []struct {
			name string
			run  func() error
		}{
			{"MergeTask", func() error { _, err := MergeTask("mt1", integ); return err }},
			{"PickRaceInto", func() error { _, err := PickRaceInto(rec.ID, "alpha", true, integ, RemoveOptions{}); return err }},
		} {
			err := op.run()
			var re *RaceError
			if err == nil || !errors.As(err, &re) || re.Kind != "conflict" {
				t.Fatalf("%s (%s): expected conflict RaceError, got %v", op.name, why, err)
			}
			if !strings.Contains(err.Error(), wantID) {
				t.Fatalf("%s (%s): error %v lacks task ID %q", op.name, why, err, wantID)
			}
		}
		if integState() != before {
			t.Fatalf("%s mutated integration checkout", why)
		}
	}

	// 1) Active running Argo --check in integ blocks both MergeTask and PickRaceInto --into.
	writeTaskFixture(t, TaskMeta{
		ID: "integ-check", CLI: "claude", Engine: "claude", Autonomy: AutonomyFull,
		Workdir: integ, WriteRoot: integ, Status: TaskDone, Outcome: OutcomeReportedDone, Finished: &now,
		RunnerPID: selfPID, RunnerStart: selfStart,
		CheckSpec: &TaskCheckSpec{Command: "go test ./...", Source: CheckSourceTask},
		Check:     &TaskCheck{State: checkRunning, Command: "go test ./...", Started: now},
		Created:   now,
	}, "p")
	assertBothRefused("running check in integ", "integ-check")

	// 2) Queued Argo --check in integ also blocks both.
	writeTaskFixture(t, TaskMeta{
		ID: "integ-check", CLI: "claude", Engine: "claude", Autonomy: AutonomyFull,
		Workdir: integ, WriteRoot: integ, Status: TaskDone, Outcome: OutcomeReportedDone, Finished: &now,
		RunnerPID: selfPID, RunnerStart: selfStart,
		CheckSpec: &TaskCheckSpec{Command: "go test ./...", Source: CheckSourceTask},
		Check:     &TaskCheck{State: checkRunning, Command: "go test ./...", Queued: &now},
		Created:   now,
	}, "p")
	assertBothRefused("queued check in integ", "integ-check")

	// Settle the check.
	writeTaskFixture(t, TaskMeta{
		ID: "integ-check", CLI: "claude", Engine: "claude", Autonomy: AutonomyFull,
		Workdir: integ, WriteRoot: integ, Status: TaskDone, Outcome: OutcomeReportedDone, Finished: &now,
		CheckSpec: &TaskCheckSpec{Command: "go test ./...", Source: CheckSourceTask},
		Check:     &TaskCheck{State: "passed", Command: "go test ./...", Started: now, Finished: &now},
		Created:   now,
	}, "p")

	// 3) Live --add-dir writer (pointing via symlink to integ) blocks both.
	writeTaskFixture(t, TaskMeta{
		ID: "integ-adddir", CLI: "claude", Engine: "claude", Autonomy: AutonomyFull,
		Workdir: otherRepo, WriteRoot: otherRepo, AddDirs: []string{integLink}, Status: TaskRunning,
		PID: selfPID, RunnerPID: selfPID, RunnerStart: selfStart, Created: now,
	}, "p")
	assertBothRefused("--add-dir writer overlapping integ", "integ-adddir")
	writeTaskFixture(t, TaskMeta{
		ID: "integ-adddir", CLI: "claude", Engine: "claude", Autonomy: AutonomyFull,
		Workdir: otherRepo, WriteRoot: otherRepo, AddDirs: []string{integLink}, Status: TaskDone, Finished: &now, Created: now,
	}, "p")

	// 4) Legacy writer with empty WriteRoot and Workdir == integ blocks both.
	writeTaskFixture(t, TaskMeta{
		ID: "integ-legacy", CLI: "claude", Engine: "claude", Autonomy: AutonomyWorkspace,
		Workdir: integ, WriteRoot: "", Status: TaskRunning,
		PID: selfPID, RunnerPID: selfPID, RunnerStart: selfStart, Created: now,
	}, "p")
	assertBothRefused("legacy writer without WriteRoot", "integ-legacy")
	writeTaskFixture(t, TaskMeta{
		ID: "integ-legacy", CLI: "claude", Engine: "claude", Autonomy: AutonomyWorkspace,
		Workdir: integ, WriteRoot: "", Status: TaskDone, Finished: &now, Created: now,
	}, "p")

	// 5) Crashed writer in integ (and a settled task whose directory vanished)
	// must NOT wedge MergeTask or PickRaceInto --into.
	writeTaskFixture(t, TaskMeta{
		ID: "integ-crashed", CLI: "claude", Engine: "claude", Autonomy: AutonomyFull,
		Workdir: integ, WriteRoot: integ, Status: TaskRunning,
		PID: deadPID, RunnerPID: deadPID, RunnerStart: "dead-start", Created: now.Add(-time.Hour),
	}, "p")
	writeTaskFixture(t, TaskMeta{
		ID: "vanished-settled", CLI: "claude", Engine: "claude", Autonomy: AutonomyFull,
		Workdir: filepath.Join(dir, "gone-dir"), WriteRoot: filepath.Join(dir, "gone-dir"),
		Status: TaskDone, Finished: &now, Created: now.Add(-time.Hour),
	}, "p")

	mres, err := MergeTask("mt1", integ)
	if err != nil || mres.Commit == "" {
		t.Fatalf("MergeTask after crashed writer should succeed: %+v %v", mres, err)
	}
	rres, err := PickRaceInto(rec.ID, "alpha", true, integ, RemoveOptions{})
	if err != nil || rres.Merged == nil {
		t.Fatalf("PickRaceInto --into after crashed writer should succeed: %+v %v", rres, err)
	}
	refreshed, err := ReadTask("integ-crashed")
	if err != nil || !refreshed.Ended() {
		t.Fatalf("integ-crashed should have been refreshed to ended: %+v err=%v", refreshed, err)
	}
}

// Regression for taskmerge-and-race-merge-skip-worktree-identity-and-source-busy:
// MergeTask and checkRaceMerge must run checkReusableWorktree (returning 409
// conflict RaceError; checkRaceMerge including manualMerge) so switched/detached
// source worktrees never silently merge stale branch tips. MergeTask must also
// guard source worktree occupancy across earlier rounds and sibling writers/checks
// (with "任务工作树" wording, refreshing crashed tasks, allowing readonly observers,
// and preserving w.RemovedAt != nil behavior).
func TestMergeTaskAndCheckRaceMergeVerifyWorktreeIdentityAndSourceBusy(t *testing.T) {
	if isolate(t) {
		return
	}
	e := raceEnv(t)
	dir := filepath.Dir(e.repo)
	for _, k := range []string{"GIT_AUTHOR_NAME", "GIT_COMMITTER_NAME"} {
		t.Setenv(k, "fixture")
	}
	for _, k := range []string{"GIT_AUTHOR_EMAIL", "GIT_COMMITTER_EMAIL"} {
		t.Setenv(k, "fixture@invalid")
	}

	integ := filepath.Join(dir, "integ-src")
	gitFixture(t, e.repo, "worktree", "add", "-q", "-b", "next", integ)
	otherRepo := newGitRepo(t)

	plan, err := planTaskWorktree(e.repo, "feat/src-guard", "next", filepath.Join(dir, "wt-src"))
	if err != nil {
		t.Fatal(err)
	}
	if err := createTaskWorktree(plan); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(plan.Path, "c1.txt"), []byte("c1\n"), 0600); err != nil {
		t.Fatal(err)
	}
	gitFixture(t, plan.Path, "add", "-A")
	gitFixture(t, plan.Path, "commit", "-qm", "c1")

	now := time.Now().UTC()
	earlier := now.Add(-2 * time.Minute)
	selfPID, selfStart := liveTestPID(t)
	deadPID := deadTestPID(t)

	// Two-round family: r1 (earlier) and r2 (latest), both ended.
	writeTaskFixture(t, TaskMeta{
		ID: "fam-r1", TaskID: "fam-r1", CLI: "claude", Engine: "claude", Autonomy: AutonomyReadonly,
		Workdir: plan.Path, WriteRoot: "", Worktree: plan,
		Status: TaskDone, Outcome: OutcomeReportedDone, Created: earlier, Finished: &earlier,
	}, "r1")
	writeTaskFixture(t, TaskMeta{
		ID: "fam-r2", TaskID: "fam-r1", Prev: "fam-r1", CLI: "claude", Engine: "claude", Autonomy: AutonomyFull,
		Workdir: plan.Path, WriteRoot: plan.Path, Worktree: plan,
		Status: TaskDone, Outcome: OutcomeReportedDone, Created: now, Finished: &now,
	}, "r2")

	assertMergeConflict := func(why string, wants ...string) error {
		t.Helper()
		before := gitFixture(t, integ, "rev-parse", "HEAD")
		_, err := MergeTask("fam-r2", integ)
		var re *RaceError
		if err == nil || !errors.As(err, &re) || re.Kind != "conflict" {
			t.Fatalf("%s: expected conflict RaceError, got %v", why, err)
		}
		for _, w := range wants {
			if !strings.Contains(err.Error(), w) {
				t.Fatalf("%s: error %v lacks %q", why, err, w)
			}
		}
		if after := gitFixture(t, integ, "rev-parse", "HEAD"); after != before {
			t.Fatalf("%s mutated integration HEAD: %s -> %s", why, before, after)
		}
		return err
	}

	// 1) Switched branch in clean worktree must refuse MergeTask with 409 conflict.
	gitFixture(t, plan.Path, "checkout", "-q", "-b", "feat/src-guard-fix")
	if err := os.WriteFile(filepath.Join(plan.Path, "c2.txt"), []byte("real fix\n"), 0600); err != nil {
		t.Fatal(err)
	}
	gitFixture(t, plan.Path, "add", "-A")
	gitFixture(t, plan.Path, "commit", "-qm", "real fix")
	assertMergeConflict("switched branch", "feat/src-guard-fix", "feat/src-guard")

	// 2) Detached HEAD in clean worktree must refuse MergeTask with 409 conflict.
	gitFixture(t, plan.Path, "checkout", "-q", "--detach", "HEAD")
	assertMergeConflict("detached HEAD", "detached HEAD")

	// Restore branch feat/src-guard.
	gitFixture(t, plan.Path, "checkout", "-q", "feat/src-guard")

	// 3) Earlier family round with confirmed active --check blocks MergeTask.
	confirmedAt := now
	writeTaskFixture(t, TaskMeta{
		ID: "fam-r1", TaskID: "fam-r1", CLI: "claude", Engine: "claude", Autonomy: AutonomyReadonly,
		Workdir: plan.Path, WriteRoot: "", Worktree: plan,
		Status: TaskDone, Outcome: OutcomeReportedDone, Created: earlier, Finished: &earlier,
		RunnerPID: selfPID, RunnerStart: selfStart,
		CheckSpec: &TaskCheckSpec{Command: "go test ./...", Source: CheckSourceRepo, ConfirmedAt: &confirmedAt},
		Check:     &TaskCheck{State: checkRunning, Command: "go test ./...", Started: now},
	}, "r1")
	assertMergeConflict("earlier round confirmed check", "fam-r1")
	// Settle earlier round check.
	writeTaskFixture(t, TaskMeta{
		ID: "fam-r1", TaskID: "fam-r1", CLI: "claude", Engine: "claude", Autonomy: AutonomyReadonly,
		Workdir: plan.Path, WriteRoot: "", Worktree: plan,
		Status: TaskDone, Outcome: OutcomeReportedDone, Created: earlier, Finished: &earlier,
		CheckSpec: &TaskCheckSpec{Command: "go test ./...", Source: CheckSourceRepo, ConfirmedAt: &confirmedAt},
		Check:     &TaskCheck{State: checkPassed, Command: "go test ./...", Started: now, Finished: &now},
	}, "r1")

	// 4) Live sibling --add-dir writer on source worktree blocks MergeTask with "任务工作树" label (not "目标").
	writeTaskFixture(t, TaskMeta{
		ID: "src-adddir-writer", CLI: "claude", Engine: "claude", Autonomy: AutonomyFull,
		Workdir: otherRepo, WriteRoot: otherRepo, AddDirs: []string{plan.Path}, Status: TaskRunning,
		PID: selfPID, RunnerPID: selfPID, RunnerStart: selfStart, Created: now,
	}, "p")
	err = assertMergeConflict("source --add-dir writer", "src-adddir-writer", "任务工作树")
	if strings.Contains(err.Error(), "目标 "+plan.Path) {
		t.Fatalf("source busy message must not mislabel source worktree as 目标: %v", err)
	}
	writeTaskFixture(t, TaskMeta{
		ID: "src-adddir-writer", CLI: "claude", Engine: "claude", Autonomy: AutonomyFull,
		Workdir: otherRepo, WriteRoot: otherRepo, AddDirs: []string{plan.Path}, Status: TaskDone, Finished: &now, Created: now,
	}, "p")

	// 5) Crashed sibling writer + live readonly observer on source worktree must NOT wedge MergeTask.
	writeTaskFixture(t, TaskMeta{
		ID: "src-crashed-writer", CLI: "claude", Engine: "claude", Autonomy: AutonomyFull,
		Workdir: plan.Path, WriteRoot: plan.Path, Status: TaskRunning,
		PID: deadPID, RunnerPID: deadPID, RunnerStart: "dead-start", Created: now.Add(-time.Hour),
	}, "p")
	writeTaskFixture(t, TaskMeta{
		ID: "src-ro-observer", CLI: "claude", Engine: "claude", Autonomy: AutonomyReadonly,
		Workdir: plan.Path, WriteRoot: "", Status: TaskRunning,
		PID: selfPID, RunnerPID: selfPID, RunnerStart: selfStart, Created: now,
	}, "p")
	mres, err := MergeTask("fam-r2", integ)
	if err != nil || mres.Commit == "" {
		t.Fatalf("MergeTask after crashed writer + ro observer should succeed: %+v %v", mres, err)
	}
	if fresh, err := ReadTask("src-crashed-writer"); err != nil || !fresh.Ended() {
		t.Fatalf("src-crashed-writer should be refreshed to ended: %+v %v", fresh, err)
	}

	// 6) Explicit w.RemovedAt != nil preserves merging the kept branch even after worktree directory is gone.
	plan2, err := planTaskWorktree(e.repo, "feat/src-removed", "next", filepath.Join(dir, "wt-src-rem"))
	if err != nil {
		t.Fatal(err)
	}
	if err := createTaskWorktree(plan2); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(plan2.Path, "rem.txt"), []byte("rem\n"), 0600); err != nil {
		t.Fatal(err)
	}
	gitFixture(t, plan2.Path, "add", "-A")
	gitFixture(t, plan2.Path, "commit", "-qm", "rem")
	gitFixture(t, e.repo, "worktree", "remove", "--force", plan2.Path)
	remAt := now
	plan2.RemovedAt = &remAt
	writeTaskFixture(t, TaskMeta{
		ID: "fam-removed", TaskID: "fam-removed", CLI: "claude", Engine: "claude", Autonomy: AutonomyFull,
		Workdir: plan2.Path, WriteRoot: plan2.Path, Worktree: plan2,
		Status: TaskDone, Outcome: OutcomeReportedDone, Created: now, Finished: &now,
	}, "rem")
	if res, err := MergeTask("fam-removed", integ); err != nil || res.Commit == "" {
		t.Fatalf("MergeTask with RemovedAt != nil should merge kept branch: %+v %v", res, err)
	}

	// 7) checkRaceMerge (PickRace --merge) must refuse switched branch and detached HEAD with conflict + manualMerge.
	rec := e.fixtureRace(t, "rid", "alpha", "beta")
	alpha := rec.Members[0]
	gitFixture(t, alpha.Path, "checkout", "-q", "-b", "alpha-switched")
	if err := os.WriteFile(filepath.Join(alpha.Path, "real.txt"), []byte("real\n"), 0600); err != nil {
		t.Fatal(err)
	}
	gitFixture(t, alpha.Path, "add", "-A")
	gitFixture(t, alpha.Path, "commit", "-qm", "real fix")
	mustRefuse(t, e, rec, "alpha", true, "conflict", "alpha-switched", manual(rec, "alpha"))

	gitFixture(t, alpha.Path, "checkout", "-q", "--detach", "HEAD")
	mustRefuse(t, e, rec, "alpha", true, "conflict", "detached HEAD", manual(rec, "alpha"))

	// Restore branch on alpha, verify --add-dir writer blocks PickRace --merge, while ro --add-dir observer does not.
	gitFixture(t, alpha.Path, "checkout", "-q", alpha.Branch)
	writeTaskFixture(t, TaskMeta{
		ID: "win-adddir-writer", CLI: "claude", Engine: "claude", Autonomy: AutonomyFull,
		Workdir: otherRepo, WriteRoot: otherRepo, AddDirs: []string{alpha.Path}, Status: TaskRunning,
		PID: selfPID, RunnerPID: selfPID, RunnerStart: selfStart, Created: now,
	}, "p")
	mustRefuse(t, e, rec, "alpha", true, "conflict", "win-adddir-writer", manual(rec, "alpha"))
	writeTaskFixture(t, TaskMeta{
		ID: "win-adddir-writer", CLI: "claude", Engine: "claude", Autonomy: AutonomyFull,
		Workdir: otherRepo, WriteRoot: otherRepo, AddDirs: []string{alpha.Path}, Status: TaskDone, Finished: &now, Created: now,
	}, "p")
	writeTaskFixture(t, TaskMeta{
		ID: "win-ro-adddir", CLI: "claude", Engine: "claude", Autonomy: AutonomyReadonly,
		Workdir: otherRepo, WriteRoot: "", AddDirs: []string{alpha.Path}, Status: TaskRunning,
		PID: selfPID, RunnerPID: selfPID, RunnerStart: selfStart, Created: now,
	}, "p")
	if res, err := PickRace(rec.ID, "alpha", true, RemoveOptions{}); err != nil || res.Merged == nil {
		t.Fatalf("PickRace --merge with readonly --add-dir observer should succeed: %+v %v", res, err)
	}
}

// Regression for taskworktree-uses-path-ignores-add-dirs:
// RemoveTaskWorktree and PickRace loser removal must respect TaskMeta.AddDirs
// (including symlinks, subdirs, and parent dirs for writers, and exact/subdir
// AddDirs for readonly readers), while never letting WorkspaceKit ancestor
// readonly tasks or ended tasks' AddDirs checks falsely block deletion.
func TestTaskWorktreeRemoveAndRacePickRespectAddDirs(t *testing.T) {
	if isolate(t) {
		return
	}
	e := raceEnv(t)
	wsRoot := filepath.Dir(e.repo)
	for _, k := range []string{"GIT_AUTHOR_NAME", "GIT_COMMITTER_NAME"} {
		t.Setenv(k, "fixture")
	}
	for _, k := range []string{"GIT_AUTHOR_EMAIL", "GIT_COMMITTER_EMAIL"} {
		t.Setenv(k, "fixture@invalid")
	}

	otherRepo := newGitRepo(t)
	now := time.Now().UTC()
	selfPID, selfStart := liveTestPID(t)
	deadPID := deadTestPID(t)

	// Set up a merged worktree with an ignored file to also ensure live --add-dir
	// refusal takes precedence over IgnoredFilesError.
	plan, err := planTaskWorktree(e.repo, "feat/adddir-rm", "HEAD", filepath.Join(wsRoot, "wt-adddir"))
	if err != nil {
		t.Fatal(err)
	}
	if err := createTaskWorktree(plan); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(plan.Path, ".gitignore"), []byte("*.tmp\n"), 0600); err != nil {
		t.Fatal(err)
	}
	gitFixture(t, plan.Path, "add", ".gitignore")
	gitFixture(t, plan.Path, "commit", "-qm", "ignore rule")
	gitFixture(t, e.repo, "merge", "--ff-only", plan.Branch)
	if err := os.WriteFile(filepath.Join(plan.Path, "keep.tmp"), []byte("ignored\n"), 0600); err != nil {
		t.Fatal(err)
	}
	wtSub := filepath.Join(plan.Path, "sub")
	if err := os.MkdirAll(wtSub, 0700); err != nil {
		t.Fatal(err)
	}
	wtLink := filepath.Join(wsRoot, "wt-adddir-link")
	if err := os.Symlink(plan.Path, wtLink); err != nil {
		t.Fatal(err)
	}
	writeTaskFixture(t, TaskMeta{
		ID: "wt-owner", CLI: "claude", Engine: "claude", Autonomy: AutonomyFull,
		Workdir: plan.Path, WriteRoot: plan.Path, Worktree: plan,
		Status: TaskDone, Outcome: OutcomeReportedDone, Created: now, Finished: &now,
	}, "owner")

	mustBlockRemove := func(why, wantID string) {
		t.Helper()
		_, err := RemoveTaskWorktree("wt-owner", RemoveOptions{})
		if err == nil {
			t.Fatalf("%s: RemoveTaskWorktree succeeded unexpectedly", why)
		}
		var ie *IgnoredFilesError
		if errors.As(err, &ie) {
			t.Fatalf("%s: sibling refusal was masked as IgnoredFilesError: %v", why, err)
		}
		if !strings.Contains(err.Error(), wantID) {
			t.Fatalf("%s: error %v lacks task ID %q", why, err, wantID)
		}
		if _, statErr := os.Stat(plan.Path); statErr != nil {
			t.Fatalf("%s: worktree was deleted: %v", why, statErr)
		}
	}

	// 1) Queued writer with --add-dir pointing to worktree (via symlink) blocks RemoveTaskWorktree.
	writeTaskFixture(t, TaskMeta{
		ID: "q-adddir-writer", CLI: "claude", Engine: "claude", Autonomy: AutonomyFull,
		Workdir: otherRepo, WriteRoot: otherRepo, AddDirs: []string{wtLink},
		Status: TaskQueued, Created: now,
	}, "p")
	mustBlockRemove("queued --add-dir writer via symlink", "q-adddir-writer")
	os.RemoveAll(mustTaskDir(t, "q-adddir-writer"))

	// 2) Running writer with --add-dir pointing to parent dir containing worktree blocks RemoveTaskWorktree.
	writeTaskFixture(t, TaskMeta{
		ID: "parent-adddir-writer", CLI: "claude", Engine: "claude", Autonomy: AutonomyWorkspace,
		Workdir: otherRepo, WriteRoot: otherRepo, AddDirs: []string{wsRoot},
		Status: TaskRunning, PID: selfPID, RunnerPID: selfPID, RunnerStart: selfStart, Created: now,
	}, "p")
	mustBlockRemove("parent --add-dir writer", "parent-adddir-writer")
	os.RemoveAll(mustTaskDir(t, "parent-adddir-writer"))

	// 3) Running readonly task whose --add-dir is inside the worktree blocks deletion (must not unlink reader's dir).
	writeTaskFixture(t, TaskMeta{
		ID: "ro-child-adddir", CLI: "claude", Engine: "claude", Autonomy: AutonomyReadonly,
		Workdir: otherRepo, WriteRoot: "", AddDirs: []string{wtSub},
		Status: TaskRunning, PID: selfPID, RunnerPID: selfPID, RunnerStart: selfStart, Created: now,
	}, "p")
	mustBlockRemove("readonly --add-dir inside worktree", "ro-child-adddir")
	os.RemoveAll(mustTaskDir(t, "ro-child-adddir"))

	// 4) Non-blocking cases:
	// (a) Live readonly task at parent workspace root (-w wsRoot and --add-dir wsRoot) must NOT block.
	writeTaskFixture(t, TaskMeta{
		ID: "ro-workspace-ancestor", CLI: "claude", Engine: "claude", Autonomy: AutonomyReadonly,
		Workdir: wsRoot, WriteRoot: "", AddDirs: []string{wsRoot},
		Status: TaskRunning, PID: selfPID, RunnerPID: selfPID, RunnerStart: selfStart, Created: now,
	}, "p")
	// (b) Ended task in otherRepo with CheckInProgress and AddDirs pointing to worktree must NOT trigger ErrCheckRunning.
	writeTaskFixture(t, TaskMeta{
		ID: "ended-adddir-check", CLI: "claude", Engine: "claude", Autonomy: AutonomyFull,
		Workdir: otherRepo, WriteRoot: otherRepo, AddDirs: []string{plan.Path},
		Status: TaskDone, Outcome: OutcomeReportedDone, Finished: &now, Created: now,
		RunnerPID: selfPID, RunnerStart: selfStart,
		CheckSpec: &TaskCheckSpec{Command: "make test", Source: CheckSourceTask},
		Check:     &TaskCheck{Command: "make test", State: checkRunning, Started: now},
	}, "p")
	// (c) Crashed --add-dir writer is refreshed and does NOT wedge removal.
	writeTaskFixture(t, TaskMeta{
		ID: "crashed-adddir-writer", CLI: "claude", Engine: "claude", Autonomy: AutonomyFull,
		Workdir: otherRepo, WriteRoot: otherRepo, AddDirs: []string{plan.Path},
		Status: TaskRunning, PID: deadPID, RunnerPID: deadPID, RunnerStart: "dead-start", Created: now.Add(-time.Hour),
	}, "p")
	// Remove the ignored file so RemoveTaskWorktree succeeds cleanly once non-blocking tasks are ignored.
	os.Remove(filepath.Join(plan.Path, "keep.tmp"))
	if _, err := RemoveTaskWorktree("wt-owner", RemoveOptions{}); err != nil {
		t.Fatalf("RemoveTaskWorktree blocked by non-blocking ancestor/ended-adddir/crashed tasks: %v", err)
	}
	if fresh, err := ReadTask("crashed-adddir-writer"); err != nil || !fresh.Ended() {
		t.Fatalf("crashed-adddir-writer should be refreshed to ended: %+v %v", fresh, err)
	}

	// 5) Nested worktree inside main repo: writer with --add-dir /repo/sub must NOT falsely match /repo/.worktrees/nested.
	repoSub := filepath.Join(e.repo, "sub")
	if err := os.MkdirAll(repoSub, 0700); err != nil {
		t.Fatal(err)
	}
	nestedPath := filepath.Join(e.repo, ".worktrees", "nested")
	nestedPlan, err := planTaskWorktree(e.repo, "feat/nested", "HEAD", nestedPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := createTaskWorktree(nestedPlan); err != nil {
		t.Fatal(err)
	}
	writeTaskFixture(t, TaskMeta{
		ID: "nested-owner", CLI: "claude", Engine: "claude", Autonomy: AutonomyFull,
		Workdir: nestedPlan.Path, WriteRoot: nestedPlan.Path, Worktree: nestedPlan,
		Status: TaskDone, Outcome: OutcomeReportedDone, Created: now, Finished: &now,
	}, "nested")
	writeTaskFixture(t, TaskMeta{
		ID: "sibling-sub-adddir", CLI: "claude", Engine: "claude", Autonomy: AutonomyFull,
		Workdir: otherRepo, WriteRoot: otherRepo, AddDirs: []string{repoSub},
		Status: TaskRunning, PID: selfPID, RunnerPID: selfPID, RunnerStart: selfStart, Created: now,
	}, "p")
	if _, err := RemoveTaskWorktree("nested-owner", RemoveOptions{}); err != nil {
		t.Fatalf("RemoveTaskWorktree on nested worktree falsely blocked by sibling --add-dir /repo/sub: %v", err)
	}
	os.RemoveAll(mustTaskDir(t, "sibling-sub-adddir"))

	// 6) PickRace loser removal refuses when a live --add-dir task references the loser's worktree.
	rec := e.fixtureRace(t, "radddir", "alpha", "beta")
	beta := rec.Members[1]
	writeTaskFixture(t, TaskMeta{
		ID: "loser-adddir-writer", CLI: "claude", Engine: "claude", Autonomy: AutonomyFull,
		Workdir: otherRepo, WriteRoot: otherRepo, AddDirs: []string{beta.Path},
		Status: TaskRunning, PID: selfPID, RunnerPID: selfPID, RunnerStart: selfStart, Created: now,
	}, "p")
	mustRefuse(t, e, rec, "alpha", false, "conflict", "loser-adddir-writer")
	if _, err := os.Stat(beta.Path); err != nil {
		t.Fatalf("loser worktree deleted under live --add-dir writer: %v", err)
	}
	os.RemoveAll(mustTaskDir(t, "loser-adddir-writer"))
	if _, err := PickRace(rec.ID, "alpha", false, RemoveOptions{}); err != nil {
		t.Fatalf("PickRace without --merge should succeed with ancestor readonly task: %v", err)
	}
}
