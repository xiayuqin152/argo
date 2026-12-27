package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/paths"
	"loom/internal/sessions"
	"loom/internal/workspace"
)

func TestCompleteSessionListEarlyExitNewestWorkerAndStoreWriteInvalidation(t *testing.T) {
	if isolate(t) {
		return
	}
	s, home := newVaultBodyCacheServer(t)
	home = paths.Canonical(home)
	root := paths.Canonical(t.TempDir())
	_, ws, err := s.WS.CreateProject("Stage63", root)
	if err != nil {
		t.Fatal(err)
	}

	tasksDir, err := providers.TasksDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(tasksDir, 0o700); err != nil {
		t.Fatal(err)
	}
	writeTask := func(meta providers.TaskMeta) {
		t.Helper()
		meta.ProtocolVersion = providers.TaskProtocolVersion
		d := filepath.Join(tasksDir, meta.ID)
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
		b, err := json.Marshal(meta)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "meta.json"), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	baseTime := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)
	for i := range 60 {
		id := fmt.Sprintf("mine-%03d", i)
		p := writeClaudeSession(t, home, root, id, fmt.Sprintf("prompt mine %d", i), fmt.Sprintf("Mine %03d", i))
		ts := baseTime.Add(time.Duration(i) * time.Minute)
		if err := os.Chtimes(p, ts, ts); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 60 {
		id := fmt.Sprintf("work-%03d", i)
		p := writeClaudeSession(t, home, root, id, fmt.Sprintf("prompt work %d", i), "")
		ts := baseTime.Add(time.Duration(100+i) * time.Minute)
		if err := os.Chtimes(p, ts, ts); err != nil {
			t.Fatal(err)
		}
		writeTask(providers.TaskMeta{
			ID:        fmt.Sprintf("task-old-%03d", i),
			TaskID:    fmt.Sprintf("fam-%03d", i),
			Engine:    "claude",
			CLI:       "claude",
			SessionID: id,
			Name:      fmt.Sprintf("old-worker-%03d", i),
			Status:    providers.TaskDone,
			Created:   ts,
		})
	}
	// Newer round on work-059 must win sessionWorkersFromRefs regardless of ReadDir order.
	writeTask(providers.TaskMeta{
		ID:        "a-task-newer-059",
		TaskID:    "fam-059",
		Engine:    "claude",
		CLI:       "claude",
		SessionID: "work-059",
		Name:      "latest-worker-059",
		Worktree:  &providers.TaskWorktree{Path: filepath.Join(root, "wt-059")},
		Status:    providers.TaskDone,
		Created:   baseTime.Add(500 * time.Minute),
	})

	if err := store.Create(model.Manifest{
		ID:            "run-059",
		Created:       baseTime.Add(600 * time.Minute),
		CWD:           root,
		RootSessionID: "mine-059",
		Title:         "Initial Title 059",
		Profile:       model.Profile{Name: "claude", Engine: "claude"},
	}); err != nil {
		t.Fatal(err)
	}

	callComplete := func() []sessionCompletion {
		t.Helper()
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodGet, "/api/complete/sessions?ws="+ws.ID, nil)
		s.completeSessionList(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("completeSessionList status=%d body=%s", w.Code, w.Body.String())
		}
		var out []sessionCompletion
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		return out
	}

	got := callComplete()
	mineCount, workerCount := 0, 0
	var mine059Title string
	for _, c := range got {
		if c.Worker {
			workerCount++
		} else {
			mineCount++
		}
		if c.ID == "mine-059" {
			mine059Title = c.Title
		}
	}
	if mineCount != completeSessions || workerCount != completeSessions {
		t.Fatalf("counts: mine=%d workers=%d, want %d/%d", mineCount, workerCount, completeSessions, completeSessions)
	}
	if mine059Title != "Initial Title 059" {
		t.Fatalf("mine-059 title = %q, want Initial Title 059", mine059Title)
	}
	workers := sessionWorkers()
	var homes canonicalHomes
	wKey := homes.key("claude", "work-059", filepath.Join(home, ".claude"))
	if workers[wKey].name != "latest-worker-059" {
		t.Fatalf("worker[work-059] = %+v, want latest-worker-059", workers[wKey])
	}

	// Prime newestRunsBySessionCached, then update manifest.json inside run-059
	// without changing sessions/ dir entry count; store.WriteGeneration() must
	// invalidate newestRunsBySessionCached immediately within the 1s window.
	runKey := homes.key("claude", "mine-059", filepath.Join(home, ".claude"))
	if cachedBefore, err := newestRunsBySessionCached(); err != nil || cachedBefore[runKey].Title != "Initial Title 059" {
		t.Fatalf("newestRunsBySessionCached before = %+v, %v", cachedBefore[runKey], err)
	}
	if err := store.Write("run-059", "manifest.json", model.Manifest{
		ID:            "run-059",
		Created:       baseTime.Add(600 * time.Minute),
		CWD:           root,
		RootSessionID: "mine-059",
		Title:         "Renamed Immediately 059",
		Profile:       model.Profile{Name: "claude", Engine: "claude"},
	}); err != nil {
		t.Fatal(err)
	}
	if cachedAfter, err := newestRunsBySessionCached(); err != nil || cachedAfter[runKey].Title != "Renamed Immediately 059" {
		t.Fatalf("newestRunsBySessionCached after in-place write = %+v, %v", cachedAfter[runKey], err)
	}
	gotAfter := callComplete()
	idx := slices.IndexFunc(gotAfter, func(c sessionCompletion) bool { return c.ID == "mine-059" })
	if idx < 0 || gotAfter[idx].Title != "Renamed Immediately 059" {
		t.Fatalf("after in-place manifest write, mine-059 = %+v", gotAfter)
	}
}

