package ptyd

import (
	"encoding/json"
	"net"
	"strings"
	"sync"
	"testing"
)

// eventBacklogTerminal is a terminal with one attached client and one byte of
// replay, enough to queue events through the same path the PTY reader uses.
func eventBacklogTerminal() (*terminal, *client) {
	t := &terminal{replay: newRing(ReplaySize), vt: newVT(), clients: map[*client]struct{}{}}
	t.cond = sync.NewCond(&t.mu)
	c := &client{flow: true}
	t.clients[c] = struct{}{}
	t.replay.Write([]byte("x"))
	t.vt.Feed([]byte("x"))
	return t, c
}

// resizeBacklog queues one resize at a fresh output boundary per call, the way
// a slow client sees a dragged window while a TUI repaints on every resize.
func resizeBacklog(term *terminal, n int) {
	for i := 0; i < n; i++ {
		term.replay.Write([]byte("x"))
		term.vt.Feed([]byte("x"))
		term.vt.Resize(100+i, 24)
		term.queueLocked(Event{Type: "resize", Cols: 100 + i, Rows: 24})
	}
}

// A jittering window can send thousands of resizes while the program writes
// nothing: all of them land on one output boundary, and only the last one
// describes how the following bytes are interpreted.
func TestResizeEventsAtOneBoundaryStayOne(t *testing.T) {
	t.Parallel()
	term, c := eventBacklogTerminal()
	for i := 0; i < 4096; i++ {
		term.queueAtLocked(1, Event{Type: "resize", Cols: 80 + i%2, Rows: 24})
	}
	if len(c.events) > maxEvents {
		t.Fatalf("resize queue grew past maxEvents: %d > %d", len(c.events), maxEvents)
	}
	if len(c.events) != 1 {
		t.Fatalf("resize history at one boundary: %d events, want 1", len(c.events))
	}
	if c.resync {
		t.Fatalf("resizes at one boundary must collapse, not resync the client")
	}
	if q := c.events[0]; q.off != 1 || q.ev.Cols != 81 || q.ev.Rows != 24 {
		t.Fatalf("coalesced resize: %+v, want the latest geometry at offset 1", q)
	}
}

// Resizes at distinct boundaries cannot be merged, but the queue keeps its
// hard limit and no boundary is lost: the client is marked to restart from a
// snapshot, whose Sizes carry every boundary vt recorded for the replay.
func TestResizeBacklogResyncKeepsBoundaries(t *testing.T) {
	t.Parallel()
	term, c := eventBacklogTerminal()
	resizeBacklog(term, 4096)
	if len(c.events) > maxEvents {
		t.Fatalf("resize queue grew past maxEvents: %d > %d", len(c.events), maxEvents)
	}
	if !c.resync {
		t.Fatalf("a full resize backlog did not resync the client")
	}
	if got, want := len(term.vt.sizes), 1+4096; got != want {
		t.Fatalf("geometry boundaries: %d, want %d (none may be dropped)", got, want)
	}
	last := term.vt.sizes[len(term.vt.sizes)-1]
	if last.Offset != 1+4096 || last.Cols != 100+4095 {
		t.Fatalf("newest boundary lost: %+v", last)
	}
}

// The client learns a terminal ended from the exit event alone; a full resize
// backlog must neither evict it nor lose a resize boundary.
func TestExitSurvivesFullResizeBacklog(t *testing.T) {
	t.Parallel()
	term, c := eventBacklogTerminal()
	resizeBacklog(term, maxEvents)
	if len(c.events) != maxEvents {
		t.Fatalf("backlog: %d events, want %d", len(c.events), maxEvents)
	}
	term.queueLocked(Event{Type: "exit", Code: new(int)})
	if len(c.events) != 1 || c.events[0].ev.Type != "exit" || c.events[0].off != term.replay.End() {
		t.Fatalf("exit lost with a full resize backlog: %+v", c.events)
	}
	if !c.resync {
		t.Fatalf("exit with a full resize backlog did not resync the client")
	}
	if got, want := len(term.vt.sizes), 1+maxEvents; got != want {
		t.Fatalf("geometry boundaries: %d, want %d (none may be dropped)", got, want)
	}
}

