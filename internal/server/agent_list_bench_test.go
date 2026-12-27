package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
)

// Start at the terminal snapshot. No daemon, listener, CLI or poller is needed.
func agentListSnapshot(t testing.TB, runs, members int) (*Server, map[string]ptyd.Info) {
	t.Helper()
	root := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "state"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "config"))
	s := &Server{}
	s.loadEvery.Store(int64(time.Hour))
	s.agents = newAgentHub(s)
	s.continues = newContinueEngine(s)
	s.trust = newTrustNotices()
	s.queue = newQueueHub(s)
	t.Cleanup(s.queue.close)
	terms := make(map[string]ptyd.Info, runs)
	at := time.Now().UTC().Truncate(time.Second).Add(-time.Minute)
	for i := range runs {
		run := fmt.Sprintf("agent-%03d", i)
		m := model.Manifest{Version: 1, ID: run, WorkspaceID: "bench", Created: at, Demo: true,
			Profile: model.Profile{Name: "Codex", Engine: "codex"}}
		if err := store.Create(m); err != nil {
			t.Fatal(err)
		}
		meta, err := json.Marshal(agentMeta{Run: run, Engine: "codex"})
		if err != nil {
			t.Fatal(err)
		}
		terms[run] = ptyd.Info{ID: "term-" + run, WS: m.WorkspaceID, Alive: true, Agent: meta}
		snap := model.Snapshot{Revision: "fixed", Agents: make([]model.Agent, 1+members)}
		snap.Agents[0] = model.Agent{ID: run, Status: model.Active, Started: at, StatusAt: at}
		tasks := make(map[string]providers.TaskMeta)
		for j := range members {
			id := fmt.Sprintf("%s-%03d", run, j)
			a := model.Agent{ID: id, Name: id, ParentID: run, Status: model.Complete,
				Started: at, StatusAt: at.Add(time.Second), Usage: model.Usage{Model: "example"}}
			switch j % 8 {
			case 0:
				a.Status = model.Active
				a.Activity = "Reading synthetic input"
			case 1:
				a.ID, a.Kind = "task:"+id, "task:codex"
				tasks[id] = providers.TaskMeta{ID: id, TaskID: id, CLI: "codex", Status: providers.TaskDone,
					Report: &providers.TaskReport{Status: "done", Summary: "Synthetic result"}}
			}
			snap.Agents[j+1] = a
		}
		ready := make(chan struct{})
		close(ready)
		s.agents.runs[run] = &agentRun{manifest: m, snap: snap, metadata: tasks, ready: ready, loadedAt: time.Now()}
	}
	return s, terms
}

func BenchmarkListAgentsHot200x128(b *testing.B) {
	const runs, members = 200, 128
	s, terms := agentListSnapshot(b, runs, members)
	for _, mode := range []string{"full", "summary"} {
		target := "/api/agents?ws=bench"
		if mode == "summary" {
			target += "&members=summary"
		}
		req := httptest.NewRequest(http.MethodGet, target, nil)
		warm := httptest.NewRecorder()
		s.writeAgentList(warm, req, terms, 1)
		tag := warm.Header().Get("ETag")
		var rows []struct{ Members []struct{ Usage *struct{} } }
		if err := json.Unmarshal(warm.Body.Bytes(), &rows); err != nil || len(rows) != runs || warm.Code != http.StatusOK || tag == "" {
			b.Fatalf("%s warmup: code=%d rows=%d etag=%q err=%v", mode, warm.Code, len(rows), tag, err)
		}
		for i, row := range rows {
			if len(row.Members) != members || (row.Members[0].Usage != nil) != (mode == "full") {
				b.Fatalf("wrong %s projection for row %d (%d members)", mode, i, len(row.Members))
			}
		}
		for _, status := range []int{http.StatusOK, http.StatusNotModified} {
			b.Run(fmt.Sprintf("%s/%d", mode, status), func(b *testing.B) {
				r := req.Clone(req.Context())
				if status == http.StatusNotModified {
					r.Header.Set("If-None-Match", tag)
				}
				cpu := func() int64 {
					var u syscall.Rusage
					if err := syscall.Getrusage(syscall.RUSAGE_SELF, &u); err != nil {
						b.Fatal(err)
					}
					return u.Utime.Nano() + u.Stime.Nano()
				}
				b.ReportAllocs()
				start := cpu()
				for b.Loop() {
					// A nil Body discards the response without benchmarking a second copy.
					w := &httptest.ResponseRecorder{}
					s.writeAgentList(w, r, terms, 1)
					if w.Code != status || w.Header().Get("ETag") != tag {
						b.Fatalf("code=%d ETag=%q", w.Code, w.Header().Get("ETag"))
					}
				}
				b.ReportMetric(float64(cpu()-start)/float64(b.N), "cpu-ns/op")
			})
		}
	}
}
