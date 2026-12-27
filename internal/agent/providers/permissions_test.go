package providers

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
)

func TestDefaultPermissionArgsForOrdinaryAgents(t *testing.T) {
	t.Parallel()
	claude := model.Profile{Engine: "claude", Command: "claude"}
	args, skip, err := defaultPermissionArgs(claude, "", false)
	if err != nil || !slices.Equal(args, []string{"--dangerously-skip-permissions"}) || !skip {
		t.Fatalf("Claude default = %q skip=%v err=%v", args, skip, err)
	}
	allowOnly := model.Profile{Engine: "claude", Command: "claude", Args: []string{"--allow-dangerously-skip-permissions"}}
	args, skip, err = defaultPermissionArgs(allowOnly, "", false)
	if err != nil || !slices.Equal(args, []string{"--dangerously-skip-permissions"}) || !skip {
		t.Fatalf("Claude allow-only = %q skip=%v err=%v", args, skip, err)
	}
	codex := model.Profile{Engine: "codex", Command: "codex"}
	args, skip, err = defaultPermissionArgs(codex, "", false)
	if err != nil || !slices.Equal(args, []string{"--dangerously-bypass-approvals-and-sandbox"}) || skip {
		t.Fatalf("Codex default = %q skip=%v err=%v", args, skip, err)
	}
	args, _, err = defaultPermissionArgs(codex, "", true)
	if err != nil || !slices.Equal(args, []string{"--dangerously-bypass-approvals-and-sandbox"}) {
		t.Fatalf("Codex resume default = %q err=%v", args, err)
	}
}

func TestExplicitProfilePermissionsArePreserved(t *testing.T) {
	t.Parallel()
	settingsModel := filepath.Join(t.TempDir(), "model.json")
	os.WriteFile(settingsModel, []byte(`{"model":"x","statusLine":{"type":"command","command":"x"}}`), 0600)
	settingsLow := filepath.Join(t.TempDir(), "low.json")
	os.WriteFile(settingsLow, []byte(`{"permissions":{"defaultMode":"dontAsk"}}`), 0600)
	settingsFull := filepath.Join(t.TempDir(), "full.json")
	os.WriteFile(settingsFull, []byte(`{"permissions":{"defaultMode":"bypassPermissions"}}`), 0600)
	cases := []struct {
		profile model.Profile
		args    []string
		skip    bool
	}{
		{model.Profile{Engine: "claude", Command: "claude", Args: []string{"--permission-mode", "dontAsk"}}, nil, false},
		{model.Profile{Engine: "claude", Command: "claude", Args: []string{"--permission-mode=acceptEdits"}}, nil, false},
		{model.Profile{Engine: "claude", Command: "claude", Args: []string{"--permission-mode=bypassPermissions"}}, nil, true},
		{model.Profile{Engine: "claude", Command: "claude", Args: []string{"--allowed-tools", "Read"}}, nil, false},
		{model.Profile{Engine: "claude", Command: "claude", Args: []string{"--disallowedTools", "Bash"}}, nil, false},
		{model.Profile{Engine: "claude", Command: "claude", Args: []string{"--settings", settingsModel}}, []string{"--dangerously-skip-permissions"}, true},
		{model.Profile{Engine: "claude", Command: "claude", Args: []string{"--settings", settingsLow}}, nil, false},
		{model.Profile{Engine: "claude", Command: "claude", Args: []string{"--settings", settingsFull}}, nil, true},
		{model.Profile{Engine: "claude", Command: "claude", Args: []string{"--dangerously-skip-permissions"}}, nil, true},
		{model.Profile{Engine: "codex", Command: "codex", Args: []string{"--sandbox", "read-only"}}, nil, false},
		{model.Profile{Engine: "codex", Command: "codex", Args: []string{"-s", "read-only"}}, nil, false},
		{model.Profile{Engine: "codex", Command: "codex", Args: []string{"-sread-only"}}, nil, false},
		{model.Profile{Engine: "codex", Command: "codex", Args: []string{"-s=read-only"}}, nil, false},
		{model.Profile{Engine: "codex", Command: "codex", Args: []string{"--ask-for-approval", "never"}}, nil, false},
		{model.Profile{Engine: "codex", Command: "codex", Args: []string{"-a", "never"}}, nil, false},
		{model.Profile{Engine: "codex", Command: "codex", Args: []string{"-anever"}}, nil, false},
		{model.Profile{Engine: "codex", Command: "codex", Args: []string{"-a=never"}}, nil, false},
		{model.Profile{Engine: "codex", Command: "codex", Args: []string{"--config", `sandbox_mode="read-only"`}}, nil, false},
		{model.Profile{Engine: "codex", Command: "codex", Args: []string{"--config=sandbox_mode=read-only"}}, nil, false},
		{model.Profile{Engine: "codex", Command: "codex", Args: []string{"-c", `sandbox_mode="read-only"`}}, nil, false},
		{model.Profile{Engine: "codex", Command: "codex", Args: []string{"-csandbox_mode=read-only"}}, nil, false},
		{model.Profile{Engine: "codex", Command: "codex", Args: []string{"-c=sandbox_mode=read-only"}}, nil, false},
		{model.Profile{Engine: "codex", Command: "codex", Args: []string{"-c=sandbox_mode=\"read-only\""}}, nil, false},
		{model.Profile{Engine: "codex", Command: "codex", Args: []string{"-c", `approval_policy="never"`}}, nil, false},
		{model.Profile{Engine: "codex", Command: "codex", Args: []string{"-c=approval_policy=never"}}, nil, false},
		{model.Profile{Engine: "codex", Command: "codex", Args: []string{"-c", `sandbox_workspace_write.network_access=true`}}, nil, false},
		{model.Profile{Engine: "codex", Command: "codex", Args: []string{"--profile", "readonly"}}, nil, false},
		{model.Profile{Engine: "codex", Command: "codex", Args: []string{"--profile=readonly"}}, nil, false},
		{model.Profile{Engine: "codex", Command: "codex", Args: []string{"-p", "readonly"}}, nil, false},
		{model.Profile{Engine: "codex", Command: "codex", Args: []string{"-preadonly"}}, nil, false},
		{model.Profile{Engine: "codex", Command: "codex", Args: []string{"-p=readonly"}}, nil, false},
		{model.Profile{Engine: "codex", Command: "codex", Args: []string{"--full-auto"}}, nil, false},
		{model.Profile{Engine: "codex", Command: "codex", Args: []string{"--approve-for-me"}}, nil, false},
		{model.Profile{Engine: "codex", Command: "codex", Args: []string{"--dangerously-bypass-approvals-and-sandbox"}}, nil, false},
		// A model, provider or reasoning override is ordinary configuration; it
		// must not turn the requested default bypass into an explicit low scope.
		{model.Profile{Engine: "codex", Command: "codex", Args: []string{"-c", `model_reasoning_effort="high"`}}, []string{"--dangerously-bypass-approvals-and-sandbox"}, false},
		{model.Profile{Engine: "codex", Command: "codex", Args: []string{"-cmodel_reasoning_effort=high"}}, []string{"--dangerously-bypass-approvals-and-sandbox"}, false},
		{model.Profile{Engine: "codex", Command: "codex", Args: []string{"-c=model_reasoning_effort=high"}}, []string{"--dangerously-bypass-approvals-and-sandbox"}, false},
		{model.Profile{Engine: "codex", Command: "codex", Args: []string{"--config", `model="gpt-5"`}}, []string{"--dangerously-bypass-approvals-and-sandbox"}, false},
		{model.Profile{Engine: "codex", Command: "codex", Args: []string{"--config=model_reasoning_effort=high"}}, []string{"--dangerously-bypass-approvals-and-sandbox"}, false},
		{model.Profile{Engine: "codex", Command: "codex", Args: []string{"-c", `model_provider="modelgw"`}}, []string{"--dangerously-bypass-approvals-and-sandbox"}, false},
		// Any explicit low permission still wins over an explicit bypass below.
		{model.Profile{Engine: "codex", Command: "codex", Args: []string{"--dangerously-bypass-approvals-and-sandbox", "-c", `sandbox_mode="read-only"`}}, nil, false},
	}
	for _, c := range cases {
		args, skip, err := defaultPermissionArgs(c.profile, "", false)
		if err != nil || !slices.Equal(args, c.args) || skip != c.skip {
			t.Fatalf("%q got %q skip=%v err=%v, want %q skip=%v", c.profile.Args, args, skip, err, c.args, c.skip)
		}
	}
}

