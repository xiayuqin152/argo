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
	peer.peers = make(chan net.Conn, 4)
	b := newHCBackend("inst")
	b.sockPath, b.resolved = shortTemp(t)+"/hc.sock", true
	fc, err := herdrcore.NewFramedClient(herdrcore.ClientOptions{Socket: b.sockPath, Owned: &b.owned, DialFunc: peer.dial(t)})
	if err != nil {
		t.Fatal(err)
	}
	b.fc = fc
	t.Cleanup(b.CloseDetach)
	ht := liveTestHC()
	s, err := b.attachSession(t.Context(), fc, &ht, 80, 24, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	term := newTestTerminal(nil, Info{Alive: true, ID: "hc-t1", External: true, Cols: 80, Rows: 24}, 1024)
	term.sess = s
	s.BindTerminal(term)
	return s, term, <-peer.peers
}

func (p *hcPipeServer) nextPeer(t *testing.T) net.Conn {
	t.Helper()
	select {
	case conn := <-p.peers:
		return conn
	case <-time.After(2 * time.Second):
		t.Fatal("no HC reconnect")
		return nil
	}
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
	var attaches, credit atomic.Uint32
	var inputs atomic.Int32
	peer := &hcPipeServer{
		reply: func(method string, raw json.RawMessage) any {
			switch method {
			case "terminal.attach":
				var params herdrcore.AttachParams
				if err := json.Unmarshal(raw, &params); err != nil || !params.Resumed || !params.ResizeNotifications || params.Terminal != "t1" {
					t.Errorf("resume: %s, err=%v", raw, err)
				}
				return herdrcore.AttachResult{Channel: attaches.Add(1), Terminal: liveTestHC(), AutomaticInput: true}
			case "terminal.get":
				return liveTestHC()
			}
			t.Errorf("unexpected RPC %s", method)
			return nil
		},
		frame: func(ch uint32, kind byte, data []byte) {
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
		},
	}
	s, term, old := attachTestHC(t, peer)
	sendTestHC(t, old, 1, herdrcore.FrameData, "abc")
	var buf [1]byte
	if n, err := s.Read(buf[:]); n != 1 || err != nil || buf[0] != 'a' {
		t.Fatalf("first byte = %q, %v", buf[:n], err)
	}
	// The reader has a split frame and a whole queued frame when the writer
	// wins the reconnect. Neither frame belongs to the new credit window.
	sendTestHC(t, old, 1, herdrcore.FrameData, "def")
	sendTestHC(t, old, 1, herdrcore.FrameResize, "\x64\x00\x1e\x00")
	_ = old.Close()
	next := peer.nextPeer(t)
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
			peer := &hcPipeServer{
				wrap: func(c net.Conn) net.Conn { clients <- c; return c },
				reply: func(method string, _ json.RawMessage) any {
					switch method {
					case "terminal.attach":
						ch := attaches.Add(1)
						if ch == 2 {
							close(resumed)
						}
						return herdrcore.AttachResult{Channel: ch, Terminal: liveTestHC()}
					case "terminal.get":
						if lookups.Add(1) == 1 && failure == "core unavailable" {
							return &herdrcore.Error{Kind: "unavailable", Message: "restarting"}
						}
						return liveTestHC()
					}
					t.Errorf("unexpected RPC %s", method)
					return nil
				},
			}
			s, _, conn := attachTestHC(t, peer)
			sendTestHC(t, conn, 1, herdrcore.FrameData, "first")
			switch failure {
			case "channel closed":
				sendTestHC(t, conn, 1, herdrcore.FrameClose, "{}")
			case "read deadline":
				if err := (<-clients).SetReadDeadline(time.Unix(1, 0)); err != nil {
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
			until := time.After(3 * time.Second)
			select {
			case got := <-done:
				t.Fatalf("live reader ended on %s: %q", failure, got)
			case <-until:
				t.Fatal("reader did not reattach")
			case <-resumed:
			}
			if failure != "channel closed" {
				conn = peer.nextPeer(t)
			}
			sendTestHC(t, conn, 2, herdrcore.FrameData, "second")
			sendTestHC(t, conn, 2, herdrcore.FrameClose, `{"signal":15}`)
			select {
			case got := <-done:
				if got != "firstsecond" || s.Wait() != 143 || attaches.Load() != 2 {
					t.Fatalf("output=%q, exit=%d attaches=%d", got, s.Wait(), attaches.Load())
				}
			case <-until:
				t.Fatal("reader did not finish")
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
				select {
				case <-term.exited:
				case <-time.After(2 * time.Second):
					t.Error("waitLoop did not exit")
				}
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
			select {
			case <-exhausted:
			case <-time.After(2 * time.Second):
				t.Fatal("missing second " + tc.fail)
			}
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
			select {
			case <-resumed:
			case <-time.After(2 * time.Second):
				t.Fatal("missing resumed attach")
			}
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
			peer := &hcPipeServer{reply: func(method string, _ json.RawMessage) any {
				switch method {
				case "terminal.attach":
					return herdrcore.AttachResult{Channel: 1, Terminal: liveTestHC()}
				case "terminal.get":
					return &herdrcore.Error{Kind: "denied", Message: "denied"}
				}
				t.Errorf("unexpected RPC %s", method)
				return nil
			}}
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
	var inputs atomic.Int32
	peer := &hcPipeServer{
		reply: func(method string, _ json.RawMessage) any {
			if method != "terminal.attach" {
				t.Errorf("unexpected RPC %s", method)
			}
			return herdrcore.AttachResult{Channel: 1, Terminal: liveTestHC()}
		},
		frame: func(_ uint32, kind byte, _ []byte) {
			if kind == herdrcore.FrameData && inputs.Add(1) == 1 {
				close(stalled)
				<-release
			}
		},
	}
	_, term, _ := attachTestHC(t, peer)
	defer close(release)
	if err := term.input([]byte("first")); err != nil {
		t.Fatal(err)
	}
	<-stalled
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- term.inputContext(ctx, []byte("cancel this")) }()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("input canceled during write: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("canceled input stuck behind a stalled HC peer")
	}
	if inputs.Load() != 1 {
		t.Fatal("replayed a canceled frame")
	}
}

// A writer may report an error along with the last bytes of a frame. That
// input may already be executing and cannot be retried on the new channel.
type failDeliveredFrame struct {
	net.Conn
	fail atomic.Bool
}

func (c *failDeliveredFrame) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	if err == nil && c.fail.CompareAndSwap(true, false) {
		return n, io.ErrUnexpectedEOF
	}
	return n, err
}

func TestHCInputDoesNotReplayPossiblyDeliveredFrame(t *testing.T) {
	t.Parallel()
	delivered := make(chan struct{})
	var inputs atomic.Int32
	var first atomic.Pointer[failDeliveredFrame]
	peer := &hcPipeServer{
		reply: func(method string, _ json.RawMessage) any {
			switch method {
			case "terminal.attach":
				return herdrcore.AttachResult{Channel: 1, Terminal: liveTestHC()}
			case "terminal.get":
				return liveTestHC()
			}
			t.Errorf("unexpected RPC %s", method)
			return nil
		},
		wrap: func(conn net.Conn) net.Conn {
			c := &failDeliveredFrame{Conn: conn}
			first.CompareAndSwap(nil, c)
			return c
		},
		frame: func(_ uint32, kind byte, _ []byte) {
			if kind == herdrcore.FrameData && inputs.Add(1) == 1 {
				close(delivered)
			}
		},
	}
	s, term, _ := attachTestHC(t, peer)
	first.Load().fail.Store(true)
	if err := term.input([]byte("run once\n")); !errors.Is(err, herdrcore.ErrInputUncertain) {
		t.Errorf("ambiguous write = %v", err)
	}
	select {
	case <-delivered:
	case <-time.After(time.Second):
		t.Fatal("original input never reached the first peer")
	}
	waitForMockHCWrites(t, s)
	if n := inputs.Load(); n != 1 {
		t.Errorf("possibly delivered frame sent %d times", n)
	}
}

func TestHCReadDisconnectReportsFinishedOrFailed(t *testing.T) {
	t.Parallel()
	for _, state := range []string{"finished", "not_found", "denied"} {
		t.Run(state, func(t *testing.T) {
			peer := &hcPipeServer{reply: func(method string, _ json.RawMessage) any {
				switch method {
				case "terminal.attach":
					return herdrcore.AttachResult{Channel: 1, Terminal: liveTestHC()}
				case "terminal.get":
					if state != "finished" {
						return &herdrcore.Error{Kind: state, Message: "cannot confirm exit"}
					}
					end := liveTestHC()
					code := 19
					end.State, end.PID, end.ExitCode, end.Title = "finished", nil, &code, "done"
					return end
				case "terminal.read":
					return herdrcore.ReadResult{Text: "last line"}
				}
				t.Errorf("unexpected RPC %s", method)
				return nil
			}}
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
	peer := &hcPipeServer{
		reply: func(method string, raw json.RawMessage) any {
			switch method {
			case "terminal.attach":
				ch := attaches.Add(1)
				var p struct{ Display json.RawMessage }
				if err := json.Unmarshal(raw, &p); err != nil {
					t.Error(err)
				}
				if p.Display != nil {
					checkDisplay(ch, p.Display)
				}
				return herdrcore.AttachResult{Channel: ch, Terminal: liveTestHC()}
			case "terminal.get":
				lookups.Add(1)
				return liveTestHC()
			}
			t.Errorf("unexpected RPC %q", method)
			return nil
		},
		frame: func(ch uint32, kind byte, data []byte) {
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
		},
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
		select {
		case err := <-results:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("input, resize or display stuck during reconnect")
		}
	}
	sendTestHC(t, next, 2, herdrcore.FrameData, "tail")
	if err := <-results; err != nil {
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
	s, _ := newHCReadoptServer(t, hcPipe(t, func(method string, _ json.RawMessage) any {
		calls[method]++
		if method == "terminal.attach" && calls[method] == 2 {
			return herdrcore.AttachResult{Channel: 3, Terminal: liveTestHC()}
		}
		return &herdrcore.Error{Kind: "unavailable", Message: "handoff"}
	}))
	fc := s.backend.(*hcBackend).fc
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
		peer := &hcPipeServer{reply: func(method string, _ json.RawMessage) any {
			switch method {
			case "terminal.attach":
				return herdrcore.AttachResult{Channel: 1, Terminal: liveTestHC()}
			case "terminal.get":
				return liveTestHC()
			case "terminal.kill":
				killed.Add(1)
				return liveTestHC()
			case "terminal.rm":
				removed.Add(1)
				return herdrcore.RemoveResult{Removed: "t1"}
			}
			t.Errorf("unexpected external RPC %q", method)
			return nil
		}}
		s, _, _ := attachTestHC(t, peer)
		want := int32(0)
		if explicit {
			// Exercise HC cleanup only, without signalling a real process.
			exited := make(chan struct{})
			close(exited)
			<-s.Hangup(0, exited, nil)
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
	for _, reuse := range []bool{false, true} {
		finished := initial
		code := 23
		finished.State, finished.PID, finished.ExitCode = "finished", nil, &code
		if reuse {
			finished.Labels = nil
		}
		s, _ := newHCReadoptServer(t, hcPipe(t, func(method string, _ json.RawMessage) any {
			switch method {
			case "terminal.attach":
				return &herdrcore.Error{Kind: "finished", Message: "finished before attach"}
			case "terminal.get":
				return finished
			case "terminal.read":
				if reuse {
					t.Error("read final screen from a different terminal")
				}
				return herdrcore.ReadResult{Text: "one\ntwo\n"}
			case "doc.get":
				return herdrcore.DocGetResult{}
			}
			t.Errorf("unexpected RPC %q", method)
			return nil
		}))
		b := s.backend.(*hcBackend)
		sess, err := b.attachSession(t.Context(), b.fc, &initial, 80, 24, false, nil)
		if reuse {
			if !errors.Is(err, errTerminalIdentityChanged) {
				t.Fatalf("reused terminal: %v", err)
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		out, err := io.ReadAll(sess)
		if err != nil || string(out) != "one\r\ntwo\r\n" || sess.Wait() != code {
			t.Fatalf("fast exit: output=%q err=%v exit=%d", out, err, sess.Wait())
		}
		sess.removeFromHerdrAppLayout()
		_ = sess.Close()
	}
}
