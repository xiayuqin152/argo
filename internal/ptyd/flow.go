package ptyd

import (
	"bufio"
	"encoding/json"
	"errors"
	"math/bits"
	"net"
	"sync"
	"syscall"
	"time"
)

// Output flow (see the protocol comment): every attached client reads the
// terminal's replay ring through its own cursor, so a slow client never
// builds a private backlog. A client that falls behind the ring gets a gap
// and a fresh snapshot.
const (
	frameMaxShift = 16
	frameMax      = 1 << frameMaxShift   // largest data frame
	frameDelay    = 8 * time.Millisecond // longest wait to merge output into a frame
	flowHigh      = 480 << 10            // unacknowledged bytes that stop output to a client
	flowLow       = 240 << 10            // ... and that resume it
	flowStall     = 5 * time.Second      // longest PTY read pause while every client is stopped
	maxEvents     = 64                   // queued events per client; resizes at one boundary collapse and a resize backlog resyncs the client instead of dropping a boundary
)

const outputBufferMinShift = 12 // pool payload sizes from 4 KiB to frameMax

var outputBufferPools [frameMaxShift - outputBufferMinShift + 1]sync.Pool

type queuedEvent struct {
	off int64 // sent once the client's output reached this offset
	ev  Event
}

// client is one attached stream. terminal.mu guards it unless noted.
type client struct {
	conn          net.Conn
	flow          bool
	pos           int64 // stream offset of the next byte to send
	unacked       int
	blocked       bool // over flowHigh until acknowledged below flowLow
	stalled       bool // stopped through a whole flowStall: no longer pauses the PTY
	since         time.Time
	events        []queuedEvent
	resync        bool // events were discarded; writeClient restarts from a snapshot
	awaitBoundary bool // no safe replay checkpoint yet; never emit a sequence suffix
	outputFailed  bool // this attachment cannot certify a complete replay
	gone          bool
	coalescing    bool
	notify        chan struct{}
	viewer        string
	viewerReady   bool
	focus         *focusGroup // fixed at attach
	focusSeq      uint64      // guarded by terminal.viewMu
}

func (c *client) ensureNotifyLocked() chan struct{} {
	if c.notify == nil {
		c.notify = make(chan struct{}, 1)
	}
	return c.notify
}

func (c *client) signalLocked() {
	if c.notify == nil {
		return
	}
	select {
	case c.notify <- struct{}{}:
	default:
	}
}

func (t *terminal) signalAllClientsLocked() {
	for c := range t.clients {
		c.signalLocked()
	}
}

func (t *terminal) ensureReaderNotifyLocked() chan struct{} {
	if t.readerNotify == nil {
		t.readerNotify = make(chan struct{}, 1)
	}
	return t.readerNotify
}

func (t *terminal) signalReaderLocked() {
	if !t.readerWaiting || t.readerNotify == nil {
		return
	}
	select {
	case t.readerNotify <- struct{}{}:
	default:
	}
}

func (t *terminal) notifyAllLocked() {
	t.signalAllClientsLocked()
	t.signalReaderLocked()
	if t.viewer != nil && t.cond != nil {
		t.cond.Broadcast()
	}
}

func (t *terminal) dropLocked(c *client) {
	if !c.gone {
		c.gone = true
		if c.conn != nil {
			c.conn.Close()
		}
	}
	c.signalLocked()
	t.mayStop.Store(true)
	t.signalReaderLocked()
	if t.viewer != nil && t.cond != nil {
		t.cond.Broadcast()
	}
}

// queueLocked gives every client ev once it has the output written so far.
func (t *terminal) queueLocked(ev Event) { t.queueAtLocked(t.replay.End(), ev) }

// queueAtLocked gives every client ev once it has the output up to off.
func (t *terminal) queueAtLocked(off int64, ev Event) {
	for c := range t.clients {
		c.queueLocked(off, ev)
		c.signalLocked()
	}
}

