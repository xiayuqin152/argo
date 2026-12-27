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
	"loom/internal/appupdate"
	"loom/internal/control"
	"loom/internal/worktreesetup"
)

func TestAppPublishEnforcesOperatorAndAutonomyBoundary(t *testing.T) {
	if isolate(t) {
		return
	}
	base := cliHome(t)
	for _, key := range []string{"LOOM_TASK_ID", "LOOM_RUN_ID", "LOOM_TERMINAL_ID"} {
		t.Setenv(key, "")
	}

	zipPath := cliZip(t, "9001")
	missingNotes := filepath.Join(base, "does-not-exist-notes.txt")

	writeTaskMeta := func(id, autonomy string) {
		t.Helper()
		m := providers.TaskMeta{
			ID: id, TaskID: id, ProtocolVersion: providers.TaskProtocolVersion,
			CLI: "claude", Engine: "claude", Profile: "Claude Code",
			Autonomy: autonomy, Workdir: base, Status: providers.TaskRunning,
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
			Version: 1, ID: id, Created: time.Now().UTC(), CWD: base,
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

	assertPublishRefused := func(t *testing.T, wantSubstr string) {
		t.Helper()
		var out bytes.Buffer
		// Pass a nonexistent --notes file to prove requireOperatorCLI fires BEFORE
		// readNotes (never probing files) and before creating app-updates state.
		err := appCommand([]string{"publish", zipPath, "--notes", missingNotes}, &out)
		if err == nil || !strings.Contains(err.Error(), wantSubstr) {
			t.Fatalf("appCommand publish: got %v, want %q", err, wantSubstr)
		}
		if strings.Contains(err.Error(), "读取更新说明") {
			t.Fatalf("appCommand publish read --notes before operator check: %v", err)
		}
		if code := commandExitCode(err); code != control.CodeFailed {
			t.Fatalf("appCommand publish exit code = %d, want %d (err=%v)", code, control.CodeFailed, err)
		}
		if out.Len() != 0 {
			t.Fatalf("refused appCommand publish wrote stdout: %q", out.String())
		}
		err = argoCLI([]string{"app", "publish", zipPath, "--force"}, nil, io.Discard, io.Discard)
		if err == nil || !strings.Contains(err.Error(), wantSubstr) {
			t.Fatalf("argoCLI app publish: got %v, want %q", err, wantSubstr)
		}
		appDir := filepath.Join(os.Getenv("XDG_STATE_HOME"), "loom", "app-updates")
		if _, statErr := os.Stat(filepath.Join(appDir, "Argo-macos-arm64.json")); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("refused app publish wrote app-updates manifest: %v", statErr)
		}
	}

	// Seed an unrelated corrupt task record for BG55-02 testing.
	corruptDir := filepath.Join(os.Getenv("XDG_STATE_HOME"), "loom", "tasks", "unrelated-corrupt")
	if err := os.MkdirAll(corruptDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(corruptDir, "meta.json"), []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Case A: Restricted background tasks (readonly, workspace, workspace-shell).
	for _, level := range []string{providers.AutonomyReadonly, providers.AutonomyWorkspace, providers.AutonomyShell} {
		t.Run("restricted-task-"+level, func(t *testing.T) {
			id := "app-task-" + level
			writeTaskMeta(id, level)
			t.Setenv("LOOM_TASK_ID", id)
			appDir := filepath.Join(os.Getenv("XDG_STATE_HOME"), "loom", "app-updates")
			_ = os.RemoveAll(appDir)
			assertPublishRefused(t, "后台任务 "+id+"（自主级别 "+level+"）无权执行 argo app publish")
			if _, statErr := os.Stat(appDir); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("refused app publish created app-updates directory: %v", statErr)
			}

			// Read-only app subcommands remain ungated.
			for _, roArgs := range [][]string{
				{"dir"},
				{"next-build", "--arch", "arm64"},
				{"next-version", "--arch", "arm64"},
			} {
				var out bytes.Buffer
				if err := appCommand(roArgs, &out); err != nil {
					t.Fatalf("read-only app %v refused restricted task: %v", roArgs, err)
				}
			}

			// --help exits 0 and usage errors exit 2 BEFORE auth.
			for _, helpArgs := range [][]string{
				{"app", "--help"},
				{"app", "publish", "--help"},
				{"app", "publish", zipPath, "--help"},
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
				{"app", "publish"},
				{"app", "publish", zipPath, "--no-such-flag"},
				{"app", "publish", zipPath, "--arch", "mips"},
				{"app", "publish", zipPath, "extra-arg"},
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
			runID := "app-agent-" + level
			writeInteractiveRun(runID, level, os.Getpid())
			t.Cleanup(func() { removeRun(runID) })
			assertPublishRefused(t, "Agent "+runID+"（自主级别 "+level+"）无权执行 argo app publish")
		})
	}

	// Case C: Full-autonomy interactive Agent & full-autonomy background task.
	t.Run("full-agent-and-full-task-refused", func(t *testing.T) {
		writeInteractiveRun("app-agent-full", providers.AutonomyFull, os.Getpid())
		t.Cleanup(func() { removeRun("app-agent-full") })
		assertPublishRefused(t, "Agent app-agent-full 不能直接执行 argo app publish")
		removeRun("app-agent-full")

		writeTaskMeta("app-task-full", providers.AutonomyFull)
		t.Setenv("LOOM_TASK_ID", "app-task-full")
		assertPublishRefused(t, "后台任务 app-task-full 不能直接执行 argo app publish")
	})

	// Case D: Unmanaged / external Agent detected by live daemon ControlGate.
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
		assertPublishRefused(t, "Agent 终端不能直接执行该操作")
	})

	// Case E: Claiming the corrupt task record fails closed (BG55-02).
	t.Run("corrupt-claimed-task-fails-closed", func(t *testing.T) {
		t.Setenv("LOOM_TASK_ID", "unrelated-corrupt")
		assertPublishRefused(t, "无法校验任务权限（argo app publish）")
	})

	// Case F: Offline unaffiliated human operator succeeds even with unrelated
	// corrupt task record present (BG55-02), and verify remains ungated.
	t.Run("offline-human-operator-succeeds", func(t *testing.T) {
		var out bytes.Buffer
		if err := appCommand([]string{"publish", zipPath}, &out); err != nil {
			t.Fatalf("offline human app publish failed: %v", err)
		}
		if !strings.Contains(out.String(), "已发布 Argo 更新包（arm64）") {
			t.Fatalf("unexpected publish output: %q", out.String())
		}
		m, err := appupdate.Latest("arm64")
		if err != nil || m.Build != "9001" {
			t.Fatalf("published manifest = (%+v, %v), want build 9001", m, err)
		}
		out.Reset()
		if err := appCommand([]string{"verify", "--arch", "arm64"}, &out); err != nil {
			t.Fatalf("app verify failed: %v", err)
		}
	})
}

