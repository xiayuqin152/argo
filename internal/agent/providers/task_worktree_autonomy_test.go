package providers

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
	"loom/internal/control"
	"loom/internal/worktrees/protection"
	"loom/internal/worktreesetup"
)

func TestTaskWorktreeRemoveMergeRacePickEnforceCallerAutonomyCap(t *testing.T) {
	if isolate(t) {
		return
	}

	type callerCase struct {
		name      string
		autonomy  string
		isAgent   bool
		byEnv     bool
		wantTag   string
	}
	var cases []callerCase
	for _, level := range []string{AutonomyReadonly, AutonomyWorkspace, AutonomyShell} {
		cases = append(cases,
			callerCase{name: "task-env-" + level, autonomy: level, byEnv: true, wantTag: "后台任务 caller-env（自主级别 " + level + "）"},
			callerCase{name: "task-pid-" + level, autonomy: level, byEnv: false, wantTag: "后台任务 caller-pid（自主级别 " + level + "）"},
			callerCase{name: "agent-" + level, autonomy: level, isAgent: true, wantTag: "Agent run-a（自主级别 " + level + "）"},
		)
	}

	setGitIdentity := func(t *testing.T) {
		t.Helper()
		for _, k := range []string{"GIT_AUTHOR_NAME", "GIT_COMMITTER_NAME"} {
			t.Setenv(k, "fixture")
		}
		for _, k := range []string{"GIT_AUTHOR_EMAIL", "GIT_COMMITTER_EMAIL"} {
			t.Setenv(k, "fixture@example.invalid")
		}
		t.Setenv("SHELL", "/bin/sh")
	}

	assertCapRefusal := func(t *testing.T, op string, err error, wantTag string) {
		t.Helper()
		if err == nil {
			t.Fatalf("%s unexpectedly succeeded", op)
		}
		if !strings.Contains(err.Error(), wantTag) {
			t.Fatalf("%s error = %v, want substring %q", op, err, wantTag)
		}
		if control.ExitCode(err) != control.CodeFailed {
			t.Fatalf("%s exit code = %d, want %d (err=%v)", op, control.ExitCode(err), control.CodeFailed, err)
		}
		if errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s masked as os.ErrNotExist: %v", op, err)
		}
		var re *RaceError
		if errors.As(err, &re) {
			t.Fatalf("%s masked as RaceError(%s): %v", op, re.Kind, err)
		}
	}

	// 1. Restricted callers (tasks by env/PID and interactive Agents) are refused
	// before WorktreeProtection, BeforeRemove (cfg.Archive), git merge, git
	// worktree remove, or v0 race migration.
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := taskTestEnvironment(t)
			state := os.Getenv("XDG_STATE_HOME")
			t.Setenv("LOOM_RUN_ID", "")
			t.Setenv("LOOM_TASK_ID", "")
			setGitIdentity(t)

			runA := model.Manifest{
				ID: "run-a", WorkspaceID: "ws-a", Created: time.Now().UTC(),
				Profile: model.Profile{Engine: "codex"}, NativeHome: state,
				RootSessionID: "sess-a", Transcript: filepath.Join(dir, "sess-a.jsonl"),
			}
			if tc.isAgent {
				runA.Autonomy = tc.autonomy
			}
			if err := store.Create(runA); err != nil {
				t.Fatal(err)
			}
			pid := os.Getpid()
			start := ProcessStart(pid)
			if tc.isAgent {
				if err := store.Write(runA.ID, "runtime.json", model.Runtime{PID: pid, ProcessStart: start, Started: time.Now()}); err != nil {
					t.Fatal(err)
				}
			} else if tc.byEnv {
				writeTaskFixture(t, TaskMeta{
					ID: "caller-env", Run: runA.ID, Status: TaskRunning, Autonomy: tc.autonomy,
					Created: time.Now().UTC(),
				}, "caller")
				t.Setenv("LOOM_TASK_ID", "caller-env")
			} else {
				writeTaskFixture(t, TaskMeta{
					ID: "caller-pid", Run: runA.ID, Status: TaskRunning, Autonomy: tc.autonomy,
					PID: pid, ProcessStart: start, Created: time.Now().UTC(),
				}, "caller")
			}

			repo := newGitRepo(t)
			base := gitFixture(t, repo, "rev-parse", "HEAD")
			integ := filepath.Join(t.TempDir(), "integ")
			gitFixture(t, repo, "worktree", "add", "-q", "-b", "integ", integ, base)

			archiveMarker := filepath.Join(dir, "archive-ran")
			if _, err := worktreesetup.SaveConfig(repo, worktreesetup.Config{
				Archive: "echo ARCHIVE_RAN > '" + archiveMarker + "'",
			}); err != nil {
				t.Fatal(err)
			}

			var protectionCalls atomic.Int32
			stubWorktreeProtection(t, func(_ context.Context, paths []string) (map[string]protection.Protection, error) {
				protectionCalls.Add(1)
				out := make(map[string]protection.Protection, len(paths))
				for _, p := range paths {
					out[p] = protection.Protection{}
				}
				return out, nil
			})

			mkWT := func(branch, file string, mergeToBase bool) *TaskWorktree {
				t.Helper()
				wt := filepath.Join(t.TempDir(), strings.ReplaceAll(branch, "/", "-"))
				startRef := gitFixture(t, repo, "rev-parse", "HEAD")
				gitFixture(t, repo, "worktree", "add", "-q", "-b", branch, wt, startRef)
				if err := os.WriteFile(filepath.Join(wt, file), []byte("payload\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				gitFixture(t, wt, "add", file)
				gitFixture(t, wt, "commit", "-qm", "commit "+branch)
				if mergeToBase {
					gitFixture(t, repo, "merge", "--ff-only", "-q", branch)
				}
				return &TaskWorktree{Repo: repo, Branch: branch, Base: "master", BaseCommit: startRef, Path: wt}
			}

			now := time.Now().UTC()
			// Target 1: MergeTask
			mergeWT := mkWT("feat/merge-target", "merge.txt", false)
			writeTaskFixture(t, TaskMeta{
				ID: "t-merge", Run: runA.ID, Status: TaskDone, Finished: &now, Created: now,
				Workdir: mergeWT.Path, WriteRoot: mergeWT.Path, Worktree: mergeWT,
			}, "p")
			integBefore := gitFixture(t, integ, "rev-parse", "HEAD")
			_, err := MergeTask("t-merge", integ)
			assertCapRefusal(t, "MergeTask", err, tc.wantTag)
			if got := gitFixture(t, integ, "rev-parse", "HEAD"); got != integBefore {
				t.Fatalf("MergeTask mutated integration checkout HEAD: %s -> %s", integBefore, got)
			}
			if rev, rerr := ReadTaskReview("t-merge"); rerr != nil || rev != nil {
				t.Fatalf("MergeTask wrote review.json on refusal: %+v %v", rev, rerr)
			}

			// Target 2: RemoveTaskWorktree
			rmWT := mkWT("feat/rm-target", "rm.txt", true)
			writeTaskFixture(t, TaskMeta{
				ID: "t-rm", Run: runA.ID, Status: TaskDone, Finished: &now, Created: now,
				Workdir: rmWT.Path, WriteRoot: rmWT.Path, Worktree: rmWT,
			}, "p")
			_, err = RemoveTaskWorktree("t-rm", RemoveOptions{Force: true, IgnoreProtection: true, IgnoreOccupants: true})
			assertCapRefusal(t, "RemoveTaskWorktree", err, tc.wantTag)
			if _, statErr := os.Stat(rmWT.Path); statErr != nil {
				t.Fatalf("RemoveTaskWorktree deleted worktree on refusal: %v", statErr)
			}

			// Target 3: PickRaceInto (with legacy v0 race file on disk to prove no migration runs!)
			winWT := mkWT("race/r1/alpha", "win.txt", false)
			loseWT := mkWT("race/r1/beta", "lose.txt", false)
			writeTaskFixture(t, TaskMeta{
				ID: "rw", Run: runA.ID, Status: TaskDone, Finished: &now, Created: now,
				Workdir: winWT.Path, WriteRoot: winWT.Path, Worktree: winWT,
				Race: &TaskRace{ID: "r1", Member: "alpha"},
			}, "p")
			writeTaskFixture(t, TaskMeta{
				ID: "rl", Run: runA.ID, Status: TaskDone, Finished: &now, Created: now,
				Workdir: loseWT.Path, WriteRoot: loseWT.Path, Worktree: loseWT,
				Race: &TaskRace{ID: "r1", Member: "beta"},
			}, "p")
			rDir, err := raceDir()
			if err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(rDir, 0o700); err != nil {
				t.Fatal(err)
			}
			legacyRace := RaceRecord{
				ID: "r1", Run: runA.ID, Repo: repo, Base: "master", BaseCommit: base, Created: now,
				Members: []RaceMember{
					{Name: "alpha", Task: "rw", Branch: winWT.Branch, Path: winWT.Path},
					{Name: "beta", Task: "rl", Branch: loseWT.Branch, Path: loseWT.Path},
				},
			}
			legacyBytes, err := json.Marshal(legacyRace)
			if err != nil {
				t.Fatal(err)
			}
			racePath := filepath.Join(rDir, "r1.json")
			if err := os.WriteFile(racePath, legacyBytes, 0o600); err != nil {
				t.Fatal(err)
			}
			repoHeadBefore := gitFixture(t, repo, "rev-parse", "HEAD")

			_, err = PickRaceInto("r1", "alpha", true, "", RemoveOptions{Force: true, IgnoreProtection: true, IgnoreOccupants: true})
			assertCapRefusal(t, "PickRaceInto(merge=true)", err, tc.wantTag)
			_, err = PickRaceInto("r1", "alpha", false, "", RemoveOptions{Force: true, IgnoreProtection: true, IgnoreOccupants: true})
			assertCapRefusal(t, "PickRaceInto(merge=false)", err, tc.wantTag)

			if got := gitFixture(t, repo, "rev-parse", "HEAD"); got != repoHeadBefore {
				t.Fatalf("PickRaceInto mutated repo HEAD on refusal: %s -> %s", repoHeadBefore, got)
			}
			if _, statErr := os.Stat(loseWT.Path); statErr != nil {
				t.Fatalf("PickRaceInto deleted loser worktree on refusal: %v", statErr)
			}
			rawAfter, err := os.ReadFile(racePath)
			if err != nil || string(rawAfter) != string(legacyBytes) {
				t.Fatalf("PickRaceInto mutated or migrated race file on refusal: got=%q err=%v", string(rawAfter), err)
			}
			if protectionCalls.Load() != 0 {
				t.Fatalf("WorktreeProtection was called %d times on cap refusal, want 0", protectionCalls.Load())
			}
			if _, statErr := os.Stat(archiveMarker); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("archive hook executed on cap refusal: %v", statErr)
			}
		})
	}

	// 2. BG55-02: an unrelated corrupt task record must not block unaffiliated
	// callers at the cap gate, while claiming that corrupt task fails closed.
	t.Run("bg55-02-corrupt-claimed-vs-unrelated", func(t *testing.T) {
		taskTestEnvironment(t)
		t.Setenv("LOOM_RUN_ID", "")
		t.Setenv("LOOM_TASK_ID", "")
		setGitIdentity(t)

		corruptDir := mustTaskDir(t, "corrupt-rec")
		if err := os.MkdirAll(corruptDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(corruptDir, "meta.json"), []byte("{not json"), 0o600); err != nil {
			t.Fatal(err)
		}

		// Unaffiliated caller hitting missing targets still gets not-found (not corrupt error).
		if _, err := RemoveTaskWorktree("missing-task", RemoveOptions{}); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("unaffiliated RemoveTaskWorktree missing = %v, want os.ErrNotExist", err)
		}
		if _, err := MergeTask("missing-task", t.TempDir()); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("unaffiliated MergeTask missing = %v, want os.ErrNotExist", err)
		}
		var re *RaceError
		if _, err := PickRaceInto("missing-race", "alpha", false, "", RemoveOptions{}); !errors.As(err, &re) || re.Kind != "notfound" {
			t.Fatalf("unaffiliated PickRaceInto missing = %v, want RaceError(notfound)", err)
		}

		// Claiming the corrupt task via LOOM_TASK_ID must fail closed before not-found.
		t.Setenv("LOOM_TASK_ID", "corrupt-rec")
		if _, err := RemoveTaskWorktree("missing-task", RemoveOptions{}); err == nil || errors.Is(err, os.ErrNotExist) {
			t.Fatalf("corrupt claimed RemoveTaskWorktree = %v, want fail-closed error", err)
		}
		if _, err := MergeTask("missing-task", t.TempDir()); err == nil || errors.Is(err, os.ErrNotExist) {
			t.Fatalf("corrupt claimed MergeTask = %v, want fail-closed error", err)
		}
		re = nil
		if _, err := PickRaceInto("missing-race", "alpha", false, "", RemoveOptions{}); err == nil || (errors.As(err, &re) && re.Kind == "notfound") {
			t.Fatalf("corrupt claimed PickRaceInto = %v, want fail-closed error", err)
		}
	})
}

