package main

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/control"
)

func TestUpdateAndHCOperatorGateBlocksAllAgentsAndTasks(t *testing.T) {
	if isolate(t) {
		return
	}

	makeSentinel := func(t *testing.T) (sentinel, marker string) {
		t.Helper()
		dir := t.TempDir()
		marker = filepath.Join(dir, "executed.marker")
		sentinel = filepath.Join(dir, "sentinel-bin")
		if err := os.WriteFile(sentinel, []byte("#!/bin/sh\necho ran > '"+marker+"'\nexit 0\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		return sentinel, marker
	}

	assertMutatorsRefused := func(t *testing.T, sentinel, marker, wantUpdate, wantHCUpdate, wantHCRestart string) {
		t.Helper()
		if runtime.GOOS == "linux" {
			err := updateCommand([]string{"--binary", sentinel}, io.Discard)
			if err == nil || !strings.Contains(err.Error(), wantUpdate) || !strings.Contains(err.Error(), "POST /api/runtime/argo/update") {
				t.Fatalf("updateCommand(--binary) = %v, want %q + hint", err, wantUpdate)
			}
			err = updateCommand([]string{"--check", "--binary", sentinel}, io.Discard)
			if err == nil || !strings.Contains(err.Error(), wantUpdate) {
				t.Fatalf("updateCommand(--check --binary) = %v, want %q", err, wantUpdate)
			}
		}
		err := hcUpdateCommand([]string{"--from", sentinel}, io.Discard)
		if err == nil || !strings.Contains(err.Error(), wantHCUpdate) || !strings.Contains(err.Error(), "POST /api/runtime/herdr-core/update") {
			t.Fatalf("hcUpdateCommand(--from) = %v, want %q + hint", err, wantHCUpdate)
		}
		err = hcRestartCommand(nil, io.Discard)
		if err == nil || !strings.Contains(err.Error(), wantHCRestart) {
			t.Fatalf("hcRestartCommand() = %v, want %q", err, wantHCRestart)
		}
		if _, statErr := os.Stat(marker); !os.IsNotExist(statErr) {
			t.Fatalf("sentinel binary was executed despite operator gate refusal")
		}
	}

	t.Run("full-interactive-agent", func(t *testing.T) {
		base, _, _, _ := seedOperatorCLITestEnv(t)
		sentinel, marker := makeSentinel(t)
		runID := "v145-full-agent"
		if err := store.Create(model.Manifest{
			Version: 1, ID: runID, Created: time.Now().UTC(), CWD: base,
			Profile:  model.Profile{Engine: "claude", Command: "claude", Name: "Claude Code"},
			Autonomy: providers.AutonomyFull,
		}); err != nil {
			t.Fatal(err)
		}
		if err := store.Write(runID, "runtime.json", model.Runtime{
			PID: os.Getpid(), ProcessStart: providers.ProcessStart(os.Getpid()), Started: time.Now(),
		}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if d, err := store.Dir(runID); err == nil {
				_ = os.RemoveAll(d)
			}
		})
		assertMutatorsRefused(
			t, sentinel, marker,
			"Agent "+runID+" 不能直接执行 argo update",
			"Agent "+runID+" 不能直接执行 argo hc update",
			"Agent "+runID+" 不能直接执行 argo hc restart",
		)
	})

	t.Run("full-background-task", func(t *testing.T) {
		_, _, _, _ = seedOperatorCLITestEnv(t)
		sentinel, marker := makeSentinel(t)
		tasksDir, err := providers.TasksDir()
		if err != nil {
			t.Fatal(err)
		}
		taskID := "v145-full-task"
		meta := providers.TaskMeta{
			ID: taskID, TaskID: taskID, ProtocolVersion: providers.TaskProtocolVersion,
			Engine: "claude", CLI: "claude", Autonomy: providers.AutonomyFull,
			Status: providers.TaskRunning, PID: os.Getpid(),
			ProcessStart: providers.ProcessStart(os.Getpid()), Created: time.Now(),
		}
		raw, err := json.Marshal(meta)
		if err != nil {
			t.Fatal(err)
		}
		taskPath := filepath.Join(tasksDir, taskID)
		if err := os.MkdirAll(taskPath, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(taskPath, "meta.json"), raw, 0o600); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(taskPath) })
		assertMutatorsRefused(
			t, sentinel, marker,
			"后台任务 "+taskID+" 不能直接执行 argo update",
			"后台任务 "+taskID+" 不能直接执行 argo hc update",
			"后台任务 "+taskID+" 不能直接执行 argo hc restart",
		)
	})

	t.Run("unmanaged-plain-terminal-agent-and-external-hosted-agent-via-daemon-gate", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			msg  func(action string) string
		}{
			{
				name: "unmanaged-plain-terminal-agent",
				msg:  func(action string) string { return "Agent 终端不能直接执行 " + action },
			},
			{
				name: "external-hosted-agent",
				msg:  func(action string) string { return "外部托管 Agent 会话（ext-session-1）不能直接执行 " + action },
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				base, stateDir, _, _ := seedOperatorCLITestEnv(t)
				sentinel, marker := makeSentinel(t)
				homeState := filepath.Join(os.Getenv("HOME"), ".local", "state", "loom")
				if err := os.MkdirAll(homeState, 0o700); err != nil {
					t.Fatal(err)
				}
				var seenActions []string
				startControlServerAtDir(t, homeState, func(srv *control.Server) {
					srv.Handle("cli.operator", func(_ context.Context, req control.Request) (any, error) {
						var p struct {
							Action string `json:"action"`
						}
						_ = json.Unmarshal(req.Params, &p)
						seenActions = append(seenActions, p.Action)
						return nil, &control.Error{Msg: tc.msg(p.Action), Code: control.CodeFailed}
					})
				})
				_ = stateDir
				// Also verify forging XDG_STATE_HOME to an empty directory still enforces
				// cli.operator on $HOME/.local/state/loom/control.sock.
				forgedXDG := filepath.Join(base, "forged-empty-xdg")
				t.Setenv("XDG_STATE_HOME", forgedXDG)

				assertMutatorsRefused(
					t, sentinel, marker,
					tc.msg("argo update"),
					tc.msg("argo hc update"),
					tc.msg("argo hc restart"),
				)
				if _, statErr := os.Stat(forgedXDG); !os.IsNotExist(statErr) {
					t.Fatalf("operator gate created absent forged XDG_STATE_HOME: %v", statErr)
				}
				if len(seenActions) < 2 {
					t.Fatalf("expected daemon cli.operator checks, saw %v", seenActions)
				}
			})
		}
	})

	t.Run("runner-scope-refused", func(t *testing.T) {
		_, _, _, _ = seedOperatorCLITestEnv(t)
		sentinel, marker := makeSentinel(t)
		orig := peerTaskScope
		t.Cleanup(func() { peerTaskScope = orig })
		peerTaskScope = func(int) string { return "argo-runner-t1.scope" }
		assertMutatorsRefused(
			t, sentinel, marker,
			"后台任务执行器（argo-runner-t1.scope）不能直接执行 argo update",
			"后台任务执行器（argo-runner-t1.scope）不能直接执行 argo hc update",
			"后台任务执行器（argo-runner-t1.scope）不能直接执行 argo hc restart",
		)
	})
}
