package providers

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"loom/internal/testisolate"
	"loom/internal/worktreesetup"
)

func TestRemoveTaskWorktreeArchiveHookDoesNotHoldQueueLockAndRechecksParentDirTask(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	t.Setenv("SHELL", "/bin/sh")
	for _, kv := range [][2]string{
		{"GIT_AUTHOR_NAME", "t"}, {"GIT_AUTHOR_EMAIL", "t@example.invalid"},
		{"GIT_COMMITTER_NAME", "t"}, {"GIT_COMMITTER_EMAIL", "t@example.invalid"},
	} {
		t.Setenv(kv[0], kv[1])
	}
	repo := newGitRepo(t)
	// Put worktree root inside a non-git parent directory P so a plain task
	// launched with Workdir: P hashes to a different WorktreeMutationLockKey
	// than repo/.git, proving withQueueLock serializes post-archive removal.
	parentDir := filepath.Join(t.TempDir(), "non-git-parent")
	if err := os.MkdirAll(parentDir, 0700); err != nil {
		t.Fatal(err)
	}
	plan, err := planTaskWorktree(repo, "feat/arch-race", "HEAD", parentDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := createTaskWorktree(plan); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(plan.Path, "f.txt"), []byte("a\n"), 0600); err != nil {
		t.Fatal(err)
	}
	gitFixture(t, plan.Path, "add", "f.txt")
	gitFixture(t, plan.Path, "commit", "-qm", "work")
	gitFixture(t, repo, "merge", "--no-ff", "-qm", "merge", plan.Branch)

	now := time.Now().UTC()
	meta := TaskMeta{
		ID: "wt-arch", CLI: "claude", Engine: "claude", Autonomy: AutonomyFull,
		Workdir: plan.Path, WriteRoot: plan.Path, Worktree: plan,
		Status: TaskDone, Created: now, Finished: &now,
	}
	writeTaskFixture(t, meta, "do work")

	archiveEntered := filepath.Join(dir, "archive-entered")
	archiveGate := testisolate.NewGate(t)
	archiveCmd := `: > "` + archiveEntered + `"; ` + archiveGate.Command()
	if _, err := worktreesetup.SaveConfig(repo, worktreesetup.Config{Archive: archiveCmd}); err != nil {
		t.Fatal(err)
	}

	cliGate := testisolate.NewGate(t)
	taskTestScript(t, filepath.Join(dir, "claude"), cliGate.Command()+` || exit $?`)
	runner := testRunner(t, dir)

	removeErr := make(chan error, 1)
	go func() {
		_, err := RemoveTaskWorktree(meta.ID, RemoveOptions{})
		removeErr <- err
	}()
	t.Cleanup(func() {
		archiveGate.Release()
		cliGate.Release()
	})

	awaitTaskCondition(t, func() bool {
		_, err := os.Stat(archiveEntered)
		return err == nil
	})

	// 1) Archive hook must NOT hold global withQueueLock: an unrelated task
	// starts immediately while BeforeRemove is paused.
	unrelatedDir := t.TempDir()
	unrelated, err := StartTaskSpec(TaskSpec{
		CLI: "claude", Autonomy: AutonomyReadonly, Workdir: unrelatedDir, Prompt: "unrelated",
	}, runner)
	if err != nil {
		t.Fatalf("unrelated task blocked or failed during archive hook: %v", err)
	}
	t.Cleanup(func() {
		_ = StopTask(unrelated.ID)
		_, _ = WaitTasks([]string{unrelated.ID}, 10*time.Second)
	})

	// 2) A plain writer task started in non-git parentDir (containing plan.Path)
	// during the archive window must be observed by the post-archive recheck under
	// withQueueLock and prevent RemoveTaskWorktree from deleting plan.Path.
	parentTask, err := StartTaskSpec(TaskSpec{
		CLI: "claude", Autonomy: AutonomyFull, Workdir: parentDir, Prompt: "parent writer",
	}, runner)
	if err != nil {
		t.Fatalf("plain parent-dir task failed during archive hook: %v", err)
	}
	t.Cleanup(func() {
		_ = StopTask(parentTask.ID)
		_, _ = WaitTasks([]string{parentTask.ID}, 10*time.Second)
	})

	archiveGate.Release()
	err = <-removeErr
	if err == nil || !strings.Contains(err.Error(), parentTask.ID) {
		t.Fatalf("RemoveTaskWorktree did not refuse after parent-dir task launched during archive: %v", err)
	}
	if _, statErr := os.Stat(plan.Path); statErr != nil {
		t.Fatalf("worktree directory was deleted despite active parent-dir task: %v", statErr)
	}
	if got := mustRead(t, meta.ID); got.Worktree.RemovedAt != nil {
		t.Fatalf("task recorded RemovedAt despite refused removal: %+v", got.Worktree)
	}
	cliGate.Release()
}

