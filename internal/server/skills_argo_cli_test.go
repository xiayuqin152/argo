package server

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"loom/internal/agent/providers"
	"loom/internal/skills"
)

func TestArgoCLISkillHintBatchPreviewAndInstall(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	t.Setenv("LOOM_CLI_PATH", t.TempDir())
	config, err := providers.ConfigPath()
	if err != nil {
		t.Fatal(err)
	}
	brokenHome := filepath.Join(e.home, "broken-home")
	if err := os.MkdirAll(brokenHome, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(e.home, "missing-target"), filepath.Join(brokenHome, "skills")); err != nil {
		t.Fatal(err)
	}
	write(t, config, `{"profiles":[
		{"name":"Claude","command":"/bin/true","engine":"claude"},
		{"name":"Shared wrapper","command":"/bin/false","engine":"claude","native_home":"`+filepath.Join(e.home, ".claude")+`"},
		{"name":"Broken target","command":"/bin/false","engine":"claude","native_home":"`+brokenHome+`"},
		{"name":"Codex","command":"/bin/true","engine":"codex"}
	]}`)

	var missing struct {
		Targets  []skills.ArgoCLITarget
		Problems []skills.ArgoCLIProblem
	}
	e.api("GET", "/api/skills/argo-cli/missing", nil, &missing)
	wantRoots := []string{filepath.Join(e.home, ".agents/skills"), filepath.Join(e.home, ".claude/skills"), filepath.Join(e.home, ".codex/skills")}
	gotRoots := make([]string, len(missing.Targets))
	for i, target := range missing.Targets {
		gotRoots[i] = target.Target.Root
	}
	if !slices.Equal(gotRoots, wantRoots) {
		t.Fatalf("missing roots = %v, want %v", gotRoots, wantRoots)
	}
	if len(missing.Problems) != 1 || missing.Problems[0].Profile != "Broken target" || missing.Problems[0].Reason == "" {
		t.Fatalf("broken profile suppressed valid results or lost its reason: %+v", missing.Problems)
	}
	if got := missing.Targets[1].Profiles; !slices.Equal(got, []string{"Claude", "Shared wrapper"}) {
		t.Fatalf("shared home was not merged: %v", got)
	}

	var preview struct {
		Reviews  []skills.Review
		Problems []skills.ArgoCLIProblem
	}
	e.api("POST", "/api/skills/argo-cli/preview", map[string]any{}, &preview)
	if len(preview.Reviews) != len(wantRoots) || len(preview.Problems) != 1 {
		t.Fatalf("reviews = %d, want %d", len(preview.Reviews), len(wantRoots))
	}
	ids := make([]string, len(preview.Reviews))
	for i, review := range preview.Reviews {
		ids[i] = review.ID
		if review.Name != "argo-cli" || review.Source.Kind != "builtin" {
			t.Fatalf("unexpected review: %+v", review)
		}
		if _, err := os.Stat(filepath.Join(review.Target.Root, "argo-cli")); !os.IsNotExist(err) {
			t.Fatalf("preview wrote target %s: %v", review.Target.Root, err)
		}
	}
	write(t, filepath.Join(e.home, "source/SKILL.md"), "# Not the builtin")
	var localReview skills.Review
	e.api("POST", "/api/skills/preview", skillPreviewRequest{Target: skills.Target{Scope: "global", CLI: "claude"}, Name: "argo-cli", Source: skills.Source{Kind: "local", Path: filepath.Join(e.home, "source")}}, &localReview)
	if response := e.do("POST", "/api/skills/install", map[string]any{"reviews": []string{localReview.ID}}, bearer); response.Code != 400 {
		t.Fatalf("batch accepted a non-builtin review: %d %s", response.Code, response.Body)
	}
	var installed struct {
		Records  []skills.Record         `json:"records"`
		Failures []argoCLIInstallFailure `json:"failures"`
	}
	e.api("POST", "/api/skills/install", map[string]any{"reviews": ids}, &installed)
	if len(installed.Records) != len(wantRoots) || len(installed.Failures) != 0 {
		t.Fatalf("batch result: %+v", installed)
	}
	for _, root := range wantRoots {
		if _, err := os.Stat(filepath.Join(root, "argo-cli/references/settings.md")); err != nil {
			t.Fatalf("installed skill missing in %s: %v", root, err)
		}
	}
	e.api("GET", "/api/skills/argo-cli/missing", nil, &missing)
	if len(missing.Targets) != 0 || len(missing.Problems) != 1 {
		t.Fatalf("installed targets still hinted or problem disappeared: %+v", missing)
	}
	e.api("POST", "/api/skills/argo-cli/preview", map[string]any{}, &preview)
	if len(preview.Reviews) != 0 || len(preview.Problems) != 1 {
		t.Fatalf("installed targets produced another preview: %+v", preview.Reviews)
	}
}
