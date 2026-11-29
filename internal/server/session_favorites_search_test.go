package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/sessions"
	"loom/internal/workspace"
)

// Handler-level acceptance deliberately needs no listener, ptyd or daemon.
// TestMain supplies private HOME/XDG and excludes installed agent CLIs.
func TestFavoriteSearchPrivateHandlers(t *testing.T) {
	if restart := os.Getenv("LOOM_TEST_FAVORITES_RESTART_ROOT"); restart != "" {
		ix := sessions.New(sessions.Options{CacheDir: filepath.Join(restart, "cache"), FavoritesPath: filepath.Join(restart, "state", "session-favorites.json"), ClaudeHomes: []string{filepath.Join(restart, ".claude")}, CodexHomes: []string{filepath.Join(restart, ".codex")}})
		if err := ix.Scan(context.Background()); err != nil {
			t.Fatal(err)
		}
		favorites, err := ix.Favorites()
		if err != nil {
			t.Fatal(err)
		}
		rows, _ := ix.Snapshot()
		count := 0
		for _, row := range rows {
			if favorites.Contains(row) {
				count++
				if row.Engine != "claude" || row.ID == "favorite-102" {
					t.Fatalf("process restart changed favorite identity: %+v", row)
				}
			}
		}
		if count != 100 || len(rows) != 104 {
			t.Fatalf("process restart: favorites=%d sessions=%d", count, len(rows))
		}
		t.Log("fresh test process reloaded 100 favorites and 104 native rows from private disk")
		return
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	for key, sub := range map[string]string{"XDG_CONFIG_HOME": "config", "XDG_STATE_HOME": "state", "XDG_CACHE_HOME": "cache", "XDG_DATA_HOME": "data", "XDG_RUNTIME_DIR": "run"} {
		dir := filepath.Join(home, sub)
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		t.Setenv(key, dir)
	}
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("CODEX_HOME", "")
	options := sessions.Options{
		CacheDir:      filepath.Join(home, "cache"),
		FavoritesPath: filepath.Join(home, "state", "session-favorites.json"),
		TrashDir:      filepath.Join(home, "trash"),
	}
	s := &Server{
		ctx:                context.Background(),
		sessions:           sessions.New(options),
		WS:                 workspace.OpenAt(filepath.Join(home, "workspaces.json")),
		sessionSearchSlots: make(chan struct{}, 2),
	}
	favoriteFixture(t, &env{home: home})
	rg, counts := countRG(t)
	s.RG = func() string { return rg }
	for i := 0; i < 103; i++ {
		p := writeClaudeSession(t, home, "/private/repo", fmt.Sprintf("favorite-%03d", i), "privatefavoritebodyneedle", "Private favorite")
		if err := os.Chtimes(p, time.Unix(0, 0), time.Unix(0, 0)); err != nil {
			t.Fatal(err)
		}
	}
	write(t, filepath.Join(home, ".codex", "sessions", "rollout-shared.jsonl"),
		`{"type":"session_meta","payload":{"id":"favorite-102","cwd":"/private/repo","source":"cli"}}`+"\n"+
			`{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"privatefavoritebodyneedle"}]}}`+"\n")
	scan := func() {
		t.Helper()
		if err := s.sessions.Scan(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	list := func(query string) favoriteVaultView {
		t.Helper()
		w := httptest.NewRecorder()
		s.listSessionVault(w, httptest.NewRequest(http.MethodGet, "/api/sessions/vault?"+query, nil))
		if w.Code != http.StatusOK {
			t.Fatalf("list %s: %d %s", query, w.Code, w.Body)
		}
		var result favoriteVaultView
		if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	set := func(row vaultRow, favorite bool) int {
		t.Helper()
		body, _ := json.Marshal(map[string]any{"source": row.Source, "favorite": favorite})
		r := httptest.NewRequest(http.MethodPut, "/api/sessions/"+row.ID+"/favorite?engine="+row.Engine, strings.NewReader(string(body)))
		r.SetPathValue("id", row.ID)
		w := httptest.NewRecorder()
		s.setSessionFavorite(w, r)
		return w.Code
	}
	scan()
	all := list("engine=claude&limit=200")
	if all.Total != 103 || len(all.Sessions) != 103 {
		t.Fatalf("private fixture: %+v", all)
	}
	for _, row := range all.Sessions[2:] {
		if code := set(row, true); code != http.StatusOK {
			t.Fatalf("favorite %s: %d", row.ID, code)
		}
	}
	// Neither the two unstarred sessions preceding them nor another engine's
	// identical ID may enter either favorites page or its total.
	query := "favorites=1&body=1&q=privatefavoritebodyneedle&limit=100"
	first := list(query)
	last := list(query + "&offset=100")
	if first.Total != 101 || len(first.Sessions) != 100 || first.NextOffset != 100 || last.Total != 101 || len(last.Sessions) != 1 || last.NextOffset != 0 {
		t.Fatalf("filtered body pages: first=%d/%d/%d last=%d/%d/%d", first.Total, len(first.Sessions), first.NextOffset, last.Total, len(last.Sessions), last.NextOffset)
	}
	seen := map[string]bool{}
	for _, row := range append(first.Sessions, last.Sessions...) {
		if row.Engine != "claude" || !row.Favorite || seen[row.ID] || row.ID == "favorite-000" || row.ID == "favorite-001" {
			t.Fatalf("cross-page/source leak: %+v", row)
		}
		seen[row.ID] = true
	}
	calls := rgCalls(t, counts)
	list(query + "&offset=100")
	if rgCalls(t, counts) != calls {
		t.Fatal("unchanged body page missed cache")
	}
	if code := set(last.Sessions[0], false); code != http.StatusOK {
		t.Fatalf("unstar last page: %d", code)
	}
	if got := list(query + "&offset=100"); got.Total != 100 || len(got.Sessions) != 0 || got.NextOffset != 0 || rgCalls(t, counts) <= calls {
		t.Fatalf("obsolete page after unstar: %+v", got)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	restart := exec.CommandContext(ctx, exe, "-test.run=^TestFavoriteSearchPrivateHandlers$", "-test.v")
	restart.Env = append(os.Environ(), "LOOM_TEST_FAVORITES_RESTART_ROOT="+home)
	output, err := restart.CombinedOutput()
	if err != nil {
		t.Fatalf("fresh process: %v\n%s", err, output)
	}
	t.Logf("%s", output)
	// A new Index reads the durable preference file and native sources again.
	s.sessions = sessions.New(options)
	scan()
	if got := list(query); got.Total != 100 || len(got.Sessions) != 100 {
		t.Fatalf("restart favorites: %+v", got)
	}
	codex := list("engine=codex").Sessions[0]
	if codex.Favorite || codex.Source == last.Sessions[0].Source {
		t.Fatal("favorite crossed engines after restart")
	}
	old := first.Sessions[0]
	oldPath := ""
	if snap, _ := s.sessions.Snapshot(); len(snap) > 0 {
		for _, row := range snap {
			if row.Engine == old.Engine && row.ID == old.ID && sessions.SessionSource(row) == old.Source {
				oldPath = row.Transcript
				break
			}
		}
	}
	alternate := filepath.Join(home, "alternate")
	replacement := writeClaudeSession(t, alternate, "/private/repo", old.ID, "replacementprivatebodyneedle", "Replacement source")
	b, err := os.ReadFile(replacement)
	if err != nil {
		t.Fatal(err)
	}
	write(t, replacement, strings.ReplaceAll(string(b), "2026-10-31", "2027-10-31"))
	if err := os.Remove(oldPath); err != nil {
		t.Fatal(err)
	}
	s.sessions.AddHome("claude", filepath.Join(alternate, ".claude"))
	scan()
	switched := list("engine=claude&q=" + old.ID).Sessions[0]
	if switched.Source == old.Source || switched.Favorite {
		t.Fatal("favorite followed an unrelated native source")
	}
	if code := set(old, true); code != http.StatusConflict {
		t.Fatalf("stale native source write: %d", code)
	}
	if got := list(query); got.Total != 99 {
		t.Fatalf("source replacement reused favorite body cache: %+v", got)
	}
	// Removing a favorite publishes a new generation and removes its body hit.
	if _, err := s.sessions.Delete(context.Background(), first.Sessions[1].Engine, first.Sessions[1].ID, first.Sessions[1].Source, nil); err != nil {
		t.Fatal(err)
	}
	if got := list(query); got.Total != 98 {
		t.Fatalf("removed favorite remained searchable: %+v", got)
	}
	t.Log("private JSONL + real rg: filtered 101 favorites over two pages, cache invalidated by unstar/source/delete, restart persisted 100, cross-engine/source isolated")
}
