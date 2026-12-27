package ptyd

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"sync"
	"testing"
	"time"
)

// Exercise real attach framing without a PTY, shell, daemon process or model.
// All four terminals have output beyond 5000 lines; retained output is bounded
// by bytes, and resuming a viewer must send only bytes after its cursor.
func TestReplayBudgetAndResume(t *testing.T) {
	for _, tc := range []struct {
		name string
		line []byte
		n    int
	}{
		{"short-lines", []byte("y\r\n"), 10000},
		{"large-output", append(bytes.Repeat([]byte("x"), 78), '\r', '\n'), 60000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			output := bytes.Repeat(tc.line, tc.n)
			s := &Server{terms: make(map[string]*terminal)}
			var retained, cold, resumed, queued int
			for i := 0; i < 4; i++ {
				id := fmt.Sprint(i)
				term := &terminal{meta: Info{ID: id}, replay: newRing(ReplaySize), vt: newVT(), clients: make(map[*client]struct{})}
				term.cond = sync.NewCond(&term.mu)
				slow := &client{flow: true}
				term.clients[slow] = struct{}{}
				for p := output; len(p) > 0; {
					n := min(len(p), 32<<10)
					term.replay.Write(p[:n])
					term.vt.Feed(p[:n])
					term.vt.Prune(term.replay.Start())
					term.queueLocked(Event{Type: "title", Title: "fixture"})
					p = p[n:]
				}
				if got, want := term.replay.End()-term.replay.Start(), int64(min(len(output), ReplaySize)); got != want {
					t.Fatalf("retained %d bytes, want %d", got, want)
				}
				if len(slow.events) > maxEvents {
					t.Fatalf("slow client queued %d events", len(slow.events))
				}
				retained += int(term.replay.End() - term.replay.Start())
				queued += len(slow.events)
				delete(term.clients, slow)
				s.terms[id] = term
				cold += checkReplayAttach(t, s, Request{ID: id}, output, false)
				since := int64(len(output) - 12345)
				resumed += checkReplayAttach(t, s, Request{ID: id, Since: &since}, output, true)
				end := int64(len(output))
				checkReplayAttach(t, s, Request{ID: id, Since: &end}, output, true)
				if len(output) > ReplaySize {
					stale := int64(0)
					checkReplayAttach(t, s, Request{ID: id, Since: &stale}, output, false)
				}
			}
			t.Logf("terminals=4 input=%d bytes lines/terminal=%d retained=%d cold-replay=%d resumed-replay=%d queued-events=%d", 4*len(output), tc.n, retained, cold, resumed, queued)
		})
	}
}

func checkReplayAttach(t *testing.T, s *Server, req Request, output []byte, resume bool) int {
	t.Helper()
	server, viewer := net.Pipe()
	deadline := time.Now().Add(5 * time.Second)
	server.SetDeadline(deadline)
	viewer.SetDeadline(deadline)
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.attach(server, req)
	}()
	defer func() {
		viewer.Close()
		server.Close()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("attach did not exit after closing its fixture sockets")
		}
	}()
	var response Response
	if err := readJSON(viewer, &response); err != nil || !response.OK {
		t.Fatalf("attach response: %+v, %v", response, err)
	}
	var snapshot Event
	if err := readJSON(viewer, &snapshot); err != nil || snapshot.Type != "snapshot" || snapshot.Resume != resume || snapshot.End == nil || *snapshot.End != int64(len(output)) {
		t.Fatalf("snapshot: %+v, %v", snapshot, err)
	}
	if resume && snapshot.Offset != *req.Since {
		t.Fatalf("resumed from %d, want %d", snapshot.Offset, *req.Since)
	}
	if snapshot.Prefix > 0 {
		kind, p, err := ReadFrame(viewer)
		if err != nil || kind != FrameData || len(p) != snapshot.Prefix {
			t.Fatalf("mode prefix: kind %c bytes %d, %v", kind, len(p), err)
		}
	}
	var got []byte
	for int64(len(got)) < *snapshot.End-snapshot.Offset {
		kind, data, err := ReadFrame(viewer)
		if err != nil || kind != FrameData || len(data) > frameMax {
			t.Fatalf("replay: kind %c bytes %d, %v", kind, len(data), err)
		}
		got = append(got, data...)
	}
	if !bytes.Equal(got, output[snapshot.Offset:]) {
		t.Fatalf("replay differs from input tail: offset %d, received %d bytes", snapshot.Offset, len(got))
	}
	var exit Event
	if err := readJSON(viewer, &exit); err != nil || exit.Type != "exit" {
		t.Fatalf("replay end (extra/repeated bytes must not precede exit): %+v, %v", exit, err)
	}
	return len(got)
}

