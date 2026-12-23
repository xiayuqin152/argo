package ptyd

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"io"
	"math/rand"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"loom/internal/herdrcore"
	"loom/internal/procid"
	"loom/internal/testisolate"
)

// tap reads a stream in the background, keeping the events, the output
// since the latest snapshot (its tail) and the mode-restore prefixes.
type tap struct {
	s   *Stream
	ack bool

	mu        sync.Mutex
	events    []Event
	tail      []byte // output after the latest snapshot, at most tapKeep
	sinceSnap int64  // bytes after the latest snapshot
	total     int64
	maxFrame  int
	frames    int
	prefixes  [][]byte
	expect    int // prefix bytes still expected
	err       error
	done      chan struct{}
}

const tapKeep = 2 << 20

func newTap(s *Stream, ack bool) *tap {
	tp := &tap{s: s, ack: ack, done: make(chan struct{})}
	go tp.run()
	return tp
}

func (tp *tap) run() {
	defer close(tp.done)
	buf := make([]byte, frameMax)
	for {
		data, ev, err := tp.s.NextInto(buf)
		tp.mu.Lock()
		if err != nil {
			tp.err = err
			tp.mu.Unlock()
			return
		}
		if ev != nil {
			tp.events = append(tp.events, *ev)
			if ev.Type == "snapshot" {
				tp.tail, tp.sinceSnap, tp.expect = nil, 0, ev.Prefix
			}
			tp.mu.Unlock()
			continue
		}
		tp.frames++
		tp.maxFrame = max(tp.maxFrame, len(data))
		if tp.expect > 0 {
			if len(data) != tp.expect {
				tp.err = &RemoteError{Msg: "prefix frame of " + strconv.Itoa(len(data)) + " bytes, want " + strconv.Itoa(tp.expect)}
				tp.mu.Unlock()
				return
			}
			tp.prefixes = append(tp.prefixes, append([]byte(nil), data...))
			tp.expect = 0
		} else {
			tp.total += int64(len(data))
			tp.sinceSnap += int64(len(data))
			tp.tail = append(tp.tail, data...)
			if len(tp.tail) > tapKeep {
				n := copy(tp.tail, tp.tail[len(tp.tail)-tapKeep/2:])
				tp.tail = tp.tail[:n]
			}
		}
		tp.mu.Unlock()
		if tp.ack {
			if err := tp.s.Ack(len(data)); err != nil {
				return
			}
		}
	}
}

// wait polls until cond holds (under the tap's lock).
func (tp *tap) wait(t *testing.T, what string, timeout time.Duration, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(timeout); ; time.Sleep(10 * time.Millisecond) {
		tp.mu.Lock()
		ok, err := cond(), tp.err
		tp.mu.Unlock()
		if ok {
			return
		}
		if err != nil {
			t.Fatalf("%s: stream ended: %v", what, err)
		}
		if time.Now().After(deadline) {
			tp.mu.Lock()
			defer tp.mu.Unlock()
			t.Fatalf("%s: timed out; events %+v, tail %q", what, tp.events, clip(tp.tail))
		}
	}
}

func (tp *tap) count(kind string) int {
	n := 0
	for _, ev := range tp.events {
		if ev.Type == kind {
			n++
		}
	}
	return n
}

func (tp *tap) snapshot() Event {
	for i := len(tp.events) - 1; i >= 0; i-- {
		if tp.events[i].Type == "snapshot" {
			return tp.events[i]
		}
	}
	return Event{}
}

func clip(b []byte) string {
	if len(b) > 300 {
		return string(b[:150]) + "…" + string(b[len(b)-150:])
	}
	return string(b)
}

func rss(pid int) int {
	b, _ := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/status")
	for _, line := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(line, "VmRSS:"); ok {
			kb, _ := strconv.Atoi(strings.TrimSuffix(strings.TrimSpace(v), " kB"))
			return kb
		}
	}
	return 0
}

// A 50 MB flood: a fast client gets every byte without a gap; a slow one
// (with or without flow control) is not disconnected, gets a gap and
// catches up with the tail; a new attach shows the end of the output.
func TestFloodSlowClientsStayFastClientUnaffected(t *testing.T) {
	t.Parallel()
	c, daemon := startDaemon(t)
	cwd := shortTemp(t)
	const size = 50_000_000
	info, err := c.Create(CreateSpec{CWD: cwd, Command: []string{"/bin/sh", "-c", "stty -echo; read go; head -c " + strconv.Itoa(size) + " /dev/zero | tr '\\0' x; echo; echo FLOOD-DONE; sleep 60"}})
	if err != nil {
		t.Fatal(err)
	}
	attach := func(flow bool) *Stream {
		s, _, err := c.AttachWith(info.ID, AttachOptions{Flow: flow})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Close() })
		return s
	}
	fast := newTap(attach(true), true)
	slowFlow, slowRaw := attach(true), attach(false)
	time.Sleep(200 * time.Millisecond) // let the shell turn echo off
	start := time.Now()
	if err := c.Input(info.ID, []byte("go\n")); err != nil {
		t.Fatal(err)
	}
	done := func(tp *tap) func() bool {
		return func() bool { return bytes.Contains(tp.tail, []byte("FLOOD-DONE")) }
	}
	fast.wait(t, "fast client", 60*time.Second, done(fast))
	t.Logf("fast client: %d bytes in %v, %d frames, largest %d", fast.total, time.Since(start), fast.frames, fast.maxFrame)
	if n := fast.count("gap"); n != 0 || fast.total < size {
		t.Fatalf("fast client: %d gaps, %d bytes", n, fast.total)
	}
	if fast.maxFrame > frameMax {
		t.Fatalf("frame of %d bytes", fast.maxFrame)
	}
	if kb := rss(daemon.Process.Pid); kb == 0 || kb > 120<<10 {
		t.Fatalf("ptyd RSS %d kB after the flood", kb)
	}
	// The slow clients start reading only now.
	for name, tp := range map[string]*tap{"slow flow client": newTap(slowFlow, true), "slow client without flow": newTap(slowRaw, false)} {
		tp.wait(t, name, 20*time.Second, done(tp))
		if tp.count("gap") == 0 || tp.total >= size {
			t.Fatalf("%s: %d gaps, %d bytes", name, tp.count("gap"), tp.total)
		}
		if tp.err != nil {
			t.Fatalf("%s disconnected: %v", name, tp.err)
		}
	}
	// A reattach after the gap shows the screen: the tail from a safe point.
	again := newTap(attach(true), true)
	again.wait(t, "reattach", 10*time.Second, done(again))
	again.mu.Lock()
	defer again.mu.Unlock()
	snap := again.snapshot()
	if snap.Resume || snap.Offset <= size-int64(ReplaySize) || again.sinceSnap > int64(ReplaySize) {
		t.Fatalf("reattach snapshot %+v, %d bytes", snap, again.sinceSnap)
	}
	if !bytes.HasPrefix(again.tail, []byte("xxxx")) || !bytes.HasSuffix(bytes.TrimRight(again.tail, "\r\n"), []byte("FLOOD-DONE")) {
		t.Fatalf("reattach screen %q", clip(again.tail))
	}
}

// While the only client does not acknowledge, the PTY is not read (the
// program blocks), for at most flowStall; then reading resumes.
func TestUnacknowledgedClientPausesThePTYAtMostFlowStall(t *testing.T) {
	t.Parallel()
	c, _ := startDaemon(t)
	cwd := shortTemp(t)
	marker := filepath.Join(cwd, "done")
	// The first burst must fill the flow window and block the writer. Split
	// the remaining output into bounded bursts so herdr-core does not replace
	// a slow reader's backlog with a single screen redraw under -race.
	flood := "stty -echo; read go; i=0; while [ $i -lt 8 ]; do head -c " +
		strconv.Itoa(ReplaySize/4) + " /dev/zero | tr '\\0' y; i=$((i+1)); sleep 0.04; done; touch done; sleep 60"
	info, err := c.Create(CreateSpec{CWD: cwd, Command: []string{"/bin/sh", "-c", flood}})
	if err != nil {
		t.Fatal(err)
	}
	s, _, err := c.AttachWith(info.ID, AttachOptions{Flow: true})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	tp := newTap(s, false)
	tp.wait(t, "initial snapshot", 5*time.Second, func() bool { return tp.count("snapshot") > 0 })
	start := time.Now()
	if err := c.Input(info.ID, []byte("go\n")); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Second)
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("the program was not held back")
	}
	tp.mu.Lock()
	got := tp.total
	tp.mu.Unlock()
	if got > flowHigh+frameMax {
		t.Fatalf("%d bytes sent without acknowledgement", got)
	}
	for {
		if _, err := os.Stat(marker); err == nil {
			break
		}
		if time.Since(start) > 15*time.Second {
			t.Fatal("reading never resumed")
		}
		time.Sleep(50 * time.Millisecond)
	}
	if d := time.Since(start); d < flowStall-time.Second {
		t.Fatalf("resumed after %v", d)
	}
	// Wait until ptyd's replay window has actually advanced past the client's
	// cursor (the shell can finish writing to herdr-core and touch done while
	// ptyd is still draining the flood under -race). Acknowledging before the
	// ring wraps past n would resume normal flow without a gap and re-block on
	// the next flowHigh bytes because tp does not auto-ack.
	tp.mu.Lock()
	n := tp.total
	tp.mu.Unlock()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		obs, _, err := c.Attach(info.ID)
		if err != nil {
			t.Fatalf("observer attach: %v", err)
		}
		_, snapshot, err := obs.Next()
		obs.Close()
		if err != nil || snapshot == nil || snapshot.Type != "snapshot" || snapshot.End == nil {
			t.Fatalf("observer snapshot: %+v, %v", snapshot, err)
		}
		if snapshot.Offset > n {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("ptyd replay never wrapped past client cursor %d (offset=%d end=%d)", n, snapshot.Offset, *snapshot.End)
		}
	}
	// Acknowledging again: a gap and the tail, on the same connection.
	if err := s.Ack(int(n)); err != nil {
		t.Fatalf("ack: %v", err)
	}
	// Under heavy CPU load, the PTY reader may still be draining the final bytes
	// of the flood after the marker file appears, emitting a second gap
	// before the next 10 ms poll; requiring >= 1 gap matches TestFloodSlowClients.
	tp.wait(t, "gap after acknowledging", 5*time.Second, func() bool { return tp.count("gap") >= 1 })
}

// A finite burst slightly over flowHigh followed by idle stdin wait must not
// deadlock the PTY in TCOOFF when readLoop is already blocked in sess.Read
// before writeClient pauses output: the pause timer must stall the
// unacknowledged client and issue TCOON after flowStall.
func TestFiniteBurstThenIdleUnpausesAfterFlowStall(t *testing.T) {
	t.Parallel()
	c, _ := startDaemon(t)
	cwd := shortTemp(t)
	marker := filepath.Join(cwd, "done")
	burst := flowHigh + 16<<10
	info, err := c.Create(CreateSpec{
		CWD: cwd,
		Command: []string{
			"/bin/sh", "-c",
			"stty -echo; read go; head -c " + strconv.Itoa(burst) + " /dev/zero | tr '\\0' z; read line; echo GOT:$line; touch done; sleep 60",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	s, _, err := c.AttachWith(info.ID, AttachOptions{Flow: true})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	tp := newTap(s, false)
	time.Sleep(200 * time.Millisecond)

	start := time.Now()
	if err := c.Input(info.ID, []byte("go\n")); err != nil {
		t.Fatal(err)
	}
	// Wait until the unacknowledged client receives at least flowHigh bytes
	// and blocks, triggering syncOutputPaused() -> TCOOFF.
	tp.wait(t, "unacked burst reached flowHigh", 5*time.Second, func() bool {
		return tp.total >= int64(flowHigh)
	})
	// Allow readLoop to finish draining the finite burst and sit idle in
	// sess.Read while outputPaused is true (TCOOFF).
	time.Sleep(300 * time.Millisecond)
	tp.mu.Lock()
	got := tp.total
	tp.mu.Unlock()
	if got > int64(flowHigh+frameMax) {
		t.Fatalf("%d bytes sent without acknowledgement", got)
	}

	// Send stdin while the sole flow client stays open and unacknowledged.
	if err := c.Input(info.ID, []byte("hello\n")); err != nil {
		t.Fatal(err)
	}
	time.Sleep(500 * time.Millisecond)
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("program was not held back by TCOOFF before flowStall")
	}

	// After flowStall, output must unpause automatically (TCOON) so the program
	// processes "hello\n", writes GOT:hello, and creates the done marker without
	// closing the stalled client.
	deadline := start.Add(flowStall + 4*time.Second)
	for {
		if _, err := os.Stat(marker); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("PTY stayed deadlocked in TCOOFF for %v after finite burst + stdin", time.Since(start))
		}
		time.Sleep(50 * time.Millisecond)
	}
	if d := time.Since(start); d < flowStall-time.Second {
		t.Fatalf("resumed too early after %v (want >= %v)", d, flowStall-time.Second)
	}
	// Confirm the output written after TCOON reached ptyd's replay while the
	// stalled client remained attached and unacknowledged.
	obs, _, err := c.Attach(info.ID)
	if err != nil {
		t.Fatalf("observer attach: %v", err)
	}
	defer obs.Close()
	readUntil(t, obs, "GOT:hello")
}

type pauseRecordSession struct {
	pipeSession
	mu      sync.Mutex
	events  []bool
	onPause func(bool)
}

func (p *pauseRecordSession) SetOutputPaused(paused bool) {
	p.mu.Lock()
	p.events = append(p.events, paused)
	cb := p.onPause
	p.mu.Unlock()
	if cb != nil {
		cb(paused)
	}
}

func (p *pauseRecordSession) snapshot() []bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]bool(nil), p.events...)
}

