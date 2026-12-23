package worktrees

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/providers"
	"loom/internal/gitx"
)

// writeWorktreesTask publishes one task record in the fixture's private
// state root; providers.ListTasks reads it exactly as it does in production.
func writeWorktreesTask(t *testing.T, meta providers.TaskMeta) {
	t.Helper()
	dir, err := providers.TasksDir()
	if err != nil {
		t.Fatal(err)
	}
	taskDir := filepath.Join(dir, meta.ID)
	if err := os.MkdirAll(taskDir, 0700); err != nil {
		t.Fatal(err)
	}
	doc := struct {
		Version int `json:"version"`
		providers.TaskMeta
	}{1, meta}
	b, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(taskDir, "meta.json"), b, 0600); err != nil {
		t.Fatal(err)
	}
}

func TestRemovalRechecksSetupAndStatusAfterArchive(t *testing.T) {
	t.Run("setup starts during archive", func(t *testing.T) {
		f := newFixture(t)
		path := f.add("late-setup")
		late := false
		f.setupBusy = func(string) (bool, error) { return late, nil }
		f.hook = func(context.Context, BeforeRemoveRequest) error { late = true; return nil }
		e := entryOf(t, f.listed(t), path)
		_, err := f.service().Remove(context.Background(), RemoveRequest{
			Project: f.project.ID, Path: path, Force: true, Fingerprint: e.Fingerprint,
		})
		if !errors.Is(err, ErrInitializing) {
			t.Fatalf("归档期间开始的初始化应保留工作树：%v", err)
		}
		if _, statErr := os.Stat(path); statErr != nil {
			t.Fatal("初始化期间工作树被删了")
		}
	})
	t.Run("setup state unknown", func(t *testing.T) {
		f := newFixture(t)
		path := f.add("late-setup-unknown")
		late := false
		f.setupBusy = func(string) (bool, error) {
			if late {
				return true, errors.New("初始化状态文件读不了")
			}
			return false, nil
		}
		f.hook = func(context.Context, BeforeRemoveRequest) error { late = true; return nil }
		e := entryOf(t, f.listed(t), path)
		_, err := f.service().Remove(context.Background(), RemoveRequest{
			Project: f.project.ID, Path: path, Force: true, Fingerprint: e.Fingerprint,
		})
		if !errors.Is(err, ErrSetupUnknown) {
			t.Fatalf("初始化状态未知应拒绝删除：%v", err)
		}
		if _, statErr := os.Stat(path); statErr != nil {
			t.Fatal("初始化状态未知时工作树被删了")
		}
	})
	t.Run("status read fails after archive", func(t *testing.T) {
		f := newFixture(t)
		path := f.add("late-status")
		late := false
		f.readStatus = func(ctx context.Context, p string, changed, ignored int) (gitx.WorkTreeStatus, error) {
			if late {
				return gitx.WorkTreeStatus{}, errors.New("git status 失败")
			}
			return gitx.ReadWorkTreeStatus(ctx, p, changed, ignored)
		}
		f.hook = func(context.Context, BeforeRemoveRequest) error { late = true; return nil }
		e := entryOf(t, f.listed(t), path)
		_, err := f.service().Remove(context.Background(), RemoveRequest{
			Project: f.project.ID, Path: path, Force: true, Fingerprint: e.Fingerprint,
		})
		if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "读取工作树状态失败") {
			t.Fatalf("归档后 Git 状态读失败应拒绝删除：%v", err)
		}
		if _, statErr := os.Stat(path); statErr != nil {
			t.Fatal("Git 状态读失败时工作树被删了")
		}
	})
}