func (c *client) queueLocked(off int64, ev Event) {
	if ev.Type == "output-end" && c.outputFailed {
		return
	}
	if ev.Type == "output-error" {
		if c.outputFailed {
			return
		}
		c.outputFailed = true
		kept := c.events[:0]
		for _, q := range c.events {
			if q.ev.Type != "output-end" {
				kept = append(kept, q)
			}
		}
		c.events = kept
	}
	// Several resizes can land on the same output boundary (dragging a window
	// while the program is quiet). Only the last one describes how the bytes
	// after that boundary are interpreted, so it replaces the queued one
	// instead of growing the queue.
	if ev.Type == "resize" {
		for i := len(c.events) - 1; i >= 0 && c.events[i].off >= off; i-- {
			if c.events[i].off == off && c.events[i].ev.Type == "resize" {
				c.events[i].ev = ev
				return
			}
		}
	}
	if len(c.events) >= maxEvents {
		drop := -1
		for i, q := range c.events {
			if q.ev.Type == "title" || q.ev.Type == "block" {
				drop = i
				break
			}
		}
		if drop < 0 {
			if ev.Type != "resize" && ev.Type != "exit" && ev.Type != "output-end" && ev.Type != "output-error" && ev.Type != "agent-released" && ev.Type != "agent-attached" {
				return // a title or block yields to the backlog
			}
			// A resize boundary decides how the raw bytes after it are
			// interpreted; dropping one would corrupt an alternate screen
			// during replay. Preserve process exit, agent attach/release and the
			// final output result, and restart this client from a snapshot: the
			// snapshot's Sizes carry every boundary recorded since the replay
			// point, including the incoming resize.
			c.resync = true
			kept := c.events[:0]
			for _, q := range c.events {
				if q.ev.Type == "exit" || q.ev.Type == "output-end" || q.ev.Type == "output-error" || q.ev.Type == "agent-released" || q.ev.Type == "agent-attached" {
					kept = append(kept, q)
				}
			}
			c.events = kept
			if ev.Type == "resize" {
				return
			}
		} else {
			c.events = append(c.events[:drop], c.events[drop+1:]...)
		}
	}
	c.events = append(c.events, queuedEvent{off, ev})
}

// pruneEventsLocked drops queued events superseded by a snapshot covering
// through snapEnd, collapsing titles up to snapEnd to at most the single
// latest while preserving lifecycle/control events and entries after snapEnd.
func (c *client) pruneEventsLocked(snapEnd int64) {
	if len(c.events) == 0 {
		return
	}
	lastTitle := -1
	for i, q := range c.events {
		if q.off <= snapEnd && q.ev.Type == "title" {
			lastTitle = i
		}
	}
	kept := c.events[:0]
	for i, q := range c.events {
		if q.off <= snapEnd {
			switch q.ev.Type {
			case "resize", "block", "viewer-request":
				continue
			case "title":
				if i != lastTitle {
					continue
				}
			}
		}
		kept = append(kept, q)
	}
	clear(c.events[len(kept):])
	c.events = kept
}

// snapshotLocked positions c at the oldest safe boundary still buffered and
// returns the snapshot event and the mode prefix to send before the replay.
func (t *terminal) snapshotLocked(c *client) (Event, []byte) {
	cp := t.vt.ReplayPoint(t.replay.Start())
	c.pos = cp.off
	c.awaitBoundary = cp.off == t.vt.pos && !t.vt.Safe()
	prefix := cp.modes.Restore()
	prefix = t.viewerReplayPrefixLocked(cp.off, prefix)
	g, sizes := t.vt.GeometryFrom(cp.off)
	end := t.replay.End()
	ev := Event{Type: "snapshot", StreamEpoch: t.streamEpoch, OutputEndSupported: true, Modes: t.vt.modes.Map(), Cols: g.Cols, Rows: g.Rows, Sizes: sizes, Offset: cp.off, End: &end, Prefix: len(prefix), Blocks: t.blocks.since(cp.off)}
	t.viewerSnapshotLocked(c, &ev)
	return ev, prefix
}

