package ptyd

import (
	"net"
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
	for range len(keys) + 1 {
		check(term.writeInputAtContext(t.Context(), awaitHC(t, term.inq, "input frame"), nil))
	}
	if term.keyboardSeq != uint64(len(keys)) {
		t.Fatalf("keyboard sequence after reconnect = %d, want %d user frames", term.keyboardSeq, len(keys))
	}
	waitForMockHCWrites(t, sess)
	mu.Lock()
	defer mu.Unlock()
	if want := strings.Join(keys, ""); len(term.inq) != 0 || string(*written) != want {
		t.Fatalf("queued %d extra frames, got %d user bytes, want %d in original order", len(term.inq), len(*written), len(want))
	}
}
