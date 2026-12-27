package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"loom/internal/sessions"
	"loom/internal/workspace"
	"loom/internal/workspace/workspacetest"
)

func TestVaultSourceBodyWindowIntersection(t *testing.T) {
	if isolate(t) {
		return
	}
	s, home := newVaultBodyCacheServer(t)
	root := sessionRoot(t, &env{home: home}, "source-window")
	for number := range 238 {
		path := writeClaudeSession(t, home, filepath.Join(root, fmt.Sprintf("copy-%d", number%2)), fmt.Sprintf("shared-%03d", number/2), fmt.Sprintf("BODYNEEDLE source-%03d", number), "synthetic")
		if err := os.Chtimes(path, time.Unix(0, 0), time.Unix(0, 0)); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.sessions.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	list, _ := s.sessions.Snapshot()
	if len(list) != 238 {
		t.Fatalf("physical sources collapsed: %d", len(list))
	}
	_, _, err := sessions.Select(list, "claude", "shared-000", sessions.Selection{})
	var ambiguous *sessions.AmbiguousError
	if !errors.As(err, &ambiguous) || len(ambiguous.Choices) != 2 {
		t.Fatalf("duplicate native ID did not require source: %v", err)
	}
	rg, counts := countRG(t)
	oracleRG, _ := countRG(t)
	s.RG = func() string { return rg }
	for _, step := range []struct{ offset, limit, calls int }{
		{0, 20, 1}, {20, 20, 1}, {190, 10, 1}, {190, 11, 2}, {200, 20, 2}, {0, 20, 3},
	} {
		oracle, err := s.sessions.Search(context.Background(), sessions.SearchOptions{Query: "BODYNEEDLE", Offset: step.offset, Limit: step.limit, Cached: true, RG: oracleRG})
		if err != nil {
			t.Fatal(err)
		}
		markAutoMatches(&oracle, new(canonicalHomes))
		got := decodeVaultBody(t, vaultBodyRequest(s, fmt.Sprintf("/api/sessions/vault?body=1&q=BODYNEEDLE&offset=%d&limit=%d", step.offset, step.limit)))
		if got.Total != 238 || got.Offset != step.offset || got.NextOffset != oracle.NextOffset || len(got.Sessions) != len(oracle.Sessions) || rgCalls(t, counts) != step.calls {
			t.Fatalf("page %+v: %+v calls=%d", step, got, rgCalls(t, counts))
		}
		for index, row := range got.Sessions {
			hit := oracle.Sessions[index]
			selected, ok, err := sessions.Select(list, row.Engine, row.ID, sessions.Selection{Source: row.Source})
			if err != nil || !ok || row.Source != hit.Source || row.ID != hit.ID || row.CWD != hit.CWD || selected.CWD != row.CWD || !reflect.DeepEqual(row.Matches, hit.Matches) {
				t.Fatalf("wrong source on %+v: row=%+v oracle=%+v selected=%+v err=%v", step, row, hit, selected, err)
			}
		}
	}
	chosen := list[0]
	if err := s.sessions.SetFavorite(context.Background(), chosen.Engine, chosen.ID, sessions.SessionSource(chosen), true); err != nil {
		t.Fatal(err)
	}
	favoriteURL := "/api/sessions/vault?body=1&q=BODYNEEDLE&favorites=1&limit=1"
	for range 2 {
		got := decodeVaultBody(t, vaultBodyRequest(s, favoriteURL))
		if got.Total != 1 || len(got.Sessions) != 1 || got.Sessions[0].Source != sessions.SessionSource(chosen) || !got.Sessions[0].Favorite || rgCalls(t, counts) != 4 {
			t.Fatalf("favorite source/filter isolation: %+v calls=%d", got, rgCalls(t, counts))
		}
	}
	entry := s.vaultDecorator().body
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	request := httptest.NewRequest(http.MethodGet, "/api/sessions/vault?body=1&q=uncached", nil).WithContext(ctx)
	response := httptest.NewRecorder()
	s.listSessionVault(response, request)
	if response.Code == http.StatusOK || s.vaultDecorator().body != entry || len(s.sessionSearchSlots) != 0 {
		t.Fatalf("cancel changed source cache or leaked slot: code=%d", response.Code)
	}
	before := rgCalls(t, counts)
	decodeVaultBody(t, vaultBodyRequest(s, favoriteURL+"&refresh=1"))
	if rgCalls(t, counts) != before+1 || waitVaultBodyScan(t, s).Error != "" {
		t.Fatal("forced source-filtered search reused cache or scan failed")
	}
	decodeVaultBody(t, vaultBodyRequest(s, favoriteURL))
	before = rgCalls(t, counts)
	if err := s.sessions.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	decodeVaultBody(t, vaultBodyRequest(s, favoriteURL))
	if rgCalls(t, counts) != before+1 {
		t.Fatal("source cache survived generation change")
	}
	before = rgCalls(t, counts)
	if _, err := workspacetest.Create(s.WS, "source-owner", []workspace.Root{{Path: root}}); err != nil {
		t.Fatal(err)
	}
	got := decodeVaultBody(t, vaultBodyRequest(s, favoriteURL))
	if rgCalls(t, counts) != before+1 || got.Total != 1 || got.Sessions[0].Source != sessions.SessionSource(chosen) || got.Sessions[0].WS == "" {
		t.Fatalf("source cache survived attribution revision: %+v", got)
	}
	t.Logf("PASS source intersection: 238 records/119 duplicate IDs; exact source selection, snippets, 200-boundary, neighboring/back pages, favorites/filter, cancel, force, generation/revision; rg=%d", rgCalls(t, counts))
}
