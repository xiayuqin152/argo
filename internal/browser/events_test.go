package browser

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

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

// Subscribing is how a page gets a workspace's directory: the snapshot is the
// current one, so a directory that changed while the page showed another
// workspace is fresh when it comes back, and a workspace the page left no
// longer sends it anything.
func TestBrowserFeedSnapshotIsCurrentWhenSwitchingBack(t *testing.T) {
	t.Parallel()
	e := newBrokerEnv(t)
	f := e.dial(t)
	defer f.conn.CloseNow()
	e.waitReady(t, f)
	c := e.window(t)
	c.Subscribe("browser", "w1", nil)
	if first := c.NextData("browser", "tabs", 5*time.Second); len(tabsOf(t, first)) != 0 || first.WS != "w1" {
		t.Fatalf("w1 starts empty: %+v %s", first, first.Data)
	}
	c.Subscribe("browser", "w2", nil)
	if second := c.NextData("browser", "tabs", 5*time.Second); second.WS != "w2" {
		t.Fatalf("w2 snapshot: %+v", second)
	}
	// While the page shows w2, a tab appears in w1.
	f.adoptTab("w1", "https://a/")
	c.Quiet(200 * time.Millisecond) // nothing about w1 reaches a window showing w2
	c.Subscribe("browser", "w1", nil)
	back := c.NextData("browser", "tabs", 5*time.Second)
	if back.WS != "w1" || len(tabsOf(t, back)) != 1 || tabsOf(t, back)[0].URL != "https://a/" {
		t.Fatalf("w1 after switching back: %+v %s", back, back.Data)
	}
	// Live events of the current workspace keep coming; the other one's do not.
	f.adoptTab("w2", "https://b/")
	c.Quiet(200 * time.Millisecond)
	f.adoptTab("w1", "https://c/")
	if live := c.NextData("browser", "tabs", 5*time.Second); live.WS != "w1" || len(tabsOf(t, live)) != 2 {
		t.Fatalf("live w1: %+v %s", live, live.Data)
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