func TestListTreatsQueuedOrRunningCheckAsInUse(t *testing.T) {
	f := newFixture(t)
	path := f.add("check-busy")
	writeWorktreesTask(t, providers.TaskMeta{
		ID: "t-check", Status: providers.TaskDone, Created: time.Now(),
		Worktree:  &providers.TaskWorktree{Path: path, Branch: "check-busy", Repo: f.repo, Base: "main"},
		Race:      &providers.TaskRace{ID: "r-check", Member: "alpha", Check: "true"},
		Check:     &providers.TaskCheck{State: "running", Command: "true", Started: time.Now()},
		RunnerPID: os.Getpid(), RunnerStart: providers.ProcessStart(os.Getpid()),
	})
	e := entryOf(t, f.listed(t), path)
	if !e.CheckBusy || !e.Running || e.Safe {
		t.Fatalf("任务已结束但复核在跑时仍算在用：%+v", e)
	}
	_, err := f.service().Remove(context.Background(), RemoveRequest{Project: f.project.ID, Path: path, Force: true, Fingerprint: e.Fingerprint})
	if !errors.Is(err, ErrRunning) || !strings.Contains(err.Error(), "复核") {
		t.Fatalf("复核期间删除应被拒绝：%v", err)
	}
	if _, statErr := os.Stat(path); statErr != nil {
		t.Fatal("复核期间工作树被删了")
	}
}

func TestScanOccupantsExcludesManagedTaskTrees(t *testing.T) {
	f := newFixture(t)
	queued := f.add("task-queued")
	runningCheck := f.add("task-check")
	done := f.add("task-done")
	pid, runner := os.Getpid(), os.Getppid()
	start, runnerStart := providers.ProcessStart(pid), providers.ProcessStart(runner)
	if start == "" || runnerStart == "" {
		t.Fatal("private test processes have no start identity")
	}
	var gotExclude []int
	f.occupants = func(_ context.Context, _ []string, exclude []int) (map[string][]Occupant, error) {
		gotExclude = append([]int(nil), exclude...)
		return nil, nil
	}
	writeWorktreesTask(t, providers.TaskMeta{
		ID: "t-queued", Status: providers.TaskQueued, Created: time.Now(),
		Worktree: &providers.TaskWorktree{Path: queued}, PID: pid, ProcessStart: start, RunnerPID: runner, RunnerStart: runnerStart,
	})
	writeWorktreesTask(t, providers.TaskMeta{
		ID: "t-check", Status: providers.TaskDone, Created: time.Now(),
		Worktree:  &providers.TaskWorktree{Path: runningCheck},
		Race:      &providers.TaskRace{ID: "r", Member: "alpha", Check: "true"},
		Check:     &providers.TaskCheck{State: "running", Command: "true", Started: time.Now()},
		RunnerPID: os.Getpid(), RunnerStart: providers.ProcessStart(os.Getpid()),
	})
	writeWorktreesTask(t, providers.TaskMeta{
		ID: "t-done", Status: providers.TaskDone, Created: time.Now(),
		Worktree: &providers.TaskWorktree{Path: done}, PID: 7003, RunnerPID: 7004,
	})
	f.listed(t)
	has := func(pid int) bool {
		for _, got := range gotExclude {
			if got == pid {
				return true
			}
		}
		return false
	}
	if !has(pid) || !has(runner) {
		t.Fatalf("排队中的 Argo 任务进程没有从外部占用里排除：%v", gotExclude)
	}
	if !has(os.Getpid()) {
		t.Fatalf("复核中的 Argo 任务进程没有从外部占用里排除：%v", gotExclude)
	}
	if has(7003) || has(7004) {
		t.Fatalf("已结束且无复核的任务进程被当成了 Argo 自己：%v", gotExclude)
	}
}

