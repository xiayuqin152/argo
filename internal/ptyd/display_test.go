package ptyd

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"strings"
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

func displayClient(t *testing.T, server *Server) *Client {
	t.Helper()
	caller := peercred.Process{PID: os.Getpid(), Start: procid.Start(os.Getpid())}
	return observationWire(t, func(c net.Conn) { server.handle(c, caller) })
}

func attachDisplayStream(t *testing.T, c *Client, id string) *Stream {
	t.Helper()
	stream, _, err := c.AttachWith(id, AttachOptions{Flow: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { stream.Close() })
	if _, ev, err := stream.Next(); err != nil || ev == nil || ev.Type != "snapshot" {
		t.Fatalf("snapshot: %+v, err=%v", ev, err)
	}
	return stream
}

func TestDisplayNonHC(t *testing.T) {
	term := newTestTerminal(nil, Info{ID: "plain", Alive: true, Cols: 80, Rows: 24}, 1024)
	term.sess = &pipeSession{}
	term.inq = make(chan queuedInput, 1)
	c := displayClient(t, &Server{terms: map[string]*terminal{"plain": term}})
	stream := attachDisplayStream(t, c, "plain")
	if stream.displaySupported {
		t.Fatal("non-HC terminal advertised display")
	}
	if err := WriteJSON(stream.conn, json.RawMessage(`{"type":"display","display":`+displayColors+"}")); err != nil {
		t.Fatal(err)
	}
	if err := stream.Write([]byte("next")); err != nil {
		t.Fatal(err)
	}
	select {
	case in := <-term.inq:
		if !in.user || string(in.data) != "next" {
			t.Fatalf("unexpected input: %+v", in)
		}
	case <-time.After(time.Second):
		t.Fatal("non-HC stream did not survive a display event")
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
	c := displayClient(t, &Server{terms: map[string]*terminal{"a": a, "b": b}})
	first := attachDisplayStream(t, c, "a")
	second := attachDisplayStream(t, c, "b")
	display := decodeDisplay(t, displayColors)
	if err := first.SetDisplay(&display); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	select {
	case <-stalled.started:
	case <-ctx.Done():
		t.Fatal("display did not reach session")
	}
	if err := second.SetDisplay(&display); err != nil {
		t.Fatal(err)
	}
	select {
	case <-other.started:
	case <-ctx.Done():
		t.Fatal("display blocked another terminal's update")
	}
	for _, id := range []string{"b", "a"} {
		if _, err := c.GetContext(ctx, id); err != nil {
			t.Fatalf("get %s during display write: %v", id, err)
		}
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
		select {
		case p := <-attaches:
			display, _ := json.Marshal(p.Display)
			if string(display) != want || p.Terminal != "t1" || p.Resumed != resumed || p.Observe ||
				p.Cols != 91 || p.Rows != 33 || !p.ResizeNotifications || p.History != hcAttachHistoryLines {
				t.Fatalf("terminal.attach = %+v, display=%s", p, display)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("missing HC attach")
		}
	}
	expect := func(want frame) {
		t.Helper()
		select {
		case got := <-frames:
			if got != want {
				t.Fatalf("HC frame = %+v, want %+v", got, want)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("missing HC frame %+v", want)
		}
	}
	server, _ := newHCReadoptServer(t, peer.dial(t))
	c := displayClient(t, server)
	info, err := c.Create(spec)
	if err != nil {
		t.Fatal(err)
	}
	checkAttach(false, initial)
	old := peer.nextPeer(t)
	stream := attachDisplayStream(t, c, info.ID)
	other := attachDisplayStream(t, c, info.ID)
	if err := stream.SetInputOrigin(false); err != nil {
		t.Fatal(err)
	}
	const changedCell = `{"fg":"#ffffff","bg":"#000000","cursor":"#112233","cell":[9,18]}`
	update := decodeDisplay(t, changedCell)
	if err := stream.SetDisplay(&update); err != nil {
		t.Fatal(err)
	}
	expect(frame{1, herdrcore.FrameFacts, changedCell})
	update = decodeDisplay(t, displayColors)
	if err := stream.SetDisplay(&update); err != nil {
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
	if err := other.SetDisplay(spec.Display); err != nil {
		t.Fatal(err)
	}
	expect(frame{2, herdrcore.FrameFacts, initial})
}

func TestHCDisplayWriteFailureDoesNotReplay(t *testing.T) {
	t.Parallel()
	var first atomic.Pointer[failDeliveredFrame]
	var attaches, writes atomic.Uint32
	peer := &hcPipeServer{
		wrap: func(conn net.Conn) net.Conn {
			c := &failDeliveredFrame{Conn: conn}
			first.CompareAndSwap(nil, c)
			return c
		},
		reply: func(method string, raw json.RawMessage) any {
			switch method {
			case "terminal.attach":
				ch := attaches.Add(1)
				var p herdrcore.AttachParams
				if err := json.Unmarshal(raw, &p); err != nil || !p.Resumed {
					t.Errorf("bad attach %s: %v", raw, err)
				}
				if ch == 1 && strings.Contains(string(raw), `"display"`) || ch == 2 && !strings.Contains(string(raw), `"display":`+displayColors) {
					t.Errorf("channel %d display = %s", ch, raw)
				}
				return herdrcore.AttachResult{Terminal: liveTestHC(), Channel: ch}
			case "terminal.get":
				return liveTestHC()
			}
			t.Errorf("unexpected RPC %q", method)
			return nil
		},
		frame: func(ch uint32, kind byte, data []byte) {
			if kind != herdrcore.FrameClose && (writes.Add(1) != 1 || ch != 1 || kind != herdrcore.FrameFacts || string(data) != displayColors) {
				t.Errorf("unexpected frame %d/%d %q", ch, kind, data)
			}
		},
	}
	sess, _, _ := attachTestHC(t, peer)
	d := decodeDisplay(t, displayColors)
	first.Load().fail.Store(true)
	if err := sess.setDisplay(d); err != nil {
		t.Fatal(err)
	}
	waitForMockHCWrites(t, sess)
	if attaches.Load() != 2 || writes.Load() != 1 {
		t.Fatalf("attaches=%d writes=%d", attaches.Load(), writes.Load())
	}
}
