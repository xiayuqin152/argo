package mac

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"loom/internal/channel"
)

type gatedWriteConn struct {
	net.Conn
	match   []byte
	entered chan struct{}
	release chan struct{}
	failErr error
	once    sync.Once
}

func (c *gatedWriteConn) Write(p []byte) (int, error) {
	if len(c.match) > 0 && bytes.Contains(p, c.match) {
		c.once.Do(func() { close(c.entered) })
		<-c.release
		if c.failErr != nil {
			return 0, c.failErr
		}
	}
	return c.Conn.Write(p)
}

type hostEventStream struct {
	mu     sync.Mutex
	events []bool
	ch     chan bool
	done   chan struct{}
}

func watchHostEvents(t *testing.T, e *env) *hostEventStream {
	t.Helper()
	conn, _, err := e.dial("/api/mac/events", http.Header{"Authorization": {"Bearer " + testToken}})
	if err != nil {
		t.Fatal(err)
	}
	s := &hostEventStream{ch: make(chan bool, 128), done: make(chan struct{})}
	t.Cleanup(func() {
		conn.CloseNow()
		<-s.done
	})
	go func() {
		defer close(s.done)
		for {
			_, b, err := conn.Read(context.Background())
			if err != nil {
				return
			}
			var m struct {
				Type      string `json:"type"`
				Connected bool   `json:"connected"`
			}
			if json.Unmarshal(b, &m) == nil && m.Type == "host" {
				s.mu.Lock()
				s.events = append(s.events, m.Connected)
				s.mu.Unlock()
				select {
				case s.ch <- m.Connected:
				default:
				}
			}
		}
	}()
	return s
}

func (s *hostEventStream) waitNext(t *testing.T) bool {
	t.Helper()
	select {
	case v := <-s.ch:
		return v
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for host event")
		return false
	}
}

func (s *hostEventStream) snapshot() []bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]bool(nil), s.events...)
}

func openTestToMacChannel(t *testing.T, e *env, m *channel.Manager, name string, port int) {
	t.Helper()
	if _, err := m.Open(context.Background(), channel.Spec{Name: name, Kind: channel.ToMac, Port: port}); err != nil {
		t.Fatalf("open channel %s: %v", name, err)
	}
}

func sendChannelStats(t *testing.T, conn *websocket.Conn, stats ...channel.Stats) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := wsjson.Write(ctx, conn, map[string]any{"type": "channel-stats", "channels": stats}); err != nil {
		t.Fatalf("write channel-stats: %v", err)
	}
}

