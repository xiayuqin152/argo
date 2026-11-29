package events_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"loom/internal/auth"
	"loom/internal/events"
	"loom/internal/events/eventstest"
)

const token = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// fakeFeed is a feed with one snapshot per workspace and test-driven live messages.
type fakeFeed struct {
	name string

	mu       sync.Mutex
	subs     map[*fakeSub]struct{}
	order    []string // "open:ws" / "close:ws", in call order
	refuse   map[string]error
	inbound  chan string
	closedN  atomic.Int32
	snapshot func(ws string) [][]byte
}

type fakeSub struct {
	f      *fakeFeed
	ws     string
	sink   events.Sink
	closed atomic.Bool
}

func newFeed(name string) *fakeFeed {
	return &fakeFeed{name: name, subs: map[*fakeSub]struct{}{}, refuse: map[string]error{}, inbound: make(chan string, 64),
		snapshot: func(ws string) [][]byte { return [][]byte{[]byte(fmt.Sprintf(`{"type":"snapshot","of":%q}`, ws))} }}
}

func (f *fakeFeed) Open(req events.Request, sink events.Sink) (events.Subscription, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.refuse[req.WS]; err != nil {
		return nil, err
	}
	s := &fakeSub{f: f, ws: req.WS, sink: sink}
	f.subs[s] = struct{}{}
	f.order = append(f.order, "open:"+req.WS)
	for _, b := range f.snapshot(req.WS) {
		sink.Send(b)
	}
	return s, nil
}

func (s *fakeSub) Close() {
	if s.closed.Swap(true) {
		panic("Close called twice")
	}
	s.f.closedN.Add(1)
	s.f.mu.Lock()
	delete(s.f.subs, s)
	s.f.order = append(s.f.order, "close:"+s.ws)
	s.f.mu.Unlock()
}

func (s *fakeSub) Inbound(data json.RawMessage) { s.f.inbound <- s.ws + ":" + string(data) }

// emit queues data on every subscription of ws and returns how many took it.
func (f *fakeFeed) emit(ws string, data string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for s := range f.subs {
		if s.ws == ws && s.sink.Send([]byte(data)) {
			n++
		}
	}
	return n
}

func (f *fakeFeed) count() int { f.mu.Lock(); defer f.mu.Unlock(); return len(f.subs) }

func (f *fakeFeed) log() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.order...)
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !cond(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timeout waiting for %s", what)
		}
	}
}

type env struct {
	mux  *events.Mux
	srv  *httptest.Server
	host string
}

func newEnv(t *testing.T, feeds map[string]*fakeFeed, opts map[string]events.Options) *env {
	t.Helper()
	m := events.New()
	for name, f := range feeds {
		m.Add(name, f, opts[name])
	}
	hm := http.NewServeMux()
	m.Register(hm)
	srv := httptest.NewServer(auth.New(token, auth.MemorySessions(token)).Wrap(hm))
	t.Cleanup(srv.Close)
	t.Cleanup(m.Close)
	return &env{mux: m, srv: srv, host: strings.TrimPrefix(srv.URL, "http://")}
}

func (e *env) dial(t *testing.T) *eventstest.Client {
	t.Helper()
	return eventstest.Dial(t, e.host, eventstest.Header(e.host, token), nil)
}

func snapshotOf(t *testing.T, f eventstest.Frame) string {
	t.Helper()
	var d struct{ Of string }
	if err := json.Unmarshal(f.Data, &d); err != nil {
		t.Fatal(err)
	}
	return d.Of
}

func TestSubscribeSendsSnapshotThenLiveWithSourceAndWorkspace(t *testing.T) {
	ui := newFeed("ui")
	e := newEnv(t, map[string]*fakeFeed{"ui": ui}, nil)
	c := e.dial(t)
	sub := c.Subscribe("ui", "w1", nil)
	snap := c.Next(3 * time.Second)
	if snap.Src != "ui" || snap.WS != "w1" || snap.Sub != sub || snap.Type != "" || snapshotOf(t, snap) != "w1" {
		t.Fatalf("snapshot %+v %s", snap, snap.Data)
	}
	if n := ui.emit("w1", `{"type":"live","n":1}`); n != 1 {
		t.Fatalf("emit reached %d", n)
	}
	live := c.Next(3 * time.Second)
	if live.Src != "ui" || live.WS != "w1" || live.Sub != sub || string(live.Data) != `{"type":"live","n":1}` {
		t.Fatalf("live %+v %s", live, live.Data)
	}
}