func TestStartTaskSpecAndRaceWorktreeEnforceAutonomyAndD76(t *testing.T) {
	if isolate(t) {
		return
	}

	setupEnv := func(t *testing.T) (string, string) {
		t.Helper()
		dir := taskTestEnvironment(t)
		t.Setenv("LOOM_RUN_ID", "")
		t.Setenv("LOOM_TASK_ID", "")
		t.Setenv("SHELL", "/bin/sh")
		for _, bin := range []string{"claude", "codex"} {
			if err := os.WriteFile(filepath.Join(dir, bin), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		for _, k := range []string{"GIT_AUTHOR_NAME", "GIT_COMMITTER_NAME"} {
			t.Setenv(k, "fixture")
		}
		for _, k := range []string{"GIT_AUTHOR_EMAIL", "GIT_COMMITTER_EMAIL"} {
			t.Setenv(k, "fixture@example.invalid")
		}
		repo := newGitRepo(t)
		return dir, repo
	}

	seedCaller := func(t *testing.T, dir, repo, level string, isAgent, byEnv bool) string {
		t.Helper()
		state := os.Getenv("XDG_STATE_HOME")
		if isAgent {
			runID := "agent-" + level
			if err := store.Create(model.Manifest{
				ID: runID, WorkspaceID: "ws-1", Created: time.Now().UTC(), CWD: repo,
				Profile: model.Profile{Engine: "claude"}, NativeHome: state, Autonomy: level,
				RootSessionID: "sess-" + level, Transcript: filepath.Join(dir, "sess-"+level+".jsonl"),
			}); err != nil {
				t.Fatal(err)
			}
			pid := os.Getpid()
			if err := store.Write(runID, "runtime.json", model.Runtime{PID: pid, ProcessStart: ProcessStart(pid), Started: time.Now()}); err != nil {
				t.Fatal(err)
			}
			return "Agent " + runID + "（自主级别 " + level + "）"
		}
		id := "worker-" + level
		m := TaskMeta{
			ID: id, Status: TaskRunning, Autonomy: level, Workdir: repo, Created: time.Now().UTC(),
		}
		if !byEnv {
			pid := os.Getpid()
			m.PID = pid
			m.ProcessStart = ProcessStart(pid)
		}
		writeTaskFixture(t, m, "caller")
		if byEnv {
			t.Setenv("LOOM_TASK_ID", id)
		}
		return "后台任务 " + id + "（自主级别 " + level + "）"
	}

	// 1. Readonly callers (task by env, task by PID, interactive Agent) cannot
	// create worktrees via StartTaskSpec --worktree (even with --skip-setup and
	// empty cfg.Init) or via StartRace, and leave zero Git/hook side effects.
	for _, tc := range []struct {
		name    string
		isAgent bool
		byEnv   bool
	}{
		{name: "readonly-task-env", byEnv: true},
		{name: "readonly-task-pid", byEnv: false},
		{name: "readonly-agent", isAgent: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, repo := setupEnv(t)
			initMarker := filepath.Join(dir, "init-ran")
			if _, err := worktreesetup.SaveConfig(repo, worktreesetup.Config{
				Init: "echo INIT > '" + initMarker + "'",
			}); err != nil {
				t.Fatal(err)
			}
			wantTag := seedCaller(t, dir, repo, AutonomyReadonly, tc.isAgent, tc.byEnv)
			wtBefore := gitFixture(t, repo, "worktree", "list", "--porcelain")

			for _, skip := range []bool{false, true} {
				_, err := StartTaskSpec(TaskSpec{
					CLI: "claude", Autonomy: AutonomyReadonly, Workdir: repo, Prompt: "inspect",
					Worktree: "feat/ro-denied", SkipWorktreeSetup: skip,
				}, "/bin/false")
				if err == nil || !strings.Contains(err.Error(), wantTag) || control.ExitCode(err) != control.CodeFailed {
					t.Fatalf("StartTaskSpec(skip=%v) got %v (code=%d), want refusal with %q", skip, err, control.ExitCode(err), wantTag)
				}
			}

			_, err := StartRace(RaceSpec{
				Name: "ro-race-denied", CLIs: []string{"claude", "codex"},
				Autonomy: AutonomyReadonly, Workdir: repo, Prompt: "inspect",
			}, "/bin/false")
			if err == nil || !strings.Contains(err.Error(), wantTag) || control.ExitCode(err) != control.CodeFailed {
				t.Fatalf("StartRace got %v (code=%d), want refusal with %q", err, control.ExitCode(err), wantTag)
			}
			var re *RaceError
			if errors.As(err, &re) {
				t.Fatalf("StartRace refusal must not be wrapped in RaceError(%s): %v", re.Kind, err)
			}

			if got := gitFixture(t, repo, "branch", "--list", "feat/ro-denied"); got != "" {
				t.Fatalf("refused readonly StartTaskSpec created branch: %s", got)
			}
			if got := gitFixture(t, repo, "branch", "--list", "race/ro-race-denied/*"); got != "" {
				t.Fatalf("refused readonly StartRace created branches: %s", got)
			}
			if got := gitFixture(t, repo, "worktree", "list", "--porcelain"); got != wtBefore {
				t.Fatalf("refused readonly caller modified worktrees: %s", got)
			}
			if _, statErr := os.Stat(initMarker); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("refused readonly caller ran init hook: %v", statErr)
			}

			// Adopting an existing linked worktree remains allowed for readonly callers.
			adoptedWT := filepath.Join(t.TempDir(), "existing-wt")
			gitFixture(t, repo, "worktree", "add", "-q", "-b", "feat/existing", adoptedWT)
			got, err := StartTaskSpec(TaskSpec{
				CLI: "claude", Autonomy: AutonomyReadonly, Workdir: adoptedWT, Prompt: "inspect",
				AdoptWorktree: true,
			}, "/bin/false")
			if err != nil {
				t.Fatalf("readonly AdoptWorktree should remain allowed, got: %v", err)
			}
			if got.Autonomy != AutonomyReadonly {
				t.Fatalf("adopted task autonomy = %q, want readonly", got.Autonomy)
			}
		})
	}

	// 2. Workspace and workspace-shell capped callers cannot trigger non-empty
	// worktree-setup init via StartTaskSpec --worktree or StartRace, and fail
	// closed on corrupt worktree-setup.json; --skip-setup and empty cfg.Init
	// remain allowed, while rollback skips cfg.Archive for capped callers.
	for _, level := range []string{AutonomyWorkspace, AutonomyShell} {
		for _, isAgent := range []bool{false, true} {
			kind := "task"
			if isAgent {
				kind = "agent"
			}
			t.Run(kind+"-"+level+"-init-and-archive-gate", func(t *testing.T) {
				dir, repo := setupEnv(t)
				initMarker := filepath.Join(dir, "init-ran")
				archiveMarker := filepath.Join(dir, "archive-ran")
				if _, err := worktreesetup.SaveConfig(repo, worktreesetup.Config{
					Init:    "echo INIT > '" + initMarker + "'",
					Archive: "echo ARCHIVE > '" + archiveMarker + "'",
				}); err != nil {
					t.Fatal(err)
				}
				wantTag := seedCaller(t, dir, repo, level, isAgent, !isAgent)
				wtBefore := gitFixture(t, repo, "worktree", "list", "--porcelain")

				// StartTaskSpec --worktree without --skip-setup is refused before git/init.
				_, err := StartTaskSpec(TaskSpec{
					CLI: "claude", Autonomy: level, Workdir: repo, Prompt: "work",
					Worktree: "feat/ws-init-denied",
				}, "/bin/false")
				if err == nil || !strings.Contains(err.Error(), wantTag) || control.ExitCode(err) != control.CodeFailed {
					t.Fatalf("StartTaskSpec with cfg.Init got %v, want refusal with %q", err, wantTag)
				}
				// StartRace with cfg.Init is refused before creating any member.
				_, err = StartRace(RaceSpec{
					Name: "ws-init-race", CLIs: []string{"claude", "codex"},
					Autonomy: level, Workdir: repo, Prompt: "race",
				}, "/bin/false")
				if err == nil || !strings.Contains(err.Error(), wantTag) || control.ExitCode(err) != control.CodeFailed {
					t.Fatalf("StartRace with cfg.Init got %v, want refusal with %q", err, wantTag)
				}
				var re *RaceError
				if errors.As(err, &re) {
					t.Fatalf("StartRace init refusal wrapped in RaceError(%s): %v", re.Kind, err)
				}
				if got := gitFixture(t, repo, "worktree", "list", "--porcelain"); got != wtBefore {
					t.Fatalf("refused init check modified worktrees: %s", got)
				}
				if _, statErr := os.Stat(initMarker); !errors.Is(statErr, os.ErrNotExist) {
					t.Fatalf("refused caller ran cfg.Init: %v", statErr)
				}

				// Rollback cfg.Archive bypass: with SkipWorktreeSetup=true and an invalid
				// --after, start fails after worktree creation and rolls back WITHOUT
				// executing cfg.Archive.
				_, err = StartTaskSpec(TaskSpec{
					CLI: "claude", Autonomy: level, Workdir: repo, Prompt: "work",
					Worktree: "feat/ws-rollback", SkipWorktreeSetup: true, After: []string{"nonexistent-dep"},
				}, "/bin/false")
				if err == nil {
					t.Fatal("expected StartTaskSpec with nonexistent --after to fail")
				}
				if _, statErr := os.Stat(archiveMarker); !errors.Is(statErr, os.ErrNotExist) {
					t.Fatalf("rollback executed cfg.Archive under capped caller: %v", statErr)
				}
				if got := gitFixture(t, repo, "worktree", "list", "--porcelain"); got != wtBefore {
					t.Fatalf("rollback failed to clean up worktree: %s", got)
				}

				// StartTaskSpec --worktree --skip-setup succeeds without running cfg.Init.
				if _, err := StartTaskSpec(TaskSpec{
					CLI: "claude", Autonomy: level, Workdir: repo, Prompt: "work",
					Worktree: "feat/ws-skip-ok", SkipWorktreeSetup: true,
				}, "/bin/false"); err != nil {
					t.Fatalf("StartTaskSpec --skip-setup failed: %v", err)
				}
				if _, statErr := os.Stat(initMarker); !errors.Is(statErr, os.ErrNotExist) {
					t.Fatalf("--skip-setup ran cfg.Init: %v", statErr)
				}

				// Corrupt worktree-setup.json must fail closed before creating any worktree.
				setupPath, err := worktreesetup.StatePath()
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(setupPath, []byte("{corrupt json"), 0o600); err != nil {
					t.Fatal(err)
				}
				_, err = StartTaskSpec(TaskSpec{
					CLI: "claude", Autonomy: level, Workdir: repo, Prompt: "work",
					Worktree: "feat/ws-corrupt-setup",
				}, "/bin/false")
				if err == nil {
					t.Fatal("corrupt worktree-setup.json must fail closed on StartTaskSpec")
				}
				if got := gitFixture(t, repo, "branch", "--list", "feat/ws-corrupt-setup"); got != "" {
					t.Fatalf("corrupt worktree-setup.json still created branch: %s", got)
				}
				_, err = StartRace(RaceSpec{
					Name: "ws-corrupt-race", CLIs: []string{"claude", "codex"},
					Autonomy: level, Workdir: repo, Prompt: "race",
				}, "/bin/false")
				if err == nil {
					t.Fatal("corrupt worktree-setup.json must fail closed on StartRace")
				}
				if got := gitFixture(t, repo, "branch", "--list", "race/ws-corrupt-race/*"); got != "" {
					t.Fatalf("corrupt worktree-setup.json still created race branches: %s", got)
				}

				// Clearing cfg.Init allows StartRace under workspace / workspace-shell.
				if err := os.Remove(setupPath); err != nil {
					t.Fatal(err)
				}
				if _, err := StartRace(RaceSpec{
					Name: "ws-noinit-ok", CLIs: []string{"claude", "codex"},
					Autonomy: level, Workdir: repo, Prompt: "race",
				}, "/bin/false"); err != nil {
					t.Fatalf("StartRace without cfg.Init should succeed for %s %s, got: %v", kind, level, err)
				}
			})
		}
	}

	// 3. Uncapped caller (human operator / loomd serve) can still start readonly
	// tasks and races with --worktree (including when cfg.Init is configured).
	t.Run("uncapped-readonly-worktree-and-race-allowed", func(t *testing.T) {
		_, repo := setupEnv(t)
		if _, err := worktreesetup.SaveConfig(repo, worktreesetup.Config{Init: "true"}); err != nil {
			t.Fatal(err)
		}
		if _, err := StartTaskSpec(TaskSpec{
			CLI: "claude", Autonomy: AutonomyReadonly, Workdir: repo, Prompt: "inspect",
			Worktree: "feat/uncapped-ro",
		}, "/bin/false"); err != nil {
			t.Fatalf("uncapped StartTaskSpec readonly --worktree failed: %v", err)
		}
		if _, err := StartRace(RaceSpec{
			Name: "uncapped-ro-race", CLIs: []string{"claude", "codex"},
			Autonomy: AutonomyReadonly, Workdir: repo, Prompt: "inspect",
		}, "/bin/false"); err != nil {
			t.Fatalf("uncapped StartRace readonly failed: %v", err)
		}
	})
}
