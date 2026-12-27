package providers

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"time"
)

// Tasks and pings feed a prompt on stdin and parse native events on stdout.
// Keep all three worker streams away from login scripts, restoring them for
// the entire alias expansion. Only a task has a home handshake and runner log.
func headlessAliasCommand(argv []string, dir, homeKey string) []string {
	script := shellWorkingDir(argv[0], dir)
	save := `exec "$@" 6<&0 7>&1 8>&2 </dev/null >/dev/null 2>&1`
	restore := " <&6 >&7 2>&8 6<&- 7>&- 8>&-"
	if homeKey != "" {
		// startTaskAlias supplies fds 3, 4 and 5. A non-login sh observes
		// only exported values. Redirect in the login shell because Bash
		// can mark inherited descriptors close-on-exec.
		save += " 2>&5 5>&-"
		script += `/bin/sh -c 'printf "%s\000" "${HOME-}" "${` + homeKey + `-}" && read -r reply && [ "$reply" = ok ]' >&3 <&4 || exit 1` + "\n"
		restore += " 3>&- 4<&-"
	}
	script += shellCommandGroup(argv[0], argv[2]) + restore
	return []string{"/bin/sh", "-c", save, "sh", argv[0], argv[1], script}
}

// Wait for the same shell that will expand the alias, even if a declaration
// pins its home. A stop or checkout change during login must still win.
func startTaskAlias(ctx context.Context, cmd *exec.Cmd, t *TaskMeta, launch func([]string) error) error {
	receive, send, err := os.Pipe()
	if err != nil {
		return err
	}
	defer receive.Close()
	wait, proceed, err := os.Pipe()
	if err != nil {
		send.Close()
		return err
	}
	defer proceed.Close()
	cmd.ExtraFiles = []*os.File{send, wait, os.Stderr}
	err = withTaskLock(t.ID, func() error { return launch(nil) })
	send.Close()
	wait.Close()
	if err != nil || cmd.Process == nil {
		return err
	}

	env, err := readTaskAliasHome(ctx, receive, t.ID, usageHomeEnv(t.Engine))
	if err != nil {
		return err
	}
	// Publish the actual home and recheck cancellation and session ownership
	// under the global lock order (.queue.lock -> <id>/meta.lock when checking
	// session ownership) before allowing the same shell to expand the alias.
	commit := func() error {
		return withTaskLock(t.ID, func() error {
			if err := launch(env); err != nil || t.Status != TaskRunning {
				return err
			}
			_, err := proceed.WriteString("ok\n")
			return err
		})
	}
	if t.SessionID != "" {
		return withQueueLock(commit)
	}
	return commit()
}

// Slow rc files must not delay a stop or a lost runner. Only re-read task
// state when login takes longer than the normal worker polling interval.
func readTaskAliasHome(ctx context.Context, receive *os.File, id, key string) ([]string, error) {
	reader := bufio.NewReader(io.LimitReader(receive, int64(aliasOutput)))
	deadline := time.Now().Add(StartTimeout)
	env := []string{"HOME=", key + "="}
	for i := 0; i < len(env); {
		if err := receive.SetReadDeadline(time.Now().Add(100 * time.Millisecond)); err != nil {
			return nil, err
		}
		entry, err := reader.ReadString(0)
		if err == nil {
			env[i] += entry[:len(entry)-1]
			i++
			continue
		}
		if !errors.Is(err, os.ErrDeadlineExceeded) || time.Now().After(deadline) {
			return nil, fmt.Errorf("cannot read login shell home before launching task: %w", err)
		}
		env[i] += entry
		cur, err := ReadTask(id)
		if err != nil || cur.Ended() || cur.StopRequested || ctx.Err() != nil {
			return nil, err
		}
	}
	return env, nil
}
