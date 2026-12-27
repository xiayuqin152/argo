package ptyd

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"

	"loom/internal/herdrcore"
	"loom/internal/procid"
)

// Finding 1a: DECSTBM ('r') and DECSLRM ('s') scroll margins exceeding the
// emulator's current Height()/Width() must be clamped instead of panicking in
// ultraviolet.(*Buffer).InsertLineArea / DeleteLineArea / InsertCellArea.
func TestScreenClampsDECSTBMAndDECSLRMScrollMargins(t *testing.T) {
	t.Parallel()

	// Exact repro: DECSTBM bottom=58 + Reverse Index on a 48-row emulator.
	sc := RenderScreen([]byte("\x1b[1;58r\x1bMhello"), 80, 48)
	if sc.Cols != 80 || sc.Rows != 48 || !strings.Contains(strings.Join(sc.Lines, "\n"), "hello") {
		t.Fatalf("unexpected screen after clamped DECSTBM+RI: %+v", sc)
	}

	// Exercise all scrolling / line / cell mutations with oversized margins,
	// reversed margins, zero/missing params, subparams, and DECSLRM.
	sequences := []string{
		"\x1b[1;58r\x1bM",
		"\x1b[1;58r\x1b[1L\x1b[1M\x1b[1S\x1b[1T\x1bD",
		"\x1b[1;58r" + strings.Repeat("line\r\n", 60),
		"\x1b[50;58r\x1bM",
		"\x1b[58r\x1bM",
		"\x1b[10;5r\x1bM",
		"\x1b[1;0r\x1bM",
		"\x1b[0;0r\x1bM",
		"\x1b[;58r\x1bM",
		"\x1b[1:2;58r\x1bM",
		"\x1b[?69h\x1b[1;120s\x1b[1@\x1b[1P",
		"\x1b[?69h\x1b[90;120s\x1b[1@\x1b[1P",
		"\x1b[?69h\x1b[1;0s\x1b[1@\x1b[1P",
		"\x1b[?69h\x1b[10;5s\x1b[1@\x1b[1P",
	}
	for i, seq := range sequences {
		_ = RenderScreen([]byte(seq+"ok"), 80, 48)
		_ = RenderScreen([]byte(seq+"ok"), 1, 1)
		_ = RenderScreen([]byte(seq+"ok"), 0, 0)
		_ = RenderScreen([]byte(seq+"ok"), -4, -2)
		if t.Failed() {
			t.Fatalf("case %d failed", i)
		}
	}

	// Verify dynamic clamping after shrinking an existing emulator.
	emu := newScreenEmulator(80, 48)
	if err := safeEmulatorWrite(emu, []byte("\x1b[1;48rtop\r\n")); err != nil {
		t.Fatalf("initial write: %v", err)
	}
	emu.Resize(40, 10)
	if err := safeEmulatorWrite(emu, []byte("\x1b[1;48r\x1bM\x1b[?69h\x1b[1;80s\x1b[1@after")); err != nil {
		t.Fatalf("post-shrink write: %v", err)
	}
	if !strings.Contains(emu.String(), "after") {
		t.Fatalf("post-shrink output missing: %q", emu.String())
	}

	// Verify CSI 1;0 r resets bottom to full height (does not clamp 0 -> 1 and ignore).
	emuReset := newScreenEmulator(40, 6)
	if err := safeEmulatorWrite(emuReset, []byte("\x1b[2;4r\x1b[1;0r\x1b[6;1HBOTTOM")); err != nil {
		t.Fatalf("reset write: %v", err)
	}
	if !strings.Contains(emuReset.String(), "BOTTOM") {
		t.Fatalf("CSI 1;0 r did not preserve full-height scrolling: %q", emuReset.String())
	}
}

// Finding 1b: safeEmulatorWrite recovers panics in screen() without leaving
// terminalScreen.mu locked and resets st.emu to nil so later calls recover.
func TestScreenPanicRecoveryUnlocksMutexAndResetsEmulator(t *testing.T) {
	t.Parallel()

	term := &terminal{
		meta:   Info{Cols: 40, Rows: 6, Alive: true},
		replay: newRing(ReplaySize),
	}
	t.Cleanup(term.resetScreen)

	term.replay.Write([]byte("before"))
	first := term.screen()
	if !strings.Contains(strings.Join(first.Lines, "\n"), "before") {
		t.Fatalf("initial screen: %+v", first.Lines)
	}
	if term.screenState.emu == nil {
		t.Fatal("expected cached emulator")
	}

	// Inject a panicking CSI handler to exercise safeEmulatorWrite recovery on
	// the incremental path while st.mu is held.
	term.screenState.mu.Lock()
	term.screenState.emu.RegisterCsiHandler('z', func(ansi.Params) bool {
		panic("synthetic vt panic")
	})
	term.screenState.mu.Unlock()

	term.replay.Write([]byte("\x1b[z"))
	recovered := term.screen()
	if !strings.Contains(strings.Join(recovered.Lines, "\n"), "before") {
		t.Fatalf("fallback screen after panic lost prior snapshot: %+v", recovered.Lines)
	}

	// st.mu must not be leaked and st.emu must be reset to nil.
	if !term.screenState.mu.TryLock() {
		t.Fatal("terminalScreen.mu was left locked after recovered VT panic")
	}
	if term.screenState.emu != nil {
		term.screenState.mu.Unlock()
		t.Fatal("terminalScreen.emu was not reset to nil after recovered VT panic")
	}
	term.screenState.mu.Unlock()

	// Next screen() call rebuilds cleanly with a fresh emulator.
	term.replay.Write([]byte(" after"))
	after := term.screen()
	if !strings.Contains(strings.Join(after.Lines, "\n"), "before after") {
		t.Fatalf("screen did not recover on subsequent rebuild: %+v", after.Lines)
	}
}