// A client that resyncs from a full resize backlog receives gap + snapshot
// carrying every boundary, replays the stream from the snapshot point, keeps
// its position for later output, and still gets the exit event.
func TestResyncSnapshotCarriesResizeBoundaries(t *testing.T) {
	t.Parallel()
	term, c := eventBacklogTerminal()
	srvConn, cliConn := net.Pipe()
	term.mu.Lock()
	c.conn = srvConn
	c.flow = false
	resizeBacklog(term, maxEvents)
	term.replay.Write([]byte("x"))
	term.vt.Feed([]byte("x"))
	term.vt.Resize(500, 60)
	term.queueLocked(Event{Type: "resize", Cols: 500, Rows: 60})
	if !c.resync || len(c.events) != 0 {
		term.mu.Unlock()
		t.Fatalf("full backlog: resync=%v events=%+v, want resync with no queued events", c.resync, c.events)
	}
	wantSizes := append([]Geometry(nil), term.vt.sizes[1:]...)
	end := term.replay.End()
	term.mu.Unlock()

	done := make(chan struct{})
	go func() {
		term.writeClient(c)
		close(done)
	}()
	defer func() {
		cliConn.Close()
		term.mu.Lock()
		term.dropLocked(c)
		term.mu.Unlock()
		<-done
	}()

	readJSON := func() Event {
		t.Helper()
		kind, payload, err := ReadFrame(cliConn)
		if err != nil {
			t.Fatalf("read event: %v", err)
		}
		if kind != FrameJSON {
			t.Fatalf("frame kind %c, want JSON event", kind)
		}
		var ev Event
		if err := json.Unmarshal(payload, &ev); err != nil {
			t.Fatalf("decode event: %v", err)
		}
		return ev
	}

	gap := readJSON()
	if gap.Type != "gap" || gap.Dropped != 0 {
		t.Fatalf("first event: %+v, want gap with nothing skipped", gap)
	}
	snap := readJSON()
	if snap.Type != "snapshot" || snap.Offset != 0 || snap.End == nil || *snap.End != end {
		t.Fatalf("snapshot: %+v, want offset 0 end %d", snap, end)
	}
	if len(snap.Sizes) != len(wantSizes) {
		t.Fatalf("snapshot sizes: %d, want %d (every boundary)", len(snap.Sizes), len(wantSizes))
	}
	for i := range wantSizes {
		if snap.Sizes[i] != wantSizes[i] {
			t.Fatalf("snapshot size %d: %+v, want %+v", i, snap.Sizes[i], wantSizes[i])
		}
	}

	var data []byte
	for int64(len(data)) < end {
		kind, payload, err := ReadFrame(cliConn)
		if err != nil {
			t.Fatalf("read replay: %v", err)
		}
		if kind != FrameData {
			t.Fatalf("replay frame kind %c, want data", kind)
		}
		data = append(data, payload...)
	}
	if string(data) != strings.Repeat("x", int(end)) {
		t.Fatalf("replay: %d bytes, want the stream from offset 0", len(data))
	}

	// Output after the resync continues at the stream position the replay
	// reached; the snapshot did not restart it twice.
	term.mu.Lock()
	term.replay.Write([]byte("z"))
	term.vt.Feed([]byte("z"))
	term.notifyAllLocked()
	term.mu.Unlock()
	kind, payload, err := ReadFrame(cliConn)
	if err != nil || kind != FrameData || string(payload) != "z" {
		t.Fatalf("live output after resync: kind %c payload %q err %v, want %q", kind, payload, err, "z")
	}

	term.mu.Lock()
	term.queueLocked(Event{Type: "exit", Code: new(int)})
	term.mu.Unlock()
	if ev := readJSON(); ev.Type != "exit" || ev.Code == nil {
		t.Fatalf("exit event: %+v", ev)
	}
}

// vt keeps one geometry per output boundary, so a quiet program with a
// jittering window cannot grow the replay geometry without bound.
func TestVTResizeHistoryStaysOneAtOneBoundary(t *testing.T) {
	t.Parallel()
	v := newVT()
	v.Feed([]byte("abc"))
	for i := 0; i < 4096; i++ {
		v.Resize(80+i%2, 24)
	}
	if len(v.sizes) != 2 {
		t.Fatalf("sizes at one boundary: %d, want 2 (initial and latest)", len(v.sizes))
	}
	last := v.sizes[len(v.sizes)-1]
	if last.Offset != 3 || last.Cols != 81 || last.Rows != 24 {
		t.Fatalf("coalesced geometry: %+v, want the latest at offset 3", last)
	}
}

// A replay taken after collapsed resizes must carry the latest size at each
// boundary and the boundaries recorded after it.
func TestReplayGeometryAfterResizeCollapse(t *testing.T) {
	t.Parallel()
	v := newVT()
	v.Feed([]byte("abc"))
	for i := 0; i < 4096; i++ {
		v.Resize(100+i, 30+i%2)
	}
	v.Feed([]byte("def"))
	v.Resize(200, 50)
	g, sizes := v.GeometryFrom(0)
	if g.Cols != 80 || g.Rows != 24 {
		t.Fatalf("initial geometry: %+v", g)
	}
	if len(sizes) != 2 {
		t.Fatalf("geometry boundaries after collapse: %+v", sizes)
	}
	if sizes[0] != (Geometry{Offset: 3, Cols: 100 + 4095, Rows: 31}) {
		t.Fatalf("collapsed boundary: %+v", sizes[0])
	}
	if sizes[1] != (Geometry{Offset: 6, Cols: 200, Rows: 50}) {
		t.Fatalf("boundary after output: %+v", sizes[1])
	}
	g, sizes = v.GeometryFrom(3)
	if g != (Geometry{Offset: 3, Cols: 100 + 4095, Rows: 31}) || len(sizes) != 1 || sizes[0].Offset != 6 {
		t.Fatalf("resume geometry: %+v %+v", g, sizes)
	}
}

func TestAgentReleasedSurvivesFullResizeBacklog(t *testing.T) {
	t.Parallel()
	// Incoming agent-released survives a full resize backlog and triggers resync.
	term, c := eventBacklogTerminal()
	resizeBacklog(term, maxEvents)
	pinned := false
	term.queueLocked(Event{Type: "agent-released", ID: "t1", Title: "sh", Pinned: &pinned, Command: []string{"/bin/sh", "-l"}})
	if len(c.events) != 1 || c.events[0].ev.Type != "agent-released" || c.events[0].ev.Title != "sh" {
		t.Fatalf("incoming agent-released lost on full backlog: %+v", c.events)
	}
	if !c.resync {
		t.Fatal("agent-released on full backlog did not mark resync")
	}

	// An already-queued agent-released also survives a subsequent resize resync.
	term2, c2 := eventBacklogTerminal()
	term2.queueLocked(Event{Type: "agent-released", ID: "t2", Title: "zsh", Pinned: &pinned})
	resizeBacklog(term2, maxEvents+2)
	found := false
	for _, q := range c2.events {
		if q.ev.Type == "agent-released" && q.ev.ID == "t2" {
			found = true
		}
	}
	if !found || !c2.resync {
		t.Fatalf("queued agent-released evicted during resize resync: resync=%v events=%+v", c2.resync, c2.events)
	}
}