// Failure mode 1: disconnecting hsA followed immediately by hsB reconnecting
// and reporting ready channel-stats must never let hsA's disconnect callback
// or hostEvent invert channel.Manager or /api/mac/events state.
func TestHostDisconnectFastReconnectDoesNotInvertState(t *testing.T) {
	e := newEnv(t)
	m, err := channel.New(channel.Options{
		Dir:       filepath.Join(t.TempDir(), "channels"),
		Mac:       e.hub,
		Connected: e.hub.Connected,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Shutdown)

	blockDisconnect := make(chan struct{})
	inDisconnect := make(chan struct{})
	var blockOnce sync.Once
	var mu sync.Mutex
	var transitions []bool

	e.hub.opts.Channels = m.List
	e.hub.opts.ChannelStats = m.UpdateStats
	e.hub.opts.HostChanged = func(connected bool) {
		mu.Lock()
		transitions = append(transitions, connected)
		mu.Unlock()
		if !connected {
			blockOnce.Do(func() {
				close(inDisconnect)
				<-blockDisconnect
			})
		}
		m.HostChanged(connected)
	}

	events := watchHostEvents(t, e)
	if got := events.waitNext(t); got {
		t.Fatalf("initial host event = %v, want false", got)
	}

	replyOK := func(r request) map[string]any { return map[string]any{"result": map[string]any{}, "effect": "L0"} }
	hsA := e.host(replyOK)
	if got := events.waitNext(t); !got {
		t.Fatalf("hsA connect event = %v, want true", got)
	}
	openTestToMacChannel(t, e, m, "web", 3000)
	sendChannelStats(t, hsA.conn, channel.Stats{Name: "web", State: "ready", Conns: 2})
	waitFor(t, func() bool {
		list := m.List()
		return len(list) == 1 && list[0].State == "ready" && list[0].Conns == 2
	})

	// Drop hsA and hold inside its HostChanged(false) callback while hsB
	// reconnects immediately. callbackMu must serialize hsB's HostChanged(true)
	// strictly after hsA's HostChanged(false), and hsB's channel-stats must win.
	hsA.conn.CloseNow()
	select {
	case <-inDisconnect:
	case <-time.After(5 * time.Second):
		t.Fatal("hsA disconnect callback did not start")
	}
	if got := events.waitNext(t); got {
		t.Fatalf("hsA disconnect event = %v, want false", got)
	}

	hsBReady := make(chan *fakeHost, 1)
	go func() {
		hsBReady <- e.host(replyOK)
	}()
	if got := events.waitNext(t); !got {
		t.Fatalf("hsB reconnect event = %v, want true", got)
	}

	// Release hsA's disconnect callback; hsB must now run HostChanged(true) after it.
	close(blockDisconnect)
	hsB := <-hsBReady
	sendChannelStats(t, hsB.conn, channel.Stats{Name: "web", State: "ready", Conns: 3})
	waitFor(t, func() bool {
		list := m.List()
		return len(list) == 1 && list[0].State == "ready" && list[0].Conns == 3
	})

	// A late notifyHostDisconnected arriving after hsB is live must be ignored.
	e.hub.notifyHostDisconnected()

	list := m.List()
	if len(list) != 1 || list[0].State != "ready" || list[0].Conns != 3 {
		t.Fatalf("channel state corrupted after fast reconnect: %+v", list)
	}
	mu.Lock()
	gotTransitions := append([]bool(nil), transitions...)
	mu.Unlock()
	if !slices.Equal(gotTransitions, []bool{true, false, true}) {
		t.Fatalf("HostChanged order = %v, want [true false true]", gotTransitions)
	}
	if gotEvents := events.snapshot(); !slices.Equal(gotEvents, []bool{false, true, false, true}) {
		t.Fatalf("host events = %v, want [false true false true]", gotEvents)
	}
}

// Failure mode 2: a slow or failing initial snapshot write on hs1 after hs2
// replaces it must never emit a stale HostChanged(true) or stale connected:true
// hostEvent—neither when hs2 later disconnects nor while hs2 remains ready.
func TestHostSlowOrFailedInitialSnapshotAfterReplacementDoesNotClobberState(t *testing.T) {
	runCase := func(t *testing.T, failHS1 bool, disconnectHS2 bool) {
		e := newEnv(t)
		m, err := channel.New(channel.Options{
			Dir:       filepath.Join(t.TempDir(), "channels"),
			Mac:       e.hub,
			Connected: e.hub.Connected,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(m.Shutdown)

		var mu sync.Mutex
		var transitions []bool
		e.hub.opts.Channels = m.List
		e.hub.opts.ChannelStats = m.UpdateStats
		e.hub.opts.HostChanged = func(connected bool) {
			mu.Lock()
			transitions = append(transitions, connected)
			mu.Unlock()
			m.HostChanged(connected)
		}

		// Seed one open channel via a brief initial host, then disconnect cleanly.
		replyOK := func(r request) map[string]any { return map[string]any{"result": map[string]any{}, "effect": "L0"} }
		seed := e.host(replyOK)
		openTestToMacChannel(t, e, m, "web", 3001)
		seed.conn.CloseNow()
		waitFor(t, func() bool { return !e.hub.Connected() })
		waitFor(t, func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(transitions) == 2 && !transitions[1]
		})
		mu.Lock()
		transitions = nil
		mu.Unlock()

		events := watchHostEvents(t, e)
		if got := events.waitNext(t); got {
			t.Fatalf("initial host event = %v, want false", got)
		}

		// Connect hs1 through a dedicated net.Pipe whose Write stalls on the
		// initial channels snapshot frame.
		peer, server := net.Pipe()
		defer peer.Close()
		defer server.Close()
		entered := make(chan struct{})
		release := make(chan struct{})
		var releaseOnce sync.Once
		unblock := func() { releaseOnce.Do(func() { close(release) }) }
		defer unblock()
		var failErr error
		if failHS1 {
			failErr = errors.New("simulated snapshot write failure")
		}
		gated := &gatedWriteConn{
			Conn:    server,
			match:   []byte(`"type":"channels"`),
			entered: entered,
			release: release,
			failErr: failErr,
		}
		ln := make(heldHostListener, 1)
		ln <- gated
		hs1Served := make(chan struct{})
		srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer close(hs1Served)
			e.hub.serveHost(w, r)
		})}
		go srv.Serve(ln)
		defer srv.Close()

		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		tr := &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) { return peer, nil }}
		client1, _, err := websocket.Dial(ctx, "ws://mac.test/", &websocket.DialOptions{
			HTTPClient: &http.Client{Transport: tr},
			HTTPHeader: http.Header{"Authorization": {"Bearer " + testToken}},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer client1.CloseNow()
		// Drain client1 in background so a non-failing unblocked write completes.
		go func() {
			for {
				if _, _, err := client1.Read(context.Background()); err != nil {
					return
				}
			}
		}()

		select {
		case <-entered:
		case <-ctx.Done():
			t.Fatal("hs1 never entered initial channels snapshot write")
		}
		if got := events.waitNext(t); !got {
			t.Fatalf("hs1 install event = %v, want true", got)
		}

		// hs2 connects and replaces hs1 while hs1 is still blocked in hs1.write.
		hs2 := e.host(replyOK)
		if got := events.waitNext(t); !got {
			t.Fatalf("hs2 replace event = %v, want true", got)
		}
		sendChannelStats(t, hs2.conn, channel.Stats{Name: "web", State: "ready", Conns: 2})
		waitFor(t, func() bool {
			list := m.List()
			return len(list) == 1 && list[0].State == "ready" && list[0].Conns == 2
		})

		if disconnectHS2 {
			hs2.conn.CloseNow()
			if got := events.waitNext(t); got {
				t.Fatalf("hs2 disconnect event = %v, want false", got)
			}
			waitFor(t, func() bool {
				mu.Lock()
				defer mu.Unlock()
				return len(transitions) == 2 && !transitions[1]
			})
		}

		// Now unblock hs1's stalled initial snapshot write and wait for hs1's
		// serveHost goroutine to exit completely.
		unblock()
		if failHS1 {
			client1.CloseNow()
		}
		select {
		case <-hs1Served:
		case <-time.After(5 * time.Second):
			t.Fatal("hs1 serveHost did not exit")
		}

		// Drain a brief quiet window to ensure no stray host event arrives.
		select {
		case stray := <-events.ch:
			t.Fatalf("unexpected stray host event after hs1 exit: connected=%v", stray)
		case <-time.After(100 * time.Millisecond):
		}

		mu.Lock()
		gotTransitions := append([]bool(nil), transitions...)
		mu.Unlock()
		list := m.List()
		if disconnectHS2 {
			if e.hub.Connected() {
				t.Fatal("hub still reports Connected after hs2 disconnected")
			}
			if !slices.Equal(gotTransitions, []bool{true, false}) {
				t.Fatalf("HostChanged transitions = %v, want [true false]", gotTransitions)
			}
			if len(list) != 1 || list[0].State != "disconnected" {
				t.Fatalf("channel state after hs2 disconnect = %+v, want disconnected", list)
			}
		} else {
			if !e.hub.Connected() {
				t.Fatal("hub lost Connected state while hs2 is live")
			}
			if !slices.Equal(gotTransitions, []bool{true}) {
				t.Fatalf("HostChanged transitions = %v, want [true]", gotTransitions)
			}
			if len(list) != 1 || list[0].State != "ready" || list[0].Conns != 2 {
				t.Fatalf("hs1 clobbered live hs2 channel state: %+v", list)
			}
		}
	}

	t.Run("failed_write_after_replacement_and_disconnect", func(t *testing.T) {
		runCase(t, true, true)
	})
	t.Run("slow_write_after_replacement_while_new_host_ready", func(t *testing.T) {
		runCase(t, false, false)
	})
}