// Finding 1b: trustObserver.observe recovers VT panics cleanly and transitions
// to trustRejected without crashing readLoop or leaking trustObserver.mu.
func TestTrustObserverPanicRecoveryRejectsCleanly(t *testing.T) {
	t.Parallel()

	emu := newScreenEmulator(80, 24)
	emu.RegisterCsiHandler('z', func(ansi.Params) bool {
		panic("synthetic trust vt panic")
	})
	tr := &trustObserver{
		emu:     emu,
		path:    "/tmp/example-work",
		run:     "run-1",
		cols:    80,
		rows:    24,
		phase:   trustWaitScreen,
		feedEnd: -1,
	}
	tr.observe(nil, []byte("\x1b[z"), 3)

	if !tr.mu.TryLock() {
		t.Fatal("trustObserver.mu was left locked after recovered VT panic")
	}
	defer tr.mu.Unlock()
	if tr.phase != trustRejected || !tr.closed || !tr.done.Load() || tr.emu != nil {
		t.Fatalf("unexpected trustObserver state after panic: phase=%v closed=%v done=%v emu=%v", tr.phase, tr.closed, tr.done.Load(), tr.emu != nil)
	}
}

// Finding 1c: Server.Serve recovers panics inside per-connection goroutines
// instead of crashing the entire ptyd daemon.
func TestServerServeRecoversConnectionPanic(t *testing.T) {
	t.Parallel()

	dir := shortTemp(t)
	sock := filepath.Join(dir, SocketName)
	srv := NewServer()
	if err := srv.Listen(sock); err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	// Seed one terminal and install a panicking searchGate so a single search
	// connection panics inside Server.handle.
	term := &terminal{
		server:   srv,
		meta:     Info{ID: "t-panic-test", WS: "ws1", Cols: 80, Rows: 24, Alive: true},
		replay:   newRing(1024),
		vt:       newVT(),
		clients:  map[*client]struct{}{},
		exited:   make(chan struct{}),
		killDone: make(chan struct{}),
		readDone: make(chan struct{}),
	}
	term.cond = sync.NewCond(&term.mu)
	term.replay.Write([]byte("hello world\n"))
	term.vt.Feed([]byte("hello world\n"))
	close(term.exited)
	close(term.readDone)
	srv.mu.Lock()
	srv.terms[term.meta.ID] = term
	srv.searchGate = func(context.Context, string) {
		panic("synthetic handler panic")
	}
	srv.mu.Unlock()

	serveDone := make(chan error, 1)
	go func() { serveDone <- srv.Serve() }()

	cl := &Client{Socket: sock}
	if _, err := cl.Search(context.Background(), SearchOptions{Query: "hello"}); err == nil {
		t.Fatal("expected panicking search connection to fail")
	}

	// Daemon must stay alive and keep serving subsequent connections.
	if pid, err := cl.Ping(); err != nil || pid <= 0 {
		t.Fatalf("server did not survive handler panic: pid=%d err=%v", pid, err)
	}
	list, err := cl.List()
	if err != nil || len(list) != 1 || list[0].ID != term.meta.ID {
		t.Fatalf("List after recovered handler panic: list=%+v err=%v", list, err)
	}

	srv.Close()
	select {
	case <-serveDone:
	case <-time.After(3 * time.Second):
		t.Fatal("Server.Serve did not exit on Close")
	}
}

// Finding 2a: vt.GeometryFrom and vt.Resize handle zero-value empty sizes safely.
func TestVTGeometryFromEmptySizesDoesNotPanic(t *testing.T) {
	t.Parallel()

	var v vt
	g, rest := v.GeometryFrom(0)
	if g != (Geometry{}) || len(rest) != 0 {
		t.Fatalf("empty vt.GeometryFrom(0) = (%+v, %+v), want zero", g, rest)
	}
	v.Resize(90, 30)
	g, rest = v.GeometryFrom(0)
	if g.Cols != 90 || g.Rows != 30 || len(rest) != 0 {
		t.Fatalf("after Resize, GeometryFrom(0) = (%+v, %+v)", g, rest)
	}
}

// Finding 2b: terminal.screen() rebuild uses vt.ReplayPoint, modes.Restore(),
// and vt.sizes so wrapped alt-screen streams and mid-stream resizes render
// accurately without losing modes or replaying at the wrong geometry.
func TestScreenRebuildUsesReplayPointModesAndGeometryHistory(t *testing.T) {
	t.Parallel()

	t.Run("alt_screen_and_hidden_cursor_after_ring_wrap", func(t *testing.T) {
		term := &terminal{
			meta:   Info{Cols: 40, Rows: 6, Alive: true},
			replay: newRing(48 << 10),
			vt:     newVT(),
		}
		term.vt.Resize(40, 6)
		t.Cleanup(term.resetScreen)

		feed := func(p []byte) {
			term.mu.Lock()
			term.replay.Write(p)
			term.vt.Feed(p)
			term.vt.Prune(term.replay.Start())
			term.mu.Unlock()
		}

		// Enter alt screen and hide cursor, then write > 64 KiB so the initial
		// mode-set sequences roll off the 48 KiB ring buffer completely.
		feed([]byte("\x1b[?1049h\x1b[?25l"))
		chunk := []byte("\x1b[1;1H\x1b[32m你好世界-frame-padding-0123456789\x1b[0m\r\n")
		for term.replay.End() < 72<<10 {
			feed(chunk)
		}
		feed([]byte("\x1b[2J\x1b[1;1HALT-AFTER-WRAP"))

		if term.replay.Start() == 0 {
			t.Fatal("fixture did not wrap the replay ring")
		}
		sc := term.screen()
		if !sc.CursorHidden {
			t.Fatal("screen rebuild lost hidden-cursor mode (?25l) after ring wrap")
		}
		term.screenState.mu.Lock()
		isAlt := term.screenState.emu != nil && term.screenState.emu.IsAltScreen()
		term.screenState.mu.Unlock()
		if !isAlt {
			t.Fatal("screen rebuild lost alt-screen mode (?1049h) after ring wrap")
		}
		if got := strings.Join(sc.Lines, "\n"); !strings.Contains(got, "ALT-AFTER-WRAP") {
			t.Fatalf("screen rebuild missing final alt-screen text: %q", got)
		}
	})

	t.Run("geometry_history_replayed_across_resize_shrink", func(t *testing.T) {
		term := &terminal{
			meta:   Info{Cols: 80, Rows: 58, Alive: true},
			replay: newRing(ReplaySize),
			vt:     newVT(),
		}
		term.vt.Resize(80, 58)
		t.Cleanup(term.resetScreen)

		feed := func(p []byte) {
			term.mu.Lock()
			term.replay.Write(p)
			term.vt.Feed(p)
			term.vt.Prune(term.replay.Start())
			term.mu.Unlock()
		}

		// Output produced while pane is 80x58 (including DECSTBM for 58 rows).
		feed([]byte("\x1b[1;58r\x1b[58;1HROW58\x1bM"))

		// Shrink pane to 40x12 and emit redraw at the new dimensions.
		term.mu.Lock()
		term.meta.Cols = 40
		term.meta.Rows = 12
		term.vt.Resize(40, 12)
		term.mu.Unlock()
		feed([]byte("\x1b[2J\x1b[12;1HSHRINK12"))

		sc := term.screen()
		if sc.Cols != 40 || sc.Rows != 12 || len(sc.Lines) != 12 {
			t.Fatalf("unexpected rebuilt screen geometry: cols=%d rows=%d lines=%d", sc.Cols, sc.Rows, len(sc.Lines))
		}
		if !strings.Contains(sc.Lines[11], "SHRINK12") {
			t.Fatalf("rebuilt screen row 12 = %q, want SHRINK12", sc.Lines[11])
		}
	})

	t.Run("resize_bounce_back_to_same_size_triggers_rebuild", func(t *testing.T) {
		term := &terminal{
			meta:   Info{Cols: 40, Rows: 6, Alive: true},
			replay: newRing(ReplaySize),
			vt:     newVT(),
		}
		term.vt.Resize(40, 6)
		t.Cleanup(term.resetScreen)

		feed := func(p []byte) {
			term.mu.Lock()
			term.replay.Write(p)
			term.vt.Feed(p)
			term.mu.Unlock()
		}
		feed([]byte("initial"))
		_ = term.screen()
		emu1 := term.screenState.emu

		// Resize 40x6 -> 80x12 -> 40x6 with output in between before next screen().
		term.mu.Lock()
		term.meta.Cols, term.meta.Rows = 80, 12
		term.vt.Resize(80, 12)
		term.mu.Unlock()
		feed([]byte("\x1b[12;1Hwide"))
		term.mu.Lock()
		term.meta.Cols, term.meta.Rows = 40, 6
		term.vt.Resize(40, 6)
		term.mu.Unlock()
		feed([]byte("\x1b[2J\x1b[1;1Hbounced"))

		sc := term.screen()
		if term.screenState.emu == emu1 {
			t.Fatal("resize bounce back to same size did not trigger rebuild")
		}
		if !strings.Contains(strings.Join(sc.Lines, "\n"), "bounced") {
			t.Fatalf("unexpected screen after bounce: %+v", sc.Lines)
		}
	})
}

