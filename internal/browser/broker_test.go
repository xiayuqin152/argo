package browser

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"loom/internal/auth"
	"loom/internal/events"
	"loom/internal/events/eventstest"
)

const brokerToken = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

type brokerEnv struct {
	h        *Hub
	srv      *httptest.Server
	dir      string
	sessions *auth.Sessions
}

func newBrokerEnv(t *testing.T) *brokerEnv { return newBrokerEnvWith(t, nil) }

// newBrokerEnvWith is newBrokerEnv with the hub's options adjusted by tune.
func newBrokerEnvWith(t *testing.T, tune func(*Options)) *brokerEnv {
	t.Helper()
	dir := t.TempDir()
	opts := Options{
		Layout: Layout{State: dir},
		Workspace: func(ws string) error {
			if ws == "w1" || ws == "w2" {
				return nil
			}
			return context.Canceled
		},
		Token: func() string { return brokerToken },
	}
	if tune != nil {
		tune(&opts)
	}
	h, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	h.Register(mux)
	feeds := events.New()
	h.Feed(feeds)
	feeds.Register(mux)
	sessions := auth.MemorySessions(brokerToken)
	srv := httptest.NewServer(auth.New(brokerToken, sessions).Wrap(mux))
	t.Cleanup(func() { srv.Close(); feeds.Close(); h.Close() })
	return &brokerEnv{h: h, srv: srv, dir: dir, sessions: sessions}
}

type fakeHost struct {
	t     *testing.T
	conn  *websocket.Conn
	epoch string
	rev   uint64
}

func (e *brokerEnv) dial(t *testing.T) *fakeHost {
	t.Helper()
	header := http.Header{"Authorization": {"Bearer " + brokerToken}, "Origin": {e.srv.URL}}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(e.srv.URL, "http")+"/api/browser/host", &websocket.DialOptions{HTTPHeader: header})
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeHost{t: t, conn: conn}
	var hello hostMessage
	if err := wsjson.Read(ctx, conn, &hello); err != nil {
		t.Fatal(err)
	}
	if hello.Type != "hello" || hello.Epoch == "" {
		t.Fatalf("hello: %+v", hello)
	}
	f.epoch, f.rev = hello.Epoch, hello.Revision
	return f
}

