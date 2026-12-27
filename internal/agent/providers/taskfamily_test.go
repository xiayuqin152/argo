package providers

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
	"loom/internal/control"
)

func TestTaskFamilyRefsResolveTheLatestRound(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	at := time.Now().Add(-time.Hour)
	fixture := func(id, family, name, run string, minutes int) {
		team := ""
		if strings.HasPrefix(id, "t-n") {
			team = id[2:] // t-night1 / t-night2: one name in two --team groups
		}
		writeTaskFixture(t, TaskMeta{ID: id, TaskID: family, Name: name, Run: run, Team: team, CLI: "claude", Engine: "claude", Autonomy: AutonomyReadonly, Workdir: dir, Status: TaskDone, Created: at.Add(time.Duration(minutes) * time.Minute)}, "work")
	}
	fixture("t-a", "", "fix", "run1", 0)
	fixture("t-b", "t-a", "fix", "run1", 1)
	fixture("t-c", "t-a", "fix", "run1", 2)
	fixture("t-x", "", "fix", "", 3)
	fixture("t-y1", "", "dup", "run1", 4)
	fixture("t-y2", "", "dup", "run1", 5)
	fixture("t-night1", "", "nightly", "", 6)
	fixture("t-night2", "", "nightly", "", 7)
	for _, c := range []struct {
		ref  TaskRef
		want string
	}{
		{TaskRef{Family: "t-a"}, "t-c"},
		{TaskRef{Family: "t-b"}, "t-c"}, // any execution id names its family
		{TaskRef{Name: "fix", Run: "run1"}, "t-c"},
		{TaskRef{Name: "fix"}, "t-x"}, // no run: tasks without a lead
		{TaskRef{ID: "t-a"}, "t-a"},   // an execution id stays exact
		{TaskRef{Name: "nightly", Team: "night2"}, "t-night2"},
	} {
		got, err := ResolveTaskRef(c.ref)
		if err != nil || got.ID != c.want {
			t.Fatalf("%+v: %s %v, want %s", c.ref, got.ID, err, c.want)
		}
	}
	_, err := ResolveTaskRef(TaskRef{Name: "dup", Run: "run1"})
	var ce *control.Error
	if !errors.As(err, &ce) || ce.Code != control.CodeUsage || !strings.Contains(err.Error(), "t-y1") || !strings.Contains(err.Error(), "t-y2") || !strings.Contains(err.Error(), "--family") {
		t.Fatalf("ambiguous name: %v", err)
	}
	if _, err := ResolveTaskRef(TaskRef{Name: "nightly"}); err == nil || !strings.Contains(err.Error(), "t-night1") {
		t.Fatalf("one name in two teams without --team: %v", err)
	}
	if rows, err := TaskBoard(BoardFilter{Team: "night1"}, false); err != nil || len(rows) != 1 || rows[0].Family != "t-night1" {
		t.Fatalf("board --team: %+v %v", rows, err)
	}
	for _, ref := range []TaskRef{{Name: "none", Run: "run1"}, {Family: "t-none"}, {Name: "fix", Run: "run1", Team: "night1"}} {
		if _, err := ResolveTaskRef(ref); !errors.As(err, &ce) || ce.Code != control.CodeUsage {
			t.Fatalf("%+v: %v", ref, err)
		}
	}
	tasks, err := ListTasks()
	if err != nil {
		t.Fatal(err)
	}
	orig, _ := ReadTask("t-a")
	if hint := latestRoundHint(tasks, orig); !strings.Contains(hint, "t-c") || !strings.Contains(hint, "第 3 轮") {
		t.Fatalf("hint: %q", hint)
	}
	latest, _ := ReadTask("t-c")
	if hint := latestRoundHint(tasks, latest); hint != "" {
		t.Fatalf("latest round hint: %q", hint)
	}
}

