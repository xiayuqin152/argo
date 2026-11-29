package server

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
	"loom/internal/digest"
	"loom/internal/statefile"
)

// D68: one run whose manifest cannot be read leaves history, its manual
// titles and the digest's other Agents working, and is named in the health
// warnings until it reads again.
func TestUnreadableRunIsIsolatedAndReported(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	root := sessionRoot(t, e, "api")
	ws := e.workspace(root)
	sid := "5f0c6a7e-2222-4000-8000-000000000001"
	writeClaudeSession(t, e.home, root, sid, "修复登录", "登录")
	now := time.Now()
	good := model.Manifest{Version: 1, ID: "good-run", Created: now.Add(-time.Hour), CWD: root, WorkspaceID: ws, Title: "手动名",
		RootSessionID: sid, Profile: model.Profile{Name: "claude", Engine: "claude", Command: "claude"}}
	if err := store.Create(good); err != nil {
		t.Fatal(err)
	}
	if err := store.Create(model.Manifest{Version: 1, ID: "bad-run"}); err != nil {
		t.Fatal(err)
	}
	dir, _ := store.Dir("bad-run")
	bad := filepath.Join(dir, "manifest.json")
	if err := os.WriteFile(bad, []byte(`{"version":1,"id":"bad-run","cr`), 0600); err != nil {
		t.Fatal(err)
	}

	var list []sessionView
	e.api(http.MethodGet, "/api/sessions?ws="+ws, nil, &list)
	if len(list) != 1 || list[0].Title != "手动名" {
		t.Fatalf("history: %+v", list)
	}
	health := func() []statefile.Warning {
		var h struct{ Warnings []statefile.Warning }
		e.api(http.MethodGet, "/api/health", nil, &h)
		return h.Warnings
	}
	if w := health(); len(w) != 1 || w[0].Component != "run-manifest" || !strings.Contains(w[0].Message, bad) {
		t.Fatalf("health warnings: %+v", w)
	}
	agents, warnings := e.s.digestAgents(digest.Window{From: now.Add(-2 * time.Hour), To: now}, now)
	if len(agents) != 1 || agents[0].ID != "good-run" || len(warnings) != 1 || !strings.Contains(warnings[0], bad) {
		t.Fatalf("digest agents %+v, warnings %v", agents, warnings)
	}

	if err := os.WriteFile(bad, []byte(`{"version":1,"id":"bad-run"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if w := health(); len(w) != 0 {
		t.Fatalf("repaired run still warned: %+v", w)
	}
}
