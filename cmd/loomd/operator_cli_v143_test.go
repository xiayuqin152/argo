package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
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

func makeShortTempDir(t *testing.T, prefix string) string {
	t.Helper()
	var raw [2]byte
	for i := 0; i < 64; i++ {
		if _, err := rand.Read(raw[:]); err != nil {
			t.Fatal(err)
		}
		dir := filepath.Join("/tmp", prefix+hex.EncodeToString(raw[:]))
		err := os.Mkdir(dir, 0o700)
		if err == nil {
			t.Cleanup(func() { _ = os.RemoveAll(dir) })
			return dir
		}
		if !errors.Is(err, os.ErrExist) {
			t.Fatal(err)
		}
	}
	t.Fatalf("failed to allocate short temp dir under /tmp with prefix %q", prefix)
	return ""
}

func startControlServerAtDir(t *testing.T, stateDir string, register func(srv *control.Server)) {
	t.Helper()
	rawSock := filepath.Join(stateDir, "control.sock")
	sock, err := paths.EnsureSocketPath(rawSock)
	if err != nil {
		t.Fatal(err)
	}
	srv := control.NewServer()
	register(srv)
	if err := srv.Listen(sock); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		srv.Close()
		if sock != rawSock {
			_ = os.Remove(filepath.Dir(sock))
		}
	})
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

	t.Run("long-state-dir-with-fresh-short-tmpdir-recreates-alias-without-creating-absent-dirs", func(t *testing.T) {
		base, _, _, _ := seedOperatorCLITestEnv(t)
		longXDG := filepath.Join(base, strings.Repeat("long-state-segment-", 8))
		longState := filepath.Join(longXDG, "loom")
		if err := os.MkdirAll(longState, 0o700); err != nil {
			t.Fatal(err)
		}
		rawSock := filepath.Join(longState, "control.sock")
		if len(rawSock) <= paths.SocketPathLimit() {
			t.Fatalf("test setup error: rawSock len=%d must exceed SocketPathLimit=%d", len(rawSock), paths.SocketPathLimit())
		}
		realToken := filepath.Join(longState, "token")
		if _, err := auth.LoadToken(realToken); err != nil {
			t.Fatal(err)
		}

		var calls int
		allowOperator := false
		startControlServerAtDir(t, longState, func(srv *control.Server) {
			srv.Handle("cli.operator", func(_ context.Context, _ control.Request) (any, error) {
				calls++
				if allowOperator {
					return map[string]any{"operator": true}, nil
				}
				return nil, &control.Error{Msg: "未托管 Agent 终端不能直接执行该操作", Code: control.CodeFailed}
			})
		})

		absentHome := filepath.Join(base, "absent-home-long-state")
		t.Setenv("HOME", absentHome)
		t.Setenv("XDG_STATE_HOME", longXDG)

		// Fresh short TMPDIR where <TMPDIR>/loom-<uid>-<hash> does not exist yet.
		freshTmp := makeShortTempDir(t, "s")
		t.Setenv("TMPDIR", freshTmp)
		expectedAlias, err := paths.ResolveSocketPath(rawSock)
		if err != nil {
			t.Fatalf("ResolveSocketPath(%q): %v", rawSock, err)
		}
		if !strings.HasPrefix(expectedAlias, freshTmp+string(filepath.Separator)) {
			t.Fatalf("expected alias %q to sit under fresh short TMPDIR %q", expectedAlias, freshTmp)
		}
		if _, statErr := os.Lstat(filepath.Dir(expectedAlias)); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("expected alias dir %q to be absent before CLI call, got %v", filepath.Dir(expectedAlias), statErr)
		}

		err = tokenCommand(nil)
		if err == nil || !strings.Contains(err.Error(), "未托管 Agent 终端不能直接执行该操作") {
			t.Fatalf("tokenCommand under fresh short TMPDIR = %v, want cli.operator refusal", err)
		}
		if code := commandExitCode(err); code == 0 {
			t.Fatalf("tokenCommand exit code = %d, want non-zero (err=%v)", code, err)
		}
		if calls != 1 {
			t.Fatalf("cli.operator calls = %d, want 1", calls)
		}
		if _, statErr := os.Stat(absentHome); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("requireOperatorCLI created absent HOME %q: %v", absentHome, statErr)
		}

		// Verify requireDaemon=true (`argo digest`) also connects cleanly from a fresh short TMPDIR.
		freshTmpDigest := makeShortTempDir(t, "d")
		t.Setenv("TMPDIR", freshTmpDigest)
		digestAlias, err := paths.ResolveSocketPath(rawSock)
		if err != nil {
			t.Fatalf("ResolveSocketPath(%q) for digest: %v", rawSock, err)
		}
		if !strings.HasPrefix(digestAlias, freshTmpDigest+string(filepath.Separator)) {
			t.Fatalf("expected digest alias %q under %q", digestAlias, freshTmpDigest)
		}
		if _, statErr := os.Lstat(filepath.Dir(digestAlias)); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("expected digest alias dir %q absent before call, got %v", filepath.Dir(digestAlias), statErr)
		}
		err = requireOperatorCLI("argo digest", true, "每日复盘聚合全机跨工作区数据，仅允许用户交互终端直接执行")
		if err == nil || !strings.Contains(err.Error(), "未托管 Agent 终端不能直接执行该操作") {
			t.Fatalf("requireOperatorCLI(argo digest) denied check = %v, want cli.operator refusal", err)
		}
		if calls != 2 {
			t.Fatalf("cli.operator calls after denied digest = %d, want 2", calls)
		}
		allowOperator = true
		if err := requireOperatorCLI("argo digest", true, ""); err != nil {
			t.Fatalf("requireOperatorCLI(argo digest) allowed check failed: %v", err)
		}
		if calls != 3 {
			t.Fatalf("cli.operator calls after allowed digest = %d, want 3", calls)
		}
		if _, statErr := os.Stat(absentHome); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("requireOperatorCLI(argo digest) created absent HOME %q: %v", absentHome, statErr)
		}

		// Also verify forged absent XDG_STATE_HOME + --token-file pointing at longState
		// neither creates the forged XDG dir nor bypasses cli.operator under a fresh TMPDIR.
		allowOperator = false
		forgedXDG := filepath.Join(base, "absent-forged-xdg-long")
		t.Setenv("XDG_STATE_HOME", forgedXDG)
		freshTmpForged := makeShortTempDir(t, "f")
		t.Setenv("TMPDIR", freshTmpForged)
		err = tokenCommand([]string{"--token-file", realToken})
		if err == nil || !strings.Contains(err.Error(), "未托管 Agent 终端不能直接执行该操作") {
			t.Fatalf("tokenCommand(--token-file longState) under fresh TMPDIR = %v, want refusal", err)
		}
		if code := commandExitCode(err); code == 0 {
			t.Fatalf("tokenCommand exit code = %d, want non-zero", code)
		}
		if calls != 4 {
			t.Fatalf("cli.operator calls = %d, want 4", calls)
		}
		if _, statErr := os.Stat(forgedXDG); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("requireOperatorCLI created absent forged XDG_STATE_HOME %q: %v", forgedXDG, statErr)
		}
		if _, statErr := os.Stat(absentHome); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("requireOperatorCLI created absent HOME %q: %v", absentHome, statErr)
		}

		// Non-existent short TMPDIR must fail closed instead of returning an absent dialPath.
		missingTmp := makeShortTempDir(t, "z")
		if err := os.Remove(missingTmp); err != nil {
			t.Fatal(err)
		}
		t.Setenv("TMPDIR", missingTmp)
		err = tokenCommand([]string{"--token-file", realToken})
		if err == nil {
			t.Fatal("tokenCommand bypassed cli.operator when short TMPDIR did not exist")
		}
		if code := commandExitCode(err); code == 0 {
			t.Fatalf("tokenCommand exit code on missing TMPDIR = %d, want non-zero", code)
		}
		if calls != 4 {
			t.Fatalf("cli.operator calls after missing-TMPDIR fail-closed = %d, want 4", calls)
		}
	})

	t.Run("short-symlink-to-long-canonical-state-dir-enforces-cli-operator", func(t *testing.T) {
		base, _, _, _ := seedOperatorCLITestEnv(t)
		longXDG := filepath.Join(base, strings.Repeat("long-canonical-state-", 8))
		longState := filepath.Join(longXDG, "loom")
		if err := os.MkdirAll(longState, 0o700); err != nil {
			t.Fatal(err)
		}
		canonicalSock := filepath.Join(longState, "control.sock")
		if len(canonicalSock) <= paths.SocketPathLimit() {
			t.Fatalf("test setup error: canonicalSock len=%d must exceed SocketPathLimit=%d", len(canonicalSock), paths.SocketPathLimit())
		}
		if _, err := auth.LoadToken(filepath.Join(longState, "token")); err != nil {
			t.Fatal(err)
		}

		shortRoot := makeShortTempDir(t, "l")
		shortXDG := filepath.Join(shortRoot, "x")
		if err := os.Symlink(longXDG, shortXDG); err != nil {
			t.Fatal(err)
		}
		shortLoom := filepath.Join(shortXDG, "loom")
		shortSock := filepath.Join(shortLoom, "control.sock")
		if len(shortSock) > paths.SocketPathLimit() {
			t.Fatalf("test setup error: shortSock len=%d must fit SocketPathLimit=%d", len(shortSock), paths.SocketPathLimit())
		}

		// Start the live control server through the short symlink (<= SocketPathLimit)
		// via paths.EnsureSocketPath so daemon startup binds shortSock directly and
		// never creates a <TMPDIR>/loom-<uid>-<hash> alias for longState.
		aliasTmp := makeShortTempDir(t, "a")
		t.Setenv("TMPDIR", aliasTmp)
		var calls int
		startControlServerAtDir(t, shortLoom, func(srv *control.Server) {
			srv.Handle("cli.operator", func(_ context.Context, _ control.Request) (any, error) {
				calls++
				return nil, &control.Error{Msg: "未托管 Agent 终端不能直接执行该操作", Code: control.CodeFailed}
			})
		})

		expectedAlias, err := paths.ResolveSocketPath(canonicalSock)
		if err != nil {
			t.Fatalf("ResolveSocketPath(%q): %v", canonicalSock, err)
		}
		if !strings.HasPrefix(expectedAlias, aliasTmp+string(filepath.Separator)) {
			t.Fatalf("expected alias %q under %q", expectedAlias, aliasTmp)
		}
		if _, statErr := os.Lstat(filepath.Dir(expectedAlias)); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("expected no alias symlink before CLI call, got %v", statErr)
		}

		absentHome := filepath.Join(base, "absent-home-short-link")
		absentXDG := filepath.Join(base, "absent-xdg-short-link")
		t.Setenv("HOME", absentHome)
		t.Setenv("XDG_STATE_HOME", absentXDG)

		// Case 1: --token-file <short>/loom/token under forged absent XDG_STATE_HOME.
		err = tokenCommand([]string{"--token-file", filepath.Join(shortLoom, "token")})
		if err == nil || !strings.Contains(err.Error(), "未托管 Agent 终端不能直接执行该操作") {
			t.Fatalf("tokenCommand(--token-file <short>/loom/token) = %v, want cli.operator refusal", err)
		}
		if code := commandExitCode(err); code == 0 {
			t.Fatalf("tokenCommand exit code = %d, want non-zero", code)
		}
		if calls != 1 {
			t.Fatalf("cli.operator calls (short path) = %d, want 1", calls)
		}
		if _, statErr := os.Stat(absentXDG); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("requireOperatorCLI created absent XDG %q: %v", absentXDG, statErr)
		}
		if _, statErr := os.Stat(absentHome); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("requireOperatorCLI created absent HOME %q: %v", absentHome, statErr)
		}

		// Case 2: --token-file <short>/loom/token when XDG_STATE_HOME points at the long
		// canonical parent so canonical dedup probes longState (which still has no alias).
		if _, statErr := os.Lstat(filepath.Dir(expectedAlias)); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("short-path dial unexpectedly created alias %q: %v", filepath.Dir(expectedAlias), statErr)
		}
		t.Setenv("XDG_STATE_HOME", longXDG)
		calls = 0
		err = tokenCommand([]string{"--token-file", filepath.Join(shortLoom, "token")})
		if err == nil || !strings.Contains(err.Error(), "未托管 Agent 终端不能直接执行该操作") {
			t.Fatalf("tokenCommand(--token-file <short>/loom/token with canonical XDG) = %v, want refusal", err)
		}
		if code := commandExitCode(err); code == 0 {
			t.Fatalf("tokenCommand exit code = %d, want non-zero", code)
		}
		if calls != 1 {
			t.Fatalf("cli.operator calls (canonical XDG) = %d, want 1", calls)
		}

		// Case 3: --token-file <short_token_symlink> pointing to <short>/loom/token with
		// forged absent XDG_STATE_HOME and a fresh TMPDIR (no alias exists yet), so
		// resolvePathParentDir resolves directly to longState (>107B).
		tokLink := filepath.Join(shortRoot, "tok-link")
		if err := os.Symlink(filepath.Join(shortLoom, "token"), tokLink); err != nil {
			t.Fatal(err)
		}
		freshAliasTmp := makeShortTempDir(t, "b")
		t.Setenv("TMPDIR", freshAliasTmp)
		t.Setenv("XDG_STATE_HOME", absentXDG)
		expectedAlias2, err := paths.ResolveSocketPath(canonicalSock)
		if err != nil {
			t.Fatalf("ResolveSocketPath(%q) in fresh TMPDIR: %v", canonicalSock, err)
		}
		if _, statErr := os.Lstat(filepath.Dir(expectedAlias2)); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("expected no alias symlink before symlinked --token-file call, got %v", statErr)
		}
		calls = 0
		err = tokenCommand([]string{"--token-file", tokLink})
		if err == nil || !strings.Contains(err.Error(), "未托管 Agent 终端不能直接执行该操作") {
			t.Fatalf("tokenCommand(--token-file <short_token_symlink>) = %v, want refusal", err)
		}
		if code := commandExitCode(err); code == 0 {
			t.Fatalf("tokenCommand exit code = %d, want non-zero", code)
		}
		if calls != 1 {
			t.Fatalf("cli.operator calls (short token symlink) = %d, want 1", calls)
		}
		if _, statErr := os.Stat(absentXDG); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("requireOperatorCLI created absent XDG %q: %v", absentXDG, statErr)
		}
		if _, statErr := os.Stat(absentHome); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("requireOperatorCLI created absent HOME %q: %v", absentHome, statErr)
		}
	})
}