func (s *Server) attach(conn net.Conn, req Request) {
	if len(req.FocusGroup) > MaxFocusGroupLen {
		WriteJSON(conn, errResponse(errors.New("focus group too long")))
		return
	}
	t, err := s.lookup(req.ID)
	if err != nil {
		WriteJSON(conn, errResponse(err))
		return
	}
	c := &client{conn: conn, flow: req.Flow, notify: make(chan struct{}, 1)}
	t.mu.Lock()
	if t.closedClients {
		t.mu.Unlock()
		WriteJSON(conn, errResponse(errors.New("terminal not found")))
		return
	}
	var snap Event
	var prefix []byte
	epochOK := (req.SinceEpoch == "" && (!t.readopted || !req.Flow)) || req.SinceEpoch == t.streamEpoch
	if req.Since != nil && epochOK && *req.Since >= t.replay.Start() && *req.Since <= t.replay.End() {
		c.pos = *req.Since
		g, sizes := t.vt.GeometryFrom(c.pos)
		end := t.replay.End()
		snap = Event{Type: "snapshot", StreamEpoch: t.streamEpoch, OutputEndSupported: true, Modes: t.vt.modes.Map(), Cols: g.Cols, Rows: g.Rows, Sizes: sizes, Offset: c.pos, End: &end, Resume: true, Blocks: t.blocks.since(t.replay.Start())}
	} else {
		snap, prefix = t.snapshotLocked(c)
	}
	t.viewerSnapshotLocked(c, &snap)
	if !c.awaitBoundary {
		c.unacked = len(prefix)
	} else {
		// A fallback point without a real checkpoint must not become a
		// resumable cursor. Withhold the snapshot and its mode prefix.
		prefix = nil
	}
	if !t.meta.Alive {
		c.queueLocked(t.replay.End(), Event{Type: "exit", Code: t.meta.ExitCode})
		if t.outputDone {
			c.queueLocked(t.replay.End(), t.outputEndEventLocked())
		}
	}
	if t.outputError != "" {
		c.queueLocked(t.replay.End(), Event{Type: "output-error", Reason: t.outputError})
	}
	c.focus = t.focusGroupLocked(req.FocusGroup)
	t.clients[c] = struct{}{}
	needPauseSync := false
	if c.flow {
		t.mayStop.Store(true)
		if t.readerWaiting {
			t.signalReaderLocked()
		}
		needPauseSync = t.outputPaused.Load()
	}
	info := t.infoLocked()
	_, displaySupported := t.sess.(displaySession)
	// A view that cannot resume replays the raw output buffer; a full-screen
	// program that updates cells in place (vim, htop) has lost its first paint
	// by then. Ask it to repaint once the client is registered: its output
	// lands after the snapshot's end, so it follows the replay. A passive
	// view of someone else's terminal must not signal its foreground job.
	repaint := !info.External && !c.awaitBoundary && c.flow && !snap.Resume && t.vt.modes&altModes != 0 && info.Alive
	t.mu.Unlock()
	if sess, ok := t.sess.(*hcSession); ok && info.Alive {
		sess.signalReadRetry()
	}
	if needPauseSync {
		t.syncOutputPaused()
	}
	if repaint && !t.trust.active() {
		if pgrp := t.foregroundGroup(); pgrp > 0 {
			syscall.Kill(-pgrp, syscall.SIGWINCH)
		}
	}
	defer t.detach(c)
	if err := WriteJSON(conn, Response{OK: true, Terminal: &info, DisplaySupported: info.Alive && displaySupported}); err != nil {
		return
	}
	if !c.awaitBoundary {
		if err := WriteJSON(conn, snap); err != nil {
			return
		}
	}
	if len(prefix) > 0 {
		if err := WriteFrame(conn, FrameData, prefix); err != nil {
			return
		}
	}
	go t.readClient(c)
	t.writeClient(c)
}

// parseFastAck decodes canonical `{"type":"ack","n":<digits>}` frames without
// allocating or invoking reflection JSON unmarshaling. Non-matching payloads
// return ok=false so the caller falls back to json.Unmarshal.
func parseFastAck(payload []byte) (int, bool) {
	const prefix = `{"type":"ack","n":`
	if len(payload) <= len(prefix)+1 || payload[len(payload)-1] != '}' {
		return 0, false
	}
	for i := 0; i < len(prefix); i++ {
		if payload[i] != prefix[i] {
			return 0, false
		}
	}
	digits := payload[len(prefix) : len(payload)-1]
	if len(digits) == 0 || len(digits) > 9 {
		return 0, false
	}
	n := 0
	for _, b := range digits {
		if b < '0' || b > '9' {
			return 0, false
		}
		n = n*10 + int(b-'0')
	}
	return n, true
}

