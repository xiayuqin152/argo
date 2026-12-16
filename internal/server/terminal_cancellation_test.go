package server

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"loom/internal/argocli"
	"loom/internal/control"
	"loom/internal/ptyd"
	"loom/internal/workspace"
)

func TestTerminalCreationCancellationDuringPreparation(t *testing.T) {
	for _, mode := range []string{"ordinary", "new"} {
		t.Run(mode, func(t *testing.T) {
			s := &Server{Token: testToken, WS: workspace.OpenAt(filepath.Join(t.TempDir(), "workspaces.json"))}
			_, ws, err := s.WS.CreateProject("fixture", t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if mode == "ordinary" {
				s.TerminalEnv = func() []string { cancel(); return nil }
				s.PTY = &ptyd.Client{Spawn: func() error {
					t.Fatal("tried to start ptyd after cancellation")
					return nil
				}}
			} else {
				s.WS.SetLinked(func(p workspace.Project) []workspace.Root { cancel(); return p.Roots })
				s.TerminalNew = func(context.Context, control.Caller, string, string, string, bool) (any, error) {
					t.Fatal("sent terminal.new after cancellation")
					return nil, nil
				}
			}
			mux := http.NewServeMux()
			mux.HandleFunc("POST /api/terminals", s.createTerminal)
			body, err := json.Marshal(terminalRequest{WS: ws.ID, UI: mode == "new"})
			if err != nil {
				t.Fatal(err)
			}
			out, err := s.cliRequest(ctx, mux, argocli.Request{Method: "POST", Path: "/api/terminals", Body: body}, cliCaller{taskUnowned: true})
			if !errors.Is(err, context.Canceled) || out.Status != 0 {
				t.Fatalf("got %+v, %v", out, err)
			}
		})
	}
}

func TestTerminalReadCancellation(t *testing.T) {
	for _, method := range []string{"read", "wait"} {
		t.Run(method, func(t *testing.T) {
			base := t.TempDir()
			wsStore := workspace.OpenAt(filepath.Join(base, "workspaces.json"))
			_, ws, err := wsStore.CreateProject("fixture", base)
			if err != nil {
				t.Fatal(err)
			}
			info := ptyd.Info{ID: "fixture", WS: ws.ID, Alive: true}
			fake := newFakeSignalPTYD(t, info, info, nil)
			fake.mu.Lock()
			fake.end = 1
			fake.mu.Unlock()
			s := &Server{WS: wsStore, PTY: &ptyd.Client{Socket: fake.ln.Addr().String()}}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				caller := control.Request{Terminal: info.ID}
				if method == "read" {
					_, err := s.terminalRead(ctx, caller, TerminalReadParams{ID: info.ID})
					done <- err
				} else {
					_, err := s.terminalWait(ctx, caller, TerminalWaitParams{ID: info.ID, For: "text", Pattern: "never"})
					done <- err
				}
			}()
			<-fake.snapshots
			cancel()
			select {
			case err := <-done:
				if !errors.Is(err, context.Canceled) {
					t.Errorf("cancel returned %v", err)
				}
			case <-time.After(time.Second):
				t.Error("cancelled terminal " + method + " retained its replay stream")
				fake.mu.Lock()
				for conn := range fake.conns {
					conn.Close()
				}
				fake.mu.Unlock()
				<-done
			}
		})
	}
}

func TestCLIRequestCancellationReapsChild(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	c := control.NewServer()
	defer c.Close()
	s := &Server{Token: "fixture"}
	mux := http.NewServeMux()
	ready, reaped := make(chan struct{}), make(chan error, 1)
	mux.HandleFunc("GET /api/terminals", func(w http.ResponseWriter, r *http.Request) {
		cmd := exec.CommandContext(r.Context(), "/bin/sh", "-c", "printf 'ready\\n'; read line")
		stdin, err := cmd.StdinPipe()
		if err != nil {
			t.Error(err)
			return
		}
		defer stdin.Close()
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			t.Error(err)
			return
		}
		if err := cmd.Start(); err != nil {
			t.Error(err)
			return
		}
		line, err := bufio.NewReader(stdout).ReadString('\n')
		if err != nil || line != "ready\n" {
			t.Errorf("child handshake %q %v", line, err)
		}
		close(ready)
		err = cmd.Wait()
		if cmd.ProcessState == nil {
			t.Error("child was not waited")
		}
		reaped <- err
	})
	c.Handle("fixture.terminal", func(ctx context.Context, _ control.Request) (any, error) {
		return s.cliRequest(ctx, mux, argocli.Request{Method: "GET", Path: "/api/terminals"}, cliCaller{})
	})
	socket, err := control.SocketPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Listen(socket); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- control.Call(ctx, "fixture.terminal", nil, nil) }()
	select {
	case <-ready:
	case <-time.After(2 * time.Second):
		t.Fatal("private child did not start")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("client cancel: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("client did not exit")
	}
	select {
	case err := <-reaped:
		if err == nil {
			t.Errorf("child cancellation: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("HTTP context did not cancel and reap owned child")
	}
}
