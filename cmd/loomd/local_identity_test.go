package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"loom/internal/procid"
)

// A non-loomd executable that forges argv `.../loomd serve` must never be
// accepted or signalled. The positive case is the real built loomd in
// TestLocalDaemonLifecycle.
func TestIsServeRejectsForgedArgvOnForeignExecutable(t *testing.T) {
	t.Parallel()
	yes, err := exec.LookPath("yes")
	if err != nil {
		t.Skip("yes is not available")
	}
	dir := t.TempDir()
	port := freePortAvoiding(t, 0)
	cmd := exec.Command(yes)
	cmd.Args = []string{filepath.Join(dir, "argo"), "serve", "--local", "--port", strconv.Itoa(port)}
	devnull, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer devnull.Close()
	cmd.Stdout, cmd.Stderr = devnull, devnull
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pid := cmd.Process.Pid
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	time.Sleep(100 * time.Millisecond)
	if execPath := procid.Executable(pid); filepath.Base(execPath) == "argo" {
		t.Fatalf("test fixture unexpectedly has an argo kernel executable: %q", execPath)
	}
	if isServe(pid) {
		t.Fatal("isServe accepted a forged argo argv on a foreign executable")
	}
	s := localStatus{
		Schema: 1, PID: pid, Start: procid.Start(pid), Exec: procid.Executable(pid),
		Port: port, Bound: fmt.Sprintf("127.0.0.1:%d", port), Mode: "local",
	}
	if err := stopLocal(s); err == nil {
		t.Fatal("stopLocal accepted a foreign executable with forged argv")
	}
	if err := syscall.Kill(pid, 0); err != nil {
		t.Fatalf("stopLocal signalled the foreign process: %v", err)
	}
}

func TestStopRefusesUnverifiedLocalStatus(t *testing.T) {
	t.Parallel()
	e := newE2E(t)
	e.token = strings.TrimSpace(mustLocalLoomd(t, e, "token"))
	statusPath := filepath.Join(e.base, "state", "loom", "serve-local.json")
	fake := fmt.Sprintf(`{"schema":1,"pid":%d,"start":%q,"port":%d,"bound":%q,"mode":"local"}`,
		os.Getpid(), procid.Start(os.Getpid()), e.port(), fmt.Sprintf("127.0.0.1:%d", e.port()))
	if err := os.WriteFile(statusPath, []byte(fake), 0600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Remove(statusPath) })
	out, err := e.loomd("stop")
	if err == nil {
		t.Fatalf("stop accepted a status whose argv is not argo serve: %s", out)
	}
	if !strings.Contains(out, "拒绝停止") && !strings.Contains(out, "身份") {
		t.Fatalf("stop error was not explicit: %s", out)
	}
	if err := syscall.Kill(os.Getpid(), 0); err != nil {
		t.Fatalf("stop signalled the unverified process: %v", err)
	}
}