// readClient takes input and control events until the client goes away.
func (t *terminal) readClient(c *client) {
	defer t.detach(c)
	br := bufio.NewReaderSize(c.conn, 4<<10)
	scratch := make([]byte, 4<<10)
	nextUser := true
	for {
		kind, payload, err := ReadFrameInto(br, scratch)
		if err != nil {
			return
		}
		switch kind {
		case FrameData:
			if len(payload) == 0 {
				nextUser = true // Consume the origin without reporting a keystroke.
				continue
			}
			// Copy out of scratch before enqueueing for asynchronous inputLoop writes.
			data := make([]byte, len(payload))
			copy(data, payload)
			t.enqueueInput(data, nextUser)
			nextUser = true
		case FrameJSON:
			if n, ok := parseFastAck(payload); ok {
				t.ack(c, n)
				continue
			}
			var ev Event
			if json.Unmarshal(payload, &ev) != nil {
				continue
			}
			switch ev.Type {
			case "input-origin":
				nextUser = ev.User == nil || *ev.User
			case "resize", "display":
				t.updateView(c, &ev)
			case "viewer-ready":
				t.readyViewer(c, ev.Viewer)
			case "ack":
				t.ack(c, ev.N)
			}
		}
	}
}

func (t *terminal) ack(c *client, n int) {
	if n <= 0 {
		return
	}
	t.mu.Lock()
	wasBlocked := c.blocked
	wasStalled := c.stalled
	c.unacked = max(0, c.unacked-n)
	c.stalled = false
	if c.blocked && c.unacked <= flowLow {
		c.blocked = false
	}
	unblocked := wasBlocked && !c.blocked
	if unblocked {
		c.signalLocked()
	}
	if t.readerWaiting && (unblocked || wasStalled) {
		t.signalReaderLocked()
	}
	if wasStalled {
		t.mayStop.Store(true)
	}
	needPauseSync := wasBlocked || wasStalled || t.outputPaused.Load()
	t.mu.Unlock()
	if needPauseSync {
		t.syncOutputPaused()
	}
}

// writeClientData copies the selected replay bytes with the replay read lock
// held. The buffer belongs to this write until the connection returns, so a
// blocked write holds neither lock and an idle attachment keeps no buffer.
func (t *terminal) writeClientData(conn net.Conn, off int64, n int) error {
	class := bits.Len(uint((n - 1) >> outputBufferMinShift))
	pool := &outputBufferPools[class]
	buf, _ := pool.Get().(*[]byte)
	if buf == nil {
		buf = new([]byte)
		*buf = make([]byte, frameHeaderSize+(1<<(outputBufferMinShift+class)))
	}
	n = t.replay.readIntoLocked((*buf)[frameHeaderSize:frameHeaderSize+n], off)
	t.replay.RUnlock()
	var err error
	if n > 0 {
		err = writePrependFrame(conn, FrameData, *buf, n)
	}
	pool.Put(buf)
	return err
}

