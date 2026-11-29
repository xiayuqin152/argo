package server

import (
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
)

// FT85-01: /api/files/writer names the run that last wrote a file, from the
// Changes the hub already holds, and reads no transcript for it.
func TestFileWriterFindsLatestRunWithoutReading(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "real"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "real"), filepath.Join(dir, "tmp")); err != nil {
		t.Fatal(err)
	}
	report := filepath.Join(dir, "real", "r[1]*.md") // glob characters are plain bytes here
	at := time.Date(2026, 11, 6, 10, 0, 0, 0, time.UTC)
	snaps := map[string]model.Snapshot{}
	var reads atomic.Int32
	old := wholeLoad.Load()
	t.Cleanup(func() { wholeLoad.Store(old) })
	load := func(_ *providers.Loader, m model.Manifest) model.Snapshot { reads.Add(1); return snaps[m.ID] }
	wholeLoad.Store(&load)
	run := func(cwd string, changes ...model.Change) string {
		t.Helper()
		m := model.Manifest{ID: store.NewID(), CWD: "/manifest-cwd", Profile: model.Profile{Engine: "codex"}}
		if err := store.Create(m); err != nil {
			t.Fatal(err)
		}
		snaps[m.ID] = model.Snapshot{Agents: []model.Agent{{ID: "lead", Cwd: cwd, Changes: changes}}}
		if !e.s.agents.ensureLoadedBy(m.ID, time.Now().Add(time.Second)) {
			t.Fatal("fixture run not loaded")
		}
		return m.ID
	}
	run("/wt/early", model.Change{Path: report, At: at})
	// The later write went through the symlinked directory, as /tmp is on macOS.
	late := run("/wt/late", model.Change{Path: filepath.Join(dir, "tmp", "r[1]*.md"), At: at.Add(time.Minute)})
	// A relative change resolves against the Agent's cwd ("" = the manifest's).
	rel := run("", model.Change{Path: "notes/n.md", At: at})
	run("/wt/other", model.Change{Path: filepath.Join(dir, "elsewhere", "r[1]*.md"), At: at.Add(time.Hour)}) // same name, other file
	// A run the hub holds but has not read yet is not read for a lookup.
	cold := model.Manifest{ID: store.NewID(), Profile: model.Profile{Engine: "codex"}}
	if err := store.Create(cold); err != nil {
		t.Fatal(err)
	}
	snaps[cold.ID] = model.Snapshot{Agents: []model.Agent{{ID: "lead", Cwd: "/wt/cold", Changes: []model.Change{{Path: report, At: at.Add(time.Hour)}}}}}
	if _, err := e.s.agents.entry(cold.ID); err != nil {
		t.Fatal(err)
	}
	readsBefore := reads.Load()

	get := func(p string) (int, map[string]string) {
		t.Helper()
		rec := e.do(http.MethodGet, "/api/files/writer?path="+url.QueryEscape(p), nil, bearer)
		var body map[string]string
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
		return rec.Code, body
	}
	for _, c := range []struct {
		path string
		code int
		want map[string]string
	}{
		{report, 200, map[string]string{"run": late, "cwd": "/wt/late"}},
		{"/manifest-cwd/notes/n.md", 200, map[string]string{"run": rel, "cwd": "/manifest-cwd"}},
		{filepath.Join(dir, "real", "r1.md"), 404, nil},
		{"notes/n.md", 400, nil},
	} {
		code, body := get(c.path)
		if code != c.code || c.want != nil && (len(body) != 2 || body["run"] != c.want["run"] || body["cwd"] != c.want["cwd"]) {
			t.Errorf("%s: %d %v, want %d %v", c.path, code, body, c.code, c.want)
		}
	}
	if reads.Load() != readsBefore {
		t.Fatal("a writer lookup read a transcript")
	}
}