// Finding 3: dialDaemonContext classifies busy/EOF hello failures as ErrNoAnswer
// (never ErrUnavailable), returns *RemoteError directly on !reply.OK refusals
// without spawning, and reserves ErrUnavailable strictly for socket dial errors.
func TestDialDaemonClassifiesBusyRefusalAndUnavailable(t *testing.T) {
	t.Parallel()

	t.Run("busy_hello_eof_returns_no_answer_and_never_spawns", func(t *testing.T) {
		c := observationWire(t, func(conn net.Conn) {
			var hello Request
			_ = readJSON(conn, &hello)
			// Close immediately before replying to hello -> busyError{io.EOF}.
		})
		var spawned atomic.Int32
		c.Spawn = func() error { spawned.Add(1); return nil }

		_, err := c.List()
		if !errors.Is(err, ErrNoAnswer) || errors.Is(err, ErrUnavailable) {
			t.Fatalf("List on busy hello EOF = %v, want ErrNoAnswer and not ErrUnavailable", err)
		}
		if spawned.Load() != 0 {
			t.Fatalf("Spawn called %d times on busy daemon, want 0", spawned.Load())
		}

		// Without Spawn configured, still ErrNoAnswer (never ErrUnavailable).
		c.Spawn = nil
		_, err = c.List()
		if !errors.Is(err, ErrNoAnswer) || errors.Is(err, ErrUnavailable) {
			t.Fatalf("List (Spawn=nil) on busy hello EOF = %v, want ErrNoAnswer and not ErrUnavailable", err)
		}
	})

	t.Run("hello_refusal_returns_remote_error_and_never_spawns", func(t *testing.T) {
		const refusal = "后台任务 worker（自主级别 readonly）不能直接连接 ptyd 操作终端"
		c := observationWire(t, func(conn net.Conn) {
			var hello Request
			if readJSON(conn, &hello) == nil {
				_ = WriteJSON(conn, Response{OK: false, Error: refusal})
			}
		})
		var spawned atomic.Int32
		c.Spawn = func() error { spawned.Add(1); return nil }

		_, err := c.List()
		var remote *RemoteError
		if !errors.As(err, &remote) || remote.Msg != refusal {
			t.Fatalf("List on hello refusal = %v, want *RemoteError{%q}", err, refusal)
		}
		if errors.Is(err, ErrUnavailable) || errors.Is(err, ErrNoAnswer) {
			t.Fatalf("hello refusal unexpectedly wrapped ErrUnavailable/ErrNoAnswer: %v", err)
		}
		if !strings.Contains(err.Error(), "后台任务 worker") {
			t.Fatalf("hello refusal lost substring: %v", err)
		}
		if spawned.Load() != 0 {
			t.Fatalf("Spawn called %d times on explicit hello refusal, want 0", spawned.Load())
		}
	})

	t.Run("post_spawn_hello_refusal_returns_remote_error_immediately", func(t *testing.T) {
		sock := filepath.Join(shortTemp(t), SocketName)
		var ln net.Listener
		t.Cleanup(func() {
			if ln != nil {
				ln.Close()
			}
		})
		var spawned atomic.Int32
		c := &Client{
			Socket: sock,
			Spawn: func() error {
				spawned.Add(1)
				var err error
				ln, err = net.Listen("unix", sock)
				if err != nil {
					return err
				}
				go func() {
					for {
						conn, err := ln.Accept()
						if err != nil {
							return
						}
						go func(conn net.Conn) {
							defer conn.Close()
							var hello Request
							if readJSON(conn, &hello) == nil {
								_ = WriteJSON(conn, Response{OK: false, Error: "protocol version 99 required"})
							}
						}(conn)
					}
				}()
				return nil
			},
		}
		start := time.Now()
		_, err := c.List()
		var remote *RemoteError
		if !errors.As(err, &remote) || remote.Msg != "protocol version 99 required" {
			t.Fatalf("post-spawn refusal = %v, want *RemoteError", err)
		}
		if errors.Is(err, ErrUnavailable) {
			t.Fatalf("post-spawn refusal wrapped ErrUnavailable: %v", err)
		}
		if spawned.Load() != 1 {
			t.Fatalf("Spawn called %d times, want 1", spawned.Load())
		}
		if d := time.Since(start); d > 2*time.Second {
			t.Fatalf("post-spawn refusal polled unnecessarily for %v", d)
		}
	})

	t.Run("no_listener_returns_unavailable", func(t *testing.T) {
		c := &Client{Socket: filepath.Join(shortTemp(t), SocketName)}
		_, err := c.List()
		if !errors.Is(err, ErrUnavailable) || errors.Is(err, ErrNoAnswer) {
			t.Fatalf("List with no listener = %v, want ErrUnavailable and not ErrNoAnswer", err)
		}
	})
}