func TestSnapshotComesBeforeLiveMessages(t *testing.T) {
	f := newFeed("watch")
	f.snapshot = func(ws string) [][]byte {
		// Live traffic starts the moment the subscription exists.
		go func() {
			for i := range 20 {
				f.emit(ws, fmt.Sprintf(`{"type":"live","n":%d}`, i))
			}
		}()
		return [][]byte{[]byte(`{"type":"snapshot","of":"w1"}`)}
	}
	e := newEnv(t, map[string]*fakeFeed{"watch": f}, nil)
	c := e.dial(t)
	c.Subscribe("watch", "w1", nil)
	if first := c.Next(3 * time.Second); first.DataType() != "snapshot" {
		t.Fatalf("first frame %s", first.Data)
	}
}

// The page's recovery after a lost connection: the old connection's
// subscriptions are released, and a new connection that subscribes every feed
// again starts each one with its current snapshot (not with what the old
// connection last saw).
func TestReconnectSubscribesEveryFeedAgainWithFreshSnapshots(t *testing.T) {
	feeds := map[string]*fakeFeed{"ui": newFeed("ui"), "bridge": newFeed("bridge"), "watch": newFeed("watch")}
	var gen atomic.Int32
	for name, f := range feeds {
		f.snapshot = func(ws string) [][]byte {
			return [][]byte{[]byte(fmt.Sprintf(`{"type":"snapshot","of":%q,"gen":%d,"feed":%q}`, ws, gen.Load(), name))}
		}
	}
	e := newEnv(t, feeds, nil)
	first := e.dial(t)
	for name := range feeds {
		first.Subscribe(name, "w1", nil)
	}
	for range feeds {
		if f := first.Next(5 * time.Second); f.WS != "w1" || f.DataType() != "snapshot" {
			t.Fatalf("first connection: %+v", f)
		}
	}
	// the connection is lost; the feeds' state moves on while the page is away
	first.Conn.CloseNow()
	for name, f := range feeds {
		waitFor(t, name+" released", func() bool { return f.count() == 0 })
	}
	gen.Store(1)

	second := e.dial(t)
	for name := range feeds {
		second.Subscribe(name, "w1", nil)
	}
	got := map[string]bool{}
	for range feeds {
		f := second.Next(5 * time.Second)
		var d struct {
			Gen  int
			Feed string
		}
		if err := json.Unmarshal(f.Data, &d); err != nil {
			t.Fatal(err)
		}
		if f.WS != "w1" || f.Src != d.Feed || d.Gen != 1 {
			t.Fatalf("second connection got a stale or foreign snapshot: %+v data=%s", f, f.Data)
		}
		got[f.Src] = true
	}
	if len(got) != len(feeds) {
		t.Fatalf("snapshots for %v, want every feed", got)
	}
	for name, f := range feeds {
		if f.count() != 1 {
			t.Fatalf("%s: %d subscriptions after the reconnect, want 1", name, f.count())
		}
	}
}

func TestUnsubscribeStopsFramesAndClosesOnce(t *testing.T) {
	ui := newFeed("ui")
	e := newEnv(t, map[string]*fakeFeed{"ui": ui}, nil)
	c := e.dial(t)
	c.Subscribe("ui", "w1", nil)
	c.Next(3 * time.Second)
	c.Unsubscribe("ui")
	waitFor(t, "close", func() bool { return ui.closedN.Load() == 1 })
	if n := ui.emit("w1", `{"type":"late"}`); n != 0 {
		t.Fatalf("a closed subscription took %d messages", n)
	}
	c.Quiet(200 * time.Millisecond)
	c.Unsubscribe("ui") // nothing to do, nothing breaks
	c.Subscribe("ui", "w1", nil)
	if f := c.Next(3 * time.Second); snapshotOf(t, f) != "w1" {
		t.Fatalf("subscribing again: %+v", f)
	}
}

