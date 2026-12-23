package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
	"loom/internal/sessions"
)

func TestVaultBodyWindowPagingOracle(t *testing.T) {
	if isolate(t) {
		return
	}
	s, home := newVaultBodyCacheServer(t)
	root := sessionRoot(t, &env{home: home}, "window")
	for index := range 237 {
		path := writeClaudeSession(t, home, root, fmt.Sprintf("window-%03d", index), "BODYNEEDLE "+strings.Repeat("中文👩‍💻", 160), "BODYNEEDLE answer")
		stamp := time.Unix(0, 0)
		if err := os.Chtimes(path, stamp, stamp); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.sessions.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	rg, counts := countRG(t)
	s.RG = func() string { return rg }
	steps := []struct {
		offset, limit, calls, start int
	}{
		{0, 20, 1, 0}, {20, 30, 1, 0}, {0, 10, 1, 0},
		{190, 10, 1, 0}, {190, 11, 2, 190}, {200, 20, 2, 190},
		{230, 20, 2, 190}, {237, 20, 2, 190}, {300, 20, 2, 190},
		{189, 1, 3, 189}, {0, 200, 4, 0}, {200, 1, 5, 200},
		{201, 36, 5, 200}, {0, 20, 6, 0},
	}
	oracleRG, oracleCounts := countRG(t)
	for _, step := range steps {
		oracle, err := s.sessions.Search(context.Background(), sessions.SearchOptions{Query: "BODYNEEDLE", Offset: step.offset, Limit: step.limit, Cached: true, RG: oracleRG})
		if err != nil {
			t.Fatal(err)
		}
		markAutoMatches(&oracle, new(canonicalHomes))
		url := fmt.Sprintf("/api/sessions/vault?body=1&q=BODYNEEDLE&offset=%d&limit=%d", step.offset, step.limit)
		got := decodeVaultBody(t, vaultBodyRequest(s, url))
		if got.Total != 237 || got.Total != oracle.Total || got.NextOffset != oracle.NextOffset || got.Offset != step.offset || len(got.Sessions) != len(oracle.Sessions) {
			t.Fatalf("%s pagination diverged: %+v oracle=%+v", url, got, oracle)
		}
		for index, row := range got.Sessions {
			hit := oracle.Sessions[index]
			if row.ID != hit.ID || row.Engine != hit.Engine || !reflect.DeepEqual(row.Matches, hit.Matches) {
				t.Fatalf("%s row %d differs: %+v oracle=%+v", url, index, row, hit)
			}
		}
		entry := s.vaultDecorator().body
		if entry == nil || entry.start != step.start || len(entry.hits) != min(200, 237-step.start) || rgCalls(t, counts) != step.calls {
			t.Fatalf("%s window start=%d size=%d calls=%d want=%+v", url, entry.start, len(entry.hits), rgCalls(t, counts), step)
		}
	}
	t.Logf("14 pages: window rg=%d; original pagination oracle rg=%d; total=237; retained<=200", rgCalls(t, counts), rgCalls(t, oracleCounts))
	for _, suffix := range []string{"&limit=201", "&offset=1000001", "&limit=-1"} {
		if got := vaultBodyRequest(s, "/api/sessions/vault?body=1&q=BODYNEEDLE"+suffix); got.Code != http.StatusBadRequest {
			t.Fatalf("request bound %s returned %d", suffix, got.Code)
		}
	}
	if rgCalls(t, counts) != 6 {
		t.Fatal("invalid request launched rg")
	}
}

func TestVaultBodyWindowNonzeroEmptyAndFavorites(t *testing.T) {
	if isolate(t) {
		return
	}
	s, home := newVaultBodyCacheServer(t)
	root := sessionRoot(t, &env{home: home}, "window-tail")
	for index := range 7 {
		writeClaudeSession(t, home, root, fmt.Sprintf("tail-%d", index), "BODYNEEDLE", "answer")
	}
	if err := s.sessions.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	rg, counts := countRG(t)
	s.RG = func() string { return rg }
	get := func(offset, limit int, suffix string) vaultBodyResponse {
		t.Helper()
		return decodeVaultBody(t, vaultBodyRequest(s, fmt.Sprintf("/api/sessions/vault?body=1&q=BODYNEEDLE&offset=%d&limit=%d%s", offset, limit, suffix)))
	}
	for _, step := range []struct{ offset, limit, size, calls int }{{100, 2, 0, 1}, {7, 1, 0, 1}, {6, 5, 1, 2}, {5, 1, 1, 3}, {0, 3, 3, 4}, {3, 4, 4, 4}} {
		got := get(step.offset, step.limit, "")
		if got.Total != 7 || len(got.Sessions) != step.size || got.NextOffset != nextOffset(7, step.offset, step.limit) || rgCalls(t, counts) != step.calls {
			t.Fatalf("step %+v: %+v calls=%d", step, got, rgCalls(t, counts))
		}
	}
	list, _ := s.sessions.Snapshot()
	favorite := list[0]
	if err := s.sessions.SetFavorite(context.Background(), favorite.Engine, favorite.ID, sessions.SessionSource(favorite), true); err != nil {
		t.Fatal(err)
	}
	got := get(0, 1, "")
	if rgCalls(t, counts) != 5 {
		t.Fatal("favorites revision did not invalidate the window")
	}
	for _, row := range get(0, 7, "").Sessions {
		if row.Favorite != (row.ID == favorite.ID) {
			t.Fatalf("stale favorite decoration: %+v", row)
		}
	}
	got = get(0, 3, "&favorites=1")
	if got.Total != 1 || len(got.Sessions) != 1 || got.Sessions[0].ID != favorite.ID || !got.Sessions[0].Favorite || rgCalls(t, counts) != 6 {
		t.Fatalf("favorites filter reused wrong window: %+v calls=%d", got, rgCalls(t, counts))
	}
	if got := get(1, 2, "&favorites=1"); got.Total != 1 || len(got.Sessions) != 0 || rgCalls(t, counts) != 6 {
		t.Fatalf("favorite empty tail: %+v", got)
	}
}

func TestVaultBodyWindowTruncatedAndCancel(t *testing.T) {
	if isolate(t) {
		return
	}
	s, home := newVaultBodyCacheServer(t)
	root := sessionRoot(t, &env{home: home}, "window-partial")
	for index := range 4 {
		writeClaudeSession(t, home, root, fmt.Sprintf("partial-%d", index), "BODYNEEDLE partial", "answer")
	}
	if err := s.sessions.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	rg, counts := countRG(t)
	held := filepath.Join(t.TempDir(), "partial-rg")
	if err := os.WriteFile(held, []byte(fmt.Sprintf("#!/bin/sh\n%q \"$@\"\nexec sleep 30\n", rg)), 0700); err != nil {
		t.Fatal(err)
	}
	s.RG = func() string { return held }
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	request := httptest.NewRequest(http.MethodGet, "/api/sessions/vault?body=1&q=BODYNEEDLE&limit=1", nil).WithContext(ctx)
	w := httptest.NewRecorder()
	s.listSessionVault(w, request)
	var partial vaultBodyResponse
	if err := json.Unmarshal(w.Body.Bytes(), &partial); err != nil {
		t.Fatal(err)
	}
	if w.Code != http.StatusOK || !partial.Truncated || partial.Total != 4 || len(partial.Sessions) != 1 || partial.NextOffset != 1 || rgCalls(t, counts) != 1 {
		t.Fatalf("partial response: code=%d %+v calls=%d", w.Code, partial, rgCalls(t, counts))
	}
	w = vaultBodyRequest(s, "/api/sessions/vault?body=1&q=BODYNEEDLE&offset=1&limit=2")
	var cached vaultBodyResponse
	if err := json.Unmarshal(w.Body.Bytes(), &cached); err != nil {
		t.Fatal(err)
	}
	if w.Code != http.StatusOK || !cached.Truncated || cached.Total != 4 || len(cached.Sessions) != 2 || cached.NextOffset != 3 || rgCalls(t, counts) != 1 {
		t.Fatalf("cached partial response: code=%d %+v calls=%d", w.Code, cached, rgCalls(t, counts))
	}
	entry := s.vaultDecorator().body
	ctx, stop := context.WithCancel(context.Background())
	stop()
	w = httptest.NewRecorder()
	request = httptest.NewRequest(http.MethodGet, "/api/sessions/vault?body=1&q=other&limit=1", nil).WithContext(ctx)
	s.listSessionVault(w, request)
	if w.Code == http.StatusOK || s.vaultDecorator().body != entry || len(s.sessionSearchSlots) != 0 {
		t.Fatalf("canceled miss changed cache or leaked slot: code=%d", w.Code)
	}
}

func TestVaultBodyWindowCoverageAndStamp(t *testing.T) {
	attribution := &vaultIndex{revision: 3}
	entry := &vaultBodyEntry{gen: 7, rev: 3, attribution: attribution, start: 50, total: 300, hits: make([]vaultBodyHit, 200)}
	decorator := &vaultDecorator{body: entry}
	for _, step := range []struct {
		offset, limit int
		covered       bool
	}{{0, 1, false}, {49, 2, false}, {50, 200, true}, {249, 1, true}, {249, 2, false}, {250, 1, false}, {299, 5, false}, {300, 200, true}, {1000000, 200, true}} {
		if got := decorator.bodyCache(7, attribution, vaultBodyKey{}, step.offset, step.limit); (got != nil) != step.covered {
			t.Fatalf("coverage %+v: %v", step, got != nil)
		}
	}
	for _, key := range []vaultBodyKey{{query: "changed"}, {engine: "changed"}, {project: "changed"}, {ws: "changed"}, {who: "changed"}, {task: "changed"}, {hideEmpty: "changed"}, {older: "changed"}, {favorites: "changed"}, {favoritesRevision: 1}} {
		if decorator.bodyCache(7, attribution, key, 50, 1) != nil {
			t.Fatalf("changed query identity reused window: %+v", key)
		}
	}
	if decorator.bodyCache(8, attribution, vaultBodyKey{}, 50, 1) != nil || decorator.bodyCache(7, &vaultIndex{revision: 3}, vaultBodyKey{}, 50, 1) != nil {
		t.Fatal("generation or attribution pointer stamp was ignored")
	}
	attribution.revision++
	if decorator.bodyCache(7, attribution, vaultBodyKey{}, 50, 1) != nil {
		t.Fatal("attribution revision stamp was ignored")
	}
}

func TestVaultBodyWindowRedecoratesPage(t *testing.T) {
	if isolate(t) {
		return
	}
	s, home := newVaultBodyCacheServer(t)
	root := sessionRoot(t, &env{home: home}, "window-decoration")
	writeClaudeSession(t, home, root, "decorated", "BODYNEEDLE", "native title")
	if err := s.sessions.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	rg, counts := countRG(t)
	s.RG = func() string { return rg }
	const query = "/api/sessions/vault?body=1&q=BODYNEEDLE&limit=1"
	before := decodeVaultBody(t, vaultBodyRequest(s, query))
	manifest := model.Manifest{Version: 1, ID: store.NewID(), RootSessionID: "decorated", Created: time.Now(), Title: "fresh run title", Profile: model.Profile{Name: "removed-profile", Engine: "claude"}}
	if err := store.Create(manifest); err != nil {
		t.Fatal(err)
	}
	config, err := json.Marshal(map[string]any{"profiles": []model.Profile{{Name: "Declared", Engine: "claude", Command: "fakecc", NativeHome: filepath.Join(home, ".claude")}}})
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom", "config.json"), string(config))
	after := decodeVaultBody(t, vaultBodyRequest(s, query+"&limit=2"))
	if len(after.Sessions) != 1 || rgCalls(t, counts) != 1 || after.Scan.Generation != before.Scan.Generation {
		t.Fatalf("decoration fixture missed stable window: %+v calls=%d", after, rgCalls(t, counts))
	}
	row := after.Sessions[0]
	if row.Title != manifest.Title || row.Profile != "" || row.ProfileMissing != manifest.Profile.Name || !reflect.DeepEqual(row.ResumeProfiles, []string{"Declared"}) || !reflect.DeepEqual(row.Matches, before.Sessions[0].Matches) {
		t.Fatalf("cached body did not re-decorate: %+v", row)
	}
}
