package ptyd

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"loom/internal/herdrcore"
	"loom/internal/peercred"
	"loom/internal/procid"
)

const displayColors = `{"fg":"#00aaFF","bg":"#123456","cursor":"#FE0012"}`

func decodeDisplay(t *testing.T, raw string) Display {
	t.Helper()
	var d Display
	if err := json.Unmarshal([]byte(raw), &d); err != nil {
		t.Fatal(err)
	}
	return d
}

func TestDisplayJSON(t *testing.T) {
	withCell := func(cell string) string {
		return strings.TrimSuffix(displayColors, "}") + `,"cell":` + cell + "}"
	}
	for _, raw := range []string{displayColors, withCell("[1,1024]")} {
		d := decodeDisplay(t, raw)
		if got, err := json.Marshal(d); err != nil || string(got) != raw {
			t.Fatalf("round trip %s = %s, %v", raw, got, err)
		}
	}
	bad := []string{
		`{}`, `{"bg":"#123456","cursor":"#123456"}`,
		`{"fg":"#123456","cursor":"#123456"}`, `{"fg":"#123456","bg":"#123456"}`,
		strings.Replace(displayColors, "#00aaFF", "#00agFF", 1),
		strings.Replace(displayColors, "#123456", "123456", 1),
		strings.Replace(displayColors, "#FE0012", "#abc", 1),
		strings.Replace(displayColors, "#FE0012", "#abcdef00", 1),
		strings.Replace(displayColors, "#FE0012", "#abcde\\n", 1),
	}
	for _, cell := range []string{"[]", "[8]", "[8,16,24]", "[0,16]", "[8,0]", "[-1,16]", "[8,1025]", "[1025,1]", "[8.5,16]", "[1,4294967295]", "[8,null]", "null", `"8x16"`} {
		bad = append(bad, withCell(cell))
	}
	for _, raw := range bad {
		var ev Event
		if json.Unmarshal([]byte(`{"type":"display","display":`+raw+"}"), &ev) == nil {
			t.Errorf("accepted invalid display %s", raw)
		}
	}
}

func displayPipe(t *testing.T, serve func(net.Conn)) (net.Conn, <-chan struct{}) {
	t.Helper()
	server, page := net.Pipe()
	page.SetDeadline(time.Now().Add(3 * time.Second))
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer server.Close()
		serve(server)
	}()
	t.Cleanup(func() {
		page.Close()
		awaitHC(t, done, "display connection handler to exit")
	})
	return page, done
}

func exchangePipeRequest(t *testing.T, s *Server, req Request) (Response, error) {
	t.Helper()
	pid := os.Getpid()
	caller := peercred.Process{PID: pid, Start: procid.Start(pid)}
	page, _ := displayPipe(t, func(c net.Conn) { s.handle(c, caller) })
	defer page.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if _, err := exchange(ctx, page, pid, Request{Op: "hello", Version: Version}); err != nil {
		t.Fatalf("hello: %v", err)
	}
	return exchange(ctx, page, pid, req)
}

func displayRequest(t *testing.T, s *Server, req Request) *Info {
	t.Helper()
	resp, err := exchangePipeRequest(t, s, req)
	if err != nil || resp.Terminal == nil {
		t.Fatalf("%s %q: terminal=%+v, err=%v", req.Op, req.ID, resp.Terminal, err)
	}
	return resp.Terminal
}

func attachDisplay(t *testing.T, req Request, attach func(net.Conn, Request)) (*Stream, <-chan struct{}) {
	t.Helper()
	page, done := displayPipe(t, func(c net.Conn) { attach(c, req) })
	var resp Response
	if err := readJSON(page, &resp); err != nil || !resp.OK {
		t.Fatalf("attach: %+v, %v", resp, err)
	}
	stream := &Stream{conn: page, displaySupported: resp.DisplaySupported}
	if _, ev, err := stream.Next(); err != nil || ev == nil || ev.Type != "snapshot" {
		t.Fatalf("snapshot: %+v, err=%v", ev, err)
	}
	return stream, done
}