func TestPauseTimerGenerationAndCleanup(t *testing.T) {
	t.Parallel()
	newFixture := func() (*terminal, *client, *pauseRecordSession) {
		sess := &pauseRecordSession{}
		c := &client{flow: true, blocked: true, unacked: flowHigh, notify: make(chan struct{}, 1)}
		term := &terminal{
			sess:    sess,
			replay:  newRing(ReplaySize),
			vt:      newVT(),
			clients: map[*client]struct{}{c: {}},
			meta:    Info{Alive: true},
		}
		term.cond = sync.NewCond(&term.mu)
		return term, c, sess
	}

	// 1. Pause -> stale gen ignored -> current gen stalls client and wakes reader.
	term, c, sess := newFixture()
	term.syncOutputPaused()
	term.pauseMu.Lock()
	gen1 := term.pauseGen
	timer1 := term.pauseTimer
	term.pauseMu.Unlock()
	if !term.outputPaused.Load() || gen1 != 1 || timer1 == nil {
		t.Fatalf("initial pause: paused=%v gen=%d timer=%v", term.outputPaused.Load(), gen1, timer1)
	}
	// Idempotent sync while already paused keeps the same generation.
	term.syncOutputPaused()
	term.pauseMu.Lock()
	if term.pauseGen != gen1 {
		t.Fatalf("idempotent sync bumped pauseGen to %d", term.pauseGen)
	}
	term.pauseMu.Unlock()

	// Ack unblocks client and clears pauseTimer.
	term.ack(c, flowHigh)
	term.pauseMu.Lock()
	if term.outputPaused.Load() || term.pauseTimer != nil {
		t.Fatalf("after ack: paused=%v timer=%v", term.outputPaused.Load(), term.pauseTimer)
	}
	term.pauseMu.Unlock()

	// Re-block and start generation 2; firing stale gen1 must be a no-op.
	term.mu.Lock()
	c.blocked = true
	c.unacked = flowHigh
	readerNotify := term.ensureReaderNotifyLocked()
	term.readerWaiting = true
	term.mu.Unlock()
	term.syncOutputPaused()
	term.pauseMu.Lock()
	gen2 := term.pauseGen
	term.pauseMu.Unlock()
	if gen2 != 2 {
		t.Fatalf("second pause gen=%d, want 2", gen2)
	}

	term.stallPausedClients(gen1)
	term.mu.Lock()
	stalledAfterOld := c.stalled
	term.mu.Unlock()
	if !term.outputPaused.Load() || stalledAfterOld {
		t.Fatalf("stale gen1 mutated active gen2: paused=%v stalled=%v", term.outputPaused.Load(), stalledAfterOld)
	}

	// Firing current gen2 stalls client, wakes waiting reader, clears timer, unpauses.
	term.stallPausedClients(gen2)
	term.mu.Lock()
	stalledAfterCur := c.stalled
	term.mu.Unlock()
	term.pauseMu.Lock()
	timerAfterCur := term.pauseTimer
	term.pauseMu.Unlock()
	if term.outputPaused.Load() || !stalledAfterCur || timerAfterCur != nil {
		t.Fatalf("after gen2 stall: paused=%v stalled=%v timer=%v", term.outputPaused.Load(), stalledAfterCur, timerAfterCur)
	}
	select {
	case <-readerNotify:
	default:
		t.Fatal("stallPausedClients did not wake waiting reader")
	}
	if got := sess.snapshot(); len(got) != 4 || !got[0] || got[1] || !got[2] || got[3] {
		t.Fatalf("SetOutputPaused sequence = %v, want [true false true false]", got)
	}

	// 2. Cleanup paths (detach, finishOutput, close) stop pauseTimer and prevent re-arming.
	for _, tc := range []struct {
		name    string
		cleanup func(term *terminal, c *client)
	}{
		{"detach", func(term *terminal, c *client) { term.detach(c) }},
		{"finishOutput", func(term *terminal, _ *client) { term.finishOutput(io.EOF) }},
		{"close", func(term *terminal, _ *client) { term.close() }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			term, c, sess := newFixture()
			term.syncOutputPaused()
			if !term.outputPaused.Load() {
				t.Fatal("expected outputPaused before cleanup")
			}
			tc.cleanup(term, c)
			term.pauseMu.Lock()
			timer := term.pauseTimer
			term.pauseMu.Unlock()
			if term.outputPaused.Load() || timer != nil {
				t.Fatalf("%s left pause active: paused=%v timer=%v", tc.name, term.outputPaused.Load(), timer)
			}
			// Subsequent sync must not re-arm the pause timer.
			term.syncOutputPaused()
			term.pauseMu.Lock()
			timer = term.pauseTimer
			term.pauseMu.Unlock()
			if term.outputPaused.Load() || timer != nil {
				t.Fatalf("%s allowed re-arming pause timer: paused=%v timer=%v", tc.name, term.outputPaused.Load(), timer)
			}
			if got := sess.snapshot(); len(got) != 2 || !got[0] || got[1] {
				t.Fatalf("%s SetOutputPaused sequence = %v, want [true false]", tc.name, got)
			}
		})
	}
}

func TestPauseTimerSyncOutputPausedLinearized(t *testing.T) {
	t.Parallel()

	t.Run("attach observes outputPaused stored under mu before SetOutputPaused completes", func(t *testing.T) {
		pauseEntered := make(chan struct{})
		releasePause := make(chan struct{})
		var pauseOnce sync.Once
		var pausedDuringCallback bool
		sess := &pauseRecordSession{}
		c1 := &client{flow: true, blocked: true, unacked: flowHigh, notify: make(chan struct{}, 1)}
		term := &terminal{
			sess:    sess,
			replay:  newRing(ReplaySize),
			vt:      newVT(),
			clients: map[*client]struct{}{c1: {}},
			meta:    Info{ID: "synthetic-term", Alive: true, Cols: 80, Rows: 24},
		}
		term.cond = sync.NewCond(&term.mu)
		defer term.close()
		sess.onPause = func(paused bool) {
			if paused {
				pauseOnce.Do(func() {
					term.mu.Lock()
					pausedDuringCallback = term.outputPaused.Load()
					term.mu.Unlock()
					close(pauseEntered)
					<-releasePause
				})
			}
		}

		syncDone := make(chan struct{})
		go func() {
			defer close(syncDone)
			term.syncOutputPaused()
		}()
		<-pauseEntered
		if !pausedDuringCallback {
			close(releasePause)
			t.Fatal("outputPaused was not true under term.mu when SetOutputPaused(true) ran")
		}

		s := &Server{terms: map[string]*terminal{"synthetic-term": term}}
		serverConn, viewerConn := net.Pipe()
		deadline := time.Now().Add(5 * time.Second)
		serverConn.SetDeadline(deadline)
		viewerConn.SetDeadline(deadline)
		attachDone := make(chan struct{})
		since := int64(0)
		go func() {
			defer close(attachDone)
			s.attach(serverConn, Request{ID: "synthetic-term", Flow: true, Since: &since})
		}()
		defer func() {
			viewerConn.Close()
			serverConn.Close()
			select {
			case <-attachDone:
			case <-time.After(5 * time.Second):
				t.Error("attach did not exit after closing fixture pipe")
			}
		}()

		// Wait until attach has added the new active flow client under term.mu
		// and observed outputPaused == true before blocking on pauseMu.
		for waitDeadline := time.Now().Add(2 * time.Second); ; time.Sleep(time.Millisecond) {
			term.mu.Lock()
			nClients := len(term.clients)
			term.mu.Unlock()
			if nClients == 2 {
				break
			}
			if time.Now().After(waitDeadline) {
				close(releasePause)
				t.Fatal("attach did not register second client under term.mu")
			}
		}

		close(releasePause)
		<-syncDone

		var resp Response
		if err := readJSON(viewerConn, &resp); err != nil || !resp.OK {
			t.Fatalf("attach response: %+v, %v", resp, err)
		}
		var snap Event
		if err := readJSON(viewerConn, &snap); err != nil || snap.Type != "snapshot" {
			t.Fatalf("attach snapshot: %+v, %v", snap, err)
		}

		term.pauseMu.Lock()
		timer := term.pauseTimer
		term.pauseMu.Unlock()
		if term.outputPaused.Load() || timer != nil {
			t.Fatalf("output remained paused after concurrent attach: paused=%v timer=%v", term.outputPaused.Load(), timer)
		}
		if got := sess.snapshot(); len(got) != 2 || !got[0] || got[1] {
			t.Fatalf("SetOutputPaused sequence = %v, want [true false]", got)
		}
	})

	t.Run("stallPausedClients stores false under mu before SetOutputPaused", func(t *testing.T) {
		sess := &pauseRecordSession{}
		c1 := &client{flow: true, blocked: true, unacked: flowHigh, notify: make(chan struct{}, 1)}
		term := &terminal{
			sess:    sess,
			replay:  newRing(ReplaySize),
			vt:      newVT(),
			clients: map[*client]struct{}{c1: {}},
			meta:    Info{ID: "synthetic-stall", Alive: true, Cols: 80, Rows: 24},
		}
		term.cond = sync.NewCond(&term.mu)
		defer term.close()

		term.syncOutputPaused()
		term.pauseMu.Lock()
		gen := term.pauseGen
		term.pauseMu.Unlock()

		pausedUnderMu := true
		sess.onPause = func(paused bool) {
			if !paused {
				term.mu.Lock()
				pausedUnderMu = term.outputPaused.Load()
				term.mu.Unlock()
			}
		}

		term.stallPausedClients(gen)
		if pausedUnderMu {
			t.Fatal("stallPausedClients left outputPaused true under term.mu when SetOutputPaused(false) ran")
		}
		term.mu.Lock()
		stalled := c1.stalled
		term.mu.Unlock()
		term.pauseMu.Lock()
		timer := term.pauseTimer
		term.pauseMu.Unlock()
		if !stalled || term.outputPaused.Load() || timer != nil {
			t.Fatalf("after stallPausedClients: stalled=%v paused=%v timer=%v", stalled, term.outputPaused.Load(), timer)
		}
		if got := sess.snapshot(); len(got) != 2 || !got[0] || got[1] {
			t.Fatalf("SetOutputPaused sequence = %v, want [true false]", got)
		}
	})

	t.Run("concurrent syncOutputPaused and attach never leave PTY paused", func(t *testing.T) {
		const iters = 200
		for i := 0; i < iters; i++ {
			sess := &pauseRecordSession{}
			c1 := &client{flow: true, blocked: true, unacked: flowHigh, notify: make(chan struct{}, 1)}
			term := &terminal{
				sess:    sess,
				replay:  newRing(ReplaySize),
				vt:      newVT(),
				clients: map[*client]struct{}{c1: {}},
				meta:    Info{ID: "synthetic-race", Alive: true, Cols: 80, Rows: 24},
			}
			term.cond = sync.NewCond(&term.mu)
			s := &Server{terms: map[string]*terminal{"synthetic-race": term}}

			serverConn, viewerConn := net.Pipe()
			deadline := time.Now().Add(5 * time.Second)
			serverConn.SetDeadline(deadline)
			viewerConn.SetDeadline(deadline)
			since := int64(0)

			start := make(chan struct{})
			syncDone := make(chan struct{})
			attachDone := make(chan struct{})
			go func() {
				defer close(syncDone)
				<-start
				term.syncOutputPaused()
			}()
			go func() {
				defer close(attachDone)
				<-start
				s.attach(serverConn, Request{ID: "synthetic-race", Flow: true, Since: &since})
			}()
			close(start)

			var resp Response
			if err := readJSON(viewerConn, &resp); err != nil || !resp.OK {
				term.close()
				viewerConn.Close()
				serverConn.Close()
				<-syncDone
				<-attachDone
				t.Fatalf("iter %d attach response: %+v, %v", i, resp, err)
			}
			var snap Event
			if err := readJSON(viewerConn, &snap); err != nil || snap.Type != "snapshot" {
				term.close()
				viewerConn.Close()
				serverConn.Close()
				<-syncDone
				<-attachDone
				t.Fatalf("iter %d attach snapshot: %+v, %v", i, snap, err)
			}
			<-syncDone

			term.pauseMu.Lock()
			timer := term.pauseTimer
			term.pauseMu.Unlock()
			paused := term.outputPaused.Load()
			events := sess.snapshot()

			term.close()
			viewerConn.Close()
			serverConn.Close()
			<-attachDone

			if paused || timer != nil || (len(events) > 0 && events[len(events)-1]) {
				t.Fatalf("iter %d left PTY paused after concurrent attach: paused=%v timer=%v events=%v", i, paused, timer, events)
			}
		}
	})
}

