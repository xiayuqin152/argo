// Package eventstest is a fake page for GET /api/events: it dials the window
// socket, subscribes to feeds and reads their frames.
package eventstest

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// Frame is one frame from loomd.
type Frame struct {
	Src   string          `json:"src"`
	WS    string          `json:"ws"`
	Type  string          `json:"type"`
	Code  string          `json:"code"`
	Error string          `json:"error"`
	ID    uint64          `json:"id"`  // the page message an error frame answers
	Sub   uint64          `json:"sub"` // the subscription that wrote the frame
	Data  json.RawMessage `json:"data"`
}

// Type is the "type" inside a data frame, "" for none.
func (f Frame) DataType() string {
	var d struct {
		Type string `json:"type"`
	}
	json.Unmarshal(f.Data, &d)
	return d.Type
}

// Header is a request header with the token and the page's own origin.
func Header(host, token string) http.Header {
	h := http.Header{}
	h.Set("Authorization", "Bearer "+token)
	h.Set("Origin", "http://"+host)
	return h
}

// Client is one window's socket.
type Client struct {
	T      testing.TB
	Conn   *websocket.Conn
	frames chan Frame
	gone   chan struct{}
	err    error
	gate   sync.Mutex // held while the page is paused
	subs   uint64     // the last sub this page sent, like events.js
}

// Dial opens /api/events on host (host:port) and starts reading. hc may be
// nil. It fails the test when the upgrade is refused.
func Dial(t testing.TB, host string, h http.Header, hc *http.Client) *Client {
	t.Helper()
	c, resp, err := TryDial(host, h, hc)
	if err != nil {
		if resp != nil {
			t.Fatalf("dial /api/events: HTTP %d: %v", resp.StatusCode, err)
		}
		t.Fatalf("dial /api/events: %v", err)
	}
	t.Cleanup(func() { c.Conn.CloseNow() })
	c.T = t
	return c
}

// TryDial is Dial that reports a refusal instead of failing the test.
func TryDial(host string, h http.Header, hc *http.Client) (*Client, *http.Response, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if hc == nil {
		hc = &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{}}}
	}
	conn, resp, err := websocket.Dial(ctx, "ws://"+strings.TrimPrefix(host, "http://")+"/api/events", &websocket.DialOptions{HTTPHeader: h, HTTPClient: hc})
	if err != nil {
		return nil, resp, err
	}
	conn.SetReadLimit(64 << 20)
	c := &Client{Conn: conn, frames: make(chan Frame, 4096), gone: make(chan struct{})}
	go c.read()
	return c, resp, nil
}

func (c *Client) read() {
	defer close(c.gone)
	for {
		c.gate.Lock()
		c.gate.Unlock()
		_, b, err := c.Conn.Read(context.Background())
		if err != nil {
			c.err = err
			return
		}
		var f Frame
		if json.Unmarshal(b, &f) != nil {
			continue
		}
		c.frames <- f
	}
}

// Pause stops reading frames, like a page whose main thread is busy: what
// loomd writes piles up in the socket buffers. Resume reads again. A frame
// already being read still arrives.
func (c *Client) Pause()  { c.gate.Lock() }
func (c *Client) Resume() { c.gate.Unlock() }

func (c *Client) write(v any) {
	c.T.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		c.T.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := c.Conn.Write(ctx, websocket.MessageText, b); err != nil {
		c.T.Fatalf("write: %v", err)
	}
}

// Subscribe sends {type:subscribe, src, ws, sub, …params} and returns sub,
// the next number of this page's sequence. A "sub" in params replaces it (a
// malformed frame); Subscribe then returns 0.
func (c *Client) Subscribe(src, ws string, params map[string]any) uint64 {
	c.T.Helper()
	c.subs++
	m := map[string]any{"type": "subscribe", "src": src, "ws": ws, "sub": c.subs}
	for k, v := range params {
		m[k] = v
	}
	c.write(m)
	if _, own := params["sub"]; own {
		return 0
	}
	return c.subs
}

// Unsubscribe sends {type:unsubscribe, src}.
func (c *Client) Unsubscribe(src string) {
	c.T.Helper()
	c.write(map[string]any{"type": "unsubscribe", "src": src})
}

