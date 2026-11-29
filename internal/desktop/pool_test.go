package desktop

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"loom/internal/auth"
)

func TestProxyIdlePoolIsBounded(t *testing.T) {
	h := newHarness(t, Options{})
	h.bindLocal()
	const parallel = 12
	ready := make(chan struct{}, parallel)
	release := make(chan struct{})
	defer close(release)
	var open atomic.Int64
	a := httptest.NewUnstartedServer(auth.New(tokenA, auth.MemorySessions(tokenA)).Wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ready <- struct{}{}
		select {
		case <-release:
		case <-r.Context().Done():
		}
		io.WriteString(w, "ok")
	})))
	a.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			open.Add(1)
		} else if state == http.StateClosed {
			open.Add(-1)
		}
	}
	a.Start()
	t.Cleanup(a.Close)
	h.bind(hostA, a.URL, tokenA)
	results := make(chan error, parallel)
	for i := 0; i < parallel; i++ {
		go func() {
			r, _ := http.NewRequestWithContext(h.ctx, "GET", h.srv.URL+prefix+"/"+hostA+"/health", nil)
			r.Header.Set("Authorization", "Bearer "+mainToken)
			resp, err := h.client.Do(r)
			if err == nil {
				_, err = io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
			}
			results <- err
		}()
	}
	for i := 0; i < parallel; i++ {
		select {
		case <-ready:
		case <-h.ctx.Done():
			t.Fatal("active connections were throttled by the idle pool limit")
		}
	}
	if got := open.Load(); got != parallel {
		t.Fatalf("concurrent fixture: got %d connections, want %d", got, parallel)
	}
	for i := 0; i < parallel; i++ {
		release <- struct{}{}
	}
	for i := 0; i < parallel; i++ {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	deadline := time.Now().Add(time.Second)
	for open.Load() > 8 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if got := open.Load(); got != 8 {
		t.Fatalf("idle pool kept %d connections after 12 concurrent requests, want 8", got)
	}
}

func TestProxyConnectionPoolAndRevocation(t *testing.T) {
	for _, op := range []string{"unregister", "offline", "disconnect", "replace"} {
		t.Run(op, func(t *testing.T) {
			h := newHarness(t, Options{})
			h.bindLocal()
			var mu sync.Mutex
			open := map[net.Conn]http.ConnState{}
			var created int
			a := httptest.NewUnstartedServer(auth.New(tokenA, auth.MemorySessions(tokenA)).Wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				io.Copy(io.Discard, r.Body)
				if r.URL.Path == "/api/hold" {
					w.Header().Set("Content-Length", "10")
					io.WriteString(w, "first")
					http.NewResponseController(w).Flush()
					<-r.Context().Done()
					return
				}
				io.WriteString(w, "ok")
			})))
			a.Config.ConnState = func(c net.Conn, state http.ConnState) {
				mu.Lock()
				defer mu.Unlock()
				if state == http.StateNew {
					created++
				}
				if state == http.StateClosed {
					delete(open, c)
				} else {
					open[c] = state
				}
			}
			a.Start()
			t.Cleanup(a.Close)
			h.bind(hostA, a.URL, tokenA)
			for i := 0; i < 32; i++ {
				method := "GET"
				if i%2 != 0 {
					method = "POST"
				}
				if resp, body := h.request(method, prefix+"/"+hostA+"/health", nil); resp.StatusCode != 200 || string(body) != "ok" {
					t.Fatalf("pooled request failed: %d %s", resp.StatusCode, body)
				}
			}
			mu.Lock()
			count := created
			mu.Unlock()
			if count > 2 {
				t.Fatalf("32 sequential requests opened %d upstream connections; want at most 2", count)
			}
			h.d.mu.Lock()
			rt := h.d.hosts[hostA]
			h.d.mu.Unlock()
			rt.mu.Lock()
			tracked := len(rt.conns)
			rt.mu.Unlock()
			if tracked != 1 {
				t.Fatalf("idle connection missing from route tracking: %d", tracked)
			}
			for i := 0; i < 3; i++ {
				r, _ := http.NewRequestWithContext(h.ctx, "GET", h.srv.URL+prefix+"/"+hostA+"/hold", nil)
				r.Header.Set("Authorization", "Bearer "+mainToken)
				resp, err := h.client.Do(r)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { resp.Body.Close() })
			}
			h.request("GET", prefix+"/"+hostA+"/health", nil) // idle alongside three active streams
			switch op {
			case "disconnect":
				h.native.CloseNow()
			case "replace":
				h.bind(hostA, a.URL, tokenA)
			default:
				if out := h.command(message{Op: op, HostID: hostA}); !out.OK {
					t.Fatal(out.Message)
				}
			}
			deadline := time.Now().Add(time.Second)
			for {
				mu.Lock()
				remaining := len(open)
				mu.Unlock()
				if remaining == 0 {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("revocation left %d idle/active upstream connections open", remaining)
				}
				time.Sleep(time.Millisecond)
			}
		})
	}
}

