package review

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func TestReviewGitNeverSignalsReapedProcessGroup(t *testing.T) {
	base := isolate(t)
	repo := newRepo(t, filepath.Join(base, "repo"))
	rootSHA := run(t, repo, "rev-parse", "HEAD")

	// Add a second commit and a rename so both isRootCommit and streamGitEnv
	// early-stop paths execute against real git objects.
	write(t, filepath.Join(repo, "src/big.txt"), strings.Repeat("match line in big file\n", 500))
	run(t, repo, "add", "src/big.txt")
	run(t, repo, "commit", "-qm", "add big file")
	childSHA := run(t, repo, "rev-parse", "HEAD")
	run(t, repo, "mv", "README.md", "README-renamed.md")

	origKill := killReviewGitProcessGroup
	origWait := waitReviewGitCmd
	var (
		mu       sync.Mutex
		reaped   = map[int]bool{}
		waitCnt  int
		killCnt  int
		postKill []int
	)
	killReviewGitProcessGroup = func(pid int, sig syscall.Signal) error {
		mu.Lock()
		killCnt++
		if reaped[pid] {
			postKill = append(postKill, pid)
		}
		mu.Unlock()
		return origKill(pid, sig)
	}
	waitReviewGitCmd = func(cmd *exec.Cmd) error {
		mu.Lock()
		waitCnt++
		if cmd.Process != nil {
			reaped[cmd.Process.Pid] = true
		}
		mu.Unlock()
		return origWait(cmd)
	}
	t.Cleanup(func() {
		killReviewGitProcessGroup = origKill
		waitReviewGitCmd = origWait
	})

	snapshot := func() (waits, kills int, bad []int) {
		mu.Lock()
		defer mu.Unlock()
		return waitCnt, killCnt, append([]int(nil), postKill...)
	}

	t.Run("isRootCommit-and-gitLimited-early-stop-on-already-exited-git", func(t *testing.T) {
		beforeWaits, beforeKills, _ := snapshot()
		for range 20 {
			if !isRootCommit(context.Background(), repo, rootSHA) {
				t.Fatalf("isRootCommit(%s) = false, want true", rootSHA)
			}
			if isRootCommit(context.Background(), repo, childSHA) {
				t.Fatalf("isRootCommit(%s) = true, want false", childSHA)
			}
		}
		waits, kills, bad := snapshot()
		if len(bad) != 0 {
			t.Fatalf("post-reap SIGKILL observed for pids %v", bad)
		}
		if waits < beforeWaits+40 {
			t.Fatalf("expected at least %d waits, got %d", beforeWaits+40, waits)
		}
		if hasWaitReviewChildExitNoReap && kills <= beforeKills {
			t.Fatalf("expected pre-reap killReviewGitProcessGroup calls, got %d -> %d", beforeKills, kills)
		}
	})

	t.Run("streamGit-early-stop-small-and-large-output", func(t *testing.T) {
		beforeWaits, _, _ := snapshot()
		for range 20 {
			// Small output that fits in pipe buffer so git exits into a zombie before fn returns false.
			var seen int
			if err := streamGit(context.Background(), repo, 0, func(rec []byte) bool {
				seen++
				return false
			}, "diff", "-M", "--diff-filter=R", "--name-status", "-z", "--cached"); err != nil {
				t.Fatalf("streamGit rename early-stop: %v", err)
			}
			if seen != 1 {
				t.Fatalf("rename records seen = %d, want 1", seen)
			}

			// Larger output stopping after 1 match.
			seen = 0
			if err := streamGit(context.Background(), repo, '\n', func(rec []byte) bool {
				seen++
				return false
			}, "grep", "-n", "match", "HEAD", "--", "src/big.txt"); err != nil {
				t.Fatalf("streamGit grep early-stop: %v", err)
			}
			if seen != 1 {
				t.Fatalf("grep records seen = %d, want 1", seen)
			}
		}
		// git grep with no matches still returns nil.
		if err := streamGit(context.Background(), repo, '\n', func([]byte) bool { return true },
			"grep", "-n", "definitely-not-present-needle", "HEAD"); err != nil {
			t.Fatalf("streamGit grep no-match = %v, want nil", err)
		}
		waits, _, bad := snapshot()
		if waits < beforeWaits+41 {
			t.Fatalf("expected at least %d waits, got %d", beforeWaits+41, waits)
		}
		if len(bad) != 0 {
			t.Fatalf("post-reap SIGKILL observed during streamGit early-stop: %v", bad)
		}
	})

	t.Run("external-cancel-kills-clean-filter-before-reap", func(t *testing.T) {
		filterRepo := newRepo(t, filepath.Join(base, "filter-repo"))
		write(t, filepath.Join(filterRepo, ".gitattributes"), "README.md filter=slow\n")
		write(t, filepath.Join(filterRepo, "README.md"), "modified content\n")
		fifo := filepath.Join(filterRepo, ".git", "filter-input")
		if err := syscall.Mkfifo(fifo, 0600); err != nil {
			t.Fatal(err)
		}
		run(t, filterRepo, "config", "filter.slow.clean", "cat .git/filter-input")

		for _, mode := range []string{"limited", "stream"} {
			t.Run(mode, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				errCh := make(chan error, 1)
				go func() {
					if mode == "limited" {
						_, err := gitLimited(ctx, filterRepo, 4096, "diff", "--", "README.md")
						errCh <- err
					} else {
						errCh <- streamGit(ctx, filterRepo, '\n', func([]byte) bool { return true }, "diff", "--", "README.md")
					}
				}()

				var input *os.File
				for deadline := time.Now().Add(3 * time.Second); ; time.Sleep(5 * time.Millisecond) {
					var err error
					input, err = os.OpenFile(fifo, os.O_WRONLY|syscall.O_NONBLOCK, 0)
					if err == nil {
						break
					}
					if !errors.Is(err, syscall.ENXIO) || time.Now().After(deadline) {
						t.Fatalf("waiting for git filter reader: %v", err)
					}
				}
				defer input.Close()

				cancel()
				select {
				case err := <-errCh:
					if !errors.Is(err, context.Canceled) {
						t.Fatalf("%s cancel err = %v, want context.Canceled", mode, err)
					}
				case <-time.After(3 * time.Second):
					t.Fatalf("%s did not return after cancel", mode)
				}
				if _, err := input.Write([]byte("x")); !errors.Is(err, syscall.EPIPE) {
					t.Fatalf("git clean filter still alive after %s cancel: write err = %v", mode, err)
				}
				_, _, bad := snapshot()
				if len(bad) != 0 {
					t.Fatalf("post-reap SIGKILL observed after %s cancel: %v", mode, bad)
				}
			})
		}
	})

	t.Run("pre-canceled-and-cancel-racing-fast-exit", func(t *testing.T) {
		preCtx, cancelPre := context.WithCancel(context.Background())
		cancelPre()
		beforePre, _, _ := snapshot()
		if _, err := gitLimited(preCtx, repo, 128, "cat-file", "commit", rootSHA); !errors.Is(err, context.Canceled) {
			t.Fatalf("pre-canceled gitLimited = %v, want context.Canceled", err)
		}
		if err := streamGit(preCtx, repo, '\n', func([]byte) bool { return true }, "rev-list", "HEAD"); !errors.Is(err, context.Canceled) {
			t.Fatalf("pre-canceled streamGit = %v, want context.Canceled", err)
		}
		if afterPre, _, _ := snapshot(); afterPre != beforePre {
			t.Fatalf("pre-canceled context spawned git: %d -> %d", beforePre, afterPre)
		}

		for i := range 20 {
			ctx, cancel := context.WithCancel(context.Background())
			go func(delay time.Duration) {
				time.Sleep(delay)
				cancel()
			}(time.Duration(i%5) * time.Millisecond)
			_, _ = gitLimited(ctx, repo, 128, "cat-file", "commit", rootSHA)
			cancel()

			ctx2, cancel2 := context.WithCancel(context.Background())
			go func(delay time.Duration) {
				time.Sleep(delay)
				cancel2()
			}(time.Duration(i%5) * time.Millisecond)
			_ = streamGit(ctx2, repo, '\n', func([]byte) bool { return true }, "log", "--oneline")
			cancel2()
		}
		_, _, bad := snapshot()
		if len(bad) != 0 {
			t.Fatalf("post-reap SIGKILL during cancel race: %v", bad)
		}
	})
}
