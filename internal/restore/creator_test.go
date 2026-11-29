package restore

import (
	"encoding/json"
	"fmt"
	"net"
	"path/filepath"
	"testing"
	"time"

	"loom/internal/ptyd"
	"loom/internal/workspace"
	"loom/internal/workspace/workspacetest"
)

// This is a protocol fixture only: it captures CreateSpec over a private Unix
// socket and never starts a terminal, PTY, browser, or ptyd process.
func TestReopenShellPreservesCreator(t *testing.T) {
	root := t.TempDir()
	s, st, _ := newTestService(t, root)
	ws, err := workspacetest.Create(st, "creator", []workspace.Root{{Path: root, Kind: workspace.KindFolder}})
	if err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(t.TempDir(), "fixture.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	type fixtureResult struct {
		spec ptyd.CreateSpec
		err  error
	}
	result := make(chan fixtureResult, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			result <- fixtureResult{err: err}
			return
		}
		defer conn.Close()
		read := func(v any) error {
			kind, payload, err := ptyd.ReadFrame(conn)
			if err != nil {
				return err
			}
			if kind != ptyd.FrameJSON {
				return fmt.Errorf("unexpected frame %q", kind)
			}
			return json.Unmarshal(payload, v)
		}
		var hello ptyd.Request
		if err := read(&hello); err != nil || hello.Op != "hello" {
			result <- fixtureResult{err: fmt.Errorf("hello: %+v %w", hello, err)}
			return
		}
		if err := ptyd.WriteJSON(conn, ptyd.Response{OK: true, Version: ptyd.Version, PID: 123}); err != nil {
			result <- fixtureResult{err: err}
			return
		}
		var req ptyd.Request
		if err := read(&req); err != nil || req.Op != "create" || req.Spec == nil {
			result <- fixtureResult{err: fmt.Errorf("create: %+v %w", req, err)}
			return
		}
		info := ptyd.Info{ID: "restored", WS: req.Spec.WS, CWD: req.Spec.CWD, Alive: true, Creator: req.Spec.Creator}
		result <- fixtureResult{spec: *req.Spec, err: ptyd.WriteJSON(conn, ptyd.Response{OK: true, Terminal: &info})}
	}()
	s.o.PTY = func() *ptyd.Client { return &ptyd.Client{Socket: socket} }
	creator := &ptyd.TerminalCreator{Execution: "exec-restore", Name: "restored worker"}
	info, err := s.reopenShell(ws, ptyd.ManifestEntry{WS: ws.ID, CWD: root, Creator: creator}, 80, 24)
	if err != nil {
		listener.Close()
		<-result
		t.Fatal(err)
	}
	var got fixtureResult
	select {
	case got = <-result:
	case <-time.After(5 * time.Second):
		t.Fatal("create fixture did not finish")
	}
	if got.err != nil {
		t.Fatal(got.err)
	}
	if got.spec.Creator == nil || *got.spec.Creator != *creator || info.Creator == nil || *info.Creator != *creator {
		t.Fatalf("restore lost creator: spec=%+v info=%+v", got.spec.Creator, info.Creator)
	}
}
