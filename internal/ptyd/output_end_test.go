package ptyd

import (
	"io"
	"net"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

// No shell, PTY, listener or daemon. Reuse the production reader with an
// anonymous pipe, and attach/writeClient with bounded in-memory connections.
type outputEndClient struct {
	stream *Stream
	c      *client
	snap   Event
}

func attachOutputEndClient(t *testing.T, term *terminal, flow bool, since *int64) outputEndClient {
	t.Helper()
	server, page := net.Pipe()
	deadline := time.Now().Add(3 * time.Second)
	server.SetDeadline(deadline)
	page.SetDeadline(deadline)
	s := &Server{terms: map[string]*terminal{"id": term}}
	done := make(chan struct{})
	go func() { defer close(done); s.attach(server, Request{ID: "id", Flow: flow, Since: since}) }()
	t.Cleanup(func() {
		page.Close()
		server.Close()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Error("fixture attach did not exit")
		}
	})
	var response Response
	if err := readJSON(page, &response); err != nil || !response.OK {
		t.Fatalf("attach: %+v, %v", response, err)
	}
	var snap Event
	if err := readJSON(page, &snap); err != nil || snap.Type != "snapshot" || !snap.OutputEndSupported {
		t.Fatalf("snapshot capability: %+v, %v", snap, err)
	}
	if snap.Prefix > 0 {
		kind, prefix, err := ReadFrame(page)
		if err != nil || kind != FrameData || len(prefix) != snap.Prefix {
			t.Fatalf("prefix: kind=%v len=%d err=%v", kind, len(prefix), err)
		}
	}
	term.mu.Lock()
	defer term.mu.Unlock()
	for c := range term.clients {
		if c.conn == server {
			return outputEndClient{stream: &Stream{conn: page}, c: c, snap: snap}
		}
	}
	t.Fatal("fixture client not registered")
	return outputEndClient{}
}

func (c outputEndClient) next(t *testing.T) ([]byte, *Event) {
	t.Helper()
	data, ev, err := c.stream.Next()
	if err != nil {
		t.Fatal(err)
	}
	return data, ev
}

func (c outputEndClient) event(t *testing.T, kind string) Event {
	t.Helper()
	data, ev := c.next(t)
	if len(data) != 0 || ev == nil || ev.Type != kind {
		t.Fatalf("want %s, got data=%q event=%+v", kind, data, ev)
	}
	return *ev
}

func runOutputEndReader(t *testing.T, term *terminal) *os.File {
	t.Helper()
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	term.ptmx, term.readDone = reader, make(chan struct{})
	t.Cleanup(func() {
		writer.Close()
		term.mu.Lock()
		term.closedClients = true
		term.notifyAllLocked()
		term.mu.Unlock()
		reader.Close()
		waitOutputEndReader(t, term)
	})
	go term.readLoop()
	return writer
}

func waitOutputEndReader(t *testing.T, term *terminal) {
	t.Helper()
	select {
	case <-term.readDone:
	case <-time.After(3 * time.Second):
		t.Fatal("fixture reader did not exit")
	}
}

