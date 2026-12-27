package server

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/coder/websocket"

	"loom/internal/ptyd"
	"loom/internal/workspace"
	"loom/internal/worktrees"
)

type fakeShutdownPTYD struct {
	mu            sync.Mutex
	terms         []ptyd.Info
	stallAttach   bool
	stallGet      bool
	closeStreamCh chan struct{}
	releaseGetCh  chan struct{}
	attachStarted chan struct{}
	attachClosed  chan struct{}
	attachFrames  chan string
	getStarted    chan struct{}
	killed        chan string
}

func startFakeShutdownPTYD(t *testing.T, socket string, f *fakeShutdownPTYD) {
	t.Helper()
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	var closed atomic.Bool
	t.Cleanup(func() {
		closed.Store(true)
		_ = ln.Close()
		wg.Wait()
	})
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			wg.Add(1)
			go func(c net.Conn) {
				defer wg.Done()
				defer c.Close()
				for !closed.Load() {
					kind, payload, err := ptyd.ReadFrame(c)
					if err != nil || kind != ptyd.FrameJSON {
						return
					}
					var req ptyd.Request
					if json.Unmarshal(payload, &req) != nil {
						return
					}
					switch req.Op {
					case "hello":
						if ptyd.WriteJSON(c, ptyd.Response{OK: true, Version: ptyd.Version, PID: os.Getpid()}) != nil {
							return
						}
					case "list":
						f.mu.Lock()
						terms := slices.Clone(f.terms)
						f.mu.Unlock()
						if ptyd.WriteJSON(c, ptyd.Response{OK: true, PID: os.Getpid(), Terminals: terms}) != nil {
							return
						}
					case "get":
						f.mu.Lock()
						stall := f.stallGet
						release := f.releaseGetCh
						getStarted := f.getStarted
						var found *ptyd.Info
						for _, info := range f.terms {
							if info.ID == req.ID {
								cp := info
								found = &cp
								break
							}
						}
						f.mu.Unlock()
						if stall {
							if getStarted != nil {
								select {
								case getStarted <- struct{}{}:
								default:
								}
							}
							readDone := make(chan struct{})
							go func() {
								defer close(readDone)
								_, _, _ = ptyd.ReadFrame(c)
							}()
							select {
							case <-readDone:
								return
							case <-release:
								return
							}
						}
						if found == nil {
							_ = ptyd.WriteJSON(c, ptyd.Response{OK: false, Error: "terminal not found"})
						} else {
							_ = ptyd.WriteJSON(c, ptyd.Response{OK: true, PID: os.Getpid(), Terminal: found})
						}
					case "create":
						info := ptyd.Info{
							ID:    "term-created",
							WS:    req.Spec.WS,
							CWD:   req.Spec.CWD,
							Cols:  80,
							Rows:  24,
							Alive: true,
						}
						f.mu.Lock()
						f.terms = append(f.terms, info)
						f.mu.Unlock()
						if ptyd.WriteJSON(c, ptyd.Response{OK: true, PID: os.Getpid(), Terminal: &info}) != nil {
							return
						}
					case "kill":
						f.mu.Lock()
						f.terms = slices.DeleteFunc(f.terms, func(info ptyd.Info) bool { return info.ID == req.ID })
						killed := f.killed
						f.mu.Unlock()
						if killed != nil {
							select {
							case killed <- req.ID:
							default:
							}
						}
						_ = ptyd.WriteJSON(c, ptyd.Response{OK: true, PID: os.Getpid()})
					case "attach":
						f.mu.Lock()
						stall := f.stallAttach
						closeStreamCh := f.closeStreamCh
						started := f.attachStarted
						detached := f.attachClosed
						frames := f.attachFrames
						var found *ptyd.Info
						for _, info := range f.terms {
							if info.ID == req.ID {
								cp := info
								found = &cp
								break
							}
						}
						f.mu.Unlock()
						if stall {
							if started != nil {
								select {
								case started <- struct{}{}:
								default:
								}
							}
							_, _, _ = ptyd.ReadFrame(c)
							if detached != nil {
								select {
								case detached <- struct{}{}:
								default:
								}
							}
							return
						}
						if found == nil {
							_ = ptyd.WriteJSON(c, ptyd.Response{OK: false, Error: "terminal not found"})
							return
						}
						if ptyd.WriteJSON(c, ptyd.Response{OK: true, PID: os.Getpid(), Terminal: found}) != nil {
							return
						}
						if ptyd.WriteJSON(c, ptyd.Event{Type: "snapshot", Cols: 80, Rows: 24}) != nil {
							return
						}
						if started != nil {
							select {
							case started <- struct{}{}:
							default:
							}
						}
						stopCloser := make(chan struct{})
						if closeStreamCh != nil {
							wg.Add(1)
							go func() {
								defer wg.Done()
								select {
								case <-closeStreamCh:
									_ = c.Close()
								case <-stopCloser:
								}
							}()
						}
						for {
							fk, fp, ferr := ptyd.ReadFrame(c)
							if ferr != nil {
								break
							}
							if frames != nil {
								select {
								case frames <- string(fk) + string(fp):
								default:
								}
							}
						}
						close(stopCloser)
						if detached != nil {
							select {
							case detached <- struct{}{}:
							default:
							}
						}
						return
					default:
						_ = ptyd.WriteJSON(c, ptyd.Response{OK: false, Error: "unsupported"})
					}
				}
			}(conn)
		}
	}()
}

