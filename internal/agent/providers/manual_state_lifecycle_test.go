package providers

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

type manualBarrierReader struct {
	ctx     context.Context
	file    *os.File
	release <-chan struct{}
	started chan<- string
	once    sync.Once
}

func (r *manualBarrierReader) Read(p []byte) (int, error) {
	r.once.Do(func() { r.started <- r.file.Name() })
	select {
	case <-r.release:
		return r.file.Read(p)
	case <-r.ctx.Done():
		return 0, r.ctx.Err()
	}
}

func TestManualTailsBoundInFlight(t *testing.T) {
	dir := t.TempDir()
	release := make(chan struct{})
	started := make(chan string, 256)
	var tails ManualTails
	tails.reader = func(ctx context.Context, f *os.File) io.Reader {
		return &manualBarrierReader{ctx: ctx, file: f, release: release, started: started}
	}
	// Always release, then join actual parser workers, including on Fatal.
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	defer func() { unblock(); tails.Close() }()
	var list []ManualSession
	for i := 0; i < maxManualTails+2; i++ {
		id := fmt.Sprintf("s%d", i)
		path := filepath.Join(dir, id+".jsonl")
		writeLines(t, path, codexMeta(id, "", ""))
		list = append(list, ManualSession{Engine: "codex", ID: id, Transcript: path})
	}
	for _, s := range list {
		tails.Snapshot(s)
	}
	seen := map[string]int{}
	for i := 0; i < maxManualTails; i++ {
		select {
		case path := <-started:
			seen[path]++
		case <-time.After(3 * time.Second):
			t.Fatal("admitted parser never reached real record reader")
		}
	}
	tails.mu.Lock()
	for _, tail := range tails.tails {
		tail.used = time.Now().Add(-2 * manualTailIdle)
	}
	tails.mu.Unlock()
	for round := 0; round < 3; round++ {
		for _, s := range list {
			tails.Snapshot(s)
		}
	}
	select {
	case path := <-started:
		t.Fatalf("in-flight limit escaped through loading eviction: extra reader %s, already started=%d", filepath.Base(path), len(seen))
	case <-time.After(100 * time.Millisecond):
	}
	for path, n := range seen {
		if n != 1 {
			t.Errorf("same path started %d readers: %s", n, path)
		}
	}
	unblock()
	tails.workers.Wait()
	// Deferred paths must progress after real readers finish, without a queue.
	for _, s := range list[maxManualTails:] {
		snap := waitManual(t, &tails, s)
		if len(snap.Agents) != 1 || snap.Agents[0].ID != s.ID {
			t.Fatalf("deferred path did not progress: %+v", snap)
		}
	}
}

// A cancellation-aware reader still holds its final return behind a barrier:
// Close must join that return, not just set a cancelled flag.
type manualCloseReader struct {
	ctx                context.Context
	file               *os.File
	started, cancelled chan struct{}
	release            <-chan struct{}
	once               sync.Once
}

func (r *manualCloseReader) Read(p []byte) (int, error) {
	r.once.Do(func() { close(r.started) })
	<-r.ctx.Done()
	close(r.cancelled)
	<-r.release
	return 0, r.ctx.Err()
}

