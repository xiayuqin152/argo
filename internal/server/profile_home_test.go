package server

import (
	"os"
	"path/filepath"
	"testing"

	"loom/internal/agent/providers"
	"loom/internal/paths"
)

func TestProfileViewsExposeEffectiveHomes(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	fakeAgent(t, e)
	alias := filepath.Join(filepath.Dir(e.home), "home-alias")
	if err := os.Symlink(e.home, alias); err != nil {
		t.Fatal(err)
	}
	custom := filepath.Join(e.home, ".codex-alt")
	write(t, filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom", "config.json"), `{"profiles":[
	 {"name":"Default wrapper","engine":"claude","command":"fakecc"},
	 {"name":"Alias wrapper","engine":"claude","command":"fakecc","native_home":"`+filepath.Join(alias, ".claude")+`"},
	 {"name":"codex-alt","engine":"codex","command":"codex-alt","native_home":"`+custom+`"},
	 {"name":"Other CLI","engine":"other","command":"other-cli"}]}`)
	var list []profileView
	e.api("GET", "/api/agents/profiles", nil, &list)
	byName := map[string]profileView{}
	for _, p := range list {
		byName[p.Name] = p
	}
	for _, tc := range []struct {
		name, home string
		source     providers.HomeSource
	}{
		{"Default wrapper", filepath.Join(e.home, ".claude"), providers.HomeSourceDefault},
		{"Alias wrapper", filepath.Join(e.home, ".claude"), providers.HomeSourceDeclared},
		{"codex-alt", custom, providers.HomeSourceDeclared},
	} {
		p := byName[tc.name]
		if p.SessionHomeSource != tc.source || !paths.SameDir(p.SessionHome, tc.home) {
			t.Fatalf("%s session home = %q/%q, want %q/%q", tc.name, p.SessionHome, p.SessionHomeSource, tc.home, tc.source)
		}
	}
	if p := byName["Other CLI"]; p.SessionHome != "" || p.SessionHomeSource != providers.HomeSourceUnknown {
		t.Fatalf("other engine session home = %q/%q", p.SessionHome, p.SessionHomeSource)
	}
}