func (f *fakeHost) send(v any) {
	f.t.Helper()
	if m, ok := v.(map[string]any); ok {
		m["epoch"] = f.epoch
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := wsjson.Write(ctx, f.conn, v); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fakeHost) read() hostMessage {
	f.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for {
		var m hostMessage
		if err := wsjson.Read(ctx, f.conn, &m); err != nil {
			f.t.Fatal(err)
		}
		return m
	}
}

func (f *fakeHost) readType(kind string) hostMessage {
	f.t.Helper()
	for {
		m := f.read()
		if m.Type == kind {
			return m
		}
	}
}

func (e *brokerEnv) waitReady(t *testing.T, f *fakeHost) {
	t.Helper()
	f.send(map[string]any{"type": "ready", "protocol": 1, "revision": f.rev})
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if e.hostReady(f) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("host not ready")
}

func (e *brokerEnv) hostReady(f *fakeHost) bool {
	e.h.mu.Lock()
	defer e.h.mu.Unlock()
	return e.h.host != nil && e.h.host.epoch == f.epoch && e.h.host.ready
}

func (f *fakeHost) grant(workspace string) {
	f.t.Helper()
	f.send(map[string]any{"type": "grant", "token": "g_test", "workspace": workspace})
	m := f.readType("grantState")
	if !m.OK && m.Active == false {
		// grantState uses active, not ok; keep parsing below.
	}
	var active bool
	if raw, err := json.Marshal(m); err == nil {
		var v map[string]any
		_ = json.Unmarshal(raw, &v)
		active, _ = v["active"].(bool)
	}
	if !active {
		f.t.Fatalf("grantState not active: %+v", m)
	}
}

func (f *fakeHost) reply(id int64, result any) {
	f.t.Helper()
	f.send(map[string]any{"type": "reply", "id": id, "ok": true, "result": result})
}

func (f *fakeHost) commandID(m hostMessage) int64 {
	f.t.Helper()
	var id int64
	if err := json.Unmarshal(m.ID, &id); err != nil {
		f.t.Fatalf("command id %s: %v", m.ID, err)
	}
	return id
}

func (f *fakeHost) nextCommand() hostMessage {
	f.t.Helper()
	for {
		m := f.read()
		if m.Type == "command" {
			return m
		}
	}
}

func mustCaller(ws, run string) Caller { return Caller{WS: ws, Run: run} }

func TestBrokerAuthScopeAndCatalog(t *testing.T) {
	t.Parallel()
	e := newBrokerEnv(t)
	// Cookie/no bearer host upgrade must fail.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	bad, resp, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(e.srv.URL, "http")+"/api/browser/host", &websocket.DialOptions{HTTPHeader: http.Header{"Origin": {e.srv.URL}}})
	if err == nil {
		bad.CloseNow()
		t.Fatal("host without bearer accepted")
	}
	if resp == nil || (resp.StatusCode != http.StatusUnauthorized && resp.StatusCode != http.StatusForbidden) {
		t.Fatalf("bad host status %v", resp)
	}
	f := e.dial(t)
	defer f.conn.CloseNow()
	e.waitReady(t, f)
	if got, err := e.h.Do(context.Background(), mustCaller("w1", "r1"), Params{Op: "tabs"}); err != nil {
		t.Fatal(err)
	} else {
		m := got.(map[string]any)
		if m["revision"] == nil || m["host"] == nil {
			t.Fatalf("tabs state: %+v", m)
		}
	}
	if _, err := e.h.Do(context.Background(), Caller{WS: "missing"}, Params{Op: "tabs"}); err == nil {
		t.Fatal("unknown workspace accepted")
	}
}

func TestBrokerGrantHeartbeatRevokeAndExpiry(t *testing.T) {
	t.Parallel()
	e := newBrokerEnv(t)
	now := time.Unix(1000, 0)
	var fire func()
	e.h.now = func() time.Time { return now }
	e.h.after = func(d time.Duration, fn func()) func() { fire = fn; return func() {} }
	f := e.dial(t)
	defer f.conn.CloseNow()
	e.waitReady(t, f)
	if _, err := e.h.Do(context.Background(), mustCaller("w1", "r1"), Params{Op: "open", Args: json.RawMessage(`{"url":"https://example.com/"}`)}); err == nil || !strings.Contains(err.Error(), "允许") {
		t.Fatalf("open without grant: %v", err)
	}
	f.grant("w1")
	f.send(map[string]any{"type": "heartbeat", "token": "g_test", "workspace": "w1"})
	if m := f.readType("heartbeatAck"); m.Token != "g_test" {
		t.Fatalf("heartbeat ack: %+v", m)
	}
	// Expire deterministically: advance and fire the injectable timer.
	now = now.Add(16 * time.Second)
	if fire == nil {
		t.Fatal("no grant expiry timer")
	}
	fire()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		e.h.mu.Lock()
		expired := e.h.host != nil && e.h.host.grant == nil
		e.h.mu.Unlock()
		if expired {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := e.h.Do(context.Background(), mustCaller("w1", "r1"), Params{Op: "open", Args: json.RawMessage(`{"url":"https://example.com/"}`)}); err == nil || !strings.Contains(err.Error(), "允许") {
		t.Fatalf("after expiry: %v", err)
	}
	// Drain the expiry acknowledgement, then re-grant and revoke.
	_ = f.readType("grantState")
	f.grant("w1")
	f.send(map[string]any{"type": "revoke", "token": "g_test", "workspace": "w1", "reason": "user"})
	_ = f.readType("grantState")
	f.conn.CloseNow()
	f2 := e.dial(t)
	defer f2.conn.CloseNow()
	e.waitReady(t, f2)
	if _, err := e.h.Do(context.Background(), mustCaller("w1", "r1"), Params{Op: "open", Args: json.RawMessage(`{"url":"https://example.com/"}`)}); err == nil || !strings.Contains(err.Error(), "允许") {
		t.Fatalf("reconnect restored grant: %v", err)
	}
}

func TestBrokerOpenCommitAndRevision(t *testing.T) {
	t.Parallel()
	e := newBrokerEnv(t)
	f := e.dial(t)
	defer f.conn.CloseNow()
	e.waitReady(t, f)
	f.grant("w1")
	done := make(chan any, 1)
	go func() {
		v, err := e.h.Do(context.Background(), mustCaller("w1", "r1"), Params{Op: "open", Args: json.RawMessage(`{"url":"https://example.com/"}`)})
		if err != nil {
			done <- err
			return
		}
		done <- v
	}()
	cmd := f.nextCommand()
	var id int64
	json.Unmarshal(cmd.ID, &id)
	if cmd.Op != "open" || messageTabID(cmd.Tab) == "" {
		t.Fatalf("open command: %+v", cmd)
	}
	var meta Tab
	if raw, err := json.Marshal(cmd); err != nil {
		t.Fatal(err)
	} else {
		var envelope map[string]json.RawMessage
		json.Unmarshal(raw, &envelope)
		if err := json.Unmarshal(envelope["tabMeta"], &meta); err != nil {
			t.Fatalf("tabMeta: %v %s", err, envelope["tabMeta"])
		}
	}
	if meta.ID != messageTabID(cmd.Tab) || meta.WS != "w1" || meta.Owner != "agent:r1" || meta.URL != "https://example.com/" {
		t.Fatalf("pending tab: %+v", meta)
	}
	f.reply(id, map[string]any{"tabState": map[string]any{"url": "https://example.com/", "title": "Example", "loading": false, "seq": 1}})
	v := <-done
	if err, ok := v.(error); ok {
		t.Fatal(err)
	}
	if got := v.(map[string]any)["tab"].(Tab); got.ID != messageTabID(cmd.Tab) || got.Owner != "agent:r1" {
		t.Fatalf("committed: %+v", got)
	}
	// The second command on the same connection must not require a reconnect or
	// a new ready handshake, and the grant stays active.
	go func() {
		_, err := e.h.Do(context.Background(), mustCaller("w1", "r1"), Params{Op: "snapshot"})
		if err != nil {
			done <- err
			return
		}
		done <- "ok"
	}()
	cmd2 := f.nextCommand()
	if cmd2.Op != "snapshot" || messageTabID(cmd2.Tab) != meta.ID {
		t.Fatalf("second command: %+v", cmd2)
	}
	f.reply(idOf(t, cmd2), map[string]any{"snapshot": "ok"})
	if got := <-done; got != "ok" {
		t.Fatalf("second command failed: %v", got)
	}
}

func idOf(t *testing.T, m hostMessage) int64 {
	t.Helper()
	var id int64
	if err := json.Unmarshal(m.ID, &id); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestBrokerLateOpenReplyAndClosedReasons(t *testing.T) {
	t.Parallel()
	e := newBrokerEnv(t)
	f := e.dial(t)
	defer f.conn.CloseNow()
	e.waitReady(t, f)
	f.grant("w1")
	done := make(chan any, 1)
	go func() {
		v, err := e.h.Do(context.Background(), mustCaller("w1", "r1"), Params{Op: "open", Args: json.RawMessage(`{"url":"https://late.example/"}`)})
		if err != nil {
			done <- err
			return
		}
		done <- v
	}()
	cmd := f.nextCommand()
	f.send(map[string]any{"type": "revoke", "token": "g_test", "workspace": "w1", "reason": "user"})
	if got := <-done; got == nil {
		t.Fatal("open survived revoke")
	} else if err, ok := got.(error); !ok || !strings.Contains(err.Error(), "授权") {
		t.Fatalf("open after revoke: %v", got)
	}
	// A late success for the consumed ID must not add a catalog tab.
	f.reply(idOf(t, cmd), map[string]any{"tabState": map[string]any{"url": "https://late.example/", "seq": 1}})
	time.Sleep(100 * time.Millisecond)
	e.h.mu.Lock()
	for _, tab := range e.h.state.Tabs {
		if tab.ID == messageTabID(cmd.Tab) {
			e.h.mu.Unlock()
			t.Fatalf("late open committed %s", cmd.Tab)
		}
	}
	e.h.mu.Unlock()
	// Drain the revoke acknowledgement, then adopt a native user tab.
	_ = f.readType("grantState")
	f.send(map[string]any{"type": "adopt", "requestId": "a1", "provisional": "p1", "ws": "w1", "url": "https://a/", "user": true})
	adopted := f.readType("adopted")
	var tab Tab
	raw, _ := json.Marshal(adopted)
	var envelope map[string]json.RawMessage
	_ = json.Unmarshal(raw, &envelope)
	_ = json.Unmarshal(envelope["tab"], &tab)
	if tab.ID == "" || tab.Owner != "user" || tab.WS != "w1" {
		t.Fatalf("adopted: %+v", tab)
	}
	// Explicit user close removes this tab.
	f.send(map[string]any{"type": "closed", "tab": tab.ID, "reason": "user_close"})
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		e.h.mu.Lock()
		gone := e.h.findLocked(tab.ID) == nil
		e.h.mu.Unlock()
		if gone {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	e.h.mu.Lock()
	if e.h.findLocked(tab.ID) != nil {
		e.h.mu.Unlock()
		t.Fatal("user close did not remove tab")
	}
	e.h.mu.Unlock()
	// Another adopted tab: a window/unload close reason must NOT remove it.
	f.send(map[string]any{"type": "adopt", "requestId": "a2", "provisional": "p2", "ws": "w1", "url": "https://b/", "user": true})
	adopted2 := f.readType("adopted")
	raw2, _ := json.Marshal(adopted2)
	var env2 map[string]json.RawMessage
	_ = json.Unmarshal(raw2, &env2)
	var tab2 Tab
	_ = json.Unmarshal(env2["tab"], &tab2)
	f.send(map[string]any{"type": "closed", "tab": tab2.ID, "reason": "window"})
	time.Sleep(100 * time.Millisecond)
	e.h.mu.Lock()
	if e.h.findLocked(tab2.ID) == nil {
		e.h.mu.Unlock()
		t.Fatal("window close removed catalog tab")
	}
	e.h.mu.Unlock()
}

func TestBrokerPersistenceAdoptStateAndClose(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := newCatalog()
	c.Revision = 7
	c.Next = 3
	c.Tabs = []Tab{{ID: "t1", WS: "w1", Order: 0, URL: "https://a/", Title: "A", Name: "Saved", Owner: "user", Created: "2026-01-01T00:00:00Z"}, {ID: "t2", WS: "w2", Order: 1, URL: "https://b/", Title: "B", Owner: "user", Created: "2026-01-01T00:00:00Z"}}
	c.Active = map[string]string{"w1": "t1", "w2": "t2"}
	c.Current = map[string]string{"w1/run/r1": "t1"}
	c.Origins = map[string]bool{}
	b, _ := json.Marshal(c)
	if err := osWrite(filepathJoin(dir, "tabs.json"), b); err != nil {
		t.Fatal(err)
	}
	h, err := New(Options{Layout: Layout{State: dir}, Workspace: func(ws string) error { return nil }, Token: func() string { return brokerToken }})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	// Restart loads the exact catalog.
	h.mu.Lock()
	if h.state.Revision != 7 || len(h.state.Tabs) != 2 || h.state.Tabs[0].Name != "Saved" || h.state.Next != 3 {
		h.mu.Unlock()
		t.Fatal("catalog not preserved")
	}
	h.mu.Unlock()
}

// Small wrappers keep the test file's imports explicit without hiding the
// production path.
func osWrite(path string, b []byte) error { return os.WriteFile(path, b, 0600) }
func filepathJoin(a, b string) string     { return filepath.Join(a, b) }

func (f *fakeHost) adoptTab(ws, url string) Tab {
	f.t.Helper()
	f.send(map[string]any{"type": "adopt", "requestId": "adopt-" + url, "provisional": "p-" + url, "ws": ws, "url": url, "user": true})
	m := f.readType("adopted")
	raw, _ := json.Marshal(m)
	var env map[string]json.RawMessage
	_ = json.Unmarshal(raw, &env)
	var tab Tab
	if err := json.Unmarshal(env["tab"], &tab); err != nil {
		f.t.Fatalf("adopted tab: %v", err)
	}
	return tab
}

func TestBrokerHostReplacementAndPendingFailure(t *testing.T) {
	t.Parallel()
	e := newBrokerEnv(t)
	f := e.dial(t)
	defer f.conn.CloseNow()
	e.waitReady(t, f)
	f.grant("w1")
	tab, _ := sessionOpenPage(t, e, f, mustCaller("w1", "r1"), "https://a/", false)
	done := make(chan any, 1)
	go func() {
		_, err := e.h.Do(context.Background(), mustCaller("w1", "r1"), Params{Op: "snapshot", Tab: tab.ID})
		done <- err
	}()
	_ = f.nextCommand()
	f2 := e.dial(t)
	defer f2.conn.CloseNow()
	e.waitReady(t, f2)
	if got := <-done; got == nil || !strings.Contains(got.(error).Error(), "连接已结束") {
		t.Fatalf("pending after replacement: %v", got)
	}
	// Replacement closes the old socket and the new connection has no grant.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		e.h.mu.Lock()
		ok := e.h.host != nil && e.h.host.epoch == f2.epoch && e.h.host.grant == nil
		e.h.mu.Unlock()
		if ok {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := e.h.Do(context.Background(), mustCaller("w1", "r1"), Params{Op: "snapshot", Tab: tab.ID}); err == nil || !strings.Contains(err.Error(), "允许") {
		t.Fatalf("replacement inherited grant: %v", err)
	}
}

func TestBrokerBatchStopsOnRevokeEvenWithoutBail(t *testing.T) {
	t.Parallel()
	e := newBrokerEnv(t)
	f := e.dial(t)
	defer f.conn.CloseNow()
	e.waitReady(t, f)
	f.grant("w1")
	tab, _ := sessionOpenPage(t, e, f, mustCaller("w1", "r1"), "https://a/", false)
	done := make(chan any, 1)
	go func() {
		v, err := e.h.Do(context.Background(), mustCaller("w1", "r1"), Params{Op: "batch", Commands: []Params{
			{Op: "snapshot", Tab: tab.ID},
			{Op: "snapshot", Tab: tab.ID},
		}})
		if err != nil {
			done <- err
			return
		}
		done <- v
	}()
	cmd := f.nextCommand()
	f.send(map[string]any{"type": "revoke", "token": "g_test", "workspace": "w1", "reason": "user"})
	got := <-done
	if err, ok := got.(error); ok {
		t.Fatalf("batch returned error: %v", err)
	}
	results := got.(map[string]any)["results"].([]StepResult)
	if len(results) != 1 || results[0].Code != 3 {
		t.Fatalf("batch did not stop on revoke: %+v", results)
	}
	// No second command was sent.
	_ = cmd
}

func TestBrokerStateSeqNameAndRestart(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	h, err := New(Options{Layout: Layout{State: dir}, Workspace: func(ws string) error { return nil }, Token: func() string { return brokerToken }})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(auth.New(brokerToken, auth.MemorySessions(brokerToken)).Wrap(func() *http.ServeMux { m := http.NewServeMux(); h.Register(m); return m }()))
	defer srv.Close()
	// Start a host through the same helper shape.
	header := http.Header{"Authorization": {"Bearer " + brokerToken}, "Origin": {srv.URL}}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/api/browser/host", &websocket.DialOptions{HTTPHeader: header})
	if err != nil {
		t.Fatal(err)
	}
	var hello hostMessage
	_ = wsjson.Read(ctx, conn, &hello)
	f := &fakeHost{t: t, conn: conn, epoch: hello.Epoch, rev: hello.Revision}
	f.send(map[string]any{"type": "ready", "protocol": 1, "revision": hello.Revision})
	time.Sleep(50 * time.Millisecond)
	tab := f.adoptTab("w1", "https://a/")
	f.send(map[string]any{"type": "state", "tab": tab.ID, "seq": 2, "fields": map[string]any{"title": "New", "url": "https://a/new", "takeover": false}})
	f.send(map[string]any{"type": "state", "tab": tab.ID, "seq": 1, "fields": map[string]any{"title": "Stale", "url": "https://a/stale"}})
	time.Sleep(100 * time.Millisecond)
	h.mu.Lock()
	if got := h.findLocked(tab.ID).Title; got != "New" {
		h.mu.Unlock()
		t.Fatalf("late lower seq applied: %q", got)
	}
	h.mu.Unlock()
	f.send(map[string]any{"type": "ui", "requestId": "u1", "action": "rename", "ws": "w1", "tab": tab.ID, "name": "Saved"})
	_ = f.readType("uiResult")
	f.send(map[string]any{"type": "state", "tab": tab.ID, "seq": 3, "fields": map[string]any{"title": "Page title"}})
	time.Sleep(100 * time.Millisecond)
	h.mu.Lock()
	t2 := h.findLocked(tab.ID)
	if t2.Name != "Saved" || t2.Title != "Page title" {
		h.mu.Unlock()
		t.Fatalf("name/title: %+v", t2)
	}
	h.mu.Unlock()
	f.conn.CloseNow()
	h.Close()
	h2, err := New(Options{Layout: Layout{State: dir}, Workspace: func(ws string) error { return nil }, Token: func() string { return brokerToken }})
	if err != nil {
		t.Fatal(err)
	}
	defer h2.Close()
	h2.mu.Lock()
	got := h2.findLocked(tab.ID)
	if got == nil || got.Name != "Saved" || got.WS != "w1" || h2.state.Next < 2 {
		h2.mu.Unlock()
		t.Fatalf("restart lost catalog: %+v", got)
	}
	h2.mu.Unlock()
}

func TestBrokerHTTPMetadataOnlyAndRemovedRoutes(t *testing.T) {
	t.Parallel()
	e := newBrokerEnv(t)
	f := e.dial(t)
	defer f.conn.CloseNow()
	e.waitReady(t, f)
	get := func(path string) (*http.Response, []byte) {
		req, _ := http.NewRequest("GET", e.srv.URL+path, nil)
		req.Header.Set("Authorization", "Bearer "+brokerToken)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp, b
	}
	resp, body := get("/api/browser/tabs?ws=w1")
	if resp.StatusCode != 200 || !strings.Contains(string(body), `"host"`) {
		t.Fatalf("tabs: %d %s", resp.StatusCode, body)
	}
	// HTTP cannot execute a page op.
	req, _ := http.NewRequest("POST", e.srv.URL+"/api/browser/command?ws=w1", strings.NewReader(`{"op":"open","args":{"url":"https://x/"}}`))
	req.Header.Set("Authorization", "Bearer "+brokerToken)
	req.Header.Set("Content-Type", "application/json")
	post, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer post.Body.Close()
	if post.StatusCode != 403 {
		t.Fatalf("HTTP page op status %d", post.StatusCode)
	}
}

func TestBrokerHelloCarriesAllWorkspaceCatalog(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := newCatalog()
	c.Revision = 7
	c.Next = 3
	c.Tabs = []Tab{
		{ID: "t1", WS: "w1", Order: 0, URL: "https://a/", Title: "A", Owner: "user", Created: "2026-01-01T00:00:00Z"},
		{ID: "t2", WS: "w2", Order: 1, URL: "https://b/", Title: "B", Owner: "agent:r1", Created: "2026-01-01T00:00:00Z"},
	}
	c.Active = map[string]string{"w1": "t1", "w2": "t2"}
	c.Current = map[string]string{"w1/run/r1": "t1", "w2/run/r2": "t2"}
	c.Origins = map[string]bool{}
	b, _ := json.Marshal(c)
	if err := os.WriteFile(filepath.Join(dir, "tabs.json"), b, 0600); err != nil {
		t.Fatal(err)
	}
	h, err := New(Options{Layout: Layout{State: dir}, Workspace: func(ws string) error { return nil }, Token: func() string { return brokerToken }})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	mux := http.NewServeMux()
	h.Register(mux)
	srv := httptest.NewServer(auth.New(brokerToken, auth.MemorySessions(brokerToken)).Wrap(mux))
	defer srv.Close()
	header := http.Header{"Authorization": {"Bearer " + brokerToken}, "Origin": {srv.URL}}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/api/browser/host", &websocket.DialOptions{HTTPHeader: header})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	var hello hostMessage
	if err := wsjson.Read(ctx, conn, &hello); err != nil {
		t.Fatal(err)
	}
	if hello.Type != "hello" || hello.Revision != 7 {
		t.Fatalf("hello: %+v", hello)
	}
	if hello.Catalog["revision"] != float64(7) {
		t.Fatalf("catalog revision: %+v", hello.Catalog["revision"])
	}
	tabs, _ := hello.Catalog["tabs"].([]any)
	active, _ := hello.Catalog["active"].(map[string]any)
	workspaces, _ := hello.Catalog["workspaces"].([]any)
	if len(tabs) != 2 || active["w1"] != "t1" || active["w2"] != "t2" || len(workspaces) != 2 {
		t.Fatalf("catalog all workspaces: %+v", hello.Catalog)
	}
}

func TestBrokerEmptyCatalogIsJSONArray(t *testing.T) {
	t.Parallel()
	e := newBrokerEnv(t)
	f := e.dial(t)
	defer f.conn.CloseNow()
	if f.rev != 1 {
		t.Fatalf("empty revision %d", f.rev)
	}
	// Re-read hello already consumed by dial? dial retains no catalog; use a
	// fresh host on the same env after ready to exercise the current catalog.
	e.waitReady(t, f)
	e.h.mu.Lock()
	c := e.h.catalogLocked()
	e.h.mu.Unlock()
	tabs, ok := c["tabs"].([]Tab)
	if !ok || tabs == nil || len(tabs) != 0 {
		t.Fatalf("tabs must be an empty non-nil array: %#v", c["tabs"])
	}
	raw, _ := json.Marshal(c)
	if !strings.Contains(string(raw), `"tabs":[]`) {
		t.Fatalf("empty catalog JSON: %s", raw)
	}
}

func TestBrokerEventsCarryExactWS(t *testing.T) {
	t.Parallel()
	e := newBrokerEnv(t)
	f := e.dial(t)
	defer f.conn.CloseNow()
	e.waitReady(t, f)
	host := strings.TrimPrefix(e.srv.URL, "http://")
	c := eventstest.Dial(t, host, eventstest.Header(host, brokerToken), nil)
	c.Subscribe("browser", "w1", nil)
	first := c.NextData("browser", "tabs", 10*time.Second)
	var m map[string]any
	if err := json.Unmarshal(first.Data, &m); err != nil {
		t.Fatal(err)
	}
	if first.WS != "w1" || m["type"] != "tabs" || m["ws"] != "w1" {
		t.Fatalf("initial event scope: %+v %+v", first, m)
	}
	// A grant produces a host event; every event envelope has ws.
	f.grant("w1")
	hostEvent := c.NextData("browser", "host", 10*time.Second)
	var h map[string]any
	if err := json.Unmarshal(hostEvent.Data, &h); err != nil {
		t.Fatal(err)
	}
	if hostEvent.WS != "w1" || h["ws"] != "w1" {
		t.Fatalf("host event scope: %+v %+v", hostEvent, h)
	}
	f.send(map[string]any{"type": "state", "tab": "missing", "seq": 1, "fields": map[string]any{}})
}

func TestBrokerErrorTable(t *testing.T) {
	t.Parallel()
	cases := []struct {
		err          error
		status, exit int
		code         string
	}{
		{fault(400, "usage", "u"), 400, 2, "usage"},
		{fault(400, "unsupported", "u"), 400, 1, "unsupported"},
		{fault(404, "workspace_not_found", "w"), 404, 1, "workspace_not_found"},
		{fault(403, "control_required", "c"), 403, 3, "control_required"},
		{fault(409, "control_revoked", "c"), 409, 3, "control_revoked"},
		{hostError(hostReply{Code: "timeout", Error: "t"}), 504, 1, "timeout"},
		{hostError(hostReply{Code: "forbidden", Error: "f"}), 403, 1, "forbidden"},
		{hostError(hostReply{Code: "blocked_egress", Error: "这台远程的浏览器没有经远程出网，不能打开远程上的环回地址"}), 403, 1, "blocked_egress"},
		{hostError(hostReply{Code: "cancelled", Error: "c"}), 409, 1, "cancelled"},
	}
	for _, c := range cases {
		var f *Fault
		if !errors.As(c.err, &f) || f.Status != c.status || f.Exit != c.exit || f.Code != c.code {
			t.Fatalf("%+v => %#v", c, c.err)
		}
	}
	if !fatalBatch(hostError(hostReply{Code: "timeout", Error: "t"})) {
		t.Fatal("batch must stop on timeout")
	}
	if err := resolveFault(errors.New("binding mismatch")); faultCode(err) != "scope_mismatch" {
		t.Fatalf("resolve error mapping: %v", err)
	}
}

func TestBrokerCatalogPrecedesCommandAfterMissingRevision(t *testing.T) {
	t.Parallel()
	e := newBrokerEnv(t)
	f := e.dial(t)
	defer f.conn.CloseNow()
	e.waitReady(t, f)
	f.grant("w1")
	tab, _ := sessionOpenPage(t, e, f, mustCaller("w1", "r1"), "https://a/", false)
	e.h.mu.Lock()
	hs := e.h.host
	e.h.mu.Unlock()
	hs.outMu.Lock()
	hs.sentRevision = 0 // simulate a host that missed the latest catalog
	hs.outMu.Unlock()
	done := make(chan any, 1)
	go func() {
		_, err := e.h.Do(context.Background(), mustCaller("w1", "r1"), Params{Op: "snapshot", Tab: tab.ID})
		if err != nil {
			done <- err
			return
		}
		done <- "ok"
	}()
	var sawCatalog bool
	for {
		m := f.read()
		if m.Type == "catalog" {
			sawCatalog = true
			continue
		}
		if m.Type == "command" {
			if !sawCatalog {
				t.Fatal("command arrived before required catalog")
			}
			f.reply(idOf(t, m), map[string]any{"snapshot": "ok"})
			break
		}
	}
	if got := <-done; got != "ok" {
		t.Fatalf("command after catalog: %v", got)
	}
}

func TestBrokerClosedAckAndOpenRollback(t *testing.T) {
	t.Parallel()
	e := newBrokerEnv(t)
	f := e.dial(t)
	defer f.conn.CloseNow()
	e.waitReady(t, f)
	f.grant("w1")
	// Invalid open result must be rejected and rollback requested.
	done := make(chan any, 1)
	go func() {
		v, err := e.h.Do(context.Background(), mustCaller("w1", "r1"), Params{Op: "open", Args: json.RawMessage(`{"url":"https://a/"}`)})
		if err != nil {
			done <- err
			return
		}
		done <- v
	}()
	cmd := f.nextCommand()
	f.reply(idOf(t, cmd), map[string]any{})
	if got := <-done; got == nil {
		t.Fatal("invalid open succeeded")
	}
	for {
		m := f.read()
		if m.Type == "rollback" {
			break
		}
		if m.Type == "catalog" {
			continue
		}
	}
	// Adopt a tab, then explicit close and duplicate close are acknowledged.
	tab := f.adoptTab("w1", "https://a/")
	f.send(map[string]any{"type": "closed", "tab": tab.ID, "reason": "user_close"})
	ack := f.readType("closedAck")
	if ack.OK != true {
		t.Fatalf("closedAck: %+v", ack)
	}
	f.send(map[string]any{"type": "closed", "tab": tab.ID, "reason": "user_close"})
	ack = f.readType("closedAck")
	if ack.OK != true {
		t.Fatalf("duplicate closedAck: %+v", ack)
	}
	f.send(map[string]any{"type": "closed", "tab": tab.ID, "reason": "window"})
	ack = f.readType("closedAck")
	if ack.OK == true || ack.Code != "usage" {
		t.Fatalf("window close must be rejected: %+v", ack)
	}
}

func TestBrokerReadyDeadlineClearsHost(t *testing.T) {
	t.Parallel()
	e := newBrokerEnv(t)
	fire := make(chan func(), 1)
	e.h.after = func(d time.Duration, fn func()) func() {
		select {
		case fire <- fn:
		default:
		}
		return func() {}
	}
	f := e.dial(t)
	defer f.conn.CloseNow()
	var fn func()
	select {
	case fn = <-fire:
	case <-time.After(2 * time.Second):
		t.Fatal("ready deadline not armed")
	}
	fn()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		e.h.mu.Lock()
		detached := e.h.host == nil
		e.h.mu.Unlock()
		if detached {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("ready timeout did not detach host")
}

func TestBrokerOpenRevokeRollsBack(t *testing.T) {
	t.Parallel()
	e := newBrokerEnv(t)
	f := e.dial(t)
	defer f.conn.CloseNow()
	e.waitReady(t, f)
	f.grant("w1")
	done := make(chan any, 1)
	go func() {
		v, err := e.h.Do(context.Background(), mustCaller("w1", "r1"), Params{Op: "open", Args: json.RawMessage(`{"url":"https://revoked.example/"}`)})
		if err != nil {
			done <- err
			return
		}
		done <- v
	}()
	cmd := f.nextCommand()
	f.send(map[string]any{"type": "revoke", "token": "g_test", "workspace": "w1", "reason": "user"})
	got := <-done
	if _, ok := got.(error); !ok {
		t.Fatalf("revoked open succeeded: %v", got)
	}
	sawRollback := false
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && !sawRollback {
		m := f.read()
		if m.Type == "rollback" && messageTabID(m.Tab) == messageTabID(cmd.Tab) {
			sawRollback = true
		}
	}
	if !sawRollback {
		t.Fatal("no explicit rollback for uncommitted revoke")
	}
	e.h.mu.Lock()
	for _, tab := range e.h.state.Tabs {
		if tab.ID == messageTabID(cmd.Tab) {
			e.h.mu.Unlock()
			t.Fatal("revoked open committed")
		}
	}
	e.h.mu.Unlock()
}

func TestBrokerScreenshotResultValidation(t *testing.T) {
	t.Parallel()
	e := newBrokerEnv(t)
	f := e.dial(t)
	defer f.conn.CloseNow()
	e.waitReady(t, f)
	f.grant("w1")
	tab, _ := sessionOpenPage(t, e, f, mustCaller("w1", "r1"), "https://a/", false)
	done := make(chan any, 1)
	go func() {
		v, err := e.h.Do(context.Background(), mustCaller("w1", "r1"), Params{Op: "screenshot", Tab: tab.ID})
		if err != nil {
			done <- err
			return
		}
		done <- v
	}()
	cmd := f.nextCommand()
	f.reply(idOf(t, cmd), map[string]any{"png": "not base64"})
	if got := <-done; got == nil {
		t.Fatal("invalid screenshot accepted")
	}
}

func TestBrokerCatalogLoadRejectsInvalidState(t *testing.T) {
	t.Parallel()
	cases := []catalog{
		{Version: 1, Next: 2, Revision: 1, Tabs: []Tab{{ID: "bad", WS: "w1"}}, Current: map[string]string{}, Active: map[string]string{}, Origins: map[string]bool{}},
		{Version: 1, Next: 3, Revision: 1, Tabs: []Tab{{ID: "t1", WS: "w1"}, {ID: "t1", WS: "w1"}}, Current: map[string]string{}, Active: map[string]string{}, Origins: map[string]bool{}},
		{Version: 1, Next: 2, Revision: 1, Tabs: []Tab{{ID: "t1", WS: "w1"}}, Current: map[string]string{}, Active: map[string]string{"w2": "t1"}, Origins: map[string]bool{}},
		{Version: 1, Next: 2, Revision: 1, Tabs: []Tab{{ID: "t1", WS: "w1"}}, Current: map[string]string{"w2/run/r": "t1"}, Active: map[string]string{}, Origins: map[string]bool{}},
	}
	for i, c := range cases {
		dir := t.TempDir()
		b, _ := json.Marshal(c)
		if err := os.WriteFile(filepath.Join(dir, "tabs.json"), b, 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := loadCatalog(dir); err == nil {
			t.Fatalf("invalid catalog %d accepted", i)
		}
	}
}

func TestBrokerScreenshotValidResultWithoutCopy(t *testing.T) {
	t.Parallel()
	e := newBrokerEnv(t)
	f := e.dial(t)
	defer f.conn.CloseNow()
	e.waitReady(t, f)
	f.grant("w1")
	tab, _ := sessionOpenPage(t, e, f, mustCaller("w1", "r1"), "https://a/", false)
	done := make(chan any, 1)
	go func() {
		v, err := e.h.Do(context.Background(), mustCaller("w1", "r1"), Params{Op: "screenshot", Tab: tab.ID})
		if err != nil {
			done <- err
			return
		}
		done <- v
	}()
	cmd := f.nextCommand()
	const onePNG = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+a0x8AAAAASUVORK5CYII="
	f.reply(idOf(t, cmd), map[string]any{"png": onePNG, "width": 1, "height": 1, "bytes": 70})
	v := <-done
	m, ok := v.(map[string]any)
	if !ok || m["png"] != onePNG {
		t.Fatalf("valid screenshot result lost: %v", v)
	}
}

func TestBrokerInitialStaleReadyResyncs(t *testing.T) {
	t.Parallel()
	e := newBrokerEnv(t)
	f := e.dial(t)
	defer f.conn.CloseNow()
	f.send(map[string]any{"type": "ready", "protocol": 1, "revision": 0})
	cat := f.readType("catalog")
	if cat.Revision != f.rev {
		t.Fatalf("resync revision %d want %d", cat.Revision, f.rev)
	}
	e.h.mu.Lock()
	ready := e.h.host != nil && e.h.host.ready
	e.h.mu.Unlock()
	if ready {
		t.Fatal("stale ready incorrectly marked ready")
	}
	f.send(map[string]any{"type": "ready", "protocol": 1, "revision": f.rev})
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		e.h.mu.Lock()
		ready = e.h.host != nil && e.h.host.ready
		e.h.mu.Unlock()
		if ready {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !ready {
		t.Fatal("second ready did not complete handshake")
	}
	f.grant("w1")
	tab, _ := sessionOpenPage(t, e, f, mustCaller("w1", "r1"), "https://a/", false)
	done := make(chan any, 1)
	go func() {
		v, err := e.h.Do(context.Background(), mustCaller("w1", "r1"), Params{Op: "snapshot", Tab: tab.ID})
		if err != nil {
			done <- err
			return
		}
		done <- v
	}()
	cmd := f.nextCommand()
	f.reply(idOf(t, cmd), map[string]any{"snapshot": "ok"})
	if got := <-done; got == nil {
		t.Fatal("command after two-stage ready failed")
	}
}

func TestBrokerCloseClosesHostSocket(t *testing.T) {
	t.Parallel()
	e := newBrokerEnv(t)
	f := e.dial(t)
	e.waitReady(t, f)
	f.grant("w1")
	e.h.Close()
	done := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_, _, err := f.conn.Read(ctx)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("host socket still readable after Close")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("host socket not closed")
	}
	e.h.mu.Lock()
	if e.h.host != nil {
		e.h.mu.Unlock()
		t.Fatal("host state retained after Close")
	}
	e.h.mu.Unlock()
}

func TestBrokerRejectUnsuccessfulAndMalformedReplies(t *testing.T) {
	t.Parallel()
	e := newBrokerEnv(t)
	f := e.dial(t)
	defer f.conn.CloseNow()
	e.waitReady(t, f)
	f.grant("w1")
	tab, _ := sessionOpenPage(t, e, f, mustCaller("w1", "r1"), "https://a/", false)
	run := func(reply map[string]any) error {
		done := make(chan error, 1)
		go func() {
			_, err := e.h.Do(context.Background(), mustCaller("w1", "r1"), Params{Op: "snapshot", Tab: tab.ID})
			done <- err
		}()
		cmd := f.nextCommand()
		reply["id"] = idOf(t, cmd)
		f.send(reply)
		return <-done
	}
	for name, reply := range map[string]map[string]any{
		"ok false missing error": {"type": "reply", "ok": false},
		"ok true missing result": {"type": "reply", "ok": true},
		"ok true null result":    {"type": "reply", "ok": true, "result": nil},
		"ok true contradictory":  {"type": "reply", "ok": true, "result": map[string]any{}, "error": "contradiction"},
		"ok true non-object":     {"type": "reply", "ok": true, "result": json.RawMessage(`[]`)},
	} {
		err := run(reply)
		if err == nil {
			t.Fatalf("%s became success", name)
		}
		var f *Fault
		if !errors.As(err, &f) || f.Status != 500 || f.Exit != 1 {
			t.Fatalf("%s fault: %#v", name, err)
		}
	}
	// A successful empty object remains valid for a mutating/read op.
	if err := run(map[string]any{"type": "reply", "ok": true, "result": map[string]any{}}); err != nil {
		t.Fatalf("legitimate empty object rejected: %v", err)
	}
	// A malformed successful open must fail and request rollback.
	done := make(chan error, 1)
	go func() {
		_, err := e.h.Do(context.Background(), mustCaller("w1", "r1"), Params{Op: "open", Args: json.RawMessage(`{"url":"https://bad-open/","new":true}`)})
		done <- err
	}()
	cmd := f.nextCommand()
	f.send(map[string]any{"type": "reply", "id": idOf(t, cmd), "ok": true})
	if err := <-done; err == nil {
		t.Fatal("malformed open accepted")
	}
	sawRollback := false
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && !sawRollback {
		m := f.read()
		if m.Type == "rollback" {
			sawRollback = true
		}
	}
	if !sawRollback {
		t.Fatal("malformed open did not rollback")
	}
	e.h.mu.Lock()
	for _, x := range e.h.state.Tabs {
		if x.URL == "https://bad-open/" {
			e.h.mu.Unlock()
			t.Fatal("malformed open committed")
		}
	}
	e.h.mu.Unlock()
}

func TestBrokerRollbackRestoresExactMapsAndRestart(t *testing.T) {
	t.Parallel()
	e := newBrokerEnv(t)
	e.h.mu.Lock()
	before, _ := json.Marshal(e.h.state)
	// A directory in place of tabs.json makes the write fail.
	os.Remove(filepath.Join(e.dir, "tabs.json"))
	if err := os.Mkdir(filepath.Join(e.dir, "tabs.json"), 0700); err != nil {
		e.h.mu.Unlock()
		t.Fatal(err)
	}
	e.h.state.Tabs = append(e.h.state.Tabs, Tab{ID: "t1", WS: "w1", URL: "https://example.com"})
	e.h.state.Active["w1"] = "t1"
	e.h.state.Current["w1/user"] = "t1"
	if err := e.h.saveLocked(); err == nil {
		e.h.mu.Unlock()
		t.Fatal("expected save failure")
	}
	after, _ := json.Marshal(e.h.state)
	if string(before) != string(after) {
		e.h.mu.Unlock()
		t.Fatalf("rollback maps not exact: %s", after)
	}
	if err := os.Remove(filepath.Join(e.dir, "tabs.json")); err != nil {
		e.h.mu.Unlock()
		t.Fatal(err)
	}
	if err := e.h.saveLocked(); err != nil {
		e.h.mu.Unlock()
		t.Fatal(err)
	}
	e.h.mu.Unlock()
	h2, err := New(Options{Layout: Layout{State: e.dir}, Workspace: func(string) error { return nil }, Token: func() string { return brokerToken }})
	if err != nil {
		t.Fatal(err)
	}
	defer h2.Close()
	h2.mu.Lock()
	if len(h2.state.Tabs) != 0 || len(h2.state.Active) != 0 || len(h2.state.Current) != 0 {
		h2.mu.Unlock()
		t.Fatalf("restart retained failed transaction: %+v", h2.state)
	}
	h2.mu.Unlock()
}

func TestBrokerUseReturnsImmutableSnapshot(t *testing.T) {
	t.Parallel()
	e := newBrokerEnv(t)
	f := e.dial(t)
	defer f.conn.CloseNow()
	e.waitReady(t, f)
	f.grant("w1")
	tab, _ := sessionOpenPage(t, e, f, mustCaller("w1", "r1"), "https://a/", false)
	v, err := e.h.Do(context.Background(), mustCaller("w1", "r1"), Params{Op: "use", Tab: tab.ID})
	if err != nil {
		t.Fatal(err)
	}
	before, _ := json.Marshal(v)
	e.h.mu.Lock()
	e.h.findLocked(tab.ID).Title = "new title"
	e.h.mu.Unlock()
	after, _ := json.Marshal(v)
	if string(before) != string(after) {
		t.Fatalf("use result aliases catalog: %s != %s", before, after)
	}
}

func TestBrokerFaultConstructionNormalizesRealCallsites(t *testing.T) {
	t.Parallel()
	cases := []struct {
		err          error
		status, exit int
		code         string
	}{
		{faultFor("failed", "invalid open"), 500, 1, "failed"},
		{faultFor("unsupported", "no clipboard"), 400, 1, "unsupported"},
		{fault(503, "control_required", "needs grant"), 403, 3, "control_required"},
		{fault(400, "usage", "bad"), 400, 2, "usage"},
	}
	for _, c := range cases {
		var f *Fault
		if !errors.As(c.err, &f) || f.Status != c.status || f.Exit != c.exit || f.Code != c.code {
			t.Fatalf("%+v => %#v", c, c.err)
		}
	}
}

func TestBrokerScreenshotSavePathFlow(t *testing.T) {
	t.Parallel()
	const onePNG = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+a0x8AAAAASUVORK5CYII="

	// 1. Without SaveScreenshot hook, savePath fails explicitly BEFORE calling Mac.
	eNoHook := newBrokerEnv(t)
	fNoHook := eNoHook.dial(t)
	defer fNoHook.conn.CloseNow()
	eNoHook.waitReady(t, fNoHook)
	fNoHook.grant("w1")
	tabNoHook, _ := sessionOpenPage(t, eNoHook, fNoHook, mustCaller("w1", "r1"), "https://a/", false)
	if _, err := eNoHook.h.Do(context.Background(), mustCaller("w1", "r1"), Params{
		Op:   "screenshot",
		Tab:  tabNoHook.ID,
		Args: json.RawMessage(`{"savePath":"/work/out.png"}`),
	}); err == nil || !strings.Contains(err.Error(), "不可用") {
		t.Fatalf("expected unsupported error without SaveScreenshot hook, got: %v", err)
	}

	// 2. With hooks: fail-fast BEFORE calling Mac, strip savePath before Mac, and write validated PNG.
	var checkedPaths []string
	var savedBytes []byte
	var saveCalls int
	e := newBrokerEnvWith(t, func(o *Options) {
		o.CheckScreenshotSavePath = func(_ context.Context, _ Caller, path string) (string, error) {
			checkedPaths = append(checkedPaths, path)
			if strings.HasPrefix(path, "/forbidden") {
				return "", fault(403, "forbidden", "路径不允许")
			}
			return "/canonical" + path, nil
		}
		o.SaveScreenshot = func(_ context.Context, _ Caller, path string, png []byte) (string, error) {
			saveCalls++
			savedBytes = append([]byte(nil), png...)
			return "/canonical" + path, nil
		}
	})
	f := e.dial(t)
	defer f.conn.CloseNow()
	e.waitReady(t, f)
	f.grant("w1")
	tab, _ := sessionOpenPage(t, e, f, mustCaller("w1", "r1"), "https://a/", false)

	// Monitor host commands in background so we can prove forbidden savePath never reaches Mac.
	cmds := make(chan hostMessage, 4)
	go func() {
		for {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			var m hostMessage
			err := wsjson.Read(ctx, f.conn, &m)
			cancel()
			if err != nil {
				return
			}
			if m.Type == "command" {
				cmds <- m
			}
		}
	}()

	// Forbidden savePath fails fast without calling Mac.
	if _, err := e.h.Do(context.Background(), mustCaller("w1", "r1"), Params{
		Op:   "screenshot",
		Tab:  tab.ID,
		Args: json.RawMessage(`{"savePath":"/forbidden/pwn.png","width":1440}`),
	}); err == nil || !strings.Contains(err.Error(), "路径不允许") {
		t.Fatalf("expected pre-capture forbidden error, got: %v", err)
	}
	select {
	case unexpected := <-cmds:
		t.Fatalf("Mac must not receive command when CheckScreenshotSavePath fails: %+v", unexpected)
	case <-time.After(100 * time.Millisecond):
	}
	if saveCalls != 0 {
		t.Fatalf("SaveScreenshot called %d times on pre-check failure", saveCalls)
	}

	// Valid savePath: Mac receives widescreen args WITHOUT savePath; daemon saves PNG & sets savedPath/bytes.
	done := make(chan any, 1)
	go func() {
		v, err := e.h.Do(context.Background(), mustCaller("w1", "r1"), Params{
			Op:   "screenshot",
			Tab:  tab.ID,
			Args: json.RawMessage(`{"savePath":"/ok/fig.png","width":1440,"height":900,"full":true,"scrollSelector":"#app","hideSelectors":[".nav"]}`),
		})
		if err != nil {
			done <- err
			return
		}
		done <- v
	}()
	cmd := <-cmds
	if cmd.Op != "screenshot" {
		t.Fatalf("unexpected op: %+v", cmd)
	}
	if _, leaked := cmd.Args["savePath"]; leaked {
		t.Fatalf("savePath leaked to Mac host: %+v", cmd.Args)
	}
	if cmd.Args["width"] != float64(1440) || cmd.Args["height"] != float64(900) || cmd.Args["scrollSelector"] != "#app" {
		t.Fatalf("widescreen args not forwarded to Mac: %+v", cmd.Args)
	}
	f.reply(idOf(t, cmd), map[string]any{"png": onePNG, "width": 1440, "height": 900, "offscreen": true})
	v := <-done
	m, ok := v.(map[string]any)
	if !ok {
		t.Fatalf("unexpected result: %v", v)
	}
	if m["png"] != onePNG || m["savedPath"] != "/canonical/ok/fig.png" || m["bytes"] != len(savedBytes) || !IsPNG(savedBytes) || saveCalls != 1 {
		t.Fatalf("unexpected saved result: %+v (saveCalls=%d, pngLen=%d)", m, saveCalls, len(savedBytes))
	}

	// Invalid PNG from Mac must NOT invoke SaveScreenshot.
	done2 := make(chan error, 1)
	go func() {
		_, err := e.h.Do(context.Background(), mustCaller("w1", "r1"), Params{
			Op:   "screenshot",
			Tab:  tab.ID,
			Args: json.RawMessage(`{"savePath":"/ok/bad.png"}`),
		})
		done2 <- err
	}()
	cmd2 := <-cmds
	f.reply(idOf(t, cmd2), map[string]any{"png": "bm90LXBuZw=="}) // "not-png"
	if err := <-done2; err == nil {
		t.Fatal("invalid PNG accepted")
	}
	if saveCalls != 1 {
		t.Fatalf("SaveScreenshot must not run on invalid PNG (calls=%d)", saveCalls)
	}
}

func TestBrokerScreenshotTakeoverPolicy(t *testing.T) {
	t.Parallel()
	const onePNG = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+a0x8AAAAASUVORK5CYII="

	// (a) UD-04: idle taken-over tab is released before dispatching mutating live screenshot.
	t.Run("idle takeover released for mutating live screenshot", func(t *testing.T) {
		t.Parallel()
		e := newBrokerEnv(t)
		f := e.dial(t)
		defer f.conn.CloseNow()
		tab := takenTab(t, e, f)
		e.idleReport(t, f, tab, true)

		done := make(chan error, 1)
		go func() {
			_, err := e.h.Do(context.Background(), mustCaller("w1", "r1"), Params{
				Op:   "screenshot",
				Tab:  tab,
				Args: json.RawMessage(`{"full":true}`),
			})
			done <- err
		}()
		sawRelease := false
		for {
			m := f.read()
			if m.Type == "catalog" && takeoverIn(m, tab) == false {
				sawRelease = true
			}
			if m.Type == "command" {
				if !sawRelease {
					t.Fatal("mutating screenshot command arrived before idle takeover release catalog")
				}
				if m.Op != "screenshot" || messageTabID(m.Tab) != tab {
					t.Fatalf("unexpected command: %+v", m)
				}
				f.reply(f.commandID(m), map[string]any{"png": onePNG, "width": 1, "height": 1})
				break
			}
		}
		if err := <-done; err != nil {
			t.Fatalf("mutating live screenshot after idle release failed: %v", err)
		}
		if got := e.tab(tab); got.Takeover || got.AgentWaiting {
			t.Fatalf("tab still marked takeover/waiting after release: %+v", got)
		}
	})

	// (b) Actively held tab rejects mutating live screenshots with 409 takeover,
	// marks AgentWaiting, sends historyRejected, and never sends a host command or browserActivity.
	t.Run("active takeover rejects mutating live screenshot and marks waiting", func(t *testing.T) {
		t.Parallel()
		e := newBrokerEnv(t)
		f := e.dial(t)
		defer f.conn.CloseNow()
		tab := takenTab(t, e, f)
		sub := e.events(t, "w1")

		msgs := make(chan hostMessage, 64)
		go func() {
			for {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				var m hostMessage
				err := wsjson.Read(ctx, f.conn, &m)
				cancel()
				if err != nil {
					return
				}
				msgs <- m
			}
		}()

		mutatingArgs := []string{
			`{"full":true}`,
			`{"ref":"@e1"}`,
			`{"selector":".card"}`,
			`{"clip":[0,0,100,100]}`,
			`{"padding":16}`,
			`{"full":true,"scrollSelector":"#main"}`,
		}
		for _, rawArgs := range mutatingArgs {
			_, err := e.h.Do(context.Background(), mustCaller("w1", "r1"), Params{
				Op:   "screenshot",
				Tab:  tab,
				Args: json.RawMessage(rawArgs),
			})
			var flt *Fault
			if !errors.As(err, &flt) || flt.Code != "takeover" || flt.Status != 409 || flt.Exit != 1 {
				t.Fatalf("args %s: got %#v, want 409 takeover Fault", rawArgs, err)
			}
		}
		if got := e.tab(tab); !got.Takeover || !got.AgentWaiting {
			t.Fatalf("tab after active takeover rejection: %+v", got)
		}
		sub.waitTab(t, tab, func(m map[string]any) bool { return m["agentWaiting"] == true })

		sawHistory := 0
		sawWaitingCatalog := false
		deadline := time.After(3 * time.Second)
		for sawHistory < len(mutatingArgs) || !sawWaitingCatalog {
			select {
			case m := <-msgs:
				if m.Type == "command" {
					t.Fatalf("host must not receive command for rejected mutating screenshot: %+v", m)
				}
				if m.Type == "historyRejected" && m.Op == "screenshot" && messageTabID(m.Tab) == tab {
					sawHistory++
				}
				if m.Type == "catalog" && waitingIn(m, tab) {
					sawWaitingCatalog = true
				}
			case <-deadline:
				t.Fatalf("timed out waiting for host notices: historyRejected=%d/%d waitingCatalog=%v", sawHistory, len(mutatingArgs), sawWaitingCatalog)
			}
		}
		// Ensure no trailing command arrived and no spurious browserActivity was published.
		select {
		case m := <-msgs:
			if m.Type == "command" {
				t.Fatalf("unexpected trailing command: %+v", m)
			}
		case <-time.After(80 * time.Millisecond):
		}
		sub.mu.Lock()
		for _, ev := range sub.msgs {
			if ev["type"] == "browserActivity" && ev["op"] == "screenshot" {
				sub.mu.Unlock()
				t.Fatalf("spurious browserActivity emitted for rejected screenshot: %+v", ev)
			}
		}
		sub.mu.Unlock()
	})

	// (c) Concurrent ask-user (h.asks[id]==true) rejects mutating live screenshot
	// even before t.Takeover flips, without setting AgentWaiting or sending command.
	t.Run("ask-user protects tab against mutating live screenshot", func(t *testing.T) {
		t.Parallel()
		e := newBrokerEnv(t)
		f := e.dial(t)
		defer f.conn.CloseNow()
		e.waitReady(t, f)
		f.grant("w1")
		tab := openTab(t, e, f)
		e.h.mu.Lock()
		e.h.asks = map[string]bool{tab: true}
		e.h.mu.Unlock()

		msgs := make(chan hostMessage, 16)
		go func() {
			for {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				var m hostMessage
				err := wsjson.Read(ctx, f.conn, &m)
				cancel()
				if err != nil {
					return
				}
				msgs <- m
			}
		}()

		for _, rawArgs := range []string{`{"full":true}`, `{"padding":12}`} {
			_, err := e.h.Do(context.Background(), mustCaller("w1", "r1"), Params{
				Op:   "screenshot",
				Tab:  tab,
				Args: json.RawMessage(rawArgs),
			})
			var flt *Fault
			if !errors.As(err, &flt) || flt.Code != "takeover" || flt.Status != 409 {
				t.Fatalf("ask-user args %s: got %#v, want 409 takeover", rawArgs, err)
			}
		}
		if got := e.tab(tab); got.AgentWaiting {
			t.Fatalf("ask-user must not set AgentWaiting: %+v", got)
		}
		sawHistory := 0
		deadline := time.After(3 * time.Second)
		for sawHistory < 2 {
			select {
			case m := <-msgs:
				if m.Type == "command" {
					t.Fatalf("host must not receive command during ask-user: %+v", m)
				}
				if m.Type == "historyRejected" && m.Op == "screenshot" && messageTabID(m.Tab) == tab {
					sawHistory++
				}
			case <-deadline:
				t.Fatalf("timed out waiting for historyRejected during ask-user: got %d/2", sawHistory)
			}
		}
	})

	// (d) Bare viewport and explicit offscreen screenshots stay readOnly during active takeover and ask-user.
	t.Run("viewport and explicit offscreen screenshots stay allowed during takeover and ask-user", func(t *testing.T) {
		t.Parallel()
		e := newBrokerEnv(t)
		f := e.dial(t)
		defer f.conn.CloseNow()
		tab := takenTab(t, e, f)
		e.h.mu.Lock()
		e.h.asks = map[string]bool{tab: true}
		e.h.mu.Unlock()

		allowedArgs := []string{
			`{}`,
			`{"padding":0}`,
			`{"annotate":true}`,
			`{"width":1440,"full":true}`,
			`{"height":900,"selector":".card"}`,
			`{"hideSelectors":[".nav"],"full":true,"scrollSelector":"#main"}`,
		}
		for _, rawArgs := range allowedArgs {
			done := make(chan error, 1)
			go func() {
				_, err := e.h.Do(context.Background(), mustCaller("w1", "r1"), Params{
					Op:   "screenshot",
					Tab:  tab,
					Args: json.RawMessage(rawArgs),
				})
				done <- err
			}()
			cmd := f.nextCommand()
			if cmd.Op != "screenshot" || messageTabID(cmd.Tab) != tab {
				t.Fatalf("args %s: unexpected command %+v", rawArgs, cmd)
			}
			f.reply(f.commandID(cmd), map[string]any{"png": onePNG, "width": 1, "height": 1})
			if err := <-done; err != nil {
				t.Fatalf("allowed screenshot %s failed during takeover: %v", rawArgs, err)
			}
		}
		if got := e.tab(tab); !got.Takeover || got.AgentWaiting {
			t.Fatalf("non-mutating screenshots altered takeover state: %+v", got)
		}
	})
}

func TestBrokerReconnectReadyPrecedesCatalogAppliedAndStateResync(t *testing.T) {
	t.Parallel()
	const hostID = "11111111-1111-4111-8111-111111111111"
	e := newBrokerEnv(t)

	// 1. First connection adopts tab t1 at https://a.example/, then drops.
	f1 := e.dial(t)
	e.waitReady(t, f1)
	tab := f1.adoptTab("w1", "https://a.example/")
	_ = f1.conn.Close(websocket.StatusNormalClosure, "drop")
	waitHostDetached(t, e)

	// 2. Reconnect: state frames sent BEFORE ready are dropped by loomd;
	// sending ready -> catalogApplied -> state resync persists offline navigation.
	f2 := e.dial(t)
	defer f2.conn.CloseNow()
	f2.send(map[string]any{
		"type": "state", "tab": tab.ID, "seq": 1,
		"fields": map[string]any{"url": "https://dropped-before-ready.example/", "title": "Dropped"},
	})
	f2.send(map[string]any{"type": "ready", "protocol": 1, "revision": f2.rev, "claims": true, "hostID": hostID})
	f2.send(map[string]any{"type": "catalogApplied", "hostID": hostID, "revision": f2.rev})
	f2.send(map[string]any{
		"type": "state", "tab": tab.ID, "seq": 2,
		"fields": map[string]any{"url": "https://b.example/", "title": "Offline Nav"},
	})

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		got := e.tab(tab.ID)
		if got.URL == "https://b.example/" && got.Title == "Offline Nav" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := e.tab(tab.ID); got.URL != "https://b.example/" || got.Title != "Offline Nav" {
		t.Fatalf("offline resync after ready did not persist: %+v", got)
	}

	// 3. Stale-hello reconciliation: bump revision before ready(staleRev) so loomd
	// sends a newer catalog; state after stale ready is dropped, while ready(newRev)
	// -> catalogApplied(newRev) -> state resync updates the catalog.
	_ = f2.conn.Close(websocket.StatusNormalClosure, "drop2")
	waitHostDetached(t, e)

	f3 := e.dial(t)
	defer f3.conn.CloseNow()
	staleRev := f3.rev
	e.h.mu.Lock()
	e.h.state.Revision++
	newRev := e.h.state.Revision
	e.h.mu.Unlock()

	f3.send(map[string]any{"type": "ready", "protocol": 1, "revision": staleRev, "claims": true, "hostID": hostID})
	f3.send(map[string]any{"type": "catalogApplied", "hostID": hostID, "revision": staleRev})
	f3.send(map[string]any{
		"type": "state", "tab": tab.ID, "seq": 1,
		"fields": map[string]any{"url": "https://dropped-stale-ready.example/", "title": "Stale"},
	})
	cat := f3.readType("catalog")
	if cat.Revision != newRev {
		t.Fatalf("expected reconciliation catalog rev %d, got %d", newRev, cat.Revision)
	}
	if got := e.tab(tab.ID); got.URL != "https://b.example/" {
		t.Fatalf("state after stale ready must be dropped, got %+v", got)
	}

	f3.send(map[string]any{"type": "ready", "protocol": 1, "revision": newRev, "claims": true, "hostID": hostID})
	f3.send(map[string]any{"type": "catalogApplied", "hostID": hostID, "revision": newRev})
	f3.send(map[string]any{
		"type": "state", "tab": tab.ID, "seq": 2,
		"fields": map[string]any{"url": "https://c.example/", "title": "Reconciled"},
	})
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		got := e.tab(tab.ID)
		if got.URL == "https://c.example/" && got.Title == "Reconciled" {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("state resync after reconciliation ready did not persist: %+v", e.tab(tab.ID))
}

func TestBrokerClosedBeforeReadyRepliesClientUnavailableAndReplacedHostIsSilent(t *testing.T) {
	t.Parallel()
	e := newBrokerEnv(t)

	// Adopt a tab on connection 1 and disconnect.
	f1 := e.dial(t)
	e.waitReady(t, f1)
	tab := f1.adoptTab("w1", "https://keep-me.example/")
	_ = f1.conn.Close(websocket.StatusNormalClosure, "drop")
	waitHostDetached(t, e)

	// Connection 2 receives hello at staleRev; a concurrent mutation bumps revision.
	f2 := e.dial(t)
	defer f2.conn.CloseNow()
	staleRev := f2.rev
	e.h.mu.Lock()
	e.h.state.Revision++
	newRev := e.h.state.Revision
	e.h.mu.Unlock()

	// Stale ready leaves hs.ready == false and triggers catalog(newRev).
	f2.send(map[string]any{"type": "ready", "protocol": 1, "revision": staleRev, "claims": true})
	cat := f2.readType("catalog")
	if cat.Revision != newRev {
		t.Fatalf("expected catalog rev %d, got %d", newRev, cat.Revision)
	}

	// Closing a tab before readiness must reply closedAck(client_unavailable) so Mac
	// does not wedge pendingClose, and must keep the tab in loomd's catalog.
	f2.send(map[string]any{"type": "closed", "tab": tab.ID, "reason": "user_close"})
	ack := f2.readType("closedAck")
	if ack.OK || ack.Code != "client_unavailable" || ack.Revision != 0 || messageTabID(ack.Tab) != tab.ID {
		t.Fatalf("pre-ready closedAck = %+v, want ok:false code:client_unavailable rev:0 tab:%s", ack, tab.ID)
	}
	if got := e.tab(tab.ID); got.ID != tab.ID {
		t.Fatalf("pre-ready closed mutated catalog: %+v", got)
	}

	// Completing the second ready brings the host online and allows subsequent close.
	f2.send(map[string]any{"type": "ready", "protocol": 1, "revision": newRev, "claims": true})
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		e.h.mu.Lock()
		ready := e.h.host != nil && e.h.host.ready
		e.h.mu.Unlock()
		if ready {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	e.h.mu.Lock()
	hs := e.h.host
	e.h.mu.Unlock()
	if hs == nil || !hs.ready {
		t.Fatal("second ready did not complete handshake after pre-ready closedAck")
	}

	// A replaced/detached host (h.host != hs) calling handleClosed must return
	// silently with no closedAck and no catalog mutation.
	f3 := e.dial(t)
	defer f3.conn.CloseNow()
	e.waitReady(t, f3)
	stale := &host{epoch: "stale-epoch", ready: true, done: make(chan struct{})}
	e.h.handleClosed(stale, hostMessage{Type: "closed", Epoch: "stale-epoch", Tab: json.RawMessage(`"` + tab.ID + `"`), Reason: "user_close"})
	if got := e.tab(tab.ID); got.ID != tab.ID {
		t.Fatalf("detached host closed mutated catalog: %+v", got)
	}

	// Ready current host (f3) closes the tab cleanly.
	f3.send(map[string]any{"type": "closed", "tab": tab.ID, "reason": "user_close"})
	ack = f3.readType("closedAck")
	if !ack.OK || messageTabID(ack.Tab) != tab.ID {
		t.Fatalf("ready host closedAck = %+v, want ok:true", ack)
	}
	e.h.mu.Lock()
	remaining := e.h.findLocked(tab.ID)
	e.h.mu.Unlock()
	if remaining != nil {
		t.Fatalf("tab still present after ready close: %+v", remaining)
	}
}

func waitHostDetached(t *testing.T, e *brokerEnv) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		e.h.mu.Lock()
		detached := e.h.host == nil
		e.h.mu.Unlock()
		if detached {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("timed out waiting for previous host to detach")
}
