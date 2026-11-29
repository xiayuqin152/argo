package vscode

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"loom/internal/index"
)

type savedIndex struct {
	*index.Manager
	mu    sync.Mutex
	paths []string
}

func (s *savedIndex) Update(root string, paths []string) error {
	s.mu.Lock()
	s.paths = append(s.paths, paths...)
	s.mu.Unlock()
	return s.Manager.Update(root, paths)
}

func TestBridgeSavedUpdatesIndexAndRejectsUnboundPaths(t *testing.T) {
	f := newBridgeFixture(t)
	m, err := index.NewManager(index.Options{CacheDir: t.TempDir(), Workers: 2})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })
	idx := &savedIndex{Manager: m}
	f.ts.m.opts.Index = idx
	path := filepath.Join(f.a, "saved.go")
	if err := os.WriteFile(path, []byte("package p\nfunc BeforeSave() {}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	ext := dialExt(t, f.l, f.scopeAB, f.a, f.b, f.other)
	barrier := func() {
		t.Helper()
		ext.send(map[string]any{"id": 1, "type": "symbols", "q": "Saved"})
		if reply := ext.read(); reply["error"] != nil {
			t.Fatalf("bridge: %v", reply)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := m.Wait(ctx, f.a, f.b); err != nil {
			t.Fatal(err)
		}
	}
	barrier()
	if err := os.WriteFile(path, []byte("package p\nfunc SavedViaBridge() {}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	ext.send(map[string]any{"type": "saved", "path": path})
	outside := filepath.Join(f.other, "outside.go")
	if err := os.WriteFile(outside, []byte("package p"), 0600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(f.a, "escape.go")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{outside, link, "relative.go", filepath.Join(f.a, "missing.go")} {
		ext.send(map[string]any{"type": "saved", "path": bad})
	}
	barrier()
	idx.mu.Lock()
	paths := append([]string(nil), idx.paths...)
	idx.mu.Unlock()
	if len(paths) != 1 || paths[0] != path {
		t.Fatalf("saved accepted unbound or symlink-escaping paths: %v", paths)
	}
	hits, err := m.Symbols(context.Background(), "SavedViaBridge", []string{f.a}, 10)
	if err != nil || len(hits) != 1 || hits[0].Path != path {
		t.Fatalf("saved notification did not update symbols: %+v %v", hits, err)
	}
	stray := dialExt(t, f.l, "", f.other+"-not-bound")
	stray.send(map[string]any{"type": "saved", "path": path})
	stray.send(map[string]any{"id": 2, "type": "symbols", "q": "x"})
	_ = stray.read()
	idx.mu.Lock()
	defer idx.mu.Unlock()
	if len(idx.paths) != 1 {
		t.Fatal("an unbound window updated the index")
	}
}
