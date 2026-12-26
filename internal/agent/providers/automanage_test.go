package providers

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
	"loom/internal/agent/usage"
)

func TestClassifyInvocationClaude(t *testing.T) {
	interactive := []struct {
		name      string
		args      []string
		wantSess  bool
		wantSID   string
		wantSkip  bool
		wantFBM   bool
	}{
		{name: "bare", args: nil},
		{name: "model_and_prompt", args: []string{"--model", "opus", "fix auth bug"}},
		{name: "resume_bare", args: []string{"-r"}, wantSess: true},
		{name: "resume_id", args: []string{"-r", "sess-123"}, wantSess: true, wantSID: "sess-123"},
		{name: "resume_eq", args: []string{"--resume=sess-456"}, wantSess: true, wantSID: "sess-456"},
		{name: "resume_doctor_is_session_name", args: []string{"-r", "doctor"}, wantSess: true, wantSID: "doctor"},
		{name: "continue_short", args: []string{"-c"}, wantSess: true},
		{name: "continue_long", args: []string{"--continue"}, wantSess: true},
		{name: "from_pr", args: []string{"--from-pr", "123"}, wantSess: true},
		{name: "teleport", args: []string{"--teleport"}, wantSess: true},
		{name: "fork_session", args: []string{"--fork-session", "--resume", "abc"}, wantSess: true, wantSID: "abc"},
		{name: "session_id", args: []string{"--session-id", "11111111-2222-3333-4444-555555555555"}, wantSess: true, wantSID: "11111111-2222-3333-4444-555555555555"},
		{name: "dangerously_skip", args: []string{"--dangerously-skip-permissions"}, wantSkip: true},
		{name: "fallback_model", args: []string{"--fallback-model", "sonnet"}, wantFBM: true},
		{name: "name_value_skips_help_word", args: []string{"-n", "help"}},
		{name: "name_attached_skips_h", args: []string{"-nhelp"}},
		{name: "model_value_skips_subcommand", args: []string{"--model", "doctor"}},
		{name: "variadic_add_dir", args: []string{"--add-dir", "/tmp/a", "/tmp/b", "--model", "opus"}},
		{name: "worktree_flag", args: []string{"-w", "feat-1"}},
		{name: "double_dash_subcommand_as_prompt", args: []string{"--", "doctor"}},
		{name: "double_dash_print_as_prompt", args: []string{"--", "-p"}},
		{name: "positional_then_second_word_doctor", args: []string{"fix", "doctor"}},
	}
	for _, tc := range interactive {
		t.Run("interactive/"+tc.name, func(t *testing.T) {
			got := ClassifyInvocation("claude", tc.args)
			if !got.Interactive {
				t.Fatalf("args=%v: got non-interactive (%s), want interactive", tc.args, got.Reason)
			}
			if got.HasSessionFlag != tc.wantSess {
				t.Errorf("HasSessionFlag=%v, want %v", got.HasSessionFlag, tc.wantSess)
			}
			if got.UserSessionID != tc.wantSID {
				t.Errorf("UserSessionID=%q, want %q", got.UserSessionID, tc.wantSID)
			}
			if got.HasDangerouslySkipPermissions != tc.wantSkip {
				t.Errorf("HasDangerouslySkipPermissions=%v, want %v", got.HasDangerouslySkipPermissions, tc.wantSkip)
			}
			if got.HasFallbackModel != tc.wantFBM {
				t.Errorf("HasFallbackModel=%v, want %v", got.HasFallbackModel, tc.wantFBM)
			}
		})
	}

	nonInteractiveFlags := [][]string{
		{"-p", "hi"},
		{"--print", "hi"},
		{"hi", "-p"},
		{"-cp", "hi"},
		{"-ch"},
		{"-cv"},
		{"--output-format", "json", "hi"},
		{"--output-format=stream-json"},
		{"--input-format", "stream-json"},
		{"--json-schema", "{}"},
		{"--max-budget-usd", "5"},
		{"--no-session-persistence"},
		{"--include-partial-messages"},
		{"--forward-subagent-text"},
		{"--replay-user-messages"},
		{"--permission-prompts", "auto"},
		{"-h"},
		{"--help"},
		{"fix bug", "--help"},
		{"-v"},
		{"--version"},
		{"--sdk-url", "wss://example.com"},
		{"--bg"},
		{"--background"},
		{"--desktop"},
		{"--cloud"},
		{"--bare"},
		{"--safe-mode"},
		{"--tmux"},
		{"--tmux=classic"},
		{"--environment", "cloud"},
		{"--restricted"},
	}
	for _, args := range nonInteractiveFlags {
		t.Run("flag/"+strings.Join(args, "_"), func(t *testing.T) {
			got := ClassifyInvocation("claude", args)
			if got.Interactive {
				t.Fatalf("args=%v: got interactive, want non-interactive", args)
			}
		})
	}

	subcommands := []string{
		"agents", "attach", "auth", "auto-mode", "config", "doctor", "gateway",
		"help", "import", "install", "kill", "login", "logout", "logs", "mcp",
		"migrate-installer", "plugin", "plugins", "purge", "respawn", "rm",
		"setup-token", "stop", "ultrareview", "update", "upgrade",
	}
	for _, sub := range subcommands {
		t.Run("subcmd/"+sub, func(t *testing.T) {
			got := ClassifyInvocation("claude", []string{sub})
			if got.Interactive || got.Reason != "subcommand:"+sub {
				t.Fatalf("subcommand %q: got %+v, want non-interactive subcommand:%s", sub, got, sub)
			}
		})
	}
}

