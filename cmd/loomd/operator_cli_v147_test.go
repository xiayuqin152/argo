package main

import (
	"context"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"testing"

	"loom/internal/control"
)

// Regression for #6: operatorCandidateStateDirs must discover live control.sock
// even when both HOME and XDG_STATE_HOME are forged, via Darwin LocalRuntime
// state paths, sibling XDG_*_HOME and targetPaths (including `argo install --link`),
// non-boundary ancestor process env, and passwd HomeDir (outside isolated tests).
func TestRequireOperatorCLIHardenedCandidateDiscoveryV147(t *testing.T) {
	if isolate(t) {
		return
	}

	t.Run("forged-home-and-xdg-state-discovered-via-sibling-xdg-config-data-cache", func(t *testing.T) {
		for _, envKey := range []string{"XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME"} {
			t.Run(envKey, func(t *testing.T) {
				base, _, _, _ := seedOperatorCLITestEnv(t)
				realHome := filepath.Join(base, "real-home-"+envKey)
				realState := filepath.Join(realHome, ".local", "state", "loom")
				if err := os.MkdirAll(realState, 0o700); err != nil {
					t.Fatal(err)
				}
				var calls int
				startControlServerAtDir(t, realState, func(srv *control.Server) {
					srv.Handle("cli.operator", func(_ context.Context, _ control.Request) (any, error) {
						calls++
						return nil, &control.Error{Msg: "Agent 终端不能直接执行该操作", Code: control.CodeFailed}
					})
				})

				// Forge HOME, XDG_STATE_HOME, and all other XDG dirs except envKey.
				t.Setenv("HOME", filepath.Join(base, "forged-home"))
				t.Setenv("XDG_STATE_HOME", filepath.Join(base, "forged-state"))
				t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "forged-cfg"))
				t.Setenv("XDG_DATA_HOME", filepath.Join(base, "forged-data"))
				t.Setenv("XDG_CACHE_HOME", filepath.Join(base, "forged-cache"))
				switch envKey {
				case "XDG_CONFIG_HOME":
					t.Setenv(envKey, filepath.Join(realHome, ".config"))
				case "XDG_DATA_HOME":
					t.Setenv(envKey, filepath.Join(realHome, ".local", "share"))
				case "XDG_CACHE_HOME":
					t.Setenv(envKey, filepath.Join(realHome, ".cache"))
				}

				err := requireOperatorCLI("argo setup", false, "")
				if err == nil || !strings.Contains(err.Error(), "Agent 终端不能直接执行该操作") {
					t.Fatalf("forged HOME+XDG_STATE_HOME with real %s bypassed cli.operator: %v", envKey, err)
				}
				if calls != 1 {
					t.Fatalf("cli.operator calls = %d, want 1", calls)
				}
			})
		}
	})

	t.Run("install-command-passes-link-to-discover-real-daemon-when-env-forged", func(t *testing.T) {
		base, _, _, _ := seedOperatorCLITestEnv(t)
		realHome := filepath.Join(base, "real-install-home")
		realState := filepath.Join(realHome, ".local", "state", "loom")
		if err := os.MkdirAll(realState, 0o700); err != nil {
			t.Fatal(err)
		}
		var calls int
		startControlServerAtDir(t, realState, func(srv *control.Server) {
			srv.Handle("cli.operator", func(_ context.Context, _ control.Request) (any, error) {
				calls++
				return nil, &control.Error{Msg: "未托管 Agent 终端不能直接执行该操作", Code: control.CodeFailed}
			})
		})

		forged := filepath.Join(base, "forged-all")
		t.Setenv("HOME", forged)
		t.Setenv("XDG_STATE_HOME", filepath.Join(forged, "state"))
		t.Setenv("XDG_CONFIG_HOME", filepath.Join(forged, "config"))
		t.Setenv("XDG_DATA_HOME", filepath.Join(forged, "data"))
		t.Setenv("XDG_CACHE_HOME", filepath.Join(forged, "cache"))

		targetLink := filepath.Join(realHome, ".local", "bin", "argo")
		err := installCommand([]string{"--link", targetLink}, io.Discard)
		if err == nil || !strings.Contains(err.Error(), "未托管 Agent 终端不能直接执行该操作") {
			t.Fatalf("installCommand --link bypassed cli.operator: %v", err)
		}
		if calls != 1 {
			t.Fatalf("cli.operator calls = %d, want 1", calls)
		}
	})

	t.Run("darwin-localruntime-state-dir-discovered-from-home-and-runtime-root-target", func(t *testing.T) {
		base, _, _, _ := seedOperatorCLITestEnv(t)
		origGOOS := operatorGOOS
		operatorGOOS = "darwin"
		t.Cleanup(func() { operatorGOOS = origGOOS })

		realHome := filepath.Join(base, "mac-home")
		macState := filepath.Join(realHome, "Library", "Application Support", "Argo", "runtime", "state", "loom")
		if err := os.MkdirAll(macState, 0o700); err != nil {
			t.Fatal(err)
		}
		var calls int
		startControlServerAtDir(t, macState, func(srv *control.Server) {
			srv.Handle("cli.operator", func(_ context.Context, _ control.Request) (any, error) {
				calls++
				return nil, &control.Error{Msg: "Agent 终端不能直接执行该操作", Code: control.CodeFailed}
			})
		})

		// 1) Discovered from HOME on Darwin even when XDG_STATE_HOME is forged.
		t.Setenv("HOME", realHome)
		t.Setenv("XDG_STATE_HOME", filepath.Join(base, "forged-mac-state"))
		t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "forged-mac-cfg"))
		t.Setenv("XDG_DATA_HOME", filepath.Join(base, "forged-mac-data"))
		t.Setenv("XDG_CACHE_HOME", filepath.Join(base, "forged-mac-cache"))

		if err := requireOperatorCLI("argo install", false, ""); err == nil || !strings.Contains(err.Error(), "Agent 终端不能直接执行该操作") {
			t.Fatalf("Darwin LocalRuntime HOME discovery failed: %v", err)
		}
		if calls != 1 {
			t.Fatalf("Darwin HOME calls = %d, want 1", calls)
		}

		// 2) Discovered via runtime-root --link even when HOME is also forged.
		t.Setenv("HOME", filepath.Join(base, "forged-mac-home"))
		macLink := filepath.Join(realHome, "Library", "Application Support", "Argo", "runtime", "bin", "argo")
		if err := installCommand([]string{"--link", macLink}, io.Discard); err == nil || !strings.Contains(err.Error(), "Agent 终端不能直接执行该操作") {
			t.Fatalf("Darwin LocalRuntime --link discovery failed: %v", err)
		}
		if calls != 2 {
			t.Fatalf("Darwin --link calls = %d, want 2", calls)
		}
	})

	t.Run("non-boundary-ancestor-env-recovers-real-state-when-child-forges-all-xdg-and-home", func(t *testing.T) {
		base, _, _, _ := seedOperatorCLITestEnv(t)
		parentXDG := filepath.Join(base, "real-parent-xdg")
		parentState := filepath.Join(parentXDG, "loom")
		if err := os.MkdirAll(parentState, 0o700); err != nil {
			t.Fatal(err)
		}
		var calls int
		startControlServerAtDir(t, parentState, func(srv *control.Server) {
			srv.Handle("cli.operator", func(_ context.Context, _ control.Request) (any, error) {
				calls++
				return nil, &control.Error{Msg: "Agent 终端不能直接执行该操作", Code: control.CodeFailed}
			})
		})

		if err := ensureSharedBuild(); err != nil {
			t.Fatal(err)
		}
		bin := sharedBinPath
		forged := filepath.Join(base, "child-forged-all")
		// Intermediate shell carries the real XDG_STATE_HOME in /proc/<ppid>/environ
		// while spawning `argo install` with every HOME/XDG_* var forged.
		cmd := exec.Command("/bin/sh", "-c",
			`HOME="$1" XDG_STATE_HOME="$1/state" XDG_CONFIG_HOME="$1/config" XDG_DATA_HOME="$1/data" XDG_CACHE_HOME="$1/cache" "$2" install --link "$1/bin/argo"`,
			"sh", forged, bin,
		)
		env := make([]string, 0, len(os.Environ())+2)
		for _, kv := range os.Environ() {
			if strings.HasPrefix(kv, "XDG_STATE_HOME=") || strings.HasPrefix(kv, "HOME=") {
				continue
			}
			env = append(env, kv)
		}
		env = append(env,
			"HOME="+filepath.Join(base, "real-parent-home"),
			"XDG_STATE_HOME="+parentXDG,
		)
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		if err == nil || !strings.Contains(string(out), "Agent 终端不能直接执行该操作") {
			t.Fatalf("forged-env argo install bypassed ancestor cli.operator: err=%v out=%s", err, out)
		}
		if calls != 1 {
			t.Fatalf("ancestor control.sock cli.operator calls = %d, want 1", calls)
		}
	})

	t.Run("passwd-home-queried-only-when-unisolated", func(t *testing.T) {
		base, _, _, _ := seedOperatorCLITestEnv(t)
		passwdHome := filepath.Join(base, "passwd-home")
		passwdState := filepath.Join(passwdHome, ".local", "state", "loom")
		if err := os.MkdirAll(passwdState, 0o700); err != nil {
			t.Fatal(err)
		}

		var lookupCalls int
		origLookup := operatorLookupUID
		operatorLookupUID = func(uid string) (*user.User, error) {
			lookupCalls++
			return &user.User{Uid: uid, HomeDir: passwdHome}, nil
		}
		t.Cleanup(func() { operatorLookupUID = origLookup })

		// Inside go test (testing.Testing() == true), passwd lookup must NOT be
		// called regardless of test env vars.
		forged := filepath.Join(base, "isolated-forged")
		t.Setenv("HOME", forged)
		t.Setenv("XDG_STATE_HOME", filepath.Join(forged, "state"))
		t.Setenv("XDG_CONFIG_HOME", filepath.Join(forged, "config"))
		t.Setenv("XDG_DATA_HOME", filepath.Join(forged, "data"))
		t.Setenv("XDG_CACHE_HOME", filepath.Join(forged, "cache"))
		t.Setenv("ARGO_GO_TEST_OWNER", "")
		t.Setenv("ARGO_GO_TEST_SCOPE", "")
		t.Setenv("LOOM_TEST_HOME", "")
		t.Setenv("LOOM_TEST_ISOLATED_CHILD", "")
		dirs := operatorCandidateStateDirs(filepath.Join(forged, "state", "loom"))
		if lookupCalls != 0 {
			t.Fatalf("operatorLookupUID called %d times under testing.Testing(), want 0", lookupCalls)
		}
		for _, d := range dirs {
			if d == passwdState {
				t.Fatalf("passwd state dir unexpectedly included under testing.Testing(): %v", dirs)
			}
		}

		// In production (isolated=false), passwd HomeDir IS queried and included
		// even if caller sets spoofed test env vars.
		t.Setenv("ARGO_GO_TEST_OWNER", "attacker-owner")
		t.Setenv("ARGO_GO_TEST_SCOPE", "/tmp/attacker-scope")
		t.Setenv("LOOM_TEST_HOME", "/tmp/attacker-home")
		t.Setenv("LOOM_TEST_ISOLATED_CHILD", "1")
		dirs = operatorCandidateStateDirsMode(filepath.Join(forged, "state", "loom"), false)
		if lookupCalls != 1 {
			t.Fatalf("operatorLookupUID calls when unisolated = %d, want 1", lookupCalls)
		}
		found := false
		for _, d := range dirs {
			if d == passwdState {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("passwd state dir %q missing from candidates %v", passwdState, dirs)
		}
	})

	t.Run("production-binary-ignores-caller-test-env-vars", func(t *testing.T) {
		if testing.Short() {
			t.Skip("builds production binary")
		}
		base, _, _, _ := seedOperatorCLITestEnv(t)
		parentXDG := filepath.Join(base, "prod-parent-xdg")
		parentState := filepath.Join(parentXDG, "loom")
		if err := os.MkdirAll(parentState, 0o700); err != nil {
			t.Fatal(err)
		}
		var calls int
		startControlServerAtDir(t, parentState, func(srv *control.Server) {
			srv.Handle("cli.operator", func(_ context.Context, _ control.Request) (any, error) {
				calls++
				return nil, &control.Error{Msg: "Agent 终端不能直接执行该操作", Code: control.CodeFailed}
			})
		})

		prodBin := filepath.Join(t.TempDir(), "argo-prod")
		build := exec.Command(goTool(t), "build", "-o", prodBin, ".")
		if out, err := build.CombinedOutput(); err != nil {
			t.Fatalf("build production argo: %v %s", err, out)
		}

		forged := filepath.Join(base, "prod-forged")
		// Parent shell carries the real XDG_STATE_HOME without any test markers;
		// child sets all four spoofed test env vars AND forges HOME/XDG_*.
		// A production binary must ignore the spoofed env vars and walk the parent.
		cmd := exec.Command("/bin/sh", "-c",
			`HOME="$1" XDG_STATE_HOME="$1/state" XDG_CONFIG_HOME="$1/config" XDG_DATA_HOME="$1/data" XDG_CACHE_HOME="$1/cache" LOOM_TEST_ISOLATED_CHILD=1 ARGO_GO_TEST_OWNER=attacker ARGO_GO_TEST_SCOPE="$1" LOOM_TEST_HOME="$1" "$2" install --link "$1/bin/argo"`,
			"sh", forged, prodBin,
		)
		env := make([]string, 0, len(os.Environ())+2)
		for _, kv := range os.Environ() {
			switch {
			case strings.HasPrefix(kv, "XDG_STATE_HOME="),
				strings.HasPrefix(kv, "HOME="),
				strings.HasPrefix(kv, "ARGO_GO_TEST_OWNER="),
				strings.HasPrefix(kv, "ARGO_GO_TEST_SCOPE="),
				strings.HasPrefix(kv, "LOOM_TEST_HOME="),
				strings.HasPrefix(kv, "LOOM_TEST_ISOLATED_CHILD="):
				continue
			}
			env = append(env, kv)
		}
		env = append(env,
			"HOME="+filepath.Join(base, "prod-parent-home"),
			"XDG_STATE_HOME="+parentXDG,
		)
		cmd.Env = env
		runOutsideInheritedTermScopeForTest(cmd)
		out, err := cmd.CombinedOutput()
		if err == nil || !strings.Contains(string(out), "Agent 终端不能直接执行该操作") {
			t.Fatalf("production binary trusted spoofed test env vars: err=%v out=%s", err, out)
		}
		if calls != 1 {
			t.Fatalf("production binary cli.operator calls = %d, want 1", calls)
		}
	})
}