type mockCreateSession struct {
	pid         int
	readStarted chan struct{}
	readOnce    sync.Once
	closed      chan struct{}
	closeOnce   sync.Once
	gateCalled  atomic.Int32
	onGate      func()
}

func newMockCreateSession(pid int, onGate func()) *mockCreateSession {
	return &mockCreateSession{
		pid:         pid,
		readStarted: make(chan struct{}),
		closed:      make(chan struct{}),
		onGate:      onGate,
	}
}

func (m *mockCreateSession) BindTerminal(*terminal) {}
func (m *mockCreateSession) ReleaseStartGate() {
	if m.gateCalled.Add(1) == 1 && m.onGate != nil {
		m.onGate()
	}
}
func (m *mockCreateSession) HCAddr() string   { return "mock-addr" }
func (m *mockCreateSession) SetWSName(string) {}
func (m *mockCreateSession) Read([]byte) (int, error) {
	m.readOnce.Do(func() { close(m.readStarted) })
	<-m.closed
	return 0, os.ErrClosed
}
func (m *mockCreateSession) WriteInput(*terminal, []byte, bool, uint64, func() error) error {
	return nil
}
func (m *mockCreateSession) WriteStartup(*terminal, int, []byte, string, string, int64, int, int) error {
	return nil
}
func (m *mockCreateSession) Resize(int, int) error { return nil }
func (m *mockCreateSession) PID() int              { return m.pid }
func (m *mockCreateSession) ForegroundPGRP() int   { return 0 }
func (m *mockCreateSession) FlushInput() error     { return nil }
func (m *mockCreateSession) SetOutputPaused(bool)  {}
func (m *mockCreateSession) Wait() int             { <-m.closed; return 0 }
func (m *mockCreateSession) Hangup(int, <-chan struct{}, <-chan struct{}) <-chan struct{} {
	ch := make(chan struct{})
	close(ch)
	return ch
}
func (m *mockCreateSession) OnRename(string)                     {}
func (m *mockCreateSession) OnAttachAgent(string, string) error  { return nil }
func (m *mockCreateSession) OnReleaseAgent()                     {}
func (m *mockCreateSession) Close() error {
	m.closeOnce.Do(func() { close(m.closed) })
	return nil
}

type mockCreateBackend struct {
	startFn func(spec sessionStartSpec) (ptySession, error)
}

func (b *mockCreateBackend) BindServer(*Server)                                        {}
func (b *mockCreateBackend) Start(spec sessionStartSpec) (ptySession, error)           { return b.startFn(spec) }
func (b *mockCreateBackend) ClaimOrReadopt(*Server, string, RestorePaths) (int, error) { return 0, nil }
func (b *mockCreateBackend) SyncExternal(*Server, string)                              {}
func (b *mockCreateBackend) SyncWorkspaceName(*Server, string, string, []string)       {}
func (b *mockCreateBackend) Close()                                                    {}
func (b *mockCreateBackend) CloseDetach()                                              {}