type terminalShutdownFixture struct {
	s           *Server
	srv         *httptest.Server
	host        string
	wsID        string
	repo        string
	ptyd        *fakeShutdownPTYD
	handlerDone chan struct{}
}

func newTerminalShutdownFixture(t *testing.T, ptydFake *fakeShutdownPTYD) *terminalShutdownFixture {
	t.Helper()
	base := t.TempDir()
	home := filepath.Join(base, "home")
	repo := filepath.Join(base, "repo")
	for _, d := range []string{home, repo, filepath.Join(base, "state"), filepath.Join(base, "config"), filepath.Join(base, "cache")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", home)
	t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "config"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(base, "cache"))
	t.Setenv("SHELL", "/bin/false")

	socket := filepath.Join(base, "p.sock")
	startFakeShutdownPTYD(t, socket, ptydFake)
	ws := workspace.OpenAt(filepath.Join(base, "config", "loom", "workspaces.json"))
	_, createdWS, err := ws.CreateProject("shutdown-ws", repo)
	if err != nil {
		t.Fatal(err)
	}
	web := fstest.MapFS{
		"index.html":        {Data: []byte(testPage)},
		"favicon.svg":       {Data: []byte("<svg/>")},
		"js/app.js":         {Data: []byte("console.log(1)")},
		"css/app.css":       {Data: []byte("body{}")},
		"vendor/xterm/x.js": {Data: []byte("x")},
		"vendor/font.woff2": {Data: []byte("w")},
		"docs/misc.md":      {Data: []byte("# misc")},
	}
	s, err := newServer(Timing{LoadEvery: time.Millisecond, PollEvery: time.Hour, QueueEvery: time.Hour}, testToken, ws, &ptyd.Client{Socket: socket}, web, "/bin/false")
	if err != nil {
		t.Fatal(err)
	}
	s.RG = func() string { return "" }
	s.worktreeOccupants = func(context.Context, []string, []int) (map[string][]worktrees.Occupant, error) { return nil, nil }

	handlerDone := make(chan struct{}, 4)
	h := s.Handler()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() { handlerDone <- struct{}{} }()
		h.ServeHTTP(w, r)
	}))
	// Register srv.Close first so LIFO t.Cleanup runs s.Close() BEFORE srv.Close().
	t.Cleanup(srv.Close)
	t.Cleanup(func() { _ = s.Close() })

	return &terminalShutdownFixture{
		s:           s,
		srv:         srv,
		host:        strings.TrimPrefix(srv.URL, "http://"),
		wsID:        createdWS.ID,
		repo:        repo,
		ptyd:        ptydFake,
		handlerDone: handlerDone,
	}
}

func (f *terminalShutdownFixture) dial(t *testing.T, path string) *websocket.Conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	header := http.Header{
		"Origin":        {"http://" + f.host},
		"Authorization": {"Bearer " + testToken},
	}
	conn, _, err := websocket.Dial(ctx, "ws://"+f.host+path, &websocket.DialOptions{
		HTTPHeader: header,
		HTTPClient: &http.Client{Transport: &http.Transport{Proxy: nil}},
	})
	if err != nil {
		t.Fatalf("dial %s: %v", path, err)
	}
	t.Cleanup(func() { _ = conn.CloseNow() })
	return conn
}

func waitSignal(t *testing.T, ch <-chan struct{}, label string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for %s", label)
	}
}

