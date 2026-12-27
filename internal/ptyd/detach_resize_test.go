package ptyd

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"loom/internal/herdrcore"
)

type detachTestSession struct {
	mu           sync.Mutex
	cols         int
	rows         int
	resizeLog    [][2]int
	onResize     func(cols, rows int)
	onFgPGRP     func() int
	hangupCalled atomic.Bool
	closed       atomic.Bool
	closedCh     chan struct{}
	closeOnce    sync.Once
}

func newDetachTestSession(cols, rows int) *detachTestSession {
	return &detachTestSession{
		cols:     cols,
		rows:     rows,
		closedCh: make(chan struct{}),
	}
}

func (s *detachTestSession) BindTerminal(*terminal) {}
func (s *detachTestSession) ReleaseStartGate()      {}
func (s *detachTestSession) HCAddr() string         { return "" }
func (s *detachTestSession) SetWSName(string)       {}
func (s *detachTestSession) Read([]byte) (int, error) {
	<-s.closedCh
	return 0, io.EOF
}
func (s *detachTestSession) WriteInput(*terminal, []byte, bool, uint64, func() error) error {
	return nil
}
func (s *detachTestSession) WriteStartup(*terminal, int, []byte, string, string, int64, int, int) error {
	return nil
}
func (s *detachTestSession) Resize(cols, rows int) error {
	s.mu.Lock()
	s.cols, s.rows = cols, rows
	s.resizeLog = append(s.resizeLog, [2]int{cols, rows})
	fn := s.onResize
	s.mu.Unlock()
	if fn != nil {
		fn(cols, rows)
	}
	return nil
}
func (s *detachTestSession) PID() int { return os.Getpid() }
func (s *detachTestSession) ForegroundPGRP() int {
	if s.onFgPGRP != nil {
		return s.onFgPGRP()
	}
	return 0
}
func (s *detachTestSession) FlushInput() error    { return nil }
func (s *detachTestSession) SetOutputPaused(bool) {}
func (s *detachTestSession) Wait() int            { <-s.closedCh; return 0 }
func (s *detachTestSession) OnRename(string)      {}
func (s *detachTestSession) OnAttachAgent(string, string) error {
	return nil
}
func (s *detachTestSession) OnReleaseAgent() {}
func (s *detachTestSession) Hangup(int, <-chan struct{}, <-chan struct{}) <-chan struct{} {
	s.hangupCalled.Store(true)
	_ = s.Close()
	done := make(chan struct{})
	close(done)
	return done
}
func (s *detachTestSession) Close() error {
	s.closed.Store(true)
	s.closeOnce.Do(func() { close(s.closedCh) })
	return nil
}

type detachTestBackend struct {
	mu                sync.Mutex
	sessions          map[string]*detachTestSession
	onStart           func(spec sessionStartSpec, sess *detachTestSession)
	closeDetachCalled atomic.Bool
}

func (b *detachTestBackend) BindServer(*Server) {}
func (b *detachTestBackend) Start(spec sessionStartSpec) (ptySession, error) {
	sess := newDetachTestSession(spec.Cols, spec.Rows)
	b.mu.Lock()
	if b.sessions == nil {
		b.sessions = map[string]*detachTestSession{}
	}
	b.sessions[spec.ID] = sess
	fn := b.onStart
	b.mu.Unlock()
	if fn != nil {
		fn(spec, sess)
	}
	return sess, nil
}
func (b *detachTestBackend) ClaimOrReadopt(_ *Server, _ string, paths RestorePaths) (int, error) {
	return claimPrevious(paths)
}
func (b *detachTestBackend) SyncExternal(*Server, string)                        {}
func (b *detachTestBackend) SyncWorkspaceName(*Server, string, string, []string) {}
func (b *detachTestBackend) Close()                                              {}
func (b *detachTestBackend) CloseDetach()                                        { b.closeDetachCalled.Store(true) }

