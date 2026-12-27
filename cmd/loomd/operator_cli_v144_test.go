package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"loom/internal/auth"
	"loom/internal/control"
)

// Regression for cmd-requireoperatorcli-required-daemon-skips-candidate-sockets-and-digest-token-file:
// `argo digest` and `argo digest send` must pass *tokenFile to
// requireOperatorCLIWithTargets, and requireDaemon==true must enforce cli.operator
// on the primary target daemon (no legacy fallback) AND probe every other live
// candidate socket in operatorCandidateStateDirs so a forged XDG_STATE_HOME with
// a dummy control.sock returning {"operator":true} cannot bypass the real daemon.
func TestRequireOperatorCLIDaemonModeProbesCandidateSocketsAndDigestTokenFile(t *testing.T) {
	if isolate(t) {
		return
	}

	startFakeDigestHTTP := func(t *testing.T) (port int, hits *int) {
		t.Helper()
		var n int
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n++
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/api/timezone":
				_ = json.NewEncoder(w).Encode(map[string]string{"timezone": "UTC"})
			default:
				_ = json.NewEncoder(w).Encode(map[string]any{"markdown": "# ok\n", "skipped": "empty"})
			}
		}))
		t.Cleanup(ts.Close)
		u, err := url.Parse(ts.URL)
		if err != nil {
			t.Fatal(err)
		}
		p, err := strconv.Atoi(u.Port())
		if err != nil {
			t.Fatal(err)
		}
		return p, &n
	}

	t.Run("dummy-xdg-socket-with-real-token-file-blocked-on-digest-and-digest-send", func(t *testing.T) {
		base, _, _, _ := seedOperatorCLITestEnv(t)
		port, httpHits := startFakeDigestHTTP(t)

		realState := filepath.Join(base, "real-daemon", "loom")
		if err := os.MkdirAll(realState, 0o700); err != nil {
			t.Fatal(err)
		}
		realToken := filepath.Join(realState, "token")
		if _, err := auth.LoadToken(realToken); err != nil {
			t.Fatal(err)
		}
		var realCalls int
		startControlServerAtDir(t, realState, func(srv *control.Server) {
			srv.Handle("cli.operator", func(_ context.Context, _ control.Request) (any, error) {
				realCalls++
				return nil, &control.Error{Msg: "Agent 终端不能直接执行该操作", Code: control.CodeFailed}
			})
		})

		// Forged XDG_STATE_HOME with attacker's dummy control.sock returning {"operator":true}.
		forgedXDG := filepath.Join(base, "forged-xdg")
		forgedState := filepath.Join(forgedXDG, "loom")
		if err := os.MkdirAll(forgedState, 0o700); err != nil {
			t.Fatal(err)
		}
		startControlServerAtDir(t, forgedState, func(srv *control.Server) {
			srv.Handle("cli.operator", func(_ context.Context, _ control.Request) (any, error) {
				return map[string]any{"operator": true}, nil
			})
		})
		t.Setenv("XDG_STATE_HOME", forgedXDG)
		t.Setenv("HOME", filepath.Join(base, "isolated-home"))

		for _, tc := range []struct {
			name string
			args []string
		}{
			{"digest", []string{"--port", strconv.Itoa(port), "--token-file", realToken}},
			{"digest send", []string{"send", "--port", strconv.Itoa(port), "--token-file", realToken}},
		} {
			err := digestCommand(tc.args)
			if err == nil || !strings.Contains(err.Error(), "Agent 终端不能直接执行该操作") {
				t.Fatalf("%s bypassed real daemon via dummy XDG control.sock: %v", tc.name, err)
			}
		}
		if realCalls != 2 {
			t.Fatalf("real daemon cli.operator calls = %d, want 2", realCalls)
		}
		if *httpHits != 0 {
			t.Fatalf("digest HTTP endpoint hit %d times despite operator refusal", *httpHits)
		}
	})

	t.Run("dummy-xdg-socket-with-symlinked-token-or-pid-still-probes-real-daemon", func(t *testing.T) {
		base, _, _, _ := seedOperatorCLITestEnv(t)
		port, httpHits := startFakeDigestHTTP(t)

		realState := filepath.Join(base, "real-sym-state", "loom")
		if err := os.MkdirAll(realState, 0o700); err != nil {
			t.Fatal(err)
		}
		realToken := filepath.Join(realState, "token")
		if _, err := auth.LoadToken(realToken); err != nil {
			t.Fatal(err)
		}
		var realCalls int
		startControlServerAtDir(t, realState, func(srv *control.Server) {
			srv.Handle("cli.operator", func(_ context.Context, _ control.Request) (any, error) {
				realCalls++
				return nil, &control.Error{Msg: "未托管 Agent 终端不能直接执行该操作", Code: control.CodeFailed}
			})
		})

		// Forged XDG_STATE_HOME has dummy control.sock returning {"operator":true} AND symlinked token.
		forgedXDG := filepath.Join(base, "forged-sym-xdg")
		forgedState := filepath.Join(forgedXDG, "loom")
		if err := os.MkdirAll(forgedState, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(realToken, filepath.Join(forgedState, "token")); err != nil {
			t.Fatal(err)
		}
		startControlServerAtDir(t, forgedState, func(srv *control.Server) {
			srv.Handle("cli.operator", func(_ context.Context, _ control.Request) (any, error) {
				return map[string]any{"operator": true}, nil
			})
		})
		t.Setenv("XDG_STATE_HOME", forgedXDG)
		t.Setenv("HOME", filepath.Join(base, "empty-home"))

		for _, tc := range []struct {
			name string
			args []string
		}{
			{"digest", []string{"--port", strconv.Itoa(port)}},
			{"digest send", []string{"send", "--port", strconv.Itoa(port)}},
		} {
			err := digestCommand(tc.args)
			if err == nil || !strings.Contains(err.Error(), "未托管 Agent 终端不能直接执行该操作") {
				t.Fatalf("%s bypassed symlinked real daemon via dummy control.sock: %v", tc.name, err)
			}
		}
		if realCalls != 2 {
			t.Fatalf("real daemon cli.operator calls = %d, want 2", realCalls)
		}
		if *httpHits != 0 {
			t.Fatalf("digest HTTP endpoint hit %d times despite operator refusal", *httpHits)
		}
	})

	t.Run("dummy-xdg-socket-still-probes-default-home-live-daemon", func(t *testing.T) {
		base, _, _, _ := seedOperatorCLITestEnv(t)
		homeState := filepath.Join(os.Getenv("HOME"), ".local", "state", "loom")
		if err := os.MkdirAll(homeState, 0o700); err != nil {
			t.Fatal(err)
		}
		var homeCalls int
		startControlServerAtDir(t, homeState, func(srv *control.Server) {
			srv.Handle("cli.operator", func(_ context.Context, _ control.Request) (any, error) {
				homeCalls++
				return nil, &control.Error{Msg: "后台任务不能直接执行该操作", Code: control.CodeFailed}
			})
		})

		forgedXDG := filepath.Join(base, "forged-home-check-xdg")
		forgedState := filepath.Join(forgedXDG, "loom")
		if err := os.MkdirAll(forgedState, 0o700); err != nil {
			t.Fatal(err)
		}
		startControlServerAtDir(t, forgedState, func(srv *control.Server) {
			srv.Handle("cli.operator", func(_ context.Context, _ control.Request) (any, error) {
				return map[string]any{"operator": true}, nil
			})
		})
		t.Setenv("XDG_STATE_HOME", forgedXDG)

		err := requireOperatorCLIWithTargets("argo digest", true, "仅允许用户交互终端直接执行")
		if err == nil || !strings.Contains(err.Error(), "后台任务不能直接执行该操作") {
			t.Fatalf("requireDaemon=true skipped $HOME/.local/state/loom socket: %v", err)
		}
		if homeCalls != 1 {
			t.Fatalf("home daemon cli.operator calls = %d, want 1", homeCalls)
		}
	})

	t.Run("explicit-token-file-without-primary-control-sock-fails-closed", func(t *testing.T) {
		base, _, _, _ := seedOperatorCLITestEnv(t)
		copiedDir := filepath.Join(base, "copied-token-dir")
		if err := os.MkdirAll(copiedDir, 0o700); err != nil {
			t.Fatal(err)
		}
		copiedToken := filepath.Join(copiedDir, "token")
		if _, err := auth.LoadToken(copiedToken); err != nil {
			t.Fatal(err)
		}
		// 1) Absent XDG_STATE_HOME + copied token without control.sock fails closed.
		t.Setenv("XDG_STATE_HOME", filepath.Join(base, "absent-copy-xdg"))
		t.Setenv("HOME", filepath.Join(base, "absent-home-copy"))

		err := requireOperatorCLIWithTargets("argo digest", true, "", copiedToken)
		if err == nil || !strings.Contains(err.Error(), "控制服务未运行") {
			t.Fatalf("copied --token-file without primary control.sock = %v, want daemon-not-running error", err)
		}

		// 2) Even if forged XDG_STATE_HOME has a dummy control.sock returning
		// {"operator":true}, a live real daemon at $HOME/.local/state/loom still rejects.
		realHome := filepath.Join(base, "real-home-copy")
		homeState := filepath.Join(realHome, ".local", "state", "loom")
		if err := os.MkdirAll(homeState, 0o700); err != nil {
			t.Fatal(err)
		}
		startControlServerAtDir(t, homeState, func(srv *control.Server) {
			srv.Handle("cli.operator", func(_ context.Context, _ control.Request) (any, error) {
				return nil, &control.Error{Msg: "Agent 终端不能直接执行该操作", Code: control.CodeFailed}
			})
		})
		forgedXDG := filepath.Join(base, "forged-copy-xdg")
		forgedState := filepath.Join(forgedXDG, "loom")
		if err := os.MkdirAll(forgedState, 0o700); err != nil {
			t.Fatal(err)
		}
		startControlServerAtDir(t, forgedState, func(srv *control.Server) {
			srv.Handle("cli.operator", func(_ context.Context, _ control.Request) (any, error) {
				return map[string]any{"operator": true}, nil
			})
		})
		t.Setenv("XDG_STATE_HOME", forgedXDG)
		t.Setenv("HOME", realHome)

		err = requireOperatorCLIWithTargets("argo digest", true, "", copiedToken)
		if err == nil || !strings.Contains(err.Error(), "Agent 终端不能直接执行该操作") {
			t.Fatalf("forged XDG + copied --token-file bypassed real $HOME daemon: %v", err)
		}
	})

	t.Run("human-operator-with-explicit-token-file-dedups-and-no-legacy-fallback", func(t *testing.T) {
		base, _, _, _ := seedOperatorCLITestEnv(t)
		realState := filepath.Join(base, "human-real-state", "loom")
		if err := os.MkdirAll(realState, 0o700); err != nil {
			t.Fatal(err)
		}
		realToken := filepath.Join(realState, "token")
		if _, err := auth.LoadToken(realToken); err != nil {
			t.Fatal(err)
		}
		tokLink := filepath.Join(base, "human-token-link")
		if err := os.Symlink(realToken, tokLink); err != nil {
			t.Fatal(err)
		}

		// 1) Legacy daemon on primary target must NOT fall back when requireDaemon==true.
		startControlServerAtDir(t, realState, func(srv *control.Server) {
			srv.Handle("cli.context", func(_ context.Context, _ control.Request) (any, error) {
				return map[string]any{"run": "", "terminal": "", "task": ""}, nil
			})
		})
		absentHome := filepath.Join(base, "absent-human-home")
		t.Setenv("HOME", absentHome)
		t.Setenv("XDG_STATE_HOME", filepath.Join(base, "human-real-state"))
		if err := requireOperatorCLIWithTargets("argo digest", true, "", tokLink); err == nil || !strings.Contains(err.Error(), "cli.operator") {
			t.Fatalf("requireDaemon=true with --token-file fell back on legacy daemon: %v", err)
		}

		// 2) Current daemon returning {"operator":true} succeeds with exactly 1 deduplicated RPC.
		var calls int
		startControlServerAtDir(t, realState, func(srv *control.Server) {
			srv.Handle("cli.operator", func(_ context.Context, _ control.Request) (any, error) {
				calls++
				return map[string]any{"operator": true}, nil
			})
		})
		if err := requireOperatorCLIWithTargets("argo digest", true, "", tokLink); err != nil {
			t.Fatalf("human operator with symlinked --token-file rejected: %v", err)
		}
		if calls != 1 {
			t.Fatalf("cli.operator calls = %d, want 1 (canonical dedup)", calls)
		}
		if _, statErr := os.Stat(absentHome); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("requireOperatorCLIWithTargets created absent HOME: %v", statErr)
		}
	})
}
