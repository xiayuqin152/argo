package ptyd

import (
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"strings"
	"testing"
	"time"
)

func TestAttachedInputAcrossReconnect(t *testing.T) {
	term := newTestTerminal(nil, Info{Alive: true, Cols: 80, Rows: 24}, 1024)
	term.inq = make(chan queuedInput, inputQueueLen)
	term.exited = make(chan struct{})
	// Hold the writer until both streams detach. Already accepted data
	// belongs to the terminal, but a pending input-origin belongs to its stream.
	attach := func(send func(*Stream)) {
		t.Helper()
		left, right := net.Pipe()
		stream := &Stream{conn: left}
		left.SetWriteDeadline(time.Now().Add(3 * time.Second))
		done := make(chan struct{})
		go func() {
			term.readClient(&client{conn: right})
			close(done)
		}()
		defer func() {
			stream.Close()
			awaitHC(t, done, "detach")
		}()
		send(stream)
	}
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	attach(func(s *Stream) {
		check(s.Write(nil))
		check(s.SetInputOrigin(false))
		check(s.Ack(5))
		check(s.Write([]byte("\x1b[0n")))
		check(s.SetInputOrigin(false))
	})
	if term.userInput.Load() {
		t.Fatal("empty input or terminal status reply canceled startup confirmation")
	}
	paste := "\x1b[200~" + strings.Repeat("中文", hcPlainInputChunkBytes/6+1) + "\n第二行\x1b[201~"
	keys := []string{paste, "\x1b[1;5D", "\x1b\r", "\x07", "\r"}
	attach(func(s *Stream) {
		check(s.Write([]byte(keys[0])))
		// An empty data frame still consumes its own input-origin.
		check(s.SetInputOrigin(false))
		check(s.Write(nil))
		for _, key := range keys[1:] {
			check(s.Write([]byte(key)))
		}
	})
	if !term.userInput.Load() || term.interruptSeq.Load() != 0 {
		t.Fatal("queued paste and modified keys must count as user input without interrupting")
	}
	sess, written, mu, cleanup := newMockHCSessionForWriteTest(t)
	defer cleanup()
	term.sess = sess
	defer term.releaseScreenEmulator()
	keysBeforeDrain := term.screen().Keyboard
	for range len(keys) + 1 {
		check(term.writeInputAtContext(t.Context(), awaitHC(t, term.inq, "input frame"), nil))
	}
	if term.keyboardSeq != uint64(len(keys)) || term.keyboard.Seq != term.keyboardSeq {
		t.Fatalf("accepted %d, drained %d, want %d user frames", term.keyboardSeq, term.keyboard.Seq, len(keys))
	}
	s := &Server{terms: map[string]*terminal{"t": term}}
	if s.request(Request{Op: "input", ID: "t", Delivery: true, Keyboard: keysBeforeDrain, Data: []byte("\r")}).Error != ErrKeyboardChanged.Error() {
		t.Fatal("HC accepted an Enter from before the attached keys drained")
	}
	waitForMockHCWrites(t, sess)
	mu.Lock()
	defer mu.Unlock()
	if want := strings.Join(keys, ""); len(term.inq) != 0 || string(*written) != want {
		t.Fatalf("queued %d extra frames, got %d user bytes, want %d in original order", len(term.inq), len(*written), len(want))
	}
}

