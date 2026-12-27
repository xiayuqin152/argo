package server

import (
	"bytes"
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

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/control"
	"loom/internal/debate"
	"loom/internal/statefile"
)

// Stage 61: /api/tasks reuses its encoded response and ETag when every input
// is unchanged, and still invalidates on each change the response depends on.
func TestStage61TaskListCacheConditionalAndInvalidation(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Run("reuse-and-invalidate", func(t *testing.T) {
		s, ws, meta := conditionalTasksEnv(t)
		first := conditionalTasksRead(t, s, ws.ID, "")
		if first.Code != http.StatusOK {
			t.Fatalf("first read: %d %s", first.Code, first.Body)
		}
		etag := first.Header().Get("ETag")
		for i := 0; i < 3; i++ {
			w := conditionalTasksRead(t, s, ws.ID, etag)
			if w.Code != http.StatusNotModified || w.Body.Len() != 0 || w.Header().Get("ETag") != etag {
				t.Fatalf("cached conditional %d: status=%d bytes=%d ETag=%q", i, w.Code, w.Body.Len(), w.Header().Get("ETag"))
			}
		}
		again := conditionalTasksRead(t, s, ws.ID, `"other"`)
		if again.Code != http.StatusOK || again.Body.String() != first.Body.String() || again.Header().Get("ETag") != etag {
			t.Fatalf("cached ordinary read differs: %d %s", again.Code, again.Body)
		}
		meta.Name = "renamed task"
		putTaskMeta(t, meta)
		changed := conditionalTasksRead(t, s, ws.ID, etag)
		if changed.Code != http.StatusOK || changed.Body.String() == first.Body.String() || changed.Header().Get("ETag") == etag {
			t.Fatalf("metadata change kept cached response: %d %s", changed.Code, changed.Body)
		}
		if w := conditionalTasksRead(t, s, ws.ID, changed.Header().Get("ETag")); w.Code != http.StatusNotModified {
			t.Fatalf("re-warmed response: %d", w.Code)
		}
	})

	t.Run("per-workspace-entries", func(t *testing.T) {
		s, ws, meta := conditionalTasksEnv(t)
		otherRoot := filepath.Join(t.TempDir(), "other")
		if err := os.MkdirAll(otherRoot, 0700); err != nil {
			t.Fatal(err)
		}
		_, ws2, err := s.WS.CreateProject("tasks2", otherRoot)
		if err != nil {
			t.Fatal(err)
		}
		second := meta
		second.ID = "conditional-2"
		second.Workdir = otherRoot
		putTaskMeta(t, second)

		firstA := conditionalTasksRead(t, s, ws.ID, "")
		firstB := conditionalTasksRead(t, s, ws2.ID, "")
		if firstA.Code != http.StatusOK || firstB.Code != http.StatusOK {
			t.Fatalf("warmup: %d %d", firstA.Code, firstB.Code)
		}
		for i := 0; i < 2; i++ {
			for _, pair := range []struct {
				ws   string
				etag string
			}{{ws.ID, firstA.Header().Get("ETag")}, {ws2.ID, firstB.Header().Get("ETag")}} {
				w := conditionalTasksRead(t, s, pair.ws, pair.etag)
				if w.Code != http.StatusNotModified || w.Header().Get("ETag") != pair.etag {
					t.Fatalf("workspace %s conditional %d: %d %q", pair.ws, i, w.Code, w.Header().Get("ETag"))
				}
			}
		}
	})

	t.Run("visibility-change", func(t *testing.T) {
		s, ws, meta := conditionalTasksEnv(t)
		other := filepath.Join(t.TempDir(), "outside")
		if err := os.MkdirAll(other, 0700); err != nil {
			t.Fatal(err)
		}
		meta.Workdir = other
		putTaskMeta(t, meta)
		first := conditionalTasksRead(t, s, ws.ID, "")
		if first.Code != http.StatusOK || strings.Contains(first.Body.String(), meta.ID) {
			t.Fatalf("task outside roots visible: %d %s", first.Code, first.Body)
		}
		if _, _, err := s.WS.AddProjectRoot(ws.ProjectID, other); err != nil {
			t.Fatal(err)
		}
		second := conditionalTasksRead(t, s, ws.ID, first.Header().Get("ETag"))
		if second.Code != http.StatusOK || !strings.Contains(second.Body.String(), meta.ID) {
			t.Fatalf("added root did not invalidate cache: %d %s", second.Code, second.Body)
		}
	})

	t.Run("worktree-ref-change", func(t *testing.T) {
		s, ws, meta := conditionalTasksEnv(t)
		git(t, meta.Workdir, "init", "-q")
		git(t, meta.Workdir, "commit", "--allow-empty", "-qm", "base fixture")
		git(t, meta.Workdir, "branch", "task")
		git(t, meta.Workdir, "branch", "base")
		meta.Worktree = &providers.TaskWorktree{Repo: meta.Workdir, Path: meta.Workdir, Branch: "task", Base: "base"}
		putTaskMeta(t, meta)
		first := conditionalTasksRead(t, s, ws.ID, "")
		if first.Code != http.StatusOK {
			t.Fatalf("first: %d %s", first.Code, first.Body)
		}
		git(t, meta.Workdir, "checkout", "-q", "base")
		git(t, meta.Workdir, "commit", "--allow-empty", "-qm", "moved base fixture")
		second := conditionalTasksRead(t, s, ws.ID, first.Header().Get("ETag"))
		if second.Code != http.StatusOK || second.Body.String() == first.Body.String() {
			t.Fatalf("moved base kept cached response: %d %s", second.Code, second.Body)
		}
		var page struct{ Tasks []taskRow }
		if err := json.Unmarshal(second.Body.Bytes(), &page); err != nil || len(page.Tasks) != 1 || page.Tasks[0].Worktree == nil || page.Tasks[0].Worktree.Distance == nil || page.Tasks[0].Worktree.Distance.Behind != 1 {
			t.Fatalf("distance not refreshed: %s (%v)", second.Body, err)
		}
		if w := conditionalTasksRead(t, s, ws.ID, second.Header().Get("ETag")); w.Code != http.StatusNotModified {
			t.Fatalf("settled refs conditional: %d", w.Code)
		}
	})
}