type hangupPauseSession struct {
	pauseRecordSession
	exitCh    chan struct{}
	closeOnce sync.Once
}

func (s *hangupPauseSession) Read([]byte) (int, error) {
	<-s.exitCh
	return 0, io.EOF
}

func (s *hangupPauseSession) Wait() int {
	<-s.exitCh
	return 0
}

func (s *hangupPauseSession) Hangup(int, <-chan struct{}, <-chan struct{}) <-chan struct{} {
	s.closeOnce.Do(func() { close(s.exitCh) })
	done := make(chan struct{})
	close(done)
	return done
}

func (s *hangupPauseSession) Close() error {
	s.closeOnce.Do(func() { close(s.exitCh) })
	return nil
}

func TestHangupWakesFlowPausedHCSessionTerminal(t *testing.T) {
	t.Parallel()

	t.Run("hcSession wakes readLoop and finishes remove promptly", func(t *testing.T) {
		t.Parallel()

		child := exec.Command("/bin/sh", "-c", "exec sleep 60")
		child.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := child.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if child.Process != nil {
				_ = syscall.Kill(-child.Process.Pid, syscall.SIGKILL)
			}
		})

		pid := child.Process.Pid
		ht := herdrcore.Terminal{
			Address:   "t-flow-kill",
			PID:       &pid,
			State:     "live",
			CreatedMs: 99,
			Cols:      80,
			Rows:      24,
			Labels:    buildHCLabels("inst-flow", sessionStartSpec{ID: "t-flow-kill"}),
		}
		peer := hcRPCScript{
			"terminal.attach": hcReply(herdrcore.AttachResult{Channel: 1, Terminal: ht}),
			"terminal.get":    hcReply(ht),
			"terminal.read":   hcReply(herdrcore.ReadResult{}),
			"terminal.kill":   hcReply(ht),
			"terminal.rm":     hcReply(herdrcore.RemoveResult{Removed: ht.Address}),
			"doc.get":         hcReply(herdrcore.DocGetResult{}),
			"doc.set":         hcReply(herdrcore.DocSetResult{Version: 1}),
		}.peer(t)
		peer.peers = make(chan net.Conn, 4)

		b, _ := newHCPipeBackend(t, peer.dial(t))
		t.Cleanup(b.CloseDetach)
		s, err := b.attachSession(t.Context(), b.fc, &ht, 80, 24, hcResume, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		conn := peer.nextPeer(t)

		term := newTestTerminal(nil, Info{
			ID:       "t-flow-kill",
			Alive:    true,
			External: false,
			PID:      pid,
			Cols:     80,
			Rows:     24,
		}, ReplaySize)
		term.sess = s
		term.shellStart = procid.Start(pid)
		term.readDone = make(chan struct{})
		term.exited = make(chan struct{})
		term.killDone = make(chan struct{})
		s.BindTerminal(term)

		removedCh := make(chan Event, 8)
		srv := &Server{
			terms: map[string]*terminal{term.meta.ID: term},
			subs:  map[chan Event]net.Conn{removedCh: nil},
		}
		term.server = srv

		// When SIGHUP ends the child, herdr-core delivers FrameClose on channel 1.
		childErrCh := make(chan error, 1)
		go func() {
			err := child.Wait()
			sendTestHC(t, conn, 1, herdrcore.FrameClose, `{"exit_code":129}`)
			childErrCh <- err
		}()

		// Attach a blocked flow client so readLoop pauses output and parks in waitReaders().
		blockedClient := &client{flow: true, blocked: true, unacked: flowHigh, notify: make(chan struct{}, 1)}
		term.clients[blockedClient] = struct{}{}

		go term.readLoop()
		go term.waitLoop()

		deadline := time.Now().Add(2 * time.Second)
		for {
			term.mu.Lock()
			waiting := term.readerWaiting
			term.mu.Unlock()
			term.pauseMu.Lock()
			timer := term.pauseTimer
			term.pauseMu.Unlock()
			s.pauseMu.Lock()
			hcPaused := s.outputPaused
			s.pauseMu.Unlock()
			if waiting && term.outputPaused.Load() && timer != nil && hcPaused {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("readLoop did not park paused: waiting=%v termPaused=%v timer=%v hcPaused=%v",
					waiting, term.outputPaused.Load(), timer != nil, hcPaused)
			}
			time.Sleep(5 * time.Millisecond)
		}

		killAt := time.Now()
		if err := srv.remove(term); err != nil {
			t.Fatalf("srv.remove: %v", err)
		}

		gotRemoved := false
		waitDeadline := time.After(500 * time.Millisecond)
		for !gotRemoved {
			select {
			case ev := <-removedCh:
				if ev.Type == "removed" && ev.ID == term.meta.ID {
					gotRemoved = true
				}
			case <-waitDeadline:
				t.Fatalf("flow-paused hcSession remove stalled past 500ms (elapsed=%v)", time.Since(killAt))
			}
		}
		if elapsed := time.Since(killAt); elapsed >= 500*time.Millisecond {
			t.Fatalf("remove elapsed = %v, want < 500ms", elapsed)
		}

		select {
		case <-term.readDone:
		case <-time.After(500 * time.Millisecond):
			t.Fatal("readLoop did not exit promptly after hangup")
		}

		term.pauseMu.Lock()
		timerAfter := term.pauseTimer
		term.pauseMu.Unlock()
		s.pauseMu.Lock()
		hcPausedAfter := s.outputPaused
		s.pauseMu.Unlock()
		if term.outputPaused.Load() || timerAfter != nil || hcPausedAfter {
			t.Fatalf("pause state not cleared after hangup: termPaused=%v timer=%v hcPaused=%v",
				term.outputPaused.Load(), timerAfter != nil, hcPausedAfter)
		}

		if err := <-childErrCh; err != nil {
			if ee, ok := err.(*exec.ExitError); ok {
				if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() && ws.Signal() == syscall.SIGKILL {
					t.Fatalf("child required SIGKILL instead of clean SIGHUP: %v", err)
				}
			}
		}
	})

	t.Run("pauseRecordSession records clean [true false] on hangup", func(t *testing.T) {
		t.Parallel()

		sess := &hangupPauseSession{exitCh: make(chan struct{})}
		term := newTestTerminal(nil, Info{ID: "t-flow-rec", Alive: true, Cols: 80, Rows: 24}, ReplaySize)
		term.sess = sess
		term.readDone = make(chan struct{})
		term.exited = make(chan struct{})
		term.killDone = make(chan struct{})

		removedCh := make(chan Event, 8)
		srv := &Server{
			terms: map[string]*terminal{term.meta.ID: term},
			subs:  map[chan Event]net.Conn{removedCh: nil},
		}
		term.server = srv

		blockedClient := &client{flow: true, blocked: true, unacked: flowHigh, notify: make(chan struct{}, 1)}
		term.clients[blockedClient] = struct{}{}

		go term.readLoop()
		go term.waitLoop()

		deadline := time.Now().Add(2 * time.Second)
		for {
			term.mu.Lock()
			waiting := term.readerWaiting
			term.mu.Unlock()
			term.pauseMu.Lock()
			timer := term.pauseTimer
			term.pauseMu.Unlock()
			if waiting && term.outputPaused.Load() && timer != nil {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("readLoop did not park paused: waiting=%v paused=%v timer=%v",
					waiting, term.outputPaused.Load(), timer != nil)
			}
			time.Sleep(5 * time.Millisecond)
		}

		killAt := time.Now()
		if err := srv.remove(term); err != nil {
			t.Fatalf("srv.remove: %v", err)
		}

		gotRemoved := false
		waitDeadline := time.After(500 * time.Millisecond)
		for !gotRemoved {
			select {
			case ev := <-removedCh:
				if ev.Type == "removed" && ev.ID == term.meta.ID {
					gotRemoved = true
				}
			case <-waitDeadline:
				t.Fatalf("flow-paused remove stalled past 500ms (elapsed=%v)", time.Since(killAt))
			}
		}
		select {
		case <-term.readDone:
		case <-time.After(500 * time.Millisecond):
			t.Fatal("readLoop did not finish after hangup")
		}

		term.pauseMu.Lock()
		timerAfter := term.pauseTimer
		term.pauseMu.Unlock()
		if term.outputPaused.Load() || timerAfter != nil {
			t.Fatalf("pause state not cleared: paused=%v timer=%v", term.outputPaused.Load(), timerAfter != nil)
		}
		if got := sess.snapshot(); len(got) != 2 || !got[0] || got[1] {
			t.Fatalf("SetOutputPaused sequence = %v, want [true false]", got)
		}
	})
}

// Output written in many small pieces arrives merged.
func TestSmallWritesAreMergedIntoFrames(t *testing.T) {
	t.Parallel()
	c, _ := startDaemon(t)
	cwd := shortTemp(t)
	info, err := c.Create(CreateSpec{CWD: cwd, Command: []string{"/bin/bash", "-c", "stty -echo; read go; for i in $(seq 1 400); do printf a; done; echo; echo MERGE-DONE; sleep 30"}})
	if err != nil {
		t.Fatal(err)
	}
	s, _, err := c.AttachWith(info.ID, AttachOptions{Flow: true})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	tp := newTap(s, true)
	time.Sleep(200 * time.Millisecond)
	tp.mu.Lock()
	before := tp.frames
	tp.mu.Unlock()
	c.Input(info.ID, []byte("go\n"))
	tp.wait(t, "merged output", 10*time.Second, func() bool { return bytes.Contains(tp.tail, []byte("MERGE-DONE")) })
	tp.mu.Lock()
	frames := tp.frames - before
	tp.mu.Unlock()
	if frames > 100 {
		t.Fatalf("400 writes arrived in %d frames", frames)
	}
	t.Logf("400 writes in %d frames", frames)
}

