package gitx

import (
	"context"
	"errors"
	"os"
	"path/filepath"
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
