package server

import (
	"os"
	"path/filepath"
	"testing"
)

func TestTerminalSetupCacheStopsAtCheckoutBoundaries(t *testing.T) {
	root := t.TempDir()
	nested := filepath.Join(root, "nested")
	child := filepath.Join(root, "src", "pkg")
	for _, dir := range []string{child, filepath.Join(nested, ".git")} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(nested, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0600); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(root, "alias")
	if err := os.Symlink(nested, alias); err != nil {
		t.Fatal(err)
	}
	cache := newSetupSummaryCache()
	parent := &worktreeSetupSummary{Worktree: root, State: "succeeded", Port: 20000}
	cache.byDir[root] = parent
	if got := cache.forCwd(child); got != parent {
		t.Fatalf("lost shared worktree: %+v", got)
	}
	for _, dir := range []string{nested, alias, filepath.Join(root, "gone")} {
		if got := cache.forCwd(dir); got != nil {
			t.Errorf("%s inherited the parent setup: %+v", dir, got)
		}
	}
}

func TestTerminalSetupCacheResolvesRelativeDirectories(t *testing.T) {
	root := t.TempDir()
	inner := filepath.Join(root, "inner")
	if err := os.MkdirAll(filepath.Join(inner, ".git"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "sibling"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Chdir(inner)
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	parent, nested := &worktreeSetupSummary{Port: 20000}, &worktreeSetupSummary{Port: 20010}
	cache := newSetupSummaryCache()
	cache.byDir[cwd] = nested
	cache.byDir[filepath.Dir(cwd)] = parent
	for _, tt := range []struct {
		path string
		want *worktreeSetupSummary
	}{
		{"", nil}, {".", nested}, {"..", parent}, {"../sibling", parent},
		{" ", nil}, {"../inner", nested}, {"", nil},
	} {
		if got := cache.forCwd(tt.path); got != tt.want {
			t.Errorf("%q: got %+v, want %+v", tt.path, got, tt.want)
		}
	}
}