// A full-screen program (alternate screen, bracketed paste, application
// cursor keys, SGR mouse, hidden cursor) and a reattach after its setup
// sequences left the replay buffer: the snapshot reports the modes and the
// prefix restores them; the replay starts on a character boundary.
func TestModeSnapshotRestoresAFullScreenProgram(t *testing.T) {
	t.Parallel()
	c, _ := startDaemon(t)
	cwd := shortTemp(t)
	script := filepath.Join(cwd, "fullscreen.sh")
	os.WriteFile(script, []byte(`stty -echo
printf 'main-screen-line\n'
read a
printf '\033[?1049h\033[?2004h\033[?1h\033[?1000h\033[?1006h\033[?25l'
L=$(printf '中文\033[31mred\033[0m😀 %0500d' 0)
yes "$L" | head -n `+strconv.Itoa(ReplaySize/400+1000)+`
printf 'VIM-SCREEN-READY\n'
read b
printf '\033[?1049l\033[?2004l\033[?1l\033[?1000l\033[?1006l\033[?25h'
printf 'BACK-ON-MAIN\n'
sleep 60
`), 0600)
	info, err := c.Create(CreateSpec{CWD: cwd, Command: []string{"/bin/sh", script}, Cols: 120, Rows: 40})
	if err != nil {
		t.Fatal(err)
	}
	first, _, _ := c.Attach(info.ID)
	readUntil(t, first, "main-screen-line")
	first.Close()
	c.Input(info.ID, []byte("\n"))

	s, _, err := c.AttachWith(info.ID, AttachOptions{Flow: true})
	if err != nil {
		t.Fatal(err)
	}
	tp := newTap(s, true)
	tp.wait(t, "alternate screen", 10*time.Second, func() bool { return bytes.Contains(tp.tail, []byte("VIM-SCREEN-READY")) })
	s.Close()
	<-tp.done

	s, _, err = c.AttachWith(info.ID, AttachOptions{Flow: true})
	if err != nil {
		t.Fatal(err)
	}
	tp = newTap(s, true)
	tp.wait(t, "reattach in the alternate screen", 10*time.Second, func() bool { return bytes.Contains(tp.tail, []byte("VIM-SCREEN-READY")) })
	tp.mu.Lock()
	snap := tp.snapshot()
	want := map[string]bool{"1049": true, "1047": false, "47": false, "1": true, "25": false, "1000": true, "1002": false, "1003": false, "1006": true, "2004": true}
	for k, v := range want {
		if snap.Modes[k] != v {
			t.Fatalf("modes %v, want %v", snap.Modes, want)
		}
	}
	if snap.Cols != 120 || snap.Rows != 40 || snap.Resume {
		t.Fatalf("snapshot %+v", snap)
	}
	if len(tp.prefixes) != 1 || string(tp.prefixes[0]) != "\x1b[?1049h\x1b[?1h\x1b[?25l\x1b[?1000h\x1b[?1006h\x1b[?2004h" {
		t.Fatalf("prefix %q", tp.prefixes)
	}
	replay := tp.tail
	if !utf8.Valid(replay) || bytes.Contains(replay, []byte("main-screen-line")) {
		t.Fatalf("replay not on a boundary or too long: %q", clip(replay))
	}
	if v := newVT(); true {
		v.Feed(tp.prefixes[0])
		v.Feed(replay)
		if !v.Safe() || v.modes.Map()["1049"] != true {
			t.Fatalf("replay leaves the parser mid-sequence or on the wrong screen")
		}
	}
	tp.mu.Unlock()
	s.Close()
	<-tp.done

	// The program leaves the alternate screen. A snapshot is captured at
	// attach time, while the exit sequence and BACK-ON-MAIN arrive as live
	// bytes afterwards: the two must be read in order. First prove that a
	// client applying the attach snapshot's prefix and then the live bytes
	// recovers the default modes (the attach may legitimately start in the
	// alternate screen), then attach again after observing BACK-ON-MAIN and
	// require the new snapshot itself to be the post-leave state.
	c.Input(info.ID, []byte("\n"))
	s, _, err = c.AttachWith(info.ID, AttachOptions{Flow: true})
	if err != nil {
		t.Fatal(err)
	}
	tp = newTap(s, true)
	tp.wait(t, "back on the main screen", 10*time.Second, func() bool { return bytes.Contains(tp.tail, []byte("BACK-ON-MAIN")) })
	tp.mu.Lock()
	early := tp.snapshot()
	prefixes := append([][]byte(nil), tp.prefixes...)
	live := append([]byte(nil), tp.tail...)
	tp.mu.Unlock()
	client := newVT()
	for _, p := range prefixes {
		client.Feed(p)
	}
	client.Feed(live)
	if !client.Safe() {
		t.Fatalf("attach bytes leave the parser mid-sequence")
	}
	recovered := client.modes.Map()
	for k, v := range recovered {
		if v != (k == "25" || k == "7" || k == "12") { // the defaults: cursor, wrap, blink
			t.Fatalf("client did not recover the default modes after leaving: %v (attach snapshot %v)", recovered, early.Modes)
		}
	}
	// In the racing order the attach snapshot is still the alternate screen;
	// the live bytes after it are what return the client to the main screen.
	t.Logf("attach snapshot modes %v; client recovered %v from prefix+live bytes", early.Modes, recovered)
	s.Close()
	<-tp.done

	s, _, err = c.AttachWith(info.ID, AttachOptions{Flow: true})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	tp = newTap(s, true)
	tp.wait(t, "reattached main screen", 10*time.Second, func() bool { return tp.count("snapshot") > 0 })
	tp.mu.Lock()
	defer tp.mu.Unlock()
	snap = tp.snapshot()
	for k, v := range snap.Modes {
		if v != (k == "25" || k == "7" || k == "12") { // the defaults: cursor, wrap, blink
			t.Fatalf("modes after leaving: %v", snap.Modes)
		}
	}
}

// A view that keeps its screen resumes after the offset it has.
func TestAttachSinceResumesWithoutReplay(t *testing.T) {
	t.Parallel()
	c, _ := startDaemon(t)
	cwd := shortTemp(t)
	info, err := c.Create(CreateSpec{CWD: cwd, Command: []string{"/bin/sh"}})
	if err != nil {
		t.Fatal(err)
	}
	s, _, _ := c.AttachWith(info.ID, AttachOptions{Flow: true})
	tp := newTap(s, true)
	c.Input(info.ID, []byte("echo first-$((1+1))\n"))
	tp.wait(t, "first", 5*time.Second, func() bool { return bytes.Contains(tp.tail, []byte("first-2")) })
	time.Sleep(100 * time.Millisecond)
	tp.mu.Lock()
	offset := tp.snapshot().Offset + tp.sinceSnap
	tp.mu.Unlock()
	s.Close()
	<-tp.done
	c.Input(info.ID, []byte("echo second-$((1+2))\n"))

	s, _, err = c.AttachWith(info.ID, AttachOptions{Flow: true, Since: &offset})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	tp = newTap(s, true)
	tp.wait(t, "second", 5*time.Second, func() bool { return bytes.Contains(tp.tail, []byte("second-3")) })
	tp.mu.Lock()
	defer tp.mu.Unlock()
	snap := tp.snapshot()
	if !snap.Resume || snap.Offset != offset || len(tp.prefixes) != 0 || bytes.Contains(tp.tail, []byte("first-2")) {
		t.Fatalf("resume: %+v %q", snap, tp.tail)
	}
	// An offset no longer (or never) buffered gets a full snapshot.
	bad := offset + 1<<30
	s2, _, err := c.AttachWith(info.ID, AttachOptions{Since: &bad})
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	out, events := readUntil(t, s2, "second-3")
	if len(events) == 0 || events[0].Type != "snapshot" || events[0].Resume || events[0].Offset != 0 || !strings.Contains(out, "first-2") {
		t.Fatalf("bad since: %+v %q", events, out)
	}
}

// Every checkpoint is a safe boundary with the right modes, whatever the
// chunking, and Restore reproduces a mode set.
func TestCheckpointsAreSafeBoundaries(t *testing.T) {
	t.Parallel()
	pieces := []string{"plain ", "中", "😀", "é", "\x1b[31m", "\x1b[0m", "\x1b[?1049h", "\x1b[?1049l", "\x1b[?2004h", "\x1b[?2004l",
		"\x1b[?1;1000h", "\x1b[?1l", "\x1b[?25l", "\x1b[?25h", "\x1b]0;tï\x07", "\x1b]7;file:///tmp\x1b\\", "\x1bPq#0;1\x1b\\", "\x1b(B", "\r\n", "\x1bc"}
	rng := rand.New(rand.NewSource(1))
	var data []byte
	for len(data) < 400<<10 {
		data = append(data, pieces[rng.Intn(len(pieces))]...)
	}
	v := newVT()
	for rest := data; len(rest) > 0; {
		n := min(len(rest), 1+rng.Intn(5000))
		v.Feed(rest[:n])
		rest = rest[n:]
	}
	if len(v.cps) < 20 {
		t.Fatalf("%d checkpoints", len(v.cps))
	}
	for _, cp := range v.cps {
		fresh := newVT()
		fresh.Feed(data[:cp.off])
		if !fresh.Safe() || fresh.modes != cp.modes {
			t.Fatalf("checkpoint %d: safe %v modes %v/%v", cp.off, fresh.Safe(), fresh.modes, cp.modes)
		}
		if cp.off < int64(len(data)) && data[cp.off]&0xc0 == 0x80 {
			t.Fatalf("checkpoint %d splits a character", cp.off)
		}
		r := newVT()
		r.Feed(cp.modes.Restore())
		if r.modes != cp.modes {
			t.Fatalf("restore %q gives %v, want %v", cp.modes.Restore(), r.modes, cp.modes)
		}
	}
	v.Prune(200 << 10)
	if cp := v.ReplayPoint(200 << 10); cp.off < 200<<10 || cp.off > 200<<10+checkpointEvery+64 {
		t.Fatalf("replay point %d", cp.off)
	}
	// A buffer with no boundary at all replays nothing.
	w := newVT()
	w.Feed([]byte("\x1b]0;"))
	w.Feed(bytes.Repeat([]byte("z"), 3*checkpointEvery))
	w.Prune(10)
	if cp := w.ReplayPoint(10); cp.off != w.pos {
		t.Fatalf("replay point inside an OSC: %d", cp.off)
	}
}

func TestAttachWithNoSafeCheckpointWaitsForBoundary(t *testing.T) {
	term := &terminal{replay: newRing(ReplaySize), vt: newVT(), clients: make(map[*client]struct{}), meta: Info{Alive: true}}
	term.cond = sync.NewCond(&term.mu)
	output := append([]byte("\x1b]0;"), bytes.Repeat([]byte("z"), ReplaySize)...)
	term.mu.Lock()
	for p := output; len(p) > 0; {
		n := min(len(p), 32<<10)
		term.replay.Write(p[:n])
		term.vt.Feed(p[:n])
		term.vt.Prune(term.replay.Start())
		p = p[n:]
	}
	term.mu.Unlock()
	s := &Server{terms: map[string]*terminal{"id": term}}
	server, viewer := net.Pipe()
	deadline := time.Now().Add(5 * time.Second)
	server.SetDeadline(deadline)
	viewer.SetDeadline(deadline)
	done := make(chan struct{})
	go func() { defer close(done); s.attach(server, Request{ID: "id"}) }()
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
	// Complete the OSC and some valid text, then begin an unfinished CSI. A
	// real checkpoint now exists even though the current stream is unsafe.
	term.mu.Lock()
	live := []byte("z\x07中\x1b[")
	term.replay.Write(live)
	term.vt.Feed(live)
	term.vt.Prune(term.replay.Start())
	term.notifyAllLocked()
	term.mu.Unlock()
	var snapshot Event
	for {
		kind, data, err := ReadFrame(viewer)
		if err != nil {
			t.Fatal(err)
		}
		if kind == FrameJSON {
			var ev Event
			if json.Unmarshal(data, &ev) != nil {
				t.Fatal(err)
			}
			if ev.Type == "snapshot" {
				snapshot = ev
			}
			continue
		}
		if bytes.Contains(data, []byte("z")) || !bytes.Contains(data, []byte("中")) {
			t.Fatalf("output begins inside the unfinished sequence: %q", data)
		}
		if snapshot.Offset != int64(len(output)+len("z\x07")) {
			t.Fatalf("snapshot is not the real checkpoint: %+v", snapshot)
		}
		break
	}
}

func TestAttachWithNoSafeCheckpointDeliversExit(t *testing.T) {
	for _, tc := range []struct {
		name    string
		removed bool
		suffix  string
		resync  bool
	}{
		{"natural-exit", false, "", false},
		{"removed-same-offset-control", true, "", false},
		{"removed-after-unsafe-suffix", true, "z", false},
		{"resync-natural-exit", false, "", true},
		{"resync-removed-after-unsafe-suffix", true, "z", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			term := &terminal{replay: newRing(ReplaySize), vt: newVT(), clients: make(map[*client]struct{}), meta: Info{Alive: true}}
			term.cond = sync.NewCond(&term.mu)
			output := append([]byte("\x1b]0;"), bytes.Repeat([]byte("z"), ReplaySize)...)
			feed := func() {
				term.mu.Lock()
				defer term.mu.Unlock()
				for p := output; len(p) > 0; {
					n := min(len(p), 32<<10)
					term.replay.Write(p[:n])
					term.vt.Feed(p[:n])
					term.vt.Prune(term.replay.Start())
					p = p[n:]
				}
				term.notifyAllLocked()
			}
			if !tc.resync {
				feed()
			}
			s := &Server{terms: map[string]*terminal{"id": term}}
			server, viewer := net.Pipe()
			deadline := time.Now().Add(5 * time.Second)
			server.SetDeadline(deadline)
			viewer.SetDeadline(deadline)
			done := make(chan struct{})
			go func() { defer close(done); s.attach(server, Request{ID: "id"}) }()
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
			if tc.resync {
				// The initial snapshot is blocked in net.Pipe until read below.
				// Evict its checkpoint first, then let the writer enter resync.
				feed()
				var initial Event
				if err := readJSON(viewer, &initial); err != nil || initial.Type != "snapshot" || initial.Offset != 0 {
					t.Fatalf("initial snapshot: %+v, %v", initial, err)
				}
				viewer.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
				if _, _, err := ReadFrame(viewer); err == nil {
					t.Fatal("resync emitted output before a real checkpoint")
				} else if timeout, ok := err.(net.Error); !ok || !timeout.Timeout() {
					t.Fatal(err)
				}
				term.mu.Lock()
				for c := range term.clients {
					if !c.awaitBoundary || !c.resync {
						term.mu.Unlock()
						t.Fatal("fixture did not reach resync waiting for a checkpoint")
					}
				}
				term.mu.Unlock()
			}
			term.mu.Lock()
			if tc.suffix != "" {
				live := []byte(tc.suffix)
				term.replay.Write(live)
				term.vt.Feed(live)
				term.vt.Prune(term.replay.Start())
			}
			code := 17
			term.meta.Alive, term.meta.ExitCode = false, &code
			term.outputDone = true // this fixture represents a fully drained exit
			term.queueLocked(Event{Type: "exit", Code: &code})
			term.closedClients = tc.removed
			term.notifyAllLocked()
			term.mu.Unlock()
			viewer.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
			for {
				kind, data, err := ReadFrame(viewer)
				if err != nil {
					t.Fatal(err)
				}
				if kind == FrameData {
					t.Fatalf("unsafe raw suffix emitted before exit: %q", data)
				}
				var ev Event
				if json.Unmarshal(data, &ev) != nil {
					t.Fatal(err)
				}
				if ev.Type == "snapshot" {
					t.Fatalf("published a snapshot without a real checkpoint: %+v", ev)
				}
				if ev.Type == "exit" {
					if ev.Code == nil || *ev.Code != code {
						t.Fatalf("wrong exit: %+v", ev)
					}
					break
				}
			}
			var failure Event
			if err := readJSON(viewer, &failure); err != nil || failure.Type != "output-error" || failure.Reason != "history-unavailable" {
				t.Fatalf("unsafe attach/resync must explicitly report unavailable history: %+v, %v", failure, err)
			}
		})
	}
}

