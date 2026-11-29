package server

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"loom/internal/gitx"
)

func waitGitStatusFlightCallers(t *testing.T, c *gitStatusCache, root string, want int) {
	t.Helper()
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); {
		c.mu.Lock()
		f := c.roots[root].flight
		joined := f != nil && f.callers == want
		c.mu.Unlock()
		if joined {
			return
		}
		runtime.Gosched()
	}
	t.Fatalf("flight did not reach %d callers", want)
}

func receiveGitStatusResult(t *testing.T, results <-chan gitStatusResult) gitStatusResult {
	t.Helper()
	select {
	case res := <-results:
		return res
	case <-time.After(2 * time.Second):
		t.Fatal("git status caller did not finish")
		return gitStatusResult{}
	}
}

// The only caller leaves: cancellation must reach the compute, not just get.
func TestGitStatusCacheLeaderHonoursContext(t *testing.T) {
	c := newGitStatusCache()
	root := fakeWorkTree(t)
	started, stopped := make(chan struct{}), make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan gitStatusResult, 1)
	go func() {
		done <- c.get(ctx, root, true, func(computeCtx context.Context) gitStatusResult {
			close(started)
			<-computeCtx.Done()
			close(stopped)
			return gitStatusResult{err: computeCtx.Err()}
		})
	}()
	<-started
	cancel()
	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("leader cancellation left the compute running")
	}
	if res := receiveGitStatusResult(t, done); !errors.Is(res.err, context.Canceled) {
		t.Fatalf("leader result = %+v, want context.Canceled", res)
	}
}

// Leader cancellation preserves an active waiter's result. If that waiter also
// leaves, it must cancel the compute even though the leader is still in get.
func TestGitStatusCacheLeaderCancelKeepsActiveWaiter(t *testing.T) {
	for _, cancelWaiter := range []bool{false, true} {
		name := "waiter receives result"
		if cancelWaiter {
			name = "last waiter cancels compute"
		}
		t.Run(name, func(t *testing.T) {
			c := newGitStatusCache()
			root := fakeWorkTree(t)
			started := make(chan context.Context, 1)
			release := make(chan struct{})
			leaderCtx, cancelLeader := context.WithCancel(context.Background())
			defer cancelLeader()
			leader := make(chan gitStatusResult, 1)
			go func() {
				leader <- c.get(leaderCtx, root, true, func(computeCtx context.Context) gitStatusResult {
					started <- computeCtx
					select {
					case <-release:
						return gitStatusResult{found: true, status: &repoStatus{Root: root, Branch: "shared"}}
					case <-computeCtx.Done():
						return gitStatusResult{err: computeCtx.Err()}
					}
				})
			}()
			computeCtx := <-started
			waiterCtx, stopWaiter := context.WithCancel(context.Background())
			defer stopWaiter()
			waiter := make(chan gitStatusResult, 1)
			go func() {
				waiter <- c.get(waiterCtx, root, true, func(context.Context) gitStatusResult {
					return gitStatusResult{err: errors.New("waiter started a duplicate compute")}
				})
			}()
			waitGitStatusFlightCallers(t, c, root, 2)
			cancelLeader()
			waitGitStatusFlightCallers(t, c, root, 1)
			if err := computeCtx.Err(); err != nil {
				t.Fatalf("leader cancelled the active waiter's compute: %v", err)
			}
			if cancelWaiter {
				stopWaiter()
				if res := receiveGitStatusResult(t, waiter); !errors.Is(res.err, context.Canceled) {
					t.Fatalf("waiter result = %+v, want context.Canceled", res)
				}
				if res := receiveGitStatusResult(t, leader); !errors.Is(res.err, context.Canceled) {
					t.Fatalf("orphaned compute result = %+v, want context.Canceled", res)
				}
			} else {
				close(release)
				if res := receiveGitStatusResult(t, waiter); res.err != nil || res.status == nil || res.status.Branch != "shared" {
					t.Fatalf("active waiter lost the shared read: %+v", res)
				}
				receiveGitStatusResult(t, leader)
			}
		})
	}
}

