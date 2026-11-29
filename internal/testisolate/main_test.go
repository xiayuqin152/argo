package testisolate

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var privateEnvKeys = []string{"HOME", "XDG_DATA_HOME", "XDG_STATE_HOME", "XDG_CONFIG_HOME", "XDG_CACHE_HOME", "XDG_RUNTIME_DIR", "LOOM_TEST_HOME", "GOCACHE", "GOMODCACHE"}

func TestPrivateMainChild(t *testing.T) {
	if os.Getenv("LOOM_MAIN_EXIT_RECEIPT") == "" {
		t.Skip("subprocess probe")
	}
	RequirePrivate(t)
}

func TestMainRetainsPrivateDefaultsAfterRun(t *testing.T) {
	tmp := t.TempDir()
	sentinel := filepath.Join(tmp, "invoking-home")
	if err := os.Mkdir(sentinel, 0500); err != nil {
		t.Fatal(err)
	}
	receipt := filepath.Join(tmp, "after-main.json")
	cmd := exec.Command(os.Args[0], "-test.run=^TestPrivateMainChild$")
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		skip := key == "LOOM_MAIN_EXIT_RECEIPT"
		for _, override := range privateEnvKeys {
			skip = skip || key == override
		}
		if !skip {
			cmd.Env = append(cmd.Env, entry)
		}
	}
	for _, key := range privateEnvKeys {
		if key == "LOOM_TEST_HOME" {
			continue
		}
		cmd.Env = append(cmd.Env, key+"="+sentinel)
	}
	cmd.Env = append(cmd.Env, "LOOM_MAIN_EXIT_RECEIPT="+receipt)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("private main subprocess: %v\n%s", err, out)
	}
	b, err := os.ReadFile(receipt)
	if err != nil {
		t.Fatal(err)
	}
	var roots map[string]string
	if err := json.Unmarshal(b, &roots); err != nil {
		t.Fatal(err)
	}
	for _, key := range privateEnvKeys {
		if key == "GOCACHE" || key == "GOMODCACHE" {
			if roots[key] != sentinel {
				t.Errorf("explicit %s cache changed: %q", key, roots[key])
			}
			continue
		}
		rel, err := filepath.Rel(roots["LOOM_TEST_HOME"], roots[key])
		if roots[key] == sentinel || err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			t.Errorf("%s restored the invoking user's context after Main: %q", key, roots[key])
		}
	}
	if entries, err := os.ReadDir(sentinel); err != nil || len(entries) != 0 {
		t.Fatalf("invoking HOME was written: %v, %v", entries, err)
	}
}

func TestMainWithSymlinkedTMPDIR(t *testing.T) {
	target, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(t.TempDir(), "linked-tmp")
	if err := os.Symlink(target, alias); err != nil {
		t.Fatal(err)
	}
	receipt := filepath.Join(t.TempDir(), "after-main.json")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestPrivateMainChild$", "-test.count=1", "-test.timeout=15s")
	cmd.Env = append(os.Environ(), "TMPDIR="+alias, "LOOM_MAIN_EXIT_RECEIPT="+receipt)
	cmd.WaitDelay = 3 * time.Second
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("Main with symlinked TMPDIR: %v\n%s", err, out)
	}
	b, err := os.ReadFile(receipt)
	if err != nil {
		t.Fatal(err)
	}
	var roots map[string]string
	if err := json.Unmarshal(b, &roots); err != nil {
		t.Fatal(err)
	}
	root := roots["LOOM_TEST_HOME"]
	if !strings.HasPrefix(root, target+string(filepath.Separator)) {
		t.Fatalf("Main did not canonicalize TMPDIR: %q (target %q)", root, target)
	}
	if _, err := os.Stat(root); !os.IsNotExist(err) {
		t.Fatalf("Main did not wait for watcher cleanup: root=%q err=%v", root, err)
	}
}

func TestHelperRequiresPrivateEnvironment(t *testing.T) {
	t.Run("uncreated-private-XDG-directory", func(t *testing.T) {
		t.Setenv("XDG_DATA_HOME", filepath.Join(t.TempDir(), "not-created", "data"))
		if code := Helper(func() int { return 42 }); code != 42 {
			t.Fatalf("private lazy XDG directory refused: %d", code)
		}
	})
	t.Run("symlink-escape", func(t *testing.T) {
		link := filepath.Join(t.TempDir(), "outside")
		if err := os.Symlink("/", link); err != nil {
			t.Fatal(err)
		}
		t.Setenv("XDG_DATA_HOME", filepath.Join(link, "non-fixture", "data"))
		if code := Helper(func() int { t.Fatal("escaped fixture ran"); return 42 }); code != 2 {
			t.Fatalf("symlink escape accepted: %d", code)
		}
	})
	for _, tc := range []struct{ key, value string }{
		{},
		{"LOOM_TEST_HOME", ""},
		{"HOME", "/non-test-home"},
		{"PATH", "/non-test-bin"},
		{toolDirEnv, "/non-test-tools"},
	} {
		t.Run(tc.key+"="+tc.value, func(t *testing.T) {
			if tc.key != "" {
				t.Setenv(tc.key, tc.value)
			}
			called := false
			code := Helper(func() int { called = true; return 42 })
			if tc.key == "" {
				if code != 42 || !called {
					t.Fatalf("private fixture refused: exit %d, called %v", code, called)
				}
			} else if code != 2 || called {
				t.Fatalf("unsafe helper ran: exit %d, called %v", code, called)
			}
		})
	}
}
