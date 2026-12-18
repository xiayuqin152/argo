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
	selfPID := os.Getpid()
	selfStart := ProcessStart(selfPID)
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

	selfPID := os.Getpid()
	selfStart := ProcessStart(selfPID)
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