func TestOutputEndAfterExitTailAndFlowPause(t *testing.T) {
	for _, fast := range []bool{false, true} {
		name := "all-readers-paused"
		if fast {
			name = "fast-and-paused-clients"
		}
		t.Run(name, func(t *testing.T) {
			term := newTestTerminal(nil, Info{ID: "id", Alive: true, Cols: 20, Rows: 8}, ReplaySize)
			slow := attachOutputEndClient(t, term, true, nil)
			clients := []outputEndClient{slow}
			if fast {
				clients = append(clients, attachOutputEndClient(t, term, true, nil))
			}
			term.mu.Lock()
			slow.c.blocked, slow.c.unacked = true, flowHigh
			term.recordExitLocked(7)
			term.mu.Unlock()
			for _, c := range clients {
				ev := c.event(t, "exit")
				if ev.Code == nil || *ev.Code != 7 {
					t.Fatalf("exit code: %+v", ev)
				}
			}
			writer := runOutputEndReader(t, term)
			const tail = "lateTAIL"
			if _, err := writer.Write([]byte(tail)); err != nil {
				t.Fatal(err)
			}
			writer.Close() // real EOF for the isolated reader, not process exit
			if fast {
				waitOutputEndReader(t, term)
				data, ev := clients[1].next(t)
				if string(data) != tail || ev != nil {
					t.Fatalf("fast tail: %q %+v", data, ev)
				}
				final := clients[1].event(t, "output-end")
				if final.End == nil || *final.End != int64(len(tail)) {
					t.Fatalf("fast final offset: %+v", final)
				}
			}
			// Even after reader EOF, the slow client's final marker cannot pass
			// the bytes held behind its ACK window.
			slow.stream.conn.SetReadDeadline(time.Now().Add(30 * time.Millisecond))
			if _, _, err := slow.stream.Next(); err == nil {
				t.Fatal("flow-paused client received data or a premature marker")
			} else if e, ok := err.(net.Error); !ok || !e.Timeout() {
				t.Fatal(err)
			}
			slow.stream.conn.SetReadDeadline(time.Now().Add(3 * time.Second))
			term.mu.Lock()
			if term.meta.Alive || term.outputDone != fast || (!fast && !term.readerWaiting) {
				t.Errorf("exit/reader states: alive=%v outputDone=%v readerWaiting=%v", term.meta.Alive, term.outputDone, term.readerWaiting)
			}
			term.mu.Unlock()
			if err := slow.stream.Ack(flowHigh); err != nil {
				t.Fatal(err)
			}
			data, ev := slow.next(t)
			if string(data) != tail || ev != nil {
				t.Fatalf("slow tail: %q %+v", data, ev)
			}
			final := slow.event(t, "output-end")
			if final.End == nil || *final.End != int64(len(tail)) {
				t.Fatalf("slow final offset: %+v", final)
			}
			waitOutputEndReader(t, term)
			term.finishOutput(io.EOF) // completion is idempotent
			term.mu.Lock()
			term.queueLocked(Event{Type: "title", Title: "after-final"})
			term.mu.Unlock()
			for _, c := range clients {
				c.event(t, "title") // no duplicate output-end between it and the final marker
			}
		})
	}
}

func TestOutputEndReaderEOFBeforeExit(t *testing.T) {
	term := newTestTerminal(nil, Info{ID: "id", Alive: true, Cols: 20, Rows: 8}, ReplaySize)
	c := attachOutputEndClient(t, term, false, nil)
	writer := runOutputEndReader(t, term)
	if _, err := writer.Write([]byte("last")); err != nil {
		t.Fatal(err)
	}
	writer.Close()
	waitOutputEndReader(t, term)
	data, ev := c.next(t)
	if string(data) != "last" || ev != nil {
		t.Fatalf("tail before exit: %q %+v", data, ev)
	}
	term.mu.Lock()
	if !term.meta.Alive || !term.outputDone || len(c.c.events) != 0 {
		t.Errorf("EOF must not change Alive or announce history: alive=%v done=%v events=%v", term.meta.Alive, term.outputDone, c.c.events)
	}
	term.recordExitLocked(0)
	term.mu.Unlock()
	c.event(t, "exit")
	final := c.event(t, "output-end")
	if final.End == nil || *final.End != 4 {
		t.Fatalf("final offset: %+v", final)
	}
}

func TestOutputEndCloseDuringDrain(t *testing.T) {
	for _, stage := range []string{"reader", "ack"} {
		t.Run(stage, func(t *testing.T) {
			term := newTestTerminal(nil, Info{Cols: 20, Rows: 8}, 1024)
			server, page := net.Pipe()
			defer page.Close()
			defer server.Close()
			term.readDone = make(chan struct{})
			c := &client{conn: server, flow: true, notify: make(chan struct{}, 1)}
			term.clients[c] = struct{}{}
			if stage == "ack" {
				c.blocked, c.unacked = true, flowHigh
				term.replay.Write([]byte("tail"))
				term.finishOutput(io.EOF)
				close(term.readDone)
			}
			term.close()
			done := make(chan struct{})
			go func() {
				defer close(done)
				term.writeClient(c)
			}()
			// close filled notify. The next send succeeds only when the
			// writer has checked closedClients and elected to wait.
			select {
			case <-done:
				t.Fatalf("writer left before final %s", stage)
			case c.notify <- struct{}{}:
			}
			stream := outputEndClient{stream: &Stream{conn: page}}
			if stage == "ack" {
				term.ack(c, flowHigh)
				if data, _ := stream.next(t); string(data) != "tail" {
					t.Fatalf("tail = %q", data)
				}
				if ev := stream.event(t, "output-end"); ev.End == nil || *ev.End != 4 {
					t.Fatalf("end = %+v", ev)
				}
			} else {
				term.finishOutput(os.ErrClosed)
				close(term.readDone)
				if ev := stream.event(t, "output-error"); ev.Reason != "aborted" {
					t.Fatalf("reader result = %+v", ev)
				}
			}
			awaitHC(t, done, "client to finish")
		})
	}
}

