package events

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

type writeTestFeed struct {
	mu      sync.Mutex
	subs    map[*writeTestSub]struct{}
	closedN atomic.Int32
}

type writeTestSub struct {
	feed *writeTestFeed
	sink Sink
}

func (f *writeTestFeed) Open(_ Request, sink Sink) (Subscription, error) {
	s := &writeTestSub{feed: f, sink: sink}
	f.mu.Lock()
	if f.subs == nil {
		f.subs = map[*writeTestSub]struct{}{}
	}
	f.subs[s] = struct{}{}
	f.mu.Unlock()
	sink.Send([]byte(`{"type":"snapshot"}`))
	return s, nil
}

func (s *writeTestSub) Close() {
	s.feed.closedN.Add(1)
	s.feed.mu.Lock()
	delete(s.feed.subs, s)
	s.feed.mu.Unlock()
}

func (s *writeTestSub) Inbound(json.RawMessage) {}

func (f *writeTestFeed) emit(data []byte) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for s := range f.subs {
		if s.sink.Send(data) {
			n++
		}
	}
	return n
}

func (f *writeTestFeed) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.subs)
}

func dialRawEventsWS(t *testing.T, srv *httptest.Server) *websocket.Conn {
	t.Helper()
	host := strings.TrimPrefix(srv.URL, "http://")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, "ws://"+host+"/api/events", &websocket.DialOptions{
		HTTPHeader: http.Header{"Origin": {"http://" + host}},
	})
	if err != nil {
		t.Fatalf("dial websocket: %v", err)
	}
	ws.SetReadLimit(16 << 20)
	t.Cleanup(func() { ws.CloseNow() })
	return ws
}

// A stalled client that stops reading must trigger writeTimeout, cancel the
// connection, close the websocket via stopClose, and tear down all subscriptions.
func TestWriteLoopStalledWriteTimeoutTeardown(t *testing.T) {
	oldTimeout := writeTimeout
	writeTimeout = 80 * time.Millisecond
	// Registered before srv.Close/m.Close so LIFO cleanup restores writeTimeout
	// only after all handler goroutines have exited.
	t.Cleanup(func() { writeTimeout = oldTimeout })

	feed := &writeTestFeed{}
	m := New()
	m.Add("ui", feed, Options{Queue: 512})
	hm := http.NewServeMux()
	m.Register(hm)
	srv := httptest.NewServer(hm)
	t.Cleanup(srv.Close)
	t.Cleanup(m.Close)

	ws := dialRawEventsWS(t, srv)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := ws.Write(ctx, websocket.MessageText, []byte(`{"type":"subscribe","src":"ui","ws":"w1","sub":1}`)); err != nil {
		t.Fatalf("subscribe write: %v", err)
	}
	// Read the snapshot so the subscription is established.
	if _, _, err := ws.Read(ctx); err != nil {
		t.Fatalf("read snapshot: %v", err)
	}
	// Stop reading from the client socket and pump large payloads until the
	// kernel TCP send buffer fills and server ws.Write stalls past writeTimeout.
	payload := []byte(`{"pad":"` + strings.Repeat("a", 128<<10) + `"}`)
	deadline := time.Now().Add(5 * time.Second)
	for feed.count() > 0 && time.Now().Before(deadline) {
		feed.emit(payload)
		time.Sleep(5 * time.Millisecond)
	}
	if feed.count() != 0 || feed.closedN.Load() != 1 {
		t.Fatalf("stalled connection was not torn down: active=%d closed=%d", feed.count(), feed.closedN.Load())
	}
	// Verify server closed the connection on the client side as well.
	readCtx, readCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer readCancel()
	for {
		if _, _, err := ws.Read(readCtx); err != nil {
			break
		}
	}
}

