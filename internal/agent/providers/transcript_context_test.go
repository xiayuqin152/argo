package providers

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func holdTranscriptLock(t *testing.T, id string, mode int) func() {
	t.Helper()
	path, err := TaskFile(id, "lock")
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(f.Fd()), mode); err != nil {
		f.Close()
		t.Fatal(err)
	}
	release := func() { _ = f.Close() }
	t.Cleanup(release)
	return release
}

type transcriptContextResult struct {
	meta TaskMeta
	text string
	next int64
	err  error
}

func awaitTranscriptContext(t *testing.T, done <-chan transcriptContextResult) transcriptContextResult {
	t.Helper()
	select {
	case result := <-done:
		return result
	case <-time.After(2 * time.Second):
		t.Fatal("transcript call did not return while the fixture lock was held")
		return transcriptContextResult{}
	}
}

func TestTaskTranscriptContextLocks(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, scenario := range []string{"shared-readers", "cancel-behind-writer", "writer-publishes-generation", "writer-cancel-behind-reader"} {
		t.Run(scenario, func(t *testing.T) {
			taskTestEnvironment(t)
			meta := TaskMeta{ID: "transcript-context", Engine: "claude", CLI: "claude", Status: TaskDone, Attempts: 1}
			dir := writeTaskFixture(t, meta, "fixture")
			if err := os.WriteFile(filepath.Join(dir, "events.jsonl"), []byte("original generation\n"), 0600); err != nil {
				t.Fatal(err)
			}
			done := make(chan transcriptContextResult, 1)
			timeout := 100 * time.Millisecond
			if scenario == "shared-readers" {
				timeout = time.Second
			}
			ctx, cancel := context.WithTimeout(context.Background(), timeout)
			defer cancel()
			switch scenario {
			case "shared-readers":
				holdTranscriptLock(t, meta.ID, syscall.LOCK_SH)
				// Both public APIs must share, rather than upgrade, this lock.
				for _, legacy := range []bool{false, true} {
					go func() {
						var r transcriptContextResult
						if legacy {
							r.meta, r.text, r.next, r.err = TaskTranscriptSnapshot(meta.ID, 0, 1)
						} else {
							r.meta, r.text, r.next, r.err = TaskTranscriptSnapshotContext(ctx, meta.ID, 0, 1)
						}
						done <- r
					}()
					r := awaitTranscriptContext(t, done)
					if r.err != nil || r.text != "original generation\n" || r.next != int64(len(r.text)) || r.meta.Attempts != 1 {
						t.Fatalf("shared snapshot (legacy=%v): %+v", legacy, r)
					}
				}
			case "cancel-behind-writer":
				holdTranscriptLock(t, meta.ID, syscall.LOCK_EX)
				go func() {
					var r transcriptContextResult
					r.meta, r.text, r.next, r.err = TaskTranscriptSnapshotContext(ctx, meta.ID, 4, 1)
					done <- r
				}()
				r := awaitTranscriptContext(t, done)
				if !errors.Is(r.err, context.DeadlineExceeded) || r.text != "" || r.next != 4 {
					t.Fatalf("cancelled snapshot: %+v", r)
				}
			case "writer-publishes-generation":
				release := holdTranscriptLock(t, meta.ID, syscall.LOCK_EX)
				// This request stays alive while the exclusive writer publishes.
				live, stop := context.WithTimeout(context.Background(), 2*time.Second)
				defer stop()
				go func() {
					var r transcriptContextResult
					r.meta, r.text, r.next, r.err = TaskTranscriptSnapshotContext(live, meta.ID, 5, 1)
					done <- r
				}()
				select {
				case r := <-done:
					t.Fatalf("snapshot passed an exclusive writer: %+v", r)
				case <-time.After(30 * time.Millisecond):
				}
				meta.Attempts = 2
				if err := writeTask(meta); err != nil {
					t.Fatal(err)
				}
				fresh := "new generation is longer than the old cursor\n"
				if err := os.WriteFile(filepath.Join(dir, "events.jsonl"), []byte(fresh), 0600); err != nil {
					t.Fatal(err)
				}
				release()
				r := awaitTranscriptContext(t, done)
				if r.err != nil || r.meta.Attempts != 2 || r.text != fresh || r.next != int64(len(fresh)) {
					t.Fatalf("mixed generation/cursor: %+v", r)
				}
			case "writer-cancel-behind-reader":
				release := holdTranscriptLock(t, meta.ID, syscall.LOCK_SH)
				go func() {
					err := withTaskLockContext(ctx, meta.ID, func() error {
						return errors.New("exclusive callback entered while a reader held the lock")
					})
					done <- transcriptContextResult{err: err}
				}()
				if r := awaitTranscriptContext(t, done); !errors.Is(r.err, context.DeadlineExceeded) {
					t.Fatalf("cancelled writer: %v", r.err)
				}
				release()
				want := errors.New("callback failure")
				if err := withTaskLock(meta.ID, func() error { return want }); !errors.Is(err, want) {
					t.Fatalf("legacy lock swallowed callback error: %v", err)
				}
			}
		})
	}
}

