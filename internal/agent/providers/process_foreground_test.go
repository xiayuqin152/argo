//go:build linux || darwin

package providers

import (
	"io"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/creack/pty"

	"loom/internal/procid"
)

// TestForegroundProcessesSeesPTYJobAndCwd starts a real shell on a PTY, runs
// a foreground job after changing directory, and verifies that the observable
// foreground group and cwd come from the kernel (not from prompt text).
func TestForegroundProcessesSeesPTYJobAndCwd(t *testing.T) {
	t.Parallel()
	cmd := exec.Command("/bin/sh")
	ptmx, err := pty.StartWithSize(cmd, &pty.Winsize{Cols: 80, Rows: 24})
	if err != nil {
		t.Fatal(err)
	}
	shell := cmd.Process.Pid
	sleepGroup := 0
	t.Cleanup(func() {
		if sleepGroup > 0 {
			_ = syscall.Kill(-sleepGroup, syscall.SIGKILL)
		}
		_ = syscall.Kill(-shell, syscall.SIGKILL)
		_ = ptmx.Close()
		_ = cmd.Wait()
	})
	go io.Copy(io.Discard, ptmx)
	time.Sleep(300 * time.Millisecond)

	dir := t.TempDir()
	quoted := "'" + strings.ReplaceAll(dir, "'", `'\''`) + "'"
	if _, err := ptmx.Write([]byte("cd " + quoted + " && sleep 30\n")); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(8 * time.Second)
	for {
		procs := ForegroundProcesses(shell)
		for _, p := range procs {
			name := filepath.Base(p.Name)
			if name == "" && len(p.Argv) > 0 {
				name = filepath.Base(p.Argv[0])
			}
			if name == "sleep" {
				sleepGroup = p.PID
				goto found
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("sleep job not in foreground: %+v", procs)
		}
		time.Sleep(100 * time.Millisecond)
	}
found:
	want, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(5 * time.Second)
	for {
		if got := procid.Cwd(shell); got == want {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("shell cwd after cd = %q, want %q", procid.Cwd(shell), want)
		}
		time.Sleep(100 * time.Millisecond)
	}
}
