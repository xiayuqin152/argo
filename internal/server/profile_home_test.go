package server

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/paths"
	"loom/internal/rgdist/rgtest"
	"loom/internal/sessions"
	"loom/internal/workspace"
)

func checkProfileHomeSearch(t *testing.T, s *Server, want sessions.Session) {
	t.Helper()
	w, _ := searchRequest(t, s, "/api/sessions/search?q=findme")
	var result sessions.SearchResult
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &result) != nil ||
		len(result.Sessions) != 1 || result.Sessions[0].Source != sessions.SessionSource(want) {
		t.Fatalf("want only source %q, got %d %s", sessions.SessionSource(want), w.Code, w.Body)
	}
}

func TestSessionSearchAfterProfileImport(t *testing.T) {
	if isolate(t) {
		return
	}
	rg := rgtest.Require(t)
	s, _ := newVaultBodyCacheServer(t)
	t.Setenv("SHELL", "/bin/false")
	s.RG = func() string { return rg }
	if err := s.sessions.Warm(t.Context()); err != nil {
		t.Fatal(err)
	}
	cwd := t.TempDir()
	p := model.Profile{Name: "Local", Engine: "codex", Command: "persona", NativeHome: filepath.Join(t.TempDir(), "account")}
	want := sessions.Session{Engine: p.Engine, ID: "11111111-2222-4333-8444-555555555555"}
	if err := providers.ImportProfiles([]model.Profile{p}); err != nil {
		t.Fatal(err)
	}
	for _, mark := range []string{"first", "second"} {
		want.Home = paths.Canonical(t.TempDir())
		want.Transcript = writeSessionReadOutput(t, p.Engine, want.Home, cwd, want.ID, mark, "findme", "answer")
		if err := os.Symlink(want.Home, p.NativeHome+".new"); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(p.NativeHome+".new", p.NativeHome); err != nil {
			t.Fatal(err)
		}
		checkProfileHomeSearch(t, s, want)
	}
	// Another spelling of the same home keeps the warm index.
	gen := s.sessions.SnapshotGeneration()
	p.NativeHome = want.Home
	if err := providers.ImportProfiles([]model.Profile{p}); err != nil {
		t.Fatal(err)
	}
	checkProfileHomeSearch(t, s, want)
	if waitVaultBodyScan(t, s).Generation != gen {
		t.Error("same physical home triggered another scan")
	}
	// A pending vault refresh must not search a removed profile's files.
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	gate := &vaultBodyScanGate{Context: s.ctx, entered: make(chan struct{}), release: make(chan struct{})}
	s.ctx = gate
	defer close(gate.release)
	page := decodeVaultBody(t, vaultBodyRequest(s, "/api/sessions/vault?body=1&q=findme"))
	if page.Total != 0 {
		t.Errorf("vault searched a removed profile during refresh: %d hits", page.Total)
	}
	if _, list, err := s.sessionViewRows(t.Context(), workspace.Workspace{}, nil, false, "", false); err != nil || len(list) != 0 {
		t.Errorf("completion still includes a removed profile: %d sessions, %v", len(list), err)
	}
}

func TestResumePreviewAfterProfileHomeChange(t *testing.T) {
	s, body, id, _, _ := savedLaunchFixture(t, "codex")
	s.sessions = sessions.New(sessions.Options{CacheDir: t.TempDir()})
	s.addProfileHomes()
	if err := s.sessions.Scan(t.Context()); err != nil {
		t.Fatal(err)
	}
	plan, refused := s.prepareSessionPreview(t.Context(), body, id)
	if refused != nil {
		t.Fatal(refused.err)
	}
	body.Source = sessions.SessionSource(plan.sess)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if _, refused := s.prepareSessionPreview(t.Context(), body, id); refused == nil || refused.err != sessions.ErrSourceChanged {
		t.Errorf("preview still trusted the previous configuration's home: %+v", refused)
	}
}

func TestSessionLookupAfterLoginHomeChange(t *testing.T) {
	rg := rgtest.Require(t)
	s := newSearchTestServer(t)
	s.RG = func() string { return rg }
	want := sessions.Session{Engine: "claude", ID: "same-id"}
	cwd := t.TempDir()
	for _, label := range []string{"first", "second"} {
		home := paths.Canonical(t.TempDir())
		s.LoginEnvPeek = func() ([]string, bool) { return []string{"HOME=" + home}, true }
		want.Home = filepath.Join(home, ".claude")
		want.Transcript = writeSessionReadOutput(t, want.Engine, want.Home, cwd, want.ID, label, "findme", "answer")
		checkProfileHomeSearch(t, s, want)
		row, ok, err := s.lookupSession(t.Context(), want.Engine, want.ID, "", "")
		if !ok || err != nil || row.FirstPrompt != label {
			t.Fatalf("login %s lookup: %+v, %v", label, row, err)
		}
	}
}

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
