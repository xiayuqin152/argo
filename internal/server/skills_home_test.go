package server

import (
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"loom/internal/agent/providers"
	"loom/internal/paths"
	"loom/internal/skills"
)

// Formalized from opus-review/repro/server_skill_profiles_test.go: one real
// skill root reached through a symlink alias, plus wrappers using the engine
// default. Visibility and explicit selection use providers.EffectiveHome.
func TestSkillProfileVisibilityEffectiveHome(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	t.Setenv("LOOM_CLI_PATH", t.TempDir())
	alias := filepath.Join(filepath.Dir(e.home), "home-alias")
	if err := os.Symlink(e.home, alias); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(e.home, ".claude/skills/shared/SKILL.md"), "# Shared")
	config, err := providers.ConfigPath()
	if err != nil {
		t.Fatal(err)
	}
	write(t, config, `{"profiles":[
	 {"name":"Default Claude","command":"/bin/true","engine":"claude"},
	 {"name":"Alias Claude","command":"/bin/true","engine":"claude","native_home":"`+filepath.Join(alias, ".claude")+`"},
	 {"name":"Wrapper Claude","command":"/usr/local/bin/ccr-wrapper","engine":"claude"}]}`)
	type listing struct {
		Target       skills.Target
		Profiles     []string
		ProfileHomes []skillProfileHome
	}
	var list listing
	e.api("GET", "/api/skills?scope=global&cli=claude", nil, &list)
	wantProfiles := []string{"Alias Claude", "Default Claude", "Wrapper Claude"}
	if !slices.Equal(list.Profiles, wantProfiles) {
		t.Fatalf("visible profiles = %v, want %v", list.Profiles, wantProfiles)
	}
	if len(list.ProfileHomes) != 3 {
		t.Fatalf("profile homes = %+v", list.ProfileHomes)
	}
	for _, p := range list.ProfileHomes {
		if !p.Visible || !paths.SameDir(p.Home, filepath.Join(e.home, ".claude")) {
			t.Fatalf("profile %s home/visibility = %+v", p.Name, p)
		}
		wantSource := providers.HomeSourceDefault
		if p.Name == "Alias Claude" {
			wantSource = providers.HomeSourceDeclared
		}
		if p.Source != wantSource {
			t.Fatalf("profile %s source = %q, want %q", p.Name, p.Source, wantSource)
		}
	}
	defaultRoot := list.Target.Root
	for _, name := range []string{"Alias Claude", "Wrapper Claude"} {
		e.api("GET", "/api/skills?scope=global&cli=claude&profile="+url.QueryEscape(name), nil, &list)
		if list.Target.Root != defaultRoot || !slices.Equal(list.Profiles, wantProfiles) {
			t.Fatalf("%s selection resolved differently: %+v", name, list)
		}
	}
}

