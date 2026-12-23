package providers

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/slots"
)

// Which changed paths count as tests: by the path's own name, so a symlink
// called tests is code, and * ? [ in a name are just characters.
// Mutations: drop the tests/ rule, or match "tests" without its slash → red.
func TestMutationTestPath(t *testing.T) {
	for p, want := range map[string]bool{
		"pkg/a_test.go": true, "web/x.test.mjs": true, "test_a.py": true, "tests/run.sh": true, "a/tests/b.c": true,
		"pkg/testdata/f.json": true, "a*_test.go": true,
		"src/a.go": false, "contests/a.go": false, "tests": false, "src/test.go": false, "[x].go": false, "testsuite/a.go": false,
	} {
		if got := mutationTestPath(p); got != want {
			t.Errorf("%q: %v, want %v", p, got, want)
		}
	}
}

// mutationRepo is a repository whose branch feat fixes impl/v?.txt, edits a
// file literally named :!fix* (as a pathspec: every other path, the tests
// included), adds impl/new[1].txt, repoints a symlink and adds two tests:
// tests/check.sh (passes only with the fix) and fix_test.sh. The worktree
// is recorded through a symlink, the workdir resolved (macOS /tmp).
type mutationRepo struct{ repo, wt, base, seen, runner string }

func newMutationRepo(t *testing.T) mutationRepo {
	t.Helper()
	dir := taskTestEnvironment(t)
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("LOOM_TASK_TEST_RUNNER", "1")
	t.Setenv("TASK_TEST_EXECUTABLE", binary)
	r := mutationRepo{repo: newGitRepo(t), seen: filepath.Join(dir, "seen")}
	r.runner = taskTestScript(t, filepath.Join(dir, "runner"), `exec "$TASK_TEST_EXECUTABLE" -test.run='^TestTaskRunnerProcess$' -- "$@"`)
	t.Setenv("MUTATION_SEEN", r.seen)
	write := func(root, name, body string) {
		t.Helper()
		p := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil || os.WriteFile(p, []byte(body), 0600) != nil {
			t.Fatal(name, err)
		}
	}
	write(r.repo, "impl/v?.txt", "bug\n")
	write(r.repo, ":!fix*", "old\n")
	if err := os.Symlink("impl/v?.txt", filepath.Join(r.repo, "link")); err != nil {
		t.Fatal(err)
	}
	gitFixture(t, r.repo, "add", "-A")
	gitFixture(t, r.repo, "commit", "-qm", "base")
	r.base = gitFixture(t, r.repo, "rev-parse", "HEAD")
	real := filepath.Join(t.TempDir(), "wt")
	gitFixture(t, r.repo, "worktree", "add", "-q", "-b", "feat", real)
	write(real, "impl/v?.txt", "fixed\n")
	write(real, ":!fix*", "new\n")
	write(real, "impl/new[1].txt", "added\n")
	write(real, "fix_test.sh", "")
	write(real, "tests/check.sh", `{ cat 'impl/v?.txt'; readlink link; cat ':!fix*'; ls impl; test -e fix_test.sh && echo kept; } > "$MUTATION_SEEN"
grep -q fixed 'impl/v?.txt'
`)
	os.Remove(filepath.Join(real, "link"))
	if err := os.Symlink("elsewhere", filepath.Join(real, "link")); err != nil {
		t.Fatal(err)
	}
	gitFixture(t, real, "add", "-A")
	gitFixture(t, real, "commit", "-qm", "fix")
	r.wt = filepath.Join(t.TempDir(), "wt-link")
	if err := os.Symlink(real, r.wt); err != nil {
		t.Fatal(err)
	}
	return r
}

func (r mutationRepo) task(t *testing.T, id, command string) {
	t.Helper()
	done := time.Now()
	real, _ := filepath.EvalSymlinks(r.wt)
	writeTaskFixture(t, TaskMeta{
		ID: id, CLI: "dscc", Engine: "claude", Workdir: real, Status: TaskDone, Created: done, Finished: &done, Outcome: OutcomeReportedDone,
		CheckSpec: &TaskCheckSpec{Command: command, Source: CheckSourceTask},
		Worktree:  &TaskWorktree{Repo: r.repo, Branch: "feat", Base: "master", BaseCommit: r.base, Path: r.wt},
	}, "p")
}