// A send to an older round names the latest round; the family reference
// reaches it.
func TestTaskSendToAnOlderRoundNamesTheLatest(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	fakeCLI(t, filepath.Join(dir, "claude"), filepath.Join(dir, "rec"), jsonLines(t, claudeStream(reportBlock, false)...), "", "", 0)
	runner := testRunner(t, dir)
	first := tasker{t}.await(StartTaskSpec(TaskSpec{CLI: "claude", Name: "round", Workdir: dir, Autonomy: AutonomyReadonly, Prompt: "first"}, runner))
	second := tasker{t}.await(SendTask(first.ID, "second", runner))
	_, err := SendTask(first.ID, "to the old round", runner)
	if err == nil || !strings.Contains(err.Error(), "最新一轮是 "+second.ID) || !strings.Contains(err.Error(), "--family "+first.ID) {
		t.Fatalf("send to an older round: %v", err)
	}
	latest, err := ResolveTaskRef(TaskRef{Family: first.ID})
	if err != nil || latest.ID != second.ID {
		t.Fatalf("family ref: %s %v", latest.ID, err)
	}
	third := tasker{t}.await(SendTask(latest.ID, "third", runner))
	if third.TaskID != first.ID || third.Prev != second.ID {
		t.Fatalf("third round: %+v", third)
	}
	rows, err := TaskBoard(BoardFilter{IDs: []string{second.ID}}, true)
	if err != nil || len(rows) != 1 || rows[0].Rounds != 3 || rows[0].Latest != third.ID || rows[0].Family != first.ID || rows[0].Worktree != nil {
		t.Fatalf("board: %+v %v", rows, err)
	}
}

