package server

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"loom/internal/sessions"
)

func TestSessionTrashUndoKeepsNativeCopiesSeparate(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, engine := range []string{"claude", "codex"} {
		t.Run(engine, func(t *testing.T) {
			e := newEnv(t)
			root := sessionRoot(t, e, "undo")
			const id = "5f0c6a7e-5555-4000-8000-000000000091"
			a, b := filepath.Join(e.home, "."+engine), t.TempDir()
			e.s.sessions.AddHome(engine, b)
			original := writeSessionReadOutput(t, engine, a, root, id, "original", "A", "answer A")
			source := sessions.SessionSource(sessions.Session{Engine: engine, Home: a, ID: id, Transcript: original})
			if err := e.s.sessions.Scan(t.Context()); err != nil {
				t.Fatal(err)
			}
			var receipt struct{ Trash string }
			e.api(http.MethodDelete, "/api/sessions/"+id, map[string]any{"engine": engine, "source": source, "confirm": true}, &receipt)
			if _, err := os.Stat(original); !os.IsNotExist(err) || receipt.Trash == "" {
				t.Fatalf("missing deletion receipt or wrong source: %+v, %v", receipt, err)
			}
			// Only a unique record can be deleted. A second copy can appear
			// before undo, while the receipt still names A's original path.
			copyB := writeSessionReadOutput(t, engine, b, root, id, "copy", "B", "answer B")
			if err := e.s.sessions.Scan(t.Context()); err != nil {
				t.Fatal(err)
			}
			e.api(http.MethodPost, "/api/sessions/trash/"+receipt.Trash+"/restore", nil, nil)
			for path, want := range map[string]string{original: "answer A", copyB: "answer B"} {
				if body, err := os.ReadFile(path); err != nil || !strings.Contains(string(body), want) {
					t.Fatalf("wrong content at %s after undo: %s, %v", path, body, err)
				}
			}
			got, ok, err := e.s.lookupSession(t.Context(), engine, id, "", source)
			if err != nil || !ok || got.Transcript != original {
				t.Fatalf("undo changed the selected record: %+v, %v", got, err)
			}
			var detail vaultDetails
			e.api(http.MethodGet, "/api/sessions/"+id+"/details?engine="+engine+"&source="+source, nil, &detail)
			if detail.Source != source || detail.Deletable {
				t.Fatalf("restored duplicate became deletable: %+v", detail)
			}
		})
	}
}

func TestSessionTrashAPI(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	fakeAgent(t, e)
	root := sessionRoot(t, e, "trash-api")
	ids := []string{"trash-api-a", "trash-api-b"}
	paths := map[string]string{}
	for _, id := range ids {
		paths[id] = writeClaudeSession(t, e.home, root, id, "private trash fixture", "Trash receipt")
	}
	if err := e.s.sessions.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	tokens := map[string]string{}
	for _, id := range ids {
		var deleted struct{ Trash string }
		var detail vaultDetails
		e.api("GET", "/api/sessions/"+id+"/details?engine=claude", nil, &detail)
		e.api("DELETE", "/api/sessions/"+id, map[string]any{"engine": "claude", "source": detail.Source, "confirm": true}, &deleted)
		if deleted.Trash == "" {
			t.Fatalf("delete %s returned no receipt", id)
		}
		tokens[id] = deleted.Trash
	}

	var first sessions.TrashPage
	response := e.do("GET", "/api/sessions/trash?limit=1", nil, bearer)
	if response.Code != http.StatusOK {
		t.Fatalf("list trash: %d %s", response.Code, response.Body)
	}
	if err := json.Unmarshal(response.Body.Bytes(), &first); err != nil {
		t.Fatal(err)
	}
	if first.Total != 2 || len(first.Entries) != 1 || first.NextOffset != 1 {
		t.Fatalf("first page: %+v", first)
	}
	entry := first.Entries[0]
	if entry.Token != tokens[entry.ID] || entry.Engine != "claude" || entry.OriginalPath != paths[entry.ID] || entry.DeletedAt.IsZero() || entry.ExpiresAt.IsZero() {
		t.Fatalf("incomplete receipt: %+v", entry)
	}
	var raw struct{ Entries []map[string]any }
	if err := json.Unmarshal(response.Body.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	if _, exposed := raw.Entries[0]["home"]; exposed {
		t.Fatal("public trash receipt exposes the internal native home")
	}
	var second sessions.TrashPage
	e.api("GET", "/api/sessions/trash?limit=1&offset=1", nil, &second)
	if second.Total != 2 || len(second.Entries) != 1 || second.NextOffset != 0 || second.Entries[0].ID == entry.ID {
		t.Fatalf("second page: %+v", second)
	}
	for _, query := range []string{"limit=0", "limit=201", "offset=-1", "offset=bad"} {
		if got := e.do("GET", "/api/sessions/trash?"+query, nil, bearer); got.Code != http.StatusBadRequest {
			t.Errorf("%s: %d %s", query, got.Code, got.Body)
		}
	}

	write(t, paths[entry.ID], "newer record\n")
	occupied := e.do("POST", "/api/sessions/trash/"+entry.Token+"/restore", nil, bearer)
	if occupied.Code != http.StatusConflict || !strings.Contains(occupied.Body.String(), "原会话日志路径已存在") {
		t.Fatalf("occupied restore: %d %s", occupied.Code, occupied.Body)
	}
	if got, err := os.ReadFile(paths[entry.ID]); err != nil || string(got) != "newer record\n" {
		t.Fatalf("occupied record changed: %q, %v", got, err)
	}
	var unchanged sessions.TrashPage
	e.api("GET", "/api/sessions/trash", nil, &unchanged)
	if unchanged.Total != 2 {
		t.Fatalf("failed restore removed receipt: %+v", unchanged)
	}
	if err := os.Remove(paths[entry.ID]); err != nil {
		t.Fatal(err)
	}
	e.api("POST", "/api/sessions/trash/"+entry.Token+"/restore", nil, nil)
	var remaining sessions.TrashPage
	e.api("GET", "/api/sessions/trash", nil, &remaining)
	if remaining.Total != 1 || len(remaining.Entries) != 1 || remaining.Entries[0].ID == entry.ID {
		t.Fatalf("restored entry still listed: %+v", remaining)
	}
	list, _ := e.s.sessions.Snapshot()
	if len(list) != 1 || list[0].ID != entry.ID {
		t.Fatalf("restored session missing from index: %+v", list)
	}
	missing := e.do("POST", "/api/sessions/trash/000000000000000000000000/restore", nil, bearer)
	if missing.Code != http.StatusNotFound || !strings.Contains(missing.Body.String(), "不存在或已过期") {
		t.Fatalf("missing restore: %d %s", missing.Code, missing.Body)
	}
}
