package browser

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"loom/internal/auth"
	"loom/internal/events"
	"loom/internal/events/eventstest"
)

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
