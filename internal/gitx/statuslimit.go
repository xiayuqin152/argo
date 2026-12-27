package gitx

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// StatusLimit is the most changed paths one work tree reports (Orca's
// status-read uses the same bound).
const StatusLimit = 1000

// ReadStatusLimit is ReadStatus that keeps at most limit changed paths:
// git's output is read as a stream and git is stopped once limit+1 entries
// arrived, so a work tree with a huge untracked directory costs no more than
// the limit. truncated reports that entries were dropped. Paths are never
// quoted (core.quotePath=false) and git takes no optional locks.
func ReadStatusLimit(ctx context.Context, dir string, limit int) (st Status, truncated bool, err error) {
	st, _, truncated, err = readStatusLimit(ctx, dir, limit)
	return st, truncated, err
}

func readStatusLimit(ctx context.Context, dir string, limit int) (st Status, top string, truncated bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmdCtx, cmdCancel := context.WithCancel(ctx)
	defer cmdCancel()
	args := []string{"--no-optional-locks", "-c", "core.quotePath=false", "status", "--porcelain=v2", "-z", "--branch", "--untracked-files=all"}
	cmd := exec.CommandContext(cmdCtx, "git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_OPTIONAL_LOCKS=0", "LC_ALL=C")
	configureProcessGroup(cmd)
	cmd.WaitDelay = time.Second
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return Status{}, "", false, err
	}
	if err := cmd.Start(); err != nil {
		return Status{}, "", false, &Error{Args: args[3:], Dir: dir, Err: withDeadline(ctx, err)}
	}
	var kept []string
	entries, skipOrig := 0, false
	r := bufio.NewReader(stdout)
	for {
		rec, readErr := r.ReadString(0)
		rec = strings.TrimSuffix(rec, "\x00")
		if rec != "" {
			switch {
			case skipOrig: // the original path of a rename
				skipOrig = false
			case rec[0] == '#':
			default:
				entries++
				skipOrig = rec[0] == '2'
			}
			if entries > limit {
				truncated = true
				break
			}
			kept = append(kept, rec)
		}
		if readErr != nil {
			break
		}
	}
	if truncated {
		cmdCancel() // stop git; its exit status no longer matters
		io.Copy(io.Discard, stdout)
		cmd.Wait()
	} else if err := cmd.Wait(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if strings.Contains(msg, "not a git repository") || strings.Contains(msg, "must be run in a work tree") {
			return Status{}, "", false, ErrNotWorkTree
		}
		return Status{}, "", false, &Error{Args: args[3:], Dir: dir, Err: withDeadline(ctx, err), Stderr: msg}
	}
	if os.Getenv("GIT_DIR") == "" && os.Getenv("GIT_WORK_TREE") == "" && os.Getenv("GIT_COMMON_DIR") == "" &&
		os.Getenv("GIT_CONFIG_PARAMETERS") == "" && os.Getenv("GIT_CONFIG_COUNT") == "" {
		if abs, absErr := filepath.Abs(dir); absErr == nil {
			top = WorkTreeOf(RealPath(abs))
		}
	}
	if top == "" {
		top, err = TopLevel(ctx, dir)
		if err != nil {
			return Status{}, "", false, err
		}
	}
	return parseStatusRecords(top, kept), top, truncated, nil
}
