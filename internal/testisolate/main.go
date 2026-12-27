package testisolate

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Main gives an entire test process private default user directories. Individual
// tests may override them; restoring t.Setenv then falls back here, including
// async writes after a test finishes. Never restore the invoking user's paths,
// even after run returns: other goroutines can still be finishing until exit.
// Test-binary helpers that share a fixture use their parent's context instead.
//
// It also cuts the process off from every agent CLI and model account (see
// agentcli.go): PATH holds only the system tools, and the CLIs' credential
// and gateway variables are gone. A test that needs a CLI writes a fake and
// puts its directory first with Path.
func Main(run func() int) int {
	if code, ok := gateProcess(); ok {
		return code
	}
	if root := os.Getenv(resourceWatcherEnv); root != "" {
		os.Exit(runResourceWatcher(root))
	}
	home, err := os.UserHomeDir()
	if err != nil {
		fmt.Fprintln(os.Stderr, "private test HOME:", err)
		return 2
	}
	// Nested builds reuse the explicit build/module caches. Resolve defaults
	// before changing HOME/XDG, so isolation doesn't redownload dependencies.
	if os.Getenv("GOCACHE") == "" {
		cache, err := os.UserCacheDir()
		if err != nil {
			fmt.Fprintln(os.Stderr, "test Go cache:", err)
			return 2
		}
		if err := os.Setenv("GOCACHE", filepath.Join(cache, "go-build")); err != nil {
			return 2
		}
	}
	if os.Getenv("GOMODCACHE") == "" {
		gopath := filepath.Join(home, "go")
		if paths := filepath.SplitList(os.Getenv("GOPATH")); len(paths) > 0 {
			gopath = paths[0]
		}
		if err := os.Setenv("GOMODCACHE", filepath.Join(gopath, "pkg", "mod")); err != nil {
			return 2
		}
	}
	root, err := os.MkdirTemp("", "loom-test-")
	if err != nil {
		fmt.Fprintln(os.Stderr, "private test root:", err)
		return 2
	}
	unownedRoot := true
	defer func() {
		if unownedRoot {
			os.RemoveAll(root)
		}
	}()
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		fmt.Fprintln(os.Stderr, "private test root:", err)
		return 2
	}
	for _, entry := range []struct{ key, sub string }{
		{"HOME", "."}, {"XDG_DATA_HOME", ".local/share"},
		{"XDG_STATE_HOME", ".local/state"}, {"XDG_CONFIG_HOME", ".config"},
		{"XDG_CACHE_HOME", ".cache"}, {"XDG_RUNTIME_DIR", "run"},
	} {
		dir := filepath.Join(root, filepath.FromSlash(entry.sub))
		if err := os.MkdirAll(dir, 0700); err != nil {
			fmt.Fprintln(os.Stderr, "private test directory:", err)
			return 2
		}
		if err := os.Setenv(entry.key, dir); err != nil {
			fmt.Fprintln(os.Stderr, "private test environment:", err)
			return 2
		}
	}
	for key, value := range map[string]string{
		"LOOM_TEST_HOME": root, "LOOM_TEST_CLIS": root,
		"LOOM_CLI_PATH":       filepath.Join(root, "bin"),
		"ARGO_EXTENSIONS_DIR": "",
	} {
		if err := os.Setenv(key, value); err != nil {
			fmt.Fprintln(os.Stderr, "private test environment:", err)
			return 2
		}
	}
	if err := isolateAgentCLIs(root, home); err != nil {
		fmt.Fprintln(os.Stderr, "agent CLI isolation:", err)
		return 2
	}
	hcSock, hcExtraDir, err := allocShortHCSocket(root)
	if err != nil {
		fmt.Fprintln(os.Stderr, "private test herdr-core socket:", err)
		return 2
	}
	unownedHCDir := hcExtraDir
	defer func() {
		if unownedHCDir != "" {
			os.RemoveAll(unownedHCDir)
		}
	}()
	if err := os.Setenv("ARGO_HC_SOCKET", hcSock); err != nil {
		fmt.Fprintln(os.Stderr, "private test environment:", err)
		return 2
	}
	resources, err := startResourceOwner(root, hcSock, hcExtraDir)
	if err != nil {
		fmt.Fprintln(os.Stderr, "test resource owner:", err)
		return 2
	}
	unownedRoot = false // watcher also owns cleanup while run panics/exits
	unownedHCDir = ""
	code := run()
	stopHerdrCoreSocket(hcSock, 2*time.Second)
	if err := resources.close(); err != nil {
		fmt.Fprintln(os.Stderr, "test resource cleanup:", err)
		return 1
	}
	return code
}

