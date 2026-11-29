package server

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/store"
	"loom/internal/statefile"
)

func TestSessionQueuePersistence(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{QueueEvery: time.Hour})
	const run = "session-queue"
	testRun(t, run)
	origin := terminalAgentIdentity{Run: run, Engine: "claude", Session: "original-native"}
	q, err := e.s.queue.get(run)
	if err != nil {
		t.Fatal(err)
	}
	q.mu.Lock()
	q.doc.Items = []queueItem{{ID: "user-first", Text: "first"}, {ID: "bound", Text: "protected payload", Source: "approval", Target: &origin}, {ID: "user-last", Text: "last"}}
	if err := q.save(run); err != nil {
		t.Fatal(err)
	}
	later := queueItem{ID: "scheduled-bound", Text: "scheduled protected payload", Source: "approval", Target: &origin, NotBefore: time.Now().Add(time.Hour)}
	if err := q.schedule(run, later); err != nil {
		t.Fatal(err)
	}
	q.loaded = false
	q.mu.Unlock()
	e.s.queue.release(run, q)
	dir, _ := store.Dir(run)
	ordinary, err := os.ReadFile(filepath.Join(dir, queueFileName))
	if err != nil || bytes.Contains(ordinary, []byte("protected payload")) {
		t.Fatalf("released queue could read constrained input: %s %v", ordinary, err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, laterFileName)); bytes.Contains(b, []byte("protected payload")) {
		t.Fatalf("released schedule could read constrained input: %s", b)
	}
	q, err = e.s.queue.get(run)
	if err != nil {
		t.Fatal(err)
	}
	defer e.s.queue.release(run, q)
	q.mu.Lock()
	defer q.mu.Unlock()
	want := []string{"user-first", "bound", "user-last"}
	ids := func() []string {
		var ids []string
		for _, it := range q.doc.Items {
			ids = append(ids, it.ID)
		}
		return ids
	}
	if !slices.Equal(ids(), want) || len(q.later) != 1 || !origin.Matches(*q.doc.Items[1].Target) {
		t.Fatalf("restart lost order/identity/schedule: %+v %+v", q.doc.Items, q.later)
	}
	if movable(q.doc.Items[1]) || movable(q.later[0]) || !movable(q.doc.Items[0]) {
		t.Fatal("protected messages can move into a replacement run")
	}
	// Reorder across both storage files, then reopen. Position is a user-visible
	// queue property; neither partition may reorder messages on restart.
	slices.Reverse(q.doc.Items)
	if err := q.save(run); err != nil {
		t.Fatal(err)
	}
	if err := q.load(run); err != nil {
		t.Fatal(err)
	}
	slices.Reverse(want)
	if !slices.Equal(ids(), want) {
		t.Fatalf("reorder lost across reopen: %v", ids())
	}
	if n, err := e.s.queue.promoteDue(run, q, time.Now().Add(2*time.Hour)); err != nil || n != 1 {
		t.Fatalf("promotion: %d %v", n, err)
	}
	if err := q.load(run); err != nil {
		t.Fatal(err)
	}
	if len(q.doc.Items) != 4 || len(q.later) != 0 || q.doc.Items[3].ID != later.ID {
		t.Fatalf("promotion duplicated or lost constrained input: %+v %+v", q.doc.Items, q.later)
	}
}

func TestSessionQueueFutureReadOnly(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{QueueEvery: time.Hour})
	const run = "future-session-queue"
	testRun(t, run)
	q, err := e.s.queue.get(run)
	if err != nil {
		t.Fatal(err)
	}
	defer e.s.queue.release(run, q)
	q.mu.Lock()
	defer q.mu.Unlock()
	q.doc.Items = []queueItem{{ID: "bound", Text: "pending", Target: &terminalAgentIdentity{Run: run, Engine: "claude", Session: "native"}}}
	if err := q.save(run); err != nil {
		t.Fatal(err)
	}
	path, _ := sessionQueuePath(run)
	original := []byte(`{"version":9,"items":[],"future":"preserve every byte"}`)
	if err := os.WriteFile(path, original, 0600); err != nil {
		t.Fatal(err)
	}
	var ro *statefile.ReadOnlyError
	if err := q.save(run); !errors.As(err, &ro) {
		t.Fatalf("future save did not refuse: %v", err)
	}
	if err := q.load(run); !errors.As(err, &ro) {
		t.Fatalf("future load did not refuse: %v", err)
	}
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(original, after) {
		t.Fatalf("future file changed: %s %v", after, err)
	}
}

