//go:build darwin

package ports

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"loom/internal/procid"
)

const (
	lsofTimeout  = 2 * time.Second
	maxLsofBytes = 512 << 10
	lsofChunk    = 64
)

// scanPlatform uses the same bounded lsof invocation as procid: the pid list
// is already a set of same-user candidates from terminal process trees, and
// only TCP LISTEN rows are parsed.
func scanPlatform(candidates []int) (map[int][]Listen, error) {
	lsof := lsofPath()
	if lsof == "" {
		return nil, fmt.Errorf("端口扫描失败：找不到 lsof")
	}
	var pids []int
	for _, pid := range candidates {
		if uid, ok := procid.UID(pid); ok && int(uid) == os.Getuid() {
			pids = append(pids, pid)
		}
	}
	out := map[int][]Listen{}
	if len(pids) == 0 {
		return out, nil
	}
	var errs []error
	for start := 0; start < len(pids); start += lsofChunk {
		end := start + lsofChunk
		if end > len(pids) {
			end = len(pids)
		}
		ids := make([]string, end-start)
		for i, pid := range pids[start:end] {
			ids[i] = strconv.Itoa(pid)
		}
		if err := readLsof(lsof, []string{"-p", strings.Join(ids, ",")}, out); err != nil {
			errs = append(errs, err)
		}
	}
	if len(out) == 0 && len(errs) > 0 {
		return nil, fmt.Errorf("端口扫描失败：%v", errors.Join(errs...))
	}
	return out, nil
}

// scanAll lists every TCP listener of this user (lsof -u), for the
// 「不属于任何终端」 line: macOS has no systemd scopes.
func scanAll(procid.TreeSnapshot) (map[int][]Listen, error) {
	lsof := lsofPath()
	if lsof == "" {
		return nil, fmt.Errorf("端口扫描失败：找不到 lsof")
	}
	out := map[int][]Listen{}
	if err := readLsof(lsof, []string{"-u", strconv.Itoa(os.Getuid())}, out); err != nil {
		return nil, fmt.Errorf("端口扫描失败：%w", err)
	}
	return out, nil
}

func lsofPath() string {
	if info, err := os.Stat("/usr/sbin/lsof"); err == nil && !info.IsDir() {
		return "/usr/sbin/lsof"
	}
	path, _ := exec.LookPath("lsof")
	return path
}

// readLsof parses lsof's -Fpcn output: p<pid>, c<command>, f<fd>, n<name>.
// -a ANDs the pid and TCP selections; without it lsof ORs them.
func readLsof(lsof string, selector []string, out map[int][]Listen) error {
	ctx, cancel := context.WithTimeout(context.Background(), lsofTimeout)
	defer cancel()
	args := append(append([]string{"-nP", "-a"}, selector...), "-iTCP", "-sTCP:LISTEN", "-Fpcn")
	cmd := exec.CommandContext(ctx, lsof, args...)
	cmd.WaitDelay = time.Second
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	b, readErr := io.ReadAll(io.LimitReader(stdout, maxLsofBytes+1))
	if len(b) > maxLsofBytes {
		cancel()
		_ = cmd.Wait()
		return fmt.Errorf("lsof 输出超过限制")
	}
	waitErr := cmd.Wait()
	if readErr != nil {
		return readErr
	}
	pid := 0
	parsed := 0
	seen := map[int]map[string]bool{}
	for _, line := range strings.Split(string(b), "\n") {
		if len(line) < 2 {
			continue
		}
		switch line[0] {
		case 'p':
			n, err := strconv.Atoi(line[1:])
			if err == nil {
				pid = n
			}
		case 'n':
			if pid <= 0 {
				continue
			}
			port, address, loopback, ok := parseLsofName(line[1:])
			if !ok {
				continue
			}
			key := address + ":" + strconv.Itoa(port)
			if seen[pid] == nil {
				seen[pid] = map[string]bool{}
			}
			if seen[pid][key] {
				continue
			}
			seen[pid][key] = true
			out[pid] = append(out[pid], Listen{Port: port, Address: address, Loopback: loopback})
			parsed++
		}
	}
	if parsed == 0 && waitErr != nil {
		// lsof exits 1 with empty stdout when no selected process has a TCP
		// LISTEN socket (or every pid disappeared between the tree walk and the
		// call). Preserve timeouts, non-empty unparseable output, and non-1 errors.
		var exit *exec.ExitError
		if ctx.Err() == nil && len(b) == 0 && errors.As(waitErr, &exit) && exit.ExitCode() == 1 {
			return nil
		}
		return waitErr
	}
	return nil
}

// parseLsofName turns "*:8080", "127.0.0.1:8080" or "[::1]:8080" into an
// address and loopback flag (lsof_name.go, tested on every platform).