// Task-allowed control methods must stay read-only: they must not migrate a
// legacy manifest or publish statefile warnings while resolving the caller.
func TestStage61ControlGateTaskAllowedReadOnly(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	origScope := scopeMembers
	t.Cleanup(func() { scopeMembers = origScope })
	scopeMembers = func(int) (string, []int, error) { return "", nil, nil }

	lead := exec.Command("/bin/sleep", "60")
	if err := lead.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lead.Process.Kill(); _ = lead.Wait() })

	runID := "stage61-readonly-run"
	if err := store.Create(model.Manifest{
		Version: 1, ID: runID, Created: time.Now().UTC(), CWD: e.home, LaunchID: "l-" + runID,
		Autonomy: providers.AutonomyFull,
		Profile:  model.Profile{Name: "CC", Engine: "claude", Command: "claude"},
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if dir, err := store.Dir(runID); err == nil {
			_ = os.RemoveAll(dir)
		}
	})
	if err := store.Write(runID, "runtime.json", model.Runtime{
		LaunchID: "l-" + runID, PID: lead.Process.Pid,
		ProcessStart: providers.ProcessStart(lead.Process.Pid), Started: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	dir, err := store.Dir(runID)
	if err != nil {
		t.Fatal(err)
	}
	manifestPath := filepath.Join(dir, "manifest.json")
	raw, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	doc["version"] = 0 // ordinary store.Manifest migrates and rewrites this file
	legacy, _ := json.Marshal(doc)
	if err := os.WriteFile(manifestPath, legacy, 0o600); err != nil {
		t.Fatal(err)
	}

	warnsBefore := len(statefile.Warnings())
	req := control.Request{Method: "ui.open"}
	if err := e.s.ControlGate(lead.Process.Pid, &req); err != nil || req.Run != runID {
		t.Fatalf("ui.open recovery: req=%+v err=%v", req, err)
	}
	if len(statefile.Warnings()) != warnsBefore {
		t.Fatalf("ui.open published statefile warnings: %d -> %d", warnsBefore, len(statefile.Warnings()))
	}
	after, err := os.ReadFile(manifestPath)
	if err != nil || string(after) != string(legacy) {
		t.Fatalf("ui.open rewrote legacy manifest: %s (%v)", after, err)
	}
}

// A Content-Type set after WriteHeader(200) but before the body crosses the
// gzip threshold must be respected: non-compressible types stay plaintext.
func TestStage61APIGzipLateNonCompressibleContentType(t *testing.T) {
	body := bytes.Repeat([]byte("a"), 4096)
	for _, tc := range []struct {
		name     string
		ct       string
		gzipped  bool
		wantBody []byte
	}{
		{"binary", "application/octet-stream", false, body},
		{"json", "application/json", true, body},
	} {
		t.Run(tc.name, func(t *testing.T) {
			handler := apiGzipMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusOK)
				w.Header().Set("Content-Type", tc.ct)
				if _, err := w.Write(body); err != nil {
					t.Errorf("write: %v", err)
				}
			}))
			req := httptest.NewRequest(http.MethodGet, "/api/blob", nil)
			req.Header.Set("Accept-Encoding", "gzip")
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, req)
			if w.Code != http.StatusOK {
				t.Fatalf("status %d", w.Code)
			}
			gotGzip := w.Header().Get("Content-Encoding") == "gzip"
			if gotGzip != tc.gzipped {
				t.Fatalf("Content-Encoding=%q, want gzip=%v", w.Header().Get("Content-Encoding"), tc.gzipped)
			}
			if !tc.gzipped && !bytes.Equal(w.Body.Bytes(), tc.wantBody) {
				t.Fatalf("plain body changed: %d bytes", w.Body.Len())
			}
			if tc.gzipped && w.Body.Len() == len(tc.wantBody) {
				t.Fatalf("compressible body was not compressed")
			}
		})
	}
}

