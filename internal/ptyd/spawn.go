package ptyd

import (
	"os"
	"os/exec"
	"syscall"
)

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
	cmd.Stdin, cmd.Stdout, cmd.Stderr = devnull, logFile, logFile
	if home, err := os.UserHomeDir(); err == nil {
		cmd.Dir = home
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	// Reap it if it exits while this process lives; once this process
	// exits, init adopts it.
	go cmd.Wait()
	return nil
}
