package ptyd

import (
	"os"
	"os/exec"
	"strings"
	"syscall"

	"loom/internal/userscope"
)

var spawnLeaveTermScope = userscope.LeaveTerminalScope

// stripLoomCallerEnv removes outer Argo task/run/terminal caller identity
// variables so a daemon-spawned `argo ptyd` does not forward stale launcher
// claims to `cli.operator` when `serve` inherited an outer terminal environment.
func stripLoomCallerEnv(env []string) []string {
	kept := make([]string, 0, len(env))
	for _, e := range env {
		key, _, _ := strings.Cut(e, "=")
		switch key {
		case "LOOM_RUN_ID", "LOOM_TERMINAL_ID", "LOOM_TASK_ID":
			continue
		}
		kept = append(kept, e)
	}
	return kept
}

// SpawnDaemon starts `<exe> ptyd` detached in its own session, with output
// appended to logPath, and does not wait for it.
func SpawnDaemon(exe, logPath string) error {
	logFile, err := os.OpenFile(logPath, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0600)
	if err != nil {
		return err
	}
	defer logFile.Close()
	devnull, err := os.Open(os.DevNull)
	if err != nil {
		return err
	}
	defer devnull.Close()
	cmd := exec.Command(exe, "ptyd")
	cmd.Env = stripLoomCallerEnv(os.Environ())
	cmd.Stdin, cmd.Stdout, cmd.Stderr = devnull, logFile, logFile
	if home, err := os.UserHomeDir(); err == nil {
		cmd.Dir = home
	}
	spawnLeaveTermScope(cmd, "ptyd")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	// Reap it if it exits while this process lives; once this process
	// exits, init adopts it.
	go cmd.Wait()
	return nil
}
