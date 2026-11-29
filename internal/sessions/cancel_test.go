package sessions

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"syscall"
	"testing"
	"time"
)

type cancelAfterReader struct {
	r      io.Reader
	at     int
	n      int
	cancel context.CancelFunc
}

func (r *cancelAfterReader) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	r.n += n
	if r.n >= r.at && r.cancel != nil {
		r.cancel()
		r.cancel = nil
	}
	return n, err
}

func TestConsumeLongRecordStopsAfterCancel(t *testing.T) {
	path := filepath.Join(t.TempDir(), "long.jsonl")
	content := strings.Repeat("x", 2<<20)
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	reader := &cancelAfterReader{at: 300 << 10, cancel: cancel}
	saved := recordReader
	recordReader = func(f *os.File) io.Reader { reader.r = f; return reader }
	defer func() { recordReader = saved }()

	_, err := consume(ctx, path, 0, func([]byte) {})
	if !errors.Is(err, context.Canceled) || reader.n >= len(content) {
		t.Fatalf("cancelled long record read %d/%d bytes, err=%v; want a partial read and context.Canceled", reader.n, len(content), err)
	}
	t.Logf("cancelled after %d/%d bytes: %v", reader.n, len(content), err)
}

func TestCancelledScanDoesNotEnumerateTranscripts(t *testing.T) {
	for _, engine := range []string{"claude", "codex"} {
		t.Run(engine, func(t *testing.T) {
			ix, home, _ := newIndex(t)
			// Isolate the engine under test instead of returning in the other
			// engine's cancelled discovery first. CacheDir is already explicit.
			t.Setenv("HOME", "")
			nativeHome := filepath.Join(home, ".claude")
			if engine == "claude" {
				t.Setenv("CLAUDE_CONFIG_DIR", nativeHome)
			} else {
				nativeHome = filepath.Join(home, ".codex")
				t.Setenv("CODEX_HOME", nativeHome)
			}
			listFiles := func(ctx context.Context, home string) ([]string, error) {
				if engine == "claude" {
					return claudeFiles(ctx, home)
				}
				return codexFiles(ctx, home)
			}
			if got, err := listFiles(context.Background(), filepath.Join(home, "missing")); err != nil || len(got) != 0 {
				t.Fatalf("missing home: files=%v err=%v", got, err)
			}

			var want []string
			for _, name := range []string{"c", "a", "b"} {
				var path string
				if engine == "claude" {
					path = filepath.Join(nativeHome, "projects", name, name+".jsonl")
				} else {
					path = filepath.Join(nativeHome, "sessions", "2026", "11", name, "rollout-"+name+".jsonl")
				}
				writeFile(t, path, "{}\n")
				want = append(want, path)
			}
			external := t.TempDir()
			writeFile(t, filepath.Join(external, "ignored.jsonl"), "{}\n")
			linkRoot := filepath.Join(nativeHome, "projects")
			if engine == "codex" {
				linkRoot = filepath.Join(nativeHome, "sessions")
				writeFile(t, filepath.Join(linkRoot, ".hidden", "ignored.jsonl"), "{}\n")
				writeFile(t, filepath.Join(linkRoot, "2026", "11", "a", ".ignored.jsonl"), "{}\n")
			}
			if err := os.Symlink(external, filepath.Join(linkRoot, "linked")); err != nil {
				t.Fatal(err)
			}
			sort.Strings(want)
			got, err := listFiles(context.Background(), nativeHome)
			if err != nil || !slices.Equal(got, want) {
				t.Fatalf("discovery semantics: files=%v want=%v err=%v", got, want, err)
			}
			if engine == "codex" {
				aliasHome := t.TempDir()
				if err := os.Symlink(filepath.Join(nativeHome, "sessions"), filepath.Join(aliasHome, "sessions")); err != nil {
					t.Fatal(err)
				}
				if got, err := codexFiles(context.Background(), aliasHome); err != nil || len(got) != 0 {
					t.Fatalf("symlinked sessions root was followed: files=%v err=%v", got, err)
				}
			}

			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			err = ix.scanLocked(ctx)
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("scan error=%v, want context.Canceled", err)
			}
			_, status := ix.Snapshot()
			if status.Total != 0 {
				t.Fatalf("cancelled scan still enumerated %d transcript files", status.Total)
			}
		})
	}
}

func TestReadSessionDirStopsBetweenBatches(t *testing.T) {
	dir := t.TempDir()
	const files = 2*sessionDirBatch + 32
	for i := 0; i < files; i++ {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("%04d.jsonl", i)), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	visited := 0
	err := readSessionDir(ctx, dir, func(os.DirEntry) error {
		visited++
		if visited == sessionDirBatch {
			cancel()
		}
		return nil
	})
	if !errors.Is(err, context.Canceled) || visited != sessionDirBatch {
		t.Fatalf("visited %d/%d entries, err=%v; want exactly one %d-entry batch and context.Canceled", visited, files, err, sessionDirBatch)
	}
}

func TestSessionDirRejectsFIFO(t *testing.T) {
	for _, preCancel := range []bool{false, true} {
		name := "active"
		if preCancel {
			name = "pre_cancelled"
		}
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			fifo := filepath.Join(home, "projects")
			if err := syscall.Mkfifo(fifo, 0600); err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			if preCancel {
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			}
			type result struct {
				files []string
				err   error
			}
			done := make(chan result, 1)
			go func() {
				files, err := claudeFiles(ctx, home)
				done <- result{files: files, err: err}
			}()
			select {
			case got := <-done:
				if preCancel {
					if !errors.Is(got.err, context.Canceled) || len(got.files) != 0 {
						t.Fatalf("pre-cancelled discovery: files=%v err=%v", got.files, got.err)
					}
					return
				}
				if got.err != nil || len(got.files) != 0 {
					t.Fatalf("FIFO must be skipped as an unreadable root: files=%v err=%v", got.files, got.err)
				}
				if err := readSessionDir(context.Background(), fifo, func(os.DirEntry) error { return nil }); !errors.Is(err, syscall.ENOTDIR) {
					t.Fatalf("directory-only open: %v, want ENOTDIR", err)
				}
				return
			case <-time.After(150 * time.Millisecond):
			}

			// A nonblocking writer can open only while a reader is waiting.
			// Release our own FIFO and harvest the goroutine before failing.
			writer, err := syscall.Open(fifo, syscall.O_WRONLY|syscall.O_NONBLOCK, 0)
			if err != nil {
				t.Fatalf("release waiting FIFO reader: %v", err)
			}
			if err := syscall.Close(writer); err != nil {
				t.Fatal(err)
			}
			select {
			case got := <-done:
				if preCancel && !errors.Is(got.err, context.Canceled) {
					t.Fatalf("released discovery: %v", got.err)
				}
			case <-time.After(time.Second):
				t.Fatal("FIFO reader did not finish after release")
			}
			if preCancel {
				t.Error("pre-cancelled Claude discovery blocked opening FIFO until a writer connected; old os.ReadDir rejected it with ENOTDIR")
			} else {
				t.Error("active Claude discovery blocked opening FIFO until a writer connected; old os.ReadDir rejected it with ENOTDIR")
			}
		})
	}
}
