package providers

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"loom/internal/worktreesetup"
)

// stubOccupants replaces the process-table seam for one test. The scanner
// itself is exercised in internal/worktrees; these tests only decide what a
// caller does with the result.
func stubOccupants(t *testing.T, fn func(context.Context, []string, []int) (map[string][]OccupantInfo, error)) {
	t.Helper()
	old := OccupantsIn
	OccupantsIn = fn
	t.Cleanup(func() { OccupantsIn = old })
}

// newRemovableTaskWorktree creates a finished, clean, merged task checkout:
// every refusal below is the one under test, not a dirty or unmerged tree.
func newRemovableTaskWorktree(t *testing.T, id string) (TaskMeta, *TaskWorktree) {
	t.Helper()
	taskTestEnvironment(t)
	t.Setenv("SHELL", "/bin/sh")
	t.Setenv("GIT_AUTHOR_NAME", "t")
	t.Setenv("GIT_AUTHOR_EMAIL", "t@x")
	t.Setenv("GIT_COMMITTER_NAME", "t")
	t.Setenv("GIT_COMMITTER_EMAIL", "t@x")
	repo := newGitRepo(t)
	plan, err := planTaskWorktree(repo, "feat/"+id, "HEAD", filepath.Join(t.TempDir(), "wt-root"))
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
	meta := TaskMeta{ID: id, CLI: "claude", Engine: "claude", Autonomy: AutonomyFull,
		Workdir: plan.Path, WriteRoot: plan.Path, Worktree: plan, Status: TaskDone, Created: time.Now()}
	writeTaskFixture(t, meta, "do work")
	old := TerminalsIn
	TerminalsIn = nil
	t.Cleanup(func() { TerminalsIn = old })
	return meta, plan
}

func TestRemoveTaskWorktreeRefusesExternalAgentEvenWithForce(t *testing.T) {
	if isolate(t) {
		return
	}
	meta, plan := newRemovableTaskWorktree(t, "occ-agent")
	stubOccupants(t, func(_ context.Context, roots []string, _ []int) (map[string][]OccupantInfo, error) {
		return map[string][]OccupantInfo{roots[0]: {{PID: 4242, Command: "claude", Agent: true}}}, nil
	})
	_, err := RemoveTaskWorktree(meta.ID, RemoveOptions{Force: true, IgnoreProtection: true, IgnoreOccupants: true})
	var oe *WorktreeOccupantsError
	if !errors.As(err, &oe) || len(oe.Agents) != 1 || oe.Agents[0].PID != 4242 {
		t.Fatalf("外部 Agent 应无条件拒绝并点名，got %v", err)
	}
	if _, statErr := os.Stat(plan.Path); statErr != nil {
		t.Fatal("被拒绝后工作树被删了")
	}
	if got, _ := ReadTask(meta.ID); got.Worktree == nil || got.Worktree.RemovedAt != nil {
		t.Fatal("任务记录标记了没有发生的删除")
	}
}

func TestRemoveTaskWorktreeOccupantNeedsExplicitConfirmation(t *testing.T) {
	cases := []struct {
		name  string
		occ   func(context.Context, []string, []int) (map[string][]OccupantInfo, error)
		agent bool
	}{
		{name: "normal process", occ: func(_ context.Context, roots []string, _ []int) (map[string][]OccupantInfo, error) {
			return map[string][]OccupantInfo{roots[0]: {{PID: 4343, Command: "sleep"}}}, nil
		}},
		{name: "unreadable table", occ: func(context.Context, []string, []int) (map[string][]OccupantInfo, error) {
			return nil, errors.New("进程表不可读")
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if isolate(t) {
				return
			}
			meta, plan := newRemovableTaskWorktree(t, "occ-confirm-"+strings.ReplaceAll(c.name, " ", "-"))
			stubOccupants(t, c.occ)
			// --force covers Git changes and ignored files, not a process.
			_, err := RemoveTaskWorktree(meta.ID, RemoveOptions{Force: true})
			var oe *WorktreeOccupantsError
			if !errors.As(err, &oe) {
				t.Fatalf("普通进程/未知占用需要单独确认：%v", err)
			}
			if c.agent != (len(oe.Agents) > 0) {
				t.Fatalf("拒绝类型不对：%+v", oe)
			}
			if _, statErr := os.Stat(plan.Path); statErr != nil {
				t.Fatal("未确认时工作树被删了")
			}
			if _, err := RemoveTaskWorktree(meta.ID, RemoveOptions{Force: true, IgnoreOccupants: true}); err != nil {
				t.Fatalf("明确确认后仍不能删除：%v", err)
			}
			if _, statErr := os.Stat(plan.Path); !os.IsNotExist(statErr) {
				t.Fatalf("确认后工作树还在：%v", statErr)
			}
		})
	}
}