// A late caller cannot revive an orphaned flight or receive its cancellation.
// Even a compute that returns success after cancellation must not fill the cache.
func TestGitStatusCacheLateCallerRetriesOrphanedFlight(t *testing.T) {
	for _, oldSuccess := range []bool{false, true} {
		name := "old error"
		if oldSuccess {
			name = "old success"
		}
		t.Run(name, func(t *testing.T) {
			c := newGitStatusCache()
			root := fakeWorkTree(t)
			started, cancelled := make(chan struct{}), make(chan struct{})
			allowReturn := make(chan struct{})
			release := sync.OnceFunc(func() { close(allowReturn) })
			defer release()
			var calls atomic.Int32
			compute := func(computeCtx context.Context) gitStatusResult {
				if calls.Add(1) == 1 {
					close(started)
					<-computeCtx.Done()
					close(cancelled)
					<-allowReturn
					if !oldSuccess {
						return gitStatusResult{err: computeCtx.Err()}
					}
					return gitStatusResult{found: true, status: &repoStatus{Root: root, Branch: "old"}}
				}
				return gitStatusResult{found: true, status: &repoStatus{Root: root, Branch: "new"}}
			}
			leaderCtx, cancelLeader := context.WithCancel(context.Background())
			defer cancelLeader()
			leader := make(chan gitStatusResult, 1)
			go func() { leader <- c.get(leaderCtx, root, true, compute) }()
			<-started
			cancelLeader()
			select {
			case <-cancelled:
			case <-time.After(2 * time.Second):
				t.Fatal("orphaned compute was not cancelled")
			}
			lateCtx, cancelLate := context.WithCancel(context.Background())
			defer cancelLate()
			late := make(chan gitStatusResult, 1)
			go func() { late <- c.get(lateCtx, root, true, compute) }()
			select {
			case res := <-late:
				t.Fatalf("late caller finished before the old compute exited: %+v", res)
			case <-time.After(20 * time.Millisecond):
			}
			waitGitStatusFlightCallers(t, c, root, 0)
			release()
			if res := receiveGitStatusResult(t, late); res.err != nil || res.status == nil || res.status.Branch != "new" {
				t.Fatalf("late caller = %+v, want a fresh read", res)
			}
			receiveGitStatusResult(t, leader)
			if got := calls.Load(); got != 2 {
				t.Fatalf("compute calls = %d, want one cancelled read and one fresh read", got)
			}
		})
	}
}

// Exercise ReadStatusLimit's real CommandContext/Wait path. The status command
// is replaced by a 30-second process, while rev-parse still runs real git.
func TestGitStatusCacheLeaderCancelsGitProcess(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell executable")
	}
	if isolate(t) {
		return
	}
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	sleep, err := exec.LookPath("sleep")
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	gitIn(t, root, "init", "-q")
	bin := t.TempDir()
	started := filepath.Join(bin, "status-started")
	script := "#!/bin/sh\ncase \" $* \" in\n*\" status \"*)\n  : > \"$LOOM_TEST_GIT_STATUS_STARTED\"\n  exec \"$LOOM_TEST_GIT_STATUS_SLEEP\" 30\n  ;;\n*) exec \"$LOOM_TEST_GIT_STATUS_REAL\" \"$@\" ;;\nesac\n"
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LOOM_TEST_GIT_STATUS_STARTED", started)
	t.Setenv("LOOM_TEST_GIT_STATUS_SLEEP", sleep)
	t.Setenv("LOOM_TEST_GIT_STATUS_REAL", realGit)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stopped := make(chan struct{})
	done := make(chan gitStatusResult, 1)
	c := newGitStatusCache()
	go func() {
		done <- c.get(ctx, root, true, func(computeCtx context.Context) gitStatusResult {
			_, _, err := gitx.ReadStatusLimit(computeCtx, root, gitx.StatusLimit)
			close(stopped)
			return gitStatusResult{err: err}
		})
	}()
	for deadline := time.Now().Add(2 * time.Second); ; {
		if _, err := os.Stat(started); err == nil {
			break
		} else if !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		if time.Now().After(deadline) {
			t.Fatal("git status process did not start")
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("cancelled caller returned without stopping the git status process")
	}
	res := receiveGitStatusResult(t, done)
	var exit *exec.ExitError
	if !errors.As(res.err, &exit) {
		t.Fatalf("status process was not stopped with an exit error: %+v", res)
	}
}