func TestRealPTYExitWithoutSafeCheckpoint(t *testing.T) {
	c, _ := startDaemon(t)
	info, err := c.Create(CreateSpec{CWD: shortTemp(t), Command: []string{"/bin/sh", "-c", "printf '\\033]0;'; head -c " + strconv.Itoa(ReplaySize) + " /dev/zero | tr '\\0' z"}})
	if err != nil {
		t.Fatal(err)
	}
	// Let the replay wrap before attaching. The initial reader drains enough
	// bytes to prove that the old checkpoint is no longer retained.
	warm, _, err := c.AttachWith(info.ID, AttachOptions{Flow: false})
	if err != nil {
		t.Fatal(err)
	}
	for read := int64(0); read < int64(ReplaySize); {
		data, ev, err := warm.Next()
		if err != nil {
			t.Fatal(err)
		}
		if ev != nil && (ev.Type == "exit" || ev.Type == "output-error") {
			// Replay already wrapped past checkpoint 0 before warm attached.
			break
		}
		read += int64(len(data))
	}
	warm.Close()
	s, _, err := c.AttachWith(info.ID, AttachOptions{Flow: true})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			data, ev, err := s.Next()
			if err != nil {
				t.Errorf("real PTY exit was not delivered: %v", err)
				return
			}
			if ev != nil && ev.Type == "exit" {
				return
			}
			if len(data) > 0 {
				t.Errorf("real PTY emitted an unfinished OSC suffix: %q", data)
				return
			}
		}
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("real PTY exit was not delivered")
	}
}

func TestResyncWithNoCheckpointWithholdsSnapshot(t *testing.T) {
	term := &terminal{replay: newRing(ReplaySize), vt: newVT(), clients: make(map[*client]struct{}), meta: Info{Alive: true}}
	term.cond = sync.NewCond(&term.mu)
	s := &Server{terms: map[string]*terminal{"id": term}}
	server, viewer := net.Pipe()
	deadline := time.Now().Add(5 * time.Second)
	server.SetDeadline(deadline)
	viewer.SetDeadline(deadline)
	done := make(chan struct{})
	go func() { defer close(done); s.attach(server, Request{ID: "id", Flow: true}) }()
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
	var initial Event
	if err := readJSON(viewer, &initial); err != nil || initial.Type != "snapshot" || initial.Offset != 0 {
		t.Fatalf("initial snapshot: %+v, %v", initial, err)
	}
	unfinished := append([]byte("\x1b[?1049h\x1b]0;"), bytes.Repeat([]byte("z"), ReplaySize)...)
	term.mu.Lock()
	for p := unfinished; len(p) > 0; {
		n := min(len(p), 32<<10)
		term.replay.Write(p[:n])
		term.vt.Feed(p[:n])
		term.vt.Prune(term.replay.Start())
		p = p[n:]
	}
	term.notifyAllLocked()
	term.mu.Unlock()
	viewer.SetReadDeadline(time.Now().Add(150 * time.Millisecond))
	if _, _, err := ReadFrame(viewer); err == nil {
		t.Fatal("resync published a snapshot or prefix without a real checkpoint")
	} else if timeout, ok := err.(net.Error); !ok || !timeout.Timeout() {
		t.Fatal(err)
	}
	viewer.SetReadDeadline(deadline)
	term.mu.Lock()
	live := []byte("z\x07中\x1b[")
	term.replay.Write(live)
	term.vt.Feed(live)
	term.vt.Prune(term.replay.Start())
	term.notifyAllLocked()
	term.mu.Unlock()
	var snapshot Event
	for {
		kind, data, err := ReadFrame(viewer)
		if err != nil {
			t.Fatal(err)
		}
		if kind == FrameJSON {
			var ev Event
			if json.Unmarshal(data, &ev) != nil {
				t.Fatal(err)
			}
			if ev.Type == "snapshot" {
				snapshot = ev
				if snapshot.Offset == int64(len(unfinished)) {
					t.Fatalf("resync published a synthetic cursor: %+v", snapshot)
				}
				if snapshot.Offset != int64(len(unfinished)+len("z\x07")) || snapshot.Prefix == 0 {
					t.Fatalf("resync did not publish the real checkpoint and mode prefix: %+v", snapshot)
				}
				break
			}
			continue
		}
		t.Fatalf("unexpected data before the valid snapshot: %q", data)
	}
	term.mu.Lock()
	for c := range term.clients {
		if c.unacked != snapshot.Prefix {
			t.Fatalf("ACK window reset before the valid prefix: got %d want %d", c.unacked, snapshot.Prefix)
		}
	}
	term.mu.Unlock()
	kind, prefix, err := ReadFrame(viewer)
	if err != nil || kind != FrameData || len(prefix) != snapshot.Prefix || !bytes.Contains(prefix, []byte("\x1b[?1049h")) {
		t.Fatalf("valid snapshot prefix: kind=%c bytes=%d err=%v", kind, len(prefix), err)
	}
	kind, data, err := ReadFrame(viewer)
	if err != nil || kind != FrameData || bytes.Contains(data, []byte("z")) || !bytes.Contains(data, []byte("中")) {
		t.Fatalf("valid resync output: kind=%c data=%q err=%v", kind, data, err)
	}
}

func TestViewerReadyWaitsForRealSnapshot(t *testing.T) {
	term := &terminal{replay: newRing(ReplaySize), vt: newVT(), clients: make(map[*client]struct{}), meta: Info{Alive: true}, viewer: &viewerLaunch{run: "run", launch: "launch", waiting: true}}
	term.cond = sync.NewCond(&term.mu)
	s := &Server{terms: map[string]*terminal{"id": term}}
	server, viewer := net.Pipe()
	deadline := time.Now().Add(5 * time.Second)
	server.SetDeadline(deadline)
	viewer.SetDeadline(deadline)
	done := make(chan struct{})
	go func() { defer close(done); s.attach(server, Request{ID: "id", Flow: true}) }()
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
	var initial Event
	if err := readJSON(viewer, &initial); err != nil || initial.Type != "snapshot" || initial.Viewer == nil {
		t.Fatalf("initial viewer snapshot: %+v, %v", initial, err)
	}
	unfinished := append([]byte("\x1b]0;"), bytes.Repeat([]byte("z"), ReplaySize)...)
	term.mu.Lock()
	for p := unfinished; len(p) > 0; {
		n := min(len(p), 32<<10)
		term.replay.Write(p[:n])
		term.vt.Feed(p[:n])
		term.vt.Prune(term.replay.Start())
		p = p[n:]
	}
	term.notifyAllLocked()
	term.mu.Unlock()
	viewer.SetReadDeadline(time.Now().Add(150 * time.Millisecond))
	if _, _, err := ReadFrame(viewer); err == nil {
		t.Fatal("viewer proof was published without a real checkpoint")
	} else if timeout, ok := err.(net.Error); !ok || !timeout.Timeout() {
		t.Fatal(err)
	}
	viewer.SetReadDeadline(deadline)
	term.mu.Lock()
	live := []byte("z\x07中")
	term.replay.Write(live)
	term.vt.Feed(live)
	term.vt.Prune(term.replay.Start())
	term.notifyAllLocked()
	term.mu.Unlock()
	for {
		kind, data, err := ReadFrame(viewer)
		if err != nil {
			t.Fatal(err)
		}
		if kind == FrameData {
			t.Fatalf("unexpected data before viewer-ready snapshot: %q", data)
		}
		var ev Event
		if json.Unmarshal(data, &ev) != nil {
			t.Fatal(err)
		}
		if ev.Type == "snapshot" {
			if ev.Viewer == nil || ev.Viewer.Run != "run" || ev.Viewer.Launch != "launch" || ev.Viewer.Connection == "" {
				t.Fatalf("valid snapshot lacks viewer proof: %+v", ev)
			}
			term.mu.Lock()
			var attached *client
			for attached = range term.clients {
			}
			term.mu.Unlock()
			term.readyViewer(attached, ev.Viewer)
			term.mu.Lock()
			if !attached.viewerReady {
				t.Fatal("viewer proof was not accepted with its valid snapshot")
			}
			term.mu.Unlock()
			break
		}
	}
}

func TestRingReadAt(t *testing.T) {
	t.Parallel()
	r := newRing(8)
	r.Write([]byte("abcdef"))
	if r.Start() != 0 || r.End() != 6 || string(r.ReadAt(2, 3)) != "cde" {
		t.Fatal(r.Start(), r.End(), string(r.ReadAt(2, 3)))
	}
	r.Write([]byte("ghijk")) // holds "defghijk", offsets 3..11
	if r.Start() != 3 || string(r.ReadAt(3, 100)) != "defghijk" || string(r.ReadAt(9, 1)) != "j" || r.ReadAt(2, 1) != nil || r.ReadAt(11, 5) != nil {
		t.Fatal(r.Start(), string(r.ReadAt(3, 100)))
	}
}

func TestRingReadInto(t *testing.T) {
	r := newRing(8)
	r.Write([]byte("abcdef"))
	dst := make([]byte, 16)
	if n := r.ReadInto(dst[:3], 2); n != 3 || string(dst[:n]) != "cde" {
		t.Fatalf("ReadInto pre-wrap: n=%d data=%q", n, dst[:n])
	}
	r.Write([]byte("ghijk")) // wraps; holds "defghijk", offsets 3..11
	if n := r.ReadInto(dst, 3); n != 8 || string(dst[:n]) != "defghijk" {
		t.Fatalf("ReadInto wrapped full: n=%d data=%q", n, dst[:n])
	}
	if n := r.ReadInto(dst[:4], 6); n != 4 || string(dst[:n]) != "ghij" {
		t.Fatalf("ReadInto wrapped across boundary: n=%d data=%q", n, dst[:n])
	}
	if n := r.ReadInto(dst[:0], 3); n != 0 {
		t.Fatalf("ReadInto empty dst: n=%d", n)
	}
	if n := r.ReadInto(dst, 2); n != 0 {
		t.Fatalf("ReadInto before Start: n=%d", n)
	}
	if n := r.ReadInto(dst, 11); n != 0 {
		t.Fatalf("ReadInto at End: n=%d", n)
	}
	if n := r.ReadInto(dst, 15); n != 0 {
		t.Fatalf("ReadInto past End: n=%d", n)
	}
	allocs := testing.AllocsPerRun(100, func() {
		if r.ReadInto(dst, 4) != 7 {
			t.Fatal("unexpected length")
		}
	})
	if allocs != 0 {
		t.Fatalf("ReadInto allocs = %.1f, want 0", allocs)
	}
}

func TestTitleSignatureIgnoresSpinners(t *testing.T) {
	t.Parallel()
	for _, tc := range [][2]string{{"⠋ claude", "⠙ claude"}, {"✳ Fix the bug", "✶ Fix the bug"}, {"◐ build", "◓  build"}, {"· task", "✻ task"}} {
		if titleSignature(tc[0]) != titleSignature(tc[1]) {
			t.Fatalf("%q and %q differ", tc[0], tc[1])
		}
	}
	if titleSignature("⠋ claude") == titleSignature("⠋ codex") {
		t.Fatal("different titles share a signature")
	}
}

// Spinner frames in OSC titles are not announced; real changes are.
func TestSpinnerTitlesAreDebounced(t *testing.T) {
	t.Parallel()
	c, _ := startDaemon(t)
	cwd := shortTemp(t)
	info, err := c.Create(CreateSpec{CWD: cwd, Command: []string{"/bin/bash", "-c", `stty -echo; read go; for f in ⠋ ⠙ ⠹ ⠸; do printf '\033]0;%s claude\007' $f; sleep 0.05; done; printf '\033]0;✳ done\007'; echo T-END; sleep 30`}})
	if err != nil {
		t.Fatal(err)
	}
	s, _, _ := c.Attach(info.ID)
	defer s.Close()
	time.Sleep(200 * time.Millisecond)
	c.Input(info.ID, []byte("go\n"))
	out, events := readUntil(t, s, "T-END")
	var titles []string
	for _, ev := range events {
		if ev.Type == "title" {
			titles = append(titles, ev.Title)
		}
	}
	if strings.Join(titles, "|") != "⠋ claude|✳ done" {
		t.Fatalf("titles %q", titles)
	}
	// The stream itself carries only what the program wrote.
	if strings.Count(out, "\x1b]0;") != 5 {
		t.Fatalf("title sequences in the stream: %q", out)
	}
}

