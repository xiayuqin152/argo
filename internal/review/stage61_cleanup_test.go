package review

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type sseDeadlineWriter struct {
	mu          sync.Mutex
	header      http.Header
	status      int
	body        bytes.Buffer
	deadlines   []time.Time
	flushes     int
	failFlushAt int
	wrote       chan struct{}
	once        sync.Once
}

func newSSEDeadlineWriter() *sseDeadlineWriter {
	return &sseDeadlineWriter{header: make(http.Header), wrote: make(chan struct{})}
}

func (w *sseDeadlineWriter) signal() { w.once.Do(func() { close(w.wrote) }) }

func (w *sseDeadlineWriter) Header() http.Header { return w.header }

func (w *sseDeadlineWriter) WriteHeader(code int) {
	w.mu.Lock()
	w.status = code
	w.mu.Unlock()
}

func (w *sseDeadlineWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	n, err := w.body.Write(p)
	w.signal()
	return n, err
}

func (w *sseDeadlineWriter) Flush() { _ = w.FlushError() }

func (w *sseDeadlineWriter) FlushError() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.flushes++
	n := w.flushes
	w.signal()
	if w.failFlushAt > 0 && n >= w.failFlushAt {
		return errors.New("peer gone")
	}
	return nil
}

func (w *sseDeadlineWriter) SetWriteDeadline(t time.Time) error {
	w.mu.Lock()
	w.deadlines = append(w.deadlines, t)
	w.mu.Unlock()
	return nil
}

// Every SSE frame and flush must carry a write deadline, and a failed flush
// must return promptly so the subscription and ticker are released.
func TestStage61ReviewSSEWriteDeadlineAndExit(t *testing.T) {
	e := newTestEnv(t)
	req := httptest.NewRequest(http.MethodGet, "/api/review/events?ws="+e.ws.ID, nil)
	ctx, cancel := context.WithCancel(req.Context())
	defer cancel()
	req = req.WithContext(ctx)
	w := newSSEDeadlineWriter()
	w.failFlushAt = 2
	done := make(chan struct{})
	go func() {
		e.svc.httpEvents(w, req)
		close(done)
	}()
	deadline := time.Now().Add(2 * time.Second)
	for {
		w.mu.Lock()
		ready := w.flushes >= 1
		w.mu.Unlock()
		if ready {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("initial SSE frame was not flushed")
		}
		time.Sleep(time.Millisecond)
	}
	e.svc.hub.publish(Event{Type: "notes", WS: e.ws.ID})
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("SSE handler did not exit after flush error")
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if !strings.Contains(w.body.String(), ": ok\n\n") || !strings.Contains(w.body.String(), "data: ") {
		t.Fatalf("SSE body = %q", w.body.String())
	}
	if len(w.deadlines) < 4 {
		t.Fatalf("SetWriteDeadline called %d times, want before each write and flush", len(w.deadlines))
	}
	for _, d := range w.deadlines {
		if remaining := time.Until(d); remaining <= 0 || remaining > 31*time.Second {
			t.Fatalf("SSE write deadline %v is not a bounded future time", d)
		}
	}
}

type stage61CleanupMR struct {
	*fakeMR
	cancel          context.CancelFunc
	cancelOnDraft   bool
	cancelOnPublish bool
}

func (m *stage61CleanupMR) Draft(ctx context.Context, r MRRef, body string, pos Position) (string, error) {
	id, err := m.fakeMR.Draft(ctx, r, body, pos)
	if err != nil {
		return "", err
	}
	if m.cancelOnDraft {
		m.cancel()
		return "", ctx.Err()
	}
	return id, nil
}

func (m *stage61CleanupMR) List(ctx context.Context, r MRRef) (MRListing, error) {
	if err := ctx.Err(); err != nil {
		return MRListing{}, err
	}
	return m.fakeMR.List(ctx, r)
}

func (m *stage61CleanupMR) DeleteDraft(ctx context.Context, r MRRef, id string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return m.fakeMR.DeleteDraft(ctx, r, id)
}

func (m *stage61CleanupMR) Publish(ctx context.Context, r MRRef, body string) error {
	if m.cancelOnPublish {
		m.cancel()
		return ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return m.fakeMR.Publish(ctx, r, body)
}

// Draft adoption/rollback and publish outcome checks must use a live bounded
// context even after the main submit context has expired.
func TestStage61ReviewSubmitCleanupAfterContextCancel(t *testing.T) {
	e := newTestEnv(t)
	f := &fakeMR{on: true}
	run(t, e.repo, "remote", "add", "origin", "git@git.example.com:g/r.git")
	run(t, e.repo, "update-ref", "refs/remotes/origin/main", "main")
	run(t, e.repo, "checkout", "-q", "-b", "feature")
	write(t, filepath.Join(e.repo, "src/app.go"), "package app\n\nfunc A() {}\nfunc B() {}\n")
	run(t, e.repo, "commit", "-q", "-am", "feat")
	f.head = run(t, e.repo, "rev-parse", "HEAD")
	ref, err := f.ParseMR("g/r!9")
	if err != nil {
		t.Fatal(err)
	}
	mkNote := func(body string, line int) Note {
		t.Helper()
		e.svc.MR = f
		var n Note
		if code := e.do(t, "POST", "/api/review/notes", map[string]any{
			"ws": e.ws.ID, "repo": e.repo, "path": "src/app.go", "ref": f.head,
			"startLine": line, "endLine": line, "body": body, "mr": "g/r!9", "mrHead": f.head,
		}, &n); code != http.StatusCreated {
			t.Fatalf("create note %s: %d", body, code)
		}
		return n
	}

	t.Run("draft error adopts and rolls back after cancel", func(t *testing.T) {
		n := mkNote("draft cancel", 3)
		f.drafts, f.posted = nil, nil
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		backend := &stage61CleanupMR{fakeMR: f, cancel: cancel, cancelOnDraft: true}
		e.svc.MR = backend
		_, err := e.svc.submit(ctx, backend, ref, mrPost{WS: e.ws.ID, MR: "g/r!9", Head: f.head, Notes: []string{n.ID}})
		if err == nil {
			t.Fatal("submit succeeded with canceled draft context")
		}
		if len(f.drafts) != 0 {
			t.Fatalf("orphan draft left after timed-out Draft: %+v", f.drafts)
		}
		got, _ := e.svc.Notes.Get(n.ID)
		if got.MR != nil && (got.MR.Draft || got.MR.DraftID != "") {
			t.Fatalf("note kept orphan draft link: %+v", got.MR)
		}
	})

	t.Run("publish error removes drafts after cancel", func(t *testing.T) {
		n := mkNote("publish cancel", 4)
		f.drafts, f.posted = nil, nil
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		backend := &stage61CleanupMR{fakeMR: f, cancel: cancel, cancelOnPublish: true}
		e.svc.MR = backend
		_, err := e.svc.submit(ctx, backend, ref, mrPost{WS: e.ws.ID, MR: "g/r!9", Head: f.head, Notes: []string{n.ID}})
		if err == nil {
			t.Fatal("submit succeeded with canceled publish context")
		}
		if len(f.drafts) != 0 {
			t.Fatalf("orphan draft left after timed-out Publish: %+v", f.drafts)
		}
		got, _ := e.svc.Notes.Get(n.ID)
		if got.MR != nil && (got.MR.Draft || got.MR.DraftID != "") {
			t.Fatalf("note kept orphan draft link: %+v", got.MR)
		}
	})
}
