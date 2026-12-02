package ptyd

import (
	"context"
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

func TestReleaseAgentUpdatesTitleAndEmitsEvent(t *testing.T) {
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

	c := &Client{Socket: socket}
	subCtx, cancelSub := context.WithCancel(context.Background())
	defer cancelSub()
	subEvents, err := c.Subscribe(subCtx)
	if err != nil {
		t.Fatal(err)
	}

	// Unpinned agent terminal: release resets autoTitle & Title to "sh" and
	// pushes agent-released + title to attached clients and subscribers.
	meta := json.RawMessage(`{"run":"run-unpinned","profile":"Claude","engine":"claude"}`)
	term, err := s.create(CreateSpec{
		WS: "ws", CWD: dir, Command: []string{"/bin/sleep", "60"},
		AutoTitle: "Claude Code", Agent: meta,
	})
	if err != nil {
		t.Fatal(err)
	}
	stream, _, err := c.Attach(term.meta.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	streamEvents := make(chan Event, 16)
	go func() {
		for {
			kind, payload, err := ReadFrame(stream.br)
			if err != nil {
				close(streamEvents)
				return
			}
			if kind != FrameJSON {
				continue
			}
			var ev Event
			if json.Unmarshal(payload, &ev) == nil {
				streamEvents <- ev
			}
		}
	}()

	wrapper := peercred.Process{PID: term.meta.PID, Start: procid.Start(term.meta.PID)}
	resp := s.releaseAgent(Request{Op: "release-agent", ID: term.meta.ID}, wrapper)
	if !resp.OK {
		t.Fatalf("release unpinned: %+v", resp)
	}

	info := term.info()
	if info.Title != "sh" || info.Pinned {
		t.Fatalf("unpinned release info: title=%q pinned=%v, want title=\"sh\" pinned=false", info.Title, info.Pinned)
	}

	var gotReleased, gotTitle bool
	deadline := time.After(3 * time.Second)
	for !(gotReleased && gotTitle) {
		select {
		case ev, ok := <-streamEvents:
			if !ok {
				t.Fatal("attach stream closed before agent-released/title events")
			}
			if ev.Type == "agent-released" {
				if ev.ID != term.meta.ID || ev.Title != "sh" || ev.Pinned == nil || *ev.Pinned || strings.Join(ev.Command, " ") != "/bin/sh -l" {
					t.Fatalf("bad attach agent-released event: %+v", ev)
				}
				gotReleased = true
			}
			if ev.Type == "title" && ev.Title == "sh" {
				gotTitle = true
			}
		case <-deadline:
			t.Fatalf("timed out waiting for attach events (released=%v title=%v)", gotReleased, gotTitle)
		}
	}

	var subReleased bool
	subDeadline := time.After(3 * time.Second)
	for !subReleased {
		select {
		case ev, ok := <-subEvents:
			if !ok {
				t.Fatal("subscription closed before agent-released")
			}
			if ev.Type == "agent-released" && ev.ID == term.meta.ID {
				if ev.Title != "sh" || ev.Pinned == nil || *ev.Pinned || strings.Join(ev.Command, " ") != "/bin/sh -l" {
					t.Fatalf("bad subscribe agent-released event: %+v", ev)
				}
				subReleased = true
			}
		case <-subDeadline:
			t.Fatal("timed out waiting for subscriber agent-released event")
		}
	}

	// User-pinned agent terminal: keeps user Title & Pinned=true, while updating
	// autoTitle so clearing the rename later restores "sh".
	pinnedTerm, err := s.create(CreateSpec{
		WS: "ws", CWD: dir, Command: []string{"/bin/sleep", "60"},
		Title: "My Custom Tab", AutoTitle: "Claude Code",
		Agent: json.RawMessage(`{"run":"run-pinned","profile":"Claude","engine":"claude"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	pWrap := peercred.Process{PID: pinnedTerm.meta.PID, Start: procid.Start(pinnedTerm.meta.PID)}
	if resp := s.releaseAgent(Request{Op: "release-agent", ID: pinnedTerm.meta.ID}, pWrap); !resp.OK {
		t.Fatalf("release pinned: %+v", resp)
	}
	pInfo := pinnedTerm.info()
	if pInfo.Title != "My Custom Tab" || !pInfo.Pinned {
		t.Fatalf("pinned release changed title: title=%q pinned=%v", pInfo.Title, pInfo.Pinned)
	}
	subPinned := false
	subDeadline = time.After(3 * time.Second)
	for !subPinned {
		select {
		case ev := <-subEvents:
			if ev.Type == "agent-released" && ev.ID == pinnedTerm.meta.ID {
				if ev.Title != "My Custom Tab" || ev.Pinned == nil || !*ev.Pinned {
					t.Fatalf("bad pinned agent-released event: %+v", ev)
				}
				subPinned = true
			}
		case <-subDeadline:
			t.Fatal("timed out waiting for pinned subscriber agent-released event")
		}
	}
	// Clearing the manual rename now restores the fallback shell's autoTitle ("sh").
	if err := c.Rename(pinnedTerm.meta.ID, ""); err != nil {
		t.Fatal(err)
	}
	if after := pinnedTerm.info(); after.Title != "sh" || after.Pinned {
		t.Fatalf("cleared rename after release: title=%q pinned=%v, want \"sh\" unpinned", after.Title, after.Pinned)
	}
}