type failWriteConn struct {
	net.Conn
	fail atomic.Bool
}

func (c *failWriteConn) Write(b []byte) (int, error) {
	if c.fail.Swap(false) {
		return 0, errors.New("pooled connection failed before writing")
	}
	return c.Conn.Write(b)
}

func TestRequestIsNotReplayedAfterZeroWrite(t *testing.T) {
	h := newHarness(t, Options{})
	h.bindLocal()
	var hits atomic.Int64
	a := upstream(t, tokenA, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/prime" {
			hits.Add(1)
		}
		io.WriteString(w, "ok")
	})
	h.bind(hostA, a.URL, tokenA)
	h.d.mu.Lock()
	rt := h.d.hosts[hostA]
	h.d.mu.Unlock()
	dial := rt.transport.DialContext
	var first atomic.Pointer[failWriteConn]
	rt.transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		c, err := dial(ctx, network, address)
		if err != nil {
			return nil, err
		}
		wrapped := &failWriteConn{Conn: c}
		first.CompareAndSwap(nil, wrapped)
		return wrapped, nil
	}
	h.request("GET", prefix+"/"+hostA+"/prime", nil)
	first.Load().fail.Store(true)
	h.checkFault(prefix+"/"+hostA+"/health", 502, "host_unreachable", hostA)
	if hits.Load() != 0 {
		t.Fatal("transport replayed a failed write on another connection")
	}
}

func TestSlowBusinessResponseKeepsLeafStatus(t *testing.T) {
	h := newHarness(t, Options{Timeout: 20 * time.Millisecond})
	h.bindLocal()
	a := upstream(t, tokenA, func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		select {
		case <-time.After(60 * time.Millisecond):
			w.WriteHeader(http.StatusConflict)
			io.WriteString(w, "leaf result after business wait")
		case <-r.Context().Done():
		}
	})
	h.bind(hostA, a.URL, tokenA)
	for _, tc := range []struct{ method, path string }{
		{"GET", "ext/scm/state?since=1"}, {"GET", "ext/scm/resolve"}, {"GET", "ext/psm"},
		{"GET", "ext/mr/search"}, {"GET", "ext/tracker/item"}, {"GET", "review/files"}, {"GET", "review/grep"},
		{"GET", "vscode/url"}, {"GET", "git/status"}, {"GET", "worktrees"}, {"GET", "browse"}, {"GET", "stat"},
		{"GET", "restore"}, {"GET", "doctor"}, {"GET", "digest"}, {"GET", "host/resources"}, {"GET", "sessions"}, {"GET", "roles"},
		{"GET", "attention"}, {"GET", "artifact"}, {"GET", "artifacts"}, {"GET", "image"}, {"GET", "download"},
		{"GET", "terminals"}, {"GET", "agents"}, {"GET", "tasks/t1/transcript"}, {"GET", "checkpoints/c1"},
		{"GET", "workspaces/w1/tasks/task/changes"}, {"GET", "workspaces/w1/ports"},
		{"POST", "agents"}, {"POST", "agents/ping"}, {"POST", "agents/r1/fork"},
		{"POST", "tasks/race"}, {"POST", "workspaces/w1/tasks"}, {"POST", "browser/command"},
		{"POST", "browser/downloads"}, {"POST", "upload"}, {"POST", "paste-image"},
		{"PUT", "automation/settings"}, {"PATCH", "agents/r1/ledger/l1"}, {"DELETE", "workspaces/w1/tasks/task"},
	} {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			resp, body := h.request(tc.method, prefix+"/"+hostA+"/"+tc.path, nil)
			if resp.StatusCode != http.StatusConflict || string(body) != "leaf result after business wait" {
				t.Fatalf("proxy killed or committed a status before business work: %d %q", resp.StatusCode, body)
			}
		})
	}
}