// bash gets Loom's rc file: the user's login files run first and are not
// touched, the prompt reports OSC 7 and OSC 133, cwdNow follows OSC 7 (the
// logical path, not /proc's resolved one), and LOOM_TERMINAL_ID and
// LOOM_CONTEXT are set.
func TestBashShellIntegration(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("no bash")
	}
	base := shortTemp(t)
	home, state := filepath.Join(base, "home"), filepath.Join(base, "state")
	os.MkdirAll(home, 0700)
	profile := "export LOOM_TEST_PROFILE=sourced\nPS1='$ '\n"
	os.WriteFile(filepath.Join(home, ".bash_profile"), []byte(profile), 0600)
	c, _ := startDaemon(t, "HOME="+home, "XDG_STATE_HOME="+state, "LOOM_PTYD_TEST_SHELL=/bin/bash", "LOOM_TERMINAL_ID=stale", "LOOM_CONTEXT=stale")
	dir := filepath.Join(base, "work")
	os.MkdirAll(filepath.Join(dir, "real"), 0755)
	os.Symlink("real", filepath.Join(dir, "link"))
	info, err := c.Create(CreateSpec{CWD: dir, Context: "root:" + dir})
	if err != nil {
		t.Fatal(err)
	}
	s, _, err := c.Attach(info.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	s.Write([]byte("echo \"P=$LOOM_TEST_PROFILE I=$LOOM_TERMINAL_ID C=$LOOM_CONTEXT\"\n"))
	out, _ := readUntil(t, s, "P=sourced I="+info.ID+" C=root:"+dir)
	s.Write([]byte("cd link; echo cd-$((2+3))\n"))
	out2, _ := readUntil(t, s, "cd-5")
	out += out2
	for _, seq := range []string{"\x1b]133;A\x07", "\x1b]133;C\x07", "\x1b]133;D;0\x07", "\x1b]7;file://"} {
		if !strings.Contains(out, seq) {
			t.Fatalf("no %q in %q", seq, out)
		}
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		got, err := c.Get(info.ID)
		if err == nil && strings.HasSuffix(got.CwdNow, "/link") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("cwdNow %q, want …/link (OSC 7)", got.CwdNow)
		}
	}
	// Nothing was written to the user's home; the rc files are private.
	entries, _ := os.ReadDir(home)
	if len(entries) != 1 {
		t.Fatalf("home: %v", entries)
	}
	if b, _ := os.ReadFile(filepath.Join(home, ".bash_profile")); string(b) != profile {
		t.Fatal("the user's profile changed")
	}
	for _, d := range []string{"shell", "shell/bash"} {
		if st, err := os.Stat(filepath.Join(state, "loom", d)); err != nil || st.Mode().Perm() != 0700 {
			t.Fatalf("%s: %v %v", d, st, err)
		}
	}
	if out, err := exec.Command("bash", "-n", filepath.Join(state, "loom", "shell", "bash", "rc.bash")).CombinedOutput(); err != nil {
		t.Fatalf("rc.bash: %v %s", err, out)
	}
	// An explicit command gets the variables but no rc file.
	cmd, err := c.Create(CreateSpec{CWD: dir, Command: []string{"/bin/bash", "-c", "echo \"I=$LOOM_TERMINAL_ID C=$LOOM_CONTEXT\"; echo \"$PROMPT_COMMAND\" | grep -c __loom; sleep 5"}})
	if err != nil {
		t.Fatal(err)
	}
	s2, _, _ := c.Attach(cmd.ID)
	defer s2.Close()
	readUntil(t, s2, "I="+cmd.ID+" C=\r\n0")
}

func TestZshIntegrationEnvironment(t *testing.T) {
	t.Parallel()
	argv, env := integrateShell("/state/shell", []string{"/usr/bin/zsh", "-l"}, []string{"HOME=/home/u", "PATH=/bin", "LOOM_USER_ZDOTDIR=stale"})
	if strings.Join(argv, " ") != "/usr/bin/zsh -l" || lookupEnv(env, "ZDOTDIR") != "/state/shell/zsh" || strings.Contains(strings.Join(env, "\n"), "LOOM_USER_ZDOTDIR=") {
		t.Fatalf("%v %v", argv, env)
	}
	for _, value := range []string{"/home/u/.zsh", ""} {
		_, env = integrateShell("/state/shell", []string{"/bin/zsh", "-l"}, []string{"ZDOTDIR=old", "ZDOTDIR=" + value})
		if len(env) != 2 || env[0] != "LOOM_USER_ZDOTDIR="+value || env[1] != "ZDOTDIR=/state/shell/zsh" {
			t.Fatal(env)
		}
	}
	if argv, _ := integrateShell("/s", []string{"/bin/fish", "-l"}, nil); strings.Join(argv, " ") != "/bin/fish -l" {
		t.Fatal(argv)
	}
	files := shellFiles()
	if !strings.Contains(files["zsh/.zshrc"], "add-zsh-hook precmd __loom_precmd") || !strings.Contains(files["zsh/.zlogin"], "ZDOTDIR=$LOOM_USER_ZDOTDIR") {
		t.Fatal("zsh files")
	}
	if zsh, err := lookupTestShell("zsh"); err == nil {
		home := t.TempDir()
		for name, content := range files {
			if strings.HasPrefix(name, "zsh/") {
				cmd := exec.Command(zsh, "-d", "-n", "-c", content)
				cmd.Env = []string{"HOME=" + home, "PATH=" + testisolate.Path()}
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("%s: %v %s", name, err, out)
				}
			}
		}
	}
}

func lookupTestShell(shell string) (string, error) {
	if zsh := os.Getenv("LOOM_TEST_ZSH"); shell == "zsh" && zsh != "" {
		return zsh, nil
	}
	return exec.LookPath(shell)
}

func TestZshIntegrationStartupFiles(t *testing.T) {
	t.Parallel()
	zsh, err := lookupTestShell("zsh")
	if err != nil {
		t.Skip("zsh is unavailable")
	}
	dir := filepath.Join(t.TempDir(), "shell")
	if err := writeShellFiles(dir, true); err != nil {
		t.Fatal(err)
	}
	// Use the real zsh autoloader with a private function that records both
	// hook registrations, even on a minimal zsh without its function library.
	if err := os.WriteFile(filepath.Join(dir, "add-zsh-hook"), []byte(`printf 'hook=%s:%s\n' "$1" "$2"`), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, dotDir, zshenv string
		inherited, clear     bool
	}{
		{
			name:   "zshenv selects a directory",
			dotDir: ".config/zsh",
			zshenv: `export ZDOTDIR="${ZDOTDIR:-$HOME/.config/zsh}"` + "\n",
		},
		{name: "ZDOTDIR stays unset"},
		{name: "ZDOTDIR is inherited", dotDir: ".custom zsh", inherited: true},
		{name: "profile clears ZDOTDIR", dotDir: ".custom zsh", inherited: true, clear: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			userDir := filepath.Join(home, tc.dotDir)
			if err := os.MkdirAll(userDir, 0700); err != nil {
				t.Fatal(err)
			}
			env := []string{"HOME=" + home, "PATH=" + testisolate.Path(), "TERM=dumb", "FPATH=" + dir}
			zshenvDir, initial := home, "<unset>"
			if tc.inherited {
				zshenvDir, initial = userDir, userDir
				env = append(env, "ZDOTDIR="+userDir)
			}
			writeStartup := func(dir, file, body string) {
				t.Helper()
				body = `printf '%s=%s\n' ` + file + ` "${ZDOTDIR-<unset>}"` + "\n" + body
				if err := os.WriteFile(filepath.Join(dir, file), []byte(body), 0600); err != nil {
					t.Fatal(err)
				}
			}
			writeStartup(zshenvDir, ".zshenv", tc.zshenv)
			want := ".zshenv=" + initial + "\n"
			final := "<unset>"
			if tc.dotDir != "" {
				final = userDir
			}
			for _, file := range []string{".zprofile", ".zshrc", ".zlogin"} {
				want += file + "=" + final + "\n"
				if tc.clear && file == ".zprofile" {
					writeStartup(userDir, file, "unset ZDOTDIR\n")
					userDir, final = home, "<unset>"
				} else {
					writeStartup(userDir, file, "")
				}
				if file == ".zshrc" {
					want += "hook=precmd:__loom_precmd\nhook=preexec:__loom_preexec\n"
				}
			}
			want += "final=" + final + " saved=0\n"
			argv, env := integrateShell(dir, []string{zsh, "-d", "-l", "-i", "-c", `printf 'final=%s saved=%s\n' "${ZDOTDIR-<unset>}" "${+LOOM_USER_ZDOTDIR}"`}, env)
			cmd := exec.Command(argv[0], argv[1:]...)
			cmd.Env, cmd.Dir = env, home
			if out, err := cmd.CombinedOutput(); err != nil || string(out) != want {
				t.Fatalf("zsh startup: %v\ngot:\n%swant:\n%s", err, out, want)
			}
		})
	}
}

func TestOSC7Path(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"file://host/tmp/a%20b":   "/tmp/a b",
		"file://host/tmp/sub\x00": "/tmp/sub",
		"file:///tmp/x/../y":      "/tmp/y",
		"file://h/tmp/50%":        "/tmp/50%",
		"http://h/tmp":            "",
		"file://host":             "",
		"file://h/tmp/\x01":       "",
	} {
		if got := osc7Path(in); got != want {
			t.Fatalf("%q: %q, want %q", in, got, want)
		}
	}
}

func TestWriteClientSkipsCoalesceWhenEventsQueuedAndStillCoalescesPlainChunks(t *testing.T) {
	term := &terminal{replay: newRing(ReplaySize), vt: newVT(), clients: make(map[*client]struct{}), meta: Info{Alive: true, Cols: 80, Rows: 24}}
	term.cond = sync.NewCond(&term.mu)
	s := &Server{terms: map[string]*terminal{"id": term}}
	server, viewer := net.Pipe()
	deadline := time.Now().Add(5 * time.Second)
	server.SetDeadline(deadline)
	viewer.SetDeadline(deadline)
	done := make(chan struct{})
	go func() { defer close(done); s.attach(server, Request{ID: "id", Flow: false}) }()
	defer func() {
		viewer.Close()
		server.Close()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("attach did not exit")
		}
	}()

	var resp Response
	if err := readJSON(viewer, &resp); err != nil || !resp.OK {
		t.Fatalf("attach response: %+v, %v", resp, err)
	}
	var snap Event
	if err := readJSON(viewer, &snap); err != nil || snap.Type != "snapshot" {
		t.Fatalf("initial snapshot: %+v, %v", snap, err)
	}

	// Send one leading chunk so writeClient records a non-zero lastSent.
	term.mu.Lock()
	term.replay.Write([]byte("lead"))
	term.vt.Feed([]byte("lead"))
	term.notifyAllLocked()
	term.mu.Unlock()
	kind, data, err := ReadFrame(viewer)
	if err != nil || kind != FrameData || string(data) != "lead" {
		t.Fatalf("leading frame: kind=%c data=%q err=%v", kind, data, err)
	}

	// Queue 5 consecutive small pre-event chunks + events ahead of c.pos.
	// Without the len(c.events)==0 gate, each iteration sleeps frameDelay (8ms),
	// taking >= 40ms; with the fix each pre-event chunk and event flushes immediately.
	start := time.Now()
	for i := 0; i < 5; i++ {
		chunk := []byte("pre" + strconv.Itoa(i))
		term.mu.Lock()
		term.replay.Write(chunk)
		term.vt.Feed(chunk)
		term.queueLocked(Event{Type: "resize", Cols: 80 + i, Rows: 24})
		term.notifyAllLocked()
		term.mu.Unlock()

		kind, data, err = ReadFrame(viewer)
		if err != nil || kind != FrameData || string(data) != string(chunk) {
			t.Fatalf("iter %d pre-event data: kind=%c data=%q err=%v", i, kind, data, err)
		}
		kind, data, err = ReadFrame(viewer)
		if err != nil || kind != FrameJSON {
			t.Fatalf("iter %d event frame: kind=%c data=%q err=%v", i, kind, data, err)
		}
		var ev Event
		if err := json.Unmarshal(data, &ev); err != nil || ev.Type != "resize" || ev.Cols != 80+i {
			t.Fatalf("iter %d event: %+v err=%v", i, ev, err)
		}
	}
	if elapsed := time.Since(start); elapsed >= 4*frameDelay {
		t.Fatalf("5 queued-event flushes took %v (expected immediate flush << %v)", elapsed, 4*frameDelay)
	}

	// Subsequent event-free small chunks within frameDelay still coalesce.
	// Wait past frameDelay first so "k0" sends on the leading edge, then send
	// two small chunks immediately to coalesce into one trailing-edge frame.
	time.Sleep(2 * frameDelay)
	term.mu.Lock()
	term.replay.Write([]byte("k0"))
	term.vt.Feed([]byte("k0"))
	term.notifyAllLocked()
	term.mu.Unlock()
	kind, data, err = ReadFrame(viewer)
	if err != nil || kind != FrameData || string(data) != "k0" {
		t.Fatalf("leading k0: kind=%c data=%q err=%v", kind, data, err)
	}

	// Push "a" then "b" within ~1ms (well inside frameDelay=8ms).
	term.mu.Lock()
	term.replay.Write([]byte("a"))
	term.vt.Feed([]byte("a"))
	term.notifyAllLocked()
	term.mu.Unlock()
	time.Sleep(time.Millisecond)
	term.mu.Lock()
	term.replay.Write([]byte("b"))
	term.vt.Feed([]byte("b"))
	term.notifyAllLocked()
	term.mu.Unlock()

	kind, data, err = ReadFrame(viewer)
	if err != nil || kind != FrameData {
		t.Fatalf("coalesced frame: kind=%c data=%q err=%v", kind, data, err)
	}
	if string(data) != "ab" {
		t.Fatalf("event-free small chunks did not coalesce: got %q, want %q", data, "ab")
	}
}

