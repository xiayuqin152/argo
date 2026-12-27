package events

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

type pingTestFeed struct {
	mu   sync.Mutex
	subs map[*pingTestSub]struct{}
}

type pingTestSub struct {
	feed *pingTestFeed
	sink Sink
}

func (f *pingTestFeed) Open(_ Request, sink Sink) (Subscription, error) {
	s := &pingTestSub{feed: f, sink: sink}
	f.mu.Lock()
	if f.subs == nil {
		f.subs = map[*pingTestSub]struct{}{}
	}
	f.subs[s] = struct{}{}
	f.mu.Unlock()
	sink.Send([]byte(`{"type":"snapshot"}`))
	return s, nil
}

func (s *pingTestSub) Close() {
	s.feed.mu.Lock()
	delete(s.feed.subs, s)
	s.feed.mu.Unlock()
}

func (s *pingTestSub) Inbound(json.RawMessage) {}

func (f *pingTestFeed) emit(data []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for s := range f.subs {
		s.sink.Send(data)
	}
}

func newPingTestServer(t *testing.T) (*pingTestFeed, *httptest.Server, string) {
	t.Helper()
	feed := &pingTestFeed{}
	m := New()
	m.Add("ui", feed, Options{Queue: 8})
	hm := http.NewServeMux()
	m.Register(hm)
	srv := httptest.NewServer(hm)
	t.Cleanup(srv.Close)
	t.Cleanup(m.Close)
	host := strings.TrimPrefix(srv.URL, "http://")
	return feed, srv, host
}

func TestStage62IdleSocketReceivesPeriodicPings(t *testing.T) {
	old := pingInterval
	pingInterval = 25 * time.Millisecond
	t.Cleanup(func() { pingInterval = old })

	feed, _, host := newPingTestServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var pings atomic.Int32
	ws, _, err := websocket.Dial(ctx, "ws://"+host+"/api/events", &websocket.DialOptions{
		HTTPHeader: http.Header{"Origin": {"http://" + host}},
		OnPingReceived: func(context.Context, []byte) bool {
			pings.Add(1)
			return true
		},
	})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer ws.CloseNow()
	ws.SetReadLimit(1 << 20)

	type msg struct {
		data []byte
		err  error
	}
	msgs := make(chan msg, 8)
	go func() {
		for {
			_, b, err := ws.Read(ctx)
			msgs <- msg{data: b, err: err}
			if err != nil {
				return
			}
		}
	}()
	readUntil := func(want string) {
		t.Helper()
		select {
		case m := <-msgs:
			if m.err != nil {
				t.Fatalf("read %q: %v", want, m.err)
			}
			if !strings.Contains(string(m.data), want) {
				t.Fatalf("got %q, want %q", m.data, want)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("timeout waiting for %q", want)
		}
	}

	if err := ws.Write(ctx, websocket.MessageText, []byte(`{"type":"subscribe","src":"ui","ws":"w1","sub":1}`)); err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	readUntil(`"type":"snapshot"`)

	// Stay idle until at least two pings have been answered.
	deadline := time.Now().Add(3 * time.Second)
	for pings.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := pings.Load(); got < 2 {
		t.Fatalf("idle socket received %d pings, want at least 2", got)
	}

	// Message writes remain usable while pings flow.
	feed.emit([]byte(`{"type":"live"}`))
	readUntil(`"type":"live"`)
}

func TestStage62UnansweredPingReclaimsDeadConnection(t *testing.T) {
	oldInterval, oldTimeout := pingInterval, writeTimeout
	pingInterval = 15 * time.Millisecond
	writeTimeout = 80 * time.Millisecond
	// Registered before server cleanup so restore runs after the handler exits.
	t.Cleanup(func() {
		pingInterval = oldInterval
		writeTimeout = oldTimeout
	})

	_, _, host := newPingTestServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, "ws://"+host+"/api/events", &websocket.DialOptions{
		HTTPHeader: http.Header{"Origin": {"http://" + host}},
	})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer ws.CloseNow()

	// Do not read (and therefore do not answer pings): the server must cancel
	// the connection after writeTimeout and close the socket.
	time.Sleep(400 * time.Millisecond)
	readCtx, readCancel := context.WithTimeout(context.Background(), time.Second)
	defer readCancel()
	if _, _, err := ws.Read(readCtx); err == nil {
		t.Fatal("unresponsive peer read a frame after ping timeout")
	} else if errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("unresponsive peer was not closed after ping timeout")
	}
}
