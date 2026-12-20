package main

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"loom/internal/auth"
	"loom/internal/control"
	"loom/internal/paths"
)

func startControlServerAtDir(t *testing.T, stateDir string, register func(srv *control.Server)) {
	t.Helper()
	sock, err := paths.EnsureSocketPath(filepath.Join(stateDir, "control.sock"))
	if err != nil {
		t.Fatal(err)
	}
	srv := control.NewServer()
	register(srv)
	if err := srv.Listen(sock); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close() })
}

// Regression for cmd-requireoperatorcli-xdg-state-home-skips-cli-operator:
// Forging XDG_STATE_HOME to an empty directory (or symlinking state files while
// omitting control.sock, or pointing --token-file at the real state dir) must
// still discover and enforce cli.operator on the real live control.sock without
// creating absent directories or double-calling the same canonical socket.
func TestRequireOperatorCLIDiscoversLiveControlSocketAcrossForgedXDGStateHome(t *testing.T) {
	if isolate(t) {
		return
	}

	t.Run("forged-xdg-state-home-still-queries-default-home-and-token-file-sockets", func(t *testing.T) {
		base, _, _, _ := seedOperatorCLITestEnv(t)
		homeState := filepath.Join(os.Getenv("HOME"), ".local", "state", "loom")
		if err := os.MkdirAll(homeState, 0o700); err != nil {
			t.Fatal(err)
		}
		realTokenPath := filepath.Join(homeState, "token")
		if _, err := auth.LoadToken(realTokenPath); err != nil {
			t.Fatal(err)
		}
		var calls int
		startControlServerAtDir(t, homeState, func(srv *control.Server) {
			srv.Handle("cli.operator", func(_ context.Context, req control.Request) (any, error) {
				calls++
				return nil, &control.Error{Msg: "未托管 Agent 终端不能直接执行该操作", Code: control.CodeFailed}
			})
		})

		// Forge XDG_STATE_HOME to an absent directory; requireOperatorCLI must
		// NOT create it and MUST still dial $HOME/.local/state/loom/control.sock.
		forgedXDG := filepath.Join(base, "absent-forged-xdg")
		t.Setenv("XDG_STATE_HOME", forgedXDG)

		err := tokenCommand([]string{"--token-file", realTokenPath})
		if err == nil || !strings.Contains(err.Error(), "未托管 Agent 终端不能直接执行该操作") {
			t.Fatalf("tokenCommand under forged XDG_STATE_HOME = %v, want cli.operator refusal", err)
		}
		if calls != 1 {
			t.Fatalf("cli.operator calls = %d, want 1 (canonical dedup across --token-file and $HOME/.local/state/loom)", calls)
		}
		if _, statErr := os.Stat(forgedXDG); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("requireOperatorCLI created absent forged XDG_STATE_HOME: %v", statErr)
		}

		// Other offline-capable operator CLIs (without --token-file) also probe $HOME/.local/state/loom.
		err = requireOperatorCLI("argo install", false, "")
		if err == nil || !strings.Contains(err.Error(), "未托管 Agent 终端不能直接执行该操作") {
			t.Fatalf("requireOperatorCLI(argo install) under forged XDG_STATE_HOME = %v, want refusal", err)
		}
		if calls != 2 {
			t.Fatalf("cli.operator calls = %d, want 2", calls)
		}
	})

	t.Run("forged-both-home-and-xdg-with-symlinked-token-file-and-legacy-fallback", func(t *testing.T) {
		base, _, _, _ := seedOperatorCLITestEnv(t)
		realState := filepath.Join(base, "real-daemon-state", "loom")
		if err := os.MkdirAll(realState, 0o700); err != nil {
			t.Fatal(err)
		}
		realToken := filepath.Join(realState, "token")
		if _, err := auth.LoadToken(realToken); err != nil {
			t.Fatal(err)
		}
		tokenLink := filepath.Join(base, "token-link")
		if err := os.Symlink(realToken, tokenLink); err != nil {
			t.Fatal(err)
		}
		// Simulate a legacy pre-v1.0.136 daemon registering cli.context only.
		startControlServerAtDir(t, realState, func(srv *control.Server) {
			srv.Handle("cli.context", func(_ context.Context, _ control.Request) (any, error) {
				return map[string]any{"run": "", "terminal": "", "task": "", "external": map[string]any{"session": "ext-1"}}, nil
			})
		})

		t.Setenv("HOME", filepath.Join(base, "empty-home"))
		t.Setenv("XDG_STATE_HOME", filepath.Join(base, "empty-xdg"))

		err := tokenCommand([]string{"--token-file", tokenLink})
		if err == nil || !strings.Contains(err.Error(), "外部托管 Agent 会话不能直接执行 argo token") {
			t.Fatalf("tokenCommand with symlinked --token-file against legacy daemon = %v, want external refusal", err)
		}
	})

	t.Run("symlinked-state-files-omitting-control-sock-still-discover-real-socket", func(t *testing.T) {
		base, _, _, _ := seedOperatorCLITestEnv(t)
		realState := filepath.Join(base, "real-state", "loom")
		if err := os.MkdirAll(realState, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(realState, "workspaces.json"), []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
		startControlServerAtDir(t, realState, func(srv *control.Server) {
			srv.Handle("cli.operator", func(_ context.Context, _ control.Request) (any, error) {
				return nil, &control.Error{Msg: "Agent 终端不能直接执行该操作", Code: control.CodeFailed}
			})
		})

		fakeXDG := filepath.Join(base, "fake-xdg")
		fakeLoom := filepath.Join(fakeXDG, "loom")
		if err := os.MkdirAll(fakeLoom, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(realState, "workspaces.json"), filepath.Join(fakeLoom, "workspaces.json")); err != nil {
			t.Fatal(err)
		}
		t.Setenv("HOME", filepath.Join(base, "other-home"))
		t.Setenv("XDG_STATE_HOME", fakeXDG)

		err := requireOperatorCLI("argo worktree remove", false, "")
		if err == nil || !strings.Contains(err.Error(), "Agent 终端不能直接执行该操作") {
			t.Fatalf("symlink-mirror state dir bypassed cli.operator: %v", err)
		}
	})

	t.Run("stale-control-sock-in-forged-xdg-still-probes-live-home-socket", func(t *testing.T) {
		base, _, _, _ := seedOperatorCLITestEnv(t)
		homeState := filepath.Join(os.Getenv("HOME"), ".local", "state", "loom")
		var seenAction string
		startControlServerAtDir(t, homeState, func(srv *control.Server) {
			srv.Handle("cli.operator", func(_ context.Context, req control.Request) (any, error) {
				var p struct {
					Action string `json:"action"`
				}
				_ = json.Unmarshal(req.Params, &p)
				seenAction = p.Action
				return nil, &control.Error{Msg: "Agent 终端不能直接执行该操作", Code: control.CodeFailed}
			})
		})

		fakeXDG := filepath.Join(base, "stale-xdg")
		fakeLoom := filepath.Join(fakeXDG, "loom")
		if err := os.MkdirAll(fakeLoom, 0o700); err != nil {
			t.Fatal(err)
		}
		// Create and immediately close a unix listener to leave a stale socket (ECONNREFUSED).
		staleSock, err := paths.EnsureSocketPath(filepath.Join(fakeLoom, "control.sock"))
		if err != nil {
			t.Fatal(err)
		}
		ln, err := net.Listen("unix", staleSock)
		if err != nil {
			t.Fatal(err)
		}
		_ = ln.Close()
		if _, statErr := os.Stat(staleSock); errors.Is(statErr, os.ErrNotExist) {
			// On Linux, closing a net.UnixListener unlinks the socket; create an unbound file
			// whose dial returns ECONNREFUSED to simulate a dead process's stale socket.
			if err := os.WriteFile(filepath.Join(fakeLoom, "control.sock"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}

		t.Setenv("XDG_STATE_HOME", fakeXDG)
		err = requireOperatorCLI("argo stop", false, "")
		if err == nil || !strings.Contains(err.Error(), "Agent 终端不能直接执行该操作") {
			t.Fatalf("stale socket in forged XDG_STATE_HOME skipped live home socket: %v", err)
		}
		if seenAction != "argo stop" {
			t.Fatalf("cli.operator action = %q, want \"argo stop\"", seenAction)
		}
	})

	t.Run("canonical-dedup-calls-cli-operator-once-for-matching-xdg-home-and-token", func(t *testing.T) {
		base, _, _, _ := seedOperatorCLITestEnv(t)
		homeState := filepath.Join(os.Getenv("HOME"), ".local", "state", "loom")
		if err := os.MkdirAll(homeState, 0o700); err != nil {
			t.Fatal(err)
		}
		realToken := filepath.Join(homeState, "token")
		if _, err := auth.LoadToken(realToken); err != nil {
			t.Fatal(err)
		}
		var calls int
		startControlServerAtDir(t, homeState, func(srv *control.Server) {
			srv.Handle("cli.operator", func(_ context.Context, _ control.Request) (any, error) {
				calls++
				return map[string]any{"operator": true}, nil
			})
		})
		stateAlias := filepath.Join(base, "state-alias")
		if err := os.Symlink(filepath.Join(os.Getenv("HOME"), ".local", "state"), stateAlias); err != nil {
			t.Fatal(err)
		}
		t.Setenv("XDG_STATE_HOME", stateAlias)

		if err := requireOperatorCLIWithTargets("argo token", false, "", realToken); err != nil {
			t.Fatalf("human operator rejected: %v", err)
		}
		if calls != 1 {
			t.Fatalf("cli.operator calls = %d, want 1", calls)
		}
	})

	t.Run("runner-scopes-fail-closed-for-operator-cli-but-keep-task-drain-exempt", func(t *testing.T) {
		seedOperatorCLITestEnv(t)
		for _, unit := range []string{"argo-runner-drain-1.scope", "loom-runner-t1-2.scope"} {
			t.Run(unit, func(t *testing.T) {
				orig := peerTaskScope
				peerTaskScope = func(int) string { return unit }
				t.Cleanup(func() { peerTaskScope = orig })

				if err := requireOperatorCLI("argo token", false, "仅允许用户交互终端执行"); err == nil || !strings.Contains(err.Error(), "后台任务执行器（"+unit+"）不能直接执行 argo token") {
					t.Fatalf("runner scope %s allowed operator CLI: %v", unit, err)
				}
				if err := checkTaskDrainCaller(); err != nil {
					t.Fatalf("runner scope %s broke checkTaskDrainCaller carve-out: %v", unit, err)
				}
			})
		}
	})
}
