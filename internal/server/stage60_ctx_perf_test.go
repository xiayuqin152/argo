package server

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
)

// TestStage60ChatReadsCancelOnBlockedObservation verifies that chat, user-turns
// and chat/models handlers propagate r.Context() into ptyd observation calls:
// when a slow request holds the shared observation gate, a canceled request
// returns promptly instead of waiting on context.Background().
func TestStage60ChatReadsCancelOnBlockedObservation(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "stage60-ctx-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "ptyd.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	releaseSlow := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseSlow) }) }
	t.Cleanup(func() {
		release()
		ln.Close()
		wg.Wait()
	})
	slowStarted := make(chan struct{})
	var slowOnce sync.Once
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			wg.Add(1)
			go func(c net.Conn) {
				defer wg.Done()
				defer c.Close()
				if _, _, err := ptyd.ReadFrame(c); err != nil {
					return
				}
				if ptyd.WriteJSON(c, ptyd.Response{OK: true, Version: ptyd.Version, PID: 9001}) != nil {
					return
				}
				for {
					_, b, err := ptyd.ReadFrame(c)
					if err != nil {
						return
					}
					var req ptyd.Request
					if json.Unmarshal(b, &req) != nil {
						return
					}
					if req.Op == "get" && req.ID == "slow" {
						slowOnce.Do(func() { close(slowStarted) })
						<-releaseSlow
					}
					_ = ptyd.WriteJSON(c, ptyd.Response{OK: true, Version: ptyd.Version, PID: 9001})
				}
			}(conn)
		}
	}()

	client := &ptyd.Client{Socket: sock}
	closeObs, err := client.Observe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeObs)

	// Hold the observation ioGate with one slow get.
	slowDone := make(chan struct{})
	go func() {
		defer close(slowDone)
		_, _ = client.Get("slow")
	}()
	select {
	case <-slowStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("slow observation request never started")
	}

	s := &Server{ctx: t.Context()}
	s.PTY = client
	mux := http.NewServeMux()
	s.registerTerminalRoutes(mux)

	for _, path := range []string{
		"/api/terminals/t/chat",
		"/api/terminals/t/user-turns",
		"/api/terminals/t/chat/models",
	} {
		ctx, cancel := context.WithCancel(t.Context())
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Host = "127.0.0.1:26420"
		req = req.WithContext(ctx)
		w := httptest.NewRecorder()
		done := make(chan struct{})
		go func() {
			mux.ServeHTTP(w, req)
			close(done)
		}()
		go func() {
			time.Sleep(40 * time.Millisecond)
			cancel()
		}()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			cancel()
			t.Fatalf("%s did not return after context cancellation", path)
		}
		if ctx.Err() != context.Canceled {
			t.Fatalf("%s: context err = %v, want canceled", path, ctx.Err())
		}
		if w.Code == http.StatusOK {
			t.Fatalf("%s: canceled request returned 200 OK (%s)", path, w.Body)
		}
	}

	release()
	select {
	case <-slowDone:
	case <-time.After(2 * time.Second):
		t.Fatal("slow observation request did not finish after release")
	}
}

// TestStage60TeamWithEventSharesOneScreenRead verifies that a single refresh
// triggering multiple screen probes (two missed multi-question dialogs plus an
// idle-prompt check) issues only one ptyd screen RPC.
func TestStage60TeamWithEventSharesOneScreenRead(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{LoadEvery: time.Hour, PollEvery: time.Hour, QueueEvery: time.Hour})
	root, _ := e.repos()
	ws := e.workspace(root)

	now := time.Now().UTC()
	runID := "run-stage60-screen"
	m := model.Manifest{
		Version:     1,
		ID:          runID,
		WorkspaceID: ws,
		CWD:         root,
		Profile:     model.Profile{Name: "claude", Engine: "claude"},
		Created:     now,
		LaunchID:    "L1",
	}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	if err := store.Write(runID, "runtime.json", model.Runtime{LaunchID: "L1", Started: now}); err != nil {
		t.Fatal(err)
	}

	askAt := now.Add(-10 * time.Second)
	items := []model.AskItem{
		{Text: "First?", Options: []string{"yes", "no"}},
		{Text: "Second?", Options: []string{"yes", "no"}},
	}
	entry, err := e.s.agents.load(runID)
	if err != nil {
		t.Fatal(err)
	}
	entry.snap = model.Snapshot{
		Revision:     "stage60-ask-rev",
		IdlePromptAt: now.Add(-5 * time.Second),
		Agents: []model.Agent{
			{
				ID:       "lead",
				Status:   model.Active,
				StatusAt: askAt,
				Ask:      &model.Ask{ID: "q1", Kind: "question", Text: "First?", At: askAt, Items: items},
			},
			{
				ID:       "worker",
				ParentID: "lead",
				Status:   model.Active,
				StatusAt: askAt,
				Ask:      &model.Ask{ID: "q2", Kind: "question", Text: "Second?", At: askAt, Items: items},
			},
		},
	}
	entry.loadedAt = time.Now()
	entry.mu.Unlock()

	agentMeta, _ := json.Marshal(map[string]string{"run": runID, "launch": "L1", "engine": "claude"})
	info := ptyd.Info{
		ID:       "t-stage60-screen",
		WS:       ws,
		PID:      4242,
		Cols:     80,
		Rows:     24,
		Alive:    true,
		OutputAt: now.Add(-time.Second),
		InputAt:  now.Add(-2 * time.Second),
		Agent:    agentMeta,
	}

	sock := filepath.Join(t.TempDir(), "count-ptyd.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	t.Cleanup(func() {
		ln.Close()
		wg.Wait()
	})
	var screenCalls atomic.Int32
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			wg.Add(1)
			go func(c net.Conn) {
				defer wg.Done()
				defer c.Close()
				if _, _, err := ptyd.ReadFrame(c); err != nil {
					return
				}
				_ = ptyd.WriteJSON(c, ptyd.Response{OK: true, Version: ptyd.Version, PID: 9001})
				for {
					_, b, err := ptyd.ReadFrame(c)
					if err != nil {
						return
					}
					var req ptyd.Request
					if json.Unmarshal(b, &req) != nil {
						return
					}
					switch req.Op {
					case "screen":
						screenCalls.Add(1)
						_ = ptyd.WriteJSON(c, ptyd.Response{OK: true, Screen: &ptyd.Screen{Lines: []string{"❯ "}, CursorX: 2, CursorY: 0}})
					case "get":
						cp := info
						_ = ptyd.WriteJSON(c, ptyd.Response{OK: true, Terminal: &cp})
					default:
						_ = ptyd.WriteJSON(c, ptyd.Response{OK: true})
					}
				}
			}(conn)
		}
	}()
	e.s.PTY = &ptyd.Client{Socket: sock}
	t.Cleanup(func() { _ = e.s.Close() })

	if _, _, err := e.s.agents.teamWithInfoContext(t.Context(), runID, info.ID, &info, 0, false); err != nil {
		t.Fatal(err)
	}
	if got := screenCalls.Load(); got != 1 {
		t.Fatalf("screen RPCs = %d, want 1 for one teamWithEvent refresh", got)
	}

	entry.mu.Lock()
	pos := entry.position
	idle := entry.idlePrompt
	entry.mu.Unlock()
	if pos.terminal != info.ID || idle.terminal != info.ID || idle.at.IsZero() {
		t.Fatalf("screen probes did not run: position=%+v idlePrompt=%+v", pos, idle)
	}
}