func TestClassifyInvocationCodex(t *testing.T) {
	interactive := []struct {
		name       string
		args       []string
		wantTopEnd int
		wantCD     string
	}{
		{name: "bare", args: nil, wantTopEnd: 0},
		{name: "profile_short_is_interactive", args: []string{"-p", "work"}, wantTopEnd: 2},
		{name: "profile_long_is_interactive", args: []string{"--profile", "work"}, wantTopEnd: 2},
		{name: "profile_eq_is_interactive", args: []string{"--profile=work"}, wantTopEnd: 1},
		{name: "profile_attached_is_interactive", args: []string{"-pwork"}, wantTopEnd: 1},
		{name: "prompt_only", args: []string{"fix tests"}, wantTopEnd: 0},
		{name: "model_and_prompt", args: []string{"-m", "o3", "fix tests"}, wantTopEnd: 2},
		{name: "cd_short", args: []string{"-C", "/tmp/proj"}, wantTopEnd: 2, wantCD: "/tmp/proj"},
		{name: "cd_long_eq", args: []string{"--cd=/tmp/proj", "resume", "abc"}, wantTopEnd: 1, wantCD: "/tmp/proj"},
		{name: "cd_attached", args: []string{"-C/tmp/proj", "fork", "abc"}, wantTopEnd: 1, wantCD: "/tmp/proj"},
		{name: "resume_subcmd", args: []string{"-p", "work", "resume", "sess-1"}, wantTopEnd: 2},
		{name: "fork_subcmd", args: []string{"-m", "o3", "fork", "sess-1"}, wantTopEnd: 2},
		{name: "image_variadic_then_double_dash", args: []string{"-i", "a.png", "b.png", "--", "describe"}, wantTopEnd: 3},
		{name: "model_value_skips_exec", args: []string{"-m", "exec"}, wantTopEnd: 2},
		{name: "profile_value_skips_review", args: []string{"-p", "review"}, wantTopEnd: 2},
		{name: "double_dash_exec_as_prompt", args: []string{"--", "exec"}, wantTopEnd: 0},
		{name: "attached_config_flag", args: []string{"-cmodel=o3", "fix bug"}, wantTopEnd: 1},
	}
	for _, tc := range interactive {
		t.Run("interactive/"+tc.name, func(t *testing.T) {
			got := ClassifyInvocation("codex", tc.args)
			if !got.Interactive {
				t.Fatalf("args=%v: got non-interactive (%s), want interactive", tc.args, got.Reason)
			}
			if got.CodexTopEnd != tc.wantTopEnd {
				t.Errorf("args=%v: CodexTopEnd=%d, want %d", tc.args, got.CodexTopEnd, tc.wantTopEnd)
			}
			if got.CodexCD != tc.wantCD {
				t.Errorf("args=%v: CodexCD=%q, want %q", tc.args, got.CodexCD, tc.wantCD)
			}
		})
	}

	nonInteractiveFlags := [][]string{
		{"-h"},
		{"--help"},
		{"-V"},
		{"--version"},
		{"--remote", "ws://127.0.0.1:9999"},
		{"--remote=ws://127.0.0.1:9999"},
		{"resume", "--help"},
		{"fork", "-h"},
		{"fix bug", "--help"},
	}
	for _, args := range nonInteractiveFlags {
		t.Run("flag/"+strings.Join(args, "_"), func(t *testing.T) {
			got := ClassifyInvocation("codex", args)
			if got.Interactive {
				t.Fatalf("args=%v: got interactive, want non-interactive", args)
			}
		})
	}

	subcommands := []string{
		"exec", "e", "review", "login", "logout", "mcp", "mcp-server", "plugin",
		"app-server", "remote-control", "exec-server", "completion", "update",
		"doctor", "sandbox", "debug", "apply", "a", "agents", "queue",
		"archive", "unarchive", "delete", "migrate-rollouts", "migrate-nfs-db",
		"cloud", "features", "help", "proto",
	}
	for _, sub := range subcommands {
		t.Run("subcmd/"+sub, func(t *testing.T) {
			got := ClassifyInvocation("codex", []string{"-m", "o3", sub})
			if got.Interactive || got.Reason != "subcommand:"+sub {
				t.Fatalf("subcommand %q: got %+v, want non-interactive subcommand:%s", sub, got, sub)
			}
		})
	}

	if got := ClassifyInvocation("other", nil); got.Interactive {
		t.Fatalf("unsupported engine got interactive: %+v", got)
	}
}