func TestWriteClientKeepsInFlightFrameAcrossReplayWrap(t *testing.T) {
	term := &terminal{
		replay:  newRing(frameMax),
		vt:      newVT(),
		clients: make(map[*client]struct{}),
		meta:    Info{Alive: true},
	}
	slow := attachOutputEndClient(t, term, false, nil)
	fast := attachOutputEndClient(t, term, false, nil)
	produce := func(data []byte) {
		term.mu.Lock()
		term.replay.Write(data)
		term.vt.Feed(data)
		term.vt.Prune(term.replay.Start())
		term.notifyAllLocked()
		term.mu.Unlock()
	}
	checkFrame := func(c outputEndClient, want []byte) {
		t.Helper()
		if data, ev := c.next(t); ev != nil || !bytes.Equal(data, want) {
			t.Fatalf("frame differs from expected output: bytes=%d want=%d event=%+v", len(data), len(want), ev)
		}
	}

	first := bytes.Repeat([]byte("a"), frameMax)
	produce(first)
	// Read just the header, leaving the slow writer blocked in the frame write.
	var header [frameHeaderSize]byte
	if _, err := io.ReadFull(slow.stream.conn, header[:]); err != nil {
		t.Fatal(err)
	}
	if header[0] != FrameData || binary.BigEndian.Uint32(header[1:]) != frameMax {
		t.Fatalf("first frame header: %x", header)
	}
	checkFrame(fast, first)

	// The original bytes have left the ring and the fast client can keep writing.
	second := bytes.Repeat([]byte("b"), frameMax)
	produce(second)
	checkFrame(fast, second)
	got := make([]byte, frameMax)
	if _, err := io.ReadFull(slow.stream.conn, got); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, first) {
		t.Fatal("the blocked write changed after replay wrapped")
	}
	checkFrame(slow, second)

	// Both frames use the same buffer size class and the tail is one byte shorter.
	tail := bytes.Repeat([]byte("c"), frameMax-1)
	produce(tail)
	checkFrame(fast, tail)
	checkFrame(slow, tail)
}

func TestVTGeometryReplay(t *testing.T) {
	t.Parallel()
	v := newVT()
	v.Resize(160, 40)
	v.Feed([]byte("abc"))
	v.Resize(79, 49)
	v.Feed([]byte("def"))
	v.Resize(100, 30)
	g, sizes := v.GeometryFrom(0)
	if g.Cols != 160 || g.Rows != 40 || len(sizes) != 2 || sizes[0] != (Geometry{Offset: 3, Cols: 79, Rows: 49}) || sizes[1].Offset != 6 {
		t.Fatalf("initial geometry: %+v %+v", g, sizes)
	}
	g, sizes = v.GeometryFrom(3)
	if g.Cols != 79 || g.Rows != 49 || len(sizes) != 1 || sizes[0].Cols != 100 {
		t.Fatalf("resume geometry: %+v %+v", g, sizes)
	}
	v.Prune(4)
	if len(v.sizes) != 2 || v.sizes[0].Offset != 3 {
		t.Fatalf("pruned geometry: %+v", v.sizes)
	}
	v.Resize(120, 35) // no output between these resizes: one boundary keeps the latest size
	if len(v.sizes) != 2 || v.sizes[0].Cols != 79 || v.sizes[1].Cols != 120 || v.sizes[1].Offset != 6 {
		t.Fatalf("same-offset geometry: %+v", v.sizes)
	}
}

func TestClientQueueResizeOrdering(t *testing.T) {
	t.Parallel()
	c := &client{}
	c.queueLocked(10, Event{Type: "title", Title: "x"})
	for n := 0; n < maxEvents+3; n++ {
		c.queueLocked(12, Event{Type: "resize", Cols: 80 + n, Rows: 24})
	}
	if len(c.events) != 2 || c.events[0].ev.Type != "title" || c.events[1].off != 12 || c.events[1].ev.Cols != 80+maxEvents+2 {
		t.Fatalf("resize coalescing at one boundary: %+v", c.events)
	}
}

// A big paste into a program that echoes it must not keep the daemon from
// reading the client's acknowledgements: the PTY write blocks until the program
// has read, the program blocks until its output is read, and that output is
// held back by flow control until the acks arrive (audit #2: a 5 s flowStall).
func TestBigPasteIntoEchoDoesNotStallOnItsOwnAcks(t *testing.T) {
	t.Parallel()
	c, _ := startDaemon(t)
	info, err := c.Create(CreateSpec{CWD: shortTemp(t), Command: []string{"cat"}})
	if err != nil {
		t.Fatal(err)
	}
	s, _, err := c.AttachWith(info.ID, AttachOptions{Flow: true})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	tp := newTap(s, true)
	start := time.Now()
	if err := s.Write(bytes.Repeat([]byte("abcdefghi\n"), 30000)); err != nil { // 300 KB
		t.Fatal(err)
	}
	tp.wait(t, "echo of the paste", 4*time.Second, func() bool { return tp.total >= 600000 })
	if d := time.Since(start); d > time.Second {
		t.Fatalf("paste echoed after %v, want under 1s", d)
	}
}

// Modes a program set once at startup and that have scrolled out of the replay
// buffer come back with the attach prefix (audit #7: 1004 focus reports, 7
// autowrap and the other tracked modes were forgotten).
func TestTrackedModesCoverFocusWrapAndMouseEncodings(t *testing.T) {
	t.Parallel()
	v := newVT()
	v.Feed([]byte("\x1b[?1049h\x1b[?1004h\x1b[?7l\x1b[?2004h\x1b[?1007h\x1b[?1005h\x1b[?1015h\x1b[?1016h\x1b[?2026h\x1b[?66h\x1b[?12l"))
	m := v.modes.Map()
	for _, k := range []string{"1049", "1004", "2004", "1007", "1005", "1015", "1016", "2026", "66"} {
		if !m[k] {
			t.Errorf("mode %s not tracked as on: %v", k, m)
		}
	}
	for _, k := range []string{"7", "12"} {
		if m[k] {
			t.Errorf("mode %s should be off: %v", k, m)
		}
	}
	restore := string(v.modes.Restore())
	for _, want := range []string{"\x1b[?1004h", "\x1b[?7l", "\x1b[?12l", "\x1b[?2026h", "\x1b[?66h"} {
		if !strings.Contains(restore, want) {
			t.Errorf("restore %q lacks %q", restore, want)
		}
	}
	// A reset brings the defaults back, DECSTR keeps the wrap on.
	v.Feed([]byte("\x1b[!p"))
	if m := v.modes.Map(); !m["7"] || m["66"] {
		t.Errorf("after DECSTR: %v", m)
	}
}

// The window must stay below half the replay buffer (a stopped client never
// makes the others overrun it) yet far above the old 100 KiB that capped
// throughput at window/RTT (audit #4); the page acknowledges in 32 KiB steps.
func TestFlowWindowBounds(t *testing.T) {
	t.Parallel()
	if flowHigh >= ReplaySize/2 || flowLow >= flowHigh || flowLow < 128<<10 || flowHigh < 256<<10 {
		t.Fatalf("flowHigh=%d flowLow=%d ReplaySize=%d", flowHigh, flowLow, ReplaySize)
	}
}

// A reattach that cannot resume replays only the tail of the output; a program
// in the alternate screen is asked (SIGWINCH) to repaint, a normal-buffer one
// is not (it would print its last reply again) (audit #3).
func TestNonResumeAttachInAltScreenAsksForARepaint(t *testing.T) {
	t.Parallel()
	c, _ := startDaemon(t)
	// The program enters the alternate screen only after a trigger, so the
	// first attach is guaranteed to happen while it is still on the normal
	// screen; timing the process start against the attach was a race.
	script := func(alt string) []string {
		return []string{"/bin/sh", "-c", `read go; printf '` + alt + `'; trap 'echo WINCH-GOT' WINCH; echo ready; while :; do sleep 0.05; done`}
	}
	attach := func(id string, opts AttachOptions) *tap {
		s, _, err := c.AttachWith(id, opts)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Close() })
		return newTap(s, true)
	}
	inWait := func(tp *tap) int { return bytes.Count(tp.tail, []byte("WINCH-GOT")) } // wait holds tp.mu
	count := func(tp *tap) int {
		tp.mu.Lock()
		defer tp.mu.Unlock()
		return inWait(tp)
	}

	alt, err := c.Create(CreateSpec{CWD: shortTemp(t), Command: script(`\033[?1049h`)})
	if err != nil {
		t.Fatal(err)
	}
	first := attach(alt.ID, AttachOptions{Flow: true})
	if n := count(first); n != 0 { // the program is still waiting for the trigger
		t.Fatalf("first attach got %d repaint requests", n)
	}
	if err := c.Input(alt.ID, []byte("go\n")); err != nil {
		t.Fatal(err)
	}
	first.wait(t, "alt screen up", 5*time.Second, func() bool { return bytes.Contains(first.tail, []byte("ready")) })

	// a second page that cannot resume: another repaint request
	second := attach(alt.ID, AttachOptions{Flow: true})
	second.wait(t, "repaint for a non-resume attach", 5*time.Second, func() bool { return inWait(second) >= 1 })

	// a resuming one, from where the second one is now: none
	time.Sleep(300 * time.Millisecond)
	second.mu.Lock()
	end := second.snapshot().Offset + second.sinceSnap
	second.mu.Unlock()
	third := attach(alt.ID, AttachOptions{Flow: true, Since: &end})
	time.Sleep(500 * time.Millisecond)
	if n := count(third); n != 0 {
		t.Fatalf("a resumed view got %d repaint requests", n)
	}

	// normal screen: none
	normal, err := c.Create(CreateSpec{CWD: shortTemp(t), Command: script(``)})
	if err != nil {
		t.Fatal(err)
	}
	n := attach(normal.ID, AttachOptions{Flow: true})
	if err := c.Input(normal.ID, []byte("go\n")); err != nil {
		t.Fatal(err)
	}
	n.wait(t, "normal terminal up", 5*time.Second, func() bool { return bytes.Contains(n.tail, []byte("ready")) })
	time.Sleep(500 * time.Millisecond)
	if got := count(n); got != 0 {
		t.Fatalf("normal buffer got %d repaint requests", got)
	}
}

// U175: the user's ~/.local/bin is on a terminal shell's PATH even when the
// login files set PATH afresh without it (Debian's /etc/profile, an rc that
// assigns PATH), for bash and zsh.
func TestShellIntegrationKeepsToolDirs(t *testing.T) {
	t.Parallel()
	base := shortTemp(t)
	home, dir := filepath.Join(base, "home"), filepath.Join(base, "shell")
	local := filepath.Join(home, ".local", "bin")
	os.MkdirAll(local, 0700)
	os.WriteFile(filepath.Join(local, "argo-tool"), []byte("#!/bin/sh\n"), 0700)
	os.WriteFile(filepath.Join(home, ".bash_profile"), []byte("PATH=/usr/bin:/bin\n"), 0600)
	os.WriteFile(filepath.Join(home, ".zshrc"), []byte("PATH=/usr/bin:/bin\n"), 0600)
	if err := writeShellFiles(dir, true); err != nil {
		t.Fatal(err)
	}
	for _, shell := range []string{"bash", "zsh"} {
		bin, err := lookupTestShell(shell)
		if err != nil {
			t.Logf("no %s", shell)
			continue
		}
		argv, env := integrateShell(dir, []string{bin, "-l"}, []string{"HOME=" + home, "PATH=" + testisolate.Path(), "TERM=dumb"})
		cmd := exec.Command(argv[0], append(argv[1:], "-c", `printf '<%s>' "$(command -v argo-tool)"`)...)
		cmd.Env, cmd.Dir = env, home
		out, _ := cmd.Output()
		if want := "<" + filepath.Join(local, "argo-tool") + ">"; !strings.Contains(string(out), want) {
			t.Errorf("%s: %q, want %s", shell, out, want)
		}
	}
}

