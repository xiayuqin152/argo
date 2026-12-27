package browser

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"loom/internal/auth"
	"loom/internal/events"
	"loom/internal/events/eventstest"
)

type feedMeter struct{ frames, bytes int64 }

func (m *feedMeter) Send(data []byte) bool {
	m.frames++
	m.bytes += int64(len(data))
	return true
}

func (*feedMeter) End(string, string) {}

// Count the payload delivered to all windows without copying or retaining it.
// Toggling loading exercises the real state path without catalog writes.
func BenchmarkBrowserFeed(b *testing.B) {
	for _, n := range []int{10, 1000} {
		for _, tc := range []struct {
			name, ws, tab string
			windows       int
		}{
			{"subscribe", "w1", "", 0},
			{"no-viewer", "w1", "t1", 0},
			{"other-workspace", "w2", "t1", 1},
			{"unchanged", "w1", "t1", 1},
			{"active", "w1", "t1", 1},
			{"inactive", "w1", "t2", 1},
			{"one-local-tab", "w1", "t1", 1},
			{"four-windows", "w1", "t1", 4},
		} {
			b.Run(fmt.Sprintf("%d/%s", n, tc.name), func(b *testing.B) {
				h := &Hub{
					opts:  Options{Workspace: func(string) error { return nil }},
					state: newCatalog(),
					subs:  make(map[*subscription]struct{}),
					host:  &host{ready: true, seq: make(map[string]uint64)},
				}
				h.state.Active["w1"] = "t1"
				for i := 1; i <= n; i++ {
					ws := "w1"
					if tc.name == "one-local-tab" && i > 1 {
						ws = "w2"
					}
					id, group := fmt.Sprintf("t%d", i), fmt.Sprintf("b%d", i)
					h.state.Groups = append(h.state.Groups, Group{ID: group, WS: ws, Current: id})
					h.state.Tabs = append(h.state.Tabs, Tab{ID: id, WS: ws, Group: group, Order: i - 1,
						Active: i == 1, Owner: "user", URL: "https://example.test/" + id, Title: "Page " + id})
				}
				var meter feedMeter
				open := func() events.Subscription {
					sub, err := h.Open(events.Request{WS: tc.ws}, &meter)
					if err != nil {
						b.Fatal(err)
					}
					return sub
				}
				for range tc.windows {
					open()
				}
				meter = feedMeter{}
				msg := hostMessage{Tab: tc.tab, Fields: map[string]any{}}
				b.ReportAllocs()
				for b.Loop() {
					if tc.name == "subscribe" {
						open().Close()
						continue
					}
					msg.Seq++
					msg.Fields["loading"] = tc.name != "unchanged" && msg.Seq%2 != 0
					h.handleState(h.host, msg)
				}
				b.ReportMetric(float64(meter.frames)/float64(b.N), "frames/op")
				b.ReportMetric(float64(meter.bytes)/float64(b.N), "payload-B/op")
			})
		}
	}
}

func (e *brokerEnv) window(t *testing.T) *eventstest.Client {
	t.Helper()
	host := strings.TrimPrefix(e.srv.URL, "http://")
	return eventstest.Dial(t, host, eventstest.Header(host, brokerToken), nil)
}

func tabsOf(t *testing.T, f eventstest.Frame) []Tab {
	t.Helper()
	var d struct{ Tabs []Tab }
	if err := json.Unmarshal(f.Data, &d); err != nil {
		t.Fatal(err)
	}
	return d.Tabs
}

// Both windows share a host. One stays on w1 while the other leaves and
// returns. A host reconnect keeps the directory but drops the old grant.
func TestBrowserFeedSnapshotIsCurrentWhenSwitchingBack(t *testing.T) {
	t.Parallel()
	e, f := grantPipeEnv(t)
	feeds := events.New()
	t.Cleanup(feeds.Close)
	e.h.Feed(feeds)
	mux := http.NewServeMux()
	feeds.Register(mux)
	handler := auth.New(brokerToken, auth.MemorySessions(brokerToken)).Wrap(mux)
	window := func() *eventstest.Client {
		return eventstest.Dial(t, "127.0.0.1", eventstest.Header("127.0.0.1", brokerToken), pipeHTTPClient(serveBrowserPipe(t, handler)))
	}
	c, other := window(), window()
	other.Subscribe("browser", "w1", nil)
	other.NextData("browser", "tabs", 5*time.Second)
	c.Subscribe("browser", "w1", nil)
	if first := c.NextData("browser", "tabs", 5*time.Second); len(tabsOf(t, first)) != 0 || first.WS != "w1" {
		t.Fatalf("w1 starts empty: %+v %s", first, first.Data)
	}
	sub := c.Subscribe("browser", "w2", nil)
	if second := c.NextData("browser", "tabs", 5*time.Second); second.WS != "w2" || second.Sub != sub {
		t.Fatalf("w2 snapshot: %+v", second)
	}
	tab := f.adoptTab("w1", "https://a/")
	f.readType("catalog")
	if live := other.Next(5 * time.Second); live.WS != "w1" || len(tabsOf(t, live)) != 1 {
		t.Fatalf("stationary window: %+v", live)
	}
	f.adoptTab("w2", "https://b/")
	f.readType("catalog")
	if live := c.Next(5 * time.Second); live.WS != "w2" || live.Sub != sub || len(tabsOf(t, live)) != 1 {
		t.Fatalf("switched window: %+v", live)
	}
	c.Subscribe("browser", "w1", nil)
	back := c.NextData("browser", "tabs", 5*time.Second)
	if back.WS != "w1" || len(tabsOf(t, back)) != 1 || tabsOf(t, back)[0].URL != "https://a/" {
		t.Fatalf("w1 after switching back: %+v %s", back, back.Data)
	}
	checkHost := func(connected, ready, available bool) {
		t.Helper()
		for _, win := range []*eventstest.Client{c, other} {
			frame := win.Next(5 * time.Second)
			host, _ := decodeActivity(t, frame.Data)["host"].(map[string]any)
			if frame.DataType() != "host" || frame.WS != "w1" || host["connected"] != connected || host["ready"] != ready || host["available"] != available {
				t.Fatalf("host: %+v %s", frame, frame.Data)
			}
		}
	}
	f.grant("w1")
	checkHost(true, true, true)
	f.conn.CloseNow()
	checkHost(false, false, false)
	f = e.dialPipe(t)
	checkHost(true, false, false)
	checkHost(true, true, false)
	f.send(map[string]any{"type": "notice", "tab": tab.ID, "message": "back"})
	for _, win := range []*eventstest.Client{c, other} {
		if live := win.Next(5 * time.Second); live.WS != "w1" || live.DataType() != "notice" || decodeActivity(t, live.Data)["tab"] != tab.ID {
			t.Fatalf("after reconnect: %+v %s", live, live.Data)
		}
	}
}

