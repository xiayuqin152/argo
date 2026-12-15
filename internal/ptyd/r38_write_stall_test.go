package ptyd

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"loom/internal/herdrcore"
)

func newMockHCSessionForWriteTest(t *testing.T) (*hcSession, *[]byte, *sync.Mutex, func()) {
	t.Helper()
	var writtenMu sync.Mutex
	var written []byte

	cClient, cServer := net.Pipe()
	go func() {
		defer cServer.Close()
		br := bufio.NewReader(cServer)
		line, err := br.ReadBytes('\n')
		if err != nil {
			return
		}
		var req struct {
			ID json.RawMessage `json:"id"`
		}
		_ = json.Unmarshal(line, &req)
		_, _ = cServer.Write([]byte(`{"jsonrpc":"2.0","id":` + string(bytes.TrimSpace(req.ID)) + `,"result":{"generation":1,"version":"0.1.22","core":{"id":"c1","name":"m"},"framed":true}}` + "\n"))
		for {
			ch, kind, payload, err := readMockHCFrame(br)
			if err != nil {
				return
			}
			if ch == 0 && kind == herdrcore.FrameData {
				var rpc struct {
					ID     json.RawMessage `json:"id"`
					Method string          `json:"method"`
				}
				_ = json.Unmarshal(payload, &rpc)
				switch rpc.Method {
				case "terminal.attach":
					resp := `{"jsonrpc":"2.0","id":` + string(bytes.TrimSpace(rpc.ID)) + `,"result":{"channel":11,"terminal":{"address":"t1","state":"live","pid":1234},"automatic_input":true}}`
					_, _ = cServer.Write(encodeMockHCFrame(0, herdrcore.FrameData, []byte(resp)))
				case "terminal.get":
					resp := `{"jsonrpc":"2.0","id":` + string(bytes.TrimSpace(rpc.ID)) + `,"result":{"address":"t1","state":"live","pid":1234}}`
					_, _ = cServer.Write(encodeMockHCFrame(0, herdrcore.FrameData, []byte(resp)))
				}
			} else if ch == 11 && kind == herdrcore.FrameData {
				writtenMu.Lock()
				written = append(written, payload...)
				writtenMu.Unlock()
			}
		}
	}()

	fc, err := herdrcore.NewFramedClient(herdrcore.ClientOptions{
		Socket: "/tmp/unused-hc-r38-stall.sock",
		DialFunc: func(_ context.Context, _ string) (net.Conn, error) {
			return cClient, nil
		},
	})
	if err != nil {
		cServer.Close()
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	att, err := fc.Attach(ctx, herdrcore.AttachParams{Terminal: "t1", Cols: 80, Rows: 24, ManualCredit: true})
	cancel()
	if err != nil {
		fc.Close()
		cServer.Close()
		t.Fatal(err)
	}

	sCtx, sCancel := context.WithCancel(context.Background())
	sess := &hcSession{
		fc:        fc,
		addr:      "t1",
		att:       att,
		pid:       1234,
		ctx:       sCtx,
		cancel:    sCancel,
		exitDone:  make(chan struct{}),
		flushWake: make(chan struct{}, 1),
	}
	cleanup := func() {
		sCancel()
		att.Close()
		fc.Close()
		cServer.Close()
	}
	return sess, &written, &writtenMu, cleanup
}

func waitForMockHCWrites(t *testing.T, sess *hcSession) {
	t.Helper()
	// net.Pipe can finish a write before the mock records it. The mock
	// records earlier DATA frames before replying to terminal.get.
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if _, err := sess.fc.TerminalGet(ctx, sess.addr); err != nil {
		t.Fatalf("wait for mock to record input: %v", err)
	}
}

// Bug #13: multi-chunk Agent paste stalled in unreadSlaveInput >= limit must
// back off exponentially, abort after hcInputStallTimeout with no progress, and
// release writeMu so subsequent input is not deadlocked.
func TestHCWriteInputStallTimeoutAndBackoff(t *testing.T) {
	sess, _, _, cleanup := newMockHCSessionForWriteTest(t)
	defer cleanup()

	prevUnread := unreadSlaveInput
	prevStall := hcInputStallTimeout
	hcInputStallTimeout = 120 * time.Millisecond
	defer func() {
		unreadSlaveInput = prevUnread
		hcInputStallTimeout = prevStall
	}()

	var probes atomic.Int32
	unreadSlaveInput = func(int, string) int {
		n := probes.Add(1)
		if n == 1 {
			return 0 // allow chunk 1 through
		}
		return 2048 // permanently above hcUnreadHighWater (1024)
	}

	term := &terminal{
		meta:   Info{ID: "agent-stall", Alive: true, Agent: json.RawMessage(`{"run":"r1","launch":"l1"}`)},
		replay: newRing(1024),
		vt:     newVT(),
		sess:   sess,
		exited: make(chan struct{}),
	}

	start := time.Now()
	err := sess.WriteInput(term, bytes.Repeat([]byte("X"), 5<<10), true, 0, nil)
	elapsed := time.Since(start)
	if !errors.Is(err, errInputStalled) {
		t.Fatalf("stalled WriteInput = %v, want errInputStalled", err)
	}
	if elapsed < 100*time.Millisecond || elapsed > 2*time.Second {
		t.Fatalf("stalled WriteInput elapsed = %v, want ~120ms", elapsed)
	}
	// Fixed 2ms polling over 120ms would do ~60 probes; exponential backoff
	// (2,4,8,16,32,50ms) does ~8-12 probes including settle checks.
	if got := probes.Load(); got > 25 {
		t.Fatalf("unreadSlaveInput probed %d times in %v, expected exponential backoff", got, elapsed)
	}
	// writeMu must be released so subsequent single-byte input succeeds immediately.
	if err := sess.WriteInput(term, []byte("\x03"), true, 0, nil); err != nil {
		t.Fatalf("follow-up Ctrl+C after stall failed: %v", err)
	}
}

// Bug #13: urgent single-byte interrupt (Ctrl+C via enqueueInput or Esc via
// inputAgent) immediately wakes and aborts a stalled multi-chunk Agent paste
// so the interrupt acquires writeMu and reaches the PTY without waiting for
// hcInputStallTimeout.
func TestHCWriteInputInterruptWakesStalledPaste(t *testing.T) {
	sess, written, writtenMu, cleanup := newMockHCSessionForWriteTest(t)
	defer cleanup()

	prevUnread := unreadSlaveInput
	prevStall := hcInputStallTimeout
	hcInputStallTimeout = 5 * time.Second // long enough to prove immediate wake
	defer func() {
		unreadSlaveInput = prevUnread
		hcInputStallTimeout = prevStall
	}()

	stalled := make(chan struct{})
	var stalledOnce sync.Once
	var probes atomic.Int32
	unreadSlaveInput = func(int, string) int {
		if probes.Add(1) == 1 {
			return 0
		}
		stalledOnce.Do(func() { close(stalled) })
		return 2048
	}

	term := &terminal{
		meta:   Info{ID: "agent-int", Alive: true, Agent: json.RawMessage(`{"run":"r1","launch":"l1"}`)},
		replay: newRing(1024),
		vt:     newVT(),
		sess:   sess,
		exited: make(chan struct{}),
		inq:    make(chan queuedInput, inputQueueLen),
	}

	pasteDone := make(chan error, 1)
	go func() {
		pasteDone <- term.inputAgent("r1", "l1", bytes.Repeat([]byte("P"), 5<<10), true)
	}()

	select {
	case <-stalled:
	case <-time.After(2 * time.Second):
		t.Fatal("paste never entered unread >= limit wait")
	}

	// Mismatched launch must NOT interrupt the active paste.
	wrongCtx, wrongCancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	wrongErr := term.inputAgentContext(wrongCtx, "r1", "wrong-launch", []byte("\x1b"), true)
	wrongCancel()
	if !errors.Is(wrongErr, context.DeadlineExceeded) {
		t.Fatalf("wrong launch inputAgent = %v, want context.DeadlineExceeded while paste holds lock", wrongErr)
	}

	// Valid Esc via inputAgent must immediately abort the stalled paste and deliver \x1b.
	start := time.Now()
	if err := term.inputAgent("r1", "l1", []byte("\x1b"), true); err != nil {
		t.Fatalf("Esc inputAgent failed: %v", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("Esc waited %v instead of interrupting stalled paste immediately", elapsed)
	}
	select {
	case err := <-pasteDone:
		if !errors.Is(err, errInputInterrupted) {
			t.Fatalf("stalled paste error = %v, want errInputInterrupted", err)
		}
	case <-time.After(time.Second):
		t.Fatal("stalled paste goroutine did not exit after interrupt")
	}
	waitForMockHCWrites(t, sess)
	writtenMu.Lock()
	got := append([]byte(nil), (*written)...)
	writtenMu.Unlock()
	if !bytes.HasSuffix(got, []byte("\x1b")) {
		t.Fatalf("expected Esc byte at end of written stream, tail=%q", got[max(0, len(got)-8):])
	}

	// Verify WebSocket enqueueInput Ctrl+C also wakes a stalled paste via inputLoop.
	probes.Store(0)
	stalled2 := make(chan struct{})
	var stalled2Once sync.Once
	unreadSlaveInput = func(int, string) int {
		if probes.Add(1) == 1 {
			return 0
		}
		stalled2Once.Do(func() { close(stalled2) })
		return 2048
	}
	go term.inputLoop()
	defer close(term.exited)

	term.enqueueInput(bytes.Repeat([]byte("Q"), 5<<10), true)
	select {
	case <-stalled2:
	case <-time.After(2 * time.Second):
		t.Fatal("queued WebSocket paste never entered stall")
	}
	term.enqueueInput([]byte("\x03"), true)
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		writtenMu.Lock()
		hasCtrlC := bytes.HasSuffix(*written, []byte("\x03"))
		writtenMu.Unlock()
		if hasCtrlC {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("Ctrl+C via enqueueInput did not abort stalled WebSocket paste and reach PTY")
}

// Bug #13: disconnecting a client during a stalled input-agent RPC cancels
// inputWatched's context immediately and releases writeMu without waiting for
// hcInputStallTimeout.
func TestInputWatchedCancelsOnClientDisconnect(t *testing.T) {
	sess, _, _, cleanup := newMockHCSessionForWriteTest(t)
	defer cleanup()

	prevUnread := unreadSlaveInput
	prevStall := hcInputStallTimeout
	hcInputStallTimeout = 5 * time.Second
	defer func() {
		unreadSlaveInput = prevUnread
		hcInputStallTimeout = prevStall
	}()

	stalled := make(chan struct{})
	var stalledOnce sync.Once
	var probes atomic.Int32
	unreadSlaveInput = func(int, string) int {
		if probes.Add(1) == 1 {
			return 0
		}
		stalledOnce.Do(func() { close(stalled) })
		return 2048
	}

	term := &terminal{
		meta:   Info{ID: "agent-disc", Alive: true, Agent: json.RawMessage(`{"run":"r1","launch":"l1"}`)},
		replay: newRing(1024),
		vt:     newVT(),
		sess:   sess,
		exited: make(chan struct{}),
	}
	srv := &Server{terms: map[string]*terminal{term.meta.ID: term}}

	cClient, cServer := net.Pipe()
	watchedDone := make(chan bool, 1)
	go func() {
		_, _, gone := srv.inputWatched(cServer, Request{
			Op:     "input-agent",
			ID:     term.meta.ID,
			Run:    "r1",
			Launch: "l1",
			Data:   bytes.Repeat([]byte("D"), 5<<10),
		})
		watchedDone <- gone
	}()

	select {
	case <-stalled:
	case <-time.After(2 * time.Second):
		t.Fatal("input-agent RPC never entered unread >= limit wait")
	}

	// Simulate client RPC timeout closing the socket.
	cClient.Close()

	select {
	case gone := <-watchedDone:
		if !gone {
			t.Fatal("inputWatched reported gone=false after client disconnect")
		}
	case <-time.After(time.Second):
		t.Fatal("inputWatched did not cancel stalled WriteInput on client disconnect")
	}
	if !term.writeMu.TryLock() {
		t.Fatal("writeMu still held after client disconnect canceled inputWatched")
	}
	term.writeMu.Unlock()
	cServer.Close()
}

// Bug #13: slow but steady consumption progress resets the stall deadline so a
// large Agent paste that makes progress still completes cleanly.
func TestHCWriteInputProgressResetsStallDeadline(t *testing.T) {
	sess, _, _, cleanup := newMockHCSessionForWriteTest(t)
	defer cleanup()

	prevUnread := unreadSlaveInput
	prevStall := hcInputStallTimeout
	hcInputStallTimeout = 80 * time.Millisecond
	defer func() {
		unreadSlaveInput = prevUnread
		hcInputStallTimeout = prevStall
	}()

	var calls atomic.Int32
	unreadSlaveInput = func(int, string) int {
		n := calls.Add(1)
		switch {
		case n == 1:
			return 0 // chunk 1 passes
		case n <= 8:
			// Decreasing unread shows steady consumption progress.
			return 2048 - int(n)*100
		default:
			return 0
		}
	}

	term := &terminal{
		meta:   Info{ID: "agent-prog", Alive: true, Agent: json.RawMessage(`{"run":"r1","launch":"l1"}`)},
		replay: newRing(1024),
		vt:     newVT(),
		sess:   sess,
		exited: make(chan struct{}),
	}
	if err := sess.WriteInput(term, bytes.Repeat([]byte("M"), 5<<10), true, 0, nil); err != nil {
		t.Fatalf("WriteInput with decreasing unread failed: %v", err)
	}
}

// R04 (a): continuous PTY stdout (s.readBytes increments) while stdin remains
// stalled (unread >= limit) must NOT reset hcInputStallTimeout or backoff.
func TestHCWriteInputStdoutDoesNotResetStallTimeout(t *testing.T) {
	sess, _, _, cleanup := newMockHCSessionForWriteTest(t)
	defer cleanup()

	prevUnread := unreadSlaveInput
	prevStall := hcInputStallTimeout
	hcInputStallTimeout = 120 * time.Millisecond
	defer func() {
		unreadSlaveInput = prevUnread
		hcInputStallTimeout = prevStall
	}()

	var probes atomic.Int32
	unreadSlaveInput = func(int, string) int {
		if probes.Add(1) == 1 {
			return 0 // chunk 1 passes
		}
		return 2048 // permanently stalled above hcUnreadHighWater
	}

	stopOut := make(chan struct{})
	outDone := make(chan struct{})
	go func() {
		defer close(outDone)
		ticker := time.NewTicker(5 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stopOut:
				return
			case <-ticker.C:
				sess.readBytes.Add(64)
			}
		}
	}()
	defer func() {
		close(stopOut)
		<-outDone
	}()

	term := &terminal{
		meta:   Info{ID: "agent-stdout-stall", Alive: true, Agent: json.RawMessage(`{"run":"r1","launch":"l1"}`)},
		replay: newRing(1024),
		vt:     newVT(),
		sess:   sess,
		exited: make(chan struct{}),
	}

	start := time.Now()
	err := sess.WriteInput(term, bytes.Repeat([]byte("S"), 5<<10), true, 0, nil)
	elapsed := time.Since(start)
	if !errors.Is(err, errInputStalled) {
		t.Fatalf("stalled WriteInput with active stdout = %v, want errInputStalled", err)
	}
	if elapsed < 100*time.Millisecond || elapsed > 2*time.Second {
		t.Fatalf("stalled WriteInput elapsed = %v, want ~120ms", elapsed)
	}
	// Exponential backoff must remain active even while stdout continuously ticks.
	if got := probes.Load(); got > 25 {
		t.Fatalf("unreadSlaveInput probed %d times in %v, expected exponential backoff", got, elapsed)
	}
}

// R04 (b): when unread rises after the first sample as an in-flight chunk lands
// in the kernel queue and then drains slowly (still above the first sample),
// drain progress is detected; rising unread alone never extends the deadline.
func TestHCWriteInputRisingUnreadWatermark(t *testing.T) {
	t.Run("rise-then-drain-completes", func(t *testing.T) {
		sess, _, _, cleanup := newMockHCSessionForWriteTest(t)
		defer cleanup()

		prevUnread := unreadSlaveInput
		prevStall := hcInputStallTimeout
		hcInputStallTimeout = 45 * time.Millisecond
		defer func() {
			unreadSlaveInput = prevUnread
			hcInputStallTimeout = prevStall
		}()

		// First sample after chunk 1 is 1200, rises to 2048 as the chunk finishes
		// landing, then drains slowly in steps that stay > 1200 before hitting 0.
		seq := []int{0, 1200, 1200, 2048, 1950, 1850, 1750, 1650, 1550, 1450, 1350, 1250, 0}
		var calls atomic.Int32
		unreadSlaveInput = func(int, string) int {
			idx := int(calls.Add(1)) - 1
			if idx < len(seq) {
				if idx >= 4 && idx < len(seq)-1 {
					time.Sleep(15 * time.Millisecond) // total > hcInputStallTimeout across draining steps
				}
				return seq[idx]
			}
			return 0
		}

		term := &terminal{
			meta:   Info{ID: "agent-rise-drain", Alive: true, Agent: json.RawMessage(`{"run":"r1","launch":"l1"}`)},
			replay: newRing(1024),
			vt:     newVT(),
			sess:   sess,
			exited: make(chan struct{}),
		}
		if err := sess.WriteInput(term, bytes.Repeat([]byte("R"), 5<<10), true, 0, nil); err != nil {
			t.Fatalf("WriteInput rising then draining failed: %v", err)
		}
	})

	t.Run("monotonically-rising-still-stalls", func(t *testing.T) {
		sess, _, _, cleanup := newMockHCSessionForWriteTest(t)
		defer cleanup()

		prevUnread := unreadSlaveInput
		prevStall := hcInputStallTimeout
		hcInputStallTimeout = 100 * time.Millisecond
		defer func() {
			unreadSlaveInput = prevUnread
			hcInputStallTimeout = prevStall
		}()

		var calls atomic.Int32
		unreadSlaveInput = func(int, string) int {
			n := int(calls.Add(1))
			if n == 1 {
				return 0
			}
			return 1200 + n*50 // monotonically rising: must NOT extend stallDeadline
		}

		term := &terminal{
			meta:   Info{ID: "agent-rise-stall", Alive: true, Agent: json.RawMessage(`{"run":"r1","launch":"l1"}`)},
			replay: newRing(1024),
			vt:     newVT(),
			sess:   sess,
			exited: make(chan struct{}),
		}
		start := time.Now()
		err := sess.WriteInput(term, bytes.Repeat([]byte("U"), 5<<10), true, 0, nil)
		elapsed := time.Since(start)
		if !errors.Is(err, errInputStalled) {
			t.Fatalf("monotonically rising unread = %v, want errInputStalled", err)
		}
		if elapsed > time.Second {
			t.Fatalf("monotonically rising unread extended deadline: elapsed=%v", elapsed)
		}
	})
}

// R06: queued multi-chunk pastes in t.inq behind a stalled paste abort on a
// prior Ctrl+C/Esc interrupt without writing chunk 1 or stalling, while single-
// chunk interactive keys (e.g. rapid 'a' then Esc) are preserved.
func TestHCWriteInputQueuedMultiChunkAbortsOnPriorInterrupt(t *testing.T) {
	sess, written, writtenMu, cleanup := newMockHCSessionForWriteTest(t)
	defer cleanup()

	prevUnread := unreadSlaveInput
	prevStall := hcInputStallTimeout
	hcInputStallTimeout = 5 * time.Second
	defer func() {
		unreadSlaveInput = prevUnread
		hcInputStallTimeout = prevStall
	}()

	stalled := make(chan struct{})
	var stalledOnce sync.Once
	var probes atomic.Int32
	unreadSlaveInput = func(int, string) int {
		if probes.Add(1) == 1 {
			return 0 // let Paste1 chunk 1 pass
		}
		stalledOnce.Do(func() { close(stalled) })
		return 2048 // stall Paste1 before chunk 2 (and would stall Paste2 if not aborted)
	}

	term := &terminal{
		meta:   Info{ID: "agent-queued-int", Alive: true, Agent: json.RawMessage(`{"run":"r1","launch":"l1"}`)},
		replay: newRing(1024),
		vt:     newVT(),
		sess:   sess,
		exited: make(chan struct{}),
		inq:    make(chan queuedInput, inputQueueLen),
	}
	go term.inputLoop()
	defer close(term.exited)

	// Paste1 enters stall; Paste2 is queued behind Paste1 before Ctrl+C arrives.
	term.enqueueInput(bytes.Repeat([]byte("1"), 5<<10), true)
	select {
	case <-stalled:
	case <-time.After(2 * time.Second):
		t.Fatal("Paste1 never entered stall")
	}
	term.enqueueInput(bytes.Repeat([]byte("2"), 5<<10), true)
	// Single-chunk key queued before Ctrl+C must still be delivered.
	term.enqueueInput([]byte("a"), true)

	start := time.Now()
	term.enqueueInput([]byte("\x03"), true)

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		writtenMu.Lock()
		got := append([]byte(nil), (*written)...)
		writtenMu.Unlock()
		if bytes.HasSuffix(got, []byte("a\x03")) {
			if bytes.Contains(got, []byte("2")) {
				t.Fatalf("queued Paste2 wrote bytes despite prior Ctrl+C interrupt: len=%d", len(got))
			}
			if elapsed := time.Since(start); elapsed > time.Second {
				t.Fatalf("Ctrl+C waited %v behind queued Paste2", elapsed)
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	writtenMu.Lock()
	got := append([]byte(nil), (*written)...)
	writtenMu.Unlock()
	t.Fatalf("Ctrl+C did not bypass queued Paste2 promptly; written tail=%q (contains '2'=%v)", got[max(0, len(got)-16):], bytes.Contains(got, []byte("2")))
}

// R06: a second multi-chunk RPC waiting on t.writeMu.LockContext behind a
// stalled paste sees an interrupt that fired before it acquired writeMu and
// aborts immediately without writing chunk 1.
func TestHCWriteInputWaitingOnWriteMuAbortsOnPriorInterrupt(t *testing.T) {
	sess, written, writtenMu, cleanup := newMockHCSessionForWriteTest(t)
	defer cleanup()

	prevUnread := unreadSlaveInput
	prevStall := hcInputStallTimeout
	hcInputStallTimeout = 5 * time.Second
	defer func() {
		unreadSlaveInput = prevUnread
		hcInputStallTimeout = prevStall
	}()

	stalled := make(chan struct{})
	var stalledOnce sync.Once
	var probes atomic.Int32
	unreadSlaveInput = func(int, string) int {
		if probes.Add(1) == 1 {
			return 0
		}
		stalledOnce.Do(func() { close(stalled) })
		return 2048
	}

	term := &terminal{
		meta:   Info{ID: "agent-wait-mu", Alive: true, Agent: json.RawMessage(`{"run":"r1","launch":"l1"}`)},
		replay: newRing(1024),
		vt:     newVT(),
		sess:   sess,
		exited: make(chan struct{}),
	}

	p1Err := make(chan error, 1)
	go func() {
		p1Err <- term.inputAgent("r1", "l1", bytes.Repeat([]byte("A"), 5<<10), true)
	}()
	select {
	case <-stalled:
	case <-time.After(2 * time.Second):
		t.Fatal("Paste1 never entered stall")
	}

	// Queue Paste2 on t.writeMu.LockContext ahead of the interrupt RPC.
	p2Started := make(chan struct{})
	p2Err := make(chan error, 1)
	go func() {
		close(p2Started)
		p2Err <- term.inputAgent("r1", "l1", bytes.Repeat([]byte("B"), 5<<10), true)
	}()
	<-p2Started
	time.Sleep(30 * time.Millisecond)

	start := time.Now()
	if err := term.inputAgent("r1", "l1", []byte("\x1b"), true); err != nil {
		t.Fatalf("interrupt Esc failed: %v", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("interrupt Esc waited %v behind waiting Paste2", elapsed)
	}
	if err := <-p1Err; !errors.Is(err, errInputInterrupted) {
		t.Fatalf("Paste1 err = %v, want errInputInterrupted", err)
	}
	if err := <-p2Err; !errors.Is(err, errInputInterrupted) {
		t.Fatalf("Paste2 err = %v, want errInputInterrupted", err)
	}
	waitForMockHCWrites(t, sess)
	writtenMu.Lock()
	got := append([]byte(nil), (*written)...)
	writtenMu.Unlock()
	if bytes.Contains(got, []byte("B")) {
		t.Fatalf("waiting Paste2 wrote bytes despite prior interrupt")
	}
	if !bytes.HasSuffix(got, []byte("\x1b")) {
		t.Fatalf("Esc not written at end; tail=%q", got[max(0, len(got)-8):])
	}
}

// R06: active multi-chunk writes (both echoing Agent writes where readBytes
// advances and unread < limit, and non-Agent writes > 64 KiB) check ctx.Err()
// and interruptSeq between chunks instead of continuing through all chunks.
func TestHCWriteInputInterChunkInterruptAndCancel(t *testing.T) {
	t.Run("echoing-agent-interrupt-between-chunks", func(t *testing.T) {
		sess, written, writtenMu, cleanup := newMockHCSessionForWriteTest(t)
		defer cleanup()

		prevUnread := unreadSlaveInput
		defer func() { unreadSlaveInput = prevUnread }()

		term := &terminal{
			meta:   Info{ID: "agent-echo-int", Alive: true, Agent: json.RawMessage(`{"run":"r1","launch":"l1"}`)},
			replay: newRing(1024),
			vt:     newVT(),
			sess:   sess,
			exited: make(chan struct{}),
		}
		var probes atomic.Int32
		unreadSlaveInput = func(int, string) int {
			if probes.Add(1) == 1 {
				// Simulate live echoing CLI + interrupt firing right after chunk 1.
				sess.readBytes.Add(128)
				term.signalInterrupt()
			}
			return 0
		}

		// Capture startIntSeq before unreadSlaveInput fires the interrupt.
		err := sess.WriteInputContext(context.Background(), term, bytes.Repeat([]byte("E"), 10<<10), true, 0, term.interruptSeq.Load(), nil)
		if !errors.Is(err, errInputInterrupted) {
			t.Fatalf("echoing agent paste err = %v, want errInputInterrupted", err)
		}
		writtenMu.Lock()
		n := len(*written)
		writtenMu.Unlock()
		if n != 0 {
			t.Fatalf("expected 0 bytes written when interrupt fired during first probe, got %d", n)
		}

		// Also verify interrupt firing AFTER chunk 1 with readBytes advancing stops before chunk 2.
		writtenMu.Lock()
		*written = nil
		writtenMu.Unlock()
		probes.Store(0)
		unreadSlaveInput = func(int, string) int {
			if probes.Add(1) == 2 {
				// Second probe is in chunk 1's settle loop (or chunk 2 pre-check):
				// echo output AND fire interrupt.
				sess.readBytes.Add(128)
				term.signalInterrupt()
			}
			return 0
		}
		err = sess.WriteInputContext(context.Background(), term, bytes.Repeat([]byte("E"), 10<<10), true, 0, term.interruptSeq.Load(), nil)
		if !errors.Is(err, errInputInterrupted) {
			t.Fatalf("echoing agent paste after chunk 1 err = %v, want errInputInterrupted", err)
		}
		writtenMu.Lock()
		n = len(*written)
		writtenMu.Unlock()
		if n != hcInputChunkBytes {
			t.Fatalf("wrote %d bytes after chunk-1 interrupt on echoing agent, want exactly 1 chunk (%d)", n, hcInputChunkBytes)
		}
	})

	t.Run("non-agent-multi-chunk-cancel-and-interrupt", func(t *testing.T) {
		sess, written, writtenMu, cleanup := newMockHCSessionForWriteTest(t)
		defer cleanup()

		term := &terminal{
			meta:   Info{ID: "plain-multi", Alive: true},
			replay: newRing(1024),
			vt:     newVT(),
			sess:   sess,
			exited: make(chan struct{}),
		}
		waitWritten := func(want int) int {
			deadline := time.Now().Add(time.Second)
			for time.Now().Before(deadline) {
				writtenMu.Lock()
				n := len(*written)
				writtenMu.Unlock()
				if n >= want {
					return n
				}
				time.Sleep(time.Millisecond)
			}
			writtenMu.Lock()
			defer writtenMu.Unlock()
			return len(*written)
		}

		ctx, cancel := context.WithCancel(context.Background())
		var checkCalls atomic.Int32
		err := sess.WriteInputContext(ctx, term, bytes.Repeat([]byte("N"), 3*hcPlainInputChunkBytes), true, 0, term.interruptSeq.Load(), func() error {
			if checkCalls.Add(1) == 1 {
				// Cancel during chunk 1 so chunk 2 sees ctx.Err() at loop top.
				cancel()
			}
			return nil
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("non-agent cancel err = %v, want context.Canceled", err)
		}
		if n := waitWritten(hcPlainInputChunkBytes); n != hcPlainInputChunkBytes {
			t.Fatalf("non-agent wrote %d bytes after chunk-1 cancel, want 1 chunk (%d)", n, hcPlainInputChunkBytes)
		}

		// Interrupt between non-agent chunks must also stop before chunk 2.
		writtenMu.Lock()
		*written = nil
		writtenMu.Unlock()
		checkCalls.Store(0)
		err = sess.WriteInputContext(context.Background(), term, bytes.Repeat([]byte("N"), 3*hcPlainInputChunkBytes), true, 0, term.interruptSeq.Load(), func() error {
			if checkCalls.Add(1) == 2 {
				term.signalInterrupt()
			}
			return nil
		})
		if !errors.Is(err, errInputInterrupted) {
			t.Fatalf("non-agent interrupt err = %v, want errInputInterrupted", err)
		}
		if n := waitWritten(hcPlainInputChunkBytes); n != hcPlainInputChunkBytes {
			t.Fatalf("non-agent wrote %d bytes after chunk-1 interrupt, want 1 chunk (%d)", n, hcPlainInputChunkBytes)
		}
	})
}

// R06: inputContext / inputAutoContext / inputAgentContext with an already-
// cancelled context must return ctx.Err() without spuriously calling
// signalInterrupt().
func TestInputContextCancelledDoesNotSignalInterrupt(t *testing.T) {
	term := &terminal{
		meta:   Info{ID: "agent-cancel-int", Alive: true, Agent: json.RawMessage(`{"run":"r1","launch":"l1"}`)},
		replay: newRing(1024),
		vt:     newVT(),
		exited: make(chan struct{}),
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	before := term.interruptSeq.Load()
	if err := term.inputContext(ctx, []byte("\x03")); !errors.Is(err, context.Canceled) {
		t.Fatalf("inputContext(canceled) = %v, want context.Canceled", err)
	}
	if err := term.inputAutoContext(ctx, []byte("\x1b")); !errors.Is(err, context.Canceled) {
		t.Fatalf("inputAutoContext(canceled) = %v, want context.Canceled", err)
	}
	if err := term.inputAgentContext(ctx, "r1", "l1", []byte("\x1b"), true); !errors.Is(err, context.Canceled) {
		t.Fatalf("inputAgentContext(canceled) = %v, want context.Canceled", err)
	}
	if got := term.interruptSeq.Load(); got != before {
		t.Fatalf("cancelled input*Context incremented interruptSeq from %d to %d", before, got)
	}
}

// R08: !t.meta.Alive must return errTerminalExited before chunk 1 (0 bytes
// written) and os.ErrClosed after chunk 1 (!firstChunk) in both !t.meta.Alive
// branches of WriteInputContext so partial writes classify as unknown instead
// of terminal_exited.
func TestHCWriteInputAliveFalseReturnsExitedErr(t *testing.T) {
	t.Run("before-chunk-1-returns-terminal-exited", func(t *testing.T) {
		sess, _, _, cleanup := newMockHCSessionForWriteTest(t)
		defer cleanup()

		term := &terminal{
			meta:   Info{ID: "agent-dead-0", Alive: false, Agent: json.RawMessage(`{"run":"r1","launch":"l1"}`)},
			replay: newRing(1024),
			vt:     newVT(),
			sess:   sess,
			exited: make(chan struct{}),
		}
		err := sess.WriteInput(term, bytes.Repeat([]byte("Z"), 5<<10), true, 0, nil)
		if !errors.Is(err, errTerminalExited) {
			t.Fatalf("Alive=false before chunk 1 = %v, want errTerminalExited", err)
		}
	})

	t.Run("after-chunk-1-top-of-loop-returns-err-closed", func(t *testing.T) {
		sess, _, _, cleanup := newMockHCSessionForWriteTest(t)
		defer cleanup()

		prevUnread := unreadSlaveInput
		defer func() { unreadSlaveInput = prevUnread }()

		term := &terminal{
			meta:   Info{ID: "agent-dead-1", Alive: true, Agent: json.RawMessage(`{"run":"r1","launch":"l1"}`)},
			replay: newRing(1024),
			vt:     newVT(),
			sess:   sess,
			exited: make(chan struct{}),
		}
		var probes atomic.Int32
		unreadSlaveInput = func(int, string) int {
			if probes.Add(1) == 2 {
				// Settle probe right after chunk 1 succeeded (firstChunk == false):
				// simulate waitLoop recording exit (t.meta.Alive = false, s.closed still false).
				term.mu.Lock()
				term.meta.Alive = false
				term.mu.Unlock()
				return 2048 // break settle loop immediately to hit chunk 2 top-of-loop check
			}
			return 0
		}
		err := sess.WriteInput(term, bytes.Repeat([]byte("Z"), 5<<10), true, 0, nil)
		if !errors.Is(err, os.ErrClosed) || errors.Is(err, errTerminalExited) {
			t.Fatalf("Alive=false after chunk 1 (top of loop) = %v, want os.ErrClosed (not errTerminalExited)", err)
		}
	})

	t.Run("after-chunk-1-post-probe-returns-err-closed", func(t *testing.T) {
		sess, _, _, cleanup := newMockHCSessionForWriteTest(t)
		defer cleanup()

		prevUnread := unreadSlaveInput
		defer func() { unreadSlaveInput = prevUnread }()

		term := &terminal{
			meta:   Info{ID: "agent-dead-2", Alive: true, Agent: json.RawMessage(`{"run":"r1","launch":"l1"}`)},
			replay: newRing(1024),
			vt:     newVT(),
			sess:   sess,
			exited: make(chan struct{}),
		}
		var probes atomic.Int32
		unreadSlaveInput = func(int, string) int {
			n := probes.Add(1)
			switch n {
			case 1:
				return 0 // chunk 1 pre-check
			case 2:
				return 2048 // break chunk 1 settle loop cleanly
			case 3:
				// Chunk 2 pre-check (runs outside t.mu): flip Alive=false while probe runs,
				// returning 0 < limit so execution hits the post-probe !t.meta.Alive branch.
				term.mu.Lock()
				term.meta.Alive = false
				term.mu.Unlock()
				return 0
			default:
				return 0
			}
		}
		err := sess.WriteInput(term, bytes.Repeat([]byte("Z"), 5<<10), true, 0, nil)
		if !errors.Is(err, os.ErrClosed) || errors.Is(err, errTerminalExited) {
			t.Fatalf("Alive=false after chunk 1 (post-probe) = %v, want os.ErrClosed (not errTerminalExited)", err)
		}
	})
}