func attachDisplayStream(t *testing.T, s *Server, id string) *Stream {
	t.Helper()
	stream, _ := attachDisplay(t, Request{ID: id, Flow: true}, s.attach)
	return stream
}

type repaintProbe struct {
	pipeSession
	lookups atomic.Int32
}

func (p *repaintProbe) ForegroundPGRP() int {
	p.lookups.Add(1)
	return 0 // never signal a real process
}

func TestSharedAltScreenPassiveAttach(t *testing.T) {
	for _, external := range []bool{true, false} {
		probe := &repaintProbe{}
		term := newTestTerminal(nil, Info{Alive: true, External: external, Cols: 80, Rows: 24}, 1024)
		term.sess = probe
		term.vt.modes = modeBit(1049)
		s := &Server{terms: map[string]*terminal{"term": term}}
		attachDisplayStream(t, s, "term")
		attachDisplayStream(t, s, "term")
		if n := probe.lookups.Load(); external && n != 0 || !external && n != 2 {
			t.Errorf("external=%t: %d automatic repaint attempts for two viewers", external, n)
		}
	}
}

func TestDisplayNonHC(t *testing.T) {
	term := newTestTerminal(nil, Info{ID: "plain", Alive: true, Cols: 80, Rows: 24}, 1024)
	term.sess = &pipeSession{}
	term.inq = make(chan queuedInput, 1)
	s := &Server{terms: map[string]*terminal{"plain": term}}
	stream := attachDisplayStream(t, s, "plain")
	if stream.displaySupported {
		t.Fatal("non-HC terminal advertised display")
	}
	if err := WriteJSON(stream.conn, json.RawMessage(`{"type":"display","display":`+displayColors+"}")); err != nil {
		t.Fatal(err)
	}
	if err := stream.Write([]byte("next")); err != nil {
		t.Fatal(err)
	}
	if in := awaitHC(t, term.inq, "non-HC input after display event"); !in.user || string(in.data) != "next" {
		t.Fatalf("unexpected input: %+v", in)
	}
}

type displayProbe struct {
	pipeSession
	started chan struct{}
	resume  chan struct{}
}

func (s *displayProbe) setDisplay(Display) error {
	close(s.started)
	if s.resume != nil {
		<-s.resume
	}
	return nil
}

func TestDisplayWriteDoesNotBlockOtherTerminals(t *testing.T) {
	stalled := &displayProbe{started: make(chan struct{}), resume: make(chan struct{})}
	defer close(stalled.resume)
	other := &displayProbe{started: make(chan struct{})}
	a := newTestTerminal(nil, Info{ID: "a", Alive: true, Cols: 80, Rows: 24}, 1024)
	b := newTestTerminal(nil, Info{ID: "b", Alive: true, Cols: 80, Rows: 24}, 1024)
	a.sess, b.sess = stalled, other
	s := &Server{terms: map[string]*terminal{"a": a, "b": b}}
	first := attachDisplayStream(t, s, "a")
	second := attachDisplayStream(t, s, "b")
	display := decodeDisplay(t, displayColors)
	if err := first.SetDisplay(&display, 0); err != nil {
		t.Fatal(err)
	}
	awaitHC(t, stalled.started, "first display update to stall")
	if err := second.SetDisplay(&display, 0); err != nil {
		t.Fatal(err)
	}
	awaitHC(t, other.started, "second terminal's display update")
	for _, id := range []string{"b", "a"} {
		displayRequest(t, s, Request{Op: "get", ID: id})
	}
}

