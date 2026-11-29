package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"loom/internal/agent/providers"
)

func TestDoctorArgoCLISkillWarnsAndClears(t *testing.T) {
	if isolate(t) {
		return
	}
	home := setupTestHome(t)
	bin := filepath.Join(home, "bin")
	t.Setenv("LOOM_CLI_PATH", bin)
	fakeDoctorCLI(t, bin, "claude", "2.1.289 (Claude Code)", "--plugin-dir\n--session-id\n--append-system-prompt\n--resume\n--fork-session\n")
	fakeDoctorCLI(t, bin, "sharedcc", "2.1.289 (Claude Code)", "")
	config, err := providers.ConfigPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(config), 0700); err != nil {
		t.Fatal(err)
	}
	brokenHome := filepath.Join(home, "broken-home")
	if err := os.MkdirAll(brokenHome, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(home, "missing-target"), filepath.Join(brokenHome, "skills")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(config, []byte(`{"profiles":[{"name":"Configured Claude","command":"claude"},{"name":"Shared wrapper","command":"sharedcc"},{"name":"Broken target","command":"fake-broken","engine":"claude","native_home":"`+brokenHome+`"}]}`), 0600); err != nil {
		t.Fatal(err)
	}

	check := doctorFindCheck(diagnosticReport{Checks: doctorCLIs(context.Background(), false)}, "skills.argo-cli")
	if check.Status != "warn" || !strings.Contains(check.Detail, "1 个 CLI 技能目录") || !strings.Contains(check.Detail, "1 个 CLI 配置或技能目录检查失败") || !strings.Contains(check.More, filepath.Join(home, ".claude/skills")) || !strings.Contains(check.More, "Broken target：") {
		t.Fatalf("missing skill check with partial problem: %+v", check)
	}
	if strings.Count(check.More, filepath.Join(home, ".claude/skills")) != 1 {
		t.Fatalf("shared-home wrappers produced duplicate doctor targets: %+v", check)
	}
	dir := filepath.Join(home, ".claude/skills/argo-cli")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("# Argo CLI\n"), 0600); err != nil {
		t.Fatal(err)
	}
	check = doctorFindCheck(diagnosticReport{Checks: doctorCLIs(context.Background(), false)}, "skills.argo-cli")
	if check.Status != "warn" || strings.Contains(check.Detail, "缺少") || !strings.Contains(check.More, "Broken target：") {
		t.Fatalf("broken profile hid installed target or did not stay WARN: %+v", check)
	}
	if err := os.WriteFile(config, []byte(`{"profiles":[{"name":"Configured Claude","command":"claude"},{"name":"Shared wrapper","command":"sharedcc"}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	check = doctorFindCheck(diagnosticReport{Checks: doctorCLIs(context.Background(), false)}, "skills.argo-cli")
	if check.Status != "ok" || !strings.Contains(check.Detail, "1 个 CLI 技能目录均已安装") {
		t.Fatalf("installed skill check: %+v", check)
	}
}