func TestPlainTaskLaunchWaitsForWorktreeLockAndDeduplicatesMultiRepoKeys(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	for _, kv := range [][2]string{
		{"GIT_AUTHOR_NAME", "t"}, {"GIT_AUTHOR_EMAIL", "t@example.invalid"},
		{"GIT_COMMITTER_NAME", "t"}, {"GIT_COMMITTER_EMAIL", "t@example.invalid"},
	} {
		t.Setenv(kv[0], kv[1])
	}
	taskTestScript(t, filepath.Join(dir, "claude"), `exit 0`)
	runner := testRunner(t, dir)

	// 1) Plain StartTaskSpec (-w W and --add-dir W) waits behind LockWorktreeMutation
	// and fails cleanly without persisting a task if W was removed before it acquires the lock.
	t.Run("plain-launch-waits-and-fails-if-worktree-removed", func(t *testing.T) {
		repo := newGitRepo(t)
		wtRoot := filepath.Join(t.TempDir(), "wt-root")
		plan, err := planTaskWorktree(repo, "feat/plain-wait", "HEAD", wtRoot)
		if err != nil {
			t.Fatal(err)
		}
		if err := createTaskWorktree(plan); err != nil {
			t.Fatal(err)
		}
		otherDir := t.TempDir()

		unlock, err := LockWorktreeMutation(repo)
		if err != nil {
			t.Fatal(err)
		}
		type res struct {
			meta TaskMeta
			err  error
		}
		wdDone := make(chan res, 1)
		addDone := make(chan res, 1)
		go func() {
			m, err := StartTaskSpec(TaskSpec{CLI: "claude", Autonomy: AutonomyFull, Workdir: plan.Path, Prompt: "wd"}, runner)
			wdDone <- res{m, err}
		}()
		go func() {
			m, err := StartTaskSpec(TaskSpec{CLI: "claude", Autonomy: AutonomyFull, Workdir: otherDir, AddDirs: []string{plan.Path}, Prompt: "add"}, runner)
			addDone <- res{m, err}
		}()
		select {
		case got := <-wdDone:
			unlock()
			t.Fatalf("plain -w StartTaskSpec bypassed LockWorktreeMutation: %+v %v", got.meta, got.err)
		case got := <-addDone:
			unlock()
			t.Fatalf("plain --add-dir StartTaskSpec bypassed LockWorktreeMutation: %+v %v", got.meta, got.err)
		case <-time.After(200 * time.Millisecond):
		}

		// Delete the worktree while holding LockWorktreeMutation, then release.
		gitFixture(t, repo, "worktree", "remove", "--force", plan.Path)
		unlock()

		rWD := <-wdDone
		rAdd := <-addDone
		if rWD.err == nil || rWD.meta.ID != "" {
			t.Fatalf("plain -w StartTaskSpec after worktree removal = (%+v, %v), want error with no task persisted", rWD.meta, rWD.err)
		}
		if rAdd.err == nil || rAdd.meta.ID != "" {
			t.Fatalf("plain --add-dir StartTaskSpec after worktree removal = (%+v, %v), want error with no task persisted", rAdd.meta, rAdd.err)
		}
		if tasks, err := ListTasks(); err != nil || len(tasks) != 0 {
			t.Fatalf("failed launches leaked task records: tasks=%+v err=%v", tasks, err)
		}
	})

	// 2) Same-repo --add-dir deduplication (no flock self-deadlock) and
	// cross-repo sorted locking (no AB-BA deadlock).
	t.Run("same-repo-dedup-and-sorted-multi-repo-locks", func(t *testing.T) {
		repoA := newGitRepo(t)
		repoB := newGitRepo(t)
		wtA, err := planTaskWorktree(repoA, "feat/sub-a", "HEAD", filepath.Join(t.TempDir(), "wtA"))
		if err != nil {
			t.Fatal(err)
		}
		if err := createTaskWorktree(wtA); err != nil {
			t.Fatal(err)
		}
		// Start readonly tasks concurrently with crossed repoA/repoB order and same-repo duplicate key (repoA + wtA).
		var wg sync.WaitGroup
		errs := make([]error, 2)
		ids := make([]string, 2)
		start := make(chan struct{})
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			m, err := StartTaskSpec(TaskSpec{
				CLI: "claude", Autonomy: AutonomyReadonly, Workdir: repoA,
				AddDirs: []string{wtA.Path, repoB}, Prompt: "a+b",
			}, runner)
			ids[0], errs[0] = m.ID, err
		}()
		go func() {
			defer wg.Done()
			<-start
			m, err := StartTaskSpec(TaskSpec{
				CLI: "claude", Autonomy: AutonomyReadonly, Workdir: repoB,
				AddDirs: []string{repoA, wtA.Path}, Prompt: "b+a",
			}, runner)
			ids[1], errs[1] = m.ID, err
		}()
		close(start)
		wg.Wait()
		for i, err := range errs {
			if err != nil {
				t.Fatalf("multi-repo task %d failed: %v", i, err)
			}
			_, _ = WaitTasks([]string{ids[i]}, 10*time.Second)
		}
	})
}

