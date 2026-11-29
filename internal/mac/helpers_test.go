package mac

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"loom/internal/auth"
	"loom/internal/control"
)

const testToken = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// env is a hub behind the real auth guard, plus a control socket that
// serves its methods, in a fresh state directory.
type env struct {
	t   *testing.T
	hub *Hub
	srv *httptest.Server
	// sessions are the guard's browser sessions (the page cookie).
	sessions *auth.Sessions
}

func newEnv(t *testing.T) *env {
	t.Helper()
	dir, err := os.MkdirTemp("", "lmac")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	t.Setenv("XDG_STATE_HOME", dir)
	hub := New(Options{Token: func() string { return testToken }})
	mux := http.NewServeMux()
	hub.Register(mux)
	sessions := auth.MemorySessions(testToken)
	srv := httptest.NewServer(auth.New(testToken, sessions).Wrap(mux))
	cs := control.NewServer()
	hub.RegisterControl(cs)
	path, err := control.SocketPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := cs.Listen(path); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cs.Close()
		hub.Close()
		srv.Close()
	})
	return &env{t: t, hub: hub, srv: srv, sessions: sessions}
}

func (e *env) wsURL(path string) string { return "ws" + strings.TrimPrefix(e.srv.URL, "http") + path }

// dial opens a WebSocket with the given headers (Origin is always set).
func (e *env) dial(path string, header http.Header) (*websocket.Conn, *http.Response, error) {
	if header == nil {
		header = http.Header{}
	}
	header.Set("Origin", e.srv.URL)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, resp, err := websocket.Dial(ctx, e.wsURL(path), &websocket.DialOptions{HTTPHeader: header})
	if c != nil {
		c.SetReadLimit(maxHostMessage)
	}
	return c, resp, err
}

// request is what the fake host received.
type request struct {
	ID     int64          `json:"id"`
	Op     string         `json:"op"`
	Args   map[string]any `json:"args"`
	Caller Caller         `json:"caller"`
	Type   string         `json:"type"`
	Done   bool           `json:"done"`
	Active bool           `json:"active"`
}

// fakeHost answers requests with reply(req); a nil reply means no answer.
type fakeHost struct {
	conn *websocket.Conn
	mu   sync.Mutex
	got  []request
	msgs chan request // everything received, replies included
}

func (e *env) host(reply func(r request) map[string]any) *fakeHost {
	e.t.Helper()
	h := http.Header{"Authorization": {"Bearer " + testToken}}
	conn, _, err := e.dial("/api/mac/host", h)
	if err != nil {
		e.t.Fatal(err)
	}
	fh := &fakeHost{conn: conn, msgs: make(chan request, 64)}
	e.t.Cleanup(func() { conn.CloseNow() })
	go func() {
		for {
			_, b, err := conn.Read(context.Background())
			if err != nil {
				close(fh.msgs)
				return
			}
			var r request
			json.Unmarshal(b, &r)
			fh.mu.Lock()
			fh.got = append(fh.got, r)
			fh.mu.Unlock()
			select {
			case fh.msgs <- r:
			default:
			}
			if r.Type != "" || reply == nil {
				continue
			}
			rep := reply(r)
			if rep == nil {
				continue
			}
			rep["id"] = r.ID
			out, _ := json.Marshal(rep)
			conn.Write(context.Background(), websocket.MessageText, out)
		}
	}()
	waitFor(e.t, e.hub.Connected)
	return fh
}

func (fh *fakeHost) requests() []request {
	fh.mu.Lock()
	defer fh.mu.Unlock()
	return append([]request(nil), fh.got...)
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if cond() {
			return
		}
	}
	t.Fatal("condition not reached")
}