func TestTaskContinuationAfterAgainUsesLatestRound(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, tc := range []struct {
		name, request, want string
		latest, running     bool
		prev, tied          bool
	}{
		{name: "send_old_ended", request: "send", want: "latest"},
		{name: "send_old_running", request: "send", running: true, want: "latest"},
		{name: "answer_old_ended", request: "answer", want: "latest"},
		{name: "answer_old_running", request: "answer", running: true, want: "latest"},
		{name: "send_latest_unreported", request: "send", latest: true},
		{name: "answer_latest_ended", request: "answer", latest: true},
		{name: "send_latest_running", request: "send", latest: true, running: true, want: "is still running"},
		{name: "answer_latest_running", request: "answer", latest: true, running: true, want: "is still running"},
		{name: "send_equal_created_uses_id", request: "send", tied: true, want: "latest"},
		{name: "send_prev_successor", request: "send", prev: true, want: "already has successor"},
		{name: "send_pending_question", request: "send-question", latest: true, want: "task needs answer to question"},
		{name: "answer_wrong_question", request: "wrong-question", latest: true, want: "task needs answer to question"},
		{name: "answer_foreign_run", request: "wrong-run", latest: true, want: "belongs to run"},
		{name: "auto_latest_unreported", request: "auto", latest: true},
		{name: "auto_latest_stopped", request: "stopped-auto", latest: true, want: "automatic continuation is no longer pending"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := taskTestEnvironment(t)
			writeTaskConfig(t, `{"tasks":{"limit":1}}`)
			// Auto-continuation resolves the recorded runner before queue admission.
			// Neither the runner nor the CLI may start while the slot is occupied.
			marker := filepath.Join(dir, "forbidden-start")
			failOnStart := `printf '%s' "$0" > ` + shellQuote(marker) + "\nexit 97"
			runner := taskTestScript(t, filepath.Join(dir, "never-run-runner"), failOnStart)
			taskTestScript(t, filepath.Join(dir, "codex"), failOnStart)
			t.Cleanup(func() {
				if started, err := os.ReadFile(marker); err == nil {
					t.Errorf("unexpected runner or CLI start %q", started)
				} else if !os.IsNotExist(err) {
					t.Error(err)
				}
			})
			old := TaskMeta{ID: "round-a", CLI: "codex", Engine: "codex", Model: "gpt-6.1-sol",
				Autonomy: AutonomyReadonly, Workdir: dir, SessionID: "old-session", Status: TaskDone,
				Executable: runner, Created: time.Now().Add(-2 * time.Minute)}
			newer := old
			newer.ID, newer.TaskID, newer.Again = "round-z", old.ID, old.ID
			newer.SessionID, newer.Created = "again-session", old.Created.Add(time.Minute)
			if tc.tied {
				newer.Created = old.Created
			}
			if tc.prev {
				newer.Prev, newer.Again = old.ID, ""
			}
			if tc.running {
				newer.Status, newer.PID, newer.ProcessStart = TaskRunning, os.Getpid(), ProcessStart(os.Getpid())
			}
			target := &old
			if tc.latest {
				target = &newer
			}
			question := ""
			if tc.request == "answer" || tc.request == "wrong-question" || tc.request == "wrong-run" || tc.request == "send-question" {
				question = target.ID + ":r0:1"
				target.Coordination = &TaskCoordination{Sequence: 1, NativeComplete: true, Messages: []TaskMessage{{
					TaskFrame: TaskFrame{Version: TaskProtocolVersion, Kind: "question", Summary: "need input",
						Question: &TaskQuestion{Text: "format?", Blocking: true}}, ID: question, Seq: 1,
				}}}
			}
			if tc.request == "auto" || tc.request == "stopped-auto" {
				target.AutoLimit, target.AutoContinue, target.AutoPending = 1, 1, true
			}
			writeTaskFixture(t, old, "old prompt")
			writeTaskFixture(t, newer, "again prompt")
			// Only this test's own PID occupies capacity. It is never stopped or
			// signalled. Even a mistaken acceptance cannot dispatch a runner.
			writeTaskFixture(t, TaskMeta{ID: "occupied", CLI: "codex", Engine: "codex", Autonomy: AutonomyFull,
				Workdir: t.TempDir(), Status: TaskRunning, PID: os.Getpid(), ProcessStart: ProcessStart(os.Getpid()),
				Created: time.Now()}, "occupied slot")
			latest, err := ResolveTaskRef(TaskRef{Family: old.ID})
			if err != nil || latest.ID != newer.ID {
				t.Fatalf("family resolution: %+v %v", latest, err)
			}
			orig := mustRead(t, target.ID)
			if tc.latest && !tc.running && question == "" && orig.Outcome != OutcomeUnreported {
				t.Fatalf("manual/automatic unreported control: %+v", orig)
			}
			var next TaskMeta
			switch tc.request {
			case "answer", "wrong-question", "wrong-run":
				answerID, run := question, ""
				if tc.request == "wrong-question" {
					answerID = old.ID + ":r0:999"
				}
				if tc.request == "wrong-run" {
					run = "foreign-run"
				}
				next, err = AnswerTask(orig.ID, answerID, "JSON", run, runner)
			case "auto", "stopped-auto":
				if tc.request == "stopped-auto" {
					if err := StopTask(orig.ID); err != nil {
						t.Fatal(err)
					}
					orig = mustRead(t, orig.ID)
				}
				next, err = startAutoContinue(orig, autoUnreported)
			default:
				next, err = SendTask(orig.ID, "continue", runner)
			}
			if next.ID != "" && next.Status == TaskQueued && next.PID == 0 && next.RunnerPID == 0 {
				t.Cleanup(func() {
					if err := StopTask(next.ID); err != nil {
						t.Error(err)
					}
					if err := DrainQueue(); err != nil {
						t.Error(err)
					}
					if got := mustRead(t, next.ID); got.Status != TaskCancelled || got.PID != 0 || got.RunnerPID != 0 {
						t.Errorf("private queued continuation cleanup: %+v", got)
					}
				})
			}
			if tc.want != "" {
				want := tc.want
				if want == "latest" {
					want = "最新一轮是 " + newer.ID
				}
				if err == nil || !strings.Contains(err.Error(), want) {
					t.Fatalf("refusal: %v, want %q; returned execution=%+v", err, want, next)
				}
				tasks, listErr := ListTasks()
				if listErr != nil || len(tasks) != 3 || next.ID != "" {
					t.Fatalf("refusal created/redirected execution: %+v %v", tasks, listErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if next.Status != TaskQueued || next.QueueReason != QueueLimitTotal || next.PID != 0 || next.RunnerPID != 0 ||
				next.ID == "" || next.TaskID != old.ID || next.Prev != newer.ID || next.Again != "" || !next.Resume || next.Executable != runner ||
				next.SessionID != newer.SessionID || next.InReplyTo != question || !continuationIdentity(orig, next) {
				t.Fatalf("latest continuation binding: %+v", next)
			}
			if tc.request == "auto" && (!isAutomaticSuccessor(orig, next) || next.AutoRound != 1 || next.AutoContinue != 0) {
				t.Fatalf("automatic continuation binding: %+v", next)
			}
		})
	}
}

// liveAgent records an independent interactive writer. Its process must
// not be the test caller: task dispatch now verifies actual ancestry.
func liveAgent(t *testing.T, cwd string) model.Manifest {
	t.Helper()
	m := model.Manifest{Version: 1, ID: store.NewID(), Created: time.Now().UTC(), CWD: cwd, Title: "我的 Claude", Profile: model.Profile{Name: "Claude Code", Engine: "claude", Command: "claude"}}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	process := exec.Command("/bin/cat")
	input, err := process.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := process.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { input.Close(); process.Wait() })
	runtime := model.Runtime{PID: process.Process.Pid, ProcessStart: ProcessStart(process.Process.Pid), Started: time.Now()}
	if runtime.ProcessStart == "" {
		t.Skip("no process identity here")
	}
	if err := store.Write(m.ID, "runtime.json", runtime); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestTaskWriterRefusesALiveInteractiveAgentInItsCheckout(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	repo := newGitRepo(t)
	if real, err := filepath.EvalSymlinks(repo); err == nil {
		repo = real
	}
	if err := os.MkdirAll(filepath.Join(repo, "src"), 0700); err != nil {
		t.Fatal(err)
	}
	fakeCLI(t, filepath.Join(dir, "claude"), filepath.Join(dir, "rec"), jsonLines(t, claudeStream(reportBlock, false)...), "", "", 0)
	runner := testRunner(t, dir)
	agent := liveAgent(t, filepath.Join(repo, "src"))
	liveAgent(t, filepath.Dir(repo)) // a parent directory is not the checkout

	_, err := StartTaskSpec(TaskSpec{CLI: "claude", Workdir: repo, Prompt: "write"}, runner)
	if !errors.Is(err, ErrInteractiveWriter) || !strings.Contains(err.Error(), agent.ID) || !strings.Contains(err.Error(), "我的 Claude") || !strings.Contains(err.Error(), "--force-shared") {
		t.Fatalf("writer beside a live Agent: %v", err)
	}
	// Readers, the task's own lead and an explicit --force-shared start.
	for _, spec := range []TaskSpec{
		{CLI: "claude", Workdir: repo, Autonomy: AutonomyReadonly, Prompt: "read"},
		{CLI: "claude", Workdir: repo, Run: agent.ID, Prompt: "the lead hands over"},
		{CLI: "claude", Workdir: repo, ForceShared: true, Prompt: "shared on purpose"},
	} {
		done := tasker{t}.await(StartTaskSpec(spec, runner))
		if done.Status != TaskDone {
			t.Fatalf("%+v: %+v", spec, done)
		}
		if spec.ForceShared {
			if !done.ForceShared {
				t.Fatal("force_shared not recorded")
			}
			// Its continuation keeps the decision.
			next := tasker{t}.await(SendTask(done.ID, "more", runner))
			if next.Status != TaskDone || !next.ForceShared {
				t.Fatalf("send of a shared writer: %+v", next)
			}
		}
	}
	// Once the Agent's wrapper ended, the checkout is free.
	now := time.Now()
	if err := store.Write(agent.ID, "runtime.json", model.Runtime{PID: os.Getpid(), ProcessStart: ProcessStart(os.Getpid()), Exited: &now}); err != nil {
		t.Fatal(err)
	}
	if done := (tasker{t}).await(StartTaskSpec(TaskSpec{CLI: "claude", Workdir: repo, Prompt: "write alone"}, runner)); done.Status != TaskDone {
		t.Fatalf("after the Agent ended: %+v", done)
	}
}

func TestTaskAdoptsAnExistingWorktree(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	repo := newGitRepo(t)
	if real, err := filepath.EvalSymlinks(repo); err == nil {
		repo = real
	}
	linked := filepath.Join(filepath.Dir(repo), filepath.Base(repo)+"-worktrees", "feat-x")
	gitFixture(t, repo, "worktree", "add", "-q", "-b", "feat/x", linked)
	if err := os.MkdirAll(filepath.Join(linked, "sub"), 0700); err != nil {
		t.Fatal(err)
	}
	baseBranch := currentBranchRef(repo)
	fakeCLI(t, filepath.Join(dir, "claude"), filepath.Join(dir, "rec"), jsonLines(t, claudeStream(reportBlock, false)...), "", "", 0)
	runner := testRunner(t, dir)

	for _, c := range []struct{ workdir, want string }{
		{repo, "主检出"},
		{filepath.Join(linked, "sub"), "根目录"},
	} {
		if _, err := StartTaskSpec(TaskSpec{CLI: "claude", Workdir: c.workdir, AdoptWorktree: true, Prompt: "x"}, runner); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Fatalf("adopt %s: %v", c.workdir, err)
		}
	}
	if _, err := StartTaskSpec(TaskSpec{CLI: "claude", Workdir: linked, AdoptWorktree: true, Worktree: "other", Prompt: "x"}, runner); err == nil {
		t.Fatal("--adopt-worktree with --worktree was accepted")
	}

	done := tasker{t}.await(StartTaskSpec(TaskSpec{CLI: "claude", Name: "adopted", Workdir: linked, AdoptWorktree: true, Prompt: "work"}, runner))
	w := done.Worktree
	if w == nil || !w.Adopted || w.Repo != repo || w.Path != linked || w.Branch != "feat/x" || w.Base != baseBranch || w.BaseCommit != gitFixture(t, repo, "rev-parse", "HEAD") {
		t.Fatalf("adopted worktree: %+v", w)
	}
	// The branch is reset onto a newer base and gets one commit of its own:
	// diff and board measure from the merge-base, not the recorded commit.
	gitFixture(t, repo, "commit", "--allow-empty", "-qm", "base moved")
	gitFixture(t, linked, "reset", "-q", "--hard", baseBranch)
	if err := os.WriteFile(filepath.Join(linked, "a.txt"), []byte("one\ntwo\n"), 0600); err != nil {
		t.Fatal(err)
	}
	gitFixture(t, linked, "add", "a.txt")
	gitFixture(t, linked, "commit", "-qm", "work")
	if err := os.WriteFile(filepath.Join(linked, "b.txt"), []byte("three\n"), 0600); err != nil {
		t.Fatal(err)
	}
	d, err := DiffTask(done.ID, "stat")
	if err != nil || len(d.Commits) != 1 || d.Commits[0].Subject != "work" || d.BaseCommit != gitFixture(t, repo, "rev-parse", baseBranch) {
		t.Fatalf("diff: %+v %v", d, err)
	}
	rows, err := TaskBoard(BoardFilter{Dir: filepath.Dir(repo)}, true)
	if err != nil || len(rows) != 1 {
		t.Fatalf("board: %+v %v", rows, err)
	}
	b := rows[0].Worktree
	if b == nil || !b.Adopted || b.Commits != 1 || b.Committed != (RaceChange{Files: 1, Added: 2}) || b.Uncommitted != (RaceChange{Files: 1, Added: 1}) || b.Total.Files != 2 || rows[0].Summary == "" {
		t.Fatalf("board row: %+v %+v", rows[0], b)
	}
	// send keeps the adopted worktree; Argo never removes it.
	next := tasker{t}.await(SendTask(done.ID, "more", runner))
	if next.Worktree == nil || !next.Worktree.Adopted || next.Workdir != linked {
		t.Fatalf("send: %+v", next.Worktree)
	}
	gitFixture(t, linked, "add", "b.txt")
	gitFixture(t, linked, "commit", "-qm", "more")
	gitFixture(t, repo, "merge", "-q", "--no-ff", "-m", "merge", "feat/x")
	if _, err := RemoveTaskWorktree(next.ID, RemoveOptions{Force: true}); err == nil || !strings.Contains(err.Error(), "接管") {
		t.Fatalf("removal of an adopted worktree: %v", err)
	}
	if _, err := os.Stat(linked); err != nil {
		t.Fatalf("adopted worktree touched: %v", err)
	}
}

// Merge of UT-04 with UT-02: an automatic continuation keeps --force-shared,
// so a writer shared with a live interactive Agent is continued, not refused.
func TestAutoContinueKeepsForceShared(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	runner := autoFake(t, dir, "text", "done")
	repo := newGitRepo(t)
	if real, err := filepath.EvalSymlinks(repo); err == nil {
		repo = real
	}
	liveAgent(t, repo)
	first, err := StartTaskSpec(TaskSpec{CLI: "claude", Autonomy: AutonomyFull, Name: "shared", Workdir: repo, Prompt: "做事", AutoLimit: 1, AutoLeft: 1, ForceShared: true}, runner)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		tasks, _ := ListTasks()
		for _, t := range tasks {
			if t.RunnerPID > 0 {
				_ = syscall.Kill(t.RunnerPID, syscall.SIGKILL)
			}
		}
	})
	got, err := WaitTaskResults([]string{first.ID}, 20*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	parent, _ := ReadTask(first.ID)
	if parent.AutoError != "" || parent.AutoNext == "" || got[0].ID != parent.AutoNext || got[0].Outcome != OutcomeReportedDone || !got[0].ForceShared {
		t.Fatalf("continuation of a shared writer: parent %+v last %+v", parent, got[0])
	}
}