func TestStaleChannelStatsFromReplacedHostIgnored(t *testing.T) {
	e := newEnv(t)
	m, err := channel.New(channel.Options{
		Dir:       filepath.Join(t.TempDir(), "channels"),
		Mac:       e.hub,
		Connected: e.hub.Connected,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Shutdown)
	e.hub.opts.Channels = m.List
	e.hub.opts.ChannelStats = m.UpdateStats
	e.hub.opts.HostChanged = m.HostChanged

	replyOK := func(r request) map[string]any { return map[string]any{"result": map[string]any{}, "effect": "L0"} }
	hs1 := e.host(replyOK)
	openTestToMacChannel(t, e, m, "web", 3002)
	e.hub.mu.Lock()
	oldHost := e.hub.host
	e.hub.mu.Unlock()

	hs2 := e.host(replyOK)
	defer hs2.conn.CloseNow()
	hs1.conn.CloseNow()
	waitFor(t, func() bool {
		list := m.List()
		return len(list) == 1 && list[0].State == "restoring"
	})

	// A stale channel-stats call from the replaced host must be dropped.
	e.hub.notifyChannelStats(oldHost, []channel.Stats{{Name: "web", State: "ready", Conns: 9}})
	list := m.List()
	if len(list) != 1 || list[0].State != "restoring" || list[0].Conns != 0 {
		t.Fatalf("stale stats overwrote restoring state: %+v", list)
	}
}

func TestHostEventsAndCallbacksConcurrentReconnectStress(t *testing.T) {
	e := newEnv(t)
	m, err := channel.New(channel.Options{
		Dir:       filepath.Join(t.TempDir(), "channels"),
		Mac:       e.hub,
		Connected: e.hub.Connected,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Shutdown)

	var activeCallbacks atomic.Int32
	var overlap atomic.Bool
	enter := func() {
		if activeCallbacks.Add(1) > 1 {
			overlap.Store(true)
		}
	}
	leave := func() {
		activeCallbacks.Add(-1)
	}

	e.hub.opts.Channels = m.List
	e.hub.opts.HostChanged = func(connected bool) {
		enter()
		defer leave()
		// Exercise callbackMu -> h.mu lock order.
		_ = e.hub.Connected()
		m.HostChanged(connected)
	}
	e.hub.opts.ChannelStats = func(stats []channel.Stats) {
		enter()
		defer leave()
		_ = e.hub.Connected()
		m.UpdateStats(stats)
	}

	replyOK := func(r request) map[string]any { return map[string]any{"result": map[string]any{}, "effect": "L0"} }
	first := e.host(replyOK)
	openTestToMacChannel(t, e, m, "web", 3003)
	first.conn.CloseNow()
	waitFor(t, func() bool { return !e.hub.Connected() })

	pages := []*hostEventStream{watchHostEvents(t, e), watchHostEvents(t, e)}
	for _, p := range pages {
		_ = p.waitNext(t)
	}

	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			header := http.Header{"Authorization": {"Bearer " + testToken}}
			conn, _, err := e.dial("/api/mac/host", header)
			if err != nil {
				return
			}
			go func() {
				for {
					if _, _, err := conn.Read(context.Background()); err != nil {
						return
					}
				}
			}()
			_ = wsjson.Write(context.Background(), conn, map[string]any{
				"type":     "channel-stats",
				"channels": []channel.Stats{{Name: "web", State: "ready", Conns: 1}},
			})
			time.Sleep(5 * time.Millisecond)
			_ = conn.Close(websocket.StatusNormalClosure, "")
		}()
	}
	// Subscribe late pages concurrently while hosts churn.
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			conn, _, err := e.dial("/api/mac/events", http.Header{"Authorization": {"Bearer " + testToken}})
			if err != nil {
				return
			}
			ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
			defer cancel()
			for {
				if _, _, err := conn.Read(ctx); err != nil && !errors.Is(err, io.EOF) {
					break
				}
			}
			conn.CloseNow()
		}()
	}
	wg.Wait()

	if overlap.Load() {
		t.Fatal("HostChanged and ChannelStats overlapped without callbackMu serialization")
	}

	// Settle on a final live host and verify every subscriber and channel.Manager agree.
	finalHost := e.host(replyOK)
	sendChannelStats(t, finalHost.conn, channel.Stats{Name: "web", State: "ready", Conns: 4})
	waitFor(t, func() bool {
		list := m.List()
		return len(list) == 1 && list[0].State == "ready" && list[0].Conns == 4
	})
	for i, p := range pages {
		waitFor(t, func() bool {
			ev := p.snapshot()
			return len(ev) > 0 && ev[len(ev)-1]
		})
		if ev := p.snapshot(); !ev[len(ev)-1] {
			t.Fatalf("page %d ended on %v while final host is connected", i, ev)
		}
	}

	// Disconnect final host and verify everyone settles back to disconnected.
	finalHost.conn.CloseNow()
	waitFor(t, func() bool {
		list := m.List()
		return !e.hub.Connected() && len(list) == 1 && list[0].State == "disconnected"
	})
	for _, p := range pages {
		waitFor(t, func() bool {
			ev := p.snapshot()
			return len(ev) > 0 && !ev[len(ev)-1]
		})
	}
}