func TestSubscribingAgainSwitchesWorkspaceAndOpensNewBeforeClosingOld(t *testing.T) {
	watch := newFeed("watch")
	e := newEnv(t, map[string]*fakeFeed{"watch": watch}, nil)
	c := e.dial(t)
	c.Subscribe("watch", "A", nil)
	if snapshotOf(t, c.Next(3*time.Second)) != "A" {
		t.Fatal("A snapshot")
	}
	c.Subscribe("watch", "B", nil)
	got := c.Next(3 * time.Second)
	if got.WS != "B" || snapshotOf(t, got) != "B" {
		t.Fatalf("after switching: %+v %s", got, got.Data)
	}
	waitFor(t, "A closed", func() bool { return watch.closedN.Load() == 1 })
	if log := strings.Join(watch.log(), ","); log != "open:A,open:B,close:A" {
		t.Fatalf("order %s: the new subscription must open before the old one closes", log)
	}
	if n := watch.emit("A", `{"type":"stale"}`); n != 0 {
		t.Fatal("A still takes messages")
	}
	watch.emit("B", `{"type":"live"}`)
	if f := c.Next(3 * time.Second); f.WS != "B" || f.DataType() != "live" {
		t.Fatalf("live after switching: %+v", f)
	}
	// Switching back is a new subscription with a fresh snapshot.
	c.Subscribe("watch", "A", nil)
	if f := c.Next(3 * time.Second); f.WS != "A" || snapshotOf(t, f) != "A" {
		t.Fatalf("A again: %+v", f)
	}
}

func TestFramesOfOneFeedNeverReachAnotherFeed(t *testing.T) {
	ui, bridge := newFeed("ui"), newFeed("bridge")
	e := newEnv(t, map[string]*fakeFeed{"ui": ui, "bridge": bridge}, nil)
	c := e.dial(t)
	c.Subscribe("ui", "w1", nil)
	c.Subscribe("bridge", "w2", nil)
	seen := map[string]string{}
	for range 2 {
		f := c.Next(3 * time.Second)
		seen[f.Src] = f.WS
	}
	if seen["ui"] != "w1" || seen["bridge"] != "w2" {
		t.Fatalf("snapshots tagged %v", seen)
	}
	c.Unsubscribe("bridge")
	waitFor(t, "bridge closed", func() bool { return bridge.closedN.Load() == 1 })
	ui.emit("w1", `{"type":"still"}`)
	if f := c.Next(3 * time.Second); f.Src != "ui" || f.DataType() != "still" {
		t.Fatalf("ui after bridge left: %+v", f)
	}
}