func TestTerminalIOClosesWebSocketAndPTYDStreamOnServerClose(t *testing.T) {
	t.Run("terminalIO", func(t *testing.T) {
		fake := &fakeShutdownPTYD{
			terms:         []ptyd.Info{{ID: "term-1", WS: "ws-1", Alive: true}},
			attachStarted: make(chan struct{}, 1),
			attachClosed:  make(chan struct{}, 1),
		}
		f := newTerminalShutdownFixture(t, fake)
		conn := f.dial(t, "/api/terminals/term-1/io")
		waitSignal(t, fake.attachStarted, "ptyd attach")

		// Read the initial snapshot frame so pipeTerminal is actively streaming.
		readCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if _, _, err := conn.Read(readCtx); err != nil {
			t.Fatalf("initial snapshot read: %v", err)
		}

		// Keep the client WebSocket open and observe closure on Server.Close().
		clientClosed := make(chan error, 1)
		go func() {
			_, _, err := conn.Read(context.Background())
			clientClosed <- err
		}()

		if err := f.s.Close(); err != nil {
			t.Fatalf("Server.Close: %v", err)
		}
		select {
		case err := <-clientClosed:
			if err == nil {
				t.Fatal("expected WebSocket read error after Server.Close()")
			}
		case <-time.After(3 * time.Second):
			t.Fatal("client WebSocket stayed open after Server.Close()")
		}
		waitSignal(t, fake.attachClosed, "ptyd stream detach after Server.Close()")
		waitSignal(t, f.handlerDone, "terminalIO handler exit")
	})

	t.Run("createTerminalIO-acked", func(t *testing.T) {
		fake := &fakeShutdownPTYD{
			attachStarted: make(chan struct{}, 1),
			attachClosed:  make(chan struct{}, 1),
			attachFrames:  make(chan string, 4),
			killed:        make(chan string, 4),
		}
		f := newTerminalShutdownFixture(t, fake)
		q := url.Values{"ws": {f.wsID}, "cwd": {f.repo}}
		conn := f.dial(t, "/api/terminals/new/io?"+q.Encode())
		waitSignal(t, fake.attachStarted, "createTerminalIO attach")

		// Receive {type:"created"} and snapshot, then acknowledge creation and
		// send a resize frame so we deterministically know the reader goroutine
		// processed {type:"created"} before Server.Close().
		readCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_, createdRaw, err := conn.Read(readCtx)
		if err != nil {
			t.Fatalf("created frame read: %v", err)
		}
		if !strings.Contains(string(createdRaw), `"type":"created"`) {
			t.Fatalf("first frame = %s, want created", createdRaw)
		}
		if _, _, err := conn.Read(readCtx); err != nil {
			t.Fatalf("snapshot frame read: %v", err)
		}
		if err := conn.Write(readCtx, websocket.MessageText, []byte(`{"type":"created"}`)); err != nil {
			t.Fatalf("write created ack: %v", err)
		}
		if err := conn.Write(readCtx, websocket.MessageText, []byte(`{"type":"resize","cols":100,"rows":30}`)); err != nil {
			t.Fatalf("write resize: %v", err)
		}
		select {
		case got := <-fake.attachFrames:
			if !strings.Contains(got, `"resize"`) {
				t.Fatalf("unexpected attach frame %q", got)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for resize frame after created ack")
		}

		clientClosed := make(chan error, 1)
		go func() {
			_, _, err := conn.Read(context.Background())
			clientClosed <- err
		}()

		if err := f.s.Close(); err != nil {
			t.Fatalf("Server.Close: %v", err)
		}
		select {
		case err := <-clientClosed:
			if err == nil {
				t.Fatal("expected WebSocket read error after Server.Close()")
			}
		case <-time.After(3 * time.Second):
			t.Fatal("createTerminalIO WebSocket stayed open after Server.Close()")
		}
		waitSignal(t, fake.attachClosed, "createTerminalIO ptyd stream detach")
		waitSignal(t, f.handlerDone, "createTerminalIO handler exit")
		select {
		case id := <-fake.killed:
			t.Fatalf("acknowledged terminal %q must not be killed on Server.Close()", id)
		default:
		}
	})

	t.Run("createTerminalIO-stalled-attach", func(t *testing.T) {
		fake := &fakeShutdownPTYD{
			stallAttach:   true,
			attachStarted: make(chan struct{}, 1),
			attachClosed:  make(chan struct{}, 1),
			killed:        make(chan string, 4),
		}
		f := newTerminalShutdownFixture(t, fake)
		q := url.Values{"ws": {f.wsID}, "cwd": {f.repo}}
		conn := f.dial(t, "/api/terminals/new/io?"+q.Encode())
		waitSignal(t, fake.attachStarted, "stalled attach reached ptyd")

		clientClosed := make(chan error, 1)
		go func() {
			_, _, err := conn.Read(context.Background())
			clientClosed <- err
		}()

		if err := f.s.Close(); err != nil {
			t.Fatalf("Server.Close: %v", err)
		}
		select {
		case err := <-clientClosed:
			if err == nil {
				t.Fatal("expected WebSocket closure during stalled attach")
			}
		case <-time.After(3 * time.Second):
			t.Fatal("createTerminalIO WebSocket stalled during attach on Server.Close()")
		}
		waitSignal(t, fake.attachClosed, "stalled attach socket closed")
		waitSignal(t, f.handlerDone, "createTerminalIO handler exit")
		select {
		case id := <-fake.killed:
			if id != "term-created" {
				t.Fatalf("killed terminal = %q, want term-created", id)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("unacknowledged terminal was not killed when attach aborted on Server.Close()")
		}
	})

	t.Run("pipeTerminal-stalled-get-aborts-on-close", func(t *testing.T) {
		closeStream := make(chan struct{})
		releaseGet := make(chan struct{})
		t.Cleanup(func() { close(releaseGet) })
		fake := &fakeShutdownPTYD{
			terms:         []ptyd.Info{{ID: "term-stall", WS: "ws-1", Alive: true}},
			stallGet:      true,
			closeStreamCh: closeStream,
			releaseGetCh:  releaseGet,
			attachStarted: make(chan struct{}, 1),
			attachClosed:  make(chan struct{}, 1),
			getStarted:    make(chan struct{}, 1),
		}
		f := newTerminalShutdownFixture(t, fake)
		conn := f.dial(t, "/api/terminals/term-stall/io")
		waitSignal(t, fake.attachStarted, "ptyd attach")
		readCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if _, _, err := conn.Read(readCtx); err != nil {
			t.Fatalf("snapshot read: %v", err)
		}

		clientClosed := make(chan error, 1)
		go func() {
			_, _, err := conn.Read(context.Background())
			clientClosed <- err
		}()

		// End the ptyd stream while server is still open so pipeTerminal enters s.PTY.GetContext.
		close(closeStream)
		waitSignal(t, fake.getStarted, "pipeTerminal GetContext reached ptyd")

		if err := f.s.Close(); err != nil {
			t.Fatalf("Server.Close: %v", err)
		}
		select {
		case err := <-clientClosed:
			if err == nil {
				t.Fatal("expected WebSocket closure after Server.Close()")
			}
		case <-time.After(3 * time.Second):
			t.Fatal("client WebSocket stayed open while GetContext stalled")
		}
		waitSignal(t, f.handlerDone, "pipeTerminal handler exit after GetContext abort")
	})

	t.Run("pipeTerminal-preserves-4004-close-code", func(t *testing.T) {
		closeStream := make(chan struct{})
		fake := &fakeShutdownPTYD{
			terms:         []ptyd.Info{{ID: "term-gone", WS: "ws-1", Alive: true}},
			closeStreamCh: closeStream,
			attachStarted: make(chan struct{}, 1),
			attachClosed:  make(chan struct{}, 1),
		}
		f := newTerminalShutdownFixture(t, fake)
		conn := f.dial(t, "/api/terminals/term-gone/io")
		waitSignal(t, fake.attachStarted, "ptyd attach")
		readCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if _, _, err := conn.Read(readCtx); err != nil {
			t.Fatalf("snapshot read: %v", err)
		}

		// Remove the terminal before closing the stream so GetContext returns NotFound.
		fake.mu.Lock()
		fake.terms = nil
		fake.mu.Unlock()
		close(closeStream)

		_, _, err := conn.Read(readCtx)
		var ce websocket.CloseError
		if !errors.As(err, &ce) || ce.Code != closeTerminalGone {
			t.Fatalf("close err = %v, want CloseError with code %d", err, closeTerminalGone)
		}
		waitSignal(t, f.handlerDone, "terminalIO handler exit on 4004")
	})
}
