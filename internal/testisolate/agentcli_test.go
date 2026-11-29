package testisolate

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestPathCanEnumerateSystemLocales(t *testing.T) {
	var systemLocale string
	for _, dir := range systemDirs {
		candidate := filepath.Join(dir, "locale")
		if info, err := os.Stat(candidate); err == nil && info.Mode().IsRegular() && info.Mode()&0111 != 0 {
			systemLocale = candidate
			break
		}
	}
	if systemLocale == "" {
		t.Skip("no system locale command installed")
	}
	path, err := exec.LookPath("locale")
	if err != nil || filepath.Dir(path) != Path() {
		t.Fatalf("isolated PATH lost the system locale command: path=%q err=%v", path, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	run := func(command string) []string {
		cmd := exec.CommandContext(ctx, command, "-a")
		cmd.Env = []string{"PATH=" + Path(), "LC_ALL=C"}
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("%s -a: %v", command, err)
		}
		return strings.Fields(string(out))
	}
	want, got := run(systemLocale), run("locale")
	if !slices.Equal(got, want) {
		t.Fatalf("isolated locale enumeration=%q, system=%q", got, want)
	}
	t.Logf("isolated locale -a executed: %d locales", len(got))
}

func writeExecutable(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
		t.Fatal(err)
	}
}

func TestBuildToolDirKeepsSystemToolsOnly(t *testing.T) {
	base := t.TempDir()
	home := filepath.Join(base, "home")
	first, second, goDir := filepath.Join(base, "usr", "bin"), filepath.Join(base, "bin"), filepath.Join(base, "go", "bin")
	for _, name := range []string{"git", "sh", "ssh", "cat", "claude", "codex", "aider", "unknown-agent"} {
		writeExecutable(t, filepath.Join(first, name))
	}
	writeExecutable(t, filepath.Join(second, "cat"))
	writeExecutable(t, filepath.Join(second, "sleep"))
	// A system alias to an agent is still an agent, even under a tool name.
	if err := os.Symlink(filepath.Join(first, "claude"), filepath.Join(first, "perl")); err != nil {
		t.Fatal(err)
	}
	// A wrapper the user installed under their home and linked into a system
	// directory is not a system tool, whatever its name.
	writeExecutable(t, filepath.Join(home, ".local", "bin", "my-wrapper"))
	if err := os.Symlink(filepath.Join(home, ".local", "bin", "my-wrapper"), filepath.Join(first, "my-wrapper")); err != nil {
		t.Fatal(err)
	}
	writeExecutable(t, filepath.Join(goDir, "go"))
	writeExecutable(t, filepath.Join(goDir, "gofmt"))
	writeExecutable(t, filepath.Join(goDir, "claude"))
	// ripgrep installs under the home: not a system tool either.
	writeExecutable(t, filepath.Join(home, ".local", "bin", "rg"))

	dst := filepath.Join(base, "tools")
	if err := buildToolDir(dst, []string{first, filepath.Join(base, "missing"), second}, goDir, home); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(dst)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range entries {
		got = append(got, e.Name())
	}
	if want := []string{"cat", "git", "go", "gofmt", "sh", "sleep", "ssh"}; !slices.Equal(got, want) {
		t.Fatalf("tool directory = %v, want %v", got, want)
	}
	if target, _ := os.Readlink(filepath.Join(dst, "cat")); target != filepath.Join(first, "cat") {
		t.Fatalf("cat resolves to %q, want the first directory's", target)
	}
}

// The test process itself runs under Main (private_main_test.go).
func TestMainLeavesNoAgentCLIOnPATH(t *testing.T) {
	for _, name := range AgentCLIs {
		if path, err := exec.LookPath(name); err == nil {
			t.Errorf("%s resolves to %s in a test process", name, path)
		}
	}
	if path, err := exec.LookPath("sh"); err != nil {
		t.Errorf("system tools are missing from the test PATH: %v", err)
	} else if !strings.HasPrefix(path, os.Getenv(toolDirEnv)+string(os.PathSeparator)) {
		t.Errorf("sh resolves to %s, outside the tool directory %s", path, os.Getenv(toolDirEnv))
	}
	if got := os.Getenv("PATH"); got != os.Getenv(toolDirEnv) {
		t.Errorf("PATH = %q, want only the tool directory %q", got, os.Getenv(toolDirEnv))
	}
	a, b := filepath.Join(t.TempDir(), "a"), filepath.Join(t.TempDir(), "b")
	if got, want := Path(a, b), a+":"+b+":"+os.Getenv(toolDirEnv); got != want {
		t.Errorf("Path(a, b) = %q, want %q", got, want)
	}
}