// run confirms what the dialog offers and waits for the result.
func (r mutationRepo) run(t *testing.T, id string) *TaskMutation {
	t.Helper()
	offer := OfferMutation(mustRead(t, id))
	if offer.Reason != "" {
		t.Fatalf("offer: %+v", offer)
	}
	if _, err := StartTaskMutation(id, offer.Command, offer.Commit, r.runner); err != nil {
		t.Fatal(err)
	}
	var m *TaskMutation
	awaitTaskCondition(t, func() bool { m = MutationView(mustRead(t, id)); return m.State != MutationRunning })
	return m
}

// noLeftover: neither the temporary directory nor git's record of it stays.
func (r mutationRepo) noLeftover(t *testing.T, id string) {
	t.Helper()
	tree, _ := TaskFile(id, "mutation-tree")
	if _, err := os.Lstat(tree); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("temporary worktree left: %v", err)
	}
	if list := gitFixture(t, r.repo, "worktree", "list", "--porcelain"); strings.Contains(list, "mutation-tree") {
		t.Fatalf("git still lists it:\n%s", list)
	}
}

// The check runs on the branch's commit with every non-test change back at
// the base: the fixed file, the literal :!fix*, the added file and the
// symlink return; the tests stay. Failing there means the tests are effective.
// Mutations: drop --literal-pathspecs (:!fix* takes the tests away), resolve
// no symlinks in mutationDir, or report a failed check as green → red.
func TestTaskMutationRunsTheCheckWithoutTheFix(t *testing.T) {
	if isolate(t) {
		return
	}
	r := newMutationRepo(t)
	r.task(t, "mut", "sh tests/check.sh")
	m := r.run(t, "mut")
	if m.State != MutationRed || m.ExitCode == nil || *m.ExitCode != 1 || m.RevertedTotal != 4 || len(m.Tests) != 2 || m.SlotNote == "" {
		t.Fatalf("result: %+v", m)
	}
	seen, _ := os.ReadFile(r.seen)
	if want := "bug\nimpl/v?.txt\nold\nv?.txt\nkept\n"; string(seen) != want {
		t.Fatalf("the check saw %q, want %q", seen, want)
	}
	r.noLeftover(t, "mut")
	if got := MutationText(m); !strings.Contains(got, "测试有效") {
		t.Fatalf("text %q", got)
	}
	r.task(t, "green", "true")
	if m := r.run(t, "green"); m.State != MutationGreen || !strings.Contains(MutationText(m), "可能是假绿") {
		t.Fatalf("a check that ignores the fix: %+v", m)
	}
}

// A failure at any stage records an error and leaves nothing behind; the
// next run works. A runner that died mid-run leaves its tree, which reads as
// an error and is removed by the next run. Only the run's own git record
// goes: an unrelated stale worktree of the user stays listed.
// Mutations: skip the removal in finish, or prune all worktree records → red.
func TestTaskMutationLeavesNothingBehind(t *testing.T) {
	if isolate(t) {
		return
	}
	r := newMutationRepo(t)
	stale := filepath.Join(t.TempDir(), "stale")
	gitFixture(t, r.repo, "worktree", "add", "-q", "--detach", stale)
	os.RemoveAll(stale) // e.g. on a disk that is not mounted now
	r.task(t, "mut", "sh tests/check.sh")
	for _, stage := range []string{"worktree", "baseline", "revert", "check"} {
		t.Setenv("LOOM_TASK_TEST_MUTATION_FAULT", stage)
		if m := r.run(t, "mut"); m.State != MutationError || !strings.Contains(m.Error, "injected failure at "+stage) {
			t.Fatalf("%s: %+v", stage, m)
		}
		r.noLeftover(t, "mut")
	}
	t.Setenv("LOOM_TASK_TEST_MUTATION_FAULT", "")
	tree, _ := TaskFile("mut", "mutation-tree")
	gitFixture(t, r.repo, "worktree", "add", "-q", "--detach", tree, r.base)
	if _, err := updateTask("mut", func(m *TaskMeta) bool {
		m.Mutation = &TaskMutation{State: MutationRunning, Command: "sh tests/check.sh", RunnerPID: exitedTaskPID(t)}
		return true
	}); err != nil {
		t.Fatal(err)
	}
	if m := MutationView(mustRead(t, "mut")); m.State != MutationError || !strings.Contains(m.Error, "runner 已退出") {
		t.Fatalf("dead runner: %+v", m)
	}
	if m := r.run(t, "mut"); m.State != MutationRed {
		t.Fatalf("after a crash: %+v", m)
	}
	r.noLeftover(t, "mut")
	if list := gitFixture(t, r.repo, "worktree", "list", "--porcelain"); !strings.Contains(list, stale) {
		t.Fatalf("the user's stale worktree record was pruned:\n%s", list)
	}
}

