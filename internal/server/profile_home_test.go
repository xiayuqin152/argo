package server

import (
	"os"
	"path/filepath"
	"testing"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/paths"
	"loom/internal/sessions"
)

func TestSessionLookupAfterProfileImport(t *testing.T) {
	if isolate(t) {
		return
	}
	s := newSearchTestServer(t)
	launched := sessions.Session{Engine: "codex", Home: paths.Canonical(t.TempDir())}
	s.sessions.AddHome(launched.Engine, launched.Home)
	s.addProfileHomes()
	if err := s.sessions.Warm(t.Context()); err != nil {
		t.Fatal(err)
	}
	p := model.Profile{Name: "Local", Engine: "codex", Command: "persona", Alias: true, NativeHome: t.TempDir()}
	const id = "11111111-2222-4333-8444-555555555555"
	writeSessionReadOutput(t, p.Engine, p.NativeHome, t.TempDir(), id, "start", "more", "answer")
	if err := providers.ImportProfiles([]model.Profile{p}); err != nil {
		t.Fatal(err)
	}
	sess, ok, err := s.lookupSession(t.Context(), p.Engine, id, p.Name, "")
	if err != nil || !ok || !paths.SameDir(sess.Home, p.NativeHome) {
		t.Fatalf("imported native home: got %q, found=%t, err=%v", sess.Home, ok, err)
	}
	// Switching config roots removes the old declaration, not a home
	// registered independently by a running CLI.
	config := os.Getenv("XDG_CONFIG_HOME")
	for _, root := range []string{t.TempDir(), "relative"} {
		t.Setenv("XDG_CONFIG_HOME", config)
		s.addProfileHomes()
		t.Setenv("XDG_CONFIG_HOME", root)
		if _, ok, err := s.lookupSessionReadOnly(t.Context(), p.Engine, id, "", sessions.SessionSource(sess)); ok || err != sessions.ErrSourceChanged {
			t.Errorf("stale profile home after config change to %q: found=%t, err=%v", root, ok, err)
		}
	}
	if !s.sessions.HasHome(launched) {
		t.Error("lost the independently registered launch home")
	}
	if err := s.sessions.Warm(t.Context()); err != nil {
		t.Fatal(err)
	}
	if list, _ := s.sessions.Snapshot(); len(list) != 0 {
		t.Errorf("stale vault after config change: %+v", list)
	}
}

func TestProfileViewsExposeEffectiveHomes(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newHandlerEnv(t, New)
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
