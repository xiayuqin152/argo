package server

import (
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
