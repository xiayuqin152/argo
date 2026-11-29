package ptyd

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"loom/internal/peercred"
	"loom/internal/procid"
)

func TestReleaseAgentChecksWrapperAndPersistsShell(t *testing.T) {
	t.Parallel()
	dir := shortTemp(t)
	socket := filepath.Join(dir, "state", SocketName)
	s := NewServer()
	s.loginArgv = []string{"/bin/sh", "-l"}
	if err := s.Listen(socket); err != nil {
		t.Fatal(err)
	}
	go s.Serve()
	t.Cleanup(s.Close)
	meta := json.RawMessage(`{"run":"run-1","profile":"Fake","engine":"other"}`)
	term, err := s.create(CreateSpec{WS: "ws", CWD: dir, Command: []string{"/bin/sleep", "60"}, Agent: meta,
		ShellEnv: []string{"SHELL_MARK=ordinary"}, Context: "root:" + dir})
	if err != nil {
		t.Fatal(err)
	}
	self := peercred.Process{PID: os.Getpid(), Start: procid.Start(os.Getpid())}
	if resp := s.releaseAgent(Request{Op: "release-agent", ID: term.meta.ID}, self); resp.OK || resp.Error != errTerminalIdentityChanged.Error() {
		t.Fatalf("another process released the Agent: %+v", resp)
	}
	if info := term.info(); len(info.Agent) == 0 || len(info.EndedAgent) != 0 {
		t.Fatalf("refused release changed metadata: %+v", info)
	}

	wrapper := peercred.Process{PID: term.meta.PID, Start: procid.Start(term.meta.PID)}
	resp := s.releaseAgent(Request{Op: "release-agent", ID: term.meta.ID}, wrapper)
	if !resp.OK || len(resp.Command) == 0 || resp.Command[0] != "/bin/sh" {
		t.Fatalf("release: %+v", resp)
	}
	joined := strings.Join(resp.Env, "\n")
	for _, want := range []string{"SHELL_MARK=ordinary", "LOOM_TERMINAL_ID=" + term.meta.ID, "LOOM_CONTEXT=root:" + dir} {
		if !strings.Contains(joined, want) {
			t.Fatalf("shell environment lacks %q: %s", want, joined)
		}
	}
	if strings.Contains(joined, "LOOM_RUN_ID=") {
		t.Fatalf("managed identity reached the shell: %s", joined)
	}
	info := term.info()
	if !info.Alive || len(info.Agent) != 0 || compact(info.EndedAgent) != compact(meta) || strings.Join(info.Command, " ") != "/bin/sh -l" {
		t.Fatalf("released info: %+v", info)
	}
	// releaseAgent acknowledged only after this write, not after the usual
	// 200 ms coalescing delay.
	entries, err := Restorable(PathsFor(socket))
	if err == nil && len(entries) != 0 {
		t.Fatalf("live terminal unexpectedly in restore list: %+v", entries)
	}
	f, err := readManifest(PathsFor(socket).Manifest)
	if err != nil || len(f.Terminals) != 1 {
		t.Fatalf("manifest: %+v %v", f.Terminals, err)
	}
	entry := f.Terminals[0]
	if len(entry.Agent) != 0 || compact(entry.EndedAgent) != compact(meta) || strings.Join(entry.Command, " ") != "/bin/sh -l" {
		t.Fatalf("persisted release: %+v", entry)
	}
	// The fixture did not exec the returned shell (the real _agent E2E covers
	// that); closing still ends the actual child and its PTY.
	if err := syscall.Kill(-term.meta.PID, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case <-term.exited:
	case <-time.After(5 * time.Second):
		t.Fatal("fixture process did not exit")
	}
}

// A ptyd started by an older Argo keeps running across an upgrade and does
// not know release-agent: the wrapper says so in words, not with the raw op.
func TestReleaseAgentOnAnOlderPtyd(t *testing.T) {
	t.Parallel()
	socket := filepath.Join(shortTemp(t), "old.sock")
	l, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		conn, err := l.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		var req Request
		if readJSON(conn, &req) != nil || WriteJSON(conn, Response{OK: true, PID: 1}) != nil || readJSON(conn, &req) != nil {
			return
		}
		WriteJSON(conn, Response{Error: fmt.Sprintf("unknown op %q", req.Op)})
	}()
	_, _, err = (&Client{Socket: socket}).ReleaseAgent("t1")
	if err == nil || !strings.Contains(err.Error(), "旧版 Argo") || strings.Contains(err.Error(), "unknown op") {
		t.Fatalf("older ptyd: %v", err)
	}
}
