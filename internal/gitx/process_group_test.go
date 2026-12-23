package gitx

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func waitPIDFile(t *testing.T, path string) int {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		b, err := os.ReadFile(path)
		if err == nil {
			if pid, perr := strconv.Atoi(strings.TrimSpace(string(b))); perr == nil && pid > 1 {
				return pid
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for child pid file %s", path)
	return 0
}

func assertProcessGone(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		err := syscall.Kill(pid, 0)
		if err == syscall.ESRCH {
			return
		}
		// A reaped-by-init or zombie child is also dead; check /proc/<pid>/stat on Linux.
		if b, rerr := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid)); rerr == nil {
			if i := strings.LastIndexByte(string(b), ')'); i >= 0 && i+2 < len(b) && b[i+2] == 'Z' {
				return
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	_ = syscall.Kill(pid, syscall.SIGKILL)
	t.Fatalf("orphaned child process %d survived git cancellation", pid)
}

func TestRunEnvCancelsChildProcessGroup(t *testing.T) {
	repo := t.TempDir()
	initCmd := exec.Command("git", "init", repo)
	if out, err := initCmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}

	pidFile := filepath.Join(t.TempDir(), "child.pid")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() {
		script := fmt.Sprintf("!sh -c 'sleep 60 & echo $! > %q; wait'", pidFile)
		_, err := RunEnv(ctx, repo, nil, nil, "-c", "alias.hang="+script, "hang")
		done <- err
	}()

	childPID := waitPIDFile(t, pidFile)
	t.Cleanup(func() { _ = syscall.Kill(childPID, syscall.SIGKILL) })
	if err := syscall.Kill(childPID, 0); err != nil {
		t.Fatalf("expected grandchild pid %d to be alive before cancel: %v", childPID, err)
	}

	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected error after cancelling RunEnv")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("RunEnv did not return promptly after cancellation")
	}

	assertProcessGone(t, childPID)
}

func TestReadStatusLimitCancelsChildProcessGroup(t *testing.T) {
	repo := t.TempDir()
	initCmd := exec.Command("git", "init", repo)
	if out, err := initCmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}

	t.Run("context cancel kills process group", func(t *testing.T) {
		binDir := t.TempDir()
		pidFile := filepath.Join(t.TempDir(), "status-cancel.pid")
		fakeGit := filepath.Join(binDir, "git")
		script := fmt.Sprintf("#!/bin/sh\nsleep 60 &\necho $! > %q\nwait\n", pidFile)
		if err := os.WriteFile(fakeGit, []byte(script), 0700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		done := make(chan error, 1)
		go func() {
			_, _, err := ReadStatusLimit(ctx, repo, 10)
			done <- err
		}()

		childPID := waitPIDFile(t, pidFile)
		t.Cleanup(func() { _ = syscall.Kill(childPID, syscall.SIGKILL) })

		cancel()
		select {
		case err := <-done:
			if err == nil {
				t.Fatal("expected error after cancelling ReadStatusLimit")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("ReadStatusLimit did not return promptly after cancellation")
		}
		assertProcessGone(t, childPID)
	})

	t.Run("truncation kills process group", func(t *testing.T) {
		binDir := t.TempDir()
		pidFile := filepath.Join(t.TempDir(), "status-trunc.pid")
		fakeGit := filepath.Join(binDir, "git")
		// Emit 2 untracked entries (exceeding limit=1) after spawning a long-lived child.
		script := fmt.Sprintf("#!/bin/sh\nsleep 60 &\necho $! > %q\nprintf '# branch.head main\\0? a\\0? b\\0'\nwait\n", pidFile)
		if err := os.WriteFile(fakeGit, []byte(script), 0700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))

		st, truncated, err := ReadStatusLimit(context.Background(), repo, 1)
		if err != nil {
			t.Fatalf("ReadStatusLimit truncated: %v", err)
		}
		if !truncated || len(st.Files) != 1 {
			t.Fatalf("got truncated=%v files=%d, want true/1", truncated, len(st.Files))
		}
		childPID := waitPIDFile(t, pidFile)
		t.Cleanup(func() { _ = syscall.Kill(childPID, syscall.SIGKILL) })
		assertProcessGone(t, childPID)
	})
}
