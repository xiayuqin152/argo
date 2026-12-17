package ptyd

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"loom/internal/herdrcore"
)

func liveTestHC() herdrcore.Terminal {
	pid := os.Getpid()
	return herdrcore.Terminal{Address: "t1", PID: &pid, State: "live", CreatedMs: 42, Cols: 80, Rows: 24}
}

// Drive the real framed client and hcSession with a controllable local peer.
func attachTestHC(t *testing.T, peer *hcPipeServer) (*hcSession, *terminal, net.Conn) {
	t.Helper()
	return attachTestHCMode(t, peer, hcResume)
}

func attachTestHCMode(t *testing.T, peer *hcPipeServer, mode hcAttachMode) (*hcSession, *terminal, net.Conn) {
	t.Helper()
	peer.peers = make(chan net.Conn, 4)
	b, _ := newHCPipeBackend(t, peer.dial(t))
	t.Cleanup(b.CloseDetach)
	ht := liveTestHC()
	s, err := b.attachSession(t.Context(), b.fc, &ht, 80, 24, mode, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	term := newTestTerminal(nil, Info{Alive: true, ID: "hc-t1", External: true, Cols: 80, Rows: 24}, 1024)
	term.sess = s
	s.BindTerminal(term)
	return s, term, peer.nextPeer(t)
}

func (p *hcPipeServer) nextPeer(t *testing.T) net.Conn {
	t.Helper()
	return awaitHC(t, p.peers, "HC peer connection")
}

func awaitHC[T any](t *testing.T, ch <-chan T, what string) (value T) {
	t.Helper()
	select {
	case value = <-ch:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
	return value
}

func sendTestHC(t *testing.T, conn net.Conn, ch uint32, kind byte, data string) {
	t.Helper()
	if err := conn.SetWriteDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Write(encodeMockHCFrame(ch, kind, []byte(data))); err != nil {
		t.Fatal(err)
	}
}

func TestHCWriteReconnectDrainsPreviouslyReceivedData(t *testing.T) {
	t.Parallel()
	t.Run("disconnect", func(t *testing.T) { testHCChannelHandoff(t, hcResume) })
	t.Run("observer", func(t *testing.T) { testHCChannelHandoff(t, hcObserve) })
}

func TestHCSharedExitDuringAttach(t *testing.T) {
	t.Run("activate", func(t *testing.T) { testHCSharedExitDuringAttach(t, true) })
	t.Run("reconnect", func(t *testing.T) { testHCSharedExitDuringAttach(t, false) })
}

func TestHCSharedLateExitAfterReplacement(t *testing.T) {
	peer := hcRPCScript{
		"terminal.attach": hcReply(herdrcore.AttachResult{Channel: 1, Terminal: liveTestHC()}),
	}.peer(t)
	sess, old, conn := attachTestHCMode(t, peer, hcObserve)
	old.readDone, old.exited, old.killDone = make(chan struct{}), make(chan struct{}), make(chan struct{})
	events := make(chan Event, 4)
	next := newTestTerminal(nil, old.meta, 1024)
	old.server = &Server{terms: map[string]*terminal{old.meta.ID: next}, subs: map[chan Event]net.Conn{events: nil}}

	// SyncExternal has installed the replacement under the same ID. The
	// previous reader and waiter can still run before stale.close().
	const tail = "\x1b]0;old\x07\x1b]133;C\x07last\x1b]133;D;7\x07"
	sendTestHC(t, conn, 1, herdrcore.FrameData, tail)
	sendTestHC(t, conn, 1, herdrcore.FrameClose, `{"exit_code":7}`)
	go old.readLoop()
	waitOutputEndReader(t, old)
	awaitHC(t, sess.exitDone, "old exit code")
	old.waitLoop()
	if string(old.replay.Bytes()) != tail || !old.outputDone || old.meta.ExitCode == nil || *old.meta.ExitCode != 7 {
		t.Fatal("lost final output or exit on the old terminal")
	}
	for len(events) != 0 {
		t.Errorf("stale notification after replacement: %s", (<-events).Type)
	}
	// A request looked up old just before the new mapping was installed.
	if err := old.server.remove(old); !errors.Is(err, errTerminalIdentityChanged) || old.removing {
		t.Fatalf("stale remove after replacement: %v", err)
	}
}

func testHCSharedExitDuringAttach(t *testing.T, activate bool) {
	var opens atomic.Uint32
	opening, reply := make(chan struct{}), make(chan struct{})
	peer := hcRPCScript{
		"terminal.get": func(json.RawMessage) any {
			if opens.Load() > 1 {
				return &herdrcore.Error{Kind: "not_found", Message: "terminal already gone"}
			}
			return liveTestHC()
		},
		"terminal.attach": func(json.RawMessage) any {
			ch := opens.Add(1)
			term := liveTestHC()
			if ch == 2 {
				close(opening)
				select {
				case <-reply:
				case <-t.Context().Done():
					return nil
				}
				if !activate {
					code := 7
					term.State, term.PID, term.ExitCode = "finished", nil, &code
				}
			}
			return herdrcore.AttachResult{Channel: ch, Terminal: term}
		},
	}.peer(t)
	s, term, conn := attachTestHCMode(t, peer, hcObserve)
	sendTestHC(t, conn, 1, herdrcore.FrameData, "old")
	var delivery chan Response
	if activate {
		delivery = make(chan Response, 1)
		srv := &Server{terms: map[string]*terminal{"hc-t1": term}}
		go func() { delivery <- srv.request(deliveryRequest("hc-t1", []byte("/exit"))) }()
	} else {
		sendTestHC(t, conn, 1, herdrcore.FrameClose, `{}`)
	}
	done := make(chan string, 1)
	go func() {
		data, err := io.ReadAll(s)
		if err != nil {
			t.Error(err)
		}
		done <- string(data)
	}()
	awaitHC(t, opening, "replacement attach")
	// DATA precedes the reply. On reconnect the finished reply is
	// the last message: there is no separate CLOSE for the new channel.
	sendTestHC(t, conn, 2, herdrcore.FrameData, "ta")
	if activate {
		sendTestHC(t, conn, 1, herdrcore.FrameClose, `{"exit_code":7}`)
	}
	sendTestHC(t, conn, 2, herdrcore.FrameData, "il")
	if activate {
		sendTestHC(t, conn, 2, herdrcore.FrameClose, `{}`)
	}
	close(reply)
	if activate && awaitHC(t, delivery, "exit command").OK {
		t.Error("takeover reported success after the channel closed")
	}
	awaitHC(t, s.exitDone, "exit status")
	if data, code := awaitHC(t, done, "output"), s.Wait(); data != "oldtail" || code != 7 {
		t.Fatalf("output across concurrent exit = %q, exit = %d", data, code)
	}
}

func TestHCSharedDelivery(t *testing.T) {
	t.Parallel()
	for _, automatic := range []bool{true, false} {
		var opens, writes atomic.Uint32
		peer := hcRPCScript{
			"terminal.get": hcReply(liveTestHC()),
			"terminal.attach": func(raw json.RawMessage) any {
				ch := opens.Add(1)
				var p herdrcore.AttachParams
				if err := json.Unmarshal(raw, &p); err != nil || p.Observe != (ch == 1) || (p.Display != nil) != (ch == 2) {
					t.Errorf("viewer %d: %s", ch, raw)
				}
				return herdrcore.AttachResult{Channel: ch, Terminal: liveTestHC(), AutomaticInput: automatic}
			},
		}.peer(t)
		peer.frame = func(ch uint32, kind byte, data []byte) {
			if kind == herdrcore.FrameClose {
				return
			}
			want := byte(herdrcore.FrameData)
			if automatic {
				want = herdrcore.FrameAutomaticInput
			}
			if ch != 2 || kind != want || string(data) != "continue" {
				t.Errorf("unexpected input %d/%d %q", ch, kind, data)
			}
			writes.Add(1)
		}
		sess, term, _ := attachTestHCMode(t, peer, hcObserve)
		s := &Server{terms: map[string]*terminal{"hc-t1": term}}
		if err := sess.setDisplay(decodeDisplay(t, displayColors)); err != nil {
			t.Fatal(err)
		}
		user := false
		req := Request{Op: "input", ID: "hc-t1", User: &user, Data: []byte("continue")}
		if resp, err := exchangePipeRequest(t, s, req); err == nil || resp.Error != herdrcore.ErrReadOnly.Error() || opens.Load() != 1 {
			t.Fatalf("terminal reply on observer: %v, opens=%d", err, opens.Load())
		}
		if _, err := exchangePipeRequest(t, s, deliveryRequest(req.ID, req.Data)); err != nil {
			t.Fatalf("automatic continuation failed: %v", err)
		}
		waitForMockHCWrites(t, sess)
		if opens.Load() != 2 || writes.Load() != 1 || term.userInput.Load() || !term.inputAt.IsZero() {
			t.Errorf("delivery: opens=%d writes=%d user=%t", opens.Load(), writes.Load(), term.userInput.Load())
		}
	}
}

func testHCChannelHandoff(t *testing.T, mode hcAttachMode) {
	var attaches, credit atomic.Uint32
	var inputs atomic.Int32
	peer := hcRPCScript{
		"terminal.attach": func(raw json.RawMessage) any {
			var params herdrcore.AttachParams
			if err := json.Unmarshal(raw, &params); err != nil || !params.Resumed || !params.ResizeNotifications || params.Terminal != "t1" {
				t.Errorf("resume: %s, err=%v", raw, err)
			}
			return herdrcore.AttachResult{Channel: attaches.Add(1), Terminal: liveTestHC(), AutomaticInput: true}
		},
		"terminal.get": hcReply(liveTestHC()),
	}.peer(t)
	peer.frame = func(ch uint32, kind byte, data []byte) {
		switch kind {
		case herdrcore.FrameAutomaticInput, herdrcore.FrameData:
			if ch != 2 || kind != herdrcore.FrameAutomaticInput || string(data) != "once" {
				t.Errorf("wrong input on channel %d, kind %d: %q", ch, kind, data)
			}
			inputs.Add(1)
		case herdrcore.FrameCredit:
			if ch == 2 {
				credit.Add(binary.LittleEndian.Uint32(data))
			}
		}
	}
	s, term, old := attachTestHCMode(t, peer, mode)
	sendTestHC(t, old, 1, herdrcore.FrameData, "abc")
	var buf [1]byte
	if n, err := s.Read(buf[:]); n != 1 || err != nil || buf[0] != 'a' {
		t.Fatalf("first byte = %q, %v", buf[:n], err)
	}
	// The reader has a split frame and a whole queued frame when the writer
	// wins the reconnect. Neither frame belongs to the new credit window.
	sendTestHC(t, old, 1, herdrcore.FrameData, "def")
	sendTestHC(t, old, 1, herdrcore.FrameResize, "\x64\x00\x1e\x00")
	next := old
	if mode == hcResume {
		_ = old.Close()
		next = peer.nextPeer(t)
	} else if err := term.resize(100, 30); err != nil {
		t.Fatal(err)
	}
	if err := term.inputAuto([]byte("once")); err != nil {
		t.Fatal(err)
	}
	if err := term.resize(120, 40); err != nil {
		t.Fatal(err)
	}
	sendTestHC(t, next, 2, herdrcore.FrameData, "ghi")
	for i, want := range []byte("bcdefghi") {
		if n, err := s.Read(buf[:]); err != nil || n != 1 || buf[0] != want {
			t.Fatalf("tail after writer reattached at %d = %q, %v, want %c", i, buf[:n], err, want)
		}
	}
	s.flushCredit(s.currentAttachment())
	waitForMockHCWrites(t, s)
	sendTestHC(t, next, 2, herdrcore.FrameClose, `{"exit_code":7}`)
	if n, err := s.Read(buf[:]); n != 0 || err != io.EOF {
		t.Fatalf("final read = %d, %v", n, err)
	}
	if n := attaches.Load(); n != 2 || inputs.Load() != 1 {
		t.Errorf("attaches=%d, inputs=%d", n, inputs.Load())
	}
	if code := s.Wait(); code != 7 {
		t.Errorf("exit = %d", code)
	}
	if n := credit.Load(); n != 3 {
		t.Errorf("old credit sent to replacement: %d bytes", n)
	}
	if s.cols != 120 || s.rows != 40 || term.meta.Cols != 120 || term.meta.Rows != 40 {
		t.Errorf("stale resize after reconnect: session=%dx%d terminal=%dx%d", s.cols, s.rows, term.meta.Cols, term.meta.Rows)
	}
}

func TestHCReconnectRejectsReusedAddress(t *testing.T) {
	t.Parallel()
	for _, stage := range []string{"get", "attach", "finished address", "changed creation time", "unknown state"} {
		t.Run(stage, func(t *testing.T) {
			var attaches, writes, removals atomic.Int32
			replacement := liveTestHC()
			switch stage {
			case "finished address":
				replacement.State = "finished"
				replacement.PID = nil
				replacement.CreatedMs++
			case "changed creation time":
				replacement.CreatedMs++
			case "unknown state":
				replacement.State = ""
			default:
				replacement.Labels = buildHCLabels("other", sessionStartSpec{ID: "foreign"})
			}
			peer := &hcPipeServer{
				reply: func(method string, _ json.RawMessage) any {
					switch method {
					case "terminal.attach":
						ht := liveTestHC()
						if attaches.Add(1) > 1 {
							ht = replacement
						}
						return herdrcore.AttachResult{Channel: 1, Terminal: ht}
					case "terminal.get":
						if stage != "attach" || attaches.Load() > 1 {
							return replacement
						}
						return liveTestHC()
					case "terminal.kill", "terminal.rm":
						removals.Add(1)
						return struct{}{}
					}
					t.Errorf("unexpected RPC %s", method)
					return nil
				},
				frame: func(_ uint32, kind byte, _ []byte) {
					if kind == herdrcore.FrameData {
						writes.Add(1)
					}
				},
			}
			s, term, old := attachTestHC(t, peer)
			_ = old.Close()
			peer.nextPeer(t)
			if err := term.input([]byte("wrong recipient")); !errors.Is(err, errTerminalIdentityChanged) {
				t.Errorf("write to reused address = %v", err)
			}
			s.removeFromHC()
			if writes.Load() != 0 || removals.Load() != 0 {
				t.Errorf("foreign input frames=%d, cleanup RPCs=%d", writes.Load(), removals.Load())
			}
		})
	}
}

func TestHCReadRecoversWhileProcessLives(t *testing.T) {
	t.Parallel()
	for _, failure := range []string{"channel closed", "read deadline", "core unavailable"} {
		t.Run(failure, func(t *testing.T) {
			var attaches, lookups atomic.Uint32
			resumed := make(chan struct{})
			clients := make(chan net.Conn, 3)
			peer := hcRPCScript{
				"terminal.attach": func(json.RawMessage) any {
					ch := attaches.Add(1)
					if ch == 2 {
						close(resumed)
					}
					return herdrcore.AttachResult{Channel: ch, Terminal: liveTestHC()}
				},
				"terminal.get": func(json.RawMessage) any {
					if lookups.Add(1) == 1 && failure == "core unavailable" {
						return &herdrcore.Error{Kind: "unavailable", Message: "restarting"}
					}
					return liveTestHC()
				},
			}.peer(t)
			peer.wrap = func(c net.Conn) net.Conn { clients <- c; return c }
			s, _, conn := attachTestHC(t, peer)
			sendTestHC(t, conn, 1, herdrcore.FrameData, "first")
			switch failure {
			case "channel closed":
				sendTestHC(t, conn, 1, herdrcore.FrameClose, "{}")
			case "read deadline":
				if err := awaitHC(t, clients, "HC client connection").SetReadDeadline(time.Unix(1, 0)); err != nil {
					t.Fatal(err)
				}
			case "core unavailable":
				_ = conn.Close()
			}
			done := make(chan string, 1)
			go func() {
				out, err := io.ReadAll(s)
				if err != nil {
					done <- err.Error()
					return
				}
				done <- string(out)
			}()
			select {
			case got := <-done:
				t.Fatalf("live reader ended on %s: %q", failure, got)
			case <-time.After(3 * time.Second):
				t.Fatal("reader did not reattach")
			case <-resumed:
			}
			if failure != "channel closed" {
				conn = peer.nextPeer(t)
			}
			sendTestHC(t, conn, 2, herdrcore.FrameData, "second")
			sendTestHC(t, conn, 2, herdrcore.FrameClose, `{"signal":15}`)
			if got := awaitHC(t, done, "reader to finish"); got != "firstsecond" || s.Wait() != 143 || attaches.Load() != 2 {
				t.Fatalf("output=%q, exit=%d attaches=%d", got, s.Wait(), attaches.Load())
			}
		})
	}
}

func TestHCReadLoopResumesAfterUnavailable(t *testing.T) {
	for _, tc := range []struct{ fail, trigger string }{
		{"terminal.get", "refresh"},
		{"terminal.attach", "resize"},
		{"terminal.get", "close"},
	} {
		t.Run(tc.trigger, func(t *testing.T) {
			t.Parallel()
			var opens, attempts atomic.Uint32
			exhausted, resumed := make(chan struct{}), make(chan struct{})
			peer := &hcPipeServer{reply: func(method string, _ json.RawMessage) any {
				if opens.Load() != 0 && method == tc.fail {
					if n := attempts.Add(1); n <= 2 {
						if n == 2 {
							close(exhausted)
						}
						return &herdrcore.Error{Kind: "unavailable", Message: "restarting"}
					}
				}
				switch method {
				case "terminal.get":
					return liveTestHC()
				case "terminal.attach":
					ch := opens.Add(1)
					if ch == 2 {
						close(resumed)
					}
					return herdrcore.AttachResult{Channel: ch, Terminal: liveTestHC()}
				}
				t.Errorf("unexpected RPC %q", method)
				return nil
			}}
			s, term, old := attachTestHC(t, peer)
			term.server = &Server{}
			term.readDone, term.exited = make(chan struct{}), make(chan struct{})
			go term.readLoop()
			go term.waitLoop()
			t.Cleanup(func() {
				term.close()
				waitOutputEndReader(t, term)
				awaitHC(t, term.exited, "waitLoop to exit")
			})
			page := attachOutputEndClient(t, term, true, nil)
			expect := func(want string) {
				t.Helper()
				if b, ev := page.next(t); string(b) != want || ev != nil {
					t.Fatalf("want %q, got %q event=%+v", want, b, ev)
				}
			}
			sendTestHC(t, old, 1, herdrcore.FrameData, "head")
			expect("head")
			_ = old.Close()
			next := peer.nextPeer(t)
			awaitHC(t, exhausted, "second "+tc.fail)
			// The original client predates this outage. Only a new event
			// may start another round after the framed client's two tries.
			select {
			case <-term.readDone:
				t.Fatalf("reader ended during handoff: %q", term.outputError)
			case <-resumed:
				t.Fatal("retried without a new event")
			case <-time.After(75 * time.Millisecond):
			}
			switch tc.trigger {
			case "refresh":
				_ = page.stream.Close()
				off := int64(len("head"))
				page = attachOutputEndClient(t, term, true, &off)
				if !page.snap.Resume || page.snap.Offset != off || page.snap.End == nil || *page.snap.End != off {
					t.Fatalf("resume: %+v", page.snap)
				}
			case "resize":
				if err := page.stream.Resize(100, 30, 0); err != nil {
					t.Fatal(err)
				}
				page.event(t, "resize")
			case "close":
				term.close()
				waitOutputEndReader(t, term)
				if term.outputError != "aborted" || opens.Load() != 1 {
					t.Fatalf("close: error=%q opens=%d", term.outputError, opens.Load())
				}
				return
			}
			awaitHC(t, resumed, "resumed attach")
			for _, part := range []string{"tail", "more"} {
				sendTestHC(t, next, 2, herdrcore.FrameData, part)
				expect(part)
			}
			sendTestHC(t, next, 2, herdrcore.FrameClose, `{"exit_code":7}`)
			if exit := page.event(t, "exit"); exit.Code == nil || *exit.Code != 7 {
				t.Fatalf("exit: %+v", exit)
			}
			end := page.event(t, "output-end")
			const want = "headtailmore"
			if got := string(term.replay.Bytes()); got != want || end.End == nil || *end.End != int64(len(want)) {
				t.Fatalf("end=%+v replay=%q", end, got)
			}
			if opens.Load() != 2 || attempts.Load() != 3 || s.currentAttachment().HasQueued() {
				t.Fatalf("opens=%d attempts=%d queued=%v", opens.Load(), attempts.Load(), s.currentAttachment().HasQueued())
			}
		})
	}
}

func TestHCResizeAndInputReportRecoveryFailure(t *testing.T) {
	t.Parallel()
	for _, op := range []string{"resize", "input"} {
		t.Run(op, func(t *testing.T) {
			peer := hcRPCScript{
				"terminal.attach": hcReply(herdrcore.AttachResult{Channel: 1, Terminal: liveTestHC()}),
				"terminal.get":    hcReply(&herdrcore.Error{Kind: "denied", Message: "denied"}),
			}.peer(t)
			s, term, old := attachTestHC(t, peer)
			_ = old.Close()
			peer.nextPeer(t)
			var err error
			if op == "resize" {
				err = term.resize(120, 40)
			} else {
				err = term.input([]byte("x"))
			}
			if !herdrcore.IsKind(err, "denied") {
				t.Errorf("%s lost recovery error: %v", op, err)
			}
			if term.meta.Cols != 80 || term.meta.Rows != 24 || s.cols != 80 || s.rows != 24 {
				t.Errorf("failed resize changed geometry: session=%dx%d terminal=%dx%d", s.cols, s.rows, term.meta.Cols, term.meta.Rows)
			}
		})
	}
}

func TestHCInputCancelInterruptsStalledFrame(t *testing.T) {
	t.Parallel()
	stalled, release := make(chan struct{}), make(chan struct{})
	started := make(chan struct{})
	var armed atomic.Bool
	var inputs atomic.Int32
	peer := hcRPCScript{"terminal.attach": hcReply(herdrcore.AttachResult{Channel: 1, Terminal: liveTestHC()})}.peer(t)
	peer.wrap = func(c net.Conn) net.Conn {
		return observedHCWrite{Conn: c, armed: &armed, started: started}
	}
	peer.frame = func(_ uint32, kind byte, _ []byte) {
		if kind == herdrcore.FrameData && inputs.Add(1) == 1 {
			close(stalled)
			<-release
		}
	}
	_, term, _ := attachTestHC(t, peer)
	defer close(release)
	if err := term.input([]byte("first")); err != nil {
		t.Fatal(err)
	}
	awaitHC(t, stalled, "peer to stop reading")
	armed.Store(true)
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(context.Canceled)
	done := make(chan error, 1)
	go func() { done <- term.inputContext(hcDeadlineContext{ctx}, []byte("cancel this")) }()
	awaitHC(t, started, "input write on stalled peer")
	cancel(context.DeadlineExceeded)
	if err := awaitHC(t, done, "expired input to return"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("input canceled during write: %v", err)
	}
	if inputs.Load() != 1 {
		t.Fatal("replayed a canceled frame")
	}
}

// Let the test expire the context after the write reaches the connection.
type hcDeadlineContext struct{ context.Context }

func (c hcDeadlineContext) Err() error { return context.Cause(c.Context) }

type observedHCWrite struct {
	net.Conn
	armed   *atomic.Bool
	started chan<- struct{}
}

func (c observedHCWrite) Write(p []byte) (int, error) {
	if c.armed.CompareAndSwap(true, false) {
		close(c.started)
	}
	return c.Conn.Write(p)
}

// A writer may report an error along with the last bytes of a frame. That
// input may already be executing and cannot be retried on the new channel.
type failDeliveredFrame struct {
	net.Conn
	fail *atomic.Bool
}

func (c *failDeliveredFrame) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	if err == nil && c.fail.CompareAndSwap(true, false) {
		return n, io.ErrUnexpectedEOF
	}
	return n, err
}

func (p *hcPipeServer) failNextWriteOnFirstConn() *atomic.Bool {
	var wrapped, fail atomic.Bool
	p.wrap = func(conn net.Conn) net.Conn {
		if wrapped.CompareAndSwap(false, true) {
			return &failDeliveredFrame{Conn: conn, fail: &fail}
		}
		return conn
	}
	return &fail
}

func TestHCInputDoesNotReplayPossiblyDeliveredFrame(t *testing.T) {
	t.Parallel()
	delivered := make(chan struct{})
	var inputs atomic.Int32
	peer := hcRPCScript{
		"terminal.attach": hcReply(herdrcore.AttachResult{Channel: 1, Terminal: liveTestHC()}),
		"terminal.get":    hcReply(liveTestHC()),
	}.peer(t)
	fail := peer.failNextWriteOnFirstConn()
	peer.frame = func(_ uint32, kind byte, _ []byte) {
		if kind == herdrcore.FrameData && inputs.Add(1) == 1 {
			close(delivered)
		}
	}
	s, term, _ := attachTestHC(t, peer)
	fail.Store(true)
	if err := term.input([]byte("run once\n")); !errors.Is(err, herdrcore.ErrInputUncertain) {
		t.Errorf("ambiguous write = %v", err)
	}
	awaitHC(t, delivered, "original input at the first peer")
	waitForMockHCWrites(t, s)
	if n := inputs.Load(); n != 1 {
		t.Errorf("possibly delivered frame sent %d times", n)
	}
}

func TestHCReadDisconnectReportsFinishedOrFailed(t *testing.T) {
	t.Parallel()
	for _, state := range []string{"finished", "not_found", "denied"} {
		t.Run(state, func(t *testing.T) {
			peer := hcRPCScript{
				"terminal.attach": hcReply(herdrcore.AttachResult{Channel: 1, Terminal: liveTestHC()}),
				"terminal.get": func(json.RawMessage) any {
					if state != "finished" {
						return &herdrcore.Error{Kind: state, Message: "cannot confirm exit"}
					}
					end := liveTestHC()
					code := 19
					end.State, end.PID, end.ExitCode, end.Title = "finished", nil, &code, "done"
					return end
				},
				"terminal.read": hcReply(herdrcore.ReadResult{Text: "last line"}),
			}.peer(t)
			s, term, old := attachTestHC(t, peer)
			_ = old.Close()
			out, err := io.ReadAll(s)
			if state == "finished" {
				if err != nil || string(out) != "\x1b]0;done\x07last line\r\n" || s.Wait() != 19 {
					t.Fatalf("finished output = %q, err=%v, exit=%d", out, err, s.Wait())
				}
				return
			}
			if !herdrcore.IsKind(err, state) {
				t.Fatalf("read error = %v, want %s", err, state)
			}
			term.finishOutput(err)
			if term.outputDone || term.outputError != "read-failed" {
				t.Fatalf("outputDone=%v, outputError=%q", term.outputDone, term.outputError)
			}
			select {
			case <-s.exitDone:
				t.Fatal("a failed lookup reported process exit")
			default:
			}
		})
	}
}

func TestHCSharedCloseCancelsFinalRead(t *testing.T) {
	finished := liveTestHC()
	finished.State, finished.PID = "finished", nil
	reading, release := make(chan struct{}), make(chan struct{})
	defer close(release)
	peer := hcRPCScript{
		"terminal.attach": hcReply(herdrcore.AttachResult{Channel: 1, Terminal: liveTestHC()}),
		"terminal.get":    hcReply(finished),
		"terminal.read": func(json.RawMessage) any {
			close(reading)
			<-release
			return herdrcore.ReadResult{}
		},
	}.peer(t)
	_, term, conn := attachTestHCMode(t, peer, hcObserve)
	term.readDone = make(chan struct{})
	go term.readLoop()
	sendTestHC(t, conn, 1, herdrcore.FrameClose, `{"exit_code":0}`)
	awaitHC(t, reading, "final read")
	term.close()
	select {
	case <-term.readDone:
	case <-time.After(closeGrace):
		t.Fatal("final read outlived close grace")
	}
}

func TestHCConcurrentReadInputAndResizeShareReattach(t *testing.T) {
	t.Parallel()
	display := decodeDisplay(t, displayColors)
	var attaches, lookups, inputs, resizes, displays atomic.Uint32
	// A report racing recovery goes on the resumed attach or the new channel.
	checkDisplay := func(ch uint32, raw []byte) {
		if ch != 2 || string(raw) != displayColors {
			t.Errorf("display on channel %d: %s", ch, raw)
		}
		displays.Add(1)
	}
	peer := hcRPCScript{
		"terminal.attach": func(raw json.RawMessage) any {
			ch := attaches.Add(1)
			var p struct{ Display json.RawMessage }
			if err := json.Unmarshal(raw, &p); err != nil {
				t.Error(err)
			}
			if p.Display != nil {
				checkDisplay(ch, p.Display)
			}
			return herdrcore.AttachResult{Channel: ch, Terminal: liveTestHC()}
		},
		"terminal.get": func(json.RawMessage) any {
			lookups.Add(1)
			return liveTestHC()
		},
	}.peer(t)
	peer.frame = func(ch uint32, kind byte, data []byte) {
		switch kind {
		case herdrcore.FrameData:
			if ch != 2 || string(data) != "x" {
				t.Errorf("input on channel %d: %q", ch, data)
			}
			inputs.Add(1)
		case herdrcore.FrameResize:
			if ch != 2 || binary.LittleEndian.Uint16(data) != 120 || binary.LittleEndian.Uint16(data[2:]) != 40 {
				t.Errorf("resize on channel %d: %x", ch, data)
			}
			resizes.Add(1)
		case herdrcore.FrameFacts:
			checkDisplay(ch, data)
		}
	}
	s, term, old := attachTestHC(t, peer)
	_ = old.Close()
	next := peer.nextPeer(t)
	results := make(chan error, 4)
	go func() { results <- term.input([]byte("x")) }()
	go func() { results <- term.resize(120, 40) }()
	go func() { results <- s.setDisplay(display) }()
	go func() {
		buf := make([]byte, 4)
		_, err := io.ReadFull(s, buf)
		if err == nil && string(buf) != "tail" {
			err = errors.New("wrong output after reconnect")
		}
		results <- err
	}()
	for range 3 {
		if err := awaitHC(t, results, "input, resize or display during reconnect"); err != nil {
			t.Fatal(err)
		}
	}
	sendTestHC(t, next, 2, herdrcore.FrameData, "tail")
	if err := awaitHC(t, results, "output after reconnect"); err != nil {
		t.Fatal(err)
	}
	waitForMockHCWrites(t, s)
	if displays.Load() != 1 {
		t.Fatalf("display delivered %d times", displays.Load())
	}
	if attaches.Load() != 2 || lookups.Load() != 2 || inputs.Load() != 1 || resizes.Load() != 1 {
		t.Fatalf("attaches=%d lookups (including fence)=%d inputs=%d resizes=%d", attaches.Load(), lookups.Load(), inputs.Load(), resizes.Load())
	}
	if term.meta.Cols != 120 || term.meta.Rows != 40 || s.cols != 120 || s.rows != 40 {
		t.Fatalf("session=%dx%d, terminal=%dx%d", s.cols, s.rows, term.meta.Cols, term.meta.Rows)
	}
}

func TestHCRecoveryRetriesOnlyReadAndAttach(t *testing.T) {
	t.Parallel()
	calls := map[string]int{}
	b, _ := newHCPipeBackend(t, hcPipe(t, func(method string, _ json.RawMessage) any {
		calls[method]++
		if method == "terminal.attach" && calls[method] == 2 {
			return herdrcore.AttachResult{Channel: 3, Terminal: liveTestHC()}
		}
		return &herdrcore.Error{Kind: "unavailable", Message: "handoff"}
	}))
	t.Cleanup(b.CloseDetach)
	fc := b.fc
	for _, method := range []string{"terminal.run", "terminal.kill", "terminal.rm", "terminal.label", "doc.set", "terminal.get"} {
		err := fc.Call(t.Context(), time.Second, method, struct{}{}, nil)
		want := 1
		if method == "terminal.get" {
			want = 2
		}
		if !herdrcore.IsKind(err, "unavailable") || calls[method] != want {
			t.Errorf("%s: %d calls, want %d, err=%v", method, calls[method], want, err)
		}
	}
	att, err := fc.Attach(t.Context(), herdrcore.AttachParams{Terminal: "t1", Resumed: true})
	if err != nil {
		t.Fatal(err)
	}
	defer att.Close()
	if calls["terminal.attach"] != 2 {
		t.Fatal("failed to resume after unavailable attach")
	}
}

func TestHCExternalOnlyExplicitHangupRemovesTerminal(t *testing.T) {
	t.Parallel()
	for _, explicit := range []bool{false, true} {
		var killed, removed atomic.Int32
		peer := hcRPCScript{
			"terminal.attach": hcReply(herdrcore.AttachResult{Channel: 1, Terminal: liveTestHC()}),
			"terminal.get":    hcReply(liveTestHC()),
			"terminal.kill": func(json.RawMessage) any {
				killed.Add(1)
				return liveTestHC()
			},
			"terminal.rm": func(json.RawMessage) any {
				removed.Add(1)
				return herdrcore.RemoveResult{Removed: "t1"}
			},
		}.peer(t)
		s, _, _ := attachTestHC(t, peer)
		want := int32(0)
		if explicit {
			// Exercise HC cleanup only, without signalling a real process.
			exited := make(chan struct{})
			close(exited)
			awaitHC(t, s.Hangup(0, exited, nil), "external HC cleanup")
			want = 1
		}
		_ = s.Close()
		waitForMockHCWrites(t, s)
		if killed.Load() != want || removed.Load() != want {
			t.Fatalf("explicit=%t: kill=%d, rm=%d", explicit, killed.Load(), removed.Load())
		}
	}
}

func TestHCFreshFastExitAndReusedAddress(t *testing.T) {
	t.Parallel()
	initial := liveTestHC()
	initial.Labels = buildHCLabels("inst", sessionStartSpec{ID: "first"})
	for _, reuse := range []string{"never", "before get", "during read"} {
		finished := initial
		code := 23
		finished.State, finished.PID, finished.ExitCode = "finished", nil, &code
		if reuse == "before get" {
			finished.Labels = nil
		}
		if reuse == "during read" {
			finished.Title = "first"
		}
		peer := hcRPCScript{
			"terminal.attach": hcReply(&herdrcore.Error{Kind: "finished", Message: "finished before attach"}),
			"terminal.get":    func(json.RawMessage) any { return finished },
			"terminal.read": func(json.RawMessage) any {
				if reuse == "before get" {
					t.Error("read final screen from a different terminal")
				}
				if reuse == "during read" {
					finished.CreatedMs++
					return herdrcore.ReadResult{Text: "replacement output"}
				}
				return herdrcore.ReadResult{Text: "one\ntwo\n"}
			},
			"doc.get": hcReply(herdrcore.DocGetResult{}),
		}.peer(t)
		b, _ := newHCPipeBackend(t, peer.dial(t))
		t.Cleanup(b.CloseDetach)
		sess, err := b.attachSession(t.Context(), b.fc, &initial, 80, 24, hcFresh, nil)
		if reuse == "before get" {
			if !errors.Is(err, errTerminalIdentityChanged) {
				t.Fatalf("reused terminal: %v", err)
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		out, err := io.ReadAll(sess)
		want := "one\r\ntwo\r\n"
		if reuse == "during read" {
			want = "\x1b]0;first\x07"
		}
		if err != nil || string(out) != want || sess.Wait() != code {
			t.Fatalf("fast exit: output=%q err=%v exit=%d", out, err, sess.Wait())
		}
		sess.removeFromHerdrAppLayout()
		_ = sess.Close()
	}
}

func TestHCFreshFinishedAttach(t *testing.T) {
	initial := liveTestHC()
	initial.Labels = buildHCLabels("inst", sessionStartSpec{ID: "first"})
	finished, code := initial, 23
	finished.State, finished.PID, finished.ExitCode = "finished", nil, &code
	// The command painted text and homed its cursor before attach replied.
	// The finished reply is terminal. No separate CLOSE follows it.
	const paint = "\x18\x1b[H最后一帧\x1b[1;1H\x1b[0m\x1b[?9001l"
	conns := make(chan net.Conn, 1)
	peer := hcRPCScript{
		"terminal.attach": func(json.RawMessage) any {
			if _, err := (<-conns).Write(encodeMockHCFrame(1, herdrcore.FrameData, []byte(paint))); err != nil {
				t.Error(err)
			}
			return herdrcore.AttachResult{Channel: 1, Terminal: finished}
		},
		"doc.get": hcReply(herdrcore.DocGetResult{}),
	}.peer(t)
	peer.peers = conns
	b, _ := newHCPipeBackend(t, peer.dial(t))
	defer b.CloseDetach()
	sess, err := b.attachSession(t.Context(), b.fc, &initial, 80, 24, hcFresh, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	term := newTestTerminal(nil, Info{Alive: true, Cols: 80, Rows: 24}, 1024)
	term.sess, term.readDone = sess, make(chan struct{})
	go term.readLoop()
	waitOutputEndReader(t, term)
	awaitHC(t, sess.exitDone, "exit status")
	if got, exit := string(term.replay.Bytes()), sess.Wait(); got != paint || !term.outputDone || exit != code {
		t.Fatalf("finished attach: output=%q done=%t exit=%d", got, term.outputDone, exit)
	}
	sess.removeFromHerdrAppLayout()
}

func waitReplayContent(t *testing.T, term *terminal, want string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if string(term.replay.Bytes()) == want {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("replay = %q, want %q", string(term.replay.Bytes()), want)
}

func TestHCOwnedParkedReaderWakesOnRecovery(t *testing.T) {
	t.Parallel()
	for _, wakePath := range []string{"sync_external", "doc_watch_reconnect"} {
		t.Run(wakePath, func(t *testing.T) {
			t.Parallel()
			ht := liveTestHC()
			ht.Labels = buildHCLabels("inst", sessionStartSpec{ID: "owned-1"})

			var opens, getFails, subFails, subs, docGets atomic.Uint32
			var failGet, allowSub atomic.Bool
			allowSub.Store(true)

			exhausted := make(chan struct{})
			resumed := make(chan struct{})
			subReady := make(chan struct{})
			firstDocGet := make(chan struct{})
			subFailed := make(chan struct{})
			subReconnected := make(chan struct{})

			peer := hcRPCScript{
				"terminal.attach": func(json.RawMessage) any {
					ch := opens.Add(1)
					if ch == 2 {
						close(resumed)
					}
					return herdrcore.AttachResult{Channel: ch, Terminal: ht}
				},
				"terminal.get": func(json.RawMessage) any {
					if failGet.Load() {
						if getFails.Add(1) == 2 {
							close(exhausted)
						}
						return &herdrcore.Error{Kind: "unavailable", Message: "restarting"}
					}
					return ht
				},
				"terminal.list": hcReply(herdrcore.ListResult{Terminals: []herdrcore.Terminal{ht}}),
				"events.subscribe": func(json.RawMessage) any {
					if !allowSub.Load() {
						if subFails.Add(1) == 2 {
							close(subFailed)
						}
						return &herdrcore.Error{Kind: "unavailable", Message: "restarting"}
					}
					n := subs.Add(1)
					switch n {
					case 1:
						close(subReady)
					case 2:
						close(subReconnected)
					}
					ch := uint32(100 + n)
					return herdrcore.SubscribeResult{Channel: &ch}
				},
				"doc.get": func(json.RawMessage) any {
					if docGets.Add(1) == 1 {
						close(firstDocGet)
					}
					return herdrcore.DocGetResult{Version: 1, Value: json.RawMessage(`{}`)}
				},
			}.peer(t)
			peer.peers = make(chan net.Conn, 4)

			s, _ := newHCReadoptServer(t, peer.dial(t))
			b := s.backend.(*hcBackend)

			sess, err := b.attachSession(t.Context(), b.fc, &ht, 80, 24, hcResume, nil)
			if err != nil {
				t.Fatal(err)
			}
			if sess.external {
				t.Fatal("expected owned hcSession (external=false)")
			}

			term := newTestTerminal(nil, Info{
				ID:       "owned-1",
				HCAddr:   ht.Address,
				External: false,
				Alive:    true,
				Cols:     80,
				Rows:     24,
			}, 1024)
			term.server = s
			term.sess = sess
			term.readDone = make(chan struct{})
			term.exited = make(chan struct{})
			sess.BindTerminal(term)

			s.mu.Lock()
			s.terms[term.meta.ID] = term
			s.mu.Unlock()

			t.Cleanup(func() {
				term.detaching.Store(true)
				term.close()
				waitOutputEndReader(t, term)
				awaitHC(t, term.exited, "waitLoop to exit")
			})

			go term.readLoop()
			go term.waitLoop()

			if wakePath == "doc_watch_reconnect" {
				b.mu.Lock()
				b.startDocWatchLocked(b.fc)
				b.mu.Unlock()
				awaitHC(t, subReady, "initial doc subscription")
				awaitHC(t, firstDocGet, "initial doc seed")
			}

			old := peer.nextPeer(t)
			sendTestHC(t, old, 1, herdrcore.FrameData, "head")
			waitReplayContent(t, term, "head")

			// Simulate a transient herdr-core restart failure that exhausts the
			// reader's inline reattach attempts and parks it in waitAfterReadFailure.
			failGet.Store(true)
			if wakePath == "doc_watch_reconnect" {
				allowSub.Store(false)
			}
			_ = old.Close()
			next := peer.nextPeer(t)

			awaitHC(t, exhausted, "exhausted reader terminal.get retries")
			if wakePath == "doc_watch_reconnect" {
				awaitHC(t, subFailed, "doc watch subscribe failure during outage")
			}

			// Mark terminal.get healthy again before triggering the wake path to prove
			// the parked owned reader does not poll HC on its own.
			failGet.Store(false)
			select {
			case <-term.readDone:
				t.Fatalf("owned reader exited during outage: %q", term.outputError)
			case <-resumed:
				t.Fatal("owned reader retried before recovery wake")
			case <-time.After(75 * time.Millisecond):
			}

			switch wakePath {
			case "sync_external":
				b.SyncExternal(s, "")
			case "doc_watch_reconnect":
				allowSub.Store(true)
				awaitHC(t, subReconnected, "doc watch reconnect subscribe")
			}

			awaitHC(t, resumed, "owned reader reattach after "+wakePath)
			sendTestHC(t, next, 2, herdrcore.FrameData, "tail")
			waitReplayContent(t, term, "headtail")

			term.mu.Lock()
			alive := term.meta.Alive
			external := term.meta.External
			outErr := term.outputError
			clients := len(term.clients)
			term.mu.Unlock()
			if !alive || external || outErr != "" || clients != 0 || opens.Load() != 2 {
				t.Fatalf("post-recovery state: alive=%v external=%v outputError=%q clients=%d opens=%d",
					alive, external, outErr, clients, opens.Load())
			}
		})
	}
}