// A page message only reaches the subscription that still names its
// workspace. Every refusal names the message by the page's id (BG139-01), so
// the page can hand it back to its feed instead of losing it: written for a
// workspace the page left, after the feed ended the subscription (its end
// frame still on the way), with no subscription, or too large.
func TestPageMessagesOnlyReachTheSubscriptionsCurrentWorkspace(t *testing.T) {
	bridge := newFeed("bridge")
	e := newEnv(t, map[string]*fakeFeed{"bridge": bridge}, map[string]events.Options{"bridge": {MaxInbound: 1 << 10}})
	c := e.dial(t)
	c.Subscribe("bridge", "A", nil)
	c.Next(3 * time.Second)
	c.SendID("bridge", "A", 1, map[string]any{"type": "open"})
	select {
	case got := <-bridge.inbound:
		if got != `A:{"type":"open"}` {
			t.Fatalf("inbound %s", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("message for A was not delivered")
	}
	refusal := func(what string, id uint64, code string) {
		t.Helper()
		for {
			f := c.Next(3 * time.Second)
			if f.Src == "bridge" && f.Type == "error" && f.ID == id {
				if f.Code != code {
					t.Fatalf("%s: %+v, want %s", what, f, code)
				}
				return
			}
			if f.Src == "bridge" && f.Type == "error" && f.Code == events.CodeStale {
				t.Fatalf("%s: a refusal without the message's id: %+v", what, f)
			}
		}
	}
	c.SendID("bridge", "A", 2, map[string]any{"type": "open", "pad": strings.Repeat("x", 2<<10)})
	refusal("too large", 2, events.CodeInvalid)
	c.Subscribe("bridge", "B", nil)
	c.Next(3 * time.Second)
	// A message the page wrote for A before it noticed the switch.
	c.SendID("bridge", "A", 3, map[string]any{"type": "open", "path": "/etc/passwd"})
	refusal("another workspace", 3, events.CodeStale)
	// The feed ends B; the page writes before it reads the end frame.
	bridge.mu.Lock()
	for sub := range bridge.subs {
		sub.sink.End(events.CodeOverflow, "ended")
	}
	bridge.mu.Unlock()
	c.SendID("bridge", "B", 4, map[string]any{"type": "open"})
	refusal("ended subscription", 4, events.CodeStale)
	// No subscription at all.
	c.Unsubscribe("bridge")
	c.SendID("bridge", "B", 5, map[string]any{"type": "open"})
	refusal("no subscription", 5, events.CodeStale)
	select {
	case got := <-bridge.inbound:
		t.Fatalf("a refused message was handled: %s", got)
	case <-time.After(150 * time.Millisecond):
	}
}

func TestBadFramesGetAnErrorAndTheConnectionStaysUsable(t *testing.T) {
	ui := newFeed("ui")
	e := newEnv(t, map[string]*fakeFeed{"ui": ui}, map[string]events.Options{"ui": {MaxInbound: 128}})
	c := e.dial(t)
	check := func(what string, send func(), src, code string) {
		t.Helper()
		send()
		f := c.Next(3 * time.Second)
		if f.Type != "error" || f.Code != code || f.Src != src {
			t.Fatalf("%s: got %+v", what, f)
		}
	}
	check("not json", func() { c.SendRaw([]byte(`{`)) }, "", events.CodeInvalid)
	check("unknown feed", func() { c.Subscribe("nope", "w1", nil) }, "nope", events.CodeUnsupported)
	check("no workspace", func() { c.Subscribe("ui", "", nil) }, "ui", events.CodeInvalid)
	check("unknown type", func() { c.SendRaw([]byte(`{"type":"explode","src":"ui","ws":"w1"}`)) }, "ui", events.CodeInvalid)
	check("data for an unknown feed", func() { c.Send("nope", "w1", map[string]any{}) }, "nope", events.CodeUnsupported)
	// sub numbers the page's subscriptions (U082: no frame without one). A
	// bad one is refused like a missing ws, and the page no longer wants the
	// subscription it meant to replace.
	check("no sub", func() { c.SendRaw([]byte(`{"type":"subscribe","src":"ui","ws":"w1"}`)) }, "ui", events.CodeInvalid)
	for _, bad := range []any{nil, 0, -1, 1.5, "1", json.Number("18446744073709551616")} {
		c.Subscribe("ui", "w1", nil)
		c.Next(3 * time.Second)
		check(fmt.Sprintf("sub %v", bad), func() { c.Subscribe("ui", "w1", map[string]any{"sub": bad}) }, "ui", events.CodeInvalid)
		waitFor(t, "replaced subscription closed", func() bool { return ui.count() == 0 })
	}
	c.Subscribe("ui", "w1", nil)
	c.Next(3 * time.Second)
	check("oversized message", func() { c.Send("ui", "w1", map[string]any{"pad": strings.Repeat("x", 300)}) }, "ui", events.CodeInvalid)
	select {
	case got := <-ui.inbound:
		t.Fatalf("oversized message delivered: %.40s", got)
	default:
	}
	c.Send("ui", "w1", map[string]any{"type": "present"})
	select {
	case <-ui.inbound:
	case <-time.After(3 * time.Second):
		t.Fatal("connection stopped working after the bad frames")
	}
}

func TestRefusedSubscriptionCodesAndOldOneIsClosed(t *testing.T) {
	f := newFeed("watch")
	f.refuse["gone"] = events.Errorf(events.CodeNotFound, "没有这个工作区")
	f.refuse["other"] = events.Errorf(events.CodeForbidden, "拒绝访问")
	f.refuse["cant"] = events.Errorf(events.CodeUnavailable, "文件监听不可用")
	f.refuse["boom"] = fmt.Errorf("disk on fire")
	e := newEnv(t, map[string]*fakeFeed{"watch": f}, nil)
	c := e.dial(t)
	for ws, code := range map[string]string{"gone": events.CodeNotFound, "other": events.CodeForbidden, "cant": events.CodeUnavailable, "boom": events.CodeInternal} {
		c.Subscribe("watch", "ok", nil)
		c.Next(3 * time.Second)
		sub := c.Subscribe("watch", ws, nil)
		e := c.NextError("watch", 3*time.Second)
		if e.Code != code || e.WS != ws || e.Sub != sub || e.Error == "" {
			t.Fatalf("%s: %+v", ws, e)
		}
		// The page asked for another scope: the old subscription is no longer wanted.
		waitFor(t, "old subscription closed", func() bool { return f.count() == 0 })
		if strings.Contains(e.Error, "disk on fire") != (code == events.CodeInternal) {
			t.Fatalf("%s: error text %q", ws, e.Error)
		}
	}
}

func TestSubscriptionsAreOwnedByTheirConnection(t *testing.T) {
	ui := newFeed("ui")
	e := newEnv(t, map[string]*fakeFeed{"ui": ui}, nil)
	a, b := e.dial(t), e.dial(t)
	a.Subscribe("ui", "w1", nil)
	b.Subscribe("ui", "w1", nil)
	a.Next(3 * time.Second)
	b.Next(3 * time.Second)
	if ui.count() != 2 {
		t.Fatalf("%d subscriptions", ui.count())
	}
	a.Conn.CloseNow()
	waitFor(t, "a's subscription closed", func() bool { return ui.count() == 1 })
	ui.emit("w1", `{"type":"live"}`)
	if f := b.Next(3 * time.Second); f.DataType() != "live" {
		t.Fatalf("b: %+v", f)
	}
	// A new connection is a new window: it gets a fresh snapshot of everything it asks for.
	c := e.dial(t)
	c.Subscribe("ui", "w1", nil)
	if f := c.Next(3 * time.Second); f.DataType() != "snapshot" {
		t.Fatalf("reconnect snapshot: %+v", f)
	}
	b.Conn.CloseNow()
	c.Conn.CloseNow()
	waitFor(t, "all closed", func() bool { return ui.count() == 0 })
}

func TestAuthAndOriginGuardTheEndpoint(t *testing.T) {
	e := newEnv(t, map[string]*fakeFeed{"ui": newFeed("ui")}, nil)
	for name, h := range map[string]http.Header{
		"no token":     {"Origin": {"http://" + e.host}},
		"wrong token":  {"Origin": {"http://" + e.host}, "Authorization": {"Bearer " + strings.Repeat("0", 64)}},
		"cross origin": {"Origin": {"http://evil.example"}, "Authorization": {"Bearer " + token}},
		"no origin":    {"Authorization": {"Bearer " + token}},
	} {
		c, resp, err := eventstest.TryDial(e.host, h, nil)
		if err == nil {
			c.Conn.CloseNow()
			t.Fatalf("%s: accepted", name)
		}
		if resp == nil || (resp.StatusCode != http.StatusUnauthorized && resp.StatusCode != http.StatusForbidden) {
			t.Fatalf("%s: %v %v", name, resp, err)
		}
	}
	// The mux itself refuses a foreign origin even without the guard.
	hm := http.NewServeMux()
	m := events.New()
	m.Register(hm)
	bare := httptest.NewServer(hm)
	defer bare.Close()
	host := strings.TrimPrefix(bare.URL, "http://")
	if c, resp, err := eventstest.TryDial(host, http.Header{"Origin": {"http://evil.example"}}, nil); err == nil || resp == nil || resp.StatusCode != http.StatusForbidden {
		if c != nil {
			c.Conn.CloseNow()
		}
		t.Fatalf("bare mux, cross origin: %v %v", resp, err)
	}
}

// A feed that outruns the page ends alone; the connection and the other feeds go on.
func TestOverflowEndsOnlyThatFeed(t *testing.T) {
	flood, calm := newFeed("flood"), newFeed("calm")
	e := newEnv(t, map[string]*fakeFeed{"flood": flood, "calm": calm}, map[string]events.Options{"flood": {Queue: 4}})
	c := e.dial(t)
	c.Subscribe("flood", "w1", nil)
	c.Subscribe("calm", "w1", nil)
	c.Next(3 * time.Second)
	c.Next(3 * time.Second)
	// The page stops reading; the feed produces until the queue is full.
	c.Pause()
	big := `{"type":"big","pad":"` + strings.Repeat("x", 256<<10) + `"}`
	refused := false
	for i := 0; i < 400 && !refused; i++ {
		if flood.emit("w1", big) == 0 {
			refused = true
		}
	}
	if !refused {
		t.Fatal("the queue never filled")
	}
	// The page reads again: it sees the flood's end, and the calm feed still works.
	c.Resume()
	var end eventstest.Frame
	for {
		f := c.Next(10 * time.Second)
		if f.Src == "flood" && f.Type == "error" {
			end = f
			break
		}
	}
	if end.Code != events.CodeOverflow {
		t.Fatalf("flood ended with %+v", end)
	}
	waitFor(t, "flood closed", func() bool { return flood.closedN.Load() == 1 })
	calm.emit("w1", `{"type":"still-here"}`)
	if f := c.NextData("calm", "still-here", 10*time.Second); f.WS != "w1" {
		t.Fatalf("calm %+v", f)
	}
	if calm.closedN.Load() != 0 || c.Closed() {
		t.Fatal("the connection or the calm feed was ended by the flood")
	}
	// Subscribing again is how the page recovers: a fresh snapshot.
	c.Subscribe("flood", "w1", nil)
	if f := c.NextData("flood", "snapshot", 10*time.Second); snapshotOf(t, f) != "w1" {
		t.Fatalf("resubscribed: %+v", f)
	}
}

// One feed's backlog of big messages delays another feed by about one
// message, not by the whole backlog.
func TestBacklogOnOneFeedDoesNotHoldBackAnother(t *testing.T) {
	bridge, ui := newFeed("bridge"), newFeed("ui")
	e := newEnv(t, map[string]*fakeFeed{"bridge": bridge, "ui": ui}, map[string]events.Options{"bridge": {Queue: 256}})
	c := e.dial(t)
	c.Subscribe("bridge", "w1", nil)
	c.Subscribe("ui", "w1", nil)
	c.Next(3 * time.Second)
	c.Next(3 * time.Second)
	// The page is not reading: bridge frames fill the socket, then its queue.
	c.Pause()
	big := `{"type":"big","pad":"` + strings.Repeat("x", 256<<10) + `"}`
	queued := 0
	for i := 0; i < 256; i++ {
		if bridge.emit("w1", big) == 0 {
			break
		}
		queued++
	}
	// Wait for the writer to stall on the full socket before the ui event.
	time.Sleep(300 * time.Millisecond)
	ui.emit("w1", `{"type":"ui-event"}`)
	// The page reads everything: count bridge frames before and after the ui event.
	c.Resume()
	before, after, seenUI := 0, 0, false
	for {
		f, err := c.TryNext(2 * time.Second)
		if err != nil {
			break
		}
		switch {
		case f.Src == "ui" && f.DataType() == "ui-event":
			seenUI = true
		case f.Src == "bridge" && !seenUI:
			before++
		case f.Src == "bridge":
			after++
		}
	}
	if !seenUI {
		t.Fatal("the ui event never arrived")
	}
	t.Logf("queued %d bridge frames; %d arrived before the ui event, %d after", queued, before, after)
	if after < 20 {
		t.Fatalf("ui event waited behind the bridge backlog: %d frames before it, %d after (queued %d)", before, after, queued)
	}
}

func TestMuxCloseEndsConnectionsAndSubscriptions(t *testing.T) {
	ui := newFeed("ui")
	e := newEnv(t, map[string]*fakeFeed{"ui": ui}, nil)
	c := e.dial(t)
	c.Subscribe("ui", "w1", nil)
	c.Next(3 * time.Second)
	e.mux.Close()
	waitFor(t, "subscription closed", func() bool { return ui.count() == 0 })
	if _, err := c.TryNext(3 * time.Second); err == nil {
		t.Fatal("frame after Close")
	}
	if c2, _, err := eventstest.TryDial(e.host, eventstest.Header(e.host, token), nil); err == nil {
		// The upgrade may complete before the mux refuses; it must end at once.
		if _, err := c2.TryNext(2 * time.Second); err == nil {
			t.Fatal("a closed mux served a connection")
		}
	}
}

func TestEndFromTheFeedTellsThePageAndClosesTheSubscription(t *testing.T) {
	ui := newFeed("ui")
	e := newEnv(t, map[string]*fakeFeed{"ui": ui}, nil)
	c := e.dial(t)
	sub := c.Subscribe("ui", "w1", nil)
	c.Next(3 * time.Second)
	ui.mu.Lock()
	var s *fakeSub
	for s = range ui.subs {
	}
	ui.mu.Unlock()
	s.sink.End(events.CodeEnded, "桥接已关闭")
	s.sink.End(events.CodeEnded, "again") // idempotent
	f := c.NextError("ui", 3*time.Second)
	if f.Code != events.CodeEnded || f.Sub != sub || f.Error != "桥接已关闭" {
		t.Fatalf("%+v", f)
	}
	waitFor(t, "closed", func() bool { return ui.closedN.Load() == 1 })
	c.Quiet(150 * time.Millisecond)
}

// Replace, unsubscribe, live traffic and disconnects all at once.
func TestConcurrentSubscriptionChurn(t *testing.T) {
	feeds := map[string]*fakeFeed{"a": newFeed("a"), "b": newFeed("b")}
	e := newEnv(t, feeds, nil)
	var wg sync.WaitGroup
	stop := make(chan struct{})
	for _, f := range feeds {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				f.emit(fmt.Sprintf("w%d", i%3), `{"type":"live"}`)
				runtime.Gosched()
			}
		}()
	}
	var clients sync.WaitGroup
	for i := range 4 {
		clients.Add(1)
		go func() {
			defer clients.Done()
			c, _, err := eventstest.TryDial(e.host, eventstest.Header(e.host, token), nil)
			if err != nil {
				t.Error(err)
				return
			}
			c.T = t
			for j := range 60 {
				src := []string{"a", "b"}[(i+j)%2]
				switch j % 5 {
				case 4:
					c.Unsubscribe(src)
				default:
					c.Subscribe(src, fmt.Sprintf("w%d", j%3), nil)
				}
				c.TryNext(time.Millisecond)
			}
			c.Conn.CloseNow()
		}()
	}
	clients.Wait()
	close(stop)
	wg.Wait()
	for name, f := range feeds {
		waitFor(t, name+" drained", func() bool { return f.count() == 0 })
	}
}

