package worktreesetup

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestA2Gen(t *testing.T) {
	out := os.Getenv("A2GEN_OUT")
	if out == "" {
		t.Skip("A2GEN_OUT unset")
	}
	base := t.TempDir()
	t.Setenv("XDG_STATE_HOME", base)
	if err := SetPortBase(21000); err != nil {
		t.Fatal(err)
	}
	if err := withLock(func(f *file) error {
		f.Repos["/work/repo-a"] = Config{Copy: []string{".env"}, Init: "make deps", TimeoutSeconds: 60}
		code := 0
		done := time.Date(2026, 11, 4, 10, 1, 0, 0, time.UTC)
		f.Allocations["/work/repo-a-wt"] = Allocation{Repo: "/work/repo-a", Port: 21000, State: StateSucceeded, Command: "make deps", ExitCode: &code, Started: time.Date(2026, 11, 4, 10, 0, 0, 0, time.UTC), Finished: &done}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(base, "loom", "worktree-setup.json"))
	if err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(out, "state", "worktree-setup.json")
	os.MkdirAll(filepath.Dir(dst), 0700)
	if err := os.WriteFile(dst, b, 0600); err != nil {
		t.Fatal(err)
	}
}