func TestScanOccupantsKeepsUnidentifiedTaskProcesses(t *testing.T) {
	for _, c := range []struct {
		name   string
		runner bool
		start  string
	}{
		{"worker without identity", false, ""},
		{"runner without identity", true, ""},
		{"reused worker pid", false, "old-start"},
		{"reused runner pid", true, "old-start"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			managed := f.add("managed")
			target := f.add("outside")
			pid := os.Getpid()
			meta := providers.TaskMeta{ID: "old-task", Status: providers.TaskQueued, Created: time.Now(),
				Worktree: &providers.TaskWorktree{Path: managed}}
			if c.runner {
				meta.RunnerPID, meta.RunnerStart = pid, c.start
			} else {
				meta.PID, meta.ProcessStart = pid, c.start
			}
			writeWorktreesTask(t, meta)
			f.occupants = func(_ context.Context, _ []string, exclude []int) (map[string][]Occupant, error) {
				for _, p := range exclude {
					if p == pid {
						return nil, nil
					}
				}
				return map[string][]Occupant{target: {{PID: pid, Command: "claude", Agent: true}}}, nil
			}
			e := entryOf(t, f.listed(t), target)
			if !e.Running || e.Safe || len(e.Occupants) != 1 || !e.Occupants[0].Agent {
				t.Fatalf("another root's unverified task pid hid an external Agent: %+v", e)
			}
			_, err := f.service().Remove(context.Background(), RemoveRequest{Project: f.project.ID, Path: target,
				Force: true, Fingerprint: e.Fingerprint, IgnoreOccupants: true})
			if !errors.Is(err, ErrRunning) {
				t.Fatalf("external Agent was not refused: %v", err)
			}
			if _, err := os.Stat(target); err != nil {
				t.Fatalf("occupied checkout was removed: %v", err)
			}
		})
	}
}

