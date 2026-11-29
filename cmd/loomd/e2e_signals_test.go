package main

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// Programs started in a terminal get the default SIGINT/SIGHUP/SIGPIPE, not
// the daemons' "ignored": Ctrl-C ends them, a closed pipe is silent, and
// closing the terminal ends its background jobs (audit #1).
func TestTerminalChildrenKeepDefaultSignals(t *testing.T) {
	t.Parallel()
	e := newE2E(t)
	e.startDaemon()
	out, err := e.loomd("token")
	if err != nil {
		t.Fatal(err)
	}
	e.token = strings.TrimSpace(out)
	proj := filepath.Join(e.base, "home", "proj")
	os.MkdirAll(proj, 0755)
	var ws struct {
		ID string `json:"id"`
	}
	if c := e.project("sig", []string{proj}, &ws); c != http.StatusOK {
		t.Fatalf("workspace: %d", c)
	}
	var tm term
	if c := e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": ws.ID, "cwd": proj, "command": []string{"/bin/bash", "--norc", "--noprofile", "-i"}}, &tm); c != http.StatusOK {
		t.Fatalf("terminal: %d", c)
	}
	conn := e.attach(tm.ID)
	defer conn.CloseNow()
	send := func(b string) {
		if err := conn.Write(context.Background(), websocket.MessageBinary, []byte(b)); err != nil {
			t.Fatal(err)
		}
	}

	// The prompt is assembled by the shell, so the echoed command line does
	// not contain the text we wait for. SIGINT goes straight to the
	// foreground command after it publishes its pid: a Ctrl-C byte sent as
	// soon as the command prints can still reach the shell's old foreground
	// process group (the job-control handoff races it), and then both the
	// shell and the sleep keep waiting forever. The disposition under test is
	// the child's default SIGINT, which this checks without that race.
	send("PS1='re''ady> '\n")
	screenUntil(t, conn, "ready> ")
	send("sh -c 'echo $$ > sigint.pid; exec sleep 600'\n")
	pidPath := filepath.Join(proj, "sigint.pid")
	var sigintPID int
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		b, err := os.ReadFile(pidPath)
		if err == nil {
			sigintPID, _ = strconv.Atoi(strings.TrimSpace(string(b)))
			if sigintPID > 0 {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("sigint.pid: %v", err)
		}
	}
	if err := syscall.Kill(sigintPID, syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	screenUntil(t, conn, "ready> ")
	send("echo ended-$?\n")
	screenUntil(t, conn, "ended-130\r\n")

	// Markers are computed so the echoed input line never matches them.
	send("seq 1 200000 | head -1; yes | head -1; echo pipe-$((1+1))done\n")
	if screen := screenUntil(t, conn, "pipe-2done"); strings.Contains(screen, "Broken pipe") {
		t.Fatalf("SIGPIPE was inherited as ignored: %q", screen)
	}

	send("sleep 600 & echo $! > job.pid; echo job-$((1+1))started\n")
	screenUntil(t, conn, "job-2started\r\n")
	// The marker is printed after the redirect, but wait for the file
	// anyway: the shell may not have flushed it yet under load.
	var jobData []byte
	var readErr error
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		jobData, readErr = os.ReadFile(filepath.Join(proj, "job.pid"))
		if readErr == nil && len(strings.TrimSpace(string(jobData))) > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("job pid: %q %v", jobData, readErr)
		}
	}
	job, _ := strconv.Atoi(strings.TrimSpace(string(jobData)))
	if job <= 0 {
		t.Fatalf("job pid: %q %v", jobData, readErr)
	}
	t.Cleanup(func() { syscall.Kill(job, syscall.SIGKILL) })
	if c := e.api(http.MethodDelete, "/api/terminals/"+tm.ID, nil, nil); c != http.StatusOK && c != http.StatusNoContent {
		t.Fatalf("delete terminal: %d", c)
	}
	for deadline := time.Now().Add(8 * time.Second); syscall.Kill(job, 0) == nil; time.Sleep(100 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("background job survived closing the terminal")
		}
	}
}
