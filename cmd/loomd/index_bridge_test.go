package main

import (
	"context"
	"errors"
	"loom/internal/workspace/workspacetest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"loom/internal/server"
	"loom/internal/workspace"
)

func TestIndexBridgeBeforeAndAfterServerStartup(t *testing.T) {
	if isolate(t) {
		return
	}
	f := &features{}
	l := lazyIndex{f}
	root := t.TempDir()
	path := filepath.Join(root, "saved.go")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, symbolsErr := l.Symbols(ctx, "Saved", []string{root}, 10)
	_, definitionErr := l.Definition(ctx, path, nil, 1, 1, []string{root})
	_, rootsErr := f.vscodeRoots("w")
	for _, err := range []error{l.Ensure(root), l.Update(root, []string{path}), symbolsErr, definitionErr, rootsErr} {
		if !errors.Is(err, errServerStarting) {
			t.Fatalf("startup result: %v", err)
		}
	}
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	store := workspace.OpenAt(filepath.Join(t.TempDir(), "workspaces.json"))
	ws, err := workspacetest.Create(store, "test", []workspace.Root{{Path: root}})
	if err != nil {
		t.Fatal(err)
	}
	s, err := server.New("test", store, nil, nil, "/bin/false")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	f.srv.Store(s)
	if err := os.WriteFile(path, []byte("package p\nfunc Before() {}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := l.Ensure(root); err != nil {
		t.Fatal(err)
	}
	if err := s.Index().Wait(ctx, root); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("package p\nfunc Saved() {}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := l.Update(root, []string{path}); err != nil {
		t.Fatal(err)
	}
	if err := s.Index().Wait(ctx, root); err != nil {
		t.Fatal(err)
	}
	hits, err := l.Symbols(ctx, "Saved", []string{root}, 10)
	if err != nil || len(hits) != 1 || hits[0].Path != path {
		t.Fatalf("saved callback not wired: %+v %v", hits, err)
	}
	roots, err := f.vscodeRoots(ws.ID)
	if err != nil || len(roots) != 1 || roots[0].Path != root {
		t.Fatalf("window roots: %+v %v", roots, err)
	}
}