func TestBrowserFeedTakeoverThenClose(t *testing.T) {
	t.Parallel()
	e, f := grantPipeEnv(t)
	// An unrelated page between two local pages must never enter the feed.
	kept := f.adoptTab("w1", "https://first.test/")
	f.readType("catalog")
	f.adoptTab("w2", "https://other.test/")
	f.readType("catalog")
	tab := f.adoptTab("w1", "https://last.test/")
	f.readType("catalog")
	sink := &frameSink{}
	sub, err := e.h.Open(events.Request{WS: "w1"}, sink)
	if err != nil {
		t.Fatal(err)
	}
	f.send(map[string]any{"type": "ui", "requestId": "take", "ws": "w1", "action": "takeover", "tab": tab.ID, "active": true})
	if m := f.read(); m.Type != "uiResult" || !m.OK {
		t.Fatalf("takeover: %+v", m)
	}
	f.readType("catalog")
	f.send(map[string]any{"type": "closed", "tab": tab.ID, "reason": "user_close"})
	if m := f.read(); m.Type != "closedAck" || !m.OK {
		t.Fatalf("close: %+v", m)
	}
	f.readType("catalog")
	sub.Close()

	var frames [4]struct {
		Type, WS, Tab string
		Active        any
		Tabs          []Tab
		Groups        []Group
		Downloads     json.RawMessage
	}
	if len(sink.frames) != len(frames) {
		t.Fatalf("got %d frames, want snapshot, updated tabs, takeover, closed tabs", len(sink.frames))
	}
	for i, kind := range []string{"tabs", "tabs", "takeover", "tabs"} {
		v := &frames[i]
		if err := json.Unmarshal(sink.frames[i], v); err != nil || v.WS != "w1" || v.Type != kind {
			t.Fatalf("frame %d: %s (%v)", i, sink.frames[i], err)
		}
	}
	first, taken, event, closed := frames[0], frames[1], frames[2], frames[3]
	if len(first.Tabs) != 2 || first.Tabs[0].ID != kept.ID || first.Tabs[1].Takeover || first.Downloads == nil {
		t.Fatalf("snapshot: %s", sink.frames[0])
	}
	if len(first.Groups) != 2 || first.Groups[0].ID != kept.Group || first.Groups[1].ID != tab.Group {
		t.Fatalf("snapshot groups: %+v", first.Groups)
	}
	if len(taken.Tabs) != 2 || taken.Tabs[1].ID != tab.ID || !taken.Tabs[1].Active || !taken.Tabs[1].Takeover || taken.Downloads != nil {
		t.Fatalf("taken tab: %s", sink.frames[1])
	}
	if event.Tab != tab.ID || event.Active != true || len(closed.Tabs) != 1 || closed.Tabs[0].ID != kept.ID {
		t.Fatalf("takeover and close: %s %s", sink.frames[2], sink.frames[3])
	}
}

func TestBrowserFeedRefusalsAndUnsubscribe(t *testing.T) {
	t.Parallel()
	e := newBrokerEnv(t)
	c := e.window(t)
	c.Subscribe("browser", "nope", nil)
	if f := c.NextError("browser", 5*time.Second); f.Code != events.CodeNotFound || f.WS != "nope" {
		t.Fatalf("unknown workspace: %+v", f)
	}
	c.Subscribe("browser", "", nil)
	if f := c.NextError("browser", 5*time.Second); f.Code != events.CodeInvalid {
		t.Fatalf("no workspace: %+v", f)
	}
	c.Subscribe("browser", "w1", nil)
	c.NextData("browser", "tabs", 5*time.Second)
	count := func() int { e.h.mu.Lock(); defer e.h.mu.Unlock(); return len(e.h.subs) }
	if count() != 1 {
		t.Fatalf("%d subscriptions", count())
	}
	c.Unsubscribe("browser")
	for deadline := time.Now().Add(3 * time.Second); count() != 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("unsubscribe left the hub subscription behind")
		}
	}
	// Closing the hub ends live subscriptions with a reason the page can act on.
	c.Subscribe("browser", "w1", nil)
	c.NextData("browser", "tabs", 5*time.Second)
	e.h.Close()
	if f := c.NextError("browser", 5*time.Second); f.Code != events.CodeEnded {
		t.Fatalf("hub closed: %+v", f)
	}
}