// BG496-01: the temporary tree is a fresh checkout, without what git
// ignores (node_modules, .venv) or the worktree's setup. A check that does
// not pass there even with the fix proves nothing, and neither does a run
// killed by a signal: both are 「没有结论」, never 「测试有效」.
// Mutations: skip the baseline, or count a signal as red → red.
func TestTaskMutationNeedsAPassingBaseline(t *testing.T) {
	if isolate(t) {
		return
	}
	r := newMutationRepo(t)
	real, _ := filepath.EvalSymlinks(r.wt)
	if err := os.WriteFile(filepath.Join(r.repo, ".git", "info", "exclude"), []byte("deps/\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(real, "deps"), 0700); err != nil || os.WriteFile(filepath.Join(real, "deps", "ok"), nil, 0600) != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ id, command, why string }{
		{"deps", "test -f deps/ok && sh tests/check.sh", "保留修复时 check 也没有通过"},
		{"signal", "grep -q fixed 'impl/v?.txt' || kill -KILL $$", "被信号"},
		{"child-signal", "grep -q fixed 'impl/v?.txt' || sh -c 'kill -KILL $$'", "信号"},
	} {
		r.task(t, c.id, c.command)
		m := r.run(t, c.id)
		if m.State != MutationInconclusive || !strings.Contains(m.Error, c.why) || strings.Contains(MutationText(m), "测试有效") {
			t.Fatalf("%s: %+v", c.id, m)
		}
		r.noLeftover(t, c.id)
	}
	if m := MutationView(mustRead(t, "deps")); m.Baseline == nil || m.Baseline.ExitCode == nil || *m.Baseline.ExitCode != 1 {
		t.Fatalf("baseline not recorded: %+v", m.Baseline)
	}
}

// What the dialog showed must still hold when the user confirms: the
// command, the branch's commit, an ended task, no run in progress. The
// greyed-out reasons say why it cannot run at all.
// Mutations: drop the commit or the command comparison → red.
func TestStartTaskMutationRefusesAChangedTask(t *testing.T) {
	if isolate(t) {
		return
	}
	r := newMutationRepo(t)
	r.task(t, "mut", "sh tests/check.sh")
	offer := OfferMutation(mustRead(t, "mut"))
	refused := func(why, command, commit string) {
		t.Helper()
		if _, err := StartTaskMutation("mut", command, commit, r.runner); !errors.Is(err, ErrMutationRefused) {
			t.Fatalf("%s: %v", why, err)
		}
		if m := mustRead(t, "mut").Mutation; m != nil {
			t.Fatalf("%s: recorded %+v", why, m)
		}
	}
	refused("another command", "true", offer.Commit)
	real, _ := filepath.EvalSymlinks(r.wt)
	gitFixture(t, real, "commit", "-q", "--allow-empty", "-m", "later")
	refused("the branch moved after the dialog opened", offer.Command, offer.Commit)
	offer = OfferMutation(mustRead(t, "mut"))
	for name, edit := range map[string]func(*TaskMeta){
		"continued": func(m *TaskMeta) { m.Status, m.Finished = TaskRunning, nil },
		"in progress": func(m *TaskMeta) {
			m.Mutation = &TaskMutation{State: MutationRunning, RunnerPID: os.Getpid(), RunnerStart: ProcessStart(os.Getpid())}
		},
	} {
		before := mustRead(t, "mut")
		if _, err := updateTask("mut", func(m *TaskMeta) bool { edit(m); return true }); err != nil {
			t.Fatal(err)
		}
		if _, err := StartTaskMutation("mut", offer.Command, offer.Commit, r.runner); !errors.Is(err, ErrMutationRefused) {
			t.Fatalf("%s: %v", name, err)
		}
		writeTaskFixture(t, before, "p")
	}
	for want, edit := range map[string]func(*TaskMeta){
		"没有 check": func(m *TaskMeta) { m.CheckSpec = &TaskCheckSpec{Source: CheckSourceOff} },
		"没有 base":  func(m *TaskMeta) { m.Worktree = nil },
	} {
		m := mustRead(t, "mut")
		edit(&m)
		if why := MutationUnavailable(m); !strings.Contains(why, want) {
			t.Errorf("%s: %q", want, why)
		}
	}
}

// With slots.heavy defined the run waits for a place (FT20-04) and says so,
// then holds it while it runs.
// Mutation: skip acquireMutationSlot → red.
func TestTaskMutationTakesTheHeavySlot(t *testing.T) {
	if isolate(t) {
		return
	}
	r := newMutationRepo(t)
	config := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom", "config.json")
	if err := os.WriteFile(config, []byte(strings.TrimSuffix(taskTestConfig, "}")+`,"slots":{"heavy":{"max":1}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	other, err := slots.Acquire(context.Background(), slots.Request{Name: MutationSlot, Command: []string{"other"}})
	if err != nil {
		t.Fatal(err)
	}
	gate := r.seen + ".gate"
	r.task(t, "mut", `while [ ! -e "$MUTATION_SEEN.gate" ]; do sleep 0.05; done; grep -q fixed 'impl/v?.txt'`)
	offer := OfferMutation(mustRead(t, "mut"))
	if _, err := StartTaskMutation("mut", offer.Command, offer.Commit, r.runner); err != nil {
		t.Fatal(err)
	}
	awaitTaskCondition(t, func() bool { m := mustRead(t, "mut").Mutation; return m.QueueMessage != "" })
	if m := mustRead(t, "mut").Mutation; m.Started != nil || !strings.Contains(MutationText(m), "等重活名额 heavy") {
		t.Fatalf("started while the slot was taken: %+v", m)
	}
	other.Release()
	awaitTaskCondition(t, func() bool { m := mustRead(t, "mut").Mutation; return m.Started != nil })
	held := func() bool {
		st, err := slots.List()
		return err == nil && len(st) == 1 && len(st[0].Holders) == 1 && strings.Join(st[0].Holders[0].Command, " ") == "argo task _mutate mut"
	}
	awaitTaskCondition(t, held) // while its check runs
	if err := os.WriteFile(gate, nil, 0600); err != nil {
		t.Fatal(err)
	}
	var m *TaskMutation
	awaitTaskCondition(t, func() bool { m = MutationView(mustRead(t, "mut")); return m.State != MutationRunning })
	if m.State != MutationRed || m.Slot != MutationSlot || m.SlotNote != "" {
		t.Fatalf("result: %+v", m)
	}
}

func TestTaskMutationTestOnlyDiffExitsEarlyWithoutCheckout(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("LOOM_TASK_TEST_RUNNER", "1")
	t.Setenv("TASK_TEST_EXECUTABLE", binary)
	// Inject a worktree-stage fault: if checkoutMutationTree were reached on a
	// test-only diff, this would fail with "injected failure at worktree" instead
	// of returning the test-only error early.
	t.Setenv("LOOM_TASK_TEST_MUTATION_FAULT", "worktree")

	repo := newGitRepo(t)
	base := gitFixture(t, repo, "rev-parse", "HEAD")
	wt := filepath.Join(t.TempDir(), "wt")
	gitFixture(t, repo, "worktree", "add", "-q", "-b", "feat-tests-only", wt)
	if err := os.MkdirAll(filepath.Join(wt, "tests"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt, "tests", "only_test.sh"), []byte("true\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt, "foo_test.go"), []byte("package x\n"), 0600); err != nil {
		t.Fatal(err)
	}
	gitFixture(t, wt, "add", "-A")
	gitFixture(t, wt, "commit", "-qm", "tests only")

	runner := taskTestScript(t, filepath.Join(dir, "runner"), `exec "$TASK_TEST_EXECUTABLE" -test.run='^TestTaskRunnerProcess$' -- "$@"`)
	done := time.Now()
	writeTaskFixture(t, TaskMeta{
		ID: "testonly", CLI: "dscc", Engine: "claude", Workdir: wt, Status: TaskDone, Created: done, Finished: &done, Outcome: OutcomeReportedDone,
		CheckSpec: &TaskCheckSpec{Command: "true", Source: CheckSourceTask},
		Worktree:  &TaskWorktree{Repo: repo, Branch: "feat-tests-only", Base: "master", BaseCommit: base, Path: wt},
	}, "p")

	offer := OfferMutation(mustRead(t, "testonly"))
	if offer.Reason != "" {
		t.Fatalf("offer: %+v", offer)
	}
	if _, err := StartTaskMutation("testonly", offer.Command, offer.Commit, runner); err != nil {
		t.Fatal(err)
	}
	var m *TaskMutation
	awaitTaskCondition(t, func() bool { m = MutationView(mustRead(t, "testonly")); return m.State != MutationRunning })
	if m.State != MutationError || !strings.Contains(m.Error, "只改了测试文件") {
		t.Fatalf("expected test-only early exit without checkout, got %+v", m)
	}
	if m.RevertedTotal != 0 || len(m.Tests) != 2 {
		t.Fatalf("expected 0 reverted and 2 test files, got reverted=%d tests=%v", m.RevertedTotal, m.Tests)
	}
	tree, _ := TaskFile("testonly", "mutation-tree")
	if _, statErr := os.Lstat(tree); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("mutation-tree should never have been created: %v", statErr)
	}
	if list := gitFixture(t, repo, "worktree", "list", "--porcelain"); strings.Contains(list, "mutation-tree") {
		t.Fatalf("git should not list mutation-tree:\n%s", list)
	}
}

func TestTaskMutationRemoveMutationTreeFastPathAndFallback(t *testing.T) {
	t.Parallel()
	repo := newGitRepo(t)
	base := gitFixture(t, repo, "rev-parse", "HEAD")

	// Fast path: git worktree remove succeeds and deletes the directory.
	tree1 := filepath.Join(t.TempDir(), "mutation-tree-fast")
	gitFixture(t, repo, "worktree", "add", "-q", "--detach", tree1, base)
	if err := removeMutationTree(repo, tree1); err != nil {
		t.Fatalf("fast path removeMutationTree: %v", err)
	}
	if _, err := os.Lstat(tree1); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("tree1 still exists: %v", err)
	}
	if list := gitFixture(t, repo, "worktree", "list", "--porcelain"); strings.Contains(list, "mutation-tree-fast") {
		t.Fatalf("tree1 still listed by git:\n%s", list)
	}

	// Fallback path: tree directory already deleted externally, leaving stale admin
	// record; removeMutationTree must drop only tree2's record and keep user's stale one.
	userStale := filepath.Join(t.TempDir(), "user-stale")
	gitFixture(t, repo, "worktree", "add", "-q", "--detach", userStale, base)
	if err := os.RemoveAll(userStale); err != nil {
		t.Fatal(err)
	}
	tree2 := filepath.Join(t.TempDir(), "mutation-tree-fallback")
	gitFixture(t, repo, "worktree", "add", "-q", "--detach", tree2, base)
	if err := os.RemoveAll(tree2); err != nil {
		t.Fatal(err)
	}
	if err := removeMutationTree(repo, tree2); err != nil {
		t.Fatalf("fallback removeMutationTree: %v", err)
	}
	list := gitFixture(t, repo, "worktree", "list", "--porcelain")
	if strings.Contains(list, "mutation-tree-fallback") {
		t.Fatalf("tree2 stale record not cleaned:\n%s", list)
	}
	if !strings.Contains(list, "user-stale") {
		t.Fatalf("unrelated user stale worktree was pruned:\n%s", list)
	}
}

func TestTaskMutationOfferIgnoresSameNamedTag(t *testing.T) {
	if isolate(t) {
		return
	}
	r := newMutationRepo(t)
	// Same-named tag at base commit shadows refs/heads/feat for unqualified refs.
	gitFixture(t, r.repo, "tag", "feat", r.base)
	wantCommit := gitFixture(t, r.repo, "rev-parse", "refs/heads/feat")
	if wantCommit == r.base {
		t.Fatal("fixture branch did not advance beyond base")
	}
	r.task(t, "mut-tag", "sh tests/check.sh")
	offer := OfferMutation(mustRead(t, "mut-tag"))
	if offer.Reason != "" || offer.Commit != wantCommit {
		t.Fatalf("OfferMutation with same-named tag = %+v, want Commit=%s", offer, wantCommit)
	}
	if m := r.run(t, "mut-tag"); m.State != MutationRed || m.Commit != wantCommit {
		t.Fatalf("mutation run with same-named tag = %+v, want red on %s", m, wantCommit)
	}
	r.noLeftover(t, "mut-tag")
}

// Regression: removing a finished task's worktree while keeping its branch
// (e.g. via RemoveTaskWorktree or race loser cleanup via git worktree remove)
// must still allow StartTaskMutation and RunTaskMutation to complete from
// t.Worktree.Repo, including when the removed checkout was recorded through a
// symlinked ancestor directory (e.g. macOS /tmp vs /private/tmp).
func TestTaskMutationSucceedsAfterWorktreeRemoved(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Run("git-worktree-remove-race-loser", func(t *testing.T) {
		r := newMutationRepo(t)
		real, err := filepath.EvalSymlinks(r.wt)
		if err != nil {
			t.Fatal(err)
		}
		done := time.Now()
		writeTaskFixture(t, TaskMeta{
			ID: "mut-removed", CLI: "dscc", Engine: "claude", Workdir: real, Status: TaskDone, Created: done, Finished: &done, Outcome: OutcomeReportedDone,
			CheckSpec: &TaskCheckSpec{Command: "sh tests/check.sh", Source: CheckSourceTask},
			Worktree:  &TaskWorktree{Repo: r.repo, Branch: "feat", Base: "master", BaseCommit: r.base, Path: real},
		}, "p")
		gitFixture(t, r.repo, "worktree", "remove", "--force", real)
		if _, err := os.Stat(real); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("worktree still exists: %v", err)
		}
		wantCommit := gitFixture(t, r.repo, "rev-parse", "refs/heads/feat")
		offer := OfferMutation(mustRead(t, "mut-removed"))
		if offer.Reason != "" || offer.Commit != wantCommit {
			t.Fatalf("OfferMutation after worktree removal = %+v, want Commit=%s", offer, wantCommit)
		}
		if _, err := StartTaskMutation("mut-removed", offer.Command, offer.Commit, r.runner); err != nil {
			t.Fatalf("StartTaskMutation after worktree removal: %v", err)
		}
		var m *TaskMutation
		awaitTaskCondition(t, func() bool { m = MutationView(mustRead(t, "mut-removed")); return m.State != MutationRunning })
		if m.State != MutationRed || m.ExitCode == nil || *m.ExitCode != 1 || m.RevertedTotal != 4 || len(m.Tests) != 2 {
			t.Fatalf("mutation after worktree removal = %+v, want red", m)
		}
		r.noLeftover(t, "mut-removed")
	})

	t.Run("remove-task-worktree-symlinked-parent", func(t *testing.T) {
		r := newMutationRepo(t)
		// Create a second worktree under a real parent directory with a symlinked
		// ancestor alias (modeling macOS /tmp -> /private/tmp), with t.Worktree.Path
		// recorded through the symlinked parent and t.Workdir recorded resolved
		// in a subdirectory.
		realParent := t.TempDir()
		if resolved, err := filepath.EvalSymlinks(realParent); err == nil {
			realParent = resolved
		}
		linkParent := filepath.Join(t.TempDir(), "parent-link")
		if err := os.Symlink(realParent, linkParent); err != nil {
			t.Fatal(err)
		}
		wtReal := filepath.Join(realParent, "wt-sym")
		wtViaLink := filepath.Join(linkParent, "wt-sym")
		gitFixture(t, r.repo, "worktree", "add", "-q", "-b", "feat-sym", wtReal, "refs/heads/feat")
		// Merge feat-sym into master so RemoveTaskWorktree accepts it while keeping
		// BaseCommit at r.base (the pre-fix commit).
		gitFixture(t, r.repo, "merge", "--ff-only", "-q", "refs/heads/feat-sym")
		done := time.Now()
		writeTaskFixture(t, TaskMeta{
			ID: "mut-sym-removed", CLI: "dscc", Engine: "claude",
			Workdir: filepath.Join(wtReal, "tests"), Status: TaskDone, Created: done, Finished: &done, Outcome: OutcomeReportedDone,
			CheckSpec: &TaskCheckSpec{Command: "cd .. && sh tests/check.sh", Source: CheckSourceTask},
			Worktree:  &TaskWorktree{Repo: r.repo, Branch: "feat-sym", Base: "master", BaseCommit: r.base, Path: wtViaLink},
		}, "p")
		if _, err := RemoveTaskWorktree("mut-sym-removed", RemoveOptions{Force: true, IgnoreProtection: true}); err != nil {
			t.Fatalf("RemoveTaskWorktree: %v", err)
		}
		if _, err := os.Stat(wtReal); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("worktree still exists after RemoveTaskWorktree: %v", err)
		}
		wantCommit := gitFixture(t, r.repo, "rev-parse", "refs/heads/feat-sym")
		offer := OfferMutation(mustRead(t, "mut-sym-removed"))
		if offer.Reason != "" || offer.Commit != wantCommit {
			t.Fatalf("OfferMutation after RemoveTaskWorktree = %+v, want Commit=%s", offer, wantCommit)
		}
		if _, err := StartTaskMutation("mut-sym-removed", offer.Command, offer.Commit, r.runner); err != nil {
			t.Fatalf("StartTaskMutation after RemoveTaskWorktree: %v", err)
		}
		var m *TaskMutation
		awaitTaskCondition(t, func() bool { m = MutationView(mustRead(t, "mut-sym-removed")); return m.State != MutationRunning })
		if m.State != MutationRed || m.ExitCode == nil || *m.ExitCode != 1 || m.RevertedTotal != 4 || len(m.Tests) != 2 {
			t.Fatalf("mutation after RemoveTaskWorktree = %+v, want red", m)
		}
		r.noLeftover(t, "mut-sym-removed")
	})
}

func TestTaskMutationAdoptedUsesLiveMergeBaseAfterRebase(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("LOOM_TASK_TEST_RUNNER", "1")
	t.Setenv("TASK_TEST_EXECUTABLE", binary)
	runner := taskTestScript(t, filepath.Join(dir, "runner"), `exec "$TASK_TEST_EXECUTABLE" -test.run='^TestTaskRunnerProcess$' -- "$@"`)

	write := func(root, name, body string) {
		t.Helper()
		p := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil || os.WriteFile(p, []byte(body), 0600) != nil {
			t.Fatal(name, err)
		}
	}

	// C1: initial master commit when adopted worktree was originally created.
	repo := newGitRepo(t)
	write(repo, "base_helper.txt", "v1\n")
	write(repo, "fix.txt", "bug\n")
	gitFixture(t, repo, "add", "-A")
	gitFixture(t, repo, "commit", "-qm", "c1")
	c1 := gitFixture(t, repo, "rev-parse", "HEAD")

	wt := filepath.Join(t.TempDir(), "adopted-wt")
	gitFixture(t, repo, "worktree", "add", "-q", "-b", "feat-adopted", wt)

	// C2: master advances with an unrelated required non-test helper change.
	write(repo, "base_helper.txt", "v2\n")
	gitFixture(t, repo, "add", "base_helper.txt")
	gitFixture(t, repo, "commit", "-qm", "c2-base-helper")
	c2 := gitFixture(t, repo, "rev-parse", "HEAD")

	// Rebase adopted feat-adopted onto C2, adding a fix and a false-green test
	// that checks base_helper.txt (from C2) rather than fix.txt.
	gitFixture(t, wt, "rebase", "master")
	write(wt, "fix.txt", "fixed\n")
	write(wt, "tests/check.sh", "grep -q '^v2$' base_helper.txt\n")
	gitFixture(t, wt, "add", "-A")
	gitFixture(t, wt, "commit", "-qm", "fix-after-rebase")
	head := gitFixture(t, wt, "rev-parse", "HEAD")

	// Also create a same-named tag "master" at C1 to prove resolveBaseRef
	// prefers refs/heads/master (C2) over the shadowing tag.
	gitFixture(t, repo, "tag", "master", c1)

	done := time.Now()
	writeTaskFixture(t, TaskMeta{
		ID: "mut-adopted", CLI: "dscc", Engine: "claude", Workdir: wt, Status: TaskDone, Created: done, Finished: &done, Outcome: OutcomeReportedDone,
		CheckSpec: &TaskCheckSpec{Command: "sh tests/check.sh", Source: CheckSourceTask},
		Worktree:  &TaskWorktree{Repo: repo, Branch: "feat-adopted", Base: "master", BaseCommit: c1, Path: wt, Adopted: true},
	}, "p")

	offer := OfferMutation(mustRead(t, "mut-adopted"))
	if offer.Reason != "" || offer.Base != c2 || offer.Commit != head {
		t.Fatalf("OfferMutation for rebased adopted worktree = %+v, want Base=%s Commit=%s", offer, c2, head)
	}
	if _, err := StartTaskMutation("mut-adopted", offer.Command, offer.Commit, runner); err != nil {
		t.Fatalf("StartTaskMutation: %v", err)
	}
	var m *TaskMutation
	awaitTaskCondition(t, func() bool { m = MutationView(mustRead(t, "mut-adopted")); return m.State != MutationRunning })
	// Reverting only fix.txt (not C2's base_helper.txt) must detect the false green.
	if m.State != MutationGreen || m.Base != c2 || m.RevertedTotal != 1 || len(m.Reverted) != 1 || m.Reverted[0] != "fix.txt" {
		t.Fatalf("adopted rebased mutation = %+v, want MutationGreen reverting only fix.txt against %s", m, c2)
	}

	// Empty BaseCommit on an Adopted task with Base != "" is allowed in-memory
	// by MutationUnavailable (no git subprocesses) and resolved in OfferMutation.
	noBaseCommit := TaskMeta{
		ID: "mut-adopted-empty-bc", Status: TaskDone, Finished: &done,
		CheckSpec: &TaskCheckSpec{Command: "true", Source: CheckSourceTask},
		Worktree:  &TaskWorktree{Repo: "/nonexistent/repo", Path: "/nonexistent/wt", Branch: "feat", Base: "master", Adopted: true},
	}
	if why := MutationUnavailable(noBaseCommit); why != "" {
		t.Fatalf("MutationUnavailable rejected Adopted with empty BaseCommit: %q", why)
	}
	noBaseNonAdopted := noBaseCommit
	noBaseNonAdopted.Worktree = &TaskWorktree{Repo: repo, Path: wt, Branch: "feat-adopted", Base: "master", Adopted: false}
	if why := MutationUnavailable(noBaseNonAdopted); !strings.Contains(why, "没有 base") {
		t.Fatalf("MutationUnavailable for non-adopted empty BaseCommit = %q", why)
	}

	// Non-adopted worktree with BaseCommit: c1 stays strictly pinned to c1.
	writeTaskFixture(t, TaskMeta{
		ID: "mut-pinned", CLI: "dscc", Engine: "claude", Workdir: wt, Status: TaskDone, Created: done, Finished: &done, Outcome: OutcomeReportedDone,
		CheckSpec: &TaskCheckSpec{Command: "sh tests/check.sh", Source: CheckSourceTask},
		Worktree:  &TaskWorktree{Repo: repo, Branch: "feat-adopted", Base: "master", BaseCommit: c1, Path: wt, Adopted: false},
	}, "p")
	pinnedOffer := OfferMutation(mustRead(t, "mut-pinned"))
	if pinnedOffer.Reason != "" || pinnedOffer.Base != c1 {
		t.Fatalf("non-adopted worktree must stay pinned to BaseCommit %s, got %+v", c1, pinnedOffer)
	}

	// Adopted worktree with detached-HEAD main repo (Base: "HEAD") resolves HEAD in w.Repo (C2), not w.Path.
	gitFixture(t, repo, "checkout", "-q", "--detach", c2)
	writeTaskFixture(t, TaskMeta{
		ID: "mut-adopted-detached", CLI: "dscc", Engine: "claude", Workdir: wt, Status: TaskDone, Created: done, Finished: &done, Outcome: OutcomeReportedDone,
		CheckSpec: &TaskCheckSpec{Command: "sh tests/check.sh", Source: CheckSourceTask},
		Worktree:  &TaskWorktree{Repo: repo, Branch: "feat-adopted", Base: "HEAD", BaseCommit: c1, Path: wt, Adopted: true},
	}, "p")
	detachedOffer := OfferMutation(mustRead(t, "mut-adopted-detached"))
	if detachedOffer.Reason != "" || detachedOffer.Base != c2 {
		t.Fatalf("adopted detached-HEAD offer = %+v, want Base=%s", detachedOffer, c2)
	}

	// Deleted base ref falls back to recorded BaseCommit when valid, and refuses
	// before spawning a runner if neither live base nor BaseCommit resolves.
	writeTaskFixture(t, TaskMeta{
		ID: "mut-adopted-fallback", CLI: "dscc", Engine: "claude", Workdir: wt, Status: TaskDone, Created: done, Finished: &done, Outcome: OutcomeReportedDone,
		CheckSpec: &TaskCheckSpec{Command: "sh tests/check.sh", Source: CheckSourceTask},
		Worktree:  &TaskWorktree{Repo: repo, Branch: "feat-adopted", Base: "deleted-base-branch", BaseCommit: c1, Path: wt, Adopted: true},
	}, "p")
	fbOffer := OfferMutation(mustRead(t, "mut-adopted-fallback"))
	if fbOffer.Reason != "" || fbOffer.Base != c1 {
		t.Fatalf("deleted base ref fallback offer = %+v, want Base=%s", fbOffer, c1)
	}
	writeTaskFixture(t, TaskMeta{
		ID: "mut-adopted-unresolvable", CLI: "dscc", Engine: "claude", Workdir: wt, Status: TaskDone, Created: done, Finished: &done, Outcome: OutcomeReportedDone,
		CheckSpec: &TaskCheckSpec{Command: "sh tests/check.sh", Source: CheckSourceTask},
		Worktree:  &TaskWorktree{Repo: repo, Branch: "feat-adopted", Base: "deleted-base-branch", BaseCommit: "", Path: wt, Adopted: true},
	}, "p")
	unresOffer := OfferMutation(mustRead(t, "mut-adopted-unresolvable"))
	if unresOffer.Reason == "" {
		t.Fatalf("expected unresolvable adopted base to produce OfferMutation Reason, got %+v", unresOffer)
	}
	if _, err := StartTaskMutation("mut-adopted-unresolvable", "sh tests/check.sh", head, runner); !errors.Is(err, ErrMutationRefused) {
		t.Fatalf("expected ErrMutationRefused for unresolvable adopted base, got %v", err)
	}
	if mustRead(t, "mut-adopted-unresolvable").Mutation != nil {
		t.Fatal("StartTaskMutation spawned/recorded mutation despite unresolvable base")
	}
}