func TestTaskWorktreeMergeRacePickCLIEnforceAutonomyExitCodes(t *testing.T) {
	if isolate(t) {
		return
	}
	base := cliHome(t)
	for _, key := range []string{"LOOM_TASK_ID", "LOOM_RUN_ID", "LOOM_TERMINAL_ID"} {
		t.Setenv(key, "")
	}
	t.Setenv("SHELL", "/bin/sh")
	for _, k := range []string{"GIT_AUTHOR_NAME", "GIT_COMMITTER_NAME"} {
		t.Setenv(k, "fixture")
	}
	for _, k := range []string{"GIT_AUTHOR_EMAIL", "GIT_COMMITTER_EMAIL"} {
		t.Setenv(k, "fixture@example.invalid")
	}

	repo, wt, _ := cliWorktreeFixture(t, base)
	archiveMarker := filepath.Join(base, "archive-ran")
	if _, err := worktreesetup.SaveConfig(repo, worktreesetup.Config{
		Archive: "echo ARCHIVE > '" + archiveMarker + "'",
	}); err != nil {
		t.Fatal(err)
	}

	// Seed a restricted interactive Agent matching os.Getpid().
	runID := "cli-ro-agent"
	if err := store.Create(model.Manifest{
		Version: 1, ID: runID, Created: time.Now().UTC(), CWD: repo,
		Profile:  model.Profile{Engine: "claude", Command: "claude", Name: "Claude Code"},
		Autonomy: providers.AutonomyReadonly,
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if d, err := store.Dir(runID); err == nil {
			_ = os.RemoveAll(d)
		}
	})
	if err := store.Write(runID, "runtime.json", model.Runtime{PID: os.Getpid(), ProcessStart: providers.ProcessStart(os.Getpid()), Started: time.Now()}); err != nil {
		t.Fatal(err)
	}

	// --help still exits 0 and bad usage exits 2 BEFORE provider cap refusal.
	for _, helpArgs := range [][]string{
		{"task", "worktree", "--help"},
		{"task", "worktree", "remove", "--help"},
		{"task", "merge", "--help"},
		{"task", "race", "pick", "--help"},
	} {
		err := run(helpArgs)
		if err != nil && !errors.Is(err, flag.ErrHelp) {
			t.Fatalf("help %v: %v", helpArgs, err)
		}
		if code := commandExitCode(err); code != 0 {
			t.Fatalf("help %v exit %d, want 0", helpArgs, code)
		}
	}
	for _, badArgs := range [][]string{
		{"task", "worktree"},
		{"task", "worktree", "remove"},
		{"task", "merge", "some-id"},
		{"task", "race", "pick", "only-one"},
		{"task", "race", "pick", "r1", "a", "--into", wt},
	} {
		err := run(badArgs)
		if code := commandExitCode(err); code != control.CodeUsage {
			t.Fatalf("bad usage %v exit %d (err=%v), want 2", badArgs, code, err)
		}
	}

	// Cap refusals exit 1 (CodeFailed) for all three CLI entrypoints and never run archive hooks.
	wantSubstr := "Agent " + runID + "（自主级别 readonly）"
	for _, cmdArgs := range [][]string{
		{"task", "worktree", "remove", "sib-task", "--ignore-occupants"},
		{"task", "merge", "sib-task", "--into", wt},
		{"task", "race", "pick", "r1", "a", "--merge", "--ignore-occupants"},
	} {
		err := run(cmdArgs)
		if err == nil || !strings.Contains(err.Error(), wantSubstr) {
			t.Fatalf("%v got %v, want %q", cmdArgs, err, wantSubstr)
		}
		if code := commandExitCode(err); code != control.CodeFailed {
			t.Fatalf("%v exit %d (err=%v), want 1", cmdArgs, code, err)
		}
	}
	if _, statErr := os.Stat(archiveMarker); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("archive hook executed on CLI cap refusal: %v", statErr)
	}
}
