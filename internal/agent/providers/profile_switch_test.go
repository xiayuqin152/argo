package providers

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
	"loom/internal/testisolate"
)

// 「切换 CLI」 restarts a run on another profile only when that continues its
// session: same engine, the session lies in the target's own (declared) home,
// and the run's permission level survives.
func TestCheckSwitchProfile(t *testing.T) {
	if isolate(t) {
		return
	}
	a, b := t.TempDir(), t.TempDir()
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(a, alias); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLAUDE_CONFIG_DIR", a)
	t.Setenv("CODEX_HOME", "")
	// The run's own CLI is a native binary of the test's, not an installed one.
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "claude"), []byte("\x7fELF native"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", testisolate.Path(bin))
	src := model.Manifest{ID: "switch-src", CWD: "/w", NativeHome: a, Profile: model.Profile{Name: "CC", Engine: "claude", Command: "claude"}}
	script := filepath.Join(t.TempDir(), "wcc")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	wrapper := func(home string, args ...string) model.Profile {
		return model.Profile{Name: "W", Engine: "claude", Command: script, NativeHome: home, Args: args}
	}
	// A run of a wrapper with a home of its own: its transcript, not loomd's
	// environment, says where the session lies.
	elsewhere := src
	elsewhere.NativeHome = ""
	elsewhere.Transcript = filepath.Join(b, "projects", "-w", "sid.jsonl")
	lowered := src
	lowered.Autonomy = "readonly"

	for _, tc := range []struct {
		name    string
		m       model.Manifest
		target  model.Profile
		wantErr string
	}{
		{"its own profile is a plain restart", src, src.Profile, ""},
		{"wrapper in the same home", src, wrapper(a), ""},
		{"wrapper in the same home through a symlink alias", src, wrapper(alias), ""},
		{"wrapper in another home", src, wrapper(b), "不同"},
		{"wrapper without a declared home uses the engine default", src, wrapper(""), ""},
		{"another engine", src, model.Profile{Name: "CX", Engine: "codex", Command: "codex"}, "同一引擎"},
		{"same name different engine", src, model.Profile{Name: "CC", Engine: "codex", Command: "codex"}, "同一引擎"},
		{"same name different home", src, model.Profile{Name: "CC", Engine: "claude", Command: "claude", NativeHome: b}, "不同"},
		{"transcript decides the run's home: its wrapper's home", elsewhere, wrapper(b), ""},
		{"transcript decides the run's home: the default one is not it", elsewhere, wrapper(a), "不同"},
		{"lower level the target cannot keep", lowered, wrapper(a, "--permission-mode", "dontAsk"), "权限"},
		{"lower level the target keeps", lowered, wrapper(a), ""},
	} {
		err := CheckSwitchProfile(tc.m, tc.target)
		if tc.wantErr == "" && err != nil || tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
			t.Errorf("%s: %v (want %q)", tc.name, err, tc.wantErr)
		}
	}
}

// The permission an Agent runs with comes from its profile (a --permission-mode
// or sandbox switch the profile carries is kept; a plain one gets Argo's full
// permission), so switching CLI must compare the launches' permissions: a
// restricted CLI must not become fully open, nor an open one restricted.
func TestCheckSwitchProfileKeepsThePermission(t *testing.T) {
	if isolate(t) {
		return
	}
	home := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("CODEX_HOME", "")
	script := filepath.Join(t.TempDir(), "wcc")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	profile := func(name, engine string, args ...string) model.Profile {
		return model.Profile{Name: name, Engine: engine, Command: script, NativeHome: home, Args: args}
	}
	runOn := func(p model.Profile) model.Manifest {
		return model.Manifest{ID: "perm-" + p.Name, CWD: "/w", NativeHome: home, Profile: p}
	}
	plan := profile("CC-plan", "claude", "--permission-mode", "plan")
	for _, tc := range []struct {
		name    string
		from    model.Profile
		to      model.Profile
		wantErr string // "" = the switch is allowed
	}{
		{"restricted to plain would raise to full", plan, profile("CC-plain", "claude"), "权限会从「profile 自带 --permission-mode plan」变成「完全自主」"},
		{"same profile name changed permission", plan, profile(plan.Name, "claude"), "权限会从"},
		{"plain to restricted would lower", profile("CC-plain", "claude"), plan, "权限会从「完全自主」变成「profile 自带 --permission-mode plan」"},
		{"same Claude mode allows a new writer", profile("CC-ro", "claude", "--permission-mode", "dontAsk", "--allowedTools", "Read"), profile("CC-write", "claude", "--permission-mode", "dontAsk", "--allowedTools", "Read", "Write"), "权限"},
		{"same Codex approval with a weaker sandbox", profile("CX-ro", "codex", "-a", "never", "-s", "read-only"), profile("CX-write", "codex", "-a", "never", "-s", "workspace-write"), "权限"},
		{"same Codex approval with a stronger sandbox", profile("CX-write", "codex", "-a", "never", "-s", "workspace-write"), profile("CX-ro", "codex", "-a", "never", "-s", "read-only"), "权限会从"},
		{"same Codex approval removes sandbox", profile("CX-write", "codex", "-a", "never", "-s", "workspace-write"), profile("CX-full", "codex", "-a", "never", "-s", "danger-full-access"), "权限会从"},
		{"same Claude mode and readonly tools", profile("CC-ro", "claude", "--permission-mode", "dontAsk", "--allowedTools", "Read"), profile("CC-ro2", "claude", "--permission-mode", "dontAsk", "--allowedTools", "Read", "Grep"), ""},
		{"same sandbox with another model", profile("CX-ro", "codex", "-a", "never", "-s", "read-only"), profile("CX-ro2", "codex", "-a", "never", "--sandbox=read-only", "--model", "other"), ""},
		{"the same restriction on another profile", plan, profile("CC-plan2", "claude", "--permission-mode", "plan"), ""},
		{"another restriction", plan, profile("CC-edits", "claude", "--permission-mode", "acceptEdits"), "权限会从「profile 自带 --permission-mode plan」变成「profile 自带 --permission-mode acceptEdits」"},
		{"plain to plain", profile("CC-plain", "claude"), profile("CC-plain2", "claude"), ""},
		{"Argo's full to the profile's own full", profile("CC-plain", "claude"), profile("CC-bypass", "claude", "--permission-mode", "bypassPermissions"), ""},
		{"the profile's own full to Argo's full", profile("CC-skip", "claude", "--dangerously-skip-permissions"), profile("CC-plain", "claude"), ""},
		{"Codex plain to a sandbox", profile("CX-plain", "codex"), profile("CX-ro", "codex", "--sandbox", "read-only"), "权限会从「完全自主」变成「profile 自带 --sandbox read-only」"},
		{"Codex sandbox to plain", profile("CX-ro", "codex", "--sandbox", "read-only"), profile("CX-plain", "codex"), "权限会从「profile 自带 --sandbox read-only」变成「完全自主」"},
		{"Codex the same sandbox", profile("CX-ro", "codex", "--sandbox", "read-only"), profile("CX-ro2", "codex", "--sandbox", "read-only"), ""},
		{"the current permission cannot be read", profile("CC-bad", "claude", "--settings", filepath.Join(home, "gone.json")), profile("CC-plain", "claude"), "读不出这个 Agent 现在的权限"},
		{"the target's permission cannot be read", profile("CC-plain", "claude"), profile("CC-bad", "claude", "--settings", filepath.Join(home, "gone.json")), "读不出 CC-bad 启动后的权限"},
	} {
		err := CheckSwitchProfile(runOn(tc.from), tc.to)
		if tc.wantErr == "" && err != nil || tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
			t.Errorf("%s: %v (want %q)", tc.name, err, tc.wantErr)
		}
	}
}