func TestOutputEndAttachSnapshotResume(t *testing.T) {
	for _, resume := range []bool{false, true} {
		t.Run(map[bool]string{false: "snapshot", true: "resume"}[resume], func(t *testing.T) {
			term := newTestTerminal(nil, Info{ID: "id", Alive: true, Cols: 20, Rows: 8}, ReplaySize)
			term.replay.Write([]byte("ABCDEF"))
			term.vt.Feed([]byte("ABCDEF"))
			term.finishOutput(io.EOF)
			term.mu.Lock()
			term.recordExitLocked(0)
			term.mu.Unlock()
			var since *int64
			want := "ABCDEF"
			if resume {
				offset := int64(3)
				since, want = &offset, "DEF"
			}
			c := attachOutputEndClient(t, term, true, since)
			if c.snap.Resume != resume || c.snap.End == nil || *c.snap.End != 6 {
				t.Fatalf("snapshot: %+v", c.snap)
			}
			data, ev := c.next(t)
			if string(data) != want || ev != nil {
				t.Fatalf("replay: %q %+v", data, ev)
			}
			c.event(t, "exit")
			final := c.event(t, "output-end")
			if final.End == nil || *final.End != 6 {
				t.Fatalf("attach final: %+v", final)
			}
		})
	}
}

func TestOutputEndBacklogAndConcurrentCompletion(t *testing.T) {
	t.Run("backlog-preserves-both-states", func(t *testing.T) {
		term, c := eventBacklogTerminal()
		term.meta.Alive = true
		resizeBacklog(term, maxEvents)
		term.recordExitLocked(2)
		term.finishOutput(io.EOF)
		if !c.resync || len(c.events) != 2 || c.events[0].ev.Type != "exit" || c.events[1].ev.Type != "output-end" || c.events[1].off != term.replay.End() {
			t.Fatalf("protected markers: %+v", c.events)
		}
		snap, _ := term.snapshotLocked(c)
		if !snap.OutputEndSupported || len(snap.Sizes) != maxEvents || snap.End == nil || *snap.End != term.replay.End() {
			t.Fatalf("resync lost capability or geometry: %+v", snap)
		}
	})
	t.Run("read-exit-race", func(t *testing.T) {
		term := newTestTerminal(nil, Info{Alive: true, Cols: 20, Rows: 8}, ReplaySize)
		c := &client{}
		term.clients[c] = struct{}{}
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); <-start; term.finishOutput(io.EOF) }()
		go func() {
			defer wg.Done()
			<-start
			term.mu.Lock()
			defer term.mu.Unlock()
			term.recordExitLocked(0)
		}()
		close(start)
		wg.Wait()
		var kinds []string
		for _, q := range c.events {
			kinds = append(kinds, q.ev.Type)
		}
		if !reflect.DeepEqual(kinds, []string{"exit", "output-end"}) || c.events[1].ev.End == nil || *c.events[1].ev.End != 0 {
			t.Fatalf("completion race: %+v", c.events)
		}
	})
}

