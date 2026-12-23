package providers

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
	"loom/internal/browser"
)

func TestArgoCLIContext(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	layout, err := browser.DefaultLayout()
	if err != nil {
		t.Fatal(err)
	}
	for _, engine := range []string{"claude", "codex"} {
		for _, state := range []struct {
			name    string
			enabled bool
		}{{"on", true}, {"off", false}} {
			t.Run(engine+"/"+state.name, func(t *testing.T) {
				if err := layout.SaveSettings(browser.Settings{AgentTools: state.enabled}); err != nil {
					t.Fatal(err)
				}
				m := model.Manifest{ID: "cli-" + engine + "-" + state.name, RootSessionID: "uuid", CWD: "/example", Profile: model.Profile{Engine: engine, Command: engine}}
				if err := store.Create(m); err != nil {
					t.Fatal(err)
				}
				_, tools, err := launchToolArgs(engine, "/example/argo", nil)
				if err != nil {
					t.Fatal(err)
				}
				hint, err := argoCLIContext(m, "/example/argo", tools)
				if err != nil {
					t.Fatal(err)
				}
				if utf8.RuneCountInString(hint) > 80 {
					t.Fatalf("hint too long: %d", utf8.RuneCountInString(hint))
				}
				for _, want := range []string{"argo-cli <group> --help", "普通代码任务无需读取指南"} {
					if !strings.Contains(hint, want) {
						t.Errorf("hint lacks %q: %s", want, hint)
					}
				}
				for _, browserHint := range []string{"argo_browser", "argo-cli open-url", "打开网页"} {
					if strings.Contains(hint, browserHint) != state.enabled {
						t.Errorf("browser hint %q, enabled=%v: %s", browserHint, state.enabled, hint)
					}
				}
				args, err := LaunchArgs(m, "/example/argo")
				if err != nil {
					t.Fatal(err)
				}
				joined := strings.Join(args, " ")
				if !state.enabled && strings.Contains(joined, "浏览器") {
					t.Fatalf("disabled browser still recommended: %q", args)
				}
				if !strings.Contains(joined, hint) {
					t.Fatalf("%s launch lacks hint: %q", engine, args)
				}
				for _, browserHint := range []string{"argo_browser", "argo-cli open-url", "打开网页"} {
					if strings.Contains(joined, browserHint) != state.enabled {
						t.Errorf("launch browser hint %q, enabled=%v: %q", browserHint, state.enabled, args)
					}
				}
			})
		}
	}
}

func TestArgoCLIContextUpdatesSymlinkOnExecutableChange(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())

	assertOnlyCLISymlink := func(t *testing.T, binDir, wantTarget string) {
		t.Helper()
		cli := filepath.Join(binDir, "argo-cli")
		got, err := os.Readlink(cli)
		if err != nil {
			t.Fatalf("Readlink(%s): %v", cli, err)
		}
		if got != wantTarget {
			t.Fatalf("argo-cli target = %q, want %q", got, wantTarget)
		}
		entries, err := os.ReadDir(binDir)
		if err != nil {
			t.Fatalf("ReadDir(%s): %v", binDir, err)
		}
		if len(entries) != 1 || entries[0].Name() != "argo-cli" {
			t.Fatalf("unexpected leftover entries in %s: %v", binDir, entries)
		}
	}

	for _, engine := range []string{"claude", "codex"} {
		t.Run(engine, func(t *testing.T) {
			m := model.Manifest{ID: "relaunch-" + engine, RootSessionID: "uuid", CWD: "/example", Profile: model.Profile{Engine: engine, Command: engine}}
			if err := store.Create(m); err != nil {
				t.Fatal(err)
			}
			dir, err := store.Dir(m.ID)
			if err != nil {
				t.Fatal(err)
			}
			binDir := filepath.Join(dir, "bin")

			if _, err := LaunchArgs(m, "/path/a/argo"); err != nil {
				t.Fatalf("first LaunchArgs failed: %v", err)
			}
			assertOnlyCLISymlink(t, binDir, "/path/a/argo")

			if _, err := LaunchArgs(m, "/path/b/argo"); err != nil {
				t.Fatalf("second LaunchArgs after executable change failed: %v", err)
			}
			assertOnlyCLISymlink(t, binDir, "/path/b/argo")

			// Replacing a stale non-symlink regular file (os.Readlink fails) must also succeed.
			cli := filepath.Join(binDir, "argo-cli")
			if err := os.Remove(cli); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(cli, []byte("stale"), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := argoCLIContext(m, "/path/c/argo", nil); err != nil {
				t.Fatalf("argoCLIContext replacing regular file failed: %v", err)
			}
			assertOnlyCLISymlink(t, binDir, "/path/c/argo")

			// When cli is a directory, os.Rename fails and must clean up its temp symlink.
			if err := os.Remove(cli); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(cli, 0700); err != nil {
				t.Fatal(err)
			}
			if _, err := argoCLIContext(m, "/path/d/argo", nil); err == nil {
				t.Fatal("expected error when argo-cli is a directory")
			}
			entries, err := os.ReadDir(binDir)
			if err != nil {
				t.Fatal(err)
			}
			if len(entries) != 1 || entries[0].Name() != "argo-cli" {
				t.Fatalf("temp symlink leaked after rename failure: %v", entries)
			}
		})
	}
}