func TestNativeHomeFollowsBoundSessionAndSeparatesRoot(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	old, observed, env := t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", env)
	t.Setenv("CODEX_HOME", env)
	for _, engine := range []string{"claude", "codex"} {
		m := model.Manifest{ID: store.NewID(), RootSessionID: "root", Profile: model.Profile{Engine: engine, Command: engine, NativeHome: old}}
		if got := NativeHome(m); got != old {
			t.Errorf("legacy profile home ignored by %s: %q", engine, got)
		}
		m.NativeHome = old
		if err := store.Create(m); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(observed, "projects", "cwd", "active.jsonl")
		if engine == "codex" {
			path = filepath.Join(observed, "archived_sessions", "active.jsonl")
		}
		if err := store.Write(m.ID, "runtime.json", model.Runtime{PID: os.Getpid(), ProcessStart: ProcessStart(os.Getpid())}); err != nil {
			t.Fatal(err)
		}
		if err := store.Write(m.ID, "binding.json", Binding{SessionID: "active", Transcript: path}); err != nil {
			t.Fatal(err)
		}
		target := m.Profile
		target.Name = "target"
		if err := CheckSwitchProfile(m, target); err == nil {
			t.Errorf("%s restart accepted the old home after binding changed", engine)
		}
		target.NativeHome = observed
		if err := CheckSwitchProfile(m, target); err != nil {
			t.Errorf("%s restart rejected the bound home: %v", engine, err)
		}
		if engine == "codex" && CheckForkHome(m, target) == nil {
			t.Error("Codex fork followed a binding outside the original home")
		}
		for _, tc := range []struct {
			sid, home string
			want      bool
		}{{"root", old, true}, {"root", observed, false}, {"active", old, false}, {"active", observed, true}} {
			if got, err := MatchesNativeSession(m, engine, tc.home, tc.sid); err != nil || got != tc.want {
				t.Errorf("owner mismatch for %s %s in %s: got %v, want %v, %v", engine, tc.sid, tc.home, got, tc.want, err)
			}
			err := SessionBusyReadOnly(t.Context(), engine, tc.home, tc.sid)
			if tc.want && !errors.Is(err, ErrTaskSessionBusy) || !tc.want && err != nil {
				t.Errorf("busy check disagrees with bound home for %s %s in %s: %v", engine, tc.sid, tc.home, err)
			}
		}
	}
}

func TestRunSessionHome(t *testing.T) {
	if isolate(t) {
		return
	}
	a, b := t.TempDir(), t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("CODEX_HOME", "")
	claude := model.Manifest{ID: "home-claude", NativeHome: a, Profile: model.Profile{Name: "W", Engine: "claude", Command: "w"}}
	if got := RunSessionHome(claude); got != a {
		t.Fatalf("no transcript yet: %q, want the manifest's %q", got, a)
	}
	claude.Transcript = filepath.Join(b, "projects", "-w", "sid.jsonl")
	if got := RunSessionHome(claude); got != b {
		t.Fatalf("Claude transcript under %q: %q", b, got)
	}
	// A path that is not <home>/projects/<project>/<session>.jsonl says nothing.
	claude.Transcript = filepath.Join(b, "odd", "sid.jsonl")
	if got := RunSessionHome(claude); got != a {
		t.Fatalf("unrecognised transcript layout: %q, want %q", got, a)
	}
	codex := model.Manifest{ID: "home-codex", NativeHome: a, Profile: model.Profile{Name: "X", Engine: "codex", Command: "x"},
		Transcript: filepath.Join(b, "sessions", "2026", "11", "10", "rollout-x.jsonl")}
	if got := RunSessionHome(codex); got != b {
		t.Fatalf("Codex rollout under %q: %q", b, got)
	}
}