// Creating a debate prunes before saving so memory and disk agree, and keeps
// stopped debates that still have a pending outgoing message.
func TestStage61DebateCreatePrunesBeforeSaveAndKeepsPending(t *testing.T) {
	path := filepath.Join(t.TempDir(), "review-debates.json")
	s, err := debate.OpenAt(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	// One stopped debate with an unsent message must survive pruning.
	pending := debate.Debate{ID: "pending", Status: debate.StatusStopped, Outs: []debate.Out{{Seq: 1, To: "author", Kind: debate.OutRelay, Text: "unwritten"}}}
	if _, err := s.Create(pending); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 60; i++ {
		id := "done-" + string(rune('a'+i/26)) + string(rune('a'+i%26))
		if _, err := s.Create(debate.Debate{ID: id, Status: debate.StatusStopped}); err != nil {
			t.Fatal(err)
		}
	}
	list := s.List("")
	if len(list) != 60 {
		t.Fatalf("memory kept %d debates, want 60", len(list))
	}
	seen := map[string]bool{}
	for _, d := range list {
		seen[d.ID] = true
	}
	if !seen["pending"] {
		t.Fatalf("pending stopped debate was pruned: %v", seen)
	}
	reopened, err := debate.OpenAt(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	disk := reopened.List("")
	if len(disk) != len(list) {
		t.Fatalf("disk has %d debates, memory %d", len(disk), len(list))
	}
	for i := range disk {
		if disk[i].ID != list[i].ID {
			t.Fatalf("disk/memory mismatch at %d: %s != %s", i, disk[i].ID, list[i].ID)
		}
	}
}

// Deferred headers must respect a Content-Type or Content-Encoding set after
// WriteHeader(200), and a sniffed non-compressible body must pin that type
// before net/http can re-sniff only the short buffered prefix.
func TestStage61APIGzipDeferredHeadersAndLateEncoding(t *testing.T) {
	t.Run("deferPlain late compressible Content-Type adds Vary", func(t *testing.T) {
		body := []byte{0x00, 0x01, 0x02}
		rec := apiGzipRun(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			_, _ = w.Write(body)
		}), http.MethodGet, "/api/late-ct", nil)
		if rec.Code != http.StatusOK || rec.Header().Get("Content-Encoding") != "" || !bytes.Equal(rec.Body.Bytes(), body) {
			t.Fatalf("late JSON type: code=%d ce=%q body=%x", rec.Code, rec.Header().Get("Content-Encoding"), rec.Body.Bytes())
		}
		if !apiGzipVaryHas(rec.Header(), "Accept-Encoding") {
			t.Fatalf("late compressible Content-Type missed Vary: %v", rec.Header())
		}
	})

	t.Run("deferPlain late binary Content-Type skips Vary", func(t *testing.T) {
		body := []byte(`{"a":1}`)
		rec := apiGzipRun(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write(body)
		}), http.MethodGet, "/api/late-bin", nil)
		if rec.Code != http.StatusOK || rec.Header().Get("Content-Encoding") != "" || !bytes.Equal(rec.Body.Bytes(), body) {
			t.Fatalf("late binary type: code=%d ce=%q body=%q", rec.Code, rec.Header().Get("Content-Encoding"), rec.Body.Bytes())
		}
		if apiGzipVaryHas(rec.Header(), "Accept-Encoding") {
			t.Fatalf("late binary Content-Type wrongly added Vary: %v", rec.Header())
		}
	})

	t.Run("deferPlain flush and finish use late Content-Type", func(t *testing.T) {
		for _, flush := range []bool{true, false} {
			rec := apiGzipRun(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusOK)
				w.Header().Set("Content-Type", "application/json; charset=utf-8")
				if flush {
					if f, ok := w.(http.Flusher); ok {
						f.Flush()
					}
				}
			}), http.MethodGet, "/api/late-flush", nil)
			if rec.Code != http.StatusOK || !apiGzipVaryHas(rec.Header(), "Accept-Encoding") {
				t.Fatalf("flush=%v late compressible Content-Type missed Vary: code=%d headers=%v", flush, rec.Code, rec.Header())
			}
		}
	})

	t.Run("buffering late Content-Encoding stays as set", func(t *testing.T) {
		payload := bytes.Repeat([]byte("p"), 2048)
		rec := apiGzipRun(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.Header().Set("Content-Encoding", "br")
			_, _ = w.Write(payload)
		}), http.MethodGet, "/api/late-ce", gzipRequestHeader())
		if rec.Header().Get("Content-Encoding") != "br" || !bytes.Equal(rec.Body.Bytes(), payload) {
			t.Fatalf("late Content-Encoding: ce=%q body len=%d", rec.Header().Get("Content-Encoding"), rec.Body.Len())
		}
	})

	t.Run("sniffed non-compressible Content-Type is pinned", func(t *testing.T) {
		binary := bytes.Repeat([]byte{0x00}, 2048)
		rec := apiGzipRun(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("{"))
			_, _ = w.Write(binary)
		}), http.MethodGet, "/api/sniffed", gzipRequestHeader())
		want := append([]byte("{"), binary...)
		if rec.Code != http.StatusOK || rec.Header().Get("Content-Encoding") != "" || !bytes.Equal(rec.Body.Bytes(), want) {
			t.Fatalf("sniffed body: code=%d ce=%q len=%d", rec.Code, rec.Header().Get("Content-Encoding"), rec.Body.Len())
		}
		if ct := rec.Header().Get("Content-Type"); ct != "application/octet-stream" {
			t.Fatalf("sniffed Content-Type = %q, want application/octet-stream", ct)
		}
		if apiGzipVaryHas(rec.Header(), "Accept-Encoding") {
			t.Fatalf("sniffed non-compressible type wrongly added Vary: %v", rec.Header())
		}
	})
}

