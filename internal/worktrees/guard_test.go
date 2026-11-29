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
