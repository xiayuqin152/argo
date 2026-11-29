package ptyd

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"runtime"
	"syscall"
	"testing"
	"time"
)

// Anonymous pipes and in-memory connections only. Both fixtures use the
// production readLoop, attach, writeClient and Stream.Next; no PTY or daemon.
func attachOutputResult(t *testing.T, term *terminal) (*Stream, Response) {
	t.Helper()
	server, page := net.Pipe()
	deadline := time.Now().Add(3 * time.Second)
	server.SetDeadline(deadline)
	page.SetDeadline(deadline)
	s := &Server{terms: map[string]*terminal{"id": term}}
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer server.Close()
		s.attach(server, Request{ID: "id", Flow: true})
	}()
	t.Cleanup(func() {
		page.Close()
		server.Close()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Error("review attach did not exit")
		}
	})
	var response Response
	if err := readJSON(page, &response); err != nil || !response.OK {
		t.Fatalf("review attach: %+v, %v", response, err)
	}
	return &Stream{conn: page}, response
}

func TestOutputFailureForcedClose(t *testing.T) {
	term := newTestTerminal(nil, Info{ID: "id", Alive: true, Cols: 20, Rows: 8}, ReplaySize)
	writer := runOutputEndReader(t, term)
	stream, _ := attachOutputResult(t, term)
	// Registration happened, but the outgoing snapshot is blocked until the
	// page consumes it. This is a deterministic slow-client remove schedule.
	term.mu.Lock()
	term.recordExitLocked(0)
	term.mu.Unlock()
	term.close() // the same forced-reader-close operation used by remove
	waitOutputEndReader(t, term)
	if _, err := writer.Stat(); err != nil {
		t.Fatal("fixture writer must still be open", err)
	}
	var transcript []Event
	for {
		_, ev, err := stream.Next()
		if err != nil {
			break
		}
		if ev != nil {
			transcript = append(transcript, *ev)
		}
	}
	encoded, _ := json.Marshal(transcript)
	t.Logf("writerStillOpen=true closedClients=true readDone=true transcript=%s", encoded)
	aborted := 0
	for _, ev := range transcript {
		if ev.Type == "output-end" {
			t.Fatalf("REVIEW_FORCED_CLOSE_MUST_NOT_SIGNAL_SUCCESS: end=%v", *ev.End)
		}
		if ev.Type == "output-error" && ev.Reason == "aborted" {
			aborted++
		}
	}
	if aborted != 1 || term.outputDone || term.outputError != "aborted" {
		t.Fatalf("forced close must fail once: errors=%d done=%v reason=%q", aborted, term.outputDone, term.outputError)
	}
}

func TestOutputFailureUnsafeEOF(t *testing.T) {
	term := newTestTerminal(nil, Info{ID: "id", Alive: true, Cols: 20, Rows: 8}, ReplaySize)
	writer := runOutputEndReader(t, term)
	unfinished := append([]byte("\x1b]0;"), bytes.Repeat([]byte("z"), ReplaySize)...)
	if _, err := writer.Write(unfinished); err != nil {
		t.Fatal(err)
	}
	writer.Close() // real EOF, unlike the abort counterexample above
	waitOutputEndReader(t, term)
	term.mu.Lock()
	cp := term.vt.ReplayPoint(term.replay.Start())
	unsafe := cp.off == term.vt.pos && !term.vt.Safe()
	term.recordExitLocked(0)
	term.mu.Unlock()
	if !unsafe {
		t.Fatal("fixture must have no safe replay checkpoint")
	}
	stream, _ := attachOutputResult(t, term)
	var transcript []Event
	hasExit := false
	for {
		data, ev, err := stream.Next()
		if err != nil {
			t.Fatal(err)
		}
		if len(data) != 0 || ev == nil {
			t.Fatal("unsafe suffix must not be sent as bytes")
		}
		transcript = append(transcript, *ev)
		if ev.Type == "snapshot" || ev.Type == "output-end" {
			t.Fatalf("unsafe suffix cannot be certified as replayed: %+v", ev)
		}
		if ev.Type == "exit" {
			hasExit = true
		}
		if ev.Type == "output-error" {
			if ev.Reason != "history-unavailable" || !hasExit {
				t.Fatalf("explicit unreplayable terminal result: %+v exit=%v", ev, hasExit)
			}
			break
		}
	}
	encoded, _ := json.Marshal(transcript)
	t.Logf("naturalEOF=true noSafeCheckpoint=true transcript=%s", encoded)
	term.mu.Lock()
	term.queueLocked(Event{Type: "title", Title: "after-error"})
	term.mu.Unlock()
	outputEndClient{stream: stream}.event(t, "title") // neither marker nor error duplicated
}

