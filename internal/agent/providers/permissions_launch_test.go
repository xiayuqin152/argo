package providers

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
)

func TestLaunchArgsDefaultBypassAndExplicitLow(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	cases := []struct {
		name    string
		profile model.Profile
		bypass  bool
	}{
		{"claude-default", model.Profile{Engine: "claude", Command: "claude"}, true},
		{"claude-allow-only", model.Profile{Engine: "claude", Command: "claude", Args: []string{"--allow-dangerously-skip-permissions"}}, true},
		{"claude-low", model.Profile{Engine: "claude", Command: "claude", Args: []string{"--permission-mode", "dontAsk"}}, false},
		{"codex-default", model.Profile{Engine: "codex", Command: "codex"}, true},
		{"codex-low", model.Profile{Engine: "codex", Command: "codex", Args: []string{"--sandbox", "read-only"}}, false},
		{"codex-profile", model.Profile{Engine: "codex", Command: "codex", Args: []string{"--profile", "readonly"}}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			m := model.Manifest{ID: "perm-" + c.name, CWD: "/example", RootSessionID: "uuid", Profile: c.profile}
			if err := store.Create(m); err != nil {
				t.Fatal(err)
			}
			args, err := LaunchArgs(m, "/example/argo")
			if err != nil {
				t.Fatal(err)
			}
			hasClaude := slices.Contains(args, "--dangerously-skip-permissions")
			hasCodex := slices.Contains(args, "--dangerously-bypass-approvals-and-sandbox")
			hasBypass := hasClaude || hasCodex
			if hasBypass != c.bypass {
				t.Fatalf("%s args=%q bypass=%v want=%v", c.name, args, hasBypass, c.bypass)
			}
			if strings.Count(strings.Join(args, "\n"), "--dangerously-skip-permissions") > 1 || strings.Count(strings.Join(args, "\n"), "--dangerously-bypass-approvals-and-sandbox") > 1 {
				t.Fatalf("%s duplicated bypass: %q", c.name, args)
			}
		})
	}
}

// FT8-03: a lower level picked at launch is applied only where it can take
// effect. A wrapper that hard-codes a bypass switch would override it (the
// native CLI lets the bypass win), so it is refused, whatever its file name
// or however it is reached.
func TestLaunchAutonomyLevels(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	exe := func(name, body string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(body), 0755); err != nil {
			t.Fatal(err)
		}
		return path
	}
	native := exe("claude", "\x7fELF native")
	bypass := exe("cc*?[wrap", "#!/usr/bin/env bash\nclaude --settings x --dangerously-skip-permissions \"$@\"\n")
	link := filepath.Join(dir, "linked")
	if err := os.Symlink(bypass, link); err != nil {
		t.Fatal(err)
	}
	plain := exe("plainwrap", "#!/bin/sh\nexec claude \"$@\"\n")
	entry := exe("cli.js", "#!/usr/bin/env node\n// help: --dangerously-skip-permissions\n")
	codexYolo := exe("codexwrap", "#!/bin/sh\nexec codex-real --yolo \"$@\"\n")
	claude := func(path string, args ...string) model.Profile {
		return model.Profile{Name: "x", Engine: "claude", Command: "claude", Path: path, Args: args}
	}
	cases := []struct {
		name    string
		profile model.Profile
		level   string
		want    string
		err     string
	}{
		{"default", claude(native), "", "", ""},
		{"full-is-default", claude(native), AutonomyFull, "", ""},
		{"shell", claude(native), AutonomyShell, AutonomyShell, ""},
		{"readonly-plain-wrapper", claude(plain), AutonomyReadonly, AutonomyReadonly, ""},
		{"node-entry", claude(entry), AutonomyWorkspace, AutonomyWorkspace, ""},
		{"unknown", claude(native), "root", "", "未知的权限档"},
		{"other-engine", model.Profile{Name: "x", Engine: "other", Command: "opencode", Path: native}, AutonomyReadonly, "", "不支持选择权限档"},
		{"profile-own-mode", claude(native, "--permission-mode", "acceptEdits"), AutonomyReadonly, "", "自带权限设置"},
		{"profile-own-bypass", claude(native, "--dangerously-skip-permissions"), AutonomyReadonly, "", "--dangerously-skip-permissions"},
		{"wrapper-bypass", claude(bypass), AutonomyReadonly, "", "--dangerously-skip-permissions"},
		{"wrapper-bypass-symlink", claude(link), AutonomyWorkspace, "", "--dangerously-skip-permissions"},
		{"codex-wrapper-yolo", model.Profile{Name: "x", Engine: "codex", Command: "codex", Path: codexYolo}, AutonomyReadonly, "", "--yolo"},
		{"alias", model.Profile{Name: "x", Engine: "claude", Command: "cc", Alias: true}, AutonomyReadonly, "", "alias"},
		// A wrapper's bypass does not stop the ordinary full launch.
		{"wrapper-bypass-full", claude(bypass), AutonomyFull, "", ""},
	}
	for _, c := range cases {
		got, err := LaunchAutonomy(c.profile, dir, c.level)
		if c.err != "" {
			if err == nil || !strings.Contains(err.Error(), c.err) {
				t.Errorf("%s: err=%v want %q", c.name, err, c.err)
			}
			continue
		}
		if err != nil || got != c.want {
			t.Errorf("%s: got %q err=%v want %q", c.name, got, err, c.want)
		}
	}
}