// Finding 4a: Server.create(AwaitViewer: true) runs backend.Start outside s.mu,
// coordinates lookup(id) via s.creating[id], holds HoldStartGate until
// s.terms[id] is registered and readLoop is launched, and releases the gate on
// s.closed so no FIFO/dir leaks.
func TestServerCreateAwaitViewerDoesNotBlockGlobalLockAndReleasesGate(t *testing.T) {
	t.Parallel()

	t.Run("concurrent_ops_and_lookup_wait_and_gate_order", func(t *testing.T) {
		dir := t.TempDir()
		srv := NewServer()
		defer srv.Close()

		existing := &terminal{
			server:   srv,
			meta:     Info{ID: "t-existing", Cols: 80, Rows: 24, Alive: true},
			replay:   newRing(1024),
			vt:       newVT(),
			clients:  map[*client]struct{}{},
			exited:   make(chan struct{}),
			killDone: make(chan struct{}),
			readDone: make(chan struct{}),
		}
		existing.cond = sync.NewCond(&existing.mu)
		close(existing.exited)
		close(existing.readDone)
		srv.mu.Lock()
		srv.terms[existing.meta.ID] = existing
		srv.mu.Unlock()

		inStart := make(chan sessionStartSpec, 1)
		proceedStart := make(chan struct{})
		gateReleased := make(chan struct{}, 1)
		var registeredAtGate atomic.Bool
		var sess *mockCreateSession

		srv.mu.Lock()
		srv.backend = &mockCreateBackend{
			startFn: func(spec sessionStartSpec) (ptySession, error) {
				inStart <- spec
				<-proceedStart
				sess = newMockCreateSession(os.Getpid(), func() {
					srv.mu.Lock()
					_, ok := srv.terms[spec.ID]
					srv.mu.Unlock()
					registeredAtGate.Store(ok)
					gateReleased <- struct{}{}
				})
				return sess, nil
			},
		}
		srv.mu.Unlock()

		createDone := make(chan struct {
			term *terminal
			err  error
		}, 1)
		go func() {
			term, err := srv.create(CreateSpec{
				CWD:         dir,
				AwaitViewer: true,
				Command:     []string{"/bin/argo", "_agent", "run-1", "--await-viewer", "--", "codex"},
				Agent:       json.RawMessage(`{"run":"run-1","launch":"launch-1","engine":"codex"}`),
			})
			createDone <- struct {
				term *terminal
				err  error
			}{term, err}
		}()

		var spec sessionStartSpec
		select {
		case spec = <-inStart:
		case <-time.After(2 * time.Second):
			t.Fatal("create did not reach backend.Start")
		}
		if !spec.HoldStartGate {
			t.Fatal("expected HoldStartGate=true for viewer create")
		}

		// While create is blocked inside backend.Start, unrelated lookup and list
		// MUST succeed immediately without blocking on s.mu.
		unblocked := make(chan error, 1)
		go func() {
			got, err := srv.lookup(existing.meta.ID)
			if err != nil || got != existing {
				unblocked <- fmt.Errorf("lookup(existing) = (%v, %v)", got, err)
				return
			}
			resp := srv.request(Request{Op: "list"})
			if !resp.OK || len(resp.Terminals) != 1 {
				unblocked <- fmt.Errorf("list during Start = %+v", resp)
				return
			}
			unblocked <- nil
		}()
		select {
		case err := <-unblocked:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(500 * time.Millisecond):
			close(proceedStart)
			t.Fatal("Server.create held s.mu across backend.Start, blocking unrelated list/lookup")
		}

		// Simulate FIFO-fallback race: wrapper calls lookup(spec.ID) while create
		// is still inside backend.Start. It must block on s.creating[spec.ID]
		// rather than returning "terminal not found".
		lookupRes := make(chan struct {
			term *terminal
			err  error
		}, 1)
		go func() {
			term, err := srv.lookup(spec.ID)
			lookupRes <- struct {
				term *terminal
				err  error
			}{term, err}
		}()
		select {
		case res := <-lookupRes:
			close(proceedStart)
			t.Fatalf("lookup(%s) returned prematurely while create was in flight: %+v", spec.ID, res)
		case <-time.After(40 * time.Millisecond):
		}

		// Unblock backend.Start and verify gate release order + lookup completion.
		close(proceedStart)
		res := <-createDone
		if res.err != nil || res.term == nil || res.term.meta.ID != spec.ID {
			t.Fatalf("create failed: %+v", res)
		}
		select {
		case <-gateReleased:
		case <-time.After(2 * time.Second):
			t.Fatal("ReleaseStartGate was never called")
		}
		if !registeredAtGate.Load() {
			t.Fatal("ReleaseStartGate ran before s.terms[id] was registered")
		}
		select {
		case <-sess.readStarted:
		case <-time.After(2 * time.Second):
			t.Fatal("readLoop did not start")
		}
		select {
		case lres := <-lookupRes:
			if lres.err != nil || lres.term != res.term {
				t.Fatalf("waiting lookup(%s) = (%v, %v), want %v", spec.ID, lres.term, lres.err, res.term)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("waiting lookup did not unblock after create finished")
		}
		res.term.close()
	})

	t.Run("closed_server_releases_start_gate_and_unblocks_lookup", func(t *testing.T) {
		dir := t.TempDir()
		srv := NewServer()

		inStart := make(chan string, 1)
		proceedStart := make(chan struct{})
		var sess *mockCreateSession
		srv.mu.Lock()
		srv.backend = &mockCreateBackend{
			startFn: func(spec sessionStartSpec) (ptySession, error) {
				inStart <- spec.ID
				<-proceedStart
				sess = newMockCreateSession(0, nil)
				return sess, nil
			},
		}
		srv.mu.Unlock()

		createErr := make(chan error, 1)
		go func() {
			_, err := srv.create(CreateSpec{
				CWD:         dir,
				AwaitViewer: true,
				Command:     []string{"/bin/argo", "_agent", "run-2", "--await-viewer", "--", "codex"},
				Agent:       json.RawMessage(`{"run":"run-2","launch":"launch-2","engine":"codex"}`),
			})
			createErr <- err
		}()

		id := <-inStart
		lookupErr := make(chan error, 1)
		go func() {
			_, err := srv.lookup(id)
			lookupErr <- err
		}()
		time.Sleep(20 * time.Millisecond)

		srv.Close()
		close(proceedStart)

		if err := <-createErr; err == nil || !strings.Contains(err.Error(), "shutting down") {
			t.Fatalf("create on closed server = %v, want shutting down", err)
		}
		if sess == nil || sess.gateCalled.Load() == 0 {
			t.Fatal("ReleaseStartGate was not called on s.closed error path")
		}
		select {
		case err := <-lookupErr:
			if err == nil {
				t.Fatal("lookup on failed create unexpectedly succeeded")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("lookup hung after create failed on s.closed")
		}
	})
}

// Finding 4b: hcBackend.SyncExternal updates lastExternalSync on fc.TerminalList
// errors so degraded herdr-core hits the 200ms cooldown instead of blocking
// every list/search serially for 1.5s.
func TestHCBackendSyncExternalCooldownOnFramedClientError(t *testing.T) {
	t.Parallel()

	var listCalls atomic.Int32
	cClient, cServer := net.Pipe()
	defer cServer.Close()

	go func() {
		defer cServer.Close()
		br := bufio.NewReader(cServer)
		line, err := br.ReadBytes('\n')
		if err != nil {
			return
		}
		var req struct {
			ID json.RawMessage `json:"id"`
		}
		_ = json.Unmarshal(line, &req)
		_, _ = cServer.Write([]byte(`{"jsonrpc":"2.0","id":` + string(bytes.TrimSpace(req.ID)) + `,"result":{"generation":1,"version":"0.1.22","core":{"id":"c1","name":"m"},"framed":true}}` + "\n"))
		for {
			ch, kind, payload, err := readMockHCFrame(br)
			if err != nil {
				return
			}
			if ch == 0 && kind == herdrcore.FrameData {
				var rpc struct {
					ID     json.RawMessage `json:"id"`
					Method string          `json:"method"`
				}
				_ = json.Unmarshal(payload, &rpc)
				if rpc.Method == "terminal.list" {
					listCalls.Add(1)
					resp := `{"jsonrpc":"2.0","id":` + string(bytes.TrimSpace(rpc.ID)) + `,"error":{"code":-32000,"message":"degraded"}}`
					_, _ = cServer.Write(encodeMockHCFrame(0, herdrcore.FrameData, []byte(resp)))
				}
			}
		}
	}()

	fc, err := herdrcore.NewFramedClient(herdrcore.ClientOptions{
		Socket: "/tmp/unused-hc-syncext.sock",
		DialFunc: func(_ context.Context, _ string) (net.Conn, error) {
			return cClient, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer fc.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, err := fc.Connect(ctx); err != nil {
		t.Fatalf("fc.Connect: %v", err)
	}
	if fc.ReconnectGeneration() == 0 {
		t.Fatal("framed client did not increment reconnect generation")
	}

	srv := NewServer()
	hcb := newHCBackend("inst-syncext")
	hcb.fc = fc
	hcb.resolved = true

	hcb.SyncExternal(srv, "")
	hcb.SyncExternal(srv, "")
	hcb.SyncExternal(srv, "")

	if n := listCalls.Load(); n != 1 {
		t.Fatalf("SyncExternal issued %d TerminalList RPCs across immediate retries after error, want 1 (200ms cooldown)", n)
	}
}

// Finding 4a (real hcBackend): HoldStartGate keeps the child blocked on the
// ahc-gate FIFO until ReleaseStartGate() is called, then lets it exec cleanly.
func TestHCBackendHoldStartGateHoldsAndReleases(t *testing.T) {
	t.Parallel()

	dir := shortTemp(t)
	hcSock := filepath.Join(dir, "gate-hc.sock")
	t.Cleanup(func() { stopTestHCSocket(hcSock) })

	marker := filepath.Join(dir, "ran")
	hcb := newHCBackend("inst-hold-gate")
	hcb.sockPath = hcSock
	hcb.owned = true
	hcb.resolved = true
	defer hcb.Close()

	sess, err := hcb.Start(sessionStartSpec{
		ID:            "t-hold-gate",
		CWD:           dir,
		Title:         "gate",
		OrigArgv0:     "/bin/sh",
		Command:       []string{"/bin/sh", "-c", "touch " + marker + "; sleep 30"},
		Env:           os.Environ(),
		Cols:          80,
		Rows:          24,
		HoldStartGate: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		sess.ReleaseStartGate()
		_ = sess.Close()
	}()

	// While gate is held, child must NOT have executed the touch command.
	time.Sleep(120 * time.Millisecond)
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("child executed before ReleaseStartGate() was called")
	}

	// Releasing the gate unblocks the child and executes the command promptly.
	sess.ReleaseStartGate()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(marker); err == nil {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("child did not execute after ReleaseStartGate()")
}

// PTYD-01: Huge CSI parameters (2147483646) on REP ('b'), ECH ('X'), CHT ('I'),
// and CBT ('Z') must be clamped dynamically in RenderScreen, terminal.screen(),
// and trustObserver.observe() (including after Resize), while preserving
// in-bounds, 0, and missing-parameter semantics.
func TestScreenClampsCSIDoSRepeatEraseAndTabParams(t *testing.T) {
	t.Parallel()

	dosPayloads := []struct {
		name string
		seq  string
	}{
		{"REP_b", "A\x1b[2147483646b\r\nOK"},
		{"ECH_X", "hello\x1b[1G\x1b[2147483646X\r\nOK"},
		{"CHT_I", "a\x1b[2147483646I\r\nOK"},
		{"CBT_Z", "hello world\x1b[2147483646Z\r\nOK"},
		{"subparam_HasMore", "A\x1b[2147483646:1b\r\nOK"},
	}

	for _, tc := range dosPayloads {
		t.Run("RenderScreen_"+tc.name, func(t *testing.T) {
			start := time.Now()
			sc := RenderScreen([]byte(tc.seq), 80, 24)
			if d := time.Since(start); d > 500*time.Millisecond {
				t.Fatalf("RenderScreen(%s) took %v (unclamped O(n) loop)", tc.name, d)
			}
			if !strings.Contains(strings.Join(sc.Lines, "\n"), "OK") {
				t.Fatalf("RenderScreen(%s) lost trailing text: %+v", tc.name, sc.Lines)
			}
		})

		t.Run("terminal_screen_"+tc.name, func(t *testing.T) {
			term := &terminal{
				meta:   Info{Cols: 60, Rows: 12, Alive: true},
				replay: newRing(ReplaySize),
				vt:     newVT(),
			}
			term.vt.Resize(60, 12)
			t.Cleanup(term.resetScreen)

			term.replay.Write([]byte(tc.seq))
			term.vt.Feed([]byte(tc.seq))
			start := time.Now()
			sc := term.screen()
			if d := time.Since(start); d > 500*time.Millisecond {
				t.Fatalf("terminal.screen(%s) took %v", tc.name, d)
			}
			if !strings.Contains(strings.Join(sc.Lines, "\n"), "OK") {
				t.Fatalf("terminal.screen(%s) lost trailing text: %+v", tc.name, sc.Lines)
			}

			// Verify dynamic clamping holds after shrinking via Resize.
			term.mu.Lock()
			term.meta.Cols, term.meta.Rows = 20, 6
			term.vt.Resize(20, 6)
			term.replay.Write([]byte("\r\n" + tc.seq))
			term.vt.Feed([]byte("\r\n" + tc.seq))
			term.mu.Unlock()
			start = time.Now()
			sc2 := term.screen()
			if d := time.Since(start); d > 500*time.Millisecond {
				t.Fatalf("post-resize terminal.screen(%s) took %v", tc.name, d)
			}
			if sc2.Cols != 20 || sc2.Rows != 6 {
				t.Fatalf("post-resize dims: %dx%d", sc2.Cols, sc2.Rows)
			}
		})

		t.Run("trustObserver_"+tc.name, func(t *testing.T) {
			emu := newScreenEmulator(80, 24)
			emu.Resize(30, 8)
			tr := &trustObserver{
				emu:     emu,
				path:    "/tmp/example-work",
				run:     "run-dos",
				cols:    30,
				rows:    8,
				phase:   trustWaitScreen,
				feedEnd: -1,
			}
			start := time.Now()
			tr.observe(nil, []byte(tc.seq), int64(len(tc.seq)))
			if d := time.Since(start); d > 500*time.Millisecond {
				t.Fatalf("trustObserver.observe(%s) took %v", tc.name, d)
			}
		})
	}

	// Verify in-bounds, 0, and missing-parameter semantics remain exact.
	t.Run("exact_in_bounds_and_zero_missing_semantics", func(t *testing.T) {
		// REP: 'A' + CSI 4 b -> "AAAAA"; 'B' + CSI b (missing -> default 1) -> "BB";
		// 'C' + CSI 0 b (explicit 0 -> 0 repeats in vt@v0.1.0) -> "C".
		scRep := RenderScreen([]byte("A\x1b[4b|B\x1b[b|C\x1b[0b"), 40, 4)
		if got := strings.TrimRight(scRep.Lines[0], " "); got != "AAAAA|BB|C" {
			t.Fatalf("REP semantics = %q, want %q", got, "AAAAA|BB|C")
		}

		// ECH: "abcdef" -> col 2 -> CSI 3 X erases 'b','c','d' leaving "a   ef";
		// CSI X (missing) and CSI 0 X both erase 1 char in vt@v0.1.0 (eraseCharacter clamps n<=0 to 1).
		scEch := RenderScreen([]byte("abcdef\x1b[2G\x1b[3X"), 40, 4)
		if got := strings.TrimRight(scEch.Lines[0], " "); got != "a   ef" {
			t.Fatalf("ECH in-bounds = %q, want %q", got, "a   ef")
		}
		scEchDef := RenderScreen([]byte("abc\x1b[2G\x1b[X"), 40, 4)
		if got := strings.TrimRight(scEchDef.Lines[0], " "); got != "a c" {
			t.Fatalf("ECH missing param = %q, want %q", got, "a c")
		}
		scEch0 := RenderScreen([]byte("abc\x1b[2G\x1b[0X"), 40, 4)
		if got := strings.TrimRight(scEch0.Lines[0], " "); got != "a c" {
			t.Fatalf("ECH 0 param = %q, want %q", got, "a c")
		}

		// CHT / CBT: default tabstops every 8 columns (0, 8, 16, 24...).
		scTab := RenderScreen([]byte("\x1b[2IX"), 40, 4)
		if scTab.CursorX != 17 || !strings.HasPrefix(scTab.Lines[0], strings.Repeat(" ", 16)+"X") {
			t.Fatalf("CHT 2 = line=%q curX=%d", scTab.Lines[0], scTab.CursorX)
		}
		scBack := RenderScreen([]byte("\x1b[2I\x1b[1ZY"), 40, 4)
		if scBack.CursorX != 9 || !strings.HasPrefix(scBack.Lines[0], strings.Repeat(" ", 8)+"Y") {
			t.Fatalf("CBT 1 = line=%q curX=%d", scBack.Lines[0], scBack.CursorX)
		}
		// Missing param defaults to 1 tab stop (col 8), explicit 0 moves 0 stops (col 0).
		scTabDef := RenderScreen([]byte("\x1b[IX"), 40, 4)
		if scTabDef.CursorX != 9 {
			t.Fatalf("CHT missing param curX=%d, want 9", scTabDef.CursorX)
		}
		scTab0 := RenderScreen([]byte("\x1b[0IX"), 40, 4)
		if scTab0.CursorX != 1 {
			t.Fatalf("CHT 0 curX=%d, want 1", scTab0.CursorX)
		}
	})
}

type raceShutdownBackend struct {
	inner        *hcBackend
	started      chan ptySession
	releaseStart chan struct{}
	closeCalled  atomic.Bool
	preCloseErr  error
}

func (b *raceShutdownBackend) BindServer(s *Server) { b.inner.BindServer(s) }
func (b *raceShutdownBackend) Start(spec sessionStartSpec) (ptySession, error) {
	sess, err := b.inner.Start(spec)
	if err != nil {
		return nil, err
	}
	b.started <- sess
	<-b.releaseStart
	return sess, nil
}
func (b *raceShutdownBackend) ClaimOrReadopt(s *Server, sock string, paths RestorePaths) (int, error) {
	return b.inner.ClaimOrReadopt(s, sock, paths)
}
func (b *raceShutdownBackend) SyncExternal(s *Server, id string) { b.inner.SyncExternal(s, id) }
func (b *raceShutdownBackend) SyncWorkspaceName(s *Server, ws, name string, folders []string) {
	b.inner.SyncWorkspaceName(s, ws, name, folders)
}
func (b *raceShutdownBackend) checkCleanBeforeBackendClose() {
	owned := true
	cl, err := herdrcore.NewClient(herdrcore.ClientOptions{
		Socket:    b.inner.sockPath,
		Owned:     &owned,
		AutoStart: false,
	})
	if err != nil {
		b.preCloseErr = fmt.Errorf("probe client before backend close: %w", err)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	list, err := cl.TerminalList(ctx, herdrcore.ListParams{All: true})
	if err != nil {
		b.preCloseErr = fmt.Errorf("TerminalList before backend close: %w", err)
		return
	}
	if len(list.Terminals) != 0 {
		b.preCloseErr = fmt.Errorf("orphaned herdr-core terminals remained before backend close: %+v", list.Terminals)
	}
}
func (b *raceShutdownBackend) Close() {
	b.closeCalled.Store(true)
	b.checkCleanBeforeBackendClose()
	b.inner.Close()
}
func (b *raceShutdownBackend) CloseDetach() {
	b.closeCalled.Store(true)
	b.checkCleanBeforeBackendClose()
	b.inner.CloseDetach()
}

type closedCheckSession struct {
	mockCreateSession
	hangupSawClosedExited atomic.Bool
	hangupReturned        atomic.Bool
	gateAfterHangup       atomic.Bool
}

func (m *closedCheckSession) ReleaseStartGate() {
	if m.gateCalled.Add(1) == 1 {
		m.gateAfterHangup.Store(m.hangupReturned.Load())
	}
}

func (m *closedCheckSession) Hangup(_ int, exited <-chan struct{}, _ <-chan struct{}) <-chan struct{} {
	select {
	case <-exited:
		m.hangupSawClosedExited.Store(true)
	default:
	}
	ch := make(chan struct{})
	go func() {
		time.Sleep(20 * time.Millisecond)
		m.hangupReturned.Store(true)
		close(ch)
	}()
	return ch
}

// Regression: Server.create() racing Server.Close() or Server.CloseDetach()
// must wait for s.wg before closing the backend (keeping hcBackend.fc open for
// removeFromHC), detect gated shell exit promptly via local exited polling
// instead of stalling killGrace (3s), keep ReleaseStartGate() after Hangup so
// the wrapped command never execs, and leave zero orphaned herdr-core terminals.
func TestServerCreateRacingShutdownDoesNotStallOrLeakHC(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		detach bool
	}{
		{name: "Close", detach: false},
		{name: "CloseDetach", detach: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			dir := shortTemp(t)
			sock := filepath.Join(dir, SocketName)
			hcSock := filepath.Join(dir, "race-hc.sock")
			t.Cleanup(func() { stopTestHCSocket(hcSock) })

			marker := filepath.Join(dir, "exec-ran")
			fakeAgent := filepath.Join(dir, "fake-agent.sh")
			if err := os.WriteFile(fakeAgent, []byte("#!/bin/sh\ntouch '"+marker+"'\nsleep 30\n"), 0700); err != nil {
				t.Fatal(err)
			}

			srv := NewServer()
			if err := srv.Listen(sock); err != nil {
				t.Fatal(err)
			}

			hcb := newHCBackend(instanceIDForSocket(sock))
			hcb.sockPath = hcSock
			hcb.owned = true
			hcb.resolved = true
			hcb.BindServer(srv)

			wrapped := &raceShutdownBackend{
				inner:        hcb,
				started:      make(chan ptySession, 1),
				releaseStart: make(chan struct{}),
			}
			srv.mu.Lock()
			srv.backend = wrapped
			srv.mu.Unlock()

			serveDone := make(chan error, 1)
			go func() { serveDone <- srv.Serve() }()
			t.Cleanup(func() {
				select {
				case <-wrapped.releaseStart:
				default:
					close(wrapped.releaseStart)
				}
				srv.Close()
				<-serveDone
			})

			cl := &Client{Socket: sock}
			createErrCh := make(chan error, 1)
			go func() {
				_, err := cl.Create(CreateSpec{
					CWD:         dir,
					AwaitViewer: true,
					Command:     []string{fakeAgent, "_agent", "run-race", "--await-viewer", "--", "codex"},
					Agent:       json.RawMessage(`{"run":"run-race","launch":"launch-race","engine":"codex"}`),
				})
				createErrCh <- err
			}()

			var sess ptySession
			select {
			case sess = <-wrapped.started:
			case err := <-createErrCh:
				t.Fatalf("Create failed before reaching Start barrier: %v", err)
			case <-time.After(10 * time.Second):
				t.Fatal("Create did not reach backend.Start")
			}

			pid := sess.PID()
			startTok := procid.Start(pid)
			if pid <= 0 || startTok == "" {
				t.Fatalf("expected live gated shell PID, got pid=%d start=%q", pid, startTok)
			}

			closeDone := make(chan struct{})
			go func() {
				defer close(closeDone)
				if tc.detach {
					srv.CloseDetach()
				} else {
					srv.Close()
				}
			}()

			// Wait until shutdown has set s.closed and reached s.wg.Wait().
			for deadline := time.Now().Add(3 * time.Second); ; time.Sleep(5 * time.Millisecond) {
				srv.mu.Lock()
				closed := srv.closed
				srv.mu.Unlock()
				if closed {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("shutdown did not set s.closed")
				}
			}
			time.Sleep(40 * time.Millisecond)
			if wrapped.closeCalled.Load() {
				t.Fatal("backend Close/CloseDetach ran before s.wg.Wait() finished in-flight create handler")
			}

			releaseAt := time.Now()
			close(wrapped.releaseStart)

			select {
			case <-closeDone:
			case <-time.After(killGrace + 5*time.Second):
				t.Fatal("shutdown did not complete after releasing in-flight create")
			}
			elapsed := time.Since(releaseAt)
			if elapsed >= 2*time.Second {
				t.Fatalf("shutdown stalled for %v (killGrace=%v); expected prompt exit via local exited poll", elapsed, killGrace)
			}
			if !wrapped.closeCalled.Load() {
				t.Fatal("backend Close/CloseDetach was not called")
			}
			if wrapped.preCloseErr != nil {
				t.Fatal(wrapped.preCloseErr)
			}

			select {
			case err := <-createErrCh:
				if err == nil {
					t.Fatal("Create unexpectedly succeeded during shutdown")
				}
			case <-time.After(3 * time.Second):
				t.Fatal("Create client call did not finish")
			}

			if _, err := os.Stat(marker); err == nil {
				t.Fatal("gated child executed wrapped command because ReleaseStartGate ran before Hangup killed it")
			} else if !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("stat marker: %v", err)
			}

			if got := procid.Start(pid); got == startTok {
				t.Fatalf("gated shell pid=%d is still alive after shutdown", pid)
			}

			// Verify herdr-core has zero leftover terminals after shutdown completes.
			owned := true
			probe, err := herdrcore.NewClient(herdrcore.ClientOptions{
				Socket:    hcSock,
				Owned:     &owned,
				AutoStart: false,
			})
			if err != nil {
				t.Fatalf("probe client: %v", err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			list, err := probe.TerminalList(ctx, herdrcore.ListParams{All: true})
			if err != nil {
				if tc.detach || !errors.Is(err, herdrcore.ErrNoSocket) {
					t.Fatalf("TerminalList after %s: %v", tc.name, err)
				}
			} else if len(list.Terminals) != 0 {
				t.Fatalf("leaked herdr-core terminals after %s: %+v", tc.name, list.Terminals)
			}
		})
	}

	t.Run("zero_pid_closes_exited_immediately_and_releases_gate_after_hangup", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		srv := NewServer()

		inStart := make(chan struct{}, 1)
		releaseStart := make(chan struct{})
		sess := &closedCheckSession{mockCreateSession: *newMockCreateSession(0, nil)}

		srv.mu.Lock()
		srv.backend = &mockCreateBackend{
			startFn: func(sessionStartSpec) (ptySession, error) {
				inStart <- struct{}{}
				<-releaseStart
				return sess, nil
			},
		}
		srv.mu.Unlock()

		errCh := make(chan error, 1)
		go func() {
			_, err := srv.create(CreateSpec{
				CWD:         dir,
				AwaitViewer: true,
				Command:     []string{"/bin/argo", "_agent", "run-zero", "--await-viewer", "--", "codex"},
				Agent:       json.RawMessage(`{"run":"run-zero","launch":"launch-zero","engine":"codex"}`),
			})
			errCh <- err
		}()

		<-inStart
		srv.Close()
		close(releaseStart)

		if err := <-errCh; err == nil || !strings.Contains(err.Error(), "shutting down") {
			t.Fatalf("create on closed server = %v, want shutting down", err)
		}
		if !sess.hangupSawClosedExited.Load() {
			t.Fatal("expected exited channel passed to Hangup to be closed immediately for pid<=0")
		}
		if !sess.gateAfterHangup.Load() {
			t.Fatal("ReleaseStartGate ran before Hangup completed")
		}
	})
}
