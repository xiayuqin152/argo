package skills

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"loom/internal/agent/model"
)

func TestArgoCLITargetsMergeHomesAndDetectInstalled(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("CODEX_HOME", "")
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(filepath.Dir(home), "claude-home-alias")
	if err := os.Symlink(filepath.Join(home, ".claude"), alias); err != nil {
		t.Fatal(err)
	}
	custom := filepath.Join(home, "custom-claude")
	profiles := []model.Profile{
		{Name: "Claude", Command: "claude", Engine: "claude"},
		{Name: "Alias wrapper", Command: "aliascc", Engine: "claude", NativeHome: alias},
		{Name: "Default wrapper", Command: "defaultcc", Engine: "claude"},
		{Name: "Custom wrapper", Command: "customcc", Engine: "claude", NativeHome: custom},
		{Name: "Codex", Command: "codex", Engine: "codex"},
		{Name: "Codex wrapper", Command: "codexcc", Engine: "codex"},
		{Name: "Hidden", Command: "hidden", Engine: "claude", NativeHome: filepath.Join(home, "hidden"), Hidden: true},
		{Name: "Other", Command: "other", Engine: "other"},
	}
	writeSkill := func(root string) {
		t.Helper()
		dir := filepath.Join(root, "argo-cli")
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("# Argo CLI\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}

	targets, problems := ArgoCLITargets(profiles)
	if len(problems) != 0 {
		t.Fatalf("unexpected problems: %+v", problems)
	}
	wantRoots := []string{
		filepath.Join(home, ".agents/skills"),
		filepath.Join(home, ".claude/skills"),
		filepath.Join(home, ".codex/skills"),
		filepath.Join(custom, "skills"),
	}
	gotRoots := make([]string, len(targets))
	for i, target := range targets {
		gotRoots[i] = target.Target.Root
		if !target.Missing {
			t.Fatalf("empty target is not missing: %+v", target)
		}
	}
	if !slices.Equal(gotRoots, wantRoots) {
		t.Fatalf("roots = %v, want %v", gotRoots, wantRoots)
	}
	if got := targets[1].Profiles; !slices.Equal(got, []string{"Alias wrapper", "Claude", "Default wrapper"}) {
		t.Fatalf("shared-home wrappers were not merged: %v", got)
	}

	writeSkill(targets[1].Target.Root)
	targets, problems = ArgoCLITargets(profiles)
	if len(problems) != 0 {
		t.Fatalf("unexpected problems: %+v", problems)
	}
	if targets[1].Missing {
		t.Fatal("installed argo-cli is still reported missing")
	}
	for _, target := range targets {
		writeSkill(target.Target.Root)
	}
	targets, problems = ArgoCLITargets(profiles)
	if len(problems) != 0 {
		t.Fatalf("unexpected problems: %+v", problems)
	}
	for _, target := range targets {
		if target.Missing {
			t.Fatalf("installed target reported missing: %+v", target)
		}
	}
}

func TestArgoCLITargetsKeepsValidTargetsWhenProfilesFail(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("CODEX_HOME", "")
	resolveHome := filepath.Join(home, "resolve-home")
	if err := os.MkdirAll(resolveHome, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(home, "missing-target"), filepath.Join(resolveHome, "skills")); err != nil {
		t.Fatal(err)
	}
	currentHome := filepath.Join(home, "current-home")
	if err := os.MkdirAll(filepath.Join(currentHome, "skills"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(currentHome, "skills/argo-cli"), []byte("not a directory"), 0600); err != nil {
		t.Fatal(err)
	}
	profiles := []model.Profile{
		{Name: "Good CLI", Command: "fake-cc", Engine: "claude"},
		{Name: "Broken home", Command: "fake-broken-home", Engine: "claude", NativeHome: "relative-home"},
		{Name: "Broken target", Command: "fake-broken-target", Engine: "claude", NativeHome: resolveHome},
		{Name: "Broken current", Command: "fake-broken-current", Engine: "claude", NativeHome: currentHome},
	}
	targets, problems := ArgoCLITargets(profiles)
	if len(targets) != 1 || targets[0].Target.Root != filepath.Join(home, ".claude/skills") || !targets[0].Missing {
		t.Fatalf("valid target was suppressed: %+v", targets)
	}
	got := map[string]string{}
	for _, problem := range problems {
		got[problem.Profile] = problem.Reason
	}
	for _, name := range []string{"Broken home", "Broken target", "Broken current"} {
		if got[name] == "" {
			t.Errorf("missing problem for %s: %+v", name, problems)
		}
	}
	if len(problems) != 3 {
		t.Fatalf("problems = %+v, want three independent failures", problems)
	}
}

func TestArgoCLITargetsDetectsRealGeminiProfiles(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("CODEX_HOME", "")

	custom := filepath.Join(home, "custom-gemini")
	profiles := []model.Profile{
		{Name: "Gemini CLI", Command: "gemini", Path: filepath.Join(home, "bin", "gemini"), Engine: "other"},
		{Name: "Gemini npm", Command: "gem", Path: "/usr/lib/node_modules/@google/gemini-cli/bundle/gemini.js", Engine: "other"},
		{Name: "Gemini link", Command: "gm", Links: []string{"gemini"}, Engine: "other"},
		{Name: "Gemini custom", Command: "gemini", Engine: "other", NativeHome: custom},
		{Name: "Gemini hidden", Command: "gemini", Engine: "other", NativeHome: filepath.Join(home, "hidden-gemini"), Hidden: true},
		{Name: "OpenCode", Command: "opencode", Engine: "other"},
		{Name: "Other CLI", Command: "other-cli", Engine: "other"},
	}

	targets, problems := ArgoCLITargets(profiles)
	if len(problems) != 0 {
		t.Fatalf("unexpected problems: %+v", problems)
	}
	wantRoots := []string{
		filepath.Join(home, ".agents/skills"),
		filepath.Join(home, ".gemini/skills"),
		filepath.Join(custom, "skills"),
	}
	gotRoots := make([]string, len(targets))
	for i, target := range targets {
		gotRoots[i] = target.Target.Root
		if !target.Missing {
			t.Fatalf("empty target reported not missing: %+v", target)
		}
	}
	if !slices.Equal(gotRoots, wantRoots) {
		t.Fatalf("roots = %v, want %v", gotRoots, wantRoots)
	}
	if targets[0].Target.CLI != "agents" || !slices.Equal(targets[0].Profiles, []string{"Gemini CLI", "Gemini custom", "Gemini link", "Gemini npm"}) {
		t.Fatalf("shared .agents target = %+v", targets[0])
	}
	if targets[1].Target.CLI != "gemini" || !slices.Equal(targets[1].Profiles, []string{"Gemini CLI", "Gemini link", "Gemini npm"}) {
		t.Fatalf("default .gemini target = %+v", targets[1])
	}
	if targets[2].Target.CLI != "gemini" || !slices.Equal(targets[2].Profiles, []string{"Gemini custom"}) {
		t.Fatalf("custom .gemini target = %+v", targets[2])
	}

	// Installing argo-cli into ~/.gemini/skills marks that target present.
	dir := filepath.Join(targets[1].Target.Root, "argo-cli")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("# Argo CLI\n"), 0600); err != nil {
		t.Fatal(err)
	}
	targets, problems = ArgoCLITargets(profiles)
	if len(problems) != 0 {
		t.Fatalf("unexpected problems after install: %+v", problems)
	}
	if targets[1].Missing {
		t.Fatalf("installed ~/.gemini/skills/argo-cli still reported missing: %+v", targets[1])
	}
}