func TestNoGoroutinesSurviveAClosedConnection(t *testing.T) {
	ui := newFeed("ui")
	e := newEnv(t, map[string]*fakeFeed{"ui": ui}, nil)
	count := func() int {
		buf := make([]byte, 1<<20)
		buf = buf[:runtime.Stack(buf, true)]
		return bytes.Count(buf, []byte("events.(*conn)"))
	}
	for range 20 {
		c := e.dial(t)
		c.Subscribe("ui", "w1", nil)
		c.Next(3 * time.Second)
		c.Conn.CloseNow()
	}
	waitFor(t, "no connection goroutines", func() bool { return count() == 0 && ui.count() == 0 })
}

// A window feed (the Agent events) is one subscription for every workspace:
// subscribed without ws, its frames carry none, naming a workspace is refused.
// The per-workspace feeds still require ws.
func TestWindowFeedIsSubscribedWithoutWorkspace(t *testing.T) {
	agents, ui := newFeed("agents"), newFeed("ui")
	e := newEnv(t, map[string]*fakeFeed{"agents": agents, "ui": ui}, map[string]events.Options{"agents": {Window: true}})
	c := e.dial(t)
	sub := c.Subscribe("agents", "w1", nil)
	if f := c.NextError("agents", 3*time.Second); f.Code != events.CodeInvalid || f.WS != "w1" || f.Sub != sub {
		t.Fatalf("window feed with ws: %+v", f)
	}
	c.Subscribe("ui", "", nil)
	if f := c.NextError("ui", 3*time.Second); f.Code != events.CodeInvalid {
		t.Fatalf("workspace feed without ws: %+v", f)
	}
	sub = c.Subscribe("agents", "", nil)
	snap := c.Next(3 * time.Second)
	if snap.Src != "agents" || snap.WS != "" || snap.Sub != sub || snap.Type != "" || snapshotOf(t, snap) != "" {
		t.Fatalf("snapshot %+v %s", snap, snap.Data)
	}
	if n := agents.emit("", `{"run":"r2","ws":"w2"}`); n != 1 {
		t.Fatalf("emit reached %d", n)
	}
	live := c.Next(3 * time.Second)
	if live.Src != "agents" || live.WS != "" || string(live.Data) != `{"run":"r2","ws":"w2"}` {
		t.Fatalf("live %+v %s", live, live.Data)
	}
	if !strings.Contains(fmt.Sprint(agents.log()), "open:") || agents.count() != 1 {
		t.Fatalf("subscriptions %v", agents.log())
	}
}