func TestWriteClientPrunesStaleEventsAfterGapSnapshot(t *testing.T) {
	t.Parallel()

	t.Run("pruneEventsLocked_unit", func(t *testing.T) {
		t.Parallel()

		// Empty slice is a no-op.
		empty := &client{}
		empty.pruneEventsLocked(100)
		if len(empty.events) != 0 {
			t.Fatalf("empty prune produced %+v", empty.events)
		}

		exitCode := 0
		endOff := int64(100)
		pinned := false
		c := &client{
			events: []queuedEvent{
				{off: 10, ev: Event{Type: "resize", Cols: 90, Rows: 26}},
				{off: 20, ev: Event{Type: "block", Block: &Block{Seq: 1}}},
				{off: 30, ev: Event{Type: "title", Title: "title-1"}},
				{off: 40, ev: Event{Type: "viewer-request", Viewer: &ViewerReady{Connection: "old-1"}}},
				{off: 50, ev: Event{Type: "agent-attached", Run: "r1"}},
				{off: 60, ev: Event{Type: "title", Title: "title-2"}},
				{off: 70, ev: Event{Type: "resize", Cols: 100, Rows: 30}},
				{off: 80, ev: Event{Type: "block", Block: &Block{Seq: 2}}},
				{off: 85, ev: Event{Type: "viewer-started", At: time.Unix(1000, 0).UTC()}},
				{off: 90, ev: Event{Type: "title", Title: "title-3"}},
				{off: 95, ev: Event{Type: "agent-released", Run: "r1", Pinned: &pinned}},
				{off: 100, ev: Event{Type: "resize", Cols: 110, Rows: 35}},
				{off: 100, ev: Event{Type: "block", Block: &Block{Seq: 3}}},
				{off: 100, ev: Event{Type: "viewer-request", Viewer: &ViewerReady{Connection: "old-2"}}},
				{off: 100, ev: Event{Type: "exit", Code: &exitCode}},
				{off: 100, ev: Event{Type: "output-end", End: &endOff}},
				{off: 100, ev: Event{Type: "output-error", Reason: "read-failed"}},
				{off: 101, ev: Event{Type: "resize", Cols: 120, Rows: 40}},
				{off: 102, ev: Event{Type: "block", Block: &Block{Seq: 4}}},
				{off: 103, ev: Event{Type: "viewer-request", Viewer: &ViewerReady{Connection: "future"}}},
				{off: 104, ev: Event{Type: "title", Title: "title-after"}},
			},
		}
		origCap := len(c.events)
		backing := c.events[:origCap]

		c.pruneEventsLocked(100)

		type wantEntry struct {
			off   int64
			kind  string
			title string
		}
		want := []wantEntry{
			{50, "agent-attached", ""},
			{85, "viewer-started", ""},
			{90, "title", "title-3"},
			{95, "agent-released", ""},
			{100, "exit", ""},
			{100, "output-end", ""},
			{100, "output-error", ""},
			{101, "resize", ""},
			{102, "block", ""},
			{103, "viewer-request", ""},
			{104, "title", "title-after"},
		}
		if len(c.events) != len(want) {
			t.Fatalf("pruned len = %d, want %d: %+v", len(c.events), len(want), c.events)
		}
		for i, w := range want {
			got := c.events[i]
			if got.off != w.off || got.ev.Type != w.kind || got.ev.Title != w.title {
				t.Fatalf("events[%d] = {off:%d type:%q title:%q}, want %+v", i, got.off, got.ev.Type, got.ev.Title, w)
			}
		}
		for i := len(c.events); i < origCap; i++ {
			if backing[i].off != 0 || backing[i].ev.Type != "" || backing[i].ev.Block != nil || backing[i].ev.Viewer != nil {
				t.Fatalf("vacated tail slot %d was not cleared: %+v", i, backing[i])
			}
		}
	})

	t.Run("blocked_client_gap_drops_stale_events_and_keeps_latest_title_and_lifecycle", func(t *testing.T) {
		t.Parallel()

		ringSize := 2 * checkpointEvery
		term := newTestTerminal(nil, Info{ID: "id", Alive: true, Cols: 80, Rows: 24}, ringSize)
		term.viewer = &viewerLaunch{run: "run-1", launch: "launch-1", waiting: true}
		cl := attachOutputEndClient(t, term, true, nil)

		feedLocked := func(chunk []byte) {
			now := time.Now()
			term.replay.Write(chunk)
			term.vt.Feed(chunk)
			start := term.replay.Start()
			term.vt.Prune(start)
			term.applyMarksAtLocked(term.vt.marks, now)
			term.blocks.prune(start)
			if term.vt.hasTitle {
				term.queueAtLocked(term.vt.titleEnd, Event{Type: "title", Title: term.vt.title})
			}
		}

		// Hold the client blocked at pos=0 so all following output and events
		// accumulate until the replay ring wraps past pos=0.
		term.mu.Lock()
		cl.c.blocked = true
		cl.c.unacked = flowHigh

		// Pre-gap output, resize, command block (will be evicted), titles,
		// stale viewer-request, and a pre-gap lifecycle event.
		feedLocked([]byte("pre-gap-output\r\n"))
		term.meta.Cols, term.meta.Rows = 90, 26
		term.vt.Resize(90, 26)
		term.queueLocked(Event{Type: "resize", Cols: 90, Rows: 26})
		feedLocked([]byte("\x1b]133;A\x07\x1b]133;C\x07old-cmd\r\n\x1b]133;D;0\x07"))
		term.queueLocked(Event{Type: "title", Title: "pre-title-1"})
		term.queueLocked(Event{Type: "title", Title: "pre-title-2"})
		cl.c.queueLocked(term.replay.End(), Event{
			Type:   "viewer-request",
			Viewer: &ViewerReady{Run: "run-1", Launch: "launch-1", Connection: "stale-token"},
		})
		term.queueLocked(Event{Type: "agent-attached", ID: "id", Run: "run-1"})

		// Wrap the replay ring so client pos=0 falls strictly behind replay.Start()
		// and block 1 is evicted while a fresh safe checkpoint exists inside replay.
		pad := bytes.Repeat([]byte("x"), checkpointEvery/2)
		for i := 0; i < 6; i++ {
			feedLocked(pad)
		}
		if term.replay.Start() == 0 {
			term.mu.Unlock()
			t.Fatal("fixture did not wrap the replay ring")
		}

		// In-replay events (off > replay.Start() and <= snapEnd):
		// resize + block are already covered by snapshot Sizes & Blocks,
		// multiple titles collapse to the single latest, and lifecycle events stay intact.
		feedLocked([]byte("in-replay-begin\r\n"))
		term.meta.Cols, term.meta.Rows = 110, 34
		term.vt.Resize(110, 34)
		term.queueLocked(Event{Type: "resize", Cols: 110, Rows: 34})
		feedLocked([]byte("\x1b]133;A\x07\x1b]133;C\x07fresh-cmd\r\n\x1b]133;D;0\x07"))
		term.queueLocked(Event{Type: "title", Title: "in-replay-title-1"})
		term.queueLocked(Event{Type: "title", Title: "latest-title"})
		term.queueLocked(Event{Type: "viewer-started", At: time.Unix(2000, 0).UTC()})
		term.outputDone = true
		term.recordExitLocked(0)
		wantEnd := term.replay.End()
		term.mu.Unlock()

		// Unblock the client so writeClient takes the gap + snapshot path.
		if err := cl.stream.Ack(flowHigh); err != nil {
			t.Fatal(err)
		}

		gap := cl.event(t, "gap")
		if gap.Dropped <= 0 {
			t.Fatalf("gap.Dropped = %d, want > 0", gap.Dropped)
		}
		snap := cl.event(t, "snapshot")
		if snap.End == nil || *snap.End != wantEnd {
			t.Fatalf("snapshot End = %v, want %d", snap.End, wantEnd)
		}
		if snap.Cols != 90 || snap.Rows != 26 {
			t.Fatalf("snapshot base size = %dx%d, want 90x26", snap.Cols, snap.Rows)
		}
		foundInReplayResize := false
		for _, sz := range snap.Sizes {
			if sz.Cols == 110 && sz.Rows == 34 {
				foundInReplayResize = true
			}
		}
		if !foundInReplayResize {
			t.Fatalf("snapshot Sizes = %+v, missing in-replay 110x34 resize", snap.Sizes)
		}
		if len(snap.Blocks) == 0 {
			t.Fatalf("snapshot Blocks empty, want in-replay block")
		}
		for _, b := range snap.Blocks {
			if b.Seq == 1 {
				t.Fatalf("evicted pre-gap block 1 leaked into snapshot Blocks: %+v", snap.Blocks)
			}
		}

		// Drain all frames through output-end and inspect every post-snapshot event.
		var postEvents []Event
		var replayBytes []byte
		for {
			data, ev := cl.next(t)
			if len(data) > 0 {
				replayBytes = append(replayBytes, data...)
				continue
			}
			postEvents = append(postEvents, *ev)
			if ev.Type == "output-end" {
				break
			}
		}

		if !bytes.Contains(replayBytes, []byte("in-replay-begin")) || !bytes.Contains(replayBytes, []byte("fresh-cmd")) {
			t.Fatalf("replay bytes missing expected in-replay output: %q", clip(replayBytes))
		}

		var titles []string
		var hasAttached, hasViewerStarted, hasExit, hasOutputEnd bool
		for _, ev := range postEvents {
			switch ev.Type {
			case "resize", "block", "viewer-request":
				t.Fatalf("stale/superseded %q event leaked after gap snapshot: %+v (all=%+v)", ev.Type, ev, postEvents)
			case "title":
				titles = append(titles, ev.Title)
			case "agent-attached":
				hasAttached = true
			case "viewer-started":
				hasViewerStarted = true
			case "exit":
				if ev.Code == nil || *ev.Code != 0 {
					t.Fatalf("unexpected exit event: %+v", ev)
				}
				hasExit = true
			case "output-end":
				if ev.End == nil || *ev.End != wantEnd {
					t.Fatalf("unexpected output-end event: %+v", ev)
				}
				hasOutputEnd = true
			}
		}
		if len(titles) != 1 || titles[0] != "latest-title" {
			t.Fatalf("titles after gap snapshot = %q, want [latest-title]", titles)
		}
		if !hasAttached || !hasViewerStarted || !hasExit || !hasOutputEnd {
			t.Fatalf("missing lifecycle events after gap snapshot: attached=%v viewerStarted=%v exit=%v outputEnd=%v (all=%+v)",
				hasAttached, hasViewerStarted, hasExit, hasOutputEnd, postEvents)
		}
	})

	t.Run("live_viewer_gap_drops_stale_viewer_request_and_keeps_fresh_snapshot_token", func(t *testing.T) {
		t.Parallel()

		ringSize := 2 * checkpointEvery
		term := newTestTerminal(nil, Info{ID: "id", Alive: true, Cols: 80, Rows: 24}, ringSize)
		term.viewer = &viewerLaunch{run: "run-live", launch: "launch-live", waiting: true}
		cl := attachOutputEndClient(t, term, true, nil)

		term.mu.Lock()
		cl.c.blocked = true
		cl.c.unacked = flowHigh
		// Write output past c.pos (0) before queueing viewer-request so the
		// event stays held behind the blocked client's cursor until gap/resync.
		term.replay.Write([]byte("pre-live\r\n"))
		term.vt.Feed([]byte("pre-live\r\n"))
		cl.c.queueLocked(term.replay.End(), Event{
			Type:   "viewer-request",
			Viewer: &ViewerReady{Run: "run-live", Launch: "launch-live", Connection: "stale-live-token"},
		})
		pad := bytes.Repeat([]byte("y"), checkpointEvery/2)
		for i := 0; i < 6; i++ {
			term.replay.Write(pad)
			term.vt.Feed(pad)
			term.vt.Prune(term.replay.Start())
		}
		term.queueLocked(Event{Type: "title", Title: "after-wrap-marker"})
		term.mu.Unlock()

		if err := cl.stream.Ack(flowHigh); err != nil {
			t.Fatal(err)
		}

		_ = cl.event(t, "gap")
		snap := cl.event(t, "snapshot")
		if snap.Viewer == nil || snap.Viewer.Connection == "" || snap.Viewer.Connection == "stale-live-token" {
			t.Fatalf("gap snapshot Viewer = %+v, want fresh connection token", snap.Viewer)
		}
		for {
			data, ev := cl.next(t)
			if len(data) > 0 {
				continue
			}
			if ev.Type == "viewer-request" {
				t.Fatalf("stale viewer-request leaked after gap snapshot: %+v", ev)
			}
			if ev.Type == "title" && ev.Title == "after-wrap-marker" {
				break
			}
		}
	})
}