// writeClient sends c its output and events until it goes away.
func (t *terminal) writeClient(c *client) {
	var coalesceTimer *time.Timer
	var lastSent time.Time
	defer func() {
		if coalesceTimer != nil {
			coalesceTimer.Stop()
		}
	}()
	for {
		var events []Event
		var prefix []byte
		var readOff int64
		dataLen := 0
		needPauseSync := false
		t.mu.Lock()
		notify := c.ensureNotifyLocked()
		for {
			if c.gone {
				t.mu.Unlock()
				return
			}
			// close can wake us before the last Read returns. Give the
			// reader and any pending ACK until closeGrace to drain.
			closed := t.closedClients && (t.readDone == nil || t.outputDone || t.outputError != "")
			if c.awaitBoundary {
				cp := t.vt.ReplayPoint(t.replay.Start())
				switch {
				case cp.off != t.vt.pos || t.vt.Safe():
					// A real checkpoint exists even if the current chunk later
					// enters another sequence. Publish all complete output now.
					c.resync = true
					c.awaitBoundary = false
				case closed || t.outputError != "" || (t.outputDone && !t.meta.Alive):
					// There is no safe replay suffix to publish. Drop only this
					// interval, and explicitly fail this attachment instead of
					// certifying unread bytes as a complete (blank) history.
					c.pos = t.replay.End()
					c.awaitBoundary = false
					c.resync = false
					c.queueLocked(c.pos, Event{Type: "output-error", Reason: "history-unavailable"})
				default:
					// Exit alone is not final: a trailing PTY write may still
					// complete the sequence and provide a real checkpoint.
					select {
					case <-notify:
					default:
					}
					t.mu.Unlock()
					<-notify
					t.mu.Lock()
					continue
				}
			}
			canSend := !c.blocked
			if canSend && (c.resync || c.pos < t.replay.Start()) {
				old := c.pos
				var snap Event
				snap, prefix = t.snapshotLocked(c)
				if c.awaitBoundary {
					// snapshotLocked found only a fallback. Keep the old cursor and
					// resync state so no synthetic snapshot, prefix or ACK reset escapes.
					c.pos = old
					c.resync = true
					prefix = nil
					events = nil
					continue
				}
				c.resync = false
				c.pruneEventsLocked(*snap.End)
				// The snapshot restarts at the oldest safe replay boundary.
				// Bytes the client already had are replayed, not dropped;
				// everything between its cursor and that boundary is skipped.
				dropped := max(0, c.pos-old)
				events = append(events, Event{Type: "gap", Dropped: dropped}, snap)
				c.unacked, c.blocked, c.since = len(prefix), false, time.Time{}
				if c.flow {
					t.mayStop.Store(true)
					if t.outputPaused.Load() {
						needPauseSync = true
					}
					if t.readerWaiting {
						t.signalReaderLocked()
					}
				}
				break
			}
			if len(c.events) > 0 && c.events[0].off <= c.pos {
				i := 0
				for i < len(c.events) && c.events[i].off <= c.pos {
					events = append(events, c.events[i].ev)
					i++
				}
				n := copy(c.events, c.events[i:])
				clear(c.events[n:])
				c.events = c.events[:n]
			}
			if len(events) > 0 {
				break
			}
			if closed && c.pos >= t.replay.End() {
				t.mu.Unlock()
				return // removed, and nothing left this client can take
			}
			if avail := t.replay.End() - c.pos; canSend && avail > 0 {
				now := time.Now()
				// Leading-edge immediate send for snappy interactive echo (0ms delay
				// when idle >= frameDelay); trailing-edge coalesce only when small
				// chunks follow within frameDelay of the previous send.
				if avail < frameMax && len(c.events) == 0 && !t.closedClients && !t.outputDone && !lastSent.IsZero() {
					if wait := frameDelay - now.Sub(lastSent); wait > 0 {
						select {
						case <-notify:
						default:
						}
						c.coalescing = true
						t.mu.Unlock()
						if coalesceTimer == nil {
							coalesceTimer = time.NewTimer(wait)
						} else {
							if !coalesceTimer.Stop() {
								select {
								case <-coalesceTimer.C:
								default:
								}
							}
							coalesceTimer.Reset(wait)
						}
						select {
						case <-coalesceTimer.C:
						case <-notify:
							if !coalesceTimer.Stop() {
								select {
								case <-coalesceTimer.C:
								default:
								}
							}
						}
						t.mu.Lock()
						c.coalescing = false
						continue
					}
				}
				limit := int64(frameMax)
				if len(c.events) > 0 {
					limit = min(limit, c.events[0].off-c.pos) // an event goes out where it happened
				}
				want := int(min(limit, avail))
				if want > 0 {
					readOff = c.pos
					dataLen = want
					c.pos += int64(want)
					t.replay.RLock()
				}
				if c.pos < t.replay.End() {
					lastSent = time.Time{} // remaining backlog is already due immediately
				} else {
					lastSent = now
				}
				if c.flow {
					wasBlocked := c.blocked
					c.unacked += dataLen
					c.blocked = c.unacked >= flowHigh
					if c.blocked && !wasBlocked {
						t.mayStop.Store(true)
					}
					if c.blocked != wasBlocked || t.outputPaused.Load() {
						needPauseSync = true
					}
					if t.readerWaiting {
						t.signalReaderLocked() // it may be waiting for this client to catch up
					}
				}
				break
			}
			select {
			case <-notify:
			default:
			}
			t.mu.Unlock()
			<-notify
			t.mu.Lock()
		}
		t.mu.Unlock()
		var err error
		if dataLen > 0 {
			err = t.writeClientData(c.conn, readOff, dataLen)
		} else {
			for i := range events {
				err = WriteJSON(c.conn, &events[i])
				if err != nil {
					break
				}
			}
			if err == nil && len(prefix) > 0 {
				err = WriteFrame(c.conn, FrameData, prefix)
			}
		}
		if needPauseSync {
			t.syncOutputPaused()
		}
		if err != nil {
			return
		}
	}
}

