package main

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"loom/internal/agent/providers"
	"loom/internal/worktrees"
)

// BG2-02: every loomd process gives task worktree removal its terminal
// source, and a terminal counts when it started or now is inside the
// checkout, however either path is spelled.
func TestTaskWorktreeRemovalSeesTerminalsInTheCheckout(t *testing.T) {
	if providers.TerminalsIn == nil {
		t.Fatal("providers.TerminalsIn is not wired")
	}
	base := t.TempDir()
	wt := filepath.Join(base, "real", "wt")
	os.MkdirAll(filepath.Join(wt, "sub"), 0700)
	link := filepath.Join(base, "link")
	if err := os.Symlink(filepath.Join(base, "real"), link); err != nil {
		t.Fatal(err)
	}
	list := []worktrees.Terminal{
		{ID: "t1", Title: "started inside", Alive: true, CWD: filepath.Join(wt, "sub")},
		{ID: "t2", Alive: true, CWD: "/elsewhere", CwdNow: filepath.Join(link, "wt")}, // moved in, through the link
		{ID: "t3", Title: "ended", Alive: false, CWD: wt},
		{ID: "t4", Title: "sibling", Alive: true, CWD: wt + "-2"},
	}
	got := terminalsUnder(list, filepath.Join(link, "wt"))
	if !slices.Equal(got, []string{"started inside", "t2"}) {
		t.Fatalf("terminals: %v", got)
	}
}
