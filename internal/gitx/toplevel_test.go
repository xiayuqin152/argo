package gitx

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func TestTopLevelDistinguishesNotARepoFromBrokenRepo(t *testing.T) {
	plain := t.TempDir()
	if _, err := TopLevel(context.Background(), plain); !errors.Is(err, ErrNotWorkTree) {
		t.Fatalf("plain dir: %v", err)
	}
	repo := t.TempDir()
	if _, err := Run(context.Background(), repo, nil, "init", "-q"); err != nil {
		t.Fatal(err)
	}
	if _, err := TopLevel(context.Background(), repo); err != nil {
		t.Fatalf("repo: %v", err)
	}
	cfg := filepath.Join(repo, ".git", "config")
	f, _ := os.OpenFile(cfg, os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString("[core\n garbage")
	f.Close()
	if _, err := TopLevel(context.Background(), repo); err == nil || errors.Is(err, ErrNotWorkTree) {
		t.Fatalf("broken repo must be a real error, got %v", err)
	}
}

func TestGitPreservesSpacesInRepositoryPaths(t *testing.T) {
	ctx := context.Background()
	base := RealPath(t.TempDir())
	spaces := [][2]string{{"", ""}, {"", " "}, {" ", " "}}
	for _, s := range spaces {
		repo := filepath.Join(base, s[0]+"repo"+s[1])
		gitDir := filepath.Join(base, s[0]+"gitdir"+s[1])
		runTestGit(t, base, "init", "-q", "--separate-git-dir", gitDir, repo)
		if s[1] != "" {
			runTestGit(t, repo, "sparse-checkout", "set", "src")
		}
		if err := os.Mkdir(filepath.Join(repo, "sub"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, s := range spaces {
		repo := filepath.Join(base, s[0]+"repo"+s[1])
		sub := filepath.Join(repo, "sub")
		gitDir := filepath.Join(base, s[0]+"gitdir"+s[1])
		if got, err := TopLevel(ctx, sub); err != nil || got != repo {
			t.Errorf("TopLevel(%q) = (%q, %v), want (%q, nil)", sub, got, err, repo)
		}
		if got := Toplevel(sub); got != repo {
			t.Errorf("Toplevel(%q) = %q, want %q", sub, got, repo)
		}
		if got, err := GitDir(sub); err != nil || got != gitDir {
			t.Errorf("GitDir(%q) = (%q, %v), want (%q, nil)", sub, got, err, gitDir)
		}
		if got := WritePaths(sub, nil); !slices.Equal(got, []string{gitDir, sub}) {
			t.Errorf("WritePaths(%q) = %q, want [%q %q]", sub, got, gitDir, sub)
		}
		var sparse []string
		if s[1] != "" {
			sparse = []string{"src"}
		}
		if got, err := SparseDirs(ctx, sub); err != nil || !slices.Equal(got, sparse) {
			t.Errorf("SparseDirs(%q) = (%q, %v), want %q", sub, got, err, sparse)
		}
	}
}

func TestGitRelativePointerFromSymlinkedRoot(t *testing.T) {
	base := RealPath(t.TempDir())
	repo, admin := filepath.Join(base, "repo"), filepath.Join(base, " metadata ")
	runTestGit(t, base, "init", "-q", "--separate-git-dir", admin, repo)
	if err := os.WriteFile(filepath.Join(repo, ".git"), []byte("gitdir: ../ metadata \n"), 0600); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(repo, alias); err != nil {
		t.Fatal(err)
	}
	if got, err := GitDir(alias); err != nil || got != admin {
		t.Fatalf("git resolved %q, %v, want %q", got, err, admin)
	}
	if got := WritePaths(alias, nil); !slices.Equal(got, []string{admin, alias}) {
		t.Fatalf("WritePaths = %q, want [%q %q]", got, admin, alias)
	}
}

func TestWithDeadlineMarksTimeouts(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Nanosecond)
	defer cancel()
	time.Sleep(time.Millisecond)
	if err := withDeadline(ctx, errors.New("signal: killed")); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v", err)
	}
	if err := withDeadline(context.Background(), errors.New("x")); errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("no deadline, no mark")
	}
}
