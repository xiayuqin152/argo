package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"loom/internal/agent/providers"
	"loom/internal/workspace"
)

func BenchmarkListTasksHot4000(b *testing.B) {
	for _, workspaceCount := range []int{1, 8} {
		b.Run(fmt.Sprintf("workspaces=%d", workspaceCount), func(b *testing.B) {
			benchmarkListTasksHot(b, workspaceCount)
		})
	}
}

func benchmarkListTasksHot(b *testing.B, workspaceCount int) {
	const taskCount, runningCount = 4000, 100
	base := b.TempDir()
	b.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
	b.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "config"))
	s := &Server{WS: workspace.OpenAt(filepath.Join(base, "workspaces.json"))}
	roots := make([]string, workspaceCount)
	requests := make([]*http.Request, workspaceCount)
	for i := range roots {
		name := fmt.Sprintf("workspace-%d", i)
		roots[i] = filepath.Join(base, name)
		if err := os.Mkdir(roots[i], 0700); err != nil {
			b.Fatal(err)
		}
		_, ws, err := s.WS.CreateProject(name, roots[i])
		if err != nil {
			b.Fatal(err)
		}
		requests[i] = httptest.NewRequest(http.MethodGet, "/api/tasks?ws="+ws.ID, nil)
	}
	tasksDir, err := providers.TasksDir()
	if err != nil {
		b.Fatal(err)
	}
	// Ended tasks are still within recentTasks, so the hot index retains all 4000.
	// Running records point at this test process for the capacity liveness check.
	now := time.Now().UTC()
	pid := os.Getpid()
	processStart := providers.ProcessStart(pid)
	for i := range taskCount {
		id := fmt.Sprintf("synthetic-%04d", i)
		created := now.Add(-2 * time.Hour).Add(time.Duration(i) * time.Second)
		started := created.Add(time.Second)
		meta := providers.TaskMeta{
			ID: id, TaskID: id, Name: "Synthetic task " + id,
			ProtocolVersion: providers.TaskProtocolVersion,
			Engine:          "codex", CLI: "codex", Autonomy: providers.AutonomyReadonly,
			Workdir: roots[i%workspaceCount], Created: created, Started: &started,
		}
		if i < runningCount {
			meta.Status, meta.PID, meta.ProcessStart = providers.TaskRunning, pid, processStart
		} else {
			finished := started.Add(time.Minute)
			meta.Status, meta.Finished = providers.TaskDone, &finished
		}
		doc := struct {
			Version int `json:"version"`
			providers.TaskMeta
		}{Version: 2, TaskMeta: meta}
		data, err := json.Marshal(doc)
		if err != nil {
			b.Fatal(err)
		}
		dir := filepath.Join(tasksDir, id)
		if err := os.MkdirAll(dir, 0700); err != nil {
			b.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "meta.json"), data, 0600); err != nil {
			b.Fatal(err)
		}
	}
	// Put the settled directory outside the mtime guard without a setup sleep.
	settled := now.Add(-2 * taskListDirMtimeGuard)
	if err := os.Chtimes(tasksDir, settled, settled); err != nil {
		b.Fatal(err)
	}
	conditional := make([]*http.Request, workspaceCount)
	etags := make([]string, workspaceCount)
	for i, req := range requests {
		w := httptest.NewRecorder()
		s.listTasks(w, req)
		etags[i] = w.Header().Get("ETag")
		if w.Code != http.StatusOK || etags[i] == "" {
			b.Fatalf("workspace %d warmup: status=%d ETag=%q", i, w.Code, etags[i])
		}
		var out struct {
			Tasks      []taskRow              `json:"tasks"`
			More       int                    `json:"more"`
			Unreadable []string               `json:"unreadable"`
			Capacity   providers.TaskCapacity `json:"capacity"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			b.Fatal(err)
		}
		running := 0
		for _, row := range out.Tasks {
			if row.State == providers.TaskRunning {
				running++
			}
		}
		wantRunning := (runningCount + workspaceCount - 1 - i) / workspaceCount
		if len(out.Tasks) != maxTaskRows || len(out.Tasks)+out.More != taskCount/workspaceCount || running != wantRunning || out.Capacity.Active != runningCount || len(out.Unreadable) != 0 {
			b.Fatalf("workspace %d: rows=%d more=%d running=%d (want %d) capacity.active=%d unreadable=%v", i, len(out.Tasks), out.More, running, wantRunning, out.Capacity.Active, out.Unreadable)
		}
		conditional[i] = req.Clone(req.Context())
		conditional[i].Header.Set("If-None-Match", etags[i])
	}

	b.Run("collect", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			tasks, broken, err := s.tasks.list()
			if err != nil || len(tasks) != taskCount || len(broken) != 0 {
				b.Fatalf("collect: tasks=%d unreadable=%v err=%v", len(tasks), broken, err)
			}
		}
	})
	for _, poll := range []struct {
		name     string
		requests []*http.Request
		status   int
	}{
		{"GET-200", requests, http.StatusOK},
		{"GET-304", conditional, http.StatusNotModified},
	} {
		b.Run(poll.name, func(b *testing.B) {
			b.ReportAllocs()
			i := 0
			for b.Loop() {
				w := httptest.NewRecorder()
				s.listTasks(w, poll.requests[i])
				if w.Code != poll.status || w.Header().Get("ETag") != etags[i] {
					b.Fatalf("workspace %d: status=%d ETag=%q, want %d %q", i, w.Code, w.Header().Get("ETag"), poll.status, etags[i])
				}
				if poll.status == http.StatusNotModified && w.Body.Len() != 0 {
					b.Fatalf("workspace %d: 304 body has %d bytes", i, w.Body.Len())
				}
				i = (i + 1) % workspaceCount
			}
		})
	}
}