func TestSlowUploadAndHandshake(t *testing.T) {
	h := newHarness(t, Options{Timeout: 20 * time.Millisecond})
	h.bindLocal()
	a := upstream(t, tokenA, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/io") {
			select {
			case <-time.After(60 * time.Millisecond):
				echoSocket(w, r)
			case <-r.Context().Done():
			}
			return
		}
		b, err := io.ReadAll(r.Body)
		if err != nil {
			return
		}
		w.Write(b)
	})
	h.bind(hostA, a.URL, tokenA)
	reader, writer := io.Pipe()
	defer reader.Close()
	r, _ := http.NewRequestWithContext(h.ctx, "POST", h.srv.URL+prefix+"/"+hostA+"/upload", reader)
	r.Header.Set("Authorization", "Bearer "+mainToken)
	go func() {
		defer writer.Close()
		writer.Write([]byte("first"))
		time.Sleep(60 * time.Millisecond)
		writer.Write([]byte("last"))
	}()
	resp, err := h.client.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil || resp.StatusCode != 200 || string(b) != "firstlast" {
		t.Fatalf("upload hit header deadline: %d %q %v", resp.StatusCode, b, err)
	}
	c := h.terminal(hostA)
	if err := c.Write(h.ctx, websocket.MessageBinary, []byte("after delayed handshake")); err != nil {
		t.Fatal(err)
	}
	if _, b, err := c.Read(h.ctx); err != nil || string(b) != "after delayed handshake" {
		t.Fatalf("delayed handshake interrupted: %q %v", b, err)
	}
}

func TestSlowEditorColdStart(t *testing.T) {
	h := newHarness(t, Options{Timeout: 40 * time.Millisecond})
	h.bindLocal()
	a := upstream(t, tokenA, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(100 * time.Millisecond):
			io.WriteString(w, "editor after cold start")
		case <-r.Context().Done():
		}
	})
	h.bind(hostA, a.URL, tokenA)
	ed := h.openEditor(hostA)
	resp, body := h.request("GET", ed.Editor.Origin+"/vscode/", editorHeader(ed, ""))
	if resp.StatusCode != 200 || string(body) != "editor after cold start" {
		t.Fatalf("editor cold start hit proxy deadline: %d %q", resp.StatusCode, body)
	}
}

func TestSlowAPIStillBoundsConnectionAndCancels(t *testing.T) {
	h := newHarness(t, Options{Timeout: 40 * time.Millisecond})
	h.bindLocal()
	called := make(chan struct{}, 1)
	a := upstream(t, tokenA, func(w http.ResponseWriter, r *http.Request) {
		called <- struct{}{}
		<-r.Context().Done()
	})
	h.bind(hostA, a.URL, tokenA)
	h.d.mu.Lock()
	rt := h.d.hosts[hostA]
	h.d.mu.Unlock()
	dial := rt.transport.DialContext
	var blockDial atomic.Bool
	blockDial.Store(true)
	rt.transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		if blockDial.Load() {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-rt.ctx.Done():
				return nil, rt.ctx.Err()
			}
		}
		return dial(ctx, network, address)
	}
	started := time.Now()
	h.checkFault(prefix+"/"+hostA+"/ext/scm/state?since=1", 504, "host_timeout", hostA)
	if time.Since(started) > 200*time.Millisecond {
		t.Fatal("slow API did not retain the connection-acquisition deadline")
	}
	blockDial.Store(false)
	r, _ := http.NewRequestWithContext(h.ctx, "GET", h.srv.URL+prefix+"/"+hostA+"/ext/scm/state?since=1", nil)
	r.Header.Set("Authorization", "Bearer "+mainToken)
	result := make(chan error, 1)
	go func() {
		resp, err := h.client.Do(r)
		if err == nil {
			defer resp.Body.Close()
			if resp.StatusCode != 503 {
				err = errors.New("slow wait did not return host_offline")
			}
		}
		result <- err
	}()
	select {
	case <-called:
	case <-h.ctx.Done():
		t.Fatal("slow API did not reach upstream")
	}
	if out := h.command(message{Op: "offline", HostID: hostA}); !out.OK {
		t.Fatal(out.Message)
	}
	select {
	case err := <-result:
		if err != nil {
			t.Fatal(err)
		}
	case <-h.ctx.Done():
		t.Fatal("slow API survived route cancellation")
	}
}
