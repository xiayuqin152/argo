package providers

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fixtureRace builds a finished race without running any CLI: one worktree per
// member on race/<name>/<member>, each with one commit of its own file.
func (e raceEnvironment) fixtureRace(t *testing.T, name string, members ...string) RaceRecord {
	t.Helper()
	gitFixture(t, e.repo, "branch", "-M", "main")
	rec := RaceRecord{ID: name, Repo: e.repo, Created: time.Now().UTC()}
	var first *TaskWorktree
	for _, m := range members {
		base, pinned := "main", ""
		if first != nil {
			base, pinned = first.Base, first.BaseCommit
		}
		plan, err := planTaskWorktreeAt(e.repo, raceBranch(name, m), base, pinned, "")
		if err != nil {
			t.Fatal(err)
		}
		if err := createTaskWorktree(plan); err != nil {
			t.Fatal(err)
		}
		if first == nil {
			first = plan
		}
		if err := os.WriteFile(filepath.Join(plan.Path, m+".txt"), []byte(m+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		gitFixture(t, plan.Path, "add", "-A")
		gitFixture(t, plan.Path, "commit", "-qm", m+" change")
		id := "race-" + name + "-" + m
		writeTaskFixture(t, TaskMeta{ID: id, CLI: "dscc", Engine: "claude", Autonomy: AutonomyFull, Workdir: plan.Path, WriteRoot: plan.Path,
			Worktree: plan, Race: &TaskRace{ID: name, Member: m}, Status: TaskDone, Created: time.Now()}, "p")
		rec.Members = append(rec.Members, RaceMember{Name: m, CLI: "DeepSeek CC", Task: id, Branch: plan.Branch, Path: plan.Path})
	}
	rec.Base, rec.BaseCommit = first.Base, first.BaseCommit
	if err := saveRace(rec); err != nil {
		t.Fatal(err)
	}
	return rec
}

// snapshot is everything a refused pick must leave unchanged.
func snapshot(t *testing.T, e raceEnvironment, rec RaceRecord) string {
	t.Helper()
	var b strings.Builder
	for _, args := range [][]string{{"for-each-ref"}, {"worktree", "list", "--porcelain"}, {"status", "--porcelain", "--untracked-files=all"}, {"rev-parse", "HEAD"}, {"symbolic-ref", "-q", "HEAD"}} {
		out, _ := gitText(e.repo, args...)
		b.WriteString(out + "\x00")
	}
	got, err := LoadRace(rec.ID)
	if err != nil {
		t.Fatal(err)
	}
	j, _ := json.Marshal(got)
	b.Write(j)
	for _, m := range rec.Members {
		_, err := os.Stat(m.Path)
		b.WriteString(m.Name + ":" + map[bool]string{true: "present", false: "absent"}[err == nil] + ";")
		task, _ := ReadTask(m.Task)
		if task.Worktree != nil && task.Worktree.RemovedAt != nil {
			b.WriteString("removed;")
		}
	}
	return b.String()
}

func mustRefuse(t *testing.T, e raceEnvironment, rec RaceRecord, member string, merge bool, wantKind string, wants ...string) {
	t.Helper()
	before := snapshot(t, e, rec)
	_, err := PickRace(rec.ID, member, merge, RemoveOptions{})
	var re *RaceError
	if err == nil || !errors.As(err, &re) || re.Kind != wantKind {
		t.Fatalf("expected a %s refusal, got %v", wantKind, err)
	}
	for _, w := range wants {
		if !strings.Contains(err.Error(), w) {
			t.Fatalf("refusal lacks %q: %v", w, err)
		}
	}
	if after := snapshot(t, e, rec); after != before {
		t.Fatalf("a refused pick changed state:\nbefore %q\nafter  %q\nerr %v", before, after, err)
	}
}

func manual(rec RaceRecord, member string) string {
	return "git -C " + rec.Repo + " merge --no-ff refs/heads/race/" + rec.ID + "/" + member // BG74-02
}

func TestRacePickWithoutMergeRemovesLosersAndKeepsEveryBranch(t *testing.T) {
	if isolate(t) {
		return
	}
	e := raceEnv(t)
	rec := e.fixtureRace(t, "r1", "alpha", "beta", "gamma")
	head, status := gitFixture(t, e.repo, "rev-parse", "HEAD"), gitFixture(t, e.repo, "status", "--porcelain")
	res, err := PickRace("r1", "beta", false, RemoveOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Winner != "beta" || res.Merged != nil || len(res.Removed) != 2 || len(res.Kept) != 3 {
		t.Fatalf("result: %+v", res)
	}
	for _, m := range rec.Members {
		_, err := os.Stat(m.Path)
		if (m.Name == "beta") != (err == nil) {
			t.Fatalf("%s worktree present=%v", m.Name, err == nil)
		}
		if gitFixture(t, e.repo, "branch", "--list", m.Branch) == "" {
			t.Fatalf("branch %s was deleted", m.Branch)
		}
	}
	// Losers' branches were never merged (that is not required) and still are not.
	if out := gitFixture(t, e.repo, "branch", "--no-merged", "main", "--list", "race/*"); !strings.Contains(out, "race/r1/alpha") {
		t.Fatalf("unmerged loser branch: %q", out)
	}
	if gitFixture(t, e.repo, "rev-parse", "HEAD") != head || gitFixture(t, e.repo, "status", "--porcelain") != status || gitFixture(t, e.repo, "rev-parse", "--abbrev-ref", "HEAD") != "main" {
		t.Fatal("pick without --merge touched the user's checkout")
	}
	got, _ := LoadRace("r1")
	if got.Winner != "beta" || got.PickedAt == nil || got.Merged != nil {
		t.Fatalf("record: %+v", got)
	}
	v, _ := RaceStatus("r1")
	if !memberView(t, v, "beta").Winner || !memberView(t, v, "alpha").WorktreeRemoved || memberView(t, v, "alpha").Committed.Files != 1 {
		t.Fatalf("view: %+v", v.Members)
	}
	// Picking the same member again is a no-op; another member is refused.
	if res, err := PickRace("r1", "beta", false, RemoveOptions{}); err != nil || len(res.Removed) != 0 {
		t.Fatalf("repeat pick: %+v %v", res, err)
	}
	mustRefuse(t, e, rec, "alpha", false, "conflict", "已经选了 beta")
}

func TestRacePickRefusesUnknownMemberAndRunningMember(t *testing.T) {
	if isolate(t) {
		return
	}
	e := raceEnv(t)
	rec := e.fixtureRace(t, "r2", "alpha", "beta")
	mustRefuse(t, e, rec, "nobody", false, "invalid", "alpha", "beta")
	if _, err := updateTask(rec.Members[1].Task, func(m *TaskMeta) bool { m.Status = TaskRunning; m.RunnerPID = os.Getpid(); return true }); err != nil {
		t.Fatal(err)
	}
	// Running as a loser, and running as the pick itself: both are refused.
	mustRefuse(t, e, rec, "alpha", false, "conflict", "beta", "仍为 running")
	mustRefuse(t, e, rec, "beta", false, "conflict", "beta", "仍为 running")
}

func TestRacePickRefusesALoserWorktreeUsedByARunningSuccessor(t *testing.T) {
	if isolate(t) {
		return
	}
	e := raceEnv(t)
	rec := e.fixtureRace(t, "r2s", "alpha", "beta")
	// send/--again continues the same checkout in a new task. It is still
	// running (with a live runner) even though it has not written anything
	// yet: deleting the loser worktree would pull it out from under the CLI.
	alpha := rec.Members[0]
	writeTaskFixture(t, TaskMeta{
		ID: "race-r2s-alpha-next", Profile: "DeepSeek CC", CLI: "dscc", Engine: "claude", Autonomy: AutonomyFull,
		Workdir: alpha.Path, WriteRoot: alpha.Path,
		Worktree: &TaskWorktree{Repo: e.repo, Branch: alpha.Branch, Base: "main", BaseCommit: rec.BaseCommit, Path: alpha.Path},
		Status:   TaskRunning, Created: time.Now(), RunnerPID: os.Getpid(), RunnerStart: ProcessStart(os.Getpid()),
	}, "p")
	mustRefuse(t, e, rec, "beta", false, "conflict", "race-r2s-alpha-next", "工作树")
	if _, err := os.Stat(alpha.Path); err != nil {
		t.Fatal("a refused pick removed the shared worktree")
	}
}

func TestRacePickRefusesIgnoredFilesWithStructuredError(t *testing.T) {
	if isolate(t) {
		return
	}
	e := raceEnv(t)
	if err := os.WriteFile(filepath.Join(e.repo, ".gitignore"), []byte(".env.local\nnode_modules/\n"), 0600); err != nil {
		t.Fatal(err)
	}
	gitFixture(t, e.repo, "add", "-A")
	gitFixture(t, e.repo, "commit", "-qm", "ignore")
	rec := e.fixtureRace(t, "ri", "alpha", "beta")
	alpha := rec.Members[0]
	if err := os.WriteFile(filepath.Join(alpha.Path, ".env.local"), []byte("secret\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(alpha.Path, "node_modules", "x"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(alpha.Path, "node_modules", "x", "i.js"), []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}

	before := snapshot(t, e, rec)
	_, err := PickRace("ri", "beta", false, RemoveOptions{})
	var ie *IgnoredFilesError
	if err == nil || !errors.As(err, &ie) {
		t.Fatalf("expected an IgnoredFilesError, got %v", err)
	}
	if len(ie.Files) != 1 {
		t.Fatalf("structured files = %+v", ie.Files)
	}
	w := ie.Files[0]
	if w.Member != "alpha" || w.Task != alpha.Task || w.Path != alpha.Path {
		t.Fatalf("structured worktree = %+v", w)
	}
	if w.Ignored != 2 || strings.Join(w.IgnoredSample, ",") != ".env.local,node_modules/" {
		t.Fatalf("ignored details = %+v", w)
	}
	// The CLI still gets the --force hint in the text.
	if !strings.Contains(err.Error(), "--force") || !strings.Contains(err.Error(), ".env.local") {
		t.Fatalf("refusal text = %v", err)
	}
	if after := snapshot(t, e, rec); after != before {
		t.Fatalf("a refused pick changed state:\nbefore %q\nafter  %q", before, after)
	}
	if _, err := os.Stat(filepath.Join(alpha.Path, ".env.local")); err != nil {
		t.Fatal("refused pick removed an ignored file")
	}

	// force confirms the second decision: the pick now records the winner and
	// removes the loser together with its ignored files.
	res, err := PickRace("ri", "beta", false, RemoveOptions{Force: true})
	if err != nil {
		t.Fatalf("forced pick: %v", err)
	}
	if res.Winner != "beta" || len(res.Removed) != 1 || res.Removed[0].Member != "alpha" {
		t.Fatalf("forced pick result = %+v", res)
	}
	if _, err := os.Stat(alpha.Path); !os.IsNotExist(err) {
		t.Fatalf("loser worktree still exists: %v", err)
	}
}

func TestRacePickDoesNotOfferForceWhenAnotherBlockerExists(t *testing.T) {
	if isolate(t) {
		return
	}
	e := raceEnv(t)
	if err := os.WriteFile(filepath.Join(e.repo, ".gitignore"), []byte(".env.local\n"), 0600); err != nil {
		t.Fatal(err)
	}
	gitFixture(t, e.repo, "add", "-A")
	gitFixture(t, e.repo, "commit", "-qm", "ignore")
	rec := e.fixtureRace(t, "rmix", "alpha", "beta", "gamma")
	alpha, gamma := rec.Members[0], rec.Members[2]
	if err := os.WriteFile(filepath.Join(alpha.Path, ".env.local"), []byte("secret\n"), 0600); err != nil {
		t.Fatal(err)
	}
	// A dirty loser cannot be fixed by --force, so a second confirmation would
	// only fail again. The page must get the plain conflict instead.
	if err := os.WriteFile(filepath.Join(gamma.Path, "scratch.txt"), []byte("x\n"), 0600); err != nil {
		t.Fatal(err)
	}
	before := snapshot(t, e, rec)
	_, err := PickRace("rmix", "beta", false, RemoveOptions{})
	var ie *IgnoredFilesError
	if errors.As(err, &ie) {
		t.Fatalf("force cannot fix a dirty loser but the refusal offered it: %v", err)
	}
	var re *RaceError
	if !errors.As(err, &re) || re.Kind != "conflict" {
		t.Fatalf("expected a plain conflict, got %v", err)
	}
	if !strings.Contains(err.Error(), "忽略") || !strings.Contains(err.Error(), "未提交改动") {
		t.Fatalf("conflict does not name both blockers: %v", err)
	}
	if after := snapshot(t, e, rec); after != before {
		t.Fatal("a refused pick changed state")
	}
}

func TestRacePickWaitsForARunningCheck(t *testing.T) {
	if isolate(t) {
		return
	}
	e := raceEnv(t)
	rec := e.fixtureRace(t, "r2c", "alpha", "beta")
	rec.Check = "make test"
	if err := saveRace(rec); err != nil {
		t.Fatal(err)
	}
	// alpha reported done and its check is still running in a live runner.
	if _, err := updateTask(rec.Members[0].Task, func(m *TaskMeta) bool {
		m.Outcome, m.RunnerPID = OutcomeReportedDone, os.Getpid()
		m.Coordination.NativeComplete = true
		m.Report = &TaskReport{Status: "done", Summary: "ok", Verified: []VerifiedStep{{Cmd: "x", OK: true}}}
		m.Check = &TaskCheck{State: checkRunning, Command: "make test", Started: time.Now()} // running, not queued (BG192-01)
		return true
	}); err != nil {
		t.Fatal(err)
	}
	mustRefuse(t, e, rec, "beta", false, "conflict", "alpha", "检查还在运行")
}

func TestRacePickCompletesWhenALoserWorktreeIsAlreadyGone(t *testing.T) {
	if isolate(t) {
		return
	}
	e := raceEnv(t)
	rec := e.fixtureRace(t, "r2m", "alpha", "beta")
	// The user removed the checkout by hand (rm -rf, or a stale git worktree
	// remove). Refusing every pick would leave the race permanently unpickable
	// even though there is nothing left to delete.
	if err := os.RemoveAll(rec.Members[0].Path); err != nil {
		t.Fatal(err)
	}
	res, err := PickRace("r2m", "beta", false, RemoveOptions{})
	if err != nil {
		t.Fatalf("pick with a missing loser worktree: %v", err)
	}
	if len(res.Removed) != 1 || res.Removed[0].Member != "alpha" {
		t.Fatalf("removed = %+v", res.Removed)
	}
	task, err := ReadTask(rec.Members[0].Task)
	if err != nil {
		t.Fatal(err)
	}
	if task.Worktree == nil || task.Worktree.RemovedAt == nil {
		t.Fatalf("a missing worktree was not recorded as removed: %+v", task.Worktree)
	}
	if gitFixture(t, e.repo, "branch", "--list", rec.Members[0].Branch) == "" {
		t.Fatal("the loser branch was deleted")
	}
	v, err := RaceStatus("r2m")
	if err != nil {
		t.Fatal(err)
	}
	if !memberView(t, v, "alpha").WorktreeRemoved {
		t.Fatalf("view still reports the missing worktree: %+v", memberView(t, v, "alpha"))
	}
}

func TestRacePickRefusesALoserWorktreeWithUncommittedWork(t *testing.T) {
	if isolate(t) {
		return
	}
	for name, dirty := range map[string]func(t *testing.T, path string){
		"untracked": func(t *testing.T, path string) { os.WriteFile(filepath.Join(path, "scratch.txt"), []byte("x"), 0600) },
		"modified": func(t *testing.T, path string) {
			os.WriteFile(filepath.Join(path, "gamma.txt"), []byte("changed\n"), 0600)
		},
		"staged": func(t *testing.T, path string) {
			os.WriteFile(filepath.Join(path, "new.txt"), []byte("x"), 0600)
			gitFixture(t, path, "add", "new.txt")
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := raceEnv(t)
			rec := e.fixtureRace(t, "r3", "alpha", "beta", "gamma")
			dirty(t, rec.Members[2].Path)
			// alpha is clean, but the refusal is for the whole pick: nothing is removed.
			mustRefuse(t, e, rec, "beta", false, "conflict", "gamma", "未提交改动")
			if _, err := os.Stat(rec.Members[0].Path); err != nil {
				t.Fatal("a clean loser was removed by a refused pick")
			}
		})
	}
}

func TestRacePickMergeIntoTheBaseBranch(t *testing.T) {
	if isolate(t) {
		return
	}
	e := raceEnv(t)
	rec := e.fixtureRace(t, "r4", "alpha", "beta")
	res, err := PickRace("r4", "beta", true, RemoveOptions{})
	if err != nil {
		t.Fatal(err)
	}
	head := gitFixture(t, e.repo, "rev-parse", "HEAD")
	if res.Merged == nil || res.Merged.Commit != head || len(res.Removed) != 1 {
		t.Fatalf("result: %+v head %s", res, head)
	}
	if parents := strings.Fields(gitFixture(t, e.repo, "log", "-1", "--format=%P")); len(parents) != 2 {
		t.Fatalf("not a --no-ff merge commit: parents %v", parents)
	}
	if msg := gitFixture(t, e.repo, "log", "-1", "--format=%s"); !strings.Contains(msg, "race/r4/beta") {
		t.Fatalf("merge message: %s", msg)
	}
	if _, err := os.Stat(filepath.Join(e.repo, "beta.txt")); err != nil {
		t.Fatal("winner's file is not in the main checkout")
	}
	if _, err := os.Stat(filepath.Join(e.repo, "alpha.txt")); !os.IsNotExist(err) {
		t.Fatal("a loser's file was merged")
	}
	if gitFixture(t, e.repo, "status", "--porcelain") != "" || gitFixture(t, e.repo, "rev-parse", "--abbrev-ref", "HEAD") != "main" {
		t.Fatal("main checkout not clean on the base branch after the merge")
	}
	if _, err := os.Stat(rec.Members[1].Path); err != nil {
		t.Fatal("the winner's worktree was removed")
	}
	got, _ := LoadRace("r4")
	if got.Winner != "beta" || got.Merged == nil || got.Merged.Commit != head {
		t.Fatalf("record: %+v", got)
	}
	// Merging again is not repeated.
	if res, err := PickRace("r4", "beta", true, RemoveOptions{}); err != nil || gitFixture(t, e.repo, "rev-parse", "HEAD") != head {
		t.Fatalf("second --merge: %+v %v", res, err)
	}
}

// UT-10: --into merges the winner into an integration checkout and leaves
// the main checkout alone.
func TestRacePickMergeIntoAnIntegrationCheckout(t *testing.T) {
	if isolate(t) {
		return
	}
	e := raceEnv(t)
	e.fixtureRace(t, "r6", "alpha", "beta")
	main := gitFixture(t, e.repo, "rev-parse", "HEAD")
	integ := filepath.Join(filepath.Dir(e.repo), "integ")
	gitFixture(t, e.repo, "worktree", "add", "-q", "-b", "next", integ, "main")
	res, err := PickRaceInto("r6", "beta", true, integ, RemoveOptions{})
	if err != nil || res.Merged == nil || res.Merged.Into == "" || res.Merged.Commit != gitFixture(t, integ, "rev-parse", "HEAD") {
		t.Fatalf("pick --into: %+v %v", res, err)
	}
	if _, err := os.Stat(filepath.Join(integ, "beta.txt")); err != nil || gitFixture(t, e.repo, "rev-parse", "HEAD") != main {
		t.Fatalf("winner not in the integration checkout, or the main checkout moved: %v", err)
	}
}

func TestRacePickMergeRefusesADirtyMainCheckout(t *testing.T) {
	if isolate(t) {
		return
	}
	e := raceEnv(t)
	rec := e.fixtureRace(t, "r5", "alpha", "beta")
	os.WriteFile(filepath.Join(e.repo, "notes.txt"), []byte("mine"), 0600)
	mustRefuse(t, e, rec, "beta", true, "conflict", "主检出", "未提交改动", manual(rec, "beta"))
	// The same pick without --merge does not look at the main checkout at all.
	if _, err := PickRace("r5", "beta", false, RemoveOptions{}); err != nil {
		t.Fatalf("pick without merge: %v", err)
	}
}

func TestRacePickMergeRefusesWhenTheMainCheckoutIsNotOnTheBaseBranch(t *testing.T) {
	if isolate(t) {
		return
	}
	e := raceEnv(t)
	rec := e.fixtureRace(t, "r6", "alpha", "beta")
	gitFixture(t, e.repo, "checkout", "-q", "-b", "elsewhere")
	mustRefuse(t, e, rec, "beta", true, "conflict", "elsewhere", "不在 base 分支 main", manual(rec, "beta"))
}

func TestRacePickMergeRefusesADirtyWinnerWorktree(t *testing.T) {
	if isolate(t) {
		return
	}
	e := raceEnv(t)
	rec := e.fixtureRace(t, "r7", "alpha", "beta")
	os.WriteFile(filepath.Join(rec.Members[1].Path, "wip.txt"), []byte("wip"), 0600)
	mustRefuse(t, e, rec, "beta", true, "conflict", "beta", "未提交改动", manual(rec, "beta"))
}

func TestRacePickMergeRefusesABaseThatIsNotALocalBranch(t *testing.T) {
	if isolate(t) {
		return
	}
	e := raceEnv(t)
	rec := e.fixtureRace(t, "r8", "alpha", "beta")
	gitFixture(t, e.repo, "tag", "v1", rec.BaseCommit)
	rec.Base = "v1"
	if err := saveRace(rec); err != nil {
		t.Fatal(err)
	}
	mustRefuse(t, e, rec, "beta", true, "conflict", "v1", "不是本地分支", manual(rec, "beta"))
}

func TestRacePickMergeRefusesAWinnerWithoutCommits(t *testing.T) {
	if isolate(t) {
		return
	}
	e := raceEnv(t)
	rec := e.fixtureRace(t, "r9", "alpha", "beta")
	gitFixture(t, rec.Members[1].Path, "reset", "-q", "--hard", rec.BaseCommit)
	mustRefuse(t, e, rec, "beta", true, "conflict", "没有提交", manual(rec, "beta"))
}

func TestRacePickMergeConflictIsAbortedAndReported(t *testing.T) {
	if isolate(t) {
		return
	}
	e := raceEnv(t)
	rec := e.fixtureRace(t, "r10", "alpha", "beta")
	// Both sides add shared.txt differently: the merge cannot be clean.
	os.WriteFile(filepath.Join(rec.Members[1].Path, "shared.txt"), []byte("from beta\n"), 0600)
	gitFixture(t, rec.Members[1].Path, "add", "-A")
	gitFixture(t, rec.Members[1].Path, "commit", "-qm", "beta shared")
	os.WriteFile(filepath.Join(e.repo, "shared.txt"), []byte("from main\n"), 0600)
	gitFixture(t, e.repo, "add", "-A")
	gitFixture(t, e.repo, "commit", "-qm", "main shared")
	mustRefuse(t, e, rec, "beta", true, "conflict", "shared.txt", "git merge --abort", manual(rec, "beta"))
	if _, err := gitTrim(e.repo, "rev-parse", "-q", "--verify", "MERGE_HEAD"); err == nil {
		t.Fatal("MERGE_HEAD is still there: the merge was not aborted")
	}
	if b, _ := os.ReadFile(filepath.Join(e.repo, "shared.txt")); string(b) != "from main\n" {
		t.Fatalf("main checkout file after abort: %q", b)
	}
}

func TestRaceCheckClaimsOnlyOnce(t *testing.T) {
	if isolate(t) {
		return
	}
	e := raceEnv(t)
	rec := e.fixtureRace(t, "once", "alpha", "beta")
	id := rec.Members[0].Task
	task, err := updateTask(id, func(m *TaskMeta) bool {
		m.Race.Check = "echo run >> ran.log"
		m.Coordination.NativeComplete = true
		m.Report = &TaskReport{Status: "done", Summary: "ok", Verified: []VerifiedStep{{Cmd: "x", OK: true}}}
		return true
	})
	if err != nil || task.Outcome != OutcomeReportedDone {
		t.Fatalf("fixture: %+v %v", task, err)
	}
	// A retry loop or a second runner must not run the check again.
	runTaskCheck(task)
	runTaskCheck(task)
	if b, _ := os.ReadFile(filepath.Join(rec.Members[0].Path, "ran.log")); string(b) != "run\n" {
		t.Fatalf("check ran %q", b)
	}
	if got, _ := ReadTask(id); got.Check == nil || got.Check.State != checkPassed {
		t.Fatalf("check result: %+v", got.Check)
	}
}

func TestContinuationRefusedWhileMemberCheckRuns(t *testing.T) {
	e := raceEnv(t)
	rec := e.fixtureRace(t, "rchk", "alpha", "beta")
	alpha := rec.Members[0]
	if _, err := updateTask(alpha.Task, func(m *TaskMeta) bool {
		m.Race.Check = "make test"
		m.Outcome = OutcomeReportedDone
		m.Check = &TaskCheck{State: checkRunning, Command: "make test", Started: time.Now()} // running, not queued (BG192-01)
		m.RunnerPID, m.RunnerStart = os.Getpid(), ProcessStart(os.Getpid())
		return true
	}); err != nil {
		t.Fatal(err)
	}
	member, err := ReadTask(alpha.Task)
	if err != nil {
		t.Fatal(err)
	}
	// The profile must resolve before the reuse guard, so provide the command
	// in this test's private PATH.
	if err := os.WriteFile(filepath.Join(e.dir, "dscc"), []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
		t.Fatal(err)
	}
	_, err = StartTaskSpec(TaskSpec{
		CLI: "dscc", Autonomy: AutonomyFull, Prompt: "继续", Workdir: alpha.Path,
		ReuseWorktree: member.Worktree,
	}, e.runner)
	if !errors.Is(err, ErrCheckRunning) {
		t.Fatalf("continuation during a running check: %v", err)
	}
	// Once the check reaches a final state, the same request gets past this
	// guard (it may fail later for another reason, but not with ErrCheckRunning).
	if _, err := updateTask(alpha.Task, func(m *TaskMeta) bool {
		m.Check.State = checkFailed
		return true
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := checkWorktreeChecksIdle(alpha.Path, ""); err != nil {
		t.Fatalf("a finished check still blocked continuation: %v", err)
	}
}

// B22: RemoveTaskWorktree must refuse deleting a shared checkout while any
// sibling/successor task sharing that path is queued/starting/running or has
// an in-progress --check, even when --force / --ignore-occupants are set and
// even when ignored files exist.
func TestTaskWorktreeRemoveRefusesLiveOrCheckingSibling(t *testing.T) {
	if isolate(t) {
		return
	}
	e := raceEnv(t)
	rec := e.fixtureRace(t, "b22wt", "alpha", "beta")
	alpha := rec.Members[0]
	orig, err := ReadTask(alpha.Task)
	if err != nil {
		t.Fatal(err)
	}
	// Merge alpha into main so requireMerged passes and only sibling occupancy decides.
	gitFixture(t, e.repo, "merge", "--no-ff", "-m", "merge alpha", alpha.Branch)
	// Add a gitignored file so we also verify sibling refusal takes precedence over IgnoredFilesError.
	if err := os.WriteFile(filepath.Join(alpha.Path, ".gitignore"), []byte("*.ign\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitFixture(t, alpha.Path, "add", ".gitignore")
	gitFixture(t, alpha.Path, "commit", "-qm", "add gitignore")
	gitFixture(t, e.repo, "merge", "--no-ff", "-m", "merge gitignore", alpha.Branch)
	if err := os.WriteFile(filepath.Join(alpha.Path, "cache.ign"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	// (a) Queued successor sharing the worktree blocks RemoveTaskWorktree with
	// both zero options (never masked as IgnoredFilesError) and Force+IgnoreOccupants.
	succ := TaskMeta{
		ID: "b22-succ", ProtocolVersion: TaskProtocolVersion,
		CLI: "dscc", Engine: "claude", Profile: "DeepSeek CC", Autonomy: AutonomyFull,
		Workdir: alpha.Path, Worktree: orig.Worktree, Prev: orig.ID,
		Status: TaskQueued, Created: time.Now().UTC(),
	}
	writeTaskFixture(t, succ, "follow up")
	if _, err := RemoveTaskWorktree(orig.ID, RemoveOptions{}); err == nil {
		t.Fatal("RemoveTaskWorktree deleted checkout under queued successor")
	} else {
		var ie *IgnoredFilesError
		if errors.As(err, &ie) {
			t.Fatalf("queued sibling refusal was masked as IgnoredFilesError: %v", err)
		}
		if !strings.Contains(err.Error(), "b22-succ") {
			t.Fatalf("queued sibling error should name b22-succ: %v", err)
		}
	}
	if _, err := RemoveTaskWorktree(orig.ID, RemoveOptions{Force: true, IgnoreOccupants: true, IgnoreProtection: true}); err == nil || !strings.Contains(err.Error(), "b22-succ") {
		t.Fatalf("RemoveTaskWorktree --force bypassed queued sibling: %v", err)
	}

	// (b) Ended successor with a queued/running --check blocks RemoveTaskWorktree with ErrCheckRunning.
	done := time.Now().UTC()
	succ.Status, succ.Finished, succ.Outcome = TaskDone, &done, OutcomeReportedDone
	succ.RunnerPID, succ.RunnerStart = os.Getpid(), ProcessStart(os.Getpid())
	succ.CheckSpec = &TaskCheckSpec{Command: "make test", Source: CheckSourceTask}
	succ.Check = &TaskCheck{Command: "make test", State: checkRunning, Queued: &done}
	succ.Coordination = &TaskCoordination{Messages: []TaskMessage{}, NativeComplete: true}
	succ.Report = &TaskReport{Status: "done", Summary: "ok", Verified: []VerifiedStep{{Cmd: "make test", OK: true}}}
	if err := writeTask(succ); err != nil {
		t.Fatal(err)
	}
	if _, err := RemoveTaskWorktree(orig.ID, RemoveOptions{Force: true, IgnoreOccupants: true, IgnoreProtection: true}); !errors.Is(err, ErrCheckRunning) {
		t.Fatalf("RemoveTaskWorktree during sibling queued check = %v, want ErrCheckRunning", err)
	}

	// (c) Once the sibling check settles, RemoveTaskWorktree --force succeeds.
	succ.Check.State = checkPassed
	if err := writeTask(succ); err != nil {
		t.Fatal(err)
	}
	if _, err := RemoveTaskWorktree(orig.ID, RemoveOptions{Force: true}); err != nil {
		t.Fatalf("RemoveTaskWorktree after sibling check settled: %v", err)
	}
}

// B22: PickRaceInto (and checkRaceMerge) must refuse when a loser or winner
// has an ended successor whose --check is still queued or running, and
// removeTaskWorktree must re-check under LockWorktreeMutation against a
// late-published sibling task.
func TestRacePickRefusesLoserOrWinnerWithCheckingSuccessor(t *testing.T) {
	if isolate(t) {
		return
	}
	e := raceEnv(t)
	rec := e.fixtureRace(t, "b22pick", "alpha", "beta")
	alpha := rec.Members[0]
	beta := rec.Members[1]
	origAlpha, err := ReadTask(alpha.Task)
	if err != nil {
		t.Fatal(err)
	}

	done := time.Now().UTC()
	checkingSucc := TaskMeta{
		ID: "alpha-succ-chk", ProtocolVersion: TaskProtocolVersion,
		CLI: "dscc", Engine: "claude", Profile: "DeepSeek CC", Autonomy: AutonomyFull,
		Workdir: alpha.Path, Worktree: origAlpha.Worktree, Prev: origAlpha.ID,
		Status: TaskDone, Finished: &done, Outcome: OutcomeReportedDone, Created: done,
		RunnerPID: os.Getpid(), RunnerStart: ProcessStart(os.Getpid()),
		CheckSpec:    &TaskCheckSpec{Command: "make test", Source: CheckSourceTask},
		Check:        &TaskCheck{Command: "make test", State: checkRunning, Queued: &done},
		Coordination: &TaskCoordination{Messages: []TaskMessage{}, NativeComplete: true},
		Report:       &TaskReport{Status: "done", Summary: "ok", Verified: []VerifiedStep{{Cmd: "make test", OK: true}}},
	}
	writeTaskFixture(t, checkingSucc, "follow up")

	// Pick beta -> loser alpha has checking successor -> must refuse before changing race state.
	mustRefuse(t, e, rec, "beta", false, "conflict", "alpha-succ-chk")
	if _, err := os.Stat(alpha.Path); err != nil {
		t.Fatalf("loser worktree removed despite checking successor: %v", err)
	}

	// Pick alpha with --merge -> winner alpha has checking successor -> checkRaceMerge must refuse.
	mustRefuse(t, e, rec, "alpha", true, "conflict", "alpha-succ-chk")

	// Settle alpha's successor check, then verify direct removeTaskWorktree still
	// refuses when a brand-new queued sibling exists right before LockWorktreeMutation.
	checkingSucc.Check.State = checkPassed
	if err := writeTask(checkingSucc); err != nil {
		t.Fatal(err)
	}
	origBeta, err := ReadTask(beta.Task)
	if err != nil {
		t.Fatal(err)
	}
	writeTaskFixture(t, TaskMeta{
		ID: "beta-late-succ", ProtocolVersion: TaskProtocolVersion,
		CLI: "dscc", Engine: "claude", Profile: "DeepSeek CC", Autonomy: AutonomyFull,
		Workdir: beta.Path, Worktree: origBeta.Worktree, Prev: origBeta.ID,
		Status: TaskQueued, Created: time.Now().UTC(),
	}, "late successor")
	if _, err := removeTaskWorktree(beta.Task, false, RemoveOptions{Force: true, IgnoreOccupants: true}); err == nil || !strings.Contains(err.Error(), "beta-late-succ") {
		t.Fatalf("removeTaskWorktree bypassed late queued sibling: %v", err)
	}
	if _, err := os.Stat(beta.Path); err != nil {
		t.Fatalf("beta worktree deleted out from under late queued sibling: %v", err)
	}
}

func TestRaceStartAndPickMergeWithSameNamedBaseTag(t *testing.T) {
	if isolate(t) {
		return
	}
	e := raceEnv(t)
	raceCLI(t, filepath.Join(e.dir, "dscc"), "dscc", `printf 'dscc\n' > dscc.txt; `+fakeCommit, 0)
	raceCLI(t, filepath.Join(e.dir, "claude"), "claude", `printf 'claude\n' > claude.txt; `+fakeCommit, 0)
	gitFixture(t, e.repo, "branch", "-M", "main")
	c0 := gitFixture(t, e.repo, "rev-parse", "HEAD")
	if err := os.WriteFile(filepath.Join(e.repo, "base.txt"), []byte("v2\n"), 0600); err != nil {
		t.Fatal(err)
	}
	gitFixture(t, e.repo, "add", "-A")
	gitFixture(t, e.repo, "commit", "-qm", "advance main")
	c1 := gitFixture(t, e.repo, "rev-parse", "HEAD")
	// Same-named tag at c0 makes `symbolic-ref --short HEAD` print "heads/main"
	// and makes unqualified `main^{commit}` resolve to c0 instead of refs/heads/main.
	gitFixture(t, e.repo, "tag", "main", c0)

	// (a) Implicit base: StartRace without --base + PickRace --merge.
	rec1, err := e.startRace(t, RaceSpec{Name: "tag-implicit", CLIs: []string{"dscc", "Claude Code"}})
	if err != nil {
		t.Fatal(err)
	}
	if rec1.Base != "main" || rec1.BaseCommit != c1 {
		t.Fatalf("implicit race base = (%q, %s), want (main, %s)", rec1.Base, rec1.BaseCommit, c1)
	}
	awaitRaceSettled(t, rec1.ID)
	res1, err := PickRace(rec1.ID, "dscc", true, RemoveOptions{})
	if err != nil || res1.Merged == nil {
		t.Fatalf("PickRace --merge (implicit base) beside same-named tag failed: %+v %v", res1, err)
	}
	if _, err := os.Stat(filepath.Join(e.repo, "dscc.txt")); err != nil {
		t.Fatalf("winner file missing from main checkout: %v", err)
	}

	// (b) Explicit --base main: StartRace --base main + PickRace --merge.
	mainAfter1 := gitFixture(t, e.repo, "rev-parse", "refs/heads/main")
	rec2, err := e.startRace(t, RaceSpec{Name: "tag-explicit", CLIs: []string{"dscc", "Claude Code"}, Base: "main"})
	if err != nil {
		t.Fatal(err)
	}
	if rec2.Base != "main" || rec2.BaseCommit != mainAfter1 {
		t.Fatalf("explicit race base = (%q, %s), want (main, %s)", rec2.Base, rec2.BaseCommit, mainAfter1)
	}
	awaitRaceSettled(t, rec2.ID)
	res2, err := PickRace(rec2.ID, "claude", true, RemoveOptions{})
	if err != nil || res2.Merged == nil {
		t.Fatalf("PickRace --merge (explicit --base) beside same-named tag failed: %+v %v", res2, err)
	}
	if _, err := os.Stat(filepath.Join(e.repo, "claude.txt")); err != nil {
		t.Fatalf("winner file missing after explicit-base merge: %v", err)
	}

	// (c) PickRaceInto --merge --into an integration checkout whose branch has a same-named tag.
	integ := filepath.Join(filepath.Dir(e.repo), "integ-tag-next")
	gitFixture(t, e.repo, "worktree", "add", "-q", "-b", "next", integ, c1)
	gitFixture(t, e.repo, "tag", "next", c0)
	rec3 := e.fixtureRace(t, "tag-into", "alpha", "beta")
	res3, err := PickRaceInto(rec3.ID, "beta", true, integ, RemoveOptions{})
	if err != nil || res3.Merged == nil || res3.Merged.Into != integ {
		t.Fatalf("PickRaceInto --merge with same-named target branch tag failed: %+v %v", res3, err)
	}
	if _, err := os.Stat(filepath.Join(integ, "beta.txt")); err != nil {
		t.Fatalf("winner file missing from integration checkout: %v", err)
	}
}

func TestRacePickMergeWaitsForWorktreeMutationLockAndRechecksUnderLock(t *testing.T) {
	if isolate(t) {
		return
	}
	e := raceEnv(t)
	rec := e.fixtureRace(t, "lockwait", "alpha", "beta")
	beforeHead := gitFixture(t, e.repo, "rev-parse", "HEAD")

	unlock, err := LockWorktreeMutation(e.repo)
	if err != nil {
		t.Fatal(err)
	}
	type pickOutcome struct {
		res RacePickResult
		err error
	}
	done := make(chan pickOutcome, 1)
	go func() {
		res, err := PickRace(rec.ID, "beta", true, RemoveOptions{})
		done <- pickOutcome{res, err}
	}()
	select {
	case got := <-done:
		unlock()
		t.Fatalf("PickRace --merge proceeded while LockWorktreeMutation was held: %+v %v", got.res, got.err)
	case <-time.After(250 * time.Millisecond):
	}
	if head := gitFixture(t, e.repo, "rev-parse", "HEAD"); head != beforeHead {
		unlock()
		t.Fatalf("main checkout HEAD moved while LockWorktreeMutation was held: %s -> %s", beforeHead, head)
	}
	unlock()
	got := <-done
	if got.err != nil || got.res.Merged == nil {
		t.Fatalf("PickRace --merge after unlock failed: %+v %v", got.res, got.err)
	}
	if _, err := os.Stat(filepath.Join(e.repo, "beta.txt")); err != nil {
		t.Fatalf("winner file missing after merge: %v", err)
	}

	// Verify PickRaceInto refreshes ListTasks inside LockWorktreeMutation instead of
	// reusing the pre-lock snapshot from the loser check loop.
	rec2 := e.fixtureRace(t, "lockrecheck", "alpha2", "beta2")
	beta2 := rec2.Members[1]
	origBeta2, err := ReadTask(beta2.Task)
	if err != nil {
		t.Fatal(err)
	}
	unlock2, err := LockWorktreeMutation(e.repo)
	if err != nil {
		t.Fatal(err)
	}
	done2 := make(chan pickOutcome, 1)
	go func() {
		res, err := PickRace(rec2.ID, "beta2", true, RemoveOptions{})
		done2 <- pickOutcome{res, err}
	}()
	// Let PickRaceInto finish its pre-lock loser scan and block on LockWorktreeMutation.
	time.Sleep(200 * time.Millisecond)
	writeTaskFixture(t, TaskMeta{
		ID: "beta2-live-cont", ProtocolVersion: TaskProtocolVersion,
		CLI: "dscc", Engine: "claude", Profile: "DeepSeek CC", Autonomy: AutonomyFull,
		Workdir: beta2.Path, WriteRoot: beta2.Path, Worktree: origBeta2.Worktree, Prev: origBeta2.ID,
		Status: TaskRunning, Created: time.Now().UTC(), RunnerPID: os.Getpid(), RunnerStart: ProcessStart(os.Getpid()),
	}, "follow up")
	unlock2()
	got2 := <-done2
	var re *RaceError
	if got2.err == nil || !errors.As(got2.err, &re) || re.Kind != "conflict" || !strings.Contains(got2.err.Error(), "beta2-live-cont") {
		t.Fatalf("PickRace --merge missed live winner continuation published while locked: %+v %v", got2.res, got2.err)
	}
	if _, err := os.Stat(filepath.Join(e.repo, "beta2.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("refused PickRace merged beta2 anyway: %v", err)
	}
}

func TestRacePickMergeAndMergeTaskConcurrentIntoSameCheckout(t *testing.T) {
	if isolate(t) {
		return
	}
	e := raceEnv(t)
	recA := e.fixtureRace(t, "concA", "alphaA", "betaA")
	recB := e.fixtureRace(t, "concB", "alphaB", "betaB")
	integ := filepath.Join(filepath.Dir(e.repo), "integ-conc")
	gitFixture(t, e.repo, "worktree", "add", "-q", "-b", "next", integ, "main")

	plan, err := planTaskWorktree(e.repo, "feat/conc-m", "next", filepath.Join(e.dir, "wt-conc"))
	if err != nil {
		t.Fatal(err)
	}
	if err := createTaskWorktree(plan); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(plan.Path, "taskm.txt"), []byte("taskm\n"), 0600); err != nil {
		t.Fatal(err)
	}
	gitFixture(t, plan.Path, "add", "-A")
	gitFixture(t, plan.Path, "commit", "-qm", "taskm change")
	writeTaskFixture(t, TaskMeta{
		ID: "conc-taskm", CLI: "claude", Engine: "claude", Autonomy: AutonomyFull,
		Workdir: plan.Path, WriteRoot: plan.Path, Worktree: plan,
		Status: TaskDone, Created: time.Now().UTC(),
	}, "taskm")

	start := make(chan struct{})
	errs := make([]error, 3)
	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		<-start
		_, errs[0] = PickRaceInto(recA.ID, "betaA", true, integ, RemoveOptions{})
	}()
	go func() {
		defer wg.Done()
		<-start
		_, errs[1] = PickRaceInto(recB.ID, "betaB", true, integ, RemoveOptions{})
	}()
	go func() {
		defer wg.Done()
		<-start
		_, errs[2] = MergeTask("conc-taskm", integ)
	}()
	close(start)
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("concurrent merge %d failed: %v", i, err)
		}
	}
	if status := gitFixture(t, integ, "status", "--porcelain", "--untracked-files=all"); status != "" {
		t.Fatalf("integration checkout dirty after concurrent merges:\n%s", status)
	}
	if _, err := gitTrim(integ, "rev-parse", "-q", "--verify", "MERGE_HEAD"); err == nil {
		t.Fatal("MERGE_HEAD left behind after concurrent merges")
	}
	for _, name := range []string{"betaA.txt", "betaB.txt", "taskm.txt"} {
		if _, err := os.Stat(filepath.Join(integ, name)); err != nil {
			t.Fatalf("merged file %s missing from integration checkout: %v", name, err)
		}
	}
}