func TestRemoveTaskWorktreeRefusesRunningCheck(t *testing.T) {
	for _, queued := range []bool{false, true} {
		name := "running"
		if queued {
			name = "queued"
		}
		t.Run(name, func(t *testing.T) {
			if isolate(t) {
				return
			}
			meta, plan := newRemovableTaskWorktree(t, "occ-check-"+name)
			if _, err := updateTask(meta.ID, func(m *TaskMeta) bool {
				m.Race = &TaskRace{ID: "race-" + name, Member: "alpha", Check: "true"}
				m.Check = &TaskCheck{State: checkRunning, Command: "true"}
				if !queued {
					m.Check.Started = time.Now()
				}
				m.RunnerPID, m.RunnerStart = os.Getpid(), ProcessStart(os.Getpid())
				return true
			}); err != nil {
				t.Fatal(err)
			}
			if !CheckInProgress(mustReadTask(t, meta.ID)) {
				t.Fatal("fixture 没有被识别为进行中的复核")
			}
			_, err := RemoveTaskWorktree(meta.ID, RemoveOptions{Force: true, IgnoreOccupants: true})
			if !errors.Is(err, ErrCheckRunning) {
				t.Fatalf("queued/running 复核必须算任务在用：%v", err)
			}
			if _, statErr := os.Stat(plan.Path); statErr != nil {
				t.Fatal("复核期间工作树被删了")
			}
			// A settled check no longer blocks removal.
			if _, err := updateTask(meta.ID, func(m *TaskMeta) bool { m.Check.State = checkPassed; return true }); err != nil {
				t.Fatal(err)
			}
			if _, err := RemoveTaskWorktree(meta.ID, RemoveOptions{}); err != nil {
				t.Fatalf("复核结束后仍不能删除：%v", err)
			}
		})
	}
}

func mustReadTask(t *testing.T, id string) TaskMeta {
	t.Helper()
	meta, err := ReadTask(id)
	if err != nil {
		t.Fatal(err)
	}
	return meta
}

func TestTaskOccupantExclude(t *testing.T) {
	pid := os.Getpid()
	start := ProcessStart(pid)
	if start == "" {
		t.Fatal("test process has no start identity")
	}
	for _, c := range []struct {
		name string
		meta TaskMeta
		want bool
	}{
		{"worker with identity", TaskMeta{PID: pid, ProcessStart: start}, true},
		{"worker without identity", TaskMeta{PID: pid}, false},
		{"reused worker pid", TaskMeta{PID: pid, ProcessStart: "old-start"}, false},
		{"runner with identity", TaskMeta{RunnerPID: pid, RunnerStart: start}, true},
		{"runner without identity", TaskMeta{RunnerPID: pid}, false},
		{"reused runner pid", TaskMeta{RunnerPID: pid, RunnerStart: "old-start"}, false},
		{"no process", TaskMeta{}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := taskOccupantExclude(c.meta)
			if c.want {
				if len(got) != 1 || got[0] != pid {
					t.Fatalf("verified managed identity was not excluded: %v", got)
				}
			} else if len(got) != 0 {
				t.Fatalf("unverified process identity was excluded: %v", got)
			}
		})
	}
}