// CreateNativeHomes supplies the directories a real CLI would have populated
// by the time a fake reports a resumable session. Use the fixture's own HOME.
func CreateNativeHomes(t testing.TB, home string) {
	t.Helper()
	for _, name := range []string{".claude", ".codex"} {
		if err := os.MkdirAll(filepath.Join(home, name), 0700); err != nil {
			t.Fatal(err)
		}
	}
}

// RequirePrivate fences tests that deliberately exercise default state paths.
// If a TestMain is accidentally removed, fail before attempting any write.
func RequirePrivate(t *testing.T) {
	t.Helper()
	if err := privateEnvironment(false); err != nil {
		t.Fatal(err)
	}
}

// Helper keeps a spawning test's fixture directories and fakes. Unlike a
// bare m.Run, it refuses a marker without a private HOME/XDG and PATH.
// t.TempDir fixtures may live beside Main's root; TMPDIR stays shared because
// cross-process test port reservations and build locks use it.
func Helper(run func() int) int {
	if code, ok := gateProcess(); ok {
		return code
	}
	if root := os.Getenv(resourceWatcherEnv); root != "" {
		os.Exit(runResourceWatcher(root))
	}
	if err := privateEnvironment(true); err != nil {
		fmt.Fprintln(os.Stderr, "private test helper:", err)
		return 2
	}
	root, _ := filepath.EvalSymlinks(os.TempDir())
	for _, dir := range append(filepath.SplitList(os.Getenv("PATH")), os.Getenv(toolDirEnv)) {
		real, err := filepath.EvalSymlinks(dir)
		if err != nil || !filepath.IsAbs(dir) || real == root || !inside(root, real) {
			fmt.Fprintln(os.Stderr, "private test helper: PATH escaped private root:", dir)
			return 2
		}
	}
	tools, _ := filepath.EvalSymlinks(os.Getenv(toolDirEnv))
	mainRoot, _ := filepath.EvalSymlinks(os.Getenv("LOOM_TEST_HOME"))
	if !inside(mainRoot, tools) {
		fmt.Fprintln(os.Stderr, "private test helper: tools escaped Main's private root")
		return 2
	}
	isolatedTools = os.Getenv(toolDirEnv)
	return run()
}

func privateEnvironment(helper bool) error {
	root := os.Getenv("LOOM_TEST_HOME")
	if root == "" || !filepath.IsAbs(root) {
		return fmt.Errorf("TestMain did not establish a private HOME/XDG context")
	}
	if helper {
		var err error
		root, err = filepath.EvalSymlinks(os.TempDir())
		if err != nil {
			return err
		}
	}
	for _, key := range []string{"LOOM_TEST_HOME", "HOME", "XDG_DATA_HOME", "XDG_STATE_HOME", "XDG_CONFIG_HOME", "XDG_CACHE_HOME", "XDG_RUNTIME_DIR"} {
		path := os.Getenv(key)
		if helper {
			real, err := fixturePath(path)
			if err != nil || real == root {
				return fmt.Errorf("%s is not a private fixture directory: %q", key, path)
			}
			path = real
		}
		rel, err := filepath.Rel(root, path)
		if err != nil || !filepath.IsAbs(path) || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
			return fmt.Errorf("%s escaped private TestMain root: %q (root %q)", key, path, root)
		}
	}
	return nil
}

// A private XDG directory may not have been created yet. Resolve its nearest
// existing ancestor so a symlink cannot hide an escape to the caller's HOME.
func fixturePath(path string) (string, error) {
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("not an absolute fixture path: %q", path)
	}
	var tail []string
	for {
		real, err := filepath.EvalSymlinks(path)
		if err == nil {
			for i := len(tail) - 1; i >= 0; i-- {
				real = filepath.Join(real, tail[i])
			}
			return real, nil
		}
		if !errors.Is(err, os.ErrNotExist) || filepath.Dir(path) == path {
			return "", err
		}
		tail = append(tail, filepath.Base(path))
		path = filepath.Dir(path)
	}
}
