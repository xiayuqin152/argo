package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/control"
	"loom/internal/workspace"
	"loom/internal/worktreesetup"
)

func TestWorktreeMutatorsEnforceAutonomyAndOperatorBoundary(t *testing.T) {
	if isolate(t) {
		return
	}
	base := cliHome(t)
	for _, key := range []string{"LOOM_TASK_ID", "LOOM_RUN_ID", "LOOM_TERMINAL_ID"} {
		t.Setenv(key, "")
	}

	repo, wt, projectID := cliWorktreeFixture(t, base)
	staleWT := filepath.Join(base, "stale-wt")
	gitCLI(t, repo, "worktree", "add", "-q", "-b", "stale-branch", staleWT)
	if err := os.RemoveAll(staleWT); err != nil {
		t.Fatal(err)
	}

	scanRoot := filepath.Join(base, "scan-root")
	extWT := filepath.Join(scanRoot, "ext-wt")
	if err := os.MkdirAll(scanRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	gitCLI(t, repo, "worktree", "add", "-q", "-b", "ext-branch", extWT)

	writeTaskMeta := func(id, autonomy string) {
		t.Helper()
		m := providers.TaskMeta{
			ID: id, TaskID: id, ProtocolVersion: providers.TaskProtocolVersion,
			CLI: "claude", Engine: "claude", Profile: "Claude Code",
			Autonomy: autonomy, Workdir: repo, Status: providers.TaskRunning,
			Created: time.Now().UTC(),
		}
		raw, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		dir := filepath.Join(os.Getenv("XDG_STATE_HOME"), "loom", "tasks", id)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "meta.json"), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeInteractiveRun := func(id, autonomy string, pid int) {
		t.Helper()
		m := model.Manifest{
			Version: 1, ID: id, Created: time.Now().UTC(), CWD: repo,
			Profile:  model.Profile{Engine: "claude", Command: "claude", Name: "Claude Code"},
			Autonomy: autonomy,
		}
		if err := store.Create(m); err != nil {
			t.Fatal(err)
		}
		if pid > 0 {
			if err := store.Write(id, "runtime.json", model.Runtime{PID: pid, ProcessStart: providers.ProcessStart(pid), Started: time.Now()}); err != nil {
				t.Fatal(err)
			}
		}
	}
	removeRun := func(id string) {
		if d, err := store.Dir(id); err == nil {
			_ = os.RemoveAll(d)
		}
	}

	pwned := filepath.Join(base, "pwned.txt")

	// Seed a real init command as an unaffiliated human user (with an unrelated
	// corrupt task present to verify BG55-02 offline tolerance!).
	corruptDir := filepath.Join(os.Getenv("XDG_STATE_HOME"), "loom", "tasks", "unrelated-corrupt")
	if err := os.MkdirAll(corruptDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(corruptDir, "meta.json"), []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := worktreeSetupSet([]string{repo, "--init", "echo INIT_RAN > '" + pwned + "'"}, io.Discard); err != nil {
		t.Fatalf("offline human worktreeSetupSet with unrelated corrupt task failed: %v", err)
	}

	assertAllSixMutatorsRefused := func(t *testing.T, wantSubstr string) {
		t.Helper()
		var out bytes.Buffer
		// 1. worktree setup set (blocks D76 --check/--init/--archive injection)
		err := worktreeSetupSet([]string{repo, "--check", "echo INJECTED", "--init", "echo INJECTED", "--archive", "echo INJECTED"}, &out)
		if err == nil || !strings.Contains(err.Error(), wantSubstr) {
			t.Fatalf("worktreeSetupSet: got %v, want %q", err, wantSubstr)
		}
		cfg, _, cfgErr := worktreesetup.LoadConfig(repo)
		if cfgErr != nil || cfg.Check != "" || cfg.Archive != "" || strings.Contains(cfg.Init, "INJECTED") {
			t.Fatalf("worktreeSetupSet mutated config on refusal: %+v, %v", cfg, cfgErr)
		}

		// 2. worktree setup run
		err = worktreeSetupRun([]string{wt}, &out)
		if err == nil || !strings.Contains(err.Error(), wantSubstr) {
			t.Fatalf("worktreeSetupRun: got %v, want %q", err, wantSubstr)
		}
		if _, statErr := os.Stat(pwned); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("worktreeSetupRun executed init command on refusal")
		}

		// 3. worktree remove (plus rm/delete aliases)
		for _, verb := range []string{"remove", "rm", "delete"} {
			err = worktreeCommand([]string{verb, "--project", projectID, wt})
			if err == nil || !strings.Contains(err.Error(), wantSubstr) {
				t.Fatalf("worktree %s: got %v, want %q", verb, err, wantSubstr)
			}
		}
		if _, statErr := os.Stat(wt); statErr != nil {
			t.Fatalf("worktree removed on refusal: %v", statErr)
		}

		// 4. worktree prune with explicit path
		err = worktreePrune([]string{"--project", projectID, staleWT})
		if err == nil || !strings.Contains(err.Error(), wantSubstr) {
			t.Fatalf("worktreePrune(path): got %v, want %q", err, wantSubstr)
		}

		// 5. worktree scan-root add / remove / rm
		for _, action := range []string{"add", "remove", "rm"} {
			err = worktreeScanRoot([]string{action, scanRoot, "--project", projectID})
			if err == nil || !strings.Contains(err.Error(), wantSubstr) {
				t.Fatalf("worktreeScanRoot(%s): got %v, want %q", action, err, wantSubstr)
			}
		}
		wsStore, err := workspace.Open()
		if err != nil {
			t.Fatal(err)
		}
		proj, err := wsStore.GetProject(projectID)
		if err != nil || len(proj.ScanRoots) != 0 {
			t.Fatalf("scan-root mutated on refusal: %+v, %v", proj.ScanRoots, err)
		}

		// 6. worktree show / hide / adopt / release
		for _, verb := range []string{"show", "hide", "adopt", "release"} {
			err = worktreeCommand([]string{verb, extWT, "--project", projectID})
			if err == nil || !strings.Contains(err.Error(), wantSubstr) {
				t.Fatalf("worktree %s: got %v, want %q", verb, err, wantSubstr)
			}
			if strings.Contains(wantSubstr, "argo worktree ") && !strings.Contains(err.Error(), "argo worktree "+verb) {
				t.Fatalf("worktree %s: action label mismatch: got %v, want %q", verb, err, "argo worktree "+verb)
			}
		}
	}

	// Case A: Restricted background tasks (readonly, workspace, workspace-shell).
	for _, level := range []string{providers.AutonomyReadonly, providers.AutonomyWorkspace, providers.AutonomyShell} {
		t.Run("restricted-task-"+level, func(t *testing.T) {
			id := "wt-task-" + level
			writeTaskMeta(id, level)
			t.Setenv("LOOM_TASK_ID", id)
			assertAllSixMutatorsRefused(t, "后台任务 "+id+"（自主级别 "+level+"）无权执行 argo worktree ")

			// argo-cli passthrough must enforce the exact same refusal.
			err := argoCLI([]string{"worktree", "setup", "set", repo, "--check", "echo VIA_ARGOCLI"}, nil, io.Discard, io.Discard)
			if err == nil || !strings.Contains(err.Error(), "后台任务 "+id+"（自主级别 "+level+"）无权执行 argo worktree setup set") {
				t.Fatalf("argo-cli worktree setup set: got %v", err)
			}

			// Read-only subcommands and 0-arg prune dry-run remain ungated.
			var showOut bytes.Buffer
			if err := worktreeSetupShow([]string{repo}, &showOut); err != nil {
				t.Fatalf("worktreeSetupShow refused restricted task: %v", err)
			}
			if err := worktreeScanRoot([]string{"list", "--project", projectID}); err != nil {
				t.Fatalf("worktreeScanRoot list refused restricted task: %v", err)
			}
			if err := worktreePrune([]string{"--project", projectID}); err == nil || !strings.Contains(err.Error(), "失效记录未清理") {
				t.Fatalf("0-arg worktreePrune dry-run under restricted task: %v", err)
			}

			// --help exits 0 and bad flags / relative paths exit 2 (CodeUsage) BEFORE auth.
			for _, helpArgs := range [][]string{
				{"worktree", "--help"},
				{"worktree", "setup", "--help"},
				{"worktree", "setup", "set", "--help"},
				{"worktree", "setup", "run", "--help"},
				{"worktree", "scan-root", "--help"},
			} {
				err := run(helpArgs)
				if err != nil && !errors.Is(err, flag.ErrHelp) {
					t.Fatalf("help %v under restricted task: %v", helpArgs, err)
				}
				if code := commandExitCode(err); code != 0 {
					t.Fatalf("help %v exit %d, want 0", helpArgs, code)
				}
			}
			for _, badArgs := range [][]string{
				{"worktree", "remove", "relative/path"},
				{"worktree", "rm", "relative/path"},
				{"worktree", "delete", "relative/path"},
				{"worktree", "remove", "/tmp/x", "--no-such-flag"},
				{"worktree", "prune", "--no-such-flag"},
				{"worktree", "setup", "set", repo, "--no-such-flag"},
				{"worktree", "setup", "run", wt, "--no-such-flag"},
				{"worktree", "scan-root", "add"},
			} {
				err := run(badArgs)
				if code := commandExitCode(err); code != control.CodeUsage {
					t.Fatalf("bad usage %v under restricted task: exit %d (err=%v), want 2", badArgs, code, err)
				}
			}
		})
	}

	// Case B: Restricted interactive Agents (readonly, workspace, workspace-shell).
	for _, level := range []string{providers.AutonomyReadonly, providers.AutonomyWorkspace, providers.AutonomyShell} {
		t.Run("restricted-agent-"+level, func(t *testing.T) {
			runID := "wt-agent-" + level
			writeInteractiveRun(runID, level, os.Getpid())
			t.Cleanup(func() { removeRun(runID) })
			assertAllSixMutatorsRefused(t, "Agent "+runID+"（自主级别 "+level+"）无权执行 argo worktree ")
		})
	}

	// Case C: Full-autonomy interactive Agent & full-autonomy background task cannot bypass WriteGlobal/Destructive.
	t.Run("full-agent-and-full-task-refused", func(t *testing.T) {
		writeInteractiveRun("wt-agent-full", providers.AutonomyFull, os.Getpid())
		t.Cleanup(func() { removeRun("wt-agent-full") })
		assertAllSixMutatorsRefused(t, "Agent wt-agent-full 不能直接执行 argo worktree ")
		removeRun("wt-agent-full")

		writeTaskMeta("wt-task-full", providers.AutonomyFull)
		t.Setenv("LOOM_TASK_ID", "wt-task-full")
		assertAllSixMutatorsRefused(t, "后台任务 wt-task-full 不能直接执行 argo worktree ")
	})

	// Case D: Unmanaged / external Agent detected only by live daemon ControlGate.
	t.Run("daemon-controlgate-unmanaged-agent-refused", func(t *testing.T) {
		sock, err := control.SocketPath()
		if err != nil {
			t.Fatal(err)
		}
		srv := control.NewServer()
		srv.Handle("cli.operator", func(_ context.Context, _ control.Request) (any, error) {
			return nil, &control.Error{Msg: "Agent 终端不能直接执行该操作", Code: control.CodeFailed}
		})
		if err := srv.Listen(sock); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { srv.Close() })
		assertAllSixMutatorsRefused(t, "Agent 终端不能直接执行该操作")
	})

	// Case E: Offline unaffiliated human CLI still works end-to-end without serve.
	t.Run("offline-human-cli-succeeds", func(t *testing.T) {
		if err := worktreeScanRoot([]string{"add", scanRoot, "--project", projectID}); err != nil {
			t.Fatalf("human scan-root add failed: %v", err)
		}
		if err := worktreeExternalSet([]string{extWT, "--project", projectID}, "show", workspace.ExternalShown); err != nil {
			t.Fatalf("human external show failed: %v", err)
		}
		if err := worktreeSetupRun([]string{wt}, io.Discard); err != nil {
			t.Fatalf("human setup run failed: %v", err)
		}
		if data, err := os.ReadFile(pwned); err != nil || !strings.Contains(string(data), "INIT_RAN") {
			t.Fatalf("human setup run output = (%q, %v)", string(data), err)
		}
		// Remove unrelated-corrupt before svc.Prune, which intentionally fails
		// closed via providers.ListTasks() when scanning task checkouts.
		_ = os.RemoveAll(corruptDir)
		if err := worktreePrune([]string{"--project", projectID, staleWT}); err != nil {
			t.Fatalf("human prune failed: %v", err)
		}
	})
}