func TestRemoveTaskWorktreeKeepsUnidentifiedProcess(t *testing.T) {
	for _, runner := range []bool{false, true} {
		name := "worker"
		if runner {
			name = "runner"
		}
		t.Run(name, func(t *testing.T) {
			if isolate(t) {
				return
			}
			meta, plan := newRemovableTaskWorktree(t, "unidentified-"+name)
			// Ended records retain the old pid. This live identity represents a
			// later process that reused it; the original start was not recorded.
			pid := os.Getpid()
			if runner {
				meta.RunnerPID = pid
			} else {
				meta.PID = pid
			}
			if err := writeTask(meta); err != nil {
				t.Fatal(err)
			}
			stubOccupants(t, func(_ context.Context, roots []string, exclude []int) (map[string][]OccupantInfo, error) {
				for _, p := range exclude {
					if p == pid {
						return nil, nil
					}
				}
				return map[string][]OccupantInfo{roots[0]: {{PID: pid, Command: "claude", Agent: true}}}, nil
			})
			_, err := RemoveTaskWorktree(meta.ID, RemoveOptions{Force: true, IgnoreOccupants: true})
			var occupied *WorktreeOccupantsError
			if !errors.As(err, &occupied) || len(occupied.Agents) != 1 {
				t.Fatalf("unidentified old %s pid hid an external Agent: %v", name, err)
			}
			if _, err := os.Stat(plan.Path); err != nil {
				t.Fatalf("occupied checkout was removed: %v", err)
			}
			if got := mustReadTask(t, meta.ID); got.Worktree.RemovedAt != nil {
				t.Fatal("refused deletion was recorded as removed")
			}
		})
	}
}

