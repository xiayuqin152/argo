package providers

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/procid"
	"loom/internal/testisolate"
	"loom/internal/worktrees/protection"
)

func TestMain(m *testing.M) {
	IgnoreOuterTermScopeForTest()
	termScopeAncestorBoundary = func(pid int, start string) bool {
		testOwner := os.Getenv("ARGO_GO_TEST_OWNER")
		testScope := os.Getenv("ARGO_GO_TEST_SCOPE")
		testHome := os.Getenv("LOOM_TEST_HOME")
		if testOwner == "" && testScope == "" && testHome == "" {
			return false
		}
		env, ok := procid.Env(pid, start, "ARGO_GO_TEST_OWNER", "ARGO_GO_TEST_SCOPE", "LOOM_TEST_HOME")
		if !ok {
			return false
		}
		if testOwner != "" && env["ARGO_GO_TEST_OWNER"] != testOwner {
			return false
		}
		if testScope != "" && env["ARGO_GO_TEST_SCOPE"] != testScope {
			return false
		}
		if testHome != "" && env["LOOM_TEST_HOME"] != testHome {
			return false
		}
		return true
	}
	extraEnclosingWakerEnvKeys = []string{
		"LOOM_TASK_TEST_RUNNER",
		"TASK_TEST_EXECUTABLE",
		"LOOM_TASK_TEST_LOAD",
		"LOOM_TASK_TEST_USAGE",
		"LOOM_TASK_TEST_AUTO_BACKOFF",
		"LOOM_TASK_TEST_SLOW_DRAIN",
		"LOOM_TASK_TEST_MUTATION_FAULT",
		"LOOM_TEST_HOME",
		"LOOM_TEST_TOOLS",
		"LOOM_TEST_CLIS",
		"LOOM_TEST_TASK_RETRY_BASE",
		"TEST_HC_ENV_DIR",
	}
	testFallbackRunnerEnvHook = func(environ []string, env []string) []string {
		if lookupEnvValue(environ, "LOOM_TASK_TEST_RUNNER") != "1" {
			return env
		}
		mainHome := lookupEnvValue(environ, "LOOM_TEST_HOME")
		if mainHome == "" || !filepath.IsAbs(mainHome) {
			return env
		}
		canonMain := canonicalPath(mainHome)
		inRoot := func(root, p string) bool {
			if p == "" || !filepath.IsAbs(p) {
				return false
			}
			rel, err := filepath.Rel(root, canonicalPath(p))
			return err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
		}
		for _, key := range []string{"XDG_DATA_HOME", "XDG_CACHE_HOME", "XDG_RUNTIME_DIR"} {
			if lookupEnvValue(env, key) != "" {
				continue
			}
			if val := lookupEnvValue(environ, key); inRoot(canonMain, val) {
				env = append(env, key+"="+val)
			}
		}
		canonTmp := canonicalPath(os.TempDir())
		if lookupEnvValue(env, "TEST_HC_ENV_DIR") == "" {
			if val := lookupEnvValue(environ, "TEST_HC_ENV_DIR"); inRoot(canonTmp, val) {
				env = append(env, "TEST_HC_ENV_DIR="+val)
			}
		}
		if rawPath := lookupEnvValue(environ, "PATH"); rawPath != "" {
			parts := filepath.SplitList(rawPath)
			allPrivate := len(parts) > 0
			for _, d := range parts {
				if !inRoot(canonTmp, d) {
					allPrivate = false
					break
				}
			}
			if allPrivate {
				env = stripEnvKey(env, "PATH")
				env = append(env, "PATH="+rawPath)
			}
		}
		return env
	}
	if len(os.Args) > 1 && os.Args[1] == taskGroupAnchorArg {
		if dir := os.Getenv("LOOM_TEST_OWNER_ANCHOR_WAIT"); dir != "" {
			if err := os.WriteFile(dir+"/anchor-ready", nil, 0600); err != nil {
				panic(err)
			}
			for deadline := time.Now().Add(4 * time.Second); ; time.Sleep(10 * time.Millisecond) {
				if _, err := os.Stat(dir + "/anchor-release"); err == nil {
					break
				}
				if time.Now().After(deadline) {
					panic("private anchor setup gate timed out")
				}
			}
		}
	}
	if TaskGroupAnchorCommand(os.Args[1:]) {
		os.Exit(0)
	}
	// Removal fixtures hold no non-Git work. Tests of the protection hook set
	// their own reader and restore it; production wires the daemon or the
	// control socket (a nil reader refuses every removal).
	WorktreeProtection = func(_ context.Context, paths []string) (map[string]protection.Protection, error) {
		out := make(map[string]protection.Protection, len(paths))
		for _, path := range paths {
			out[path] = protection.Protection{}
		}
		return out, nil
	}
	// The process-table seam is wired by cmd/loomd in production. Package
	// fixtures have no outside processes; tests that need them set their own.
	OccupantsIn = func(context.Context, []string, []int) (map[string][]OccupantInfo, error) { return nil, nil }
	if len(os.Args) > 1 && os.Args[1] == "_test-task-owner-actor" {
		os.Exit(testisolate.Helper(func() int { return taskOwnerTestActor(os.Args[2:]) }))
	}
	if len(os.Args) > 1 && os.Args[1] == taskProcessOwnerArg {
		os.Exit(testisolate.Helper(func() int {
			// The retry clock is a test seam; preserve it across the new
			// process boundary without adding a production environment knob.
			if value := os.Getenv("LOOM_TEST_TASK_RETRY_BASE"); value != "" {
				var err error
				taskRetryBase, err = time.ParseDuration(value)
				if err != nil {
					panic(err)
				}
			}
			_, err := TaskProcessOwnerCommand(os.Args[1:])
			if err != nil {
				fmt.Fprintln(os.Stderr, err)
				return 1
			}
			return 0
		}))
	}
	// These helpers operate on the spawning test's private task store and CLI.
	if os.Getenv("LOOM_TASK_TEST_RUNNER") == "1" || os.Getenv("ARGO_TASK_SEND_PROBE") == "1" {
		os.Exit(testisolate.Helper(m.Run))
	}
	os.Exit(testisolate.Main(m.Run))
}