func TestListAndRemoveProtectWorkdirAddDirAndCheckTasks(t *testing.T) {
	now := time.Now().UTC()
	selfPID := os.Getpid()
	selfStart := providers.ProcessStart(selfPID)
	if selfStart == "" {
		t.Fatal("test process has no start identity")
	}

	t.Run("workdir-and-queued-tasks-block-remove-without-clearing-external", func(t *testing.T) {
		f := newFixture(t)
		wt := f.add("wt-workdir")
		writeWorktreesTask(t, providers.TaskMeta{
			ID: "t-workdir-run", Name: "WorkdirWriter", Status: providers.TaskRunning,
			Autonomy: providers.AutonomyShell, Workdir: wt, WriteRoot: wt,
			PID: selfPID, ProcessStart: selfStart, Created: now,
		})
		e := entryOf(t, f.listed(t), wt)
		if !e.Running || e.Safe || e.Adopted || !e.External {
			t.Fatalf("running -w task entry: %+v", e)
		}
		if _, err := f.service().Remove(context.Background(), RemoveRequest{Project: f.project.ID, Path: wt}); !errors.Is(err, ErrRunning) {
			t.Fatalf("Remove under running -w task: %v, want ErrRunning", err)
		}
		batch, err := f.service().RemoveSafe(context.Background(), f.project.ID, BatchOptions{
			Paths: []string{wt}, ExpectedHeads: map[string]string{wt: e.Head},
		})
		if err != nil || len(batch.Removed) != 0 || len(batch.Failed) != 1 {
			t.Fatalf("RemoveSafe under running -w task: %+v %v", batch, err)
		}
		if _, statErr := os.Stat(wt); statErr != nil {
			t.Fatalf("worktree was deleted under running -w task: %v", statErr)
		}

		// Queued -w task also blocks deletion.
		writeWorktreesTask(t, providers.TaskMeta{
			ID: "t-workdir-run", Name: "WorkdirQueued", Status: providers.TaskQueued,
			Autonomy: providers.AutonomyShell, Workdir: wt, WriteRoot: wt, Created: now,
		})
		e = entryOf(t, f.listed(t), wt)
		if !e.Running || e.Safe {
			t.Fatalf("queued -w task entry: %+v", e)
		}
		if _, err := f.service().Remove(context.Background(), RemoveRequest{Project: f.project.ID, Path: wt}); !errors.Is(err, ErrRunning) {
			t.Fatalf("Remove under queued -w task: %v, want ErrRunning", err)
		}
	})

	t.Run("add-dir-task-protects-without-copying-ownership-metadata", func(t *testing.T) {
		f := newFixture(t)
		wtA := f.add("wt-a")
		wtB := f.add("wt-b")
		// Task owns wtA (with Adopted, custom Base, RemovedAt) and has --add-dir wtB.
		// wtB must be marked Running/!Safe without inheriting wtA's Adopted, Base,
		// RemovedAt status, or losing External.
		removedAt := now
		writeWorktreesTask(t, providers.TaskMeta{
			ID: "t-adddir", Name: "AddDirTask", Status: providers.TaskRunning,
			Autonomy: providers.AutonomyShell, Workdir: wtA, WriteRoot: wtA, AddDirs: []string{wtB},
			Worktree: &providers.TaskWorktree{Path: wtA, Branch: "wt-a", Repo: f.repo, Base: "custom-base", Adopted: true, RemovedAt: &removedAt},
			PID: selfPID, ProcessStart: selfStart, Created: now,
		})
		eB := entryOf(t, f.listed(t), wtB)
		if !eB.Running || eB.Safe || eB.CheckBusy {
			t.Fatalf("wtB under --add-dir task: %+v", eB)
		}
		if eB.Adopted || !eB.External || eB.Base == "custom-base" {
			t.Fatalf("wtB inherited foreign ownership metadata: %+v", eB)
		}
		for _, a := range eB.Associations {
			if a.ID == "t-adddir" && a.Status == "worktreeRemoved" {
				t.Fatalf("wtB inherited foreign worktreeRemoved status: %+v", a)
			}
		}
		if _, err := f.service().Remove(context.Background(), RemoveRequest{Project: f.project.ID, Path: wtB}); !errors.Is(err, ErrRunning) {
			t.Fatalf("Remove under --add-dir task: %v, want ErrRunning", err)
		}
	})

	t.Run("ended-check-in-workdir-sets-CheckBusy-but-not-via-add-dir", func(t *testing.T) {
		f := newFixture(t)
		wtA := f.add("wt-check-a")
		wtB := f.add("wt-check-b")
		writeWorktreesTask(t, providers.TaskMeta{
			ID: "t-check-workdir", Name: "CheckWorkdir", Status: providers.TaskDone, Finished: &now,
			Workdir: wtA, WriteRoot: wtA, AddDirs: []string{wtB}, Created: now,
			RunnerPID: selfPID, RunnerStart: selfStart,
			CheckSpec: &providers.TaskCheckSpec{Command: "true", Source: providers.CheckSourceTask},
			Check:     &providers.TaskCheck{Command: "true", State: "running", Started: now},
		})
		list := f.listed(t)
		eA := entryOf(t, list, wtA)
		if !eA.CheckBusy || !eA.Running || eA.Safe {
			t.Fatalf("wtA during -w check: %+v", eA)
		}
		if _, err := f.service().Remove(context.Background(), RemoveRequest{Project: f.project.ID, Path: wtA, Force: true, Fingerprint: eA.Fingerprint}); !errors.Is(err, ErrRunning) || !strings.Contains(err.Error(), "复核") {
			t.Fatalf("Remove wtA during -w check: %v", err)
		}
		// wtB was only in AddDirs: ended --check does not run in AddDirs.
		eB := entryOf(t, list, wtB)
		if eB.CheckBusy || eB.Running || !eB.Safe {
			t.Fatalf("wtB falsely marked busy by ended task's AddDirs check: %+v", eB)
		}
	})

	t.Run("ended-crashed-and-parent-readonly-do-not-block-and-own-dedupes", func(t *testing.T) {
		f := newFixture(t)
		wt := f.add("wt-clean")
		wtSub := filepath.Join(wt, "sub")
		if err := os.MkdirAll(wtSub, 0o700); err != nil {
			t.Fatal(err)
		}
		// Ended -w task (no check): must NOT appear in Associations or block.
		writeWorktreesTask(t, providers.TaskMeta{
			ID: "t-ended-workdir", Status: providers.TaskDone, Finished: &now,
			Workdir: wt, WriteRoot: wt, Created: now,
		})
		// Crashed non-ended -w task with dead PID: TaskWorking is false, must NOT block.
		writeWorktreesTask(t, providers.TaskMeta{
			ID: "t-crashed-workdir", Status: providers.TaskRunning,
			Workdir: wt, WriteRoot: wt, PID: 99999999, ProcessStart: "dead", RunnerPID: 99999998, RunnerStart: "dead", Created: now,
		})
		// Live readonly task in parent directory: must NOT block child worktree.
		writeWorktreesTask(t, providers.TaskMeta{
			ID: "t-ro-parent", Status: providers.TaskRunning, Autonomy: providers.AutonomyReadonly,
			Workdir: filepath.Dir(wt), AddDirs: []string{filepath.Dir(wt)},
			PID: selfPID, ProcessStart: selfStart, Created: now,
		})
		e := entryOf(t, f.listed(t), wt)
		if e.Running || !e.Safe || len(e.Associations) != 0 {
			t.Fatalf("non-blocking tasks polluted entry: %+v", e)
		}

		// Live readonly task whose --add-dir is INSIDE wt DOES block deletion.
		writeWorktreesTask(t, providers.TaskMeta{
			ID: "t-ro-child", Status: providers.TaskRunning, Autonomy: providers.AutonomyReadonly,
			Workdir: filepath.Dir(wt), AddDirs: []string{wtSub},
			PID: selfPID, ProcessStart: selfStart, Created: now,
		})
		e = entryOf(t, f.listed(t), wt)
		if !e.Running || e.Safe {
			t.Fatalf("readonly child add-dir should keep worktree in use: %+v", e)
		}

		// Owning task that also has Workdir == wt appears ONCE in Associations.
		writeWorktreesTask(t, providers.TaskMeta{
			ID: "t-owner-both", Status: providers.TaskRunning,
			Workdir: wt, WriteRoot: wt, Worktree: &providers.TaskWorktree{Path: wt, Branch: "wt-clean", Repo: f.repo, Base: "main"},
			PID: selfPID, ProcessStart: selfStart, Created: now,
		})
		e = entryOf(t, f.listed(t), wt)
		count := 0
		for _, a := range e.Associations {
			if a.Kind == "task" && a.ID == "t-owner-both" {
				count++
			}
		}
		if count != 1 {
			t.Fatalf("owning task duplicated in Associations (count=%d): %+v", count, e.Associations)
		}
	})

	t.Run("scanOccupants-excludes-ProcessOwnerPID-only-when-matched", func(t *testing.T) {
		f := newFixture(t)
		wt := f.add("wt-occ")
		// Unmatched parent readonly task: its PID must NOT be excluded when scanning wt.
		writeWorktreesTask(t, providers.TaskMeta{
			ID: "t-unmatched-ro", Status: providers.TaskRunning, Autonomy: providers.AutonomyReadonly,
			Workdir: filepath.Dir(wt), ProcessOwnerPID: selfPID, ProcessOwnerStart: selfStart,
			PID: selfPID, ProcessStart: selfStart, Created: now,
		})
		var excluded []int
		f.occupants = func(_ context.Context, _ []string, exclude []int) (map[string][]Occupant, error) {
			excluded = append([]int(nil), exclude...)
			for _, p := range exclude {
				if p == selfPID {
					return nil, nil
				}
			}
			return map[string][]Occupant{wt: {{PID: selfPID, Command: "claude", Agent: true}}}, nil
		}
		_, err := f.service().Remove(context.Background(), RemoveRequest{
			Project: f.project.ID, Path: wt, Force: true, IgnoreOccupants: true,
		})
		if !errors.Is(err, ErrRunning) {
			t.Fatalf("unmatched parent task PID was hidden from Remove's OccupantScanner (excluded=%v): %v", excluded, err)
		}
		for _, p := range excluded {
			if p == selfPID {
				t.Fatalf("unmatched task PID %d should not be in exclude list: %v", selfPID, excluded)
			}
		}

		// Matched -w task with verified ProcessOwnerPID: ProcessOwnerPID IS excluded.
		writeWorktreesTask(t, providers.TaskMeta{
			ID: "t-matched-owner", Status: providers.TaskRunning, Autonomy: providers.AutonomyShell,
			Workdir: wt, ProcessOwnerPID: selfPID, ProcessOwnerStart: selfStart, Created: now,
		})
		f.listed(t)
		found := false
		for _, p := range excluded {
			if p == selfPID {
				found = true
			}
		}
		if !found {
			t.Fatalf("matched task ProcessOwnerPID %d missing from exclude: %v", selfPID, excluded)
		}
	})
}