func TestEnterKeyboardGuard(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	s := &Server{terms: map[string]*terminal{}}
	for _, id := range []string{"a", "b"} {
		term := newTestTerminal(w, Info{ID: id, Alive: true, Cols: 40, Rows: 6,
			Agent: json.RawMessage(`{"run":"r","launch":"l"}`)}, 1024)
		term.inq = make(chan queuedInput, 1)
		s.terms[id] = term
		defer term.releaseScreenEmulator()
	}
	term := s.terms["a"]
	screen := func() KeyboardState { return s.request(Request{Op: "screen", ID: "a"}).Screen.Keyboard }
	keys := screen()
	if keys.ID == "" || keys.Seq != 0 || keys == s.terms["b"].screen().Keyboard {
		t.Fatalf("initial keyboard: %+v", keys)
	}
	enter := Request{Op: "input-agent", ID: "b", Run: "r", Launch: "l", Data: []byte("\r"), Keyboard: keys}
	if s.request(enter).Error != ErrKeyboardChanged.Error() {
		t.Fatal("a different PTY accepted the same sequence")
	}
	enter.ID = "a"
	if err := term.inputAgent("r", "l", []byte("paste"), true); err != nil {
		t.Fatal(err)
	}
	if !s.request(Request{Op: "input", ID: "a", Delivery: true, Data: []byte("command")}).OK ||
		!s.request(deliveryRequest("a", []byte("auto"))).OK {
		t.Fatal("command delivery failed")
	}
	if err := term.inputAuto([]byte("reply")); err != nil || !s.request(enter).OK {
		t.Fatalf("delivery or terminal reply counted as a key: %v", err)
	}
	term.enqueueInput([]byte("x"), true)
	if s.request(enter).Error != ErrKeyboardChanged.Error() {
		t.Fatal("Enter overtook an accepted attached key")
	}
	if err := term.writeInputAtContext(t.Context(), <-term.inq, nil); err != nil {
		t.Fatal(err)
	}
	enter.Keyboard = screen()
	if enter.Keyboard.Seq != 1 || !s.request(enter).OK {
		t.Fatal("fresh snapshot refused after draining the keyboard")
	}

	// An old peer can implement input-agent while silently dropping new
	// fields. A new peer must catch even a key after the last screen check.
	client, _ := displayPipe(t, func(daemon net.Conn) {
		var req Request
		if readJSON(daemon, &req) == nil && s.request(Request{Op: "input", ID: "a", Data: []byte("\x15")}).OK &&
			s.request(Request{Op: "input", ID: "a", Data: []byte("x")}).OK {
			WriteJSON(daemon, s.request(req))
		}
	})
	c := &Client{}
	ctx := WithKeyboard(t.Context(), enter.Keyboard, time.Now())
	enter.Keyboard = KeyboardState{}
	if started, err := c.inputAfterHello(ctx, client, Response{}, enter, nil); started || !errors.Is(err, ErrKeyboardChanged) {
		t.Fatalf("unguarded downgrade: started=%t err=%v", started, err)
	}
	if started, err := c.inputAfterHello(ctx, client, Response{KeyboardGuard: true}, enter, nil); !started || !errors.Is(err, ErrKeyboardChanged) {
		t.Fatalf("racing key: started=%t err=%v", started, err)
	}
	got := displayRequest(t, s, Request{Op: "get", ID: "a"})
	if got.Keyboard != screen() || got.Keyboard.Seq != 3 || got.InputAt.IsZero() {
		t.Fatalf("get and cached screen after Ctrl+U and immediate restoration: %+v", got)
	}
	if s.request(Request{Op: "input", ID: "a", Delivery: true, Keyboard: keys, Data: []byte("\r")}).Error != ErrKeyboardChanged.Error() {
		t.Fatal("unguarded Enter through ordinary input")
	}
	w.Close()
	if got, err := io.ReadAll(r); err != nil || string(got) != "pastecommandautoreply\rx\r\x15x" {
		t.Fatalf("PTY input %q: %v", got, err)
	}
}

func TestLegacyEnterAfterHello(t *testing.T) {
	// One persistent observation connection and a separate input connection,
	// both talking to the same daemon without the keyboard guard.
	at := time.Now()
	observationConn, _ := displayPipe(t, func(observer net.Conn) {
		for range 2 {
			var req Request
			if readJSON(observer, &req) != nil || req.Op != "get" || req.ID != "t" {
				return
			}
			WriteJSON(observer, Response{OK: true, Terminal: &Info{ID: req.ID, InputAt: at}})
		}
	})
	input, _ := displayPipe(t, func(daemon net.Conn) {
		var req Request
		if readJSON(daemon, &req) == nil && req.Keyboard == (KeyboardState{}) && string(req.Data) == "\r" {
			WriteJSON(daemon, Response{OK: true})
		}
	})
	c := &Client{observation: &observation{conn: observationConn, pid: 1, ctx: t.Context(), ioGate: make(chan struct{}, 1)}}
	ctx := WithKeyboard(t.Context(), KeyboardState{}, at.Add(-time.Second))
	enter := Request{Op: "input-agent", ID: "t", Data: []byte("\r")}
	if started, err := c.inputAfterHello(ctx, input, Response{PID: 1}, enter, nil); started || !errors.Is(err, ErrKeyboardChanged) {
		t.Fatalf("keyboard input during hello: started=%t err=%v", started, err)
	}
	ctx = WithKeyboard(t.Context(), KeyboardState{}, at)
	if started, err := c.inputAfterHello(ctx, input, Response{PID: 1}, enter, nil); !started || err != nil {
		t.Fatalf("own paste refused: started=%t err=%v", started, err)
	}
}