func TestAgentIsolationChild(t *testing.T) {
	if os.Getenv("LOOM_ISOLATION_PROBE") == "" {
		t.Skip("subprocess probe")
	}
	TestMainLeavesNoAgentCLIOnPATH(t)
	for _, key := range []string{"ANTHROPIC_API_KEY", "ANTHROPIC_BASE_URL", "OPENAI_API_KEY", "CLAUDE_CONFIG_DIR", "CLAUDECODE", "CODEX_HOME", "GEMINI_API_KEY", "GOOGLE_API_KEY", "OPENROUTER_API_KEY", "CUSTOM_BASE_URL", "HC_SOCKET", "HC_SESSION", "HC_TERMINAL_ID", "HERDR_SOCKET_PATH", "HERDR_SESSION"} {
		if v, ok := os.LookupEnv(key); ok {
			t.Errorf("%s=%q survived Main", key, v)
		}
	}
	if os.Getenv("HC_LAUNCHD_DIRECT") != "1" {
		t.Errorf("HC_LAUNCHD_DIRECT=%q, want 1", os.Getenv("HC_LAUNCHD_DIRECT"))
	}
	if sock := os.Getenv("ARGO_HC_SOCKET"); sock == "" || len(sock) > 70 {
		t.Errorf("ARGO_HC_SOCKET=%q (len %d), want non-empty <= 70 bytes", sock, len(sock))
	}
	if os.Getenv("XDG_RUNTIME_DIR") == "" {
		t.Error("XDG_RUNTIME_DIR is empty")
	}
	if os.Getenv("UNRELATED_SETTING") != "kept" {
		t.Error("Main removed a variable that is not an agent credential")
	}
}

// A machine with every agent CLI installed, a developer's account in the
// environment and a PATH that names them all: Main still leaves the process
// with none of it.
func TestMainCutsOffInstalledCLIsAndAccounts(t *testing.T) {
	installed := t.TempDir()
	for _, name := range AgentCLIs {
		writeExecutable(t, filepath.Join(installed, name))
	}
	for _, tools := range []string{"", installed} {
		t.Run("inherited-tools="+filepath.Base(tools), func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.run=^TestAgentIsolationChild$", "-test.count=1")
			for _, entry := range os.Environ() {
				key, _, _ := strings.Cut(entry, "=")
				if key != "PATH" && key != toolDirEnv {
					cmd.Env = append(cmd.Env, entry)
				}
			}
			cmd.Env = append(cmd.Env,
				"PATH="+installed+":"+os.Getenv(toolDirEnv), toolDirEnv+"="+tools, "LOOM_ISOLATION_PROBE=1", "UNRELATED_SETTING=kept",
				"ANTHROPIC_API_KEY=sk-test", "ANTHROPIC_BASE_URL=https://gateway.invalid", "OPENAI_API_KEY=sk-test",
				"GOOGLE_API_KEY=fake", "OPENROUTER_API_KEY=fake", "CUSTOM_BASE_URL=https://gateway.invalid",
				"CLAUDE_CONFIG_DIR=/real/claude", "CLAUDECODE=1", "CODEX_HOME=/real/codex", "GEMINI_API_KEY=key",
				"HC_SOCKET=/run/user/1001/herdr-core/default.sock", "HC_SESSION=default", "HC_TERMINAL_ID=t9",
				"HERDR_SOCKET_PATH=/tmp/herdr.sock", "HERDR_SESSION=default")
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("child test process: %v\n%s", err, out)
			}
		})
	}
}

func TestPathRejectsSystemDirectories(t *testing.T) {
	for _, dir := range append([]string{"", "."}, systemDirs...) {
		t.Run(dir, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Error("Path accepted a non-fixture directory")
				}
			}()
			Path(dir)
		})
	}
}

// AgentCLIs mirrors the public catalog in providers/registry.go.
func TestAgentCLIsCoverCatalog(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(repoRoot(t), "internal", "agent", "providers", "registry.go"))
	if err != nil {
		t.Fatal(err)
	}
	var catalog []string
	for _, m := range regexp.MustCompile(`Commands: \[\]string\{([^}]*)\}`).FindAllStringSubmatch(string(b), -1) {
		for _, name := range regexp.MustCompile(`"([^"]+)"`).FindAllStringSubmatch(m[1], -1) {
			catalog = append(catalog, name[1])
		}
	}
	if len(catalog) < 10 {
		t.Fatalf("read only %d catalog commands from registry.go", len(catalog))
	}
	for _, name := range catalog {
		if !slices.Contains(AgentCLIs, name) {
			t.Errorf("catalog command %q is missing from AgentCLIs", name)
		}
	}
	for _, name := range AgentCLIs {
		if !slices.Contains(catalog, name) {
			t.Errorf("AgentCLIs lists %q, which the catalog does not", name)
		}
	}
}

// ripgrep is handed to the tests that run it for real, and is not on the PATH:
// a test that expects no ripgrep must not find one.
func TestRipgrepIsHandedOverNotOnPATH(t *testing.T) {
	if path, err := exec.LookPath("rg"); err == nil {
		t.Errorf("rg is on the test PATH: %s", path)
	}
	if rg := RipgrepPath(); rg != "" {
		if info, err := os.Stat(rg); err != nil || info.IsDir() {
			t.Errorf("RipgrepPath %q is not a file: %v", rg, err)
		}
	}
}