func TestOutputFailureReadError(t *testing.T) {
	term := newTestTerminal(nil, Info{ID: "id", Alive: true, Cols: 20, Rows: 8}, ReplaySize)
	c := attachOutputEndClient(t, term, true, nil)
	writer := runOutputEndReader(t, term)
	// Descriptor failure without terminal.close: not EOF, and Alive stays true.
	term.ptmx.Close()
	waitOutputEndReader(t, term)
	if _, err := writer.Stat(); err != nil {
		t.Fatal(err)
	}
	ev := c.event(t, "output-error")
	term.mu.Lock()
	if ev.Reason != "read-failed" || !term.meta.Alive || term.outputDone {
		t.Errorf("read failure changed process/completion semantics: %+v alive=%v done=%v", ev, term.meta.Alive, term.outputDone)
	}
	term.recordExitLocked(7)
	term.mu.Unlock()
	c.event(t, "exit")
	// Late attach reports the same failure after its valid replay, not success.
	late := attachOutputEndClient(t, term, true, nil)
	late.event(t, "exit")
	if late.event(t, "output-error").Reason != "read-failed" {
		t.Fatal("late attachment lost read failure")
	}
	term.finishOutput(io.EOF) // no later callback may upgrade failure to success
	term.mu.Lock()
	term.queueLocked(Event{Type: "title", Title: "after-error"})
	term.mu.Unlock()
	c.event(t, "title")
	late.event(t, "title")
}

func TestOutputFailureReadResults(t *testing.T) {
	for _, tc := range []struct {
		name   string
		err    error
		closed bool
		want   string
	}{
		{"EOF", io.EOF, false, ""},
		{"wrapped-EOF", &os.PathError{Op: "read", Path: "fixture", Err: io.EOF}, false, ""},
		{"closed-descriptor", os.ErrClosed, false, "read-failed"},
		{"other-error", errors.New("read failed"), false, "read-failed"},
		{"close-before-EOF", io.EOF, true, "aborted"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			term := newTestTerminal(nil, Info{Alive: false, Cols: 20, Rows: 8}, ReplaySize)
			c := &client{}
			term.clients[c] = struct{}{}
			term.closedClients = tc.closed
			term.finishOutput(tc.err)
			term.finishOutput(io.EOF)
			if term.outputError != tc.want || term.outputDone != (tc.want == "") || len(c.events) != 1 {
				t.Fatalf("result: done=%v error=%q events=%+v", term.outputDone, term.outputError, c.events)
			}
		})
	}
	// Linux PTY hangup is EIO; this is a data-only platform contract check.
	term := newTestTerminal(nil, Info{Alive: false, Cols: 20, Rows: 8}, ReplaySize)
	term.finishOutput(&os.PathError{Op: "read", Path: "fixture", Err: syscall.EIO})
	if term.outputDone != (runtime.GOOS == "linux") {
		t.Fatalf("EIO classification on %s: done=%v error=%q", runtime.GOOS, term.outputDone, term.outputError)
	}
}

func TestOutputFailureBacklog(t *testing.T) {
	term, c := eventBacklogTerminal()
	term.meta.Alive = true
	resizeBacklog(term, maxEvents)
	term.recordExitLocked(0)
	term.finishOutput(os.ErrClosed)
	if !c.resync || len(c.events) != 2 || c.events[0].ev.Type != "exit" || c.events[1].ev.Type != "output-error" {
		t.Fatalf("backlog lost failure: %+v", c.events)
	}
	// A per-client unsafe replay failure must replace an already queued EOF.
	other := &client{}
	other.queueLocked(10, Event{Type: "output-end"})
	other.queueLocked(10, Event{Type: "output-error", Reason: "history-unavailable"})
	other.queueLocked(10, Event{Type: "output-end"})
	other.queueLocked(10, Event{Type: "output-error", Reason: "history-unavailable"})
	if len(other.events) != 1 || other.events[0].ev.Type != "output-error" {
		t.Fatalf("terminal failure must stay final and unique: %+v", other.events)
	}
}