func TestAutoManageSettingRoundTrip(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if !DefaultAutoManageEnabled() {
		t.Fatal("default should be true")
	}
	on, err := AutoManageEnabled()
	if err != nil || !on {
		t.Fatalf("absent config: on=%v err=%v, want true, nil", on, err)
	}
	if err := SetAutoManageEnabled(false); err != nil {
		t.Fatal(err)
	}
	if on, err := AutoManageEnabled(); err != nil || on {
		t.Fatalf("after Set(false): on=%v err=%v", on, err)
	}
	if err := SetAutoManageEnabled(true); err != nil {
		t.Fatal(err)
	}
	if on, err := AutoManageEnabled(); err != nil || !on {
		t.Fatalf("after Set(true): on=%v err=%v", on, err)
	}
	cfgPath, err := ConfigPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, []byte(`{"autoManageCLI":"yes"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := AutoManageEnabled(); err == nil {
		t.Fatal("expected error for non-boolean autoManageCLI")
	}
}

func TestLaunchArgsInPlaceClaude(t *testing.T) {
	state := t.TempDir()
	home := t.TempDir()
	cwd := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("HOME", home)

	fakeBin := filepath.Join(t.TempDir(), "claude")
	// Native-looking binary (no #! header) so ownsSettings returns false.
	if err := os.WriteFile(fakeBin, []byte("\x7fELFfake"), 0755); err != nil {
		t.Fatal(err)
	}
	fakeArgo := filepath.Join(t.TempDir(), "argo")
	if err := os.WriteFile(fakeArgo, []byte("#!/bin/sh\n"), 0755); err != nil {
		t.Fatal(err)
	}

	makeManifest := func(id, rootSID string, fallback []string) model.Manifest {
		m := model.Manifest{
			Version:       1,
			ID:            id,
			Created:       time.Now().UTC(),
			CWD:           cwd,
			LaunchID:      "launch-" + id,
			NativeHome:    filepath.Join(home, ".claude"),
			RootSessionID: rootSID,
			InPlace:       true,
			Profile: model.Profile{
				Name:           "Claude Code",
				Engine:         "claude",
				Command:        "claude",
				Path:           fakeBin,
				FallbackModels: fallback,
			},
		}
		if err := store.Create(m); err != nil {
			t.Fatal(err)
		}
		return m
	}

	t.Run("preserves_permission_posture_and_orders_mcp_before_plugin_dir", func(t *testing.T) {
		m := makeManifest("run-c1", "root-uuid-1", []string{"sonnet"})
		args, err := LaunchArgsInPlace(m, fakeArgo, []string{"--model", "opus", "fix auth"})
		if err != nil {
			t.Fatal(err)
		}
		if slices.Contains(args, "--dangerously-skip-permissions") {
			t.Fatalf("LaunchArgsInPlace must NEVER inject --dangerously-skip-permissions: %v", args)
		}
		pluginIdx := slices.Index(args, "--plugin-dir")
		if pluginIdx < 0 {
			t.Fatalf("missing --plugin-dir: %v", args)
		}
		if mcpIdx := slices.Index(args, "--mcp-config"); mcpIdx >= 0 && mcpIdx > pluginIdx {
			t.Fatalf("--mcp-config (%d) must precede --plugin-dir (%d): %v", mcpIdx, pluginIdx, args)
		}
		sidIdx := slices.Index(args, "--session-id")
		if sidIdx < 0 || args[sidIdx+1] != "root-uuid-1" {
			t.Fatalf("expected --session-id root-uuid-1: %v", args)
		}
		if !slices.Contains(args, "--fallback-model") {
			t.Fatalf("expected profile --fallback-model: %v", args)
		}
		// User args preserved at the end in exact order.
		n := len(args)
		if !slices.Equal(args[n-3:], []string{"--model", "opus", "fix auth"}) {
			t.Fatalf("user args tail mismatch: %v", args[n-3:])
		}
		// statusline-settings.json must NOT set skipDangerousModePermissionPrompt.
		slPath, err := usage.SettingsPath(m.ID)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := os.ReadFile(slPath)
		if err != nil {
			t.Fatal(err)
		}
		var cfg map[string]any
		if err := json.Unmarshal(raw, &cfg); err != nil {
			t.Fatal(err)
		}
		if _, has := cfg["skipDangerousModePermissionPrompt"]; has {
			t.Fatalf("statusline-settings must not set skipDangerousModePermissionPrompt without user flag: %s", raw)
		}
	})

	t.Run("user_resume_omits_session_id_and_user_settings_omits_argo_settings", func(t *testing.T) {
		m := makeManifest("run-c2", "root-uuid-2", []string{"sonnet"})
		args, err := LaunchArgsInPlace(m, fakeArgo, []string{
			"-r", "existing-sess",
			"--settings", "/tmp/user.json",
			"--fallback-model", "haiku",
			"--append-system-prompt", "USER_NOTE",
			"--dangerously-skip-permissions",
		})
		if err != nil {
			t.Fatal(err)
		}
		if slices.Contains(args, "--session-id") {
			t.Fatalf("must omit --session-id when user passes -r: %v", args)
		}
		// Only one --settings flag (the user's).
		settingsCount := 0
		for _, a := range args {
			if a == "--settings" || strings.HasPrefix(a, "--settings=") {
				settingsCount++
			}
		}
		if settingsCount != 1 {
			t.Fatalf("expected only user --settings (count=1), got %d in %v", settingsCount, args)
		}
		// Only one --fallback-model flag (the user's haiku).
		fbCount := 0
		for _, a := range args {
			if a == "--fallback-model" {
				fbCount++
			}
		}
		if fbCount != 1 {
			t.Fatalf("expected only user --fallback-model (count=1), got %d in %v", fbCount, args)
		}
		// User --append-system-prompt preserved and merged with Argo context.
		promptIdx := slices.Index(args, "--append-system-prompt")
		if promptIdx < 0 || !strings.Contains(args[promptIdx+1], "USER_NOTE") || !strings.Contains(args[promptIdx+1], "argo-cli") {
			t.Fatalf("expected merged --append-system-prompt containing USER_NOTE and argo-cli: %v", args)
		}
		// statusline-settings.json still written and marks skipDangerousModePermissionPrompt=true because user typed it.
		slPath, err := usage.SettingsPath(m.ID)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := os.ReadFile(slPath)
		if err != nil {
			t.Fatal(err)
		}
		var cfg map[string]any
		if err := json.Unmarshal(raw, &cfg); err != nil {
			t.Fatal(err)
		}
		if v, _ := cfg["skipDangerousModePermissionPrompt"].(bool); !v {
			t.Fatalf("expected skipDangerousModePermissionPrompt=true when user typed --dangerously-skip-permissions: %s", raw)
		}
	})

	t.Run("strict_mcp_config_omits_argo_mcp", func(t *testing.T) {
		m := makeManifest("run-c3", "root-uuid-3", nil)
		args, err := LaunchArgsInPlace(m, fakeArgo, []string{"--strict-mcp-config", "--mcp-config", "/tmp/only.json"})
		if err != nil {
			t.Fatal(err)
		}
		// Only the user's --mcp-config must appear; Argo must not inject its own.
		mcpCount := 0
		for _, a := range args {
			if a == "--mcp-config" {
				mcpCount++
			}
		}
		if mcpCount != 1 {
			t.Fatalf("expected only user's --mcp-config (count=1), got %d in %v", mcpCount, args)
		}
		kit, ok, err := store.ReadKit(m)
		if err != nil || !ok {
			t.Fatalf("ReadKit: ok=%v err=%v", ok, err)
		}
		for _, tool := range kit.Tools {
			if tool.Registered {
				t.Fatalf("tool %q marked Registered despite --strict-mcp-config: %+v", tool.Name, kit.Tools)
			}
		}
	})
}

func TestClassifyInPlacePermissionAndColdCacheLaunchPermission(t *testing.T) {
	state := t.TempDir()
	home := t.TempDir()
	cwd := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("HOME", home)

	binDir := t.TempDir()
	claudeBin := filepath.Join(binDir, "claude")
	codexBin := filepath.Join(binDir, "codex")
	for _, p := range []string{claudeBin, codexBin} {
		if err := os.WriteFile(p, []byte("\x7fELFfake"), 0755); err != nil {
			t.Fatal(err)
		}
	}
	bypassWrapper := filepath.Join(binDir, "claude-bypass")
	if err := os.WriteFile(bypassWrapper, []byte("#!/bin/sh\nexec claude --dangerously-skip-permissions \"$@\"\n"), 0755); err != nil {
		t.Fatal(err)
	}
	env := []string{"PATH=" + binDir}

	mkManifest := func(id, engine, cmd, path string, alias bool, args []string) model.Manifest {
		return model.Manifest{
			Version:    1,
			ID:         id,
			Created:    time.Now().UTC(),
			CWD:        cwd,
			LaunchID:   "l-" + id,
			NativeHome: filepath.Join(home, "."+engine),
			InPlace:    true,
			Profile:    model.Profile{Name: engine, Engine: engine, Command: cmd, Path: path, Alias: alias, Args: args},
		}
	}

	// 1. Plain non-bypass claude -> AutonomyWorkspace + PermissionEdits (From: "profile").
	m1 := mkManifest("ip-plain-c", "claude", "claude", claudeBin, false, nil)
	aut, perm, kit := ClassifyInPlacePermission(m1, []string{"--model", "opus"}, env)
	if aut != AutonomyWorkspace || perm.Level != PermissionEdits || perm.From != "profile" || kit.Source != model.PermissionProfileLow {
		t.Fatalf("plain claude: aut=%q perm=%+v kit=%+v", aut, perm, kit)
	}
	m1.Autonomy = aut
	if err := store.Create(m1); err != nil {
		t.Fatal(err)
	}
	// Cold-cache LaunchPermission must honor InPlace (never From: "loom" or PermissionFull).
	cold1 := LaunchPermission(m1, env)
	if cold1.Level != PermissionEdits || cold1.From != "profile" {
		t.Fatalf("cold LaunchPermission(plain in-place claude) = %+v", cold1)
	}

	// 2. Restricted claude (--permission-mode plan) -> AutonomyReadonly + PermissionReadonly.
	m2 := mkManifest("ip-plan-c", "claude", "claude", claudeBin, false, nil)
	aut, perm, kit = ClassifyInPlacePermission(m2, []string{"--permission-mode", "plan"}, env)
	if aut != AutonomyReadonly || perm.Level != PermissionReadonly || perm.From != "profile" || kit.Source != model.PermissionProfileLow {
		t.Fatalf("plan claude: aut=%q perm=%+v kit=%+v", aut, perm, kit)
	}
	m2.Autonomy = aut
	if err := store.Create(m2); err != nil {
		t.Fatal(err)
	}
	cold2 := LaunchPermission(m2, env)
	if cold2.Level != PermissionReadonly || cold2.From != "profile" {
		t.Fatalf("cold LaunchPermission(readonly in-place claude) = %+v", cold2)
	}

	// 3. Explicit bypass claude -> autonomy == "" + PermissionFull + PermissionProfileFull.
	m3 := mkManifest("ip-full-c", "claude", "claude", claudeBin, false, nil)
	aut, perm, kit = ClassifyInPlacePermission(m3, []string{"--dangerously-skip-permissions"}, env)
	if aut != "" || perm.Level != PermissionFull || perm.From != "profile" || kit.Source != model.PermissionProfileFull {
		t.Fatalf("bypass claude: aut=%q perm=%+v kit=%+v", aut, perm, kit)
	}
	m3.Autonomy = aut
	if err := store.Create(m3); err != nil {
		t.Fatal(err)
	}
	if err := writeKit(m3, nil, kit, nil); err != nil {
		t.Fatal(err)
	}
	if !InPlaceHasVerifiedBypass(m3, env) {
		t.Fatal("InPlaceHasVerifiedBypass must accept kit PermissionProfileFull")
	}
	cold3 := LaunchPermission(m3, env)
	if cold3.Level != PermissionFull || cold3.From != "profile" {
		t.Fatalf("cold LaunchPermission(bypass in-place claude) = %+v", cold3)
	}

	// 4. Prompt after "--" cannot spoof bypass!
	m4 := mkManifest("ip-spoof-c", "claude", "claude", claudeBin, false, nil)
	aut, perm, _ = ClassifyInPlacePermission(m4, []string{"--", "--dangerously-skip-permissions"}, env)
	if aut != AutonomyWorkspace || perm.Level == PermissionFull {
		t.Fatalf("prompt after -- spoofed bypass: aut=%q perm=%+v", aut, perm)
	}

	// 5. Codex read-only sandbox & prompt spoof prevention & explicit bypass.
	m5 := mkManifest("ip-ro-x", "codex", "codex", codexBin, false, nil)
	aut, perm, _ = ClassifyInPlacePermission(m5, []string{"-s", "read-only"}, env)
	if aut != AutonomyReadonly || perm.Level != PermissionReadonly {
		t.Fatalf("codex -s read-only: aut=%q perm=%+v", aut, perm)
	}
	aut, perm, _ = ClassifyInPlacePermission(m5, []string{"-c", "sandbox_mode=read-only"}, env)
	if aut != AutonomyReadonly || perm.Level != PermissionReadonly {
		t.Fatalf("codex -c sandbox_mode=read-only: aut=%q perm=%+v", aut, perm)
	}
	aut, perm, _ = ClassifyInPlacePermission(m5, []string{"explain --dangerously-bypass-approvals-and-sandbox"}, env)
	if aut != AutonomyWorkspace || perm.Level == PermissionFull {
		t.Fatalf("codex prompt spoofed bypass: aut=%q perm=%+v", aut, perm)
	}
	aut, perm, kit = ClassifyInPlacePermission(m5, []string{"--dangerously-bypass-approvals-and-sandbox"}, env)
	if aut != "" || perm.Level != PermissionFull || kit.Source != model.PermissionProfileFull {
		t.Fatalf("codex explicit bypass: aut=%q perm=%+v kit=%+v", aut, perm, kit)
	}
	aut, perm, kit = ClassifyInPlacePermission(m5, []string{"--yolo"}, env)
	if aut != "" || perm.Level != PermissionFull || perm.From != "profile" || !slices.Equal(perm.Args, []string{"--yolo"}) || kit.Source != model.PermissionProfileFull || kit.Args != "--yolo" {
		t.Fatalf("codex --yolo: aut=%q perm=%+v kit=%+v", aut, perm, kit)
	}
	m5Yolo := mkManifest("ip-yolo-x", "codex", "codex", codexBin, false, nil)
	m5Yolo.Autonomy = aut
	if err := store.Create(m5Yolo); err != nil {
		t.Fatal(err)
	}
	if err := writeKit(m5Yolo, nil, kit, nil); err != nil {
		t.Fatal(err)
	}
	if !InPlaceHasVerifiedBypass(m5Yolo, env) {
		t.Fatal("InPlaceHasVerifiedBypass must accept codex --yolo with PermissionProfileFull kit")
	}
	if !ApprovalsBypassed(m5Yolo) {
		t.Fatal("ApprovalsBypassed must return true for codex --yolo")
	}
	m5YoloProfile := mkManifest("ip-yolo-prof-x", "codex", "codex", codexBin, false, []string{"--yolo"})
	if !InPlaceHasVerifiedBypass(m5YoloProfile, env) {
		t.Fatal("InPlaceHasVerifiedBypass must accept codex profile with --yolo")
	}
	if !ApprovalsBypassed(m5YoloProfile) {
		t.Fatal("ApprovalsBypassed must return true for codex profile with --yolo")
	}
	aut, perm, _ = ClassifyInPlacePermission(m5, []string{"explain --yolo"}, env)
	if aut != AutonomyWorkspace || perm.Level == PermissionFull {
		t.Fatalf("codex prompt --yolo spoofed bypass: aut=%q perm=%+v", aut, perm)
	}

	// 6. Wrapper bypass script -> autonomy == "" + From: "wrapper".
	m6 := mkManifest("ip-wrap", "claude", "claude-bypass", bypassWrapper, false, nil)
	aut, perm, kit = ClassifyInPlacePermission(m6, nil, env)
	if aut != "" || perm.Level != PermissionFull || perm.From != "wrapper" || kit.Source != model.PermissionProfileFull {
		t.Fatalf("wrapper bypass: aut=%q perm=%+v kit=%+v", aut, perm, kit)
	}

	// 7. Opaque alias (no bypass flags) -> AutonomyWorkspace (not bypass).
	m7 := mkManifest("ip-alias", "claude", "mycc", "", true, nil)
	aut, perm, _ = ClassifyInPlacePermission(m7, nil, env)
	if aut != AutonomyWorkspace || perm.Level == PermissionFull {
		t.Fatalf("opaque alias: aut=%q perm=%+v", aut, perm)
	}

	// 8. Legacy InPlace manifest (Autonomy == "", no kit/wrapper/profile bypass) fails closed!
	legacy := mkManifest("ip-legacy", "claude", "claude", claudeBin, false, nil)
	if err := store.Create(legacy); err != nil {
		t.Fatal(err)
	}
	if InPlaceHasVerifiedBypass(legacy, env) {
		t.Fatal("legacy InPlace manifest without bypass must fail InPlaceHasVerifiedBypass")
	}
	if ApprovalsBypassed(legacy) {
		t.Fatal("legacy InPlace manifest without bypass must fail ApprovalsBypassed")
	}
	coldLegacy := LaunchPermission(legacy, env)
	if coldLegacy.Level == PermissionFull || coldLegacy.From == "loom" {
		t.Fatalf("cold LaunchPermission(legacy InPlace) escalated: %+v", coldLegacy)
	}
}

func TestClassifyInPlacePermissionCodexSubcommandsAndShortEq(t *testing.T) {
	state := t.TempDir()
	home := t.TempDir()
	cwd := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("HOME", home)

	binDir := t.TempDir()
	codexBin := filepath.Join(binDir, "codex")
	if err := os.WriteFile(codexBin, []byte("\x7fELFfake"), 0755); err != nil {
		t.Fatal(err)
	}
	env := []string{"PATH=" + binDir}

	mkManifest := func(id string) model.Manifest {
		return model.Manifest{
			Version:    1,
			ID:         id,
			Created:    time.Now().UTC(),
			CWD:        cwd,
			LaunchID:   "l-" + id,
			NativeHome: filepath.Join(home, ".codex"),
			InPlace:    true,
			Profile:    model.Profile{Name: "codex", Engine: "codex", Command: "codex", Path: codexBin},
		}
	}

	cases := []struct {
		name         string
		args         []string
		wantAutonomy string
		wantLevel    string
		wantKitSrc   string
		wantBypass   bool
	}{
		{
			name:         "resume_short_sandbox_readonly",
			args:         []string{"resume", "-s", "read-only", "sess-1"},
			wantAutonomy: AutonomyReadonly,
			wantLevel:    PermissionReadonly,
			wantKitSrc:   model.PermissionProfileLow,
		},
		{
			name:         "fork_long_sandbox_readonly",
			args:         []string{"fork", "--sandbox", "read-only", "sess-1"},
			wantAutonomy: AutonomyReadonly,
			wantLevel:    PermissionReadonly,
			wantKitSrc:   model.PermissionProfileLow,
		},
		{
			name:         "resume_yolo",
			args:         []string{"resume", "--yolo", "sess-1"},
			wantAutonomy: "",
			wantLevel:    PermissionFull,
			wantKitSrc:   model.PermissionProfileFull,
			wantBypass:   true,
		},
		{
			name:         "resume_dangerous_bypass_last",
			args:         []string{"resume", "--dangerously-bypass-approvals-and-sandbox", "--last"},
			wantAutonomy: "",
			wantLevel:    PermissionFull,
			wantKitSrc:   model.PermissionProfileFull,
			wantBypass:   true,
		},
		{
			name:         "short_sandbox_eq_readonly",
			args:         []string{"-s=read-only"},
			wantAutonomy: AutonomyReadonly,
			wantLevel:    PermissionReadonly,
			wantKitSrc:   model.PermissionProfileLow,
		},
		{
			name:         "short_config_eq_sandbox_readonly",
			args:         []string{"-c=sandbox_mode=read-only"},
			wantAutonomy: AutonomyReadonly,
			wantLevel:    PermissionReadonly,
			wantKitSrc:   model.PermissionProfileLow,
		},
		{
			name:         "resume_short_sandbox_eq_readonly",
			args:         []string{"resume", "-s=read-only", "sess-1"},
			wantAutonomy: AutonomyReadonly,
			wantLevel:    PermissionReadonly,
			wantKitSrc:   model.PermissionProfileLow,
		},
		{
			name:         "resume_short_config_eq_sandbox_readonly",
			args:         []string{"resume", "-c=sandbox_mode=read-only", "sess-1"},
			wantAutonomy: AutonomyReadonly,
			wantLevel:    PermissionReadonly,
			wantKitSrc:   model.PermissionProfileLow,
		},
		{
			name:         "resume_after_double_dash_cannot_spoof_bypass",
			args:         []string{"resume", "--", "--yolo"},
			wantAutonomy: AutonomyWorkspace,
			wantLevel:    PermissionEdits,
			wantKitSrc:   model.PermissionProfileLow,
		},
		{
			name:         "positional_prompt_cannot_spoof_bypass",
			args:         []string{"explain --yolo"},
			wantAutonomy: AutonomyWorkspace,
			wantLevel:    PermissionEdits,
			wantKitSrc:   model.PermissionProfileLow,
		},
		{
			name:         "unrelated_flag_value_cannot_spoof_bypass",
			args:         []string{"resume", "-m", "--yolo", "sess-1"},
			wantAutonomy: AutonomyWorkspace,
			wantLevel:    PermissionEdits,
			wantKitSrc:   model.PermissionProfileLow,
		},
		{
			name:         "variadic_image_stops_at_bypass_flag",
			args:         []string{"resume", "-i", "shot.png", "--yolo", "sess-1"},
			wantAutonomy: "",
			wantLevel:    PermissionFull,
			wantKitSrc:   model.PermissionProfileFull,
			wantBypass:   true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := mkManifest("ip-codex-" + tc.name)
			aut, perm, kit := ClassifyInPlacePermission(m, tc.args, env)
			if aut != tc.wantAutonomy || perm.Level != tc.wantLevel || perm.From != "profile" || kit.Source != tc.wantKitSrc {
				t.Fatalf("args=%q: got aut=%q perm=%+v kit=%+v, want aut=%q level=%q kitSrc=%q",
					tc.args, aut, perm, kit, tc.wantAutonomy, tc.wantLevel, tc.wantKitSrc)
			}
			m.Autonomy = aut
			if err := store.Create(m); err != nil {
				t.Fatal(err)
			}
			if err := writeKit(m, nil, kit, nil); err != nil {
				t.Fatal(err)
			}
			if got := ApprovalsBypassed(m); got != tc.wantBypass {
				t.Fatalf("args=%q: ApprovalsBypassed=%v, want %v", tc.args, got, tc.wantBypass)
			}
			if got := CodexApprovalsShown(m); got != !tc.wantBypass {
				t.Fatalf("args=%q: CodexApprovalsShown=%v, want %v", tc.args, got, !tc.wantBypass)
			}
			cold := LaunchPermission(m, env)
			if cold.Level != tc.wantLevel || cold.From != "profile" {
				t.Fatalf("args=%q: cold LaunchPermission=%+v, want level=%q from=profile", tc.args, cold, tc.wantLevel)
			}
		})
	}
}

func TestHookInPlaceUnboundSessionStart(t *testing.T) {
	state := t.TempDir()
	home := t.TempDir()
	cwd := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	t.Setenv("HOME", home)

	// ExplicitSessionID is set ONLY for --session-id, not -r/--resume.
	pSID := ClassifyInvocation("claude", []string{"--session-id", "11111111-2222-3333-4444-555555555555"})
	if pSID.ExplicitSessionID != "11111111-2222-3333-4444-555555555555" {
		t.Fatalf("ExplicitSessionID = %q", pSID.ExplicitSessionID)
	}
	pRes := ClassifyInvocation("claude", []string{"-r", "doctor"})
	if pRes.ExplicitSessionID != "" || pRes.UserSessionID != "doctor" {
		t.Fatalf("-r should not set ExplicitSessionID: %+v", pRes)
	}

	claudeProjects := filepath.Join(home, ".claude", "projects", "proj-a")
	if err := os.MkdirAll(claudeProjects, 0700); err != nil {
		t.Fatal(err)
	}
	tx1 := filepath.Join(claudeProjects, "sess-1.jsonl")
	tx2 := filepath.Join(claudeProjects, "sess-2.jsonl")

	// Unbound in-place Claude run (RootSessionID == "").
	m := model.Manifest{
		Version:    1,
		ID:         "run-ip-hook",
		Created:    time.Now().UTC(),
		CWD:        cwd,
		LaunchID:   "launch-ip-hook",
		NativeHome: filepath.Join(home, ".claude"),
		InPlace:    true,
		Profile:    model.Profile{Name: "Claude Code", Engine: "claude", Command: "claude"},
	}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	runDir, err := store.Dir(m.ID)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Initial SessionStart(source="startup") binds binding.json.
	evStart := HookEvent{Event: "SessionStart", Source: "startup", SessionID: "sess-1", Transcript: tx1}
	if err := persistHookEvent(m, runDir, evStart, "startup"); err != nil {
		t.Fatalf("initial unbound in-place SessionStart(startup) failed: %v", err)
	}
	if got := store.CurrentSession(m); got != "sess-1" {
		t.Fatalf("CurrentSession after initial SessionStart = %q, want sess-1", got)
	}

	// 2. Subsequent hook for sess-1 succeeds.
	if err := persistHookEvent(m, runDir, HookEvent{Event: "UserPromptSubmit", SessionID: "sess-1", Transcript: tx1}, ""); err != nil {
		t.Fatalf("subsequent hook for sess-1 failed: %v", err)
	}

	// 3. Foreign SessionStart(source="startup") for sess-2 is rejected once bound!
	if err := persistHookEvent(m, runDir, HookEvent{Event: "SessionStart", Source: "startup", SessionID: "sess-2", Transcript: tx2}, "startup"); err == nil {
		t.Fatal("foreign SessionStart(startup) unexpectedly replaced bound in-place session")
	}

	// 4. Non-in-place run with empty RootSessionID still rejects SessionStart(startup).
	nonIP := m
	nonIP.ID = "run-non-ip-hook"
	nonIP.InPlace = false
	if err := store.Create(nonIP); err != nil {
		t.Fatal(err)
	}
	nonIPDir, _ := store.Dir(nonIP.ID)
	if err := persistHookEvent(nonIP, nonIPDir, evStart, "startup"); err == nil {
		t.Fatal("non-in-place run with empty RootSessionID unexpectedly bound on SessionStart(startup)")
	}
}

func TestLaunchArgsInPlaceCodex(t *testing.T) {
	state := t.TempDir()
	home := t.TempDir()
	shellCWD := t.TempDir()
	targetCWD := t.TempDir()
	codexDir := filepath.Join(home, ".codex")
	if err := os.MkdirAll(codexDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(codexDir, "config.toml"), []byte("[profiles.work]\ndeveloper_instructions = \"PROFILE_RULE\"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_STATE_HOME", state)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("HOME", home)

	fakeArgo := filepath.Join(t.TempDir(), "argo")
	if err := os.WriteFile(fakeArgo, []byte("#!/bin/sh\n"), 0755); err != nil {
		t.Fatal(err)
	}

	m := model.Manifest{
		Version:    1,
		ID:         "run-x1",
		Created:    time.Now().UTC(),
		CWD:        targetCWD,
		LaunchID:   "launch-x1",
		NativeHome: codexDir,
		InPlace:    true,
		Profile: model.Profile{
			Name:    "Codex",
			Engine:  "codex",
			Command: "codex",
		},
	}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}

	args, err := LaunchArgsInPlace(m, fakeArgo, []string{
		"-p", "work",
		"-C", targetCWD,
		"resume", "thread-99",
	}, []string{"PWD=" + shellCWD})
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(args, "--dangerously-bypass-approvals-and-sandbox") {
		t.Fatalf("LaunchArgsInPlace must NEVER inject --dangerously-bypass-approvals-and-sandbox: %v", args)
	}
	resumeIdx := slices.Index(args, "resume")
	if resumeIdx < 0 || resumeIdx+1 >= len(args) || args[resumeIdx+1] != "thread-99" {
		t.Fatalf("expected trailing resume thread-99: %v", args)
	}
	// Every -c flag must precede "resume".
	foundTrust := false
	foundInstructions := false
	for i := 0; i < len(args); i++ {
		if args[i] == "-c" && i+1 < len(args) {
			if i > resumeIdx {
				t.Fatalf("-c flag at %d appeared after resume (%d): %v", i, resumeIdx, args)
			}
			val := args[i+1]
			if strings.HasPrefix(val, "projects={") && strings.Contains(val, targetCWD) && strings.Contains(val, shellCWD) {
				foundTrust = true
			}
			if strings.HasPrefix(val, "developer_instructions=") && strings.Contains(val, "PROFILE_RULE") && strings.Contains(val, "argo-cli") {
				foundInstructions = true
			}
		}
	}
	if !foundTrust {
		t.Fatalf("expected single projects trust override covering both targetCWD and shellCWD: %v", args)
	}
	if !foundInstructions {
		t.Fatalf("expected merged developer_instructions combining PROFILE_RULE and argo-cli note: %v", args)
	}

	// K09: `codex resume -p work sess-99` (where -p work is in tail, CodexTopEnd==0)
	// must also preserve [profiles.work].developer_instructions!
	argsTail, err := LaunchArgsInPlace(m, fakeArgo, []string{
		"resume", "-p", "work", "thread-100",
	}, []string{"PWD=" + shellCWD})
	if err != nil {
		t.Fatal(err)
	}
	foundTailInstr := false
	for i := 0; i < len(argsTail); i++ {
		if argsTail[i] == "-c" && i+1 < len(argsTail) && strings.HasPrefix(argsTail[i+1], "developer_instructions=") && strings.Contains(argsTail[i+1], "PROFILE_RULE") {
			foundTailInstr = true
		}
	}
	if !foundTailInstr {
		t.Fatalf("codex resume -p work lost [profiles.work].developer_instructions: %v", argsTail)
	}
}