func TestManualTailsCloseAndIdentity(t *testing.T) {
	for _, changeID := range []bool{false, true} {
		t.Run(fmt.Sprintf("changeID=%v", changeID), func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "s.jsonl")
			writeLines(t, path, codexMeta("old", "", ""))
			started, cancelled, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
			var unblock sync.Once
			releaseAll := func() { unblock.Do(func() { close(release) }) }
			var other ManualTails
			defer other.Close()
			otherPath := filepath.Join(dir, "independent.jsonl")
			writeLines(t, otherPath, codexMeta("independent", "", ""))
			independent := ManualSession{Engine: "codex", ID: "independent", Transcript: otherPath}
			waitManual(t, &other, independent)
			var tails ManualTails
			tails.reader = func(ctx context.Context, f *os.File) io.Reader {
				return &manualCloseReader{ctx: ctx, file: f, started: started, cancelled: cancelled, release: release}
			}
			defer func() { releaseAll(); tails.Close(); tails.workers.Wait() }()
			old := ManualSession{Engine: "codex", ID: "old", Transcript: path}
			tails.Snapshot(old)
			select {
			case <-started:
			case <-time.After(3 * time.Second):
				t.Fatal("parser not at reader")
			}
			joined := make(chan struct{})
			next := old
			next.ID = "new"
			if changeID {
				tails.Snapshot(next)
			} else {
				go func() { tails.Close(); close(joined) }()
			}
			select {
			case <-cancelled:
			case <-time.After(3 * time.Second):
				t.Fatal("parser context not cancelled")
			}
			// No new reader or session may replace the still-exiting old parser.
			if _, ok := tails.Snapshot(next); ok {
				t.Error("returned new identity before old parser exit")
			}
			if snap, ready := other.Snapshot(independent); !ready || snap.Agents[0].ID != "independent" {
				t.Error("closing owner affected independent parser")
			}
			if !changeID {
				select {
				case <-joined:
					t.Error("Close returned before real reader exited")
				default:
				}
			}
			releaseAll()
			if changeID {
				tails.workers.Wait()
				tails.reader = nil
				writeLines(t, path, codexMeta("new", "", ""), call("q", "request_user_input", object{"questions": []any{object{"question": "new question"}}}, 1))
				snap := waitManual(t, &tails, next)
				if len(snap.Agents) != 1 || snap.Agents[0].ID != "new" || snap.Agents[0].Ask == nil {
					t.Fatalf("new identity was not parsed: %+v", snap)
				}
			} else {
				select {
				case <-joined:
				case <-time.After(3 * time.Second):
					t.Fatal("Close did not join parser")
				}
				if _, ok := tails.Snapshot(old); ok {
					t.Error("closed owner admitted read")
				}
			}
			waitManual(t, &other, independent)
		})
	}
}

func TestManualTailsFailedReadAndCloseStart(t *testing.T) {
	var tails ManualTails
	defer tails.Close()
	// A failed real open still joins and permits later records to be read.
	path := filepath.Join(t.TempDir(), "missing.jsonl")
	s := ManualSession{Engine: "codex", ID: "s", Transcript: path}
	tails.Snapshot(s)
	tails.workers.Wait()
	writeLines(t, path, codexMeta("s", "", ""))
	waitManual(t, &tails, s)
	start := make(chan struct{})
	var calls sync.WaitGroup
	for i := 0; i < 32; i++ {
		calls.Add(1)
		go func() { defer calls.Done(); <-start; tails.Snapshot(s) }()
	}
	closed := make(chan struct{})
	go func() { <-start; tails.Close(); close(closed) }()
	close(start)
	calls.Wait()
	select {
	case <-closed:
	case <-time.After(3 * time.Second):
		t.Fatal("close/start did not join")
	}
	if _, ok := tails.Snapshot(s); ok {
		t.Fatal("read admitted after Close")
	}
}

func TestManualTailsColdWarmupSurvivesTransientCallerCancel(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "cold.jsonl")
	writeLines(t, path, codexMeta("cold-1", "", ""), call("q1", "request_user_input", object{"questions": []any{object{"question": "proceed?"}}}, 1))

	started := make(chan string, 4)
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }

	var tails ManualTails
	tails.reader = func(ctx context.Context, f *os.File) io.Reader {
		return &manualBarrierReader{ctx: ctx, file: f, release: release, started: started}
	}
	defer func() { unblock(); tails.Close() }()

	ms := ManualSession{Engine: "codex", ID: "cold-1", Transcript: path}
	reqCtx, reqCancel := context.WithCancel(context.Background())
	if _, ready := tails.SnapshotContext(reqCtx, ms); ready {
		t.Fatal("cold SnapshotContext must not return ready synchronously")
	}
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("cold background reader never started")
	}
	// Simulate HTTP handler returning 200 OK and immediately canceling r.Context().
	reqCancel()
	time.Sleep(20 * time.Millisecond)

	// Release the reader: background warmup must complete instead of aborting.
	unblock()
	tails.workers.Wait()

	snap, ready := tails.SnapshotContext(context.Background(), ms)
	if !ready || len(snap.Agents) != 1 || snap.Agents[0].ID != "cold-1" || snap.Agents[0].Ask == nil || snap.Agents[0].Ask.Text != "proceed?" {
		t.Fatalf("cold warmup did not survive transient caller cancel: ready=%v snap=%+v", ready, snap)
	}

	// Already-canceled caller context is still rejected at admission for a brand-new cold path.
	path2 := filepath.Join(dir, "cold2.jsonl")
	writeLines(t, path2, codexMeta("cold-2", "", ""))
	if _, ready := tails.SnapshotContext(reqCtx, ManualSession{Engine: "codex", ID: "cold-2", Transcript: path2}); ready {
		t.Fatal("already-canceled context must not be admitted")
	}
}