// Steady-state writes reuse the per-connection timer/armed pair, and whenever
// a timer has already fired (!Stop()), conn.write discards both writeTimer and
// writeArmed so the next write allocates a fresh pair isolated from the stale
// callback.
func TestWriteStaleTimerDoesNotCancelFutureFrame(t *testing.T) {
	oldTimeout := writeTimeout
	t.Cleanup(func() { writeTimeout = oldTimeout })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Create a real loopback websocket pair.
	serverWSCh := make(chan *websocket.Conn, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		serverWSCh <- ws
		<-r.Context().Done()
	}))
	defer srv.Close()

	clientCtx, clientCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer clientCancel()
	clientWS, _, err := websocket.Dial(clientCtx, strings.Replace(srv.URL, "http://", "ws://", 1), nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	clientWS.SetReadLimit(1 << 20)
	defer clientWS.CloseNow()
	serverWS := <-serverWSCh
	defer serverWS.CloseNow()

	// Drain frames on the client once reading is enabled.
	resumeRead := make(chan struct{})
	var pauseRead atomic.Bool
	doneRead := make(chan struct{})
	go func() {
		defer close(doneRead)
		for {
			if pauseRead.Load() {
				<-resumeRead
			}
			if _, _, err := clientWS.Read(context.Background()); err != nil {
				return
			}
		}
	}()

	var resumeOnce sync.Once
	var cancelled atomic.Int32
	c := &conn{
		ws:  serverWS,
		ctx: ctx,
		cancel: func() {
			cancelled.Add(1)
			// Unblock the stalled write without closing the socket so c.write
			// completes and exercises the !Stop() discard path deterministically.
			resumeOnce.Do(func() { close(resumeRead) })
		},
	}
	defer func() {
		resumeOnce.Do(func() { close(resumeRead) })
		if c.writeTimer != nil {
			c.writeArmed.Store(false)
			c.writeTimer.Stop()
		}
	}()

	// Steady-state writes reuse the same timer and armed flag.
	if !c.write([]byte(`{"n":1}`)) {
		t.Fatal("first write failed")
	}
	firstTimer, firstArmed := c.writeTimer, c.writeArmed
	if firstTimer == nil || firstArmed == nil {
		t.Fatal("first write did not create timer/armed pair")
	}
	if !c.write([]byte(`{"n":2}`)) {
		t.Fatal("second write failed")
	}
	if c.writeTimer != firstTimer || c.writeArmed != firstArmed {
		t.Fatal("steady-state write did not reuse timer/armed pair")
	}

	// Pause client reads and pump writes with a short timeout until ws.Write
	// stalls long enough for the timer to fire (!Stop()), then verify both
	// writeTimer and writeArmed are discarded.
	pauseRead.Store(true)
	writeTimeout = 5 * time.Millisecond
	big := bytes.Repeat([]byte("x"), 256<<10)
	discarded := false
	for range 200 {
		if !c.write(big) {
			t.Fatal("write unexpectedly failed while cancel was non-closing")
		}
		if c.writeTimer == nil && c.writeArmed == nil {
			discarded = true
			break
		}
	}
	pauseRead.Store(false)
	resumeOnce.Do(func() { close(resumeRead) })
	writeTimeout = oldTimeout
	if !discarded {
		t.Fatal("expired timer was never discarded on !Stop()")
	}
	if firstArmed.Load() {
		t.Fatal("discarded armed flag remained true")
	}

	// Next write allocates a brand-new timer and armed flag, completely isolated
	// from the old callback.
	if !c.write([]byte(`{"n":3}`)) {
		t.Fatal("write after discard failed")
	}
	if c.writeTimer == nil || c.writeArmed == nil {
		t.Fatal("write after discard did not allocate fresh timer/armed pair")
	}
	if c.writeTimer == firstTimer || c.writeArmed == firstArmed {
		t.Fatal("write after discard reused discarded timer/armed pair")
	}
	if firstArmed.Load() {
		t.Fatal("old armed flag was mutated by new write")
	}

	clientWS.CloseNow()
	<-doneRead
}

// Control frames drained before any subscription exists hit c.list.Load() == nil
// and must not panic.
func TestWriteLoopControlFrameWithNilSubList(t *testing.T) {
	m := New()
	hm := http.NewServeMux()
	m.Register(hm)
	srv := httptest.NewServer(hm)
	t.Cleanup(srv.Close)
	t.Cleanup(m.Close)

	ws := dialRawEventsWS(t, srv)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	// Send malformed JSON before any subscription is added.
	if err := ws.Write(ctx, websocket.MessageText, []byte(`{bad`)); err != nil {
		t.Fatalf("write bad frame: %v", err)
	}
	_, data, err := ws.Read(ctx)
	if err != nil {
		t.Fatalf("read error frame: %v", err)
	}
	if !bytes.Contains(data, []byte(`"code":"invalid"`)) {
		t.Fatalf("unexpected error frame: %s", data)
	}
}