func TestSkillGeminiCatalogProfileVisibilitySelectionAndProfileView(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	binDir := t.TempDir()
	geminiBin := filepath.Join(binDir, "gemini")
	if err := os.WriteFile(geminiBin, []byte("#!/bin/sh\necho 'gemini 0.59.0'\n"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LOOM_CLI_PATH", binDir)

	customHome := filepath.Join(e.home, "gemini-custom")
	config, err := providers.ConfigPath()
	if err != nil {
		t.Fatal(err)
	}
	write(t, config, `{"profiles":[
	 {"name":"Custom Gemini","command":"/opt/node_modules/@google/gemini-cli/bundle/gemini.js","engine":"other","native_home":"`+customHome+`"},
	 {"name":"Other CLI","command":"other-cli","engine":"other"}]}`)

	// Rescan and inspect GET /api/agents/profiles: detected Gemini CLI has
	// engine="other", skillCLI="gemini", and default ~/.gemini sessionHome,
	// while unknown "other" CLIs stay fail-closed with empty sessionHome and
	// omitted skillCLI.
	w := e.do("GET", "/api/agents/profiles?rescan=1", nil, bearer)
	if w.Code != http.StatusOK {
		t.Fatalf("GET /api/agents/profiles?rescan=1: %d %s", w.Code, w.Body)
	}
	var profiles []profileView
	if err := json.Unmarshal(w.Body.Bytes(), &profiles); err != nil {
		t.Fatal(err)
	}
	var rawProfiles []map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &rawProfiles); err != nil {
		t.Fatal(err)
	}
	byName := map[string]profileView{}
	for _, p := range profiles {
		byName[p.Name] = p
	}
	rawByName := map[string]map[string]any{}
	for _, p := range rawProfiles {
		if name, ok := p["name"].(string); ok {
			rawByName[name] = p
		}
	}

	gem, ok := byName["Gemini CLI"]
	if !ok {
		t.Fatalf("detected Gemini CLI missing from profiles: %+v", profiles)
	}
	if gem.Engine != "other" || gem.SkillCLI != "gemini" || gem.SessionHomeSource != providers.HomeSourceDefault || !paths.SameDir(gem.SessionHome, filepath.Join(e.home, ".gemini")) {
		t.Fatalf("Gemini CLI view = %+v", gem)
	}
	customGem, ok := byName["Custom Gemini"]
	if !ok {
		t.Fatalf("Custom Gemini missing from profiles: %+v", profiles)
	}
	if customGem.Engine != "other" || customGem.SkillCLI != "gemini" || customGem.SessionHomeSource != providers.HomeSourceDeclared || !paths.SameDir(customGem.SessionHome, customHome) {
		t.Fatalf("Custom Gemini view = %+v", customGem)
	}
	other, ok := byName["Other CLI"]
	if !ok {
		t.Fatalf("Other CLI missing from profiles: %+v", profiles)
	}
	if other.Engine != "other" || other.SkillCLI != "" || other.SessionHome != "" || other.SessionHomeSource != providers.HomeSourceUnknown {
		t.Fatalf("Other CLI view = %+v", other)
	}
	if _, hasSkillCLI := rawByName["Other CLI"]["skillCLI"]; hasSkillCLI {
		t.Fatalf("Other CLI should omit empty skillCLI: %+v", rawByName["Other CLI"])
	}

	type listing struct {
		Target       skills.Target
		Profiles     []string
		ProfileHomes []skillProfileHome
	}

	// GET /api/skills?scope=global&cli=gemini lists real Gemini profiles and
	// marks only the default-home one visible at ~/.gemini/skills.
	var list listing
	e.api("GET", "/api/skills?scope=global&cli=gemini", nil, &list)
	if !paths.SameDir(list.Target.Root, filepath.Join(e.home, ".gemini", "skills")) {
		t.Fatalf("gemini default root = %q", list.Target.Root)
	}
	if !slices.Equal(list.Profiles, []string{"Gemini CLI"}) {
		t.Fatalf("gemini visible profiles = %v, want [Gemini CLI]", list.Profiles)
	}
	if len(list.ProfileHomes) != 2 {
		t.Fatalf("gemini profileHomes = %+v, want 2 entries", list.ProfileHomes)
	}
	if list.ProfileHomes[0].Name != "Custom Gemini" || list.ProfileHomes[0].Visible || list.ProfileHomes[0].Source != providers.HomeSourceDeclared {
		t.Fatalf("Custom Gemini profileHome = %+v", list.ProfileHomes[0])
	}
	if list.ProfileHomes[1].Name != "Gemini CLI" || !list.ProfileHomes[1].Visible || list.ProfileHomes[1].Source != providers.HomeSourceDefault {
		t.Fatalf("Gemini CLI profileHome = %+v", list.ProfileHomes[1])
	}

	// Selecting a real Gemini profile succeeds (no HTTP 400).
	e.api("GET", "/api/skills?scope=global&cli=gemini&profile="+url.QueryEscape("Gemini CLI"), nil, &list)
	if !paths.SameDir(list.Target.Root, filepath.Join(e.home, ".gemini", "skills")) || !slices.Equal(list.Profiles, []string{"Gemini CLI"}) {
		t.Fatalf("selected Gemini CLI listing = %+v", list)
	}
	e.api("GET", "/api/skills?scope=global&cli=gemini&profile="+url.QueryEscape("Custom Gemini"), nil, &list)
	if !paths.SameDir(list.Target.Root, filepath.Join(customHome, "skills")) || !slices.Equal(list.Profiles, []string{"Custom Gemini"}) {
		t.Fatalf("selected Custom Gemini listing = %+v", list)
	}

	// Selecting an unrelated "other" CLI under cli=gemini stays fail-closed (400).
	bad := e.do("GET", "/api/skills?scope=global&cli=gemini&profile="+url.QueryEscape("Other CLI"), nil, bearer)
	if bad.Code != http.StatusBadRequest {
		t.Fatalf("selecting Other CLI under cli=gemini: got %d %s, want 400", bad.Code, bad.Body)
	}

	// Shared .agents target includes real Gemini profiles and excludes unknown other CLIs.
	e.api("GET", "/api/skills?scope=global&cli=agents", nil, &list)
	if !paths.SameDir(list.Target.Root, filepath.Join(e.home, ".agents", "skills")) {
		t.Fatalf("agents root = %q", list.Target.Root)
	}
	if !slices.Equal(list.Profiles, []string{"Custom Gemini", "Gemini CLI"}) {
		t.Fatalf("agents profiles = %v, want [Custom Gemini Gemini CLI]", list.Profiles)
	}

	// Missing argo-cli targets endpoint discovers ~/.agents/skills, ~/.gemini/skills, and customHome/skills.
	var missingResp struct {
		Targets  []skills.ArgoCLITarget  `json:"targets"`
		Problems []skills.ArgoCLIProblem `json:"problems"`
	}
	e.api("GET", "/api/skills/argo-cli/missing", nil, &missingResp)
	if len(missingResp.Problems) != 0 {
		t.Fatalf("unexpected argo-cli problems: %+v", missingResp.Problems)
	}
	gotMissing := make([]string, len(missingResp.Targets))
	for i, tgt := range missingResp.Targets {
		gotMissing[i] = tgt.Target.Root
	}
	for _, want := range []string{
		filepath.Join(e.home, ".agents", "skills"),
		filepath.Join(e.home, ".gemini", "skills"),
		filepath.Join(customHome, "skills"),
	} {
		if !slices.ContainsFunc(gotMissing, func(root string) bool { return paths.SameDir(root, want) }) {
			t.Fatalf("missing argo-cli targets %v do not contain %q", gotMissing, want)
		}
	}
}