// The recorded level replaces Loom's bypass on every launch of the run,
// a resume included, and never carries the bypass-disclaimer setting.
func TestLaunchArgsRecordedAutonomy(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	bin := t.TempDir()
	for _, name := range []string{"claude", "codex"} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("\x7fELF native"), 0755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	readonly := []string{"--permission-mode", "dontAsk", "--allowedTools", strings.Join(claudeReadonlyTools, ","), "--disallowedTools", wantReadonlyDenied}
	cases := []struct {
		name   string
		m      model.Manifest
		want   []string
		reject string
	}{
		{"claude-readonly", model.Manifest{Profile: model.Profile{Engine: "claude", Command: "claude"}, Autonomy: AutonomyReadonly}, readonly, ""},
		{"claude-readonly-resume", model.Manifest{Profile: model.Profile{Engine: "claude", Command: "claude"}, Autonomy: AutonomyReadonly, Resume: true}, readonly, ""},
		{"claude-readonly-in-place-resume", model.Manifest{Profile: model.Profile{Engine: "claude", Command: "claude"}, Autonomy: AutonomyReadonly, Resume: true, InPlace: true}, readonly, ""},
		{"claude-shell-resume", model.Manifest{Profile: model.Profile{Engine: "claude", Command: "claude"}, Autonomy: AutonomyShell, Resume: true}, []string{"--permission-mode", "acceptEdits", "--allowedTools", "Bash,Read,Write,Edit,Glob,Grep", "--disallowedTools", "Agent,Task"}, ""},
		{"codex-workspace-resume", model.Manifest{Profile: model.Profile{Engine: "codex", Command: "codex"}, Autonomy: AutonomyWorkspace, Resume: true, RootSessionID: "s"}, []string{"-c", `sandbox_mode="workspace-write"`}, ""},
		// The profile gained its own switches after the run was recorded.
		{"profile-changed", model.Manifest{Profile: model.Profile{Engine: "claude", Command: "claude", Args: []string{"--permission-mode", "plan"}}, Autonomy: AutonomyReadonly}, nil, "自带权限设置"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			c.m.ID, c.m.CWD = "lvl-"+c.name, t.TempDir()
			c.m.NativeHome = t.TempDir()
			if c.m.RootSessionID == "" {
				c.m.RootSessionID = "uuid"
			}
			claudeReadonly := c.m.Profile.Engine == "claude" && c.m.Autonomy == AutonomyReadonly && c.reject == ""
			settingsDir := filepath.Join(c.m.CWD, ".claude")
			settingsPath := filepath.Join(settingsDir, "settings.json")
			const projectSettings = `{"permissions":{"allow":["Edit","Write(/fixture.txt)","MultiEdit","NotebookEdit","Agent","Task"]}}`
			if err := store.Create(c.m); err != nil {
				t.Fatal(err)
			}
			args, err := LaunchArgs(c.m, "/example/argo")
			if c.reject != "" {
				if err == nil || !strings.Contains(err.Error(), c.reject) {
					t.Fatalf("args=%q err=%v want %q", args, err, c.reject)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			joined := strings.Join(args, "\x00")
			if !strings.Contains(joined, strings.Join(c.want, "\x00")) {
				t.Fatalf("args=%q want %q", args, c.want)
			}
			if slices.Contains(args, "--dangerously-skip-permissions") || slices.Contains(args, "--dangerously-bypass-approvals-and-sandbox") {
				t.Fatalf("lower level kept the bypass: %q", args)
			}
			if claudeReadonly {
				launched := c.m
				launched.InPlace = false // LaunchArgs builds a new launch, even for an adopted run.
				perm := launchPermission(launched)
				if perm.Level != PermissionReadonly || perm.From != "launch" || !slices.Equal(perm.Allowed, claudeReadonlyTools) {
					t.Fatalf("permission = %+v, want readonly launch with the readonly tools", perm)
				}
				if err := os.Mkdir(settingsDir, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(settingsPath, []byte(projectSettings), 0600); err != nil {
					t.Fatal(err)
				}
				if _, err := LaunchArgs(c.m, "/example/argo"); !errors.Is(err, ErrNotReadonly) {
					t.Fatalf("project grants accepted: %v", err)
				}
				b, err := os.ReadFile(settingsPath)
				if err != nil || string(b) != projectSettings {
					t.Fatalf("project settings = %q err=%v, want original settings", b, err)
				}
				if err := os.Remove(settingsPath); err != nil {
					t.Fatal(err)
				}
			}
			dir, _ := store.Dir(c.m.ID)
			if c.m.Profile.Engine == "claude" {
				b, err := os.ReadFile(filepath.Join(dir, "statusline-settings.json"))
				if err != nil || strings.Contains(string(b), "skipDangerous") {
					t.Fatalf("Argo settings without the bypass disclaimer skip: %s err=%v", b, err)
				}
			}
			if c.m.Profile.Engine == "claude" && c.m.Autonomy == AutonomyReadonly {
				// A previous permission display cannot authorize a later launch.
				if v := LaunchPermission(c.m); v.Level != PermissionReadonly {
					t.Fatalf("clean launch: %+v", v)
				}
				if err := os.WriteFile(filepath.Join(c.m.NativeHome, "settings.json"), []byte(`{"permissions":{"allow":["Edit"]}}`), 0600); err != nil {
					t.Fatal(err)
				}
				if _, err := LaunchArgs(c.m, "/example/argo"); !errors.Is(err, ErrNotReadonly) {
					t.Fatalf("inherited writes accepted: %v", err)
				}
			}
		})
	}
}
