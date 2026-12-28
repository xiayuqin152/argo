package main

import (
	"path/filepath"
	"strings"
	"testing"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/usage"
)

func doctorStatusProfile(name, engine, source, path string, args ...string) providers.ProfileInfo {
	return providers.ProfileInfo{
		Profile: model.Profile{Name: name, Command: name, Engine: engine, Path: path, Args: args},
		Source:  source,
	}
}

// doctorStatusLine reuses the LaunchArgs detection, names wrappers that pass
// their own --settings without referencing LOOM_STATUSLINE_SETTINGS, and
// gives the documented merge guidance without reading settings, printing
// script content or calling the result a confirmed fault.
func TestDoctorStatusLineWrapsCheck(t *testing.T) {
	if isolate(t) {
		return
	}
	bin := t.TempDir()
	native := doctorScript(t, bin, "claude", "exit 0\n", 0700)
	plain := doctorScript(t, bin, "plaincc", "exec claude \"$@\"\n", 0700)
	unmerged := doctorScript(t, bin, "spcc", "SECRET=do-not-print\nexec claude --settings \"$CFG\" \"$@\"\n", 0700)
	merged := doctorScript(t, bin, "mergedcc", "cfg=$LOOM_STATUSLINE_SETTINGS\nexec claude --settings \"$OUT\" \"$@\"\n", 0700)
	codex := doctorScript(t, bin, "codexwrap", "exec codex --settings x \"$@\"\n", 0700)

	check := doctorStatusLine([]providers.ProfileInfo{
		doctorStatusProfile("Claude", "claude", "path", native),
		doctorStatusProfile("Plain", "claude", "wrapper", plain),
		doctorStatusProfile("Codex", "codex", "wrapper", codex),
	})
	if check.ID != "statusline" || check.Status != "ok" || !strings.Contains(check.Detail, "没有发现自己传 --settings 的 Claude 包装器") {
		t.Fatalf("no wrappers: %+v", check)
	}

	check = doctorStatusLine([]providers.ProfileInfo{
		doctorStatusProfile("Claude", "claude", "path", native),
		doctorStatusProfile("spcc", "claude", "wrapper", unmerged),
		doctorStatusProfile("mergedcc", "claude", "wrapper", merged),
	})
	if check.Status != "warn" {
		t.Fatalf("unmerged wrapper status = %q: %+v", check.Status, check)
	}
	for _, want := range []string{"spcc", "自己传 --settings", usage.SettingsEnv, "窗口、缓存、额度和模型名可能显示不全", "静态判断"} {
		if !strings.Contains(check.Detail, want) {
			t.Errorf("detail missing %q: %s", want, check.Detail)
		}
	}
	for _, want := range []string{"docs/api.md", "包装器的 statusLine 约定", usage.SettingsEnv, "statusLine", "skipDangerousModePermissionPrompt", "不要改 ~/.claude/settings.json"} {
		if !strings.Contains(check.Remedy, want) {
			t.Errorf("remedy missing %q: %s", want, check.Remedy)
		}
	}
	for _, secret := range []string{"do-not-print", "SECRET", "exec claude"} {
		if strings.Contains(check.Detail+check.Remedy+check.More, secret) {
			t.Errorf("doctor leaked script content %q: %+v", secret, check)
		}
	}
	if strings.Contains(check.Detail, "mergedcc") {
		t.Errorf("merged wrapper reported as unmerged: %s", check.Detail)
	}

	// A wrapper that references the merge variable is reported as state only.
	check = doctorStatusLine([]providers.ProfileInfo{doctorStatusProfile("mergedcc", "claude", "wrapper", merged)})
	if check.Status != "ok" || !strings.Contains(check.Detail, "mergedcc") || !strings.Contains(check.Detail, usage.SettingsEnv) {
		t.Fatalf("merged wrapper: %+v", check)
	}

	// --settings in profile args also means Argo cannot append its own; the
	// guidance includes removing the argument when it is not a wrapper.
	check = doctorStatusLine([]providers.ProfileInfo{doctorStatusProfile("Custom", "claude", "config", native, "--settings", "/tmp/x.json")})
	if check.Status != "warn" || !strings.Contains(check.Remedy, "移除该参数") {
		t.Fatalf("profile --settings: %+v", check)
	}

	// Unreadable/missing files are "unknown", not a guessed failure.
	check = doctorStatusLine([]providers.ProfileInfo{doctorStatusProfile("Gone", "claude", "wrapper", filepath.Join(bin, "gone"))})
	if check.Status != "unknown" || !strings.Contains(check.Detail, "Gone") || !strings.Contains(check.Detail, "未判断") {
		t.Fatalf("unreadable wrapper: %+v", check)
	}

	// More than three wrappers are counted instead of dumping every name/path.
	profiles := make([]providers.ProfileInfo, 0, 4)
	for _, name := range []string{"a", "b", "c", "d"} {
		profiles = append(profiles, doctorStatusProfile(name, "claude", "wrapper", doctorScript(t, bin, name, "exec claude --settings x \"$@\"\n", 0700)))
	}
	check = doctorStatusLine(profiles)
	if check.Status != "warn" || !strings.Contains(check.Detail, "等 4 个") {
		t.Fatalf("many wrappers: %s", check.Detail)
	}
}