// BG15-01: one unreadable run record must not stop every writer. A broken
// run whose wrapper is dead is skipped; one that may still be writing (a live
// wrapper whose manifest cannot be read, or a run in the checkout whose
// runtime cannot be read) refuses the writer and is named.
func TestTaskWriterCheckSurvivesUnreadableRuns(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	repo := t.TempDir()
	runFile := func(id, name, body string) {
		t.Helper()
		d, err := store.Dir(id)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(d, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, name), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	self, _ := json.Marshal(model.Runtime{PID: os.Getpid(), ProcessStart: ProcessStart(os.Getpid()), Started: time.Now()})
	check := func() error { return checkInteractiveWriters(TaskMeta{WriteRoot: repo}) }

	dead := store.NewID()
	runFile(dead, "manifest.json", "{truncated")
	if err := check(); err != nil {
		t.Fatalf("a dead broken run blocked the writer: %v", err)
	}
	live := store.NewID()
	runFile(live, "manifest.json", "{truncated")
	runFile(live, "runtime.json", string(self))
	if err := check(); !errors.Is(err, ErrInteractiveWriter) || !strings.Contains(err.Error(), live) || strings.Contains(err.Error(), dead) {
		t.Fatalf("a live run with an unreadable manifest: %v", err)
	}
	if err := checkInteractiveWriters(TaskMeta{WriteRoot: repo, Run: live}); err != nil {
		t.Fatalf("the task's own lead is exempt even unreadable: %v", err)
	}
	runFile(live, "runtime.json", "{}")

	inside, outside := liveAgent(t, repo), liveAgent(t, t.TempDir())
	runFile(inside.ID, "runtime.json", "{truncated")
	runFile(outside.ID, "runtime.json", "{truncated")
	if err := check(); !errors.Is(err, ErrInteractiveWriter) || !strings.Contains(err.Error(), inside.ID) || strings.Contains(err.Error(), outside.ID) {
		t.Fatalf("unreadable runtime in and outside the checkout: %v", err)
	}
}

// BG20-02: an Agent created in the checkout whose wrapper has not recorded
// its process yet is about to write there; it counts until StartTimeout.
func TestTaskWriterCheckCountsAStartingAgent(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	repo := t.TempDir()
	for _, c := range []struct {
		age     time.Duration
		refused bool
	}{{0, true}, {2 * StartTimeout, false}} {
		m := model.Manifest{Version: 1, ID: store.NewID(), Created: time.Now().UTC().Add(-c.age), CWD: repo, Profile: model.Profile{Name: "Claude Code", Engine: "claude", Command: "claude"}}
		if err := store.Create(m); err != nil {
			t.Fatal(err)
		}
		err := checkInteractiveWriters(TaskMeta{WriteRoot: repo})
		if refused := errors.Is(err, ErrInteractiveWriter) && strings.Contains(err.Error(), m.ID); refused != c.refused {
			t.Fatalf("created %v ago without a process record: %v", c.age, err)
		}
		d, _ := store.Dir(m.ID)
		if err := os.RemoveAll(d); err != nil {
			t.Fatal(err)
		}
	}
}