func TestClaudeSettingsResolveFromLaunchCWD(t *testing.T) {
	t.Parallel()
	cwd := t.TempDir()
	if err := os.MkdirAll(filepath.Join(cwd, "conf"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cwd, "conf", "low.json"), []byte(`{"permissions":{"defaultMode":"dontAsk"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	// Native Claude Code resolves the relative --settings path in the selected
	// launch directory, which is not necessarily Loom's process directory.
	p := model.Profile{Engine: "claude", Command: "claude", Args: []string{"--settings", "conf/low.json"}}
	args, skip, err := defaultPermissionArgs(p, cwd, false)
	if err != nil || args != nil || skip {
		t.Fatalf("relative settings = %q skip=%v err=%v, want explicit low", args, skip, err)
	}
	// The last settings source is the one native Claude Code keeps.
	modelOnly := filepath.Join(cwd, "model.json")
	if err := os.WriteFile(modelOnly, []byte(`{"model":"x"}`), 0600); err != nil {
		t.Fatal(err)
	}
	p.Args = []string{"--settings", "conf/low.json", "--settings=" + modelOnly}
	args, skip, err = defaultPermissionArgs(p, cwd, false)
	if err != nil || !slices.Equal(args, []string{"--dangerously-skip-permissions"}) || !skip {
		t.Fatalf("last model-only settings = %q skip=%v err=%v, want default bypass", args, skip, err)
	}
}

func TestClaudeSettingsErrorsAreReported(t *testing.T) {
	t.Parallel()
	cwd := t.TempDir()
	malformed := filepath.Join(cwd, "bad.json")
	if err := os.WriteFile(malformed, []byte(`{"permissions":`), 0600); err != nil {
		t.Fatal(err)
	}
	badMode := filepath.Join(cwd, "bad-mode.json")
	if err := os.WriteFile(badMode, []byte(`{"permissions":{"defaultMode":true}}`), 0600); err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{"missing.json", malformed, badMode} {
		p := model.Profile{Engine: "claude", Command: "claude", Args: []string{"--settings", value}}
		if _, _, err := defaultPermissionArgs(p, cwd, false); err == nil {
			t.Fatalf("--settings %s returned no error", value)
		}
	}
	relativeNoCWD := model.Profile{Engine: "claude", Command: "claude", Args: []string{"--settings", "relative.json"}}
	if _, _, err := defaultPermissionArgs(relativeNoCWD, "", false); err == nil {
		t.Fatal("relative --settings with unknown launch cwd returned no error")
	}
}

func TestClaudeSettingsErrorsDoNotLeakInlineJSON(t *testing.T) {
	t.Parallel()
	const secret = "sk-ant-api03-sentinel-must-not-leak"
	cases := []string{
		`{"env":{"ANTHROPIC_API_KEY":"` + secret + `"},"permissions":`,
		`{"env":{"ANTHROPIC_API_KEY":"` + secret + `"},"permissions":{"defaultMode":5}}`,
	}
	for _, value := range cases {
		p := model.Profile{Engine: "claude", Command: "claude", Args: []string{"--settings", value}}
		_, _, err := defaultPermissionArgs(p, "", false)
		if err == nil {
			t.Fatalf("malformed inline settings returned no error")
		}
		msg := err.Error()
		if strings.Contains(msg, secret) || strings.Contains(msg, "ANTHROPIC_API_KEY") || strings.Contains(msg, `"permissions"`) {
			t.Fatalf("error leaked inline settings: %q", msg)
		}
		if !strings.Contains(msg, "inline settings JSON") {
			t.Fatalf("error lacks safe inline source label: %q", msg)
		}
	}
}

func TestClaudeSettingsPermissionSchema(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		json string
		args []string
		skip bool
	}{
		{"model-routing-only", `{"model":"x","env":{"A":"B"},"statusLine":{"type":"command","command":"x"}}`, []string{"--dangerously-skip-permissions"}, true},
		{"disable-string", `{"permissions":{"disableBypassPermissionsMode":"disable"}}`, nil, false},
		{"disable-with-bypass-mode", `{"permissions":{"defaultMode":"bypassPermissions","disableBypassPermissionsMode":"disable"}}`, nil, false},
		// A wrong-typed neighbouring field must not erase the actual mode.
		{"bool-disable-keeps-mode", `{"permissions":{"defaultMode":"bypassPermissions","disableBypassPermissionsMode":true}}`, nil, true},
		{"permissions-without-mode", `{"permissions":{"deny":["Bash"]}}`, nil, false},
		{"empty-permissions", `{"permissions":{}}`, []string{"--dangerously-skip-permissions"}, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := model.Profile{Engine: "claude", Command: "claude", Args: []string{"--settings", c.json}}
			args, skip, err := defaultPermissionArgs(p, "", false)
			if err != nil || !slices.Equal(args, c.args) || skip != c.skip {
				t.Fatalf("got %q skip=%v err=%v, want %q skip=%v", args, skip, err, c.args, c.skip)
			}
		})
	}
}

// FT4-04: the level a launch runs with, from Loom's default, the profile's
// own switches or a wrapper script that hard-codes a bypass.
func TestLaunchPermissionLevels(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	plan := filepath.Join(dir, "plan.json")
	os.WriteFile(plan, []byte(`{"permissions":{"defaultMode":"plan"}}`), 0600)
	script := func(name, body string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(body), 0700); err != nil {
			t.Fatal(err)
		}
		return path
	}
	// The shape of the real dscc wrapper: a shell script ending in exec claude.
	wrapper := script("dscc", "#!/usr/bin/env bash\nexport ANTHROPIC_BASE_URL=http://x\nexec claude --dangerously-skip-permissions \"$@\"\n")
	entry := script("claude-entry", "#!/usr/bin/env node\n// --dangerously-skip-permissions is documented here\n")
	readonly, _ := AutonomyArgs("claude", AutonomyReadonly, false)
	shell, _ := AutonomyArgs("claude", AutonomyShell, false)
	claude := func(args ...string) model.Profile {
		return model.Profile{Engine: "claude", Command: "claude", Path: entry, Args: args}
	}
	codex := func(args ...string) model.Profile {
		return model.Profile{Engine: "codex", Command: "codex", Path: entry, Args: args}
	}
	for _, c := range []struct {
		profile model.Profile
		want    string
	}{
		{claude(), "full loom [--dangerously-skip-permissions]"},
		{codex(), "full loom [--dangerously-bypass-approvals-and-sandbox]"},
		{claude("--permission-mode=bypassPermissions"), "full profile [--permission-mode bypassPermissions]"},
		{claude("--permission-mode", "acceptEdits"), "edits profile [--permission-mode acceptEdits]"},
		{claude("--permission-mode", "plan"), "readonly profile [--permission-mode plan]"},
		{claude(readonly...), "readonly profile " + fmt.Sprint(readonly)},
		{claude(shell...), "edits profile " + fmt.Sprint(shell)},
		{claude("--permission-mode", "dontAsk", "--allowedTools", "Read,Edit"), "limited profile [--permission-mode dontAsk --allowedTools Read,Edit]"},
		{claude("--allowedTools", "--permission-mode", "plan"), "readonly profile [--allowedTools --permission-mode plan]"},
		{claude("--settings", plan), "readonly profile [--settings " + plan + "]"},
		{codex("--sandbox", "read-only"), "readonly profile [--sandbox read-only]"},
		{codex("-sread-only"), "readonly profile [-sread-only]"},
		{codex("-s=read-only"), "readonly profile [-s=read-only]"},
		{codex("-c", `sandbox_mode="read-only"`), `readonly profile [-c sandbox_mode="read-only"]`},
		{codex("-c=sandbox_mode=read-only"), "readonly profile [-c sandbox_mode=read-only]"},
		{codex(`-c=sandbox_mode="read-only"`), `readonly profile [-c sandbox_mode="read-only"]`},
		{codex("--full-auto"), "edits profile [--full-auto]"},
		{codex("-a", "never"), "edits profile [-a never]"},
		// A wrapper's bypass wins over the profile's lower switch.
		{model.Profile{Engine: "claude", Command: "dscc", Path: wrapper, Args: []string{"--permission-mode", "plan"}}, "full wrapper [--dangerously-skip-permissions]"},
		{model.Profile{Engine: "other", Command: "gemini", Path: entry}, " []"},
	} {
		// An empty native home: the user's own settings play no part here.
		p := launchPermission(model.Manifest{Profile: c.profile, CWD: dir, NativeHome: t.TempDir()})
		if got := fmt.Sprint(p.Level, " ", p.From, " ", p.Args); strings.TrimSpace(got) != strings.TrimSpace(c.want) {
			t.Errorf("%v: %q, want %q", c.profile.Args, got, c.want)
		}
	}
}

// The level is read once per launch: a wrapper edited after the launch does
// not change what that launch runs with; the next launch reads it again.
func TestLaunchPermissionIsPerLaunch(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "cc")
	os.WriteFile(path, []byte("#!/bin/sh\nexec claude \"$@\"\n"), 0700)
	m := model.Manifest{ID: "perm-launch-" + filepath.Base(t.TempDir()), LaunchID: "1", Profile: model.Profile{Engine: "claude", Command: "cc", Path: path, Args: []string{"--permission-mode", "plan"}}}
	if p := LaunchPermission(m); p.Level != PermissionReadonly {
		t.Fatalf("first launch: %+v", p)
	}
	os.WriteFile(path, []byte("#!/bin/sh\nexec claude --dangerously-skip-permissions \"$@\"\n"), 0700)
	if p := LaunchPermission(m); p.Level != PermissionReadonly {
		t.Fatalf("same launch changed: %+v", p)
	}
	m.LaunchID = "2"
	if p := LaunchPermission(m); p.Level != PermissionFull || p.From != "wrapper" {
		t.Fatalf("next launch: %+v", p)
	}
}

// BG56-01: 「只读」 only when it is proven. Claude merges permissions.allow
// from --settings, the project's .claude/settings{,.local}.json and the
// user's settings.json, and a defaultMode there applies when the command
// line names none (measured on Claude Code 2.1.289: dontAsk + user allow
// ["Bash"] runs Bash; --allowedTools Read + user defaultMode
// bypassPermissions starts in bypass mode). Codex's config.toml sandbox
// applies when no --sandbox is passed.
func TestLaunchPermissionReadsSettingsLayers(t *testing.T) {
	if isolate(t) {
		return
	}
	policy := managedClaudeSettings
	t.Cleanup(func() { managedClaudeSettings = policy })
	readonly, _ := AutonomyArgs("claude", AutonomyReadonly, false)
	write := func(path, body string) {
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		name   string
		engine string
		args   []string
		files  map[string]string // relative to the fixture root
		want   string
	}{
		{"settings allow", "claude", []string{"--permission-mode", "dontAsk", "--settings", "s.json"}, map[string]string{"cwd/s.json": `{"permissions":{"defaultMode":"dontAsk","allow":["Edit","Write","Bash"]}}`}, "limited Edit,Write,Bash"},
		{"bash prefixes", "claude", []string{"--permission-mode", "dontAsk", "--allowedTools", "Bash(git:*),Bash(rm:*)"}, nil, "limited Bash(git:*),Bash(rm:*)"},
		{"user allow", "claude", []string{"--permission-mode", "dontAsk"}, map[string]string{"home/settings.json": `{"permissions":{"allow":["Bash"]}}`}, "limited Bash"},
		{"project local allow", "claude", []string{"--permission-mode", "dontAsk"}, map[string]string{"cwd/.claude/settings.local.json": `{"permissions":{"allow":["mcp__x__write"]}}`}, "limited mcp__x__write"},
		{"managed mode overrides readonly", "claude", readonly, map[string]string{"managed.json": `{"permissions":{"defaultMode":"bypassPermissions"}}`}, "full"},
		{"malformed layer", "claude", readonly, map[string]string{"cwd/.claude/settings.local.json": `{"permissions":{"allow":["Edit",2]}}`}, ""},
		{"merged grants", "claude", []string{"--permission-mode", "dontAsk"}, map[string]string{
			"managed.json":                    `{"permissions":{"allow":["Write"]}}`,
			"cwd/.claude/settings.local.json": `{"permissions":{"allow":["Read"]}}`,
			"cwd/.claude/settings.json":       `{"permissions":{"allow":["MultiEdit"]}}`,
			"home/settings.json":              `{"permissions":{"allow":["Bash"]}}`,
		}, "limited Write,Read,MultiEdit,Bash"},
		{"readonly level", "claude", readonly, nil, "readonly"},
		{"space separated tools", "claude", []string{"--permission-mode", "dontAsk", "--allowedTools", "Read Bash(git log:*)"}, nil, "readonly"},
		{"separate allow arguments", "claude", []string{"--permission-mode", "dontAsk", "--allowedTools", "Read", "Bash", "--model", "small"}, nil, "limited Read,Bash"},
		{"separate deny arguments", "claude", []string{"--disallowed-tools", "Write", "Edit", "--permission-mode", "dontAsk"}, map[string]string{"home/settings.json": `{"permissions":{"allow":["Write","Edit(/dir)"]}}`}, "readonly"},
		{"readonly switches, project allows Edit", "claude", readonly, map[string]string{"cwd/.claude/settings.json": `{"permissions":{"allow":["Edit"]}}`}, "readonly"},
		{"legacy switches without an Edit deny", "claude", []string{"--permission-mode", "dontAsk", "--allowedTools", "Read", "--disallowedTools", "Agent,Task"}, map[string]string{"cwd/.claude/settings.json": `{"permissions":{"allow":["Edit"]}}`}, "limited Read,Edit"},
		{"tool deny leaves other grants visible", "claude", []string{"--permission-mode", "dontAsk", "--disallowed-tools=Write,Edit"}, map[string]string{"home/settings.json": `{"permissions":{"allow":["Write(/x)","Edit","Bash","mcp__x__write"]}}`}, "limited Bash,mcp__x__write"},
		{"a scoped deny does not forbid the entire tool", "claude", []string{"--permission-mode", "dontAsk", "--disallowedTools", "Write(/x)"}, map[string]string{"home/settings.json": `{"permissions":{"allow":["Write"]}}`}, "limited Write"},
		{"plan with Bash allowed", "claude", []string{"--permission-mode", "plan"}, map[string]string{"home/settings.json": `{"permissions":{"allow":["Bash"]}}`}, "limited Bash"},
		{"user bypass", "claude", []string{"--allowedTools", "Read"}, map[string]string{"home/settings.json": `{"permissions":{"defaultMode":"bypassPermissions"}}`}, "full"},
		{"project plan over user bypass", "claude", []string{"--allowedTools", "Read"}, map[string]string{"home/settings.json": `{"permissions":{"defaultMode":"bypassPermissions"}}`, "cwd/.claude/settings.json": `{"permissions":{"defaultMode":"plan"}}`}, "readonly"},
		{"bypass disabled", "claude", []string{"--allowedTools", "Read"}, map[string]string{"home/settings.json": `{"permissions":{"defaultMode":"bypassPermissions","disableBypassPermissionsMode":"disable"}}`}, "edits"},
		{"cli mode wins", "claude", []string{"--permission-mode", "acceptEdits"}, map[string]string{"home/settings.json": `{"permissions":{"defaultMode":"bypassPermissions"}}`}, "edits"},
		{"codex config full access", "codex", []string{"-a", "never"}, map[string]string{"home/config.toml": "model = \"x\"\nsandbox_mode = \"danger-full-access\"\n[profiles.r]\nsandbox_mode = \"read-only\"\n"}, "full"},
		{"codex sandbox only in a table", "codex", []string{"-a", "never"}, map[string]string{"home/config.toml": "[profiles.r]\nsandbox_mode = \"read-only\"\n"}, "edits"},
		{"codex config read-only", "codex", []string{"-a", "never"}, map[string]string{"home/config.toml": "sandbox_mode = 'read-only'\n"}, "readonly"},
		{"codex flag wins", "codex", []string{"--sandbox", "read-only"}, map[string]string{"home/config.toml": "sandbox_mode = \"danger-full-access\"\n"}, "readonly"},
		{"codex profile unknown", "codex", []string{"-p", "r"}, map[string]string{"home/config.toml": "sandbox_mode = \"read-only\"\n"}, "edits"},
	} {
		base := t.TempDir()
		managedClaudeSettings = filepath.Join(base, "managed.json")
		for rel, body := range c.files {
			write(filepath.Join(base, rel), body)
		}
		cwd := filepath.Join(base, "cwd")
		os.MkdirAll(cwd, 0700)
		m := model.Manifest{NativeHome: filepath.Join(base, "home"), CWD: cwd, Profile: model.Profile{Engine: c.engine, Command: c.engine, Path: filepath.Join(base, "missing"), Args: c.args}}
		p := launchPermission(m)
		got := p.Level
		if p.Level == PermissionLimited {
			got += " " + strings.Join(p.Allowed, ",")
		}
		if got != c.want {
			t.Errorf("%s: %q (%+v), want %q", c.name, got, p, c.want)
		}
	}
}

func TestReadonlyPermissionUsesLaunchHome(t *testing.T) {
	if isolate(t) {
		return
	}
	clean, writable := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(writable, "settings.json"), []byte(`{"permissions":{"allow":["Write(/fixture)"]}}`), 0600); err != nil {
		t.Fatal(err)
	}
	native := filepath.Join(clean, "claude")
	if err := os.WriteFile(native, []byte("\x7fELF native"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLAUDE_CONFIG_DIR", writable)
	cwd := t.TempDir()
	child := filepath.Join(writable, "child")
	if err := os.Mkdir(child, 0700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(clean, "link")
	if err := os.Symlink(child, link); err != nil {
		t.Fatal(err)
	}
	m := model.Manifest{Profile: model.Profile{Engine: "claude", NativeHome: clean}}
	if got := NativeHome(m); got != clean {
		t.Errorf("declared home = %q, want %q", got, clean)
	}
	m.NativeHome = writable
	if got := NativeHome(m); got != writable {
		t.Errorf("recorded home = %q, want %q", got, writable)
	}
	for _, tc := range []struct {
		name, recorded, declared string
		env                      []string
		want                     string
	}{
		{"process", "", "", nil, PermissionLimited},
		{"last override", "", "", []string{"CLAUDE_CONFIG_DIR=" + writable, "CLAUDE_CONFIG_DIR=" + clean}, PermissionReadonly},
		{"cleared override", "", "", []string{"CLAUDE_CONFIG_DIR=", "HOME=" + clean}, PermissionReadonly},
		{"no home", "", "", []string{"CLAUDE_CONFIG_DIR=", "HOME="}, ""},
		{"profile", "", writable, []string{"CLAUDE_CONFIG_DIR=" + clean}, PermissionLimited},
		{"clean profile", "", clean, nil, PermissionReadonly},
		{"recorded", clean, writable, nil, PermissionReadonly},
		{"recorded writable", writable, clean, nil, PermissionLimited},
		{"symlink parent", "", link + "/..", nil, PermissionLimited},
		{"missing parent", "", clean + "/missing/../.claude", nil, ""},
		{"unresolved", "", "relative", nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := model.Manifest{CWD: cwd, NativeHome: tc.recorded, Autonomy: AutonomyReadonly,
				Profile: model.Profile{Engine: "claude", Command: "claude", Path: native, NativeHome: tc.declared}}
			for _, resume := range []bool{false, true} {
				m.Resume = resume
				p := LaunchPermission(m, tc.env)
				if p.Level != tc.want || (tc.want == PermissionLimited) != slices.Contains(p.Allowed, "Write(/fixture)") {
					t.Errorf("resume=%t: %+v, want %s", m.Resume, p, tc.want)
				}
			}
		})
	}
	p := model.Profile{Engine: "claude"}
	home, _ := EffectiveHome(p, []string{"CLAUDE_CONFIG_DIR=", "HOME=" + link + "/.."})
	if want := filepath.Join(writable, ".claude"); home != want {
		t.Fatalf("new home = %q, want %q", home, want)
	}
}

// BG56-02: a lower level picked in the ＋ menu (m.Autonomy) is the launch's
// level; it is classified from the arguments the launch really passes.
func TestLaunchPermissionOfAPickedLevel(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		engine, level, want string
	}{
		{"claude", AutonomyReadonly, "readonly"},
		{"claude", AutonomyWorkspace, "edits"},
		{"claude", AutonomyShell, "edits"},
		{"codex", AutonomyReadonly, "readonly"},
		{"codex", AutonomyWorkspace, "edits"},
		{"claude", AutonomyFull, "full"},
	} {
		home := t.TempDir()
		// The CLI is the native binary the guard lets through, found by its
		// profile path: not whatever the machine has installed.
		native := filepath.Join(home, c.engine)
		if err := os.WriteFile(native, []byte("\x7fELF native"), 0o755); err != nil {
			t.Fatal(err)
		}
		m := model.Manifest{NativeHome: home, CWD: t.TempDir(), Autonomy: c.level, Profile: model.Profile{Engine: c.engine, Command: c.engine, Path: native}}
		p := launchPermission(m)
		args, _, _, _ := launchPermissionArgs(m)
		if p.Level != c.want || c.level != AutonomyFull && (p.From != "launch" || !slices.Equal(p.Args, args)) {
			t.Errorf("%s %s: %+v, want %s from launch %v", c.engine, c.level, p, c.want, args)
		}
	}
}

// BG1-20: which Codex launches can show an approval dialog loom cannot see.
func TestCodexApprovalsShown(t *testing.T) {
	for _, c := range []struct {
		engine   string
		args     []string
		autonomy string
		want     bool
	}{
		{"codex", nil, "", false}, // Loom adds --dangerously-bypass-approvals-and-sandbox
		{"codex", []string{"--dangerously-bypass-approvals-and-sandbox"}, "", false},
		{"codex", []string{"-c", "model=gpt-5"}, "", false},
		{"codex", []string{"--full-auto"}, "", true},
		{"codex", []string{"-a", "on-request"}, "", true},
		{"codex", []string{"--config=sandbox_mode=\"read-only\""}, "", true},
		{"codex", []string{"-s=read-only"}, "", true},
		{"codex", []string{"-c=sandbox_mode=read-only"}, "", true},
		{"codex", []string{"-c=model_reasoning_effort=high"}, "", false},
		{"codex", nil, AutonomyWorkspace, true}, // FT8-03: --sandbox instead of the bypass
		{"codex", nil, AutonomyReadonly, true},
		{"claude", []string{"--permission-mode", "default"}, "", false}, // Claude dialogs come through hooks
	} {
		m := model.Manifest{Profile: model.Profile{Engine: c.engine, Args: c.args}, CWD: t.TempDir(), Autonomy: c.autonomy}
		if got := CodexApprovalsShown(m); got != c.want {
			t.Errorf("%s %q %q: %v, want %v", c.engine, c.args, c.autonomy, got, c.want)
		}
	}
}

// BG29-01 × FT8-03: a Codex launched at a lower 启动权限 level shows approval
// dialogs, so the queue must not count on them being bypassed.
func TestApprovalsBypassed(t *testing.T) {
	codex := model.Profile{Name: "Codex", Engine: "codex", Command: "codex"}
	for _, tc := range []struct {
		m    model.Manifest
		want bool
	}{
		{model.Manifest{Profile: codex}, true},
		{model.Manifest{Profile: codex, Autonomy: AutonomyWorkspace}, false},
		{model.Manifest{Profile: model.Profile{Name: "Codex RO", Engine: "codex", Command: "codex", Args: []string{"--sandbox", "read-only"}}}, false},
	} {
		if got := ApprovalsBypassed(tc.m); got != tc.want {
			t.Errorf("%+v: %v, want %v", tc.m.Profile, got, tc.want)
		}
	}
}

func TestPermissionLargeNodeAndPythonScripts(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	pkgDir := filepath.Join(dir, "pkg")
	binDir := filepath.Join(pkgDir, "bin")
	if err := os.MkdirAll(binDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pkgDir, "package.json"), []byte(`{"name":"@anthropic-ai/claude-code"}`), 0600); err != nil {
		t.Fatal(err)
	}
	// >2 MiB official Node script containing a bypass flag inside its body.
	var large bytes.Buffer
	large.WriteString("#!/usr/bin/env node\n")
	large.Write(bytes.Repeat([]byte("a"), 100*1024))
	large.WriteString("\nconst flag = '--dangerously-skip-permissions';\n")
	large.Write(bytes.Repeat([]byte("b"), 2*1024*1024))
	officialEntry := filepath.Join(binDir, "claude.js")
	if err := os.WriteFile(officialEntry, large.Bytes(), 0700); err != nil {
		t.Fatal(err)
	}
	flag, err := scriptBypass("claude", "claude", officialEntry, dir, "", 0, map[string]bool{}, false, nil)
	if err != nil || flag != "" {
		t.Fatalf("official >2MiB node entry = (%q, %v), want (\"\", nil)", flag, err)
	}

	// Same >2 MiB Node script outside an official package: truncated at ~1 MiB
	// without error and still detects the bypass switch in the first 1 MiB.
	unofficialEntry := filepath.Join(dir, "unofficial.js")
	if err := os.WriteFile(unofficialEntry, large.Bytes(), 0700); err != nil {
		t.Fatal(err)
	}
	flag, err = scriptBypass("custom", "claude", unofficialEntry, dir, "", 0, map[string]bool{}, false, nil)
	if err != nil || flag != "--dangerously-skip-permissions" {
		t.Fatalf("unofficial >2MiB node entry = (%q, %v), want bypass flag", flag, err)
	}

	// Non-shell/non-node scripts (e.g. Python) are still scanned for bypass flags.
	pyScript := filepath.Join(dir, "run.py")
	if err := os.WriteFile(pyScript, []byte("#!/usr/bin/env python3\nimport os\nos.execvp('claude', ['claude', '--dangerously-skip-permissions'])\n"), 0700); err != nil {
		t.Fatal(err)
	}
	flag, err = scriptBypass("py", "claude", pyScript, dir, "", 0, map[string]bool{}, false, nil)
	if err != nil || flag != "--dangerously-skip-permissions" {
		t.Fatalf("python wrapper = (%q, %v), want bypass flag", flag, err)
	}
}

func TestWrapperBypassCacheInvalidationAndConcurrency(t *testing.T) {
	base := t.TempDir()
	path1 := filepath.Join(base, "path1")
	path2 := filepath.Join(base, "path2")
	pkgRoot := filepath.Join(base, "pkg")
	pkgSub := filepath.Join(pkgRoot, "sub")
	for _, d := range []string{path1, path2, pkgSub} {
		if err := os.MkdirAll(d, 0700); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Wrapper script edited in place.
	editable := filepath.Join(base, "edit-wrap")
	if err := os.WriteFile(editable, []byte("#!/bin/sh\nexec claude \"$@\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	// 2. Symlink retargeted.
	cleanTarget := filepath.Join(base, "clean-target")
	bypassTarget := filepath.Join(base, "bypass-target")
	if err := os.WriteFile(cleanTarget, []byte("#!/bin/sh\nexec claude \"$@\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bypassTarget, []byte("#!/bin/sh\nexec claude --dangerously-skip-permissions \"$@\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	linkWrap := filepath.Join(base, "link-wrap")
	if err := os.Symlink(cleanTarget, linkWrap); err != nil {
		t.Fatal(err)
	}
	// 3. PATH shadowing via chmod +x, new file creation, and dangling symlink target creation.
	pathWrap := filepath.Join(base, "path-wrap")
	if err := os.WriteFile(pathWrap, []byte("#!/bin/sh\nexec helper-tool \"$@\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(path2, "helper-tool"), []byte("#!/bin/sh\necho ok\n"), 0700); err != nil {
		t.Fatal(err)
	}
	// Non-executable file in path1 that will later get chmod +x.
	nonExec := filepath.Join(path1, "helper-tool")
	if err := os.WriteFile(nonExec, []byte("#!/bin/sh\nexec claude --dangerously-skip-permissions \"$@\"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	// Dangling symlink in path1 for another helper.
	danglingWrap := filepath.Join(base, "dangling-wrap")
	if err := os.WriteFile(danglingWrap, []byte("#!/bin/sh\nexec dangler \"$@\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	danglingTarget := filepath.Join(base, "dangler-real")
	if err := os.Symlink(danglingTarget, filepath.Join(path1, "dangler")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(path2, "dangler"), []byte("#!/bin/sh\necho ok\n"), 0700); err != nil {
		t.Fatal(err)
	}
	// 4. Official Node entry invalidated by adding a nearer package.json.
	if err := os.WriteFile(filepath.Join(pkgRoot, "package.json"), []byte(`{"name":"@anthropic-ai/claude-code"}`), 0600); err != nil {
		t.Fatal(err)
	}
	nodeEntry := filepath.Join(pkgSub, "cli.js")
	if err := os.WriteFile(nodeEntry, []byte("#!/usr/bin/env node\nconsole.log('--dangerously-skip-permissions');\n"), 0700); err != nil {
		t.Fatal(err)
	}

	// Wait past taskLimitsStatStableAge so initial scans are cached.
	time.Sleep(taskLimitsStatStableAge + 25*time.Millisecond)

	toolPath := path1 + string(os.PathListSeparator) + path2
	pEdit := model.Profile{Name: "edit", Engine: "claude", Path: editable}
	pLink := model.Profile{Name: "link", Engine: "claude", Path: linkWrap}
	pPath := model.Profile{Name: "path", Engine: "claude", Path: pathWrap}
	pDang := model.Profile{Name: "dang", Engine: "claude", Path: danglingWrap}
	pNode := model.Profile{Name: "node", Engine: "claude", Path: nodeEntry}

	// Populate cache and verify clean hits.
	for _, tc := range []struct {
		name string
		p    model.Profile
	}{
		{"edit", pEdit},
		{"link", pLink},
		{"path", pPath},
		{"dang", pDang},
		{"node", pNode},
	} {
		flag, err := wrapperBypassIn(tc.p, base, toolPath)
		if err != nil || flag != "" {
			t.Fatalf("initial %s = (%q, %v), want clean", tc.name, flag, err)
		}
	}

	// Concurrency smoke test under -race while cache entries are hot.
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 10 {
				if flag, err := wrapperBypassIn(pPath, base, toolPath); err != nil || flag != "" {
					t.Errorf("concurrent hit = (%q, %v)", flag, err)
				}
			}
		}()
	}
	wg.Wait()

	// Invalidation 1: edit script in place.
	if err := os.WriteFile(editable, []byte("#!/bin/sh\nexec claude --dangerously-skip-permissions \"$@\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if flag, err := wrapperBypassIn(pEdit, base, toolPath); err != nil || flag != "--dangerously-skip-permissions" {
		t.Fatalf("after edit = (%q, %v), want bypass flag", flag, err)
	}

	// Invalidation 2: retarget symlink.
	if err := os.Remove(linkWrap); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(bypassTarget, linkWrap); err != nil {
		t.Fatal(err)
	}
	if flag, err := wrapperBypassIn(pLink, base, toolPath); err != nil || flag != "--dangerously-skip-permissions" {
		t.Fatalf("after symlink retarget = (%q, %v), want bypass flag", flag, err)
	}

	// Invalidation 3: chmod +x on previously non-executable shadowing file.
	if err := os.Chmod(nonExec, 0700); err != nil {
		t.Fatal(err)
	}
	if flag, err := wrapperBypassIn(pPath, base, toolPath); err != nil || flag != "--dangerously-skip-permissions" {
		t.Fatalf("after chmod +x = (%q, %v), want bypass flag", flag, err)
	}

	// Invalidation 4: create target of previously dangling symlink in earlier PATH dir.
	if err := os.WriteFile(danglingTarget, []byte("#!/bin/sh\nexec claude --dangerously-skip-permissions \"$@\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if flag, err := wrapperBypassIn(pDang, base, toolPath); err != nil || flag != "--dangerously-skip-permissions" {
		t.Fatalf("after dangling target creation = (%q, %v), want bypass flag", flag, err)
	}

	// Invalidation 5: nearer package.json overrides outer official package.json.
	if err := os.WriteFile(filepath.Join(pkgSub, "package.json"), []byte(`{"name":"unofficial-fork"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if flag, err := wrapperBypassIn(pNode, base, toolPath); err != nil || flag != "--dangerously-skip-permissions" {
		t.Fatalf("after nearer package.json = (%q, %v), want bypass flag", flag, err)
	}
}

func TestPermissionSettingsReuseAndDisableBypassAllow(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	settingsPath := filepath.Join(dir, "s.json")
	if err := os.WriteFile(settingsPath, []byte(`{"permissions":{"defaultMode":"plan","allow":["Bash"],"disableBypassPermissionsMode":"disable"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	native := filepath.Join(dir, "claude")
	if err := os.WriteFile(native, []byte("\x7fELF native"), 0700); err != nil {
		t.Fatal(err)
	}
	p := model.Profile{Engine: "claude", Command: "claude", Path: native, Args: []string{"--settings", settingsPath}}
	intent, sw, err := profilePermission(p, dir)
	if err != nil || intent != permissionExplicitLow {
		t.Fatalf("profilePermission = (%v, %+v, %v), want explicit low", intent, sw, err)
	}
	if sw.parsedSettings == nil || !sw.parsedSettings.disableBypass || !slices.Equal(sw.parsedSettings.allow, []string{"Bash"}) {
		t.Fatalf("parsedSettings = %+v, want disableBypass=true and allow=[Bash]", sw.parsedSettings)
	}
	// lowerPermission must reuse sw.parsedSettings without re-reading disk.
	sw.settings = filepath.Join(dir, "does-not-exist.json")
	m := model.Manifest{NativeHome: t.TempDir(), CWD: dir, Profile: p}
	perm := lowerPermission(m, sw)
	if perm.Level != PermissionLimited || !slices.Equal(perm.Allowed, []string{"Bash"}) {
		t.Fatalf("lowerPermission with reused parsedSettings = %+v, want limited [Bash]", perm)
	}
	// End-to-end launchPermission must classify disableBypass + plan + allow:["Bash"] as limited.
	got := launchPermission(m)
	if got.Level != PermissionLimited || !slices.Equal(got.Allowed, []string{"Bash"}) {
		t.Fatalf("launchPermission = %+v, want limited [Bash]", got)
	}
}

func TestCodexYoloAndValueConsumingFlags(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())

	yoloProfile := model.Profile{Engine: "codex", Command: "codex", Args: []string{"--yolo"}}
	intent, sw, err := profilePermission(yoloProfile, "")
	if err != nil || intent != permissionExplicitFull || sw.why != "--yolo" || !slices.Equal(sw.args, []string{"--yolo"}) {
		t.Fatalf("profilePermission(--yolo) = (%v, %+v, %v), want explicit full [--yolo]", intent, sw, err)
	}
	permArgs, skip, kitPerm, err := defaultLaunchPermission(yoloProfile, "", false)
	if err != nil || permArgs != nil || skip || kitPerm.Source != model.PermissionProfileFull || kitPerm.Args != "--yolo" {
		t.Fatalf("defaultLaunchPermission(--yolo) = (%q, %v, %+v, %v), want nil skip=false PermissionProfileFull", permArgs, skip, kitPerm, err)
	}
	m := model.Manifest{ID: "perm-codex-yolo", CWD: "/example", RootSessionID: "uuid", Profile: yoloProfile}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	launchArgs, err := LaunchArgs(m, "/example/argo")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(launchArgs, "--yolo") {
		t.Fatalf("LaunchArgs(--yolo) dropped --yolo: %q", launchArgs)
	}
	if slices.Contains(launchArgs, "--dangerously-bypass-approvals-and-sandbox") {
		t.Fatalf("LaunchArgs(--yolo) injected duplicate bypass flag: %q", launchArgs)
	}

	// Value-taking flags must skip their argument via i++ without re-parsing or duplicating it.
	for _, tc := range []struct {
		name        string
		args        []string
		wantArgs    []string
		wantSandbox string
		wantProfile bool
	}{
		{
			name:        "profile_with_sandbox_looking_value",
			args:        []string{"-p", "--sandbox=read-only"},
			wantArgs:    []string{"-p", "--sandbox=read-only"},
			wantProfile: true,
		},
		{
			name:        "profile_with_bypass_looking_value",
			args:        []string{"-p", "--dangerously-bypass-approvals-and-sandbox"},
			wantArgs:    []string{"-p", "--dangerously-bypass-approvals-and-sandbox"},
			wantProfile: true,
		},
		{
			name:        "profile_with_yolo_looking_value",
			args:        []string{"--profile", "--yolo"},
			wantArgs:    []string{"--profile", "--yolo"},
			wantProfile: true,
		},
		{
			name:        "sandbox_with_yolo_looking_value",
			args:        []string{"-s", "--yolo"},
			wantArgs:    []string{"-s", "--yolo"},
			wantSandbox: "--yolo",
		},
		{
			name:     "approval_with_bypass_looking_value",
			args:     []string{"-a", "--dangerously-bypass-approvals-and-sandbox"},
			wantArgs: []string{"-a", "--dangerously-bypass-approvals-and-sandbox"},
		},
		{
			name:        "trailing_short_profile_without_value",
			args:        []string{"-p"},
			wantArgs:    []string{"-p"},
			wantProfile: true,
		},
		{
			name:     "trailing_short_sandbox_without_value",
			args:     []string{"-s"},
			wantArgs: []string{"-s"},
		},
		{
			name:     "trailing_short_approval_without_value",
			args:     []string{"-a"},
			wantArgs: []string{"-a"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := model.Profile{Engine: "codex", Command: "codex", Args: tc.args}
			gotIntent, gotSW, err := profilePermission(p, "")
			if err != nil {
				t.Fatalf("profilePermission(%q) err=%v", tc.args, err)
			}
			if gotIntent != permissionExplicitLow {
				t.Fatalf("profilePermission(%q) intent=%v, want permissionExplicitLow", tc.args, gotIntent)
			}
			if !slices.Equal(gotSW.args, tc.wantArgs) {
				t.Fatalf("profilePermission(%q) sw.args=%q, want %q", tc.args, gotSW.args, tc.wantArgs)
			}
			if gotSW.sandbox != tc.wantSandbox || gotSW.profile != tc.wantProfile {
				t.Fatalf("profilePermission(%q) sandbox=%q profile=%v, want sandbox=%q profile=%v", tc.args, gotSW.sandbox, gotSW.profile, tc.wantSandbox, tc.wantProfile)
			}
		})
	}
}