func TestAutomaticRollbackRechecksUseAfterArchive(t *testing.T) {
	for _, kind := range []string{"agent", "process", "unknown", "setup", "quiet"} {
		t.Run(kind, func(t *testing.T) {
			if isolate(t) {
				return
			}
			taskTestEnvironment(t)
			repo := newGitRepo(t)
			plan, err := planTaskWorktree(repo, "feat/rollback-"+kind, "HEAD", filepath.Join(t.TempDir(), "wt-root"))
			if err != nil {
				t.Fatal(err)
			}
			if err := createTaskWorktree(plan); err != nil {
				t.Fatal(err)
			}
			var archived atomic.Bool
			mux := http.NewServeMux()
			mux.HandleFunc("/archive", func(w http.ResponseWriter, _ *http.Request) {
				if kind == "setup" {
					if _, err := worktreesetup.Begin(repo, plan.Path); err != nil {
						t.Errorf("start private setup: %v", err)
						w.WriteHeader(http.StatusInternalServerError)
						return
					}
				}
				archived.Store(true)
			})
			hook := httptest.NewServer(mux)
			t.Cleanup(hook.Close)
			t.Cleanup(func() {
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				if _, err := worktreesetup.Cancel(ctx, plan.Path); err != nil && kind == "setup" {
					t.Errorf("cancel private setup: %v", err)
				}
				if err := worktreesetup.Release(plan.Path); err != nil {
					t.Errorf("release private setup: %v", err)
				}
			})
			cfg := worktreesetup.Config{Archive: "/usr/bin/curl --noproxy '*' --fail --silent --max-time 5 " + hook.URL + "/archive"}
			if kind == "setup" {
				cfg.Init = "sleep 30"
			}
			if _, err := worktreesetup.SaveConfig(repo, cfg); err != nil {
				t.Fatal(err)
			}
			stubOccupants(t, func(_ context.Context, roots []string, _ []int) (map[string][]OccupantInfo, error) {
				if !archived.Load() || kind == "setup" || kind == "quiet" {
					return nil, nil
				}
				if kind == "unknown" {
					return nil, errors.New("partial process table")
				}
				return map[string][]OccupantInfo{roots[0]: {{PID: 4242, Command: kind, Agent: kind == "agent"}}}, nil
			})
			err = rollbackTaskWorktree(plan)
			if !archived.Load() {
				t.Fatalf("archive did not complete: %v", err)
			}
			if kind == "quiet" {
				if err != nil {
					t.Fatalf("quiet checkout rollback failed: %v", err)
				}
				if _, err := os.Stat(plan.Path); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("quiet checkout was not removed: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), "保留") {
				t.Fatalf("post-archive %s must keep automatic rollback checkout: %v", kind, err)
			}
			if _, err := os.Stat(plan.Path); err != nil {
				t.Fatalf("post-archive %s checkout was removed: %v", kind, err)
			}
		})
	}
}

func TestAutomaticRollbackKeepsWorktreeWithExternalProcess(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	repo := newGitRepo(t)
	plan, err := planTaskWorktree(repo, "feat/occ-rollback", "HEAD", filepath.Join(t.TempDir(), "wt-root"))
	if err != nil {
		t.Fatal(err)
	}
	if err := createTaskWorktree(plan); err != nil {
		t.Fatal(err)
	}
	stubOccupants(t, func(_ context.Context, roots []string, _ []int) (map[string][]OccupantInfo, error) {
		return map[string][]OccupantInfo{roots[0]: {{PID: 4343, Command: "sleep"}}}, nil
	})
	err = rollbackTaskWorktree(plan)
	if err == nil || !strings.Contains(err.Error(), "保留") {
		t.Fatalf("自动回滚没有人工确认，遇到进程应保留目录：%v", err)
	}
	if _, statErr := os.Stat(plan.Path); statErr != nil {
		t.Fatal("自动回滚删除了仍有进程的工作树")
	}
}

func TestRemoveTaskWorktreeKeepsCheckoutWhenHeadCannotBeReadAfterArchive(t *testing.T) {
	if isolate(t) {
		return
	}
	meta, plan := newRemovableTaskWorktree(t, "occ-head")
	// The archive runs after the pre-checks. Break the linked-worktree .git
	// pointer so the post-archive HEAD read fails: an unknown HEAD must keep
	// the checkout, not compare "" == "" and delete.
	if _, err := worktreesetup.SaveConfig(plan.Repo, worktreesetup.Config{Archive: "printf 'broken\\n' > .git"}); err != nil {
		t.Fatal(err)
	}
	_, err := RemoveTaskWorktree(meta.ID, RemoveOptions{})
	if err == nil || !strings.Contains(err.Error(), "无法读取 HEAD") {
		t.Fatalf("归档后 HEAD 读失败应保留：%v", err)
	}
	if _, statErr := os.Stat(plan.Path); statErr != nil {
		t.Fatal("HEAD 读失败时工作树被删了")
	}
	if got, _ := ReadTask(meta.ID); got.Worktree == nil || got.Worktree.RemovedAt != nil {
		t.Fatal("任务记录标记了没有发生的删除")
	}
}

func TestCheckQuietAfterArchiveRefusesBusySetup(t *testing.T) {
	if isolate(t) {
		return
	}
	meta, plan := newRemovableTaskWorktree(t, "occ-setup")
	head := gitFixture(t, plan.Path, "rev-parse", "HEAD")
	if _, err := worktreesetup.SaveConfig(plan.Repo, worktreesetup.Config{Init: "sleep 30"}); err != nil {
		t.Fatal(err)
	}
	if _, err := worktreesetup.Begin(plan.Repo, plan.Path); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, _ = worktreesetup.Cancel(ctx, plan.Path)
		_ = worktreesetup.Release(plan.Path)
	})
	if busy, err := worktreesetup.Busy(plan.Path); !busy || err != nil {
		t.Fatalf("fixture 的初始化没有在运行：busy=%v err=%v", busy, err)
	}
	err := checkQuietAfterArchive(context.Background(), plan.Path, head, false, meta, true, RemoveOptions{})
	if !errors.Is(err, ErrWorktreeInitializing) {
		t.Fatalf("归档期间开始的初始化应保留工作树：%v", err)
	}
}

func TestRacePickKeepsLoserWithExternalAgent(t *testing.T) {
	if isolate(t) {
		return
	}
	e := raceEnv(t)
	rec := e.fixtureRace(t, "rocc", "alpha", "beta")
	loser := rec.Members[1]
	stubOccupants(t, func(_ context.Context, roots []string, _ []int) (map[string][]OccupantInfo, error) {
		return map[string][]OccupantInfo{roots[0]: {{PID: 4242, Command: "claude", Agent: true}}}, nil
	})
	_, err := PickRace(rec.ID, "alpha", false, RemoveOptions{Force: true, IgnoreProtection: true, IgnoreOccupants: true})
	var re *RaceError
	if err == nil || !errors.As(err, &re) || re.Kind != "conflict" || !strings.Contains(err.Error(), "外部 Agent") {
		t.Fatalf("败者工作树里的外部 Agent 应阻止选择：%v", err)
	}
	if _, statErr := os.Stat(loser.Path); statErr != nil {
		t.Fatal("被拒绝后败者工作树被删了")
	}
	if got, _ := ReadTask(loser.Task); got.Worktree == nil || got.Worktree.RemovedAt != nil {
		t.Fatal("任务记录标记了没有发生的删除")
	}
}