func TestFlowClientWindowBudget(t *testing.T) {
	server, viewer := net.Pipe()
	deadline := time.Now().Add(5 * time.Second)
	server.SetDeadline(deadline)
	viewer.SetDeadline(deadline)
	term := &terminal{replay: newRing(ReplaySize), vt: newVT()}
	term.cond = sync.NewCond(&term.mu)
	output := bytes.Repeat([]byte("x"), ReplaySize)
	term.replay.Write(output)
	c := &client{conn: server, flow: true}
	done := make(chan struct{})
	go func() {
		defer close(done)
		term.writeClient(c)
	}()
	defer func() {
		viewer.Close()
		term.mu.Lock()
		term.dropLocked(c)
		term.mu.Unlock()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("writer did not exit after closing its fixture sockets")
		}
	}()
	n := 0
	for n < flowHigh {
		kind, data, err := ReadFrame(viewer)
		if err != nil || kind != FrameData || len(data) > frameMax || !bytes.Equal(data, output[n:n+len(data)]) {
			t.Fatalf("output at %d: kind %c bytes %d, %v", n, kind, len(data), err)
		}
		n += len(data)
	}
	term.mu.Lock()
	blocked, unacked := c.blocked, c.unacked
	term.mu.Unlock()
	if !blocked || unacked != n || n >= flowHigh+frameMax {
		t.Fatalf("flow window: blocked=%v, unacked=%d sent=%d", blocked, unacked, n)
	}
	// Stay blocked just above flowLow, then resume at the low watermark.
	term.ack(c, n-flowLow-1)
	term.mu.Lock()
	blocked = c.blocked && c.unacked == flowLow+1
	term.mu.Unlock()
	if !blocked {
		t.Fatal("flow resumed above the low watermark")
	}
	term.ack(c, 1)
	kind, data, err := ReadFrame(viewer)
	if err != nil || kind != FrameData || !bytes.Equal(data, output[n:n+len(data)]) {
		t.Fatalf("resumed frame: kind %c bytes %d, %v", kind, len(data), err)
	}
	t.Logf("sent-without-ack=%d flowHigh=%d flowLow=%d resumed-frame=%d", n, flowHigh, flowLow, len(data))
}

func TestSubscriberQueueBudget(t *testing.T) {
	const subscribers = 4
	s := &Server{subs: make(map[chan Event]net.Conn)}
	var channels []chan Event
	for i := 0; i < subscribers; i++ {
		ch := make(chan Event, 256)
		s.subs[ch] = nil
		channels = append(channels, ch)
	}
	for i := 0; i < 1000; i++ {
		s.publish(Event{Type: "title", Title: "fixture"})
	}
	for _, ch := range channels {
		if len(ch) != cap(ch) {
			t.Fatalf("queued %d events, want %d", len(ch), cap(ch))
		}
	}
	// A lost command failure must close its full subscription, so the reader
	// sees the loss instead of silently retaining an out-of-date event feed.
	s.publish(Event{Type: "command_failed", Output: "fixture failure"})
	if len(s.subs) != 0 {
		t.Fatalf("%d full failure subscriptions remain", len(s.subs))
	}
	for _, ch := range channels {
		for i := 0; i < cap(ch); i++ {
			<-ch
		}
		if _, ok := <-ch; ok {
			t.Fatal("full failure subscription was not closed")
		}
	}
	t.Logf("subscribers=%d published=1000 queued/subscriber=256 overflow=closed-on-command-failure", subscribers)
}

func TestSubscriberFailureOverflowDisconnectsBlockedWriter(t *testing.T) {
	server, peer := net.Pipe()
	s := &Server{subs: make(map[chan Event]net.Conn)}
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.subscribe(server)
	}()
	t.Cleanup(func() {
		peer.Close()
		server.Close()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Error("subscription did not stop after its connection closed")
		}
	})
	if err := peer.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	var response Response
	if err := readJSON(peer, &response); err != nil || !response.OK {
		t.Fatalf("subscribe: %+v, %v", response, err)
	}
	s.publish(Event{Type: "title"})
	var first [1]byte
	if _, err := io.ReadFull(peer, first[:]); err != nil || first[0] != FrameJSON {
		t.Fatalf("event frame: %q, %v", first, err)
	}
	// Leave the writer in this frame and fill its queue with ordinary events.
	for range 1000 {
		s.publish(Event{Type: "title"})
	}
	s.publish(Event{Type: "command_failed"})
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("overflow left the subscription blocked on a write")
	}
	if _, err := peer.Read(first[:]); err != io.EOF {
		t.Fatalf("subscription peer read = %v, want EOF", err)
	}
}