// A page that subscribes a feed again for the same workspace (background
// with another CLI, a retry after overflow) cannot tell the old
// subscription's frames from the new one's by src and ws: the old ones may
// already be on the wire when loomd reads the new subscribe. Every frame
// names its subscription, so the page drops the old ones.
func TestResubscribingTheSameWorkspaceTagsEveryFrameWithItsSubscription(t *testing.T) {
	watch := newFeed("watch")
	e := newEnv(t, map[string]*fakeFeed{"watch": watch}, nil)
	c := e.dial(t)
	hit := 0
	for round := 0; round < 20 && hit < 3; round++ {
		old := c.Subscribe("watch", "A", nil)
		if f := c.NextData("watch", "snapshot", 3*time.Second); f.Sub != old {
			t.Fatalf("snapshot of sub %d tagged %d", old, f.Sub)
		}
		// The page is busy: what loomd writes now is still unread when the
		// page subscribes again (half a round trip on a real network).
		c.Pause()
		watch.emit("A", `{"type":"old"}`)
		watch.emit("A", `{"type":"old"}`)
		next := c.Subscribe("watch", "A", nil)
		c.Resume()
		for olds := 0; ; {
			f := c.Next(3 * time.Second)
			if f.DataType() == "snapshot" {
				if f.Sub != next {
					t.Fatalf("new snapshot tagged %d, want %d", f.Sub, next)
				}
				if olds > 0 {
					hit++
				}
				break
			}
			if f.DataType() != "old" || f.Sub != old {
				t.Fatalf("frame before the new snapshot: %+v %s (old sub %d)", f, f.Data, old)
			}
			olds++
		}
		watch.emit("A", `{"type":"live"}`)
		if f := c.NextData("watch", "live", 3*time.Second); f.Sub != next {
			t.Fatalf("live frame of sub %d tagged %d", next, f.Sub)
		}
	}
	if hit == 0 {
		t.Fatal("no round had an old frame in flight across the resubscribe")
	}
}