func BenchmarkStage63CompleteSessions3000(b *testing.B) {
	base := b.TempDir()
	home := filepath.Join(base, "home")
	if err := os.MkdirAll(home, 0o700); err != nil {
		b.Fatal(err)
	}
	home = paths.Canonical(home)
	b.Setenv("HOME", home)
	for key, sub := range map[string]string{
		"XDG_STATE_HOME":   "state",
		"XDG_CONFIG_HOME":  "config",
		"XDG_CACHE_HOME":   "cache",
		"XDG_DATA_HOME":    "data",
		"XDG_RUNTIME_DIR":  "run",
	} {
		b.Setenv(key, filepath.Join(home, sub))
	}

	ctx, cancel := context.WithCancel(context.Background())
	b.Cleanup(cancel)
	s := &Server{
		ctx: ctx,
		WS:  workspace.OpenAt(filepath.Join(home, "workspaces.json")),
		sessions: sessions.New(sessions.Options{
			ClaudeHomes: []string{filepath.Join(home, ".claude")},
			CodexHomes:  []string{filepath.Join(home, ".codex")},
		}),
	}

	root := paths.Canonical(b.TempDir())
	_, ws, err := s.WS.CreateProject("Bench", root)
	if err != nil {
		b.Fatal(err)
	}
	projDir := filepath.Join(home, ".claude", "projects", providers.ClaudeProjectPath(root))
	if err := os.MkdirAll(projDir, 0o700); err != nil {
		b.Fatal(err)
	}
	writeBenchSession := func(id, prompt, title string, ts time.Time) {
		p := filepath.Join(projDir, id+".jsonl")
		body := `{"type":"user","sessionId":"` + id + `","cwd":"` + root + `","timestamp":"2026-10-31T09:00:00Z","message":{"role":"user","content":"` + prompt + `"}}` + "\n" +
			`{"type":"assistant","sessionId":"` + id + `","cwd":"` + root + `","timestamp":"2026-10-31T09:00:01Z","message":{"role":"assistant","content":"ok"}}` + "\n"
		if title != "" {
			body += `{"type":"ai-title","sessionId":"` + id + `","aiTitle":"` + title + `"}` + "\n"
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			b.Fatal(err)
		}
		_ = os.Chtimes(p, ts, ts)
	}

	tasksDir, err := providers.TasksDir()
	if err != nil {
		b.Fatal(err)
	}
	if err := os.MkdirAll(tasksDir, 0o700); err != nil {
		b.Fatal(err)
	}
	baseTime := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)
	for i := range 1500 {
		id := fmt.Sprintf("m-%04d", i)
		writeBenchSession(id, "interactive prompt", fmt.Sprintf("Title %d", i), baseTime.Add(time.Duration(i)*time.Second))
	}
	for i := range 1500 {
		id := fmt.Sprintf("w-%04d", i)
		ts := baseTime.Add(time.Duration(i) * time.Second)
		writeBenchSession(id, "worker prompt", "", ts)
		meta := providers.TaskMeta{
			ID:              fmt.Sprintf("t-%04d", i),
			TaskID:          fmt.Sprintf("f-%04d", i),
			ProtocolVersion: providers.TaskProtocolVersion,
			Engine:          "claude",
			CLI:             "claude",
			SessionID:       id,
			Name:            fmt.Sprintf("worker-%04d", i),
			Status:          providers.TaskDone,
			Created:         ts,
			Report:          &providers.TaskReport{Status: "done", Summary: "completed benchmark slice"},
		}
		d := filepath.Join(tasksDir, meta.ID)
		_ = os.MkdirAll(d, 0o700)
		raw, _ := json.Marshal(meta)
		_ = os.WriteFile(filepath.Join(d, "meta.json"), raw, 0o600)
	}
	// Warm session index and task cache once before timing steady-state @ completion.
	w := httptest.NewRecorder()
	s.completeSessionList(w, httptest.NewRequest(http.MethodGet, "/api/complete/sessions?ws="+ws.ID, nil))
	if w.Code != http.StatusOK {
		b.Fatalf("warm status = %d", w.Code)
	}

	b.ReportAllocs()
	b.ResetTimer()
	target := "/api/complete/sessions?ws=" + ws.ID
	for range b.N {
		rec := httptest.NewRecorder()
		s.completeSessionList(rec, httptest.NewRequest(http.MethodGet, target, nil))
		if rec.Code != http.StatusOK {
			b.Fatalf("status = %d", rec.Code)
		}
	}
}