func TestRefreshTaskContextCancellation(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, scenario := range []string{"start-timeout", "lost-runner", "orphan-stop"} {
		t.Run(scenario, func(t *testing.T) {
			taskTestEnvironment(t)
			meta := TaskMeta{ID: "refresh-context", Status: TaskRunning, Created: time.Now().Add(-StartTimeout - time.Second)}
			switch scenario {
			case "start-timeout":
				meta.Status = TaskStarting
			case "orphan-stop":
				// 受控 helper 存活但不是进程组 leader，-PID 不指向任何进程组，
				// 因而无需发信号或持有 anchor；refresh 仍会阻塞在代际锁上，
				// 同时不削弱 PR #180 后的孤儿进程取消契约。
				worker := startTaskTestProcess(t, exec.Command("sleep", "30"))
				meta.PID, meta.StopRequested = worker.cmd.Process.Pid, true
			}
			dir := writeTaskFixture(t, meta, "fixture")
			path := filepath.Join(dir, "meta.json")
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			release := holdTranscriptLock(t, meta.ID, syscall.LOCK_EX)
			ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			defer cancel()
			done := make(chan transcriptContextResult, 1)
			go func() {
				m, err := RefreshTaskContext(ctx, meta.ID)
				done <- transcriptContextResult{meta: m, err: err}
			}()
			if r := awaitTranscriptContext(t, done); !errors.Is(r.err, context.DeadlineExceeded) {
				t.Fatalf("cancelled refresh: %+v", r)
			}
			after, err := os.ReadFile(path)
			if err != nil || string(after) != string(before) {
				t.Fatalf("cancelled waiter changed metadata: %v", err)
			}
			release()
			fresh, err := RefreshTask(meta.ID)
			if err != nil || scenario != "orphan-stop" && fresh.Status != TaskCrashed || scenario == "orphan-stop" && fresh.Status != TaskRunning {
				t.Fatalf("legacy refresh after release: %+v %v", fresh, err)
			}
		})
	}
}

type cancellingTranscriptReader struct {
	io.Reader
	cancel context.CancelFunc
	reads  int
	bytes  int
}

func (r *cancellingTranscriptReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	r.reads++
	r.bytes += n
	r.cancel()
	return n, err
}

func TestTaskTranscriptContextReadCancellation(t *testing.T) {
	t.Run("cancel-before-open", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		// Cancellation wins even over path validation: no task/log is read.
		_, _, err := TaskTranscriptContext(ctx, TaskMeta{ID: "invalid/id"}, 17)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancel before open: %v", err)
		}
	})
	t.Run("cancel-inside-large-record", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		log := strings.Repeat("large record detail", maxTranscriptChunk/5) + "\n"
		source := &cancellingTranscriptReader{Reader: strings.NewReader(log), cancel: cancel}
		text, next, err := readTaskTranscript(ctx, TaskMeta{Engine: "claude"}, source, 17)
		if !errors.Is(err, context.Canceled) || text != "" || next != 17 || source.reads != 1 || source.bytes >= len(log) {
			t.Fatalf("cancelled read: bytes=%d/%d reads=%d next=%d err=%v", source.bytes, len(log), source.reads, next, err)
		}
	})
}