// Regression (schp-1): mutations committed while detach-shutdown's pre-flight
// flushPersist() is running (before CloseDetach sets s.closed = true) must be
// durably written to ptyd-v1-terminals.json by CloseDetach's post-freeze flush
// after s.wg.Wait() completes, without self-deadlocking on detach-shutdown.
func TestCloseDetachFlushesConcurrentCreateAndRenameAfterFreeze(t *testing.T) {
	t.Parallel()

	dir := shortTemp(t)
	sock := filepath.Join(dir, SocketName)
	backend := &detachTestBackend{}

	var gateEnabled atomic.Bool
	inFlush := make(chan struct{})
	releaseFlush := make(chan struct{})
	var firstID string

	backend.onStart = func(spec sessionStartSpec, sess *detachTestSession) {
		if firstID == "" {
			firstID = spec.ID
			sess.onFgPGRP = func() int {
				if gateEnabled.Swap(false) {
					close(inFlush)
					<-releaseFlush
				}
				return 0
			}
		}
	}

	srv := NewServer()
	srv.backend = backend
	if err := srv.Listen(sock); err != nil {
		t.Fatal(err)
	}
	servedDone := make(chan struct{})
	var serveErr error
	go func() {
		defer close(servedDone)
		serveErr = srv.Serve()
	}()
	t.Cleanup(func() {
		select {
		case <-releaseFlush:
		default:
			close(releaseFlush)
		}
		srv.Close()
		<-servedDone
	})

	cl := &Client{Socket: sock}
	t1, err := cl.Create(CreateSpec{WS: "w1", CWD: dir, Title: "before-detach", Command: []string{"/bin/sh"}})
	if err != nil {
		t.Fatalf("create t1: %v", err)
	}

	// Ensure initial manifest write is complete before arming the detach gate.
	if err := srv.flushPersist(); err != nil {
		t.Fatalf("initial flushPersist: %v", err)
	}

	// Inject an unclaimed entry to verify flushDetachManifest preserves it too.
	srv.mu.Lock()
	srv.persist.unclaimed = append(srv.persist.unclaimed, ManifestEntry{
		ID:      "t-unclaimed",
		WS:      "w0",
		CWD:     dir,
		Title:   "unclaimed",
		Created: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
	})
	srv.mu.Unlock()

	// Arm the flush gate so detach-shutdown pauses inside its pre-flight flushPersist().
	gateEnabled.Store(true)
	detachErrCh := make(chan error, 1)
	go func() {
		detachErrCh <- cl.DetachShutdown()
	}()

	select {
	case <-inFlush:
	case <-time.After(5 * time.Second):
		t.Fatal("detach-shutdown did not enter pre-flight flushPersist")
	}

	// While detach-shutdown is paused in flushPersist() (s.closed is still false),
	// commit a new terminal and rename t1 through live RPCs. Create now flushes
	// ptyd-v1-terminals.json synchronously, so start t2 concurrently and wait until
	// it is committed in srv.terms before releasing the pre-flight flush gate.
	type createResult struct {
		info Info
		err  error
	}
	create2Ch := make(chan createResult, 1)
	go func() {
		info, err := cl.Create(CreateSpec{WS: "w1", CWD: dir, Title: "created-during-detach", Command: []string{"/bin/sh"}})
		create2Ch <- createResult{info: info, err: err}
	}()
	var t2ID string
	deadline := time.Now().Add(5 * time.Second)
	for t2ID == "" {
		srv.mu.Lock()
		for id := range srv.terms {
			if id != t1.ID {
				t2ID = id
				break
			}
		}
		srv.mu.Unlock()
		if t2ID != "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("concurrent create t2 was not registered while detach-shutdown was paused in flushPersist")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if err := cl.Rename(t1.ID, "renamed-during-detach"); err != nil {
		t.Fatalf("concurrent rename t1: %v", err)
	}

	close(releaseFlush)

	select {
	case <-create2Ch:
	case <-time.After(5 * time.Second):
		t.Fatal("concurrent create t2 did not finish after releasing flush gate")
	}

	select {
	case err := <-detachErrCh:
		if err != nil {
			t.Fatalf("DetachShutdown failed: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("DetachShutdown hung (possible s.wg.Wait deadlock)")
	}

	select {
	case <-servedDone:
		if serveErr != nil {
			t.Fatalf("Serve returned error: %v", serveErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not exit after DetachShutdown")
	}

	if !backend.closeDetachCalled.Load() {
		t.Fatal("backend.CloseDetach was not called")
	}
	for _, id := range []string{t1.ID, t2ID} {
		backend.mu.Lock()
		sess := backend.sessions[id]
		backend.mu.Unlock()
		if sess == nil {
			t.Fatalf("missing session %s", id)
		}
		if sess.hangupCalled.Load() {
			t.Fatalf("session %s was hung up during detach", id)
		}
	}

	f, err := readManifest(PathsFor(sock).Manifest)
	if err != nil {
		t.Fatalf("readManifest after detach: %v", err)
	}
	byID := map[string]ManifestEntry{}
	for _, e := range f.Terminals {
		byID[e.ID] = e
	}
	if _, ok := byID["t-unclaimed"]; !ok {
		t.Fatalf("unclaimed entry dropped from detach manifest: %+v", f.Terminals)
	}
	got1, ok := byID[t1.ID]
	if !ok {
		t.Fatalf("t1 missing from detach manifest: %+v", f.Terminals)
	}
	if got1.Title != "renamed-during-detach" || !got1.Pinned {
		t.Fatalf("t1 rename lost in detach manifest: got title=%q pinned=%v", got1.Title, got1.Pinned)
	}
	got2, ok := byID[t2ID]
	if !ok {
		t.Fatalf("concurrently created t2 missing from detach manifest (orphaned): %+v", f.Terminals)
	}
	if got2.Title != "created-during-detach" {
		t.Fatalf("t2 title = %q, want created-during-detach", got2.Title)
	}
}

// Regression (schp-1): Server.remove() must refuse to hang up a terminal once
// s.closed is set by CloseDetach().
func TestRemoveRejectsAfterCloseDetach(t *testing.T) {
	t.Parallel()

	dir := shortTemp(t)
	sock := filepath.Join(dir, SocketName)
	backend := &detachTestBackend{}
	srv := NewServer()
	srv.backend = backend
	if err := srv.Listen(sock); err != nil {
		t.Fatal(err)
	}
	servedDone := make(chan struct{})
	go func() {
		defer close(servedDone)
		_ = srv.Serve()
	}()
	t.Cleanup(func() {
		srv.Close()
		<-servedDone
	})

	term, err := srv.create(CreateSpec{WS: "w1", CWD: dir, Title: "keep-alive", Command: []string{"/bin/sh"}})
	if err != nil {
		t.Fatal(err)
	}
	srv.CloseDetach()
	<-servedDone

	if err := srv.remove(term); err == nil {
		t.Fatal("expected remove after CloseDetach to return an error")
	}
	backend.mu.Lock()
	sess := backend.sessions[term.meta.ID]
	backend.mu.Unlock()
	if sess.hangupCalled.Load() {
		t.Fatal("remove hung up a terminal after CloseDetach set s.closed")
	}
}

// Regression (schp-3): concurrent terminal.resize() calls must serialize across
// sess.Resize and the terminal/vt/client update so PTY geometry and client state
// never invert.
func TestTerminalResizeSerializesConcurrentCallers(t *testing.T) {
	t.Parallel()

	sess := newDetachTestSession(90, 30)
	enteredFirst := make(chan struct{})
	releaseFirst := make(chan struct{})
	enteredSecond := make(chan struct{})
	sess.onResize = func(cols, rows int) {
		if cols == 120 && rows == 40 {
			close(enteredFirst)
			<-releaseFirst
		} else if cols == 80 && rows == 24 {
			close(enteredSecond)
		}
	}

	term := newTestTerminal(nil, Info{ID: "t-rz-serial", Alive: true, Cols: 90, Rows: 30}, 1024)
	term.sess = sess
	c := &client{notify: make(chan struct{}, 1)}
	term.clients[c] = struct{}{}

	err1 := make(chan error, 1)
	go func() { err1 <- term.resize(120, 40) }()

	select {
	case <-enteredFirst:
	case <-time.After(3 * time.Second):
		t.Fatal("first resize did not enter sess.Resize")
	}

	err2 := make(chan error, 1)
	go func() { err2 <- term.resize(80, 24) }()

	select {
	case <-enteredSecond:
		t.Fatal("second resize entered sess.Resize concurrently while first resize was in flight")
	case <-time.After(40 * time.Millisecond):
	}

	close(releaseFirst)

	if err := <-err1; err != nil {
		t.Fatalf("first resize error: %v", err)
	}
	if err := <-err2; err != nil {
		t.Fatalf("second resize error: %v", err)
	}

	sess.mu.Lock()
	ptyCols, ptyRows := sess.cols, sess.rows
	logCopy := append([][2]int(nil), sess.resizeLog...)
	sess.mu.Unlock()

	if len(logCopy) != 2 || logCopy[0] != [2]int{120, 40} || logCopy[1] != [2]int{80, 24} {
		t.Fatalf("backend resize order = %v, want [[120 40] [80 24]]", logCopy)
	}
	info := term.info()
	if info.Cols != ptyCols || info.Rows != ptyRows || info.Cols != 80 || info.Rows != 24 {
		t.Fatalf("term.info() = %dx%d, PTY = %dx%d, want 80x24", info.Cols, info.Rows, ptyCols, ptyRows)
	}
	term.mu.Lock()
	g, _ := term.vt.GeometryFrom(term.replay.End())
	var lastEv Event
	for _, qe := range c.events {
		if qe.ev.Type == "resize" {
			lastEv = qe.ev
		}
	}
	term.mu.Unlock()
	if g.Cols != 80 || g.Rows != 24 {
		t.Fatalf("vt geometry = %dx%d, want 80x24", g.Cols, g.Rows)
	}
	if lastEv.Type != "resize" || lastEv.Cols != 80 || lastEv.Rows != 24 {
		t.Fatalf("client last resize event = %+v, want 80x24", lastEv)
	}
}

// Regression (schp-3): an in-flight terminal.resize() must not overwrite a
// newer applyExternalResize() (including an ABA resize back to the pre-resize
// geometry).
func TestTerminalResizeDoesNotClobberExternalResize(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		extCols   int
		extRows   int
		wantEvent bool
	}{
		{name: "different_size", extCols: 100, extRows: 30, wantEvent: true},
		{name: "aba_back_to_initial", extCols: 90, extRows: 30, wantEvent: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			sess := newDetachTestSession(90, 30)
			inResize := make(chan struct{})
			releaseResize := make(chan struct{})
			sess.onResize = func(cols, rows int) {
				if cols == 120 && rows == 40 {
					close(inResize)
					<-releaseResize
				}
			}

			term := newTestTerminal(nil, Info{ID: "t-rz-ext", Alive: true, Cols: 90, Rows: 30}, 1024)
			term.sess = sess
			c := &client{notify: make(chan struct{}, 1)}
			term.clients[c] = struct{}{}

			errCh := make(chan error, 1)
			go func() { errCh <- term.resize(120, 40) }()

			select {
			case <-inResize:
			case <-time.After(3 * time.Second):
				t.Fatal("resize did not enter sess.Resize")
			}

			term.applyExternalResize(tc.extCols, tc.extRows)
			close(releaseResize)

			if err := <-errCh; err != nil {
				t.Fatalf("resize returned error: %v", err)
			}

			info := term.info()
			if info.Cols != tc.extCols || info.Rows != tc.extRows {
				t.Fatalf("term.info() = %dx%d, want %dx%d (stale local resize clobbered external resize)", info.Cols, info.Rows, tc.extCols, tc.extRows)
			}
			term.mu.Lock()
			g, _ := term.vt.GeometryFrom(term.replay.End())
			var resizeEvents []Event
			for _, qe := range c.events {
				if qe.ev.Type == "resize" {
					resizeEvents = append(resizeEvents, qe.ev)
				}
			}
			term.mu.Unlock()
			if g.Cols != tc.extCols || g.Rows != tc.extRows {
				t.Fatalf("vt geometry = %dx%d, want %dx%d", g.Cols, g.Rows, tc.extCols, tc.extRows)
			}
			if tc.wantEvent {
				if len(resizeEvents) == 0 || resizeEvents[len(resizeEvents)-1].Cols != tc.extCols || resizeEvents[len(resizeEvents)-1].Rows != tc.extRows {
					t.Fatalf("client resize events = %+v, want last %dx%d", resizeEvents, tc.extCols, tc.extRows)
				}
			} else if len(resizeEvents) != 0 {
				t.Fatalf("unexpected stale resize events after ABA external resize: %+v", resizeEvents)
			}
		})
	}
}

type resizePauseConn struct {
	net.Conn
	sent    chan struct{}
	release chan struct{}
	once    sync.Once
}

func (c *resizePauseConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	if err == nil && len(p) >= herdrcore.FrameHeaderSize && p[4] == herdrcore.FrameResize {
		c.once.Do(func() {
			close(c.sent)
			<-c.release
		})
	}
	return n, err
}

// Regression (schp-3): hcSession.Resize() must not overwrite s.cols/s.rows or
// terminal geometry when a newer FrameResize arrives on the active attachment
// while att.Resize() is in flight.
func TestHCSessionResizeDoesNotClobberConcurrentFrameResize(t *testing.T) {
	t.Parallel()

	resizeSent := make(chan struct{})
	releaseResize := make(chan struct{})

	peer := hcRPCScript{
		"terminal.attach": hcReply(herdrcore.AttachResult{Channel: 1, Terminal: liveTestHC()}),
		"terminal.get":    hcReply(liveTestHC()),
	}.peer(t)
	peer.wrap = func(c net.Conn) net.Conn {
		return &resizePauseConn{Conn: c, sent: resizeSent, release: releaseResize}
	}

	s, term, conn := attachTestHC(t, peer)
	t.Cleanup(func() {
		select {
		case <-releaseResize:
		default:
			close(releaseResize)
		}
	})

	errCh := make(chan error, 1)
	go func() {
		errCh <- term.resize(120, 40)
	}()

	awaitHC(t, resizeSent, "client FrameResize write")

	// Deliver a newer peer resize (100x30) followed by data so s.Read() proves
	// FrameResize has been fully applied to both hcSession and terminal before
	// att.Resize(120, 40) finishes returning.
	var payload [4]byte
	binary.LittleEndian.PutUint16(payload[0:2], 100)
	binary.LittleEndian.PutUint16(payload[2:4], 30)
	sendTestHC(t, conn, 1, herdrcore.FrameResize, string(payload[:]))
	sendTestHC(t, conn, 1, herdrcore.FrameData, "ok")

	var buf [8]byte
	n, err := s.Read(buf[:])
	if err != nil || string(buf[:n]) != "ok" {
		t.Fatalf("s.Read = (%q, %v), want (\"ok\", nil)", buf[:n], err)
	}

	close(releaseResize)
	if err := awaitHC(t, errCh, "term.resize completion"); err != nil {
		t.Fatalf("term.resize failed: %v", err)
	}

	s.attMu.Lock()
	scols, srows := s.cols, s.rows
	s.attMu.Unlock()
	if scols != 100 || srows != 30 {
		t.Fatalf("hcSession geometry = %dx%d, want 100x30", scols, srows)
	}
	info := term.info()
	if info.Cols != 100 || info.Rows != 30 {
		t.Fatalf("terminal geometry = %dx%d, want 100x30", info.Cols, info.Rows)
	}
}

type delayedResizeHCSession struct {
	*hcSession
	beforeSend chan struct{}
	proceed    chan struct{}
	once       sync.Once
}

func (d *delayedResizeHCSession) Resize(cols, rows int) error {
	d.once.Do(func() {
		close(d.beforeSend)
		<-d.proceed
	})
	return d.hcSession.Resize(cols, rows)
}

func encodeResizePayload(cols, rows uint16) string {
	var payload [4]byte
	binary.LittleEndian.PutUint16(payload[0:2], cols)
	binary.LittleEndian.PutUint16(payload[2:4], rows)
	return string(payload[:])
}

// Regression (ptyd-resize-gen-desync A): an external FrameResize arriving after
// terminal.resize() sampled its initial generation and before hcSession.Resize()
// sends att.Resize() must not split-brain s.cols/s.rows vs terminal/vt geometry.
func TestHCSessionPreSendExternalResizeNoSplitBrain(t *testing.T) {
	t.Parallel()

	t.Run("deterministic pre-send window", func(t *testing.T) {
		t.Parallel()

		peer := hcRPCScript{
			"terminal.attach": hcReply(herdrcore.AttachResult{Channel: 1, Terminal: liveTestHC()}),
			"terminal.get":    hcReply(liveTestHC()),
		}.peer(t)

		s, term, conn := attachTestHC(t, peer)
		beforeSend := make(chan struct{})
		proceed := make(chan struct{})
		term.sess = &delayedResizeHCSession{hcSession: s, beforeSend: beforeSend, proceed: proceed}
		t.Cleanup(func() {
			select {
			case <-proceed:
			default:
				close(proceed)
			}
		})

		errCh := make(chan error, 1)
		go func() {
			errCh <- term.resize(120, 40)
		}()

		awaitHC(t, beforeSend, "pre-send resize pause")

		// Deliver and process an external FrameResize(100, 30) while terminal.resize
		// is between its initial t.resizeStartGen sample and hcSession.Resize's send.
		sendTestHC(t, conn, 1, herdrcore.FrameResize, encodeResizePayload(100, 30))
		sendTestHC(t, conn, 1, herdrcore.FrameData, "ok")
		var buf [8]byte
		n, err := s.Read(buf[:])
		if err != nil || string(buf[:n]) != "ok" {
			t.Fatalf("s.Read = (%q, %v), want (\"ok\", nil)", buf[:n], err)
		}

		// Now let hcSession.Resize send att.Resize(120, 40): sampleResizeGen must
		// advance term.resizeStartGen atomically with s.extResizeGen so both
		// hcSession and terminal commit 120x40 together (no split-brain).
		close(proceed)
		if err := awaitHC(t, errCh, "term.resize completion"); err != nil {
			t.Fatalf("term.resize failed: %v", err)
		}

		s.attMu.Lock()
		scols, srows := s.cols, s.rows
		s.attMu.Unlock()
		info := term.info()
		term.mu.Lock()
		g, _ := term.vt.GeometryFrom(term.replay.End())
		term.mu.Unlock()
		if scols != 120 || srows != 40 || info.Cols != 120 || info.Rows != 40 || g.Cols != 120 || g.Rows != 40 {
			t.Fatalf("split-brain after pre-send external resize: session=%dx%d term=%dx%d vt=%dx%d, want 120x40",
				scols, srows, info.Cols, info.Rows, g.Cols, g.Rows)
		}
	})

	t.Run("concurrent resize and FrameResize never split-brain", func(t *testing.T) {
		t.Parallel()

		peer := hcRPCScript{
			"terminal.attach": hcReply(herdrcore.AttachResult{Channel: 1, Terminal: liveTestHC()}),
			"terminal.get":    hcReply(liveTestHC()),
		}.peer(t)
		s, term, conn := attachTestHC(t, peer)
		term.readDone = make(chan struct{})
		go term.readLoop()
		t.Cleanup(func() {
			term.close()
			waitOutputEndReader(t, term)
		})

		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			for i := range 60 {
				_ = term.resize(80+i%30, 24+i%10)
			}
		}()
		go func() {
			defer wg.Done()
			for i := range 60 {
				sendTestHC(t, conn, 1, herdrcore.FrameResize, encodeResizePayload(uint16(90+i%25), uint16(25+i%15)))
			}
		}()
		wg.Wait()

		// Send a trailing data marker and wait until readLoop has drained all prior
		// FrameResize frames before checking agreement between session and terminal.
		sendTestHC(t, conn, 1, herdrcore.FrameData, "SYNC-END")
		deadline := time.Now().Add(3 * time.Second)
		for !bytes.Contains(term.replay.Bytes(), []byte("SYNC-END")) {
			if time.Now().After(deadline) {
				t.Fatal("readLoop did not drain SYNC-END marker")
			}
			time.Sleep(5 * time.Millisecond)
		}

		s.attMu.Lock()
		scols, srows := s.cols, s.rows
		s.attMu.Unlock()
		info := term.info()
		term.mu.Lock()
		g, _ := term.vt.GeometryFrom(term.replay.End())
		term.mu.Unlock()
		if scols != info.Cols || srows != info.Rows || g.Cols != info.Cols || g.Rows != info.Rows {
			t.Fatalf("split-brain after concurrent resize storm: session=%dx%d term=%dx%d vt=%dx%d",
				scols, srows, info.Cols, info.Rows, g.Cols, g.Rows)
		}
	})
}

// Regression (ptyd-resize-gen-desync B): stashed initial FrameResize frames
// queued during terminal.attach on reattach must be drained and applied
// synchronously before Resize sends att.Resize(), so readLoop cannot drain a
// stale pre-resize FrameResize concurrently and clobber the user's resize,
// while preserving wire order for any stashed FrameData.
func TestHCSessionReattachDrainsStashedFrameResizeBeforeResize(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		mode hcAttachMode
	}{
		{name: "observer_activate", mode: hcObserve},
		{name: "disconnect_resume", mode: hcResume},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var opens atomic.Uint32
			var resizes atomic.Uint32
			attach2Started := make(chan struct{})
			attach2Reply := make(chan struct{})
			peer := hcRPCScript{
				"terminal.get": hcReply(liveTestHC()),
				"terminal.attach": func(json.RawMessage) any {
					ch := opens.Add(1)
					if ch == 2 {
						close(attach2Started)
						<-attach2Reply
					}
					return herdrcore.AttachResult{Channel: ch, Terminal: liveTestHC()}
				},
			}.peer(t)
			peer.frame = func(ch uint32, kind byte, data []byte) {
				if ch == 2 && kind == herdrcore.FrameResize {
					if binary.LittleEndian.Uint16(data[0:2]) != 120 || binary.LittleEndian.Uint16(data[2:4]) != 40 {
						t.Errorf("unexpected ch2 FrameResize: %x", data)
					}
					resizes.Add(1)
				}
			}

			s, term, conn := attachTestHCMode(t, peer, tc.mode)
			term.readDone = make(chan struct{})
			go term.readLoop()
			t.Cleanup(func() {
				select {
				case <-attach2Reply:
				default:
					close(attach2Reply)
				}
				term.close()
				waitOutputEndReader(t, term)
			})

			sendTestHC(t, conn, 1, herdrcore.FrameData, "before-")
			deadline := time.Now().Add(3 * time.Second)
			for !bytes.Contains(term.replay.Bytes(), []byte("before-")) {
				if time.Now().After(deadline) {
					t.Fatal("readLoop did not receive initial data")
				}
				time.Sleep(5 * time.Millisecond)
			}

			nextConn := conn
			if tc.mode == hcResume {
				// Force channel-1 disconnect so Resize triggers reattach on channel 2.
				_ = conn.Close()
				nextConn = peer.nextPeer(t)
			}

			resizeErrCh := make(chan error, 1)
			go func() {
				resizeErrCh <- term.resize(120, 40)
			}()

			awaitHC(t, attach2Started, "reattach terminal.attach")

			// Deliver stashed initial FrameResize frames followed by stashed FrameData
			// BEFORE returning the terminal.attach RPC reply so herdrcore queues all of
			// them on newAtt prior to Attach() returning.
			sendTestHC(t, nextConn, 2, herdrcore.FrameResize, encodeResizePayload(90, 30))
			sendTestHC(t, nextConn, 2, herdrcore.FrameResize, encodeResizePayload(80, 24))
			sendTestHC(t, nextConn, 2, herdrcore.FrameData, "after-1-")
			sendTestHC(t, nextConn, 2, herdrcore.FrameData, "after-2")
			close(attach2Reply)

			if err := awaitHC(t, resizeErrCh, "term.resize after reattach"); err != nil {
				t.Fatalf("term.resize failed: %v", err)
			}

			// Wait for readLoop to deliver the stashed FrameData in exact wire order.
			const wantReplay = "before-after-1-after-2"
			deadline = time.Now().Add(3 * time.Second)
			for string(term.replay.Bytes()) != wantReplay {
				if time.Now().After(deadline) {
					t.Fatalf("replay = %q, want %q", string(term.replay.Bytes()), wantReplay)
				}
				time.Sleep(5 * time.Millisecond)
			}

			waitForMockHCWrites(t, s)
			if resizes.Load() != 1 {
				t.Fatalf("channel-2 FrameResize count = %d, want 1", resizes.Load())
			}

			s.attMu.Lock()
			scols, srows := s.cols, s.rows
			s.attMu.Unlock()
			info := term.info()
			term.mu.Lock()
			g, _ := term.vt.GeometryFrom(term.replay.End())
			term.mu.Unlock()
			if scols != 120 || srows != 40 || info.Cols != 120 || info.Rows != 40 || g.Cols != 120 || g.Rows != 40 {
				t.Fatalf("stashed FrameResize clobbered user resize: session=%dx%d term=%dx%d vt=%dx%d, want 120x40",
					scols, srows, info.Cols, info.Rows, g.Cols, g.Rows)
			}
		})
	}
}