func TestHCDisplayCreateAndStream(t *testing.T) {
	previousScope := terminalScope
	terminalScope = func() string { return "pipe test" }
	t.Cleanup(func() { terminalScope = previousScope })

	const initial = `{"fg":"#ffffff","bg":"#000000","cursor":"#112233","cell":[8,16]}`
	var spec CreateSpec
	if err := json.Unmarshal([]byte(`{"cols":91,"rows":33,"display":`+initial+"}"), &spec); err != nil {
		t.Fatal(err)
	}
	spec.CWD, spec.Command = t.TempDir(), []string{"/bin/false", "fixture"}
	live := herdrcore.Terminal{Address: "t1", State: "live", CreatedMs: 42, Cols: 91, Rows: 33}
	type frame struct {
		channel uint32
		kind    byte
		data    string
	}
	frames := make(chan frame, 12)
	attaches := make(chan herdrcore.AttachParams, 4)
	var channel atomic.Uint32
	peer := &hcPipeServer{
		peers: make(chan net.Conn, 4),
		reply: func(method string, raw json.RawMessage) any {
			switch method {
			case "terminal.run":
				var p herdrcore.RunParams
				if err := json.Unmarshal(raw, &p); err != nil {
					t.Error(err)
					return nil
				}
				display, _ := json.Marshal(p.Display)
				if string(display) != initial || p.Size == nil || p.Size.Cols != 91 || p.Size.Rows != 33 ||
					!strings.HasSuffix(strings.Join(p.Argv, " "), "/bin/false fixture") {
					t.Errorf("terminal.run display=%s size=%+v argv=%q", display, p.Size, p.Argv)
				}
				live.Labels = p.Labels
				return live
			case "terminal.attach":
				var p herdrcore.AttachParams
				if err := json.Unmarshal(raw, &p); err != nil {
					t.Error(err)
					return nil
				}
				attaches <- p
				return herdrcore.AttachResult{Terminal: live, Channel: channel.Add(1), AutomaticInput: true}
			case "terminal.get", "terminal.label":
				return live
			case "doc.get":
				return herdrcore.DocGetResult{}
			case "doc.set":
				return herdrcore.DocSetResult{Version: 1}
			}
			t.Errorf("unexpected RPC %q", method)
			return nil
		},
		frame: func(ch uint32, kind byte, data []byte) {
			frames <- frame{ch, kind, string(data)}
		},
	}
	checkAttach := func(resumed bool, want string) {
		t.Helper()
		p := awaitHC(t, attaches, "HC attach")
		display, _ := json.Marshal(p.Display)
		if string(display) != want || p.Terminal != "t1" || p.Resumed != resumed || p.Observe ||
			p.Cols != 91 || p.Rows != 33 || !p.ResizeNotifications || p.History != hcAttachHistoryLines {
			t.Fatalf("terminal.attach = %+v, display=%s", p, display)
		}
	}
	expect := func(want frame) {
		t.Helper()
		if got := awaitHC(t, frames, "HC frame"); got != want {
			t.Fatalf("HC frame = %+v, want %+v", got, want)
		}
	}
	server, _ := newHCReadoptServer(t, peer.dial(t))
	info := displayRequest(t, server, Request{Op: "create", Spec: &spec})
	checkAttach(false, initial)
	old := peer.nextPeer(t)
	stream := attachDisplayStream(t, server, info.ID)
	other := attachDisplayStream(t, server, info.ID)
	if err := stream.SetInputOrigin(false); err != nil {
		t.Fatal(err)
	}
	const changedCell = `{"fg":"#ffffff","bg":"#000000","cursor":"#112233","cell":[9,18]}`
	update := decodeDisplay(t, changedCell)
	if err := stream.SetDisplay(&update, 0); err != nil {
		t.Fatal(err)
	}
	expect(frame{1, herdrcore.FrameFacts, changedCell})
	update = decodeDisplay(t, displayColors)
	if err := stream.SetDisplay(&update, 0); err != nil {
		t.Fatal(err)
	}
	expect(frame{1, herdrcore.FrameFacts, displayColors})
	// A malformed event sent directly to ptyd cannot replace valid facts or
	// consume the input-origin carried by the next binary frame.
	if err := WriteJSON(stream.conn, json.RawMessage(`{"type":"display","display":{"fg":"#ffffff"}}`)); err != nil {
		t.Fatal(err)
	}
	if err := stream.Write([]byte("auto")); err != nil {
		t.Fatal(err)
	}
	expect(frame{1, herdrcore.FrameAutomaticInput, "auto"})
	term, err := server.lookup(info.ID)
	if err != nil {
		t.Fatal(err)
	}
	term.mu.Lock()
	changed := term.userInput.Load() || !term.inputAt.IsZero() || term.meta.Cols != 91 || term.meta.Rows != 33 || term.replay.End() != 0
	for client := range term.clients {
		if client.gone || client.unacked != 0 || len(client.events) != 0 {
			t.Error("display affected another viewer's flow or output")
		}
	}
	term.mu.Unlock()
	if changed {
		t.Fatal("display changed human input, geometry or replay")
	}
	old.Close()
	checkAttach(true, strings.TrimSuffix(displayColors, "}")+`,"cell":[9,18]}`)
	if err := other.SetDisplay(spec.Display, 0); err != nil {
		t.Fatal(err)
	}
	expect(frame{2, herdrcore.FrameFacts, initial})
}