func TestMergeTaskAndPickRaceIntoRespectQueueLock(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Run("merge-task-waits-for-queue-lock-and-sees-parent-dir-writer", func(t *testing.T) {
		taskTestEnvironment(t)
		for _, kv := range [][2]string{
			{"GIT_AUTHOR_NAME", "t"}, {"GIT_AUTHOR_EMAIL", "t@example.invalid"},
			{"GIT_COMMITTER_NAME", "t"}, {"GIT_COMMITTER_EMAIL", "t@example.invalid"},
		} {
			t.Setenv(kv[0], kv[1])
		}
		repo := newGitRepo(t)
		parentOfInteg := filepath.Join(t.TempDir(), "non-git-parent")
		if err := os.MkdirAll(parentOfInteg, 0700); err != nil {
			t.Fatal(err)
		}
		integ := filepath.Join(parentOfInteg, "integ")
		gitFixture(t, repo, "worktree", "add", "-q", "-b", "integ", integ, "HEAD")

		plan, err := planTaskWorktree(repo, "feat/mq", "integ", filepath.Join(t.TempDir(), "wt-mq"))
		if err != nil {
			t.Fatal(err)
		}
		if err := createTaskWorktree(plan); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(plan.Path, "mq.txt"), []byte("mq\n"), 0600); err != nil {
			t.Fatal(err)
		}
		gitFixture(t, plan.Path, "add", "mq.txt")
		gitFixture(t, plan.Path, "commit", "-qm", "mq change")

		now := time.Now().UTC()
		writeTaskFixture(t, TaskMeta{
			ID: "mq1", CLI: "claude", Engine: "claude", Autonomy: AutonomyFull,
			Workdir: plan.Path, WriteRoot: plan.Path, Worktree: plan,
			Status: TaskDone, Created: now, Finished: &now,
		}, "mq")

		beforeHead := gitFixture(t, integ, "rev-parse", "HEAD")
		sleeper := startTaskTestProcess(t, exec.Command("sleep", "60"))

		type mergeRes struct {
			res TaskMergeResult
			err error
		}
		done := make(chan mergeRes, 1)
		if err := withQueueLock(func() error {
			go func() {
				res, err := MergeTask("mq1", integ)
				done <- mergeRes{res, err}
			}()
			select {
			case got := <-done:
				t.Fatalf("MergeTask bypassed withQueueLock: %+v %v", got.res, got.err)
			case <-time.After(200 * time.Millisecond):
			}
			// Publish a plain writer task in non-git parentOfInteg under withQueueLock.
			writeTaskFixture(t, TaskMeta{
				ID: "plain-parent-writer", CLI: "claude", Engine: "claude", Autonomy: AutonomyFull,
				Workdir: parentOfInteg, WriteRoot: parentOfInteg, Status: TaskRunning,
				PID: sleeper.cmd.Process.Pid, ProcessStart: ProcessStart(sleeper.cmd.Process.Pid),
				Created: time.Now().UTC(),
			}, "plain writer")
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		got := <-done
		var re *RaceError
		if got.err == nil || !errors.As(got.err, &re) || re.Kind != "conflict" || !strings.Contains(got.err.Error(), "plain-parent-writer") {
			t.Fatalf("MergeTask did not refuse plain writer published under withQueueLock: %+v %v", got.res, got.err)
		}
		if head := gitFixture(t, integ, "rev-parse", "HEAD"); head != beforeHead {
			t.Fatalf("refused MergeTask moved integ HEAD: %s -> %s", beforeHead, head)
		}
	})

	t.Run("pick-race-merge-waits-for-queue-lock-and-sees-plain-writer", func(t *testing.T) {
		e := raceEnv(t)
		rec := e.fixtureRace(t, "qlock", "alpha", "beta")
		beforeHead := gitFixture(t, e.repo, "rev-parse", "HEAD")
		sleeper := startTaskTestProcess(t, exec.Command("sleep", "60"))

		type pickRes struct {
			res RacePickResult
			err error
		}
		done := make(chan pickRes, 1)
		if err := withQueueLock(func() error {
			go func() {
				res, err := PickRace(rec.ID, "beta", true, RemoveOptions{})
				done <- pickRes{res, err}
			}()
			select {
			case got := <-done:
				t.Fatalf("PickRace --merge bypassed withQueueLock: %+v %v", got.res, got.err)
			case <-time.After(200 * time.Millisecond):
			}
			// Publish a plain writer task in rec.Repo under withQueueLock.
			writeTaskFixture(t, TaskMeta{
				ID: "plain-repo-writer", CLI: "claude", Engine: "claude", Autonomy: AutonomyFull,
				Workdir: e.repo, WriteRoot: e.repo, Status: TaskRunning,
				PID: sleeper.cmd.Process.Pid, ProcessStart: ProcessStart(sleeper.cmd.Process.Pid),
				Created: time.Now().UTC(),
			}, "plain writer")
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		got := <-done
		var re *RaceError
		if got.err == nil || !errors.As(got.err, &re) || re.Kind != "conflict" || !strings.Contains(got.err.Error(), "plain-repo-writer") {
			t.Fatalf("PickRace --merge did not refuse plain writer published under withQueueLock: %+v %v", got.res, got.err)
		}
		if head := gitFixture(t, e.repo, "rev-parse", "HEAD"); head != beforeHead {
			t.Fatalf("refused PickRace --merge moved repo HEAD: %s -> %s", beforeHead, head)
		}
	})

	t.Run("concurrent-merge-task-and-plain-writer-launch-serialize", func(t *testing.T) {
		dir := taskTestEnvironment(t)
		for _, kv := range [][2]string{
			{"GIT_AUTHOR_NAME", "t"}, {"GIT_AUTHOR_EMAIL", "t@example.invalid"},
			{"GIT_COMMITTER_NAME", "t"}, {"GIT_COMMITTER_EMAIL", "t@example.invalid"},
		} {
			t.Setenv(kv[0], kv[1])
		}
		repo := newGitRepo(t)
		integ := filepath.Join(t.TempDir(), "integ-conc")
		gitFixture(t, repo, "worktree", "add", "-q", "-b", "integ", integ, "HEAD")

		plan, err := planTaskWorktree(repo, "feat/conc-plain", "integ", filepath.Join(t.TempDir(), "wt-conc-plain"))
		if err != nil {
			t.Fatal(err)
		}
		if err := createTaskWorktree(plan); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(plan.Path, "merged.txt"), []byte("ok\n"), 0600); err != nil {
			t.Fatal(err)
		}
		gitFixture(t, plan.Path, "add", "merged.txt")
		gitFixture(t, plan.Path, "commit", "-qm", "merged change")

		now := time.Now().UTC()
		writeTaskFixture(t, TaskMeta{
			ID: "mconc", CLI: "claude", Engine: "claude", Autonomy: AutonomyFull,
			Workdir: plan.Path, WriteRoot: plan.Path, Worktree: plan,
			Status: TaskDone, Created: now, Finished: &now,
		}, "mconc")

		gate := testisolate.NewGate(t)
		t.Cleanup(gate.Release)
		// Plain writer executes a git status inside integ to ensure no .git/index.lock collision.
		taskTestScript(t, filepath.Join(dir, "claude"), `git status --porcelain >/dev/null && `+gate.Command())
		runner := testRunner(t, dir)

		start := make(chan struct{})
		var mergeErr, launchErr error
		var writerMeta TaskMeta
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			_, mergeErr = MergeTask("mconc", integ)
		}()
		go func() {
			defer wg.Done()
			<-start
			writerMeta, launchErr = StartTaskSpec(TaskSpec{
				CLI: "claude", Autonomy: AutonomyFull, Workdir: integ, Prompt: "plain writer",
			}, runner)
		}()
		close(start)
		wg.Wait()
		gate.Release()
		if writerMeta.ID != "" {
			_, _ = WaitTasks([]string{writerMeta.ID}, 10*time.Second)
		}
		if launchErr != nil {
			t.Fatalf("plain writer StartTaskSpec failed: %v", launchErr)
		}
		if mergeErr != nil {
			var re *RaceError
			if !errors.As(mergeErr, &re) || re.Kind != "conflict" {
				t.Fatalf("MergeTask failed with non-conflict error (possible git lock collision): %v", mergeErr)
			}
		}
		// Repository must be completely clean (no dangling MERGE_HEAD or index.lock).
		if _, err := os.Stat(filepath.Join(gitFixture(t, integ, "rev-parse", "--git-dir"), "MERGE_HEAD")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("dangling MERGE_HEAD left in integ: %v", err)
		}
	})
}