// Send sends a page → feed message.
func (c *Client) Send(src, ws string, data any) {
	c.T.Helper()
	c.write(map[string]any{"src": src, "ws": ws, "data": data})
}

// SendID sends a page → feed message carrying the page's message id.
func (c *Client) SendID(src, ws string, id uint64, data any) {
	c.T.Helper()
	c.write(map[string]any{"src": src, "ws": ws, "id": id, "data": data})
}

// SendRaw writes bytes as one text frame.
func (c *Client) SendRaw(b []byte) {
	c.T.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := c.Conn.Write(ctx, websocket.MessageText, b); err != nil {
		c.T.Fatalf("write: %v", err)
	}
}

// Next returns the next frame or fails after d.
func (c *Client) Next(d time.Duration) Frame {
	c.T.Helper()
	f, err := c.TryNext(d)
	if err != nil {
		c.T.Fatal(err)
	}
	return f
}

// TryNext returns the next frame, or an error after d or when the socket closed.
func (c *Client) TryNext(d time.Duration) (Frame, error) {
	select {
	case f := <-c.frames:
		return f, nil
	case <-c.gone:
		select {
		case f := <-c.frames:
			return f, nil
		default:
		}
		return Frame{}, fmt.Errorf("socket closed: %v", c.err)
	case <-time.After(d):
		return Frame{}, fmt.Errorf("no frame within %v", d)
	}
}

// NextData returns the next frame of feed src whose data has type typ,
// skipping everything else (other feeds, other data types).
func (c *Client) NextData(src, typ string, d time.Duration) Frame {
	c.T.Helper()
	deadline := time.Now().Add(d)
	for {
		left := time.Until(deadline)
		if left <= 0 {
			c.T.Fatalf("no %s/%s frame within %v", src, typ, d)
		}
		f := c.Next(left)
		if f.Src == src && f.Type == "" && (typ == "" || f.DataType() == typ) {
			return f
		}
	}
}

// NextError returns the next error frame of feed src, skipping data frames.
func (c *Client) NextError(src string, d time.Duration) Frame {
	c.T.Helper()
	deadline := time.Now().Add(d)
	for {
		left := time.Until(deadline)
		if left <= 0 {
			c.T.Fatalf("no %s error frame within %v", src, d)
		}
		f := c.Next(left)
		if f.Src == src && f.Type == "error" {
			return f
		}
	}
}

// Quiet fails when any frame arrives within d.
func (c *Client) Quiet(d time.Duration) {
	c.T.Helper()
	if f, err := c.TryNext(d); err == nil {
		c.T.Fatalf("unexpected frame: %+v data=%s", f, f.Data)
	}
}

// Drain discards the frames already received.
func (c *Client) Drain() {
	for {
		select {
		case <-c.frames:
		default:
			return
		}
	}
}

// Closed reports whether the socket has ended.
func (c *Client) Closed() bool {
	select {
	case <-c.gone:
		return true
	default:
		return false
	}
}

// Feed adapts one subscription of a Client to the shape of the per-feed
// WebSocket it replaced: Read returns the next data payload of the feed
// (its own old message, no envelope) and Write sends a page → feed message.
type Feed struct {
	C   *Client
	Src string
	WS  string
	Sub uint64
}

// Open subscribes src on ws and returns the feed. params may be nil.
func (c *Client) Open(src, ws string, params map[string]any) *Feed {
	c.T.Helper()
	return &Feed{C: c, Src: src, WS: ws, Sub: c.Subscribe(src, ws, params)}
}

// Read waits up to d for the next data payload of the feed. An error frame
// for the feed is returned as an error. Frames of an earlier subscription
// are skipped, as the page does.
func (f *Feed) Read(d time.Duration) ([]byte, error) {
	deadline := time.Now().Add(d)
	for {
		left := time.Until(deadline)
		if left <= 0 {
			return nil, context.DeadlineExceeded
		}
		fr, err := f.C.TryNext(left)
		if err != nil {
			return nil, err
		}
		if fr.Src != f.Src || fr.Sub != f.Sub {
			continue
		}
		if fr.Type == "error" {
			return nil, fmt.Errorf("%s: %s", fr.Code, fr.Error)
		}
		return fr.Data, nil
	}
}

// Write sends a page → feed message.
func (f *Feed) Write(v any) { f.C.T.Helper(); f.C.Send(f.Src, f.WS, v) }