// Creating a debate must never prune the entry being created, even when all
// older entries are protected from eviction.
func TestStage61DebateCreateNeverPrunesNewEntry(t *testing.T) {
	t.Run("all old entries protected", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "review-debates.json")
		s, err := debate.OpenAt(path, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		for i := 0; i < 60; i++ {
			if _, err := s.Create(debate.Debate{ID: fmt.Sprintf("ready-%02d", i), Status: debate.StatusBriefReady}); err != nil {
				t.Fatal(err)
			}
		}
		created, err := s.Create(debate.Debate{ID: "newest", Status: debate.StatusStopped})
		if err != nil || created.ID != "newest" {
			t.Fatalf("create: %+v %v", created, err)
		}
		has := func(list []debate.Debate, id string) bool {
			for _, d := range list {
				if d.ID == id {
					return true
				}
			}
			return false
		}
		list := s.List("")
		if !has(list, "newest") || len(list) != 61 {
			t.Fatalf("new entry was pruned or protected entries dropped: len=%d newest=%v", len(list), has(list, "newest"))
		}
		reopened, err := debate.OpenAt(path, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer reopened.Close()
		if disk := reopened.List(""); !has(disk, "newest") || len(disk) != len(list) {
			t.Fatalf("disk lost new entry: len=%d newest=%v", len(disk), has(disk, "newest"))
		}
	})

	t.Run("evicts older droppable entry", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "review-debates.json")
		s, err := debate.OpenAt(path, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		for i := 0; i < 59; i++ {
			if _, err := s.Create(debate.Debate{ID: fmt.Sprintf("ready-%02d", i), Status: debate.StatusBriefReady}); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := s.Create(debate.Debate{ID: "old-stopped", Status: debate.StatusStopped}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Create(debate.Debate{ID: "new-stopped", Status: debate.StatusStopped}); err != nil {
			t.Fatal(err)
		}
		list := s.List("")
		seen := map[string]bool{}
		for _, d := range list {
			seen[d.ID] = true
		}
		if len(list) != 60 || !seen["new-stopped"] || seen["old-stopped"] {
			t.Fatalf("prune choice wrong: len=%d new=%v old=%v", len(list), seen["new-stopped"], seen["old-stopped"])
		}
	})
}