func TestSessionQueueTextRewrite(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{QueueEvery: time.Hour})
	const run = "purged-session-queue"
	testRun(t, run)
	q, err := e.s.queue.get(run)
	if err != nil {
		t.Fatal(err)
	}
	q.mu.Lock()
	q.doc.Items = []queueItem{{ID: "bound", Text: "PRIVATE-TEXT", Target: &terminalAgentIdentity{Run: run, Engine: "claude", Session: "native"}}}
	if err := q.save(run); err != nil {
		t.Fatal(err)
	}
	q.mu.Unlock()
	e.s.queue.release(run, q)
	path, _ := sessionQueuePath(run)
	if err := sessionQueueState.WithTextLock(path, func() error {
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(path, bytes.ReplaceAll(b, []byte("PRIVATE-TEXT"), []byte("removed")), 0600)
	}); err != nil {
		t.Fatal(err)
	}
	q, err = e.s.queue.get(run)
	if err != nil {
		t.Fatal(err)
	}
	defer e.s.queue.release(run, q)
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.doc.Items) != 1 || q.doc.Items[0].Text != "removed" {
		t.Fatalf("cached queue retained purged text: %+v", q.doc.Items)
	}
	if err := q.save(run); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path)
	if err != nil || strings.Contains(string(b), "PRIVATE-TEXT") {
		t.Fatalf("next save restored purged text: %s %v", b, err)
	}
}

func TestSessionQueueFailedWriteAndSendReceipt(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{QueueEvery: time.Hour})
	const run = "failed-bound-queue"
	testRun(t, run)
	dir, _ := store.Dir(run)
	if err := os.Mkdir(filepath.Join(dir, queueFileName), 0700); err != nil {
		t.Fatal(err)
	}
	q := &runQueue{doc: queueDoc{Items: []queueItem{{ID: "bound", Text: "never accepted", Target: &terminalAgentIdentity{Run: run, Engine: "claude", Session: "native"}}}}}
	if err := q.save(run); err == nil {
		t.Fatal("fixture did not refuse ordinary queue write")
	}
	path, _ := sessionQueuePath(run)
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed addition persisted an unaccepted instruction: %v", err)
	}
	if err := os.Remove(filepath.Join(dir, queueFileName)); err != nil {
		t.Fatal(err)
	}
	if err := q.save(run); err != nil {
		t.Fatal(err)
	}
	// A send receipt was committed, but a crash left the old constrained file.
	// Reopening must use the receipt, preserving the native exactly-once claim.
	if err := store.Write(run, queueFileName, queueDoc{Sent: []string{"bound"}}); err != nil {
		t.Fatal(err)
	}
	if err := q.load(run); err != nil {
		t.Fatal(err)
	}
	if len(q.doc.Items) != 0 {
		t.Fatalf("restart replayed an acknowledged input: %+v", q.doc.Items)
	}
	if err := q.save(run); err != nil {
		t.Fatal(err)
	}
	// External purge notifies owners in another process via TextRewritten.
	// The local lock path is covered separately above.
	q.doc.Items = []queueItem{{ID: "purge-remote", Text: "PRIVATE-REMOTE", Target: &terminalAgentIdentity{Run: run, Engine: "claude", Session: "native"}}}
	if err := q.save(run); err != nil {
		t.Fatal(err)
	}
	// Install this loaded owner in the hub, then send the same notification
	// the purge control method sends after it has rewritten the file.
	e.s.queue.mu.Lock()
	e.s.queue.runs[run] = q
	e.s.queue.mu.Unlock()
	b, _ := os.ReadFile(path)
	if err := os.WriteFile(path, bytes.ReplaceAll(b, []byte("PRIVATE-REMOTE"), []byte("removed")), 0600); err != nil {
		t.Fatal(err)
	}
	statefile.TextRewritten()
	if len(q.doc.Items) != 1 || q.doc.Items[0].Text != "removed" {
		t.Fatalf("remote text rewrite left old cached input: %+v", q.doc.Items)
	}
}

func TestSessionQueueLegacyWithdrawnBeforeDowngrade(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{QueueEvery: time.Hour})
	const run = "legacy-bound-queue"
	testRun(t, run)
	if err := store.Write(run, queueFileName, queueDoc{Items: []queueItem{{ID: "legacy-feedback", Text: "old approval feedback", Source: "approval"}, {ID: "legacy-debate", Text: "old relay", Source: debateSource}, {ID: "user", Text: "keep user message", Source: "composer"}}}); err != nil {
		t.Fatal(err)
	}
	if err := store.Write(run, laterFileName, laterDoc{Version: laterVersion, Items: []queueItem{{ID: "legacy-wake", Text: "old wake", Source: "wake", NotBefore: time.Now().Add(time.Hour)}}}); err != nil {
		t.Fatal(err)
	}
	q, err := e.s.queue.get(run)
	if err != nil {
		t.Fatal(err)
	}
	defer e.s.queue.release(run, q)
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.doc.Items) != 1 || q.doc.Items[0].ID != "user" || len(q.later) != 0 || !strings.Contains(q.doc.Notice, "缺少原会话身份") {
		t.Fatalf("legacy state was not withdrawn visibly: %+v %+v", q.doc, q.later)
	}
	var ordinary queueDoc
	if err := store.Read(run, queueFileName, &ordinary); err != nil {
		t.Fatal(err)
	}
	if len(ordinary.Items) != 1 || ordinary.Items[0].ID != "user" || ordinary.Notice == "" {
		t.Fatalf("downgrade can revive legacy feedback: %+v", ordinary)
	}
	if err := q.load(run); err != nil {
		t.Fatal(err)
	}
	if len(q.doc.Items) != 1 || q.doc.Notice == "" {
		t.Fatal("restart lost legacy disposition")
	}
}