func TestHCDisplayWriteFailureDoesNotReplay(t *testing.T) {
	t.Parallel()
	var attaches, writes atomic.Uint32
	peer := hcRPCScript{
		"terminal.attach": func(raw json.RawMessage) any {
			ch := attaches.Add(1)
			var p herdrcore.AttachParams
			if err := json.Unmarshal(raw, &p); err != nil || !p.Resumed {
				t.Errorf("bad attach %s: %v", raw, err)
			}
			if ch == 1 && strings.Contains(string(raw), `"display"`) || ch == 2 && !strings.Contains(string(raw), `"display":`+displayColors) {
				t.Errorf("channel %d display = %s", ch, raw)
			}
			return herdrcore.AttachResult{Terminal: liveTestHC(), Channel: ch}
		},
		"terminal.get": hcReply(liveTestHC()),
	}.peer(t)
	fail := peer.failNextWriteOnFirstConn()
	peer.frame = func(ch uint32, kind byte, data []byte) {
		if kind != herdrcore.FrameClose && (writes.Add(1) != 1 || ch != 1 || kind != herdrcore.FrameFacts || string(data) != displayColors) {
			t.Errorf("unexpected frame %d/%d %q", ch, kind, data)
		}
	}
	sess, _, _ := attachTestHC(t, peer)
	d := decodeDisplay(t, displayColors)
	fail.Store(true)
	if err := sess.setDisplay(d); err != nil {
		t.Fatal(err)
	}
	waitForMockHCWrites(t, sess)
	if attaches.Load() != 2 || writes.Load() != 1 {
		t.Fatalf("attaches=%d writes=%d", attaches.Load(), writes.Load())
	}
}

// Hold delivery after net.Pipe has accepted the frame. The sender can even
// close its end before readClient sees the report followed by EOF.
type heldDisplayConn struct {
	net.Conn
	release <-chan struct{}
}

func (c heldDisplayConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	<-c.release
	return n, err
}