// assembleFrame grows buf geometrically up to maxRetainBuf (64 KiB) for normal
// frames, allocates a one-shot exact-sized slice for oversized frames without
// pinning or evicting the warm small buf, and stays 0-alloc in steady state.
func TestAssembleFrameOversizedNonPinning(t *testing.T) {
	prefix := []byte(`{"src":"ui","ws":"w1","sub":1,"data":`)
	var buf []byte

	// Warm up with a small frame.
	small := []byte(`{"type":"ping","n":1}`)
	var frame []byte
	buf, frame = assembleFrame(buf, prefix, small)
	wantSmall := string(prefix) + string(small) + "}"
	if string(frame) != wantSmall {
		t.Fatalf("small frame = %q, want %q", frame, wantSmall)
	}
	warmCap := cap(buf)
	if warmCap < len(wantSmall) || warmCap > maxRetainBuf {
		t.Fatalf("unexpected warm cap: %d", warmCap)
	}

	// Medium growth stays capped at maxRetainBuf.
	med := bytes.Repeat([]byte("m"), 40<<10)
	buf, frame = assembleFrame(buf, prefix, med)
	if len(frame) != len(prefix)+len(med)+1 {
		t.Fatalf("medium len = %d", len(frame))
	}
	if cap(buf) > maxRetainBuf {
		t.Fatalf("retained buf exceeded maxRetainBuf: %d > %d", cap(buf), maxRetainBuf)
	}
	retainedBeforeHuge := cap(buf)
	retainedPtrBeforeHuge := &buf[:cap(buf)][0]

	// Oversized frame (> 64 KiB) uses a one-shot buffer and does not replace or
	// evict the warm retained buf.
	huge := bytes.Repeat([]byte("h"), 2<<20)
	buf, frame = assembleFrame(buf, prefix, huge)
	wantHugeLen := len(prefix) + len(huge) + 1
	if len(frame) != wantHugeLen || cap(frame) != wantHugeLen {
		t.Fatalf("oversized frame len=%d cap=%d, want %d", len(frame), cap(frame), wantHugeLen)
	}
	if cap(buf) != retainedBeforeHuge || &buf[:cap(buf)][0] != retainedPtrBeforeHuge {
		t.Fatalf("oversized frame altered retained buf: cap %d -> %d", retainedBeforeHuge, cap(buf))
	}

	// Subsequent normal frame still reuses the warm retained buf with 0 allocs.
	allocs := testing.AllocsPerRun(100, func() {
		buf, frame = assembleFrame(buf, prefix, small)
	})
	if allocs != 0 {
		t.Fatalf("steady-state assembleFrame allocs = %.2f, want 0", allocs)
	}

	// Verify end-to-end delivery of an oversized frame followed by a small frame
	// through writeLoop.
	feed := &writeTestFeed{}
	m := New()
	m.Add("ui", feed, Options{Queue: 8})
	hm := http.NewServeMux()
	m.Register(hm)
	srv := httptest.NewServer(hm)
	t.Cleanup(srv.Close)
	t.Cleanup(m.Close)

	ws := dialRawEventsWS(t, srv)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := ws.Write(ctx, websocket.MessageText, []byte(`{"type":"subscribe","src":"ui","ws":"w1","sub":1}`)); err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	if _, _, err := ws.Read(ctx); err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	hugeJSON := []byte(`{"pad":"` + strings.Repeat("z", 256<<10) + `"}`)
	feed.emit(hugeJSON)
	feed.emit([]byte(`{"type":"after"}`))

	_, gotHuge, err := ws.Read(ctx)
	if err != nil {
		t.Fatalf("read huge: %v", err)
	}
	if !bytes.Contains(gotHuge, hugeJSON) {
		t.Fatalf("huge frame mismatch: len=%d", len(gotHuge))
	}
	_, gotSmall, err := ws.Read(ctx)
	if err != nil {
		t.Fatalf("read small: %v", err)
	}
	if !bytes.Contains(gotSmall, []byte(`"type":"after"`)) {
		t.Fatalf("small frame mismatch: %s", gotSmall)
	}
}

// Steady-state conn.write must perform zero heap allocations per frame (no
// per-frame context.WithTimeout, timer, or AfterFunc allocation).
func TestConnWriteZeroAllocsSteadyState(t *testing.T) {
	serverWSCh := make(chan *websocket.Conn, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		serverWSCh <- ws
		<-r.Context().Done()
	}))
	defer srv.Close()

	clientCtx, clientCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer clientCancel()
	clientWS, _, err := websocket.Dial(clientCtx, strings.Replace(srv.URL, "http://", "ws://", 1), nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer clientWS.CloseNow()
	serverWS := <-serverWSCh
	defer serverWS.CloseNow()

	doneRead := make(chan struct{})
	go func() {
		defer close(doneRead)
		for {
			if _, _, err := clientWS.Read(context.Background()); err != nil {
				return
			}
		}
	}()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := &conn{
		ws:     serverWS,
		ctx:    ctx,
		cancel: cancel,
	}
	c.stopClose = context.AfterFunc(ctx, func() { serverWS.CloseNow() })
	defer func() {
		c.stopClose()
		if c.writeTimer != nil {
			c.writeArmed.Store(false)
			c.writeTimer.Stop()
		}
	}()

	payload := []byte(`{"src":"ui","ws":"w1","sub":1,"data":{"type":"tick","n":42}}`)
	// Warm up timer and websocket write buffer.
	for range 5 {
		if !c.write(payload) {
			t.Fatal("warmup write failed")
		}
	}
	allocs := testing.AllocsPerRun(200, func() {
		if !c.write(payload) {
			t.Fatal("steady-state write failed")
		}
	})
	if allocs != 0 {
		t.Fatalf("steady-state conn.write allocs = %.2f, want 0", allocs)
	}

	clientWS.CloseNow()
	<-doneRead
}
