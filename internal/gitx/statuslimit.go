package gitx

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"strings"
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
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	top, err := TopLevel(ctx, dir)
	if err != nil {
		return Status{}, false, err
	}
	args := []string{"--no-optional-locks", "-c", "core.quotePath=false", "status", "--porcelain=v2", "-z", "--branch", "--untracked-files=all"}
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = top
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_OPTIONAL_LOCKS=0", "LC_ALL=C")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return Status{}, false, err
	}
	if err := cmd.Start(); err != nil {
		return Status{}, false, err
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
		cancel() // stop git; its exit status no longer matters
		io.Copy(io.Discard, stdout)
		cmd.Wait()
	} else if err := cmd.Wait(); err != nil {
		return Status{}, false, &Error{Args: args[3:], Err: withDeadline(ctx, err), Stderr: strings.TrimSpace(stderr.String())}
	}
	return ParseStatus(top, []byte(strings.Join(kept, "\x00"))), truncated, nil
}