func TestHCDisplayFocusHandoff(t *testing.T) {
	const dark = `{"fg":"#eeeeee","bg":"#121212","cursor":"#11ddff","cell":[8,16]}`
	const light = `{"fg":"#223344","bg":"#ffffee","cursor":"#6600cc","cell":[12,25]}`
	for _, tc := range []struct {
		name           string
		closeA, closeB bool
	}{
		{"live", false, false}, {"before-EOF", true, false},
		{"winner-detached", false, true}, {"both-closed", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var channel atomic.Uint32
			facts := make(chan string, 4)
			peer := &hcPipeServer{
				reply: func(method string, raw json.RawMessage) any {
					switch method {
					case "terminal.get":
						return liveTestHC()
					case "terminal.attach":
						ch := channel.Add(1)
						var p herdrcore.AttachParams
						if err := json.Unmarshal(raw, &p); err != nil {
							t.Error(err)
						}
						if ch == 2 {
							if data, _ := json.Marshal(p.Display); string(data) != light || !p.Resumed {
								t.Errorf("reattach lost B: %s", raw)
							}
						}
						return herdrcore.AttachResult{Terminal: liveTestHC(), Channel: ch}
					}
					t.Errorf("unexpected RPC %q", method)
					return nil
				},
				frame: func(_ uint32, kind byte, data []byte) {
					if kind == herdrcore.FrameFacts {
						facts <- string(data)
					}
				},
			}
			sess, term, old := attachTestHC(t, peer)
			term.clients = make(map[*client]struct{})
			s := &Server{terms: map[string]*terminal{"term": term}}
			gate := make(chan struct{})
			unblock := sync.OnceFunc(func() { close(gate) })
			defer unblock()
			req := Request{ID: "term", Flow: true, FocusGroup: "local"}
			a, aDone := attachDisplay(t, req, func(c net.Conn, req Request) {
				s.attach(heldDisplayConn{c, gate}, req)
			})
			b, bDone := attachDisplay(t, req, s.attach)
			if !a.displaySupported || !b.displaySupported {
				t.Fatal("HC stream did not advertise display")
			}
			first, second := decodeDisplay(t, dark), decodeDisplay(t, light)
			if err := a.SetDisplay(&first, 1); err != nil {
				t.Fatal(err)
			}
			if tc.closeA {
				a.Close()
			}
			if err := b.SetDisplay(&second, 2); err != nil {
				t.Fatal(err)
			}
			if got := awaitHC(t, facts, "B facts"); got != light {
				t.Fatalf("B facts = %s", got)
			}
			if tc.closeB {
				b.Close()
				awaitHC(t, bDone, "B to detach")
			}
			unblock()
			if tc.closeA {
				awaitHC(t, aDone, "A to detach")
			} else if err := a.Ack(1); err != nil { // next read proves the held frame was processed
				t.Fatal(err)
			}
			waitForMockHCWrites(t, sess)
			if len(facts) != 0 {
				t.Fatalf("A overwrote B: %s", <-facts)
			}
			old.Close()
			if err := term.resize(91, 36); err != nil || channel.Load() != 2 {
				t.Fatalf("reattach on resize: %v, count=%d", err, channel.Load())
			}
		})
	}
}

type focusSession struct {
	pipeSession
	reported  bool
	resizeErr error
}

func (s *focusSession) Resize(int, int) error { return s.resizeErr }

func (s *focusSession) setDisplay(Display) error {
	s.reported = true
	return nil
}

func TestDisplayFocusAndResize(t *testing.T) {
	sess := &focusSession{}
	term := newTestTerminal(nil, Info{Alive: true, Cols: 80, Rows: 24}, 1024)
	term.sess = sess
	attach := func(group string) *client {
		c := &client{focus: term.focusGroupLocked(group)}
		term.clients[c] = struct{}{}
		return c
	}
	a, b := attach("local"), attach("local")
	d := decodeDisplay(t, displayColors)
	display := func(c *client, seq uint64, want bool) {
		t.Helper()
		sess.reported = false
		term.updateView(c, &Event{Type: "display", Display: &d, FocusSeq: seq})
		if sess.reported != want {
			t.Fatalf("focus %d: reported=%t, want %t", seq, sess.reported, want)
		}
	}
	resize := func(c *client, seq uint64, cols int) {
		term.updateView(c, &Event{Type: "resize", Cols: cols, Rows: 24, FocusSeq: seq})
	}
	display(a, 1, true)
	resize(b, 2, 80) // even unchanged dimensions signal a handoff
	display(a, 0, false)
	display(a, 1, false)
	display(a, 2, false) // only the claiming connection can reuse the number
	display(b, 2, true)
	resize(b, 2, 100)
	resize(a, 1, 120)
	resize(a, 0, 90)
	if term.meta.Cols != 100 {
		t.Fatalf("stale resize changed the grid to %d cols", term.meta.Cols)
	}

	resize(a, 10, 0)
	term.updateView(a, &Event{Type: "display", FocusSeq: 10})
	display(a, 1<<53, false)
	display(b, 2, true) // invalid events did not claim focus
	display(attach("other"), 1, true)
	display(a, 1, false)
	display(a, 3, true) // A genuinely regained focus
	replacement := attach("local")
	display(replacement, 3, false)
	display(replacement, 4, true)
	term.detach(replacement)
	display(replacement, 5, false)
	display(a, 3, false)
	display(b, 5, true)

	sess.resizeErr = os.ErrClosed
	resize(a, 6, 110) // losing the HC channel does not return focus to B
	display(b, 5, false)
	display(a, 6, true)
	term.detach(a)
	term.detach(b)
	display(attach("local"), 1, true) // no remaining stream can deliver an old frame
}
