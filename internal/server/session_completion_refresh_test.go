package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"loom/internal/sessions"
	"loom/internal/workspace"
)

// The scanner first checks Err during the directory walk, after publishing
// the cache seed. Hold it there while requests reach their wait points.
type completionScanPause struct {
	context.Context
	entered, release chan struct{}
	once             sync.Once
}

func (p *completionScanPause) Err() error {
	p.once.Do(func() {
		close(p.entered)
		<-p.release
	})
	return p.Context.Err()
}

type completionWaitPoint struct {
	context.Context
	entered chan struct{}
	release <-chan struct{}
	once    sync.Once
}

func (p *completionWaitPoint) Done() <-chan struct{} {
	p.once.Do(func() {
		close(p.entered)
		if p.release != nil {
			<-p.release
		}
	})
	return p.Context.Done()
}

func receiveCompletion[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(3 * time.Second):
		t.Fatal("completion did not reach its checkpoint")
		var zero T
		return zero
	}
}

func completionScanFixture(t *testing.T) (*Server, workspace.Workspace, string, string) {
	t.Helper()
	home := t.TempDir()
	for key, dir := range map[string]string{
		"XDG_CONFIG_HOME": "config", "XDG_STATE_HOME": "state",
		"XDG_DATA_HOME": "data", "XDG_RUNTIME_DIR": "run",
	} {
		t.Setenv(key, filepath.Join(home, dir))
	}
	// Profile reads use the synthetic config. Without a default user cache,
	// CLI discovery exits before probing the login shell or its rc files.
	t.Setenv("HOME", "")
	t.Setenv("XDG_CACHE_HOME", "")
	s := &Server{
		ctx: t.Context(),
		WS:  workspace.OpenAt(filepath.Join(home, "workspaces.json")),
		sessions: sessions.New(sessions.Options{
			CacheDir:    filepath.Join(home, "cache"),
			ClaudeHomes: []string{filepath.Join(home, ".claude")},
			CodexHomes:  []string{filepath.Join(home, ".codex")},
		}),
	}
	root := t.TempDir()
	_, ws, err := s.WS.CreateProject("completion", root)
	if err != nil {
		t.Fatal(err)
	}
	writeClaudeSession(t, home, root, "cold-record", "cold prompt", "Cold title")
	return s, ws, home, root
}

func pauseCompletionScan(ctx context.Context) (*completionScanPause, func()) {
	p := &completionScanPause{Context: ctx, entered: make(chan struct{}), release: make(chan struct{})}
	return p, sync.OnceFunc(func() { close(p.release) })
}

func TestCompleteSessionsConcurrentColdScan(t *testing.T) {
	s, ws, home, root := completionScanFixture(t)
	path := writeClaudeSession(t, home, root, "empty-record", "", "")
	write(t, path, `{"type":"system","sessionId":"empty-record","cwd":"`+root+`"}`+"\n")
	paused, resumeScan := pauseCompletionScan(s.ctx)
	s.ctx = paused
	defer resumeScan()

	release := make(chan struct{})
	resumeRequests := sync.OnceFunc(func() { close(release) })
	defer resumeRequests()
	const requests = 5
	results := make(chan *httptest.ResponseRecorder, requests)
	for range requests {
		ctx := &completionWaitPoint{Context: t.Context(), entered: make(chan struct{}), release: release}
		go func() {
			w := httptest.NewRecorder()
			r := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/complete/sessions?ws="+ws.ID, nil)
			s.completeSessionList(w, r)
			results <- w
		}()
		receiveCompletion(t, ctx.entered)
	}
	resumeRequests()
	resumeScan()
	for range requests {
		w := receiveCompletion(t, results)
		var rows []sessionCompletion
		if err := json.Unmarshal(w.Body.Bytes(), &rows); err != nil || w.Code != http.StatusOK || len(rows) != 1 || rows[0].ID != "cold-record" {
			t.Fatalf("completion returned %d %s", w.Code, w.Body)
		}
	}
	if gen := s.sessions.SnapshotGeneration(); gen != 2 {
		t.Fatalf("five cold completions published generation %d, want 2 (one scan)", gen)
	}
}

func TestCompleteSessionsWaitForWarmScan(t *testing.T) {
	s, ws, _, _ := completionScanFixture(t)
	paused, resumeScan := pauseCompletionScan(s.ctx)
	s.ctx = paused
	defer s.bg.Wait()
	defer resumeScan()
	s.WarmSessions()
	receiveCompletion(t, paused.entered)
	if rows, st := s.sessions.Snapshot(); len(rows) != 0 || !st.Scanning || st.Generation != 1 || !st.Updated.IsZero() {
		t.Fatalf("expected a cold cache seed, got %v, %+v", rows, st)
	}

	query := func(ctx context.Context) ([]sessionView, error) {
		return s.sessionViews(ctx, ws, []workspace.Workspace{ws}, "")
	}
	request, cancel := context.WithCancel(t.Context())
	defer cancel()
	wait := &completionWaitPoint{Context: request, entered: make(chan struct{})}
	type result struct {
		rows []sessionView
		err  error
	}
	completed := make(chan result, 1)
	go func() {
		rows, err := query(wait)
		completed <- result{rows, err}
	}()
	select {
	case got := <-completed:
		t.Fatalf("completion returned before warm scan finished: rows=%d err=%v", len(got.rows), got.err)
	case <-wait.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("completion did not join warm scan")
	}
	// A cache seed is not a completed snapshot, even after the warm wait
	// budget has elapsed. Hold the scanner until the caller cancels.
	select {
	case got := <-completed:
		t.Fatalf("cold completion timed out on cache seed: rows=%d err=%v", len(got.rows), got.err)
	case <-time.After(2 * firstLoadWait):
	}
	cancel()
	if got := receiveCompletion(t, completed); !errors.Is(got.err, context.Canceled) {
		t.Fatalf("cancelled waiter returned rows=%d err=%v", len(got.rows), got.err)
	}
	wait = &completionWaitPoint{Context: t.Context(), entered: make(chan struct{})}
	go func() {
		rows, err := query(wait)
		completed <- result{rows, err}
	}()
	receiveCompletion(t, wait.entered)
	resumeScan()
	if got := receiveCompletion(t, completed); got.err != nil || len(got.rows) != 1 || got.rows[0].ID != "cold-record" {
		t.Fatalf("surviving waiter returned rows=%v err=%v", got.rows, got.err)
	}
	if gen := s.sessions.SnapshotGeneration(); gen != 2 {
		t.Fatalf("warm scan published generation %d, want 2 (one scan)", gen)
	}
	if _, err := query(t.Context()); err != nil || s.sessions.SnapshotGeneration() != 2 {
		t.Fatalf("joining an unchanged scan invalidated its result: generation=%d err=%v", s.sessions.SnapshotGeneration(), err)
	}
	if _, err := query(request); !errors.Is(err, context.Canceled) {
		t.Fatalf("fresh completion ignored an already cancelled request: %v", err)
	}
}
