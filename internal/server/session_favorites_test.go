package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/argocli"
	"loom/internal/control"
	"loom/internal/sessions"
)

type favoriteVaultView struct {
	Sessions          []vaultRow
	Total, NextOffset int
}

func favoriteFixture(t *testing.T, e *env) {
	t.Helper()
	fake := filepath.Join(filepath.Dir(e.home), "bin", "favorite-agent")
	write(t, fake, "#!/bin/sh\necho 'favorite fixture 1.0'\n")
	if err := os.Chmod(fake, 0700); err != nil {
		t.Fatal(err)
	}
	config, _ := json.Marshal(map[string]any{"profiles": []map[string]string{{"name": "Favorite fixture", "engine": "claude", "command": fake, "native_home": filepath.Join(e.home, ".claude")}}})
	write(t, filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom", "config.json"), string(config))
}
func favoriteRows(e *env, query string) favoriteVaultView {
	var view favoriteVaultView
	e.api("GET", "/api/sessions/vault?"+query, nil, &view)
	return view
}
func favoriteSet(e *env, row vaultRow, value bool) {
	e.api("PUT", "/api/sessions/"+row.ID+"/favorite?engine="+row.Engine, map[string]any{"source": row.Source, "favorite": value}, nil)
}

func TestSessionFavoritesPagingRestartAndSource(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	favoriteFixture(t, e)
	root := sessionRoot(t, e, "favorites")
	e.workspace(root)
	for i := 0; i < 200; i++ {
		p := writeClaudeSession(t, e.home, root, fmt.Sprintf("fav-%03d", i), "favorite needle", "Favorite session")
		if err := os.Chtimes(p, time.Unix(0, 0), time.Unix(0, 0)); err != nil {
			t.Fatal(err)
		}
	}
	write(t, filepath.Join(e.home, ".codex", "sessions", "rollout-shared.jsonl"), `{"type":"session_meta","payload":{"id":"fav-199","cwd":"`+root+`","source":"cli"}}`+"\n"+`{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"favorite needle"}]}}`+"\n")
	if err := e.s.sessions.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	first := favoriteRows(e, "limit=100")
	if first.Total != 201 || len(first.Sessions) != 100 || first.NextOffset != 100 {
		t.Fatalf("201-row paging: %+v", first)
	}
	last := favoriteRows(e, "engine=claude&q=fav-199").Sessions[0]
	for _, s := range first.Sessions {
		if s.ID == last.ID && s.Engine == last.Engine {
			t.Fatal("fixture favorite must be beyond first 100")
		}
	}
	// Read the indexed record directly; internal paths are omitted by the API.
	path := ""
	list, _ := e.s.sessions.Snapshot()
	for _, s := range list {
		if s.Engine == last.Engine && s.ID == last.ID {
			path = s.Transcript
		}
	}
	original, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	favoriteSet(e, last, true)
	filtered := favoriteRows(e, "favorites=1&limit=100")
	if filtered.Total != 1 || len(filtered.Sessions) != 1 || filtered.Sessions[0].ID != last.ID || !filtered.Sessions[0].Favorite {
		t.Fatalf("filter before paging: %+v", filtered)
	}
	codex := favoriteRows(e, "engine=codex").Sessions[0]
	if codex.Favorite || codex.Source == last.Source {
		t.Fatal("same ID leaked across engines")
	}
	e.s.sessions = sessions.New(sessions.Options{})
	if err := e.s.sessions.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := favoriteRows(e, "favorites=1"); got.Total != 1 {
		t.Fatal("restart lost favorite")
	}
	favoriteSet(e, last, false)
	if got := favoriteRows(e, "favorites=1"); got.Total != 0 {
		t.Fatal("unstar did not filter out")
	}
	favoriteSet(e, last, true)
	// Same engine+ID now also exists in an alternate home, without moving its favorite.
	alternate := filepath.Join(filepath.Dir(e.home), "alternate-home")
	replacement := writeClaudeSession(t, alternate, root, last.ID, "different source", "Different source")
	b, _ := os.ReadFile(replacement)
	write(t, replacement, strings.ReplaceAll(string(b), "2026-10-31", "2027-10-31"))
	e.s.sessions.AddHome("claude", filepath.Join(alternate, ".claude"))
	if err := e.s.sessions.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	switched := favoriteRows(e, "engine=claude&q=fav-199").Sessions[0]
	if switched.Source == last.Source || switched.Favorite {
		t.Fatal("favorite crossed native source")
	}
	if err := os.Remove(replacement); err != nil {
		t.Fatal(err)
	}
	if err := e.s.sessions.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	response := e.do("PUT", "/api/sessions/"+last.ID+"/favorite?engine=claude", map[string]any{"source": switched.Source, "favorite": false}, bearer)
	if response.Code != http.StatusConflict {
		t.Fatalf("stale write: %d %s", response.Code, response.Body)
	}
	b, _ = os.ReadFile(path)
	if string(b) != string(original) {
		t.Fatal("favorite modified native transcript")
	}
}

func TestSessionFavoritesBodyCacheAndCleanup(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	favoriteFixture(t, e)
	root := sessionRoot(t, e, "favorites-body")
	e.workspace(root)
	for i := 0; i < 3; i++ {
		writeClaudeSession(t, e.home, root, fmt.Sprintf("body-%d", i), "favoritebodyneedle", "Body fixture")
	}
	if err := e.s.sessions.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	rg, counter := countRG(t)
	e.s.RG = func() string { return rg }
	all := favoriteRows(e, "limit=100").Sessions
	favoriteSet(e, all[0], true)
	favoriteSet(e, all[1], true)
	query := "favorites=1&body=1&q=favoritebodyneedle&limit=1&offset=1"
	view := favoriteRows(e, query)
	if view.Total != 2 || len(view.Sessions) != 1 || view.Sessions[0].ID != all[1].ID {
		t.Fatalf("body favorites paging: %+v", view)
	}
	calls := rgCalls(t, counter)
	favoriteRows(e, query)
	if rgCalls(t, counter) != calls {
		t.Fatal("unchanged query missed cache")
	}
	favoriteSet(e, all[1], false)
	view = favoriteRows(e, query)
	if view.Total != 1 || len(view.Sessions) != 0 || view.NextOffset != 0 || rgCalls(t, counter) <= calls {
		t.Fatalf("unstar kept cached page/total: %+v", view)
	}
	view = favoriteRows(e, "body=1&q=favoritebodyneedle&limit=1&offset=1")
	if view.Total != 3 {
		t.Fatal("favorites flag omitted from body cache key")
	}
	favoriteSet(e, all[2], true)
	for _, q := range []string{"favorites=1", "favorites=1&body=1&q=favoritebodyneedle"} {
		var plan sessionCleanupPlanView
		e.api("POST", "/api/sessions/cleanup-plans?"+q, nil, &plan)
		if plan.Total != 2 {
			t.Fatalf("favorites cleanup scope: %+v", plan)
		}
		for _, entry := range plan.Entries {
			if entry.ID == all[1].ID {
				t.Fatal("unstarred session entered cleanup plan")
			}
		}
	}
	favoriteSet(e, all[0], false)
	favoriteSet(e, all[2], false)
	var empty sessionCleanupPlanView
	e.api("POST", "/api/sessions/cleanup-plans?favorites=1", nil, &empty)
	if empty.Total != 0 {
		t.Fatal("empty favorites cleanup included other sessions")
	}
}

func TestSessionFavoritePageAndCLIBoundary(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	favoriteFixture(t, e)
	root := sessionRoot(t, e, "favorites-auth")
	e.workspace(root)
	writeClaudeSession(t, e.home, root, "auth-fav", "auth prompt", "Auth")
	if err := e.s.sessions.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	row := favoriteRows(e, "").Sessions[0]
	route := "/api/sessions/" + row.ID + "/favorite?engine=claude"
	body := map[string]any{"source": row.Source, "favorite": true}
	if r := e.do("PUT", route, body); r.Code != http.StatusUnauthorized {
		t.Fatalf("unauth page write: %d", r.Code)
	}
	if r := e.do("PUT", route, map[string]any{"source": row.Source}, bearer); r.Code != http.StatusBadRequest {
		t.Fatalf("missing bool: %d", r.Code)
	}
	favoriteSet(e, row, true)
	mux := http.NewServeMux()
	called := false
	mux.HandleFunc("PUT /api/sessions/{id}/favorite", func(w http.ResponseWriter, r *http.Request) { called = true })
	for _, caller := range []cliCaller{{}, {Agent: true, Run: "managed", Workspace: "ws"}, {Agent: true, External: &hostedCaller{}, Workspace: "ws"}} {
		_, err := e.s.cliRequest(context.Background(), mux, argocli.Request{Method: "PUT", Path: route, Body: json.RawMessage(`{"favorite":true,"source":"x"}`)}, caller)
		var refusal *control.Error
		if !errors.As(err, &refusal) || refusal.Code != control.CodeUsage || called {
			t.Fatalf("favorite bypassed CLI allowlist: %v, dispatched=%v", err, called)
		}
	}
	if _, ok := argocli.LookupRoute("PUT /api/sessions/{id}/favorite"); ok {
		t.Fatal("favorite mutation in CLI protocol")
	}
	// Dispatch the real page handler to verify it uses the same request auth path.
	req := httptest.NewRequest("PUT", route, strings.NewReader(`{"favorite":false,"source":"`+row.Source+`"}`))
	req.Host = e.host
	req.Header.Set("Authorization", "Bearer "+testToken)
	result := httptest.NewRecorder()
	e.s.Handler().ServeHTTP(result, req)
	if result.Code != http.StatusOK {
		t.Fatalf("page auth: %d %s", result.Code, result.Body)
	}
}
