package vscode

import (
	"encoding/json"
	"net"
	"sync"
	"testing"
	"time"

	"loom/internal/events"
)

// orderSink is a page subscription that records the window lists that reach
// it. Before it
// records message n it runs on[n] (a state change racing that message) and
// waits until the change has either reached the page first, or cannot,
// because the hub holds h.mu while the message is queued.
type orderSink struct {
	t   *testing.T
	hub *hub
	on  map[int]func()

	mu   sync.Mutex
	sent int
	msgs []windowsEvent
}

func (s *orderSink) Send(b []byte) bool {
	s.mu.Lock()
	s.sent++
	n, fn := s.sent, s.on[s.sent]
	s.mu.Unlock()
	if fn != nil {
		fn()
		s.waitOvertake(n)
	}
	var ev windowsEvent
	json.Unmarshal(b, &ev)
	if ev.Type != "windows" {
		return true // the snapshot's unsaved count and server id are not window lists
	}
	s.mu.Lock()
	s.msgs = append(s.msgs, ev)
	s.mu.Unlock()
	return true
}

func (s *orderSink) End(string, string) {}

func (s *orderSink) waitOvertake(n int) {
	var held time.Time
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		s.mu.Lock()
		overtaken := len(s.msgs) >= n
		s.mu.Unlock()
		if overtaken {
			return
		}
		if s.hub.mu.TryLock() {
			s.hub.mu.Unlock()
			held = time.Time{}
		} else if held.IsZero() {
			held = time.Now()
		} else if time.Since(held) > 200*time.Millisecond {
			return // queued under h.mu: the change waits for this message
		}
	}
	s.t.Error("the racing change neither reached the page nor waited for h.mu")
}

func (s *orderSink) wait(t *testing.T, n int) []windowsEvent {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		s.mu.Lock()
		got := append([]windowsEvent(nil), s.msgs...)
		s.mu.Unlock()
		if len(got) >= n {
			return got
		}
	}
	t.Fatalf("the page got %d messages, want %d", len(s.msgs), n)
	return nil
}

// rawHello connects a second extension window from a goroutine that may not
// call t.Fatal.
func rawHello(t *testing.T, l Layout, workspaceFile string, folders ...string) net.Conn {
	conn, err := net.Dial("unix", l.BridgeSocket)
	if err != nil {
		t.Error(err)
		return nil
	}
	b, _ := json.Marshal(map[string]any{"type": "hello", "workspaceFile": workspaceFile, "folders": folders})
	if _, err := conn.Write(append(b, '\n')); err != nil {
		t.Error(err)
	}
	return conn
}

// R-2: an editor window that goes away while a page subscribes must not reach
// the page before the subscription's window list, or the list it then
// receives still names the closed window.
func TestBridgeSnapshotIsNeverOvertakenByALiveEvent(t *testing.T) {
	f := newBridgeFixture(t)
	watcher := f.ts.dialBridge("w1")
	readPage(t, watcher, "windows")
	ext := dialExt(t, f.l, f.scopeAB, f.a, f.b)
	if ev := readPage(t, watcher, "windows"); len(ev.Windows) != 1 {
		t.Fatalf("windows after hello: %+v", ev.Windows)
	}
	sink := &orderSink{t: t, hub: f.ts.m.hub, on: map[int]func(){1: func() { ext.conn.Close() }}}
	sub, err := f.ts.m.hub.Open(events.Request{WS: "w1"}, sink)
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	got := sink.wait(t, 2)
	if got[0].Type != "windows" || len(got[0].Windows) != 1 {
		t.Fatalf("first message %+v; want the snapshot naming the open window", got[0])
	}
	if last := got[len(got)-1]; last.Type != "windows" || len(last.Windows) != 0 {
		t.Fatalf("messages %+v; the page still shows the closed window", got)
	}
}

// Two window lists for the same workspace reach a page in the order they
// were read: a window that connects while the list without the window that
// left is on its way must still be on the page at the end.
func TestBridgeWindowListsReachThePageInOrder(t *testing.T) {
	f := newBridgeFixture(t)
	ext := dialExt(t, f.l, f.scopeAB, f.a, f.b)
	watcher := f.ts.dialBridge("w1")
	for ev := readPage(t, watcher, "windows"); len(ev.Windows) != 1; ev = readPage(t, watcher, "windows") {
	}
	var second net.Conn
	t.Cleanup(func() {
		if second != nil {
			second.Close()
		}
	})
	sink := &orderSink{t: t, hub: f.ts.m.hub, on: map[int]func(){2: func() { second = rawHello(t, f.l, f.scopeA, f.a) }}}
	sub, err := f.ts.m.hub.Open(events.Request{WS: "w1"}, sink)
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	if got := sink.wait(t, 1); len(got[0].Windows) != 1 {
		t.Fatalf("snapshot %+v", got[0])
	}
	ext.conn.Close()
	got := sink.wait(t, 3)
	if last := got[len(got)-1]; len(last.Windows) != 1 || last.Windows[0].Context != f.ctxA {
		t.Fatalf("messages %+v; want the list naming the window that connected last", got)
	}
}