func TestOutputEndResyncDeliversReplayThenMarker(t *testing.T) {
	term := newTestTerminal(nil, Info{ID: "id", Alive: true, Cols: 20, Rows: 8}, ReplaySize)
	c := attachOutputEndClient(t, term, true, nil)
	term.mu.Lock()
	c.c.blocked, c.c.unacked = true, flowHigh
	resizeBacklog(term, maxEvents)
	term.recordExitLocked(0)
	term.mu.Unlock()
	term.finishOutput(io.EOF)
	if err := c.stream.Ack(flowHigh); err != nil {
		t.Fatal(err)
	}
	c.event(t, "gap")
	snap := c.event(t, "snapshot")
	if !snap.OutputEndSupported || snap.End == nil || *snap.End != maxEvents || len(snap.Sizes) != maxEvents {
		t.Fatalf("resync lost capability, bytes or geometry: %+v", snap)
	}
	if snap.Prefix > 0 {
		data, ev := c.next(t)
		if len(data) != snap.Prefix || ev != nil {
			t.Fatalf("resync prefix: %q %+v", data, ev)
		}
	}
	data, ev := c.next(t)
	if string(data) != strings.Repeat("x", maxEvents) || ev != nil {
		t.Fatalf("resync replay: %q %+v", data, ev)
	}
	c.event(t, "exit")
	final := c.event(t, "output-end")
	if final.End == nil || *final.End != *snap.End {
		t.Fatalf("resync final offset: %+v", final)
	}
	term.mu.Lock()
	term.queueLocked(Event{Type: "title", Title: "after-final"})
	term.mu.Unlock()
	c.event(t, "title") // resync must not duplicate completion
}

func TestOutputEndUnsafeReplayWaitsForPostExitBoundary(t *testing.T) {
	term := newTestTerminal(nil, Info{ID: "id", Alive: true, Cols: 20, Rows: 8}, 64)
	output := []byte("\x1b]0;" + strings.Repeat("z", checkpointEvery))
	term.replay.Write(output)
	term.vt.Feed(output)
	term.vt.Prune(term.replay.Start()) // every retained byte is inside the OSC
	term.mu.Lock()
	term.recordExitLocked(7) // the reader is still open after this process exit
	term.mu.Unlock()

	server, page := net.Pipe()
	server.SetDeadline(time.Now().Add(3 * time.Second))
	page.SetDeadline(time.Now().Add(3 * time.Second))
	s := &Server{terms: map[string]*terminal{"id": term}}
	done := make(chan struct{})
	go func() { defer close(done); s.attach(server, Request{ID: "id"}) }()
	t.Cleanup(func() {
		page.Close()
		server.Close()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Error("fixture attach did not exit")
		}
	})
	var response Response
	if err := readJSON(page, &response); err != nil || !response.OK || response.Terminal.Alive {
		t.Fatalf("process exit state must stay visible: %+v, %v", response, err)
	}
	stream := &Stream{conn: page}
	page.SetReadDeadline(time.Now().Add(30 * time.Millisecond))
	if data, ev, err := stream.Next(); err == nil {
		t.Fatalf("POST_EXIT_READER_STILL_NEEDS_SAFE_CHECKPOINT: %q %+v", data, ev)
	} else if e, ok := err.(net.Error); !ok || !e.Timeout() {
		t.Fatal(err)
	}
	page.SetReadDeadline(time.Now().Add(3 * time.Second))
	term.mu.Lock()
	tail := []byte("z\x07TAIL\r\n")
	term.replay.Write(tail)
	term.vt.Feed(tail)
	term.vt.Prune(term.replay.Start())
	end := term.replay.End()
	term.notifyAllLocked()
	term.mu.Unlock()
	term.finishOutput(io.EOF)
	c := outputEndClient{stream: stream}
	c.event(t, "gap")
	snap := c.event(t, "snapshot")
	if !snap.OutputEndSupported || snap.Offset != int64(len(output)+2) || snap.End == nil || *snap.End != end {
		t.Fatalf("tail must start from its real post-exit checkpoint: %+v", snap)
	}
	if snap.Prefix > 0 {
		data, ev := c.next(t)
		if len(data) != snap.Prefix || ev != nil {
			t.Fatalf("prefix: %q %+v", data, ev)
		}
	}
	c.event(t, "exit")
	data, ev := c.next(t)
	if string(data) != "TAIL\r\n" || ev != nil {
		t.Fatalf("safe post-exit output: %q %+v", data, ev)
	}
	final := c.event(t, "output-end")
	if final.End == nil || *final.End != end {
		t.Fatalf("final offset: %+v", final)
	}
}
