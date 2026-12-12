package ptyd

import (
	"bytes"
	"encoding/json"
	"net"
	"sync"
	"testing"
	"time"
)

// A lagging client skips everything before the snapshot's safe replay point,
// not just everything before the ring's byte window. The skipped-byte count
// and the replayed tail must both use that same snapshot offset.
func TestGapDroppedCountsThroughReplayCheckpoint(t *testing.T) {
	term := &terminal{
		meta:    Info{Alive: true, Cols: 80, Rows: 24},
		replay:  newRing(checkpointEvery),
		vt:      newVT(),
		clients: make(map[*client]struct{}),
	}
	term.cond = sync.NewCond(&term.mu)
	output := bytes.Repeat([]byte("x"), checkpointEvery+100)
	for _, chunk := range [][]byte{output[:123], output[123:checkpointEvery], output[checkpointEvery:]} {
		term.replay.Write(chunk)
		term.vt.Feed(chunk)
		term.vt.Prune(term.replay.Start())
	}
	if term.replay.Start() != 100 || term.vt.ReplayPoint(term.replay.Start()).off != checkpointEvery {
		t.Fatalf("fixture: start=%d replay=%d", term.replay.Start(), term.vt.ReplayPoint(term.replay.Start()).off)
	}

	server, viewer := net.Pipe()
	deadline := time.Now().Add(5 * time.Second)
	server.SetDeadline(deadline)
	viewer.SetDeadline(deadline)
	c := &client{conn: server}
	term.clients[c] = struct{}{}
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

	readEvent := func() Event {
		t.Helper()
		kind, payload, err := ReadFrame(viewer)
		if err != nil {
			t.Fatalf("read event: %v", err)
		}
		if kind != FrameJSON {
			t.Fatalf("frame kind %c, want JSON", kind)
		}
		var ev Event
		if err := json.Unmarshal(payload, &ev); err != nil {
			t.Fatalf("decode event: %v", err)
		}
		return ev
	}
	gap := readEvent()
	if gap.Type != "gap" || gap.Dropped != checkpointEvery {
		t.Fatalf("gap = %+v, want dropped=%d (snapshot offset minus old cursor)", gap, checkpointEvery)
	}
	snap := readEvent()
	if snap.Type != "snapshot" || snap.Offset != checkpointEvery || snap.End == nil || *snap.End != int64(len(output)) {
		t.Fatalf("snapshot = %+v", snap)
	}
	var tail []byte
	for int64(len(tail)) < *snap.End-snap.Offset {
		kind, payload, err := ReadFrame(viewer)
		if err != nil || kind != FrameData {
			t.Fatalf("replay tail: kind=%c bytes=%d err=%v", kind, len(payload), err)
		}
		tail = append(tail, payload...)
	}
	if !bytes.Equal(tail, output[snap.Offset:]) {
		t.Fatalf("replay tail differs: got %d bytes, want %d", len(tail), len(output)-int(snap.Offset))
	}
}