// syncOutputPaused synchronizes the backend PTY's output pause state with
// allStoppedLocked() outside t.mu, serialized by t.pauseMu so an earlier pause
// never overtakes a later resume. Lock order: t.pauseMu -> t.mu.
func (t *terminal) syncOutputPaused() {
	t.pauseMu.Lock()
	defer t.pauseMu.Unlock()
	t.mu.Lock()
	want := t.allStoppedLocked()
	if want == t.outputPaused.Load() {
		t.mu.Unlock()
		return
	}
	t.outputPaused.Store(want)
	sess := t.session()
	t.mu.Unlock()
	if want {
		t.pauseGen++
		gen := t.pauseGen
		if t.pauseTimer != nil {
			t.pauseTimer.Stop()
		}
		t.pauseTimer = time.AfterFunc(flowStall, func() {
			t.stallPausedClients(gen)
		})
	} else if t.pauseTimer != nil {
		t.pauseTimer.Stop()
		t.pauseTimer = nil
	}
	if sess != nil {
		sess.SetOutputPaused(want)
	}
}

// stallPausedClients bounds any TCOOFF output pause to flowStall even when
// readLoop is already blocked inside sess.Read waiting for new PTY output and
// never loops back to waitReaders.
func (t *terminal) stallPausedClients(gen uint64) {
	t.pauseMu.Lock()
	defer t.pauseMu.Unlock()
	if !t.outputPaused.Load() || t.pauseGen != gen {
		return
	}
	t.mu.Lock()
	sess := t.session()
	if t.allStoppedLocked() {
		for c := range t.clients {
			if c.flow && !c.gone {
				c.stalled = true
			}
		}
		t.signalReaderLocked()
	}
	t.outputPaused.Store(false)
	t.mu.Unlock()
	if t.pauseTimer != nil {
		t.pauseTimer.Stop()
		t.pauseTimer = nil
	}
	if sess != nil {
		sess.SetOutputPaused(false)
	}
}

// waitReaders pauses reading the PTY while every attached client is
// stopped by flow control, for at most flowStall; the clients still stopped
// then no longer count until they acknowledge again.
func (t *terminal) waitReaders() {
	var deadline time.Time
	var stallTimer *time.Timer
	entered := false
	defer func() {
		if stallTimer != nil {
			stallTimer.Stop()
		}
		if entered || t.outputPaused.Load() {
			t.syncOutputPaused()
		}
	}()
	t.mu.Lock()
	for t.allStoppedLocked() {
		entered = true
		now := time.Now()
		if deadline.IsZero() {
			t.mu.Unlock()
			t.syncOutputPaused()
			t.mu.Lock()
			if !t.allStoppedLocked() {
				break
			}
			now = time.Now()
			deadline = now.Add(flowStall)
			stallTimer = time.NewTimer(flowStall)
		}
		if !now.Before(deadline) {
			for c := range t.clients {
				if c.flow && !c.gone {
					c.stalled = true
				}
			}
			break
		}
		readerNotify := t.ensureReaderNotifyLocked()
		select {
		case <-readerNotify:
		default:
		}
		t.readerWaiting = true
		t.mu.Unlock()
		select {
		case <-readerNotify:
		case <-stallTimer.C:
		}
		t.mu.Lock()
		t.readerWaiting = false
	}
	t.mu.Unlock()
}

// allStoppedLocked: at least one client uses flow control, and every such
// client is stopped: waiting for acknowledgements, or half a replay buffer
// behind (it reads more slowly than the program writes). Clients without
// flow control (older peers) and stalled ones do not hold the PTY: they
// get gaps instead.
func (t *terminal) allStoppedLocked() bool {
	if t.closedClients || t.closing.Load() || t.hangingUp.Load() || t.outputDone || t.outputError != "" {
		return false
	}
	stopped := false
	for c := range t.clients {
		if !c.flow || c.gone || c.stalled {
			continue
		}
		if !c.blocked && t.replay.End()-c.pos < int64(ReplaySize/2) {
			return false
		}
		stopped = true
	}
	return stopped
}
