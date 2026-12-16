package browser

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

// readMap reads raw frames until one of the given type.
func (f *fakeHost) readMap(kind string) map[string]any {
	f.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for {
		var m map[string]any
		if err := wsjson.Read(ctx, f.conn, &m); err != nil {
			f.t.Fatal(err)
		}
		if m["type"] == kind {
			return m
		}
	}
}

// readGrantState waits for the requested transition when the peer may still
// have unread state frames from an earlier grant or revoke.
func (f *fakeHost) readGrantState(active bool) map[string]any {
	f.t.Helper()
	for {
		m := f.readMap("grantState")
		if v, _ := m["active"].(bool); v == active {
			return m
		}
	}
}

type doResult struct {
	v   any
	err error
}

func (e *brokerEnv) doAsync(c Caller, p Params) chan doResult {
	ch := make(chan doResult, 1)
	go func() {
		v, err := e.h.Do(context.Background(), c, p)
		ch <- doResult{v, err}
	}()
	return ch
}

func grantEnv(t *testing.T) (*brokerEnv, *fakeHost) {
	t.Helper()
	e := newBrokerEnv(t)
	e.h.opts.Describe = func(c Caller) string { return "Claude · 修复登录 " + c.Run }
	e.h.opts.WorkspaceName = func(ws string) string { return "项目-" + ws }
	f := e.dial(t)
	t.Cleanup(func() { f.conn.CloseNow() })
	e.waitReady(t, f)
	return e, f
}

// A one-connection listener for the HTTP upgrade over net.Pipe. The peer can
// hold a host write in flight by leaving its frame unread.
type grantPipeListener struct {
	conn net.Conn
	done chan struct{}
}

func (l *grantPipeListener) Accept() (net.Conn, error) {
	if l.conn != nil {
		conn := l.conn
		l.conn = nil
		return conn, nil
	}
	<-l.done
	return nil, net.ErrClosed
}

func (l *grantPipeListener) Close() error {
	close(l.done)
	return nil
}

func (l *grantPipeListener) Addr() net.Addr { return &net.UnixAddr{Name: "grant.test", Net: "pipe"} }

func grantPipeEnv(t *testing.T) (*brokerEnv, *fakeHost) {
	t.Helper()
	return grantPipeEnvWith(t, nil)
}

func grantPipeEnvWith(t *testing.T, tune func(*Options)) (*brokerEnv, *fakeHost) {
	t.Helper()
	opts := Options{
		Layout: Layout{State: t.TempDir()},
		Workspace: func(ws string) error {
			if ws == "w1" || ws == "w2" {
				return nil
			}
			return context.Canceled
		},
		Token:         func() string { return brokerToken },
		Describe:      func(c Caller) string { return "Claude · 修复登录 " + c.Run },
		WorkspaceName: func(ws string) string { return "项目-" + ws },
	}
	if tune != nil {
		tune(&opts)
	}
	h, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(h.Close)
	e := &brokerEnv{h: h}
	return e, e.dialPipe(t)
}

func serveBrowserPipe(t *testing.T, handler http.Handler) net.Conn {
	t.Helper()
	peer, backend := net.Pipe()
	listener := &grantPipeListener{conn: backend, done: make(chan struct{})}
	server := &http.Server{Handler: handler}
	go server.Serve(listener)
	t.Cleanup(func() {
		_ = peer.Close()
		_ = backend.Close()
		_ = server.Close()
	})
	return peer
}

func pipeHTTPClient(peer net.Conn) *http.Client {
	return &http.Client{Transport: &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) { return peer, nil }}}
}

func (e *brokerEnv) dialPipe(t *testing.T) *fakeHost {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, "ws://grant.test/", &websocket.DialOptions{
		HTTPClient: pipeHTTPClient(serveBrowserPipe(t, http.HandlerFunc(e.h.serveHost))),
		HTTPHeader: http.Header{"Authorization": {"Bearer " + brokerToken}, "Origin": {"http://grant.test"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.CloseNow() })
	f := &fakeHost{t: t, conn: conn}
	hello := f.read()
	if hello.Type != "hello" || hello.Epoch == "" {
		t.Fatalf("hello: %+v", hello)
	}
	f.epoch, f.rev = hello.Epoch, hello.Revision
	e.waitReady(t, f)
	return f
}

func grantWithoutReadingState(t *testing.T, h *Hub, f *fakeHost) {
	t.Helper()
	f.send(map[string]any{"type": "grant", "token": "g_test", "workspace": "w1"})
	waitCond(t, "host records the grant", func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		return h.host != nil && h.host.grant != nil
	})
}

func allowGrantWhilePeerIsNotReading(t *testing.T, h *Hub, f *fakeHost) {
	t.Helper()
	h.mu.Lock()
	req := h.grantReqs["w1"]
	h.mu.Unlock()
	if req == nil {
		t.Fatal("open request is missing")
	}
	grantWithoutReadingState(t, h, f)
	select {
	case <-req.done:
		t.Fatal("open waiter released before grantState was delivered")
	default:
	}
}

var openArgs = json.RawMessage(`{"url":"https://example.com/"}`)

func agents(m map[string]any) []string {
	var out []string
	list, _ := m["agents"].([]any)
	for _, a := range list {
		out = append(out, a.(map[string]any)["label"].(string))
	}
	return out
}

func TestGrantRequestAllowRunsTheCommand(t *testing.T) {
	t.Parallel()
	e, f := grantPipeEnv(t)
	res := e.doAsync(mustCaller("w1", "r1"), Params{Op: "open", Args: openArgs, GrantWaitMS: 5000})
	req := f.readMap("grantRequest")
	if req["id"] != "q1" || req["workspace"] != "w1" || req["workspaceName"] != "项目-w1" || req["current"] != "" ||
		!reflect.DeepEqual(agents(req), []string{"Claude · 修复登录 r1"}) {
		t.Fatalf("grantRequest %+v", req)
	}
	select {
	case r := <-res:
		t.Fatalf("returned before the user answered: %+v", r)
	default:
	}
	allowGrantWhilePeerIsNotReading(t, e.h, f)
	if first := f.read(); first.Type != "grantState" || !first.Active || first.Token != "g_test" {
		t.Fatalf("first frame after approval: %+v", first)
	}
	var cmd hostMessage
	for cancelled := false; cmd.Type == "" || !cancelled; {
		m := f.read()
		switch m.Type {
		case "command":
			cmd = m
		case "grantRequestCancel":
			cancelled = true
		}
	}
	if cmd.Op != "open" {
		t.Fatalf("command %+v", cmd)
	}
	f.reply(f.commandID(cmd), map[string]any{"tabState": map[string]any{"url": "https://example.com/", "title": "Example", "seq": 1}})
	f.readType("catalog")
	if r := <-res; r.err != nil {
		t.Fatal(r.err)
	}
}

func TestGrantStatePrecedesOpenWithoutGrantWait(t *testing.T) {
	t.Parallel()
	e, f := grantPipeEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	resume := make(chan struct{})
	queued := &hostQueueContext{Context: ctx, at: 1, entered: make(chan struct{}), resume: resume}
	res := make(chan error, 1)
	func() {
		defer close(resume)
		// Pause the grant handler after recording the grant but before its write.
		e.h.auditSaveMu.Lock()
		defer e.h.auditSaveMu.Unlock()
		grantWithoutReadingState(t, e.h, f)
		go func() {
			_, err := e.h.Do(queued, mustCaller("w1", "r1"), Params{Op: "open", Args: openArgs})
			res <- err
		}()
		select {
		case <-queued.entered:
		case <-ctx.Done():
			t.Fatal("open did not reach the send path")
		}
		e.h.mu.Lock()
		hs := e.h.host
		e.h.mu.Unlock()
		if len(hs.outMu.gate) == 0 {
			t.Fatal("the grant does not hold the outbound lock while open is ready to send")
		}
	}()
	if first := f.read(); first.Type != "grantState" || !first.Active {
		t.Fatalf("first frame after approval: %+v", first)
	}
	cmd := f.nextCommand()
	f.reply(f.commandID(cmd), map[string]any{"tabState": map[string]any{"url": "https://example.com/", "seq": 1}})
	f.readType("catalog")
	if err := <-res; err != nil {
		t.Fatal(err)
	}
}

func TestGrantStateWriteFailureFailsQueuedOpen(t *testing.T) {
	t.Parallel()
	e, f := grantPipeEnv(t)
	grantWithoutReadingState(t, e.h, f)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	queued := &hostQueueContext{Context: ctx, at: 1, entered: make(chan struct{})}
	result := make(chan error, 1)
	go func() {
		_, err := e.h.Do(queued, mustCaller("w1", "r1"), Params{Op: "open", Args: openArgs})
		result <- err
	}()
	select {
	case <-queued.entered:
	case <-ctx.Done():
		t.Fatal("open did not reach the send path")
	}
	_ = f.conn.CloseNow()
	select {
	case err := <-result:
		if faultCode(err) != "client_unavailable" || exitCode(err) != 3 {
			t.Fatalf("queued open after disconnect: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("disconnect did not release the queued open")
	}
}

func TestGrantRequestPromptClosesAfterGrant(t *testing.T) {
	t.Parallel()
	e, f := grantPipeEnv(t)
	res := e.doAsync(mustCaller("w1", "r1"), Params{Op: "text", Tab: "t1", GrantWaitMS: 5000})
	req := f.readMap("grantRequest")
	f.send(map[string]any{"type": "grant", "token": "g_test", "workspace": "w1"})
	c := f.readMap("grantRequestCancel")
	if c["id"] != req["id"] || c["reason"] != "granted" {
		t.Fatalf("cancel %+v", c)
	}
	// t1 does not exist: the command itself fails after the grant, as usual.
	if r := <-res; r.err == nil || faultCode(r.err) != "tab_not_found" {
		t.Fatalf("after grant: %v", r.err)
	}
}

func TestGrantRequestMergesAndDenyFailsEveryWaiter(t *testing.T) {
	t.Parallel()
	e, f := grantPipeEnv(t)
	a := e.doAsync(mustCaller("w1", "r1"), Params{Op: "open", Args: openArgs, GrantWaitMS: 5000})
	first := f.readMap("grantRequest")
	b := e.doAsync(mustCaller("w1", "r2"), Params{Op: "open", Args: openArgs, GrantWaitMS: 5000})
	second := f.readMap("grantRequest")
	if second["id"] != first["id"] || !reflect.DeepEqual(agents(second), []string{"Claude · 修复登录 r1", "Claude · 修复登录 r2"}) {
		t.Fatalf("merged %+v", second)
	}
	// The same caller again joins silently.
	c := e.doAsync(mustCaller("w1", "r1"), Params{Op: "open", Args: openArgs, GrantWaitMS: 5000})
	deadline := time.Now().Add(2 * time.Second)
	var waiters int
	for {
		e.h.mu.Lock()
		if req := e.h.grantReqs["w1"]; req != nil {
			waiters = req.waiters
		}
		e.h.mu.Unlock()
		if waiters == 3 || time.Now().After(deadline) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if waiters != 3 {
		t.Fatalf("waiters %d", waiters)
	}
	f.send(map[string]any{"type": "grantRequestResult", "id": first["id"], "allowed": false, "reason": "denied"})
	for _, ch := range []chan doResult{a, b, c} {
		r := <-ch
		if r.err == nil || faultCode(r.err) != "control_required" || exitCode(r.err) != 3 || !strings.Contains(r.err.Error(), "拒绝") {
			t.Fatalf("deny: %v", r.err)
		}
	}
	e.h.mu.Lock()
	left := len(e.h.grantReqs)
	e.h.mu.Unlock()
	if left != 0 {
		t.Fatal("prompt left after deny")
	}
}

func TestGrantRequestTimeoutClosesPrompt(t *testing.T) {
	t.Parallel()
	e, f := grantEnv(t)
	start := time.Now()
	res := e.doAsync(mustCaller("w1", "r1"), Params{Op: "open", Args: openArgs, GrantWaitMS: 300})
	req := f.readMap("grantRequest")
	r := <-res
	if r.err == nil || faultCode(r.err) != "control_required" || exitCode(r.err) != 3 || !strings.Contains(r.err.Error(), "超时（300 毫秒）") {
		t.Fatalf("timeout: %v", r.err)
	}
	// Only the lower bound is the behaviour: the wait ran its 300 ms. How
	// much longer a loaded machine took says nothing about the code.
	if d := time.Since(start); d < 250*time.Millisecond {
		t.Fatalf("waited only %v", d)
	}
	c := f.readMap("grantRequestCancel")
	if c["id"] != req["id"] || c["reason"] != "timeout" {
		t.Fatalf("cancel %+v", c)
	}
	// A later request is a new prompt.
	res = e.doAsync(mustCaller("w1", "r1"), Params{Op: "open", Args: openArgs, GrantWaitMS: 300})
	if next := f.readMap("grantRequest"); next["id"] == req["id"] {
		t.Fatalf("reused id %+v", next)
	}
	<-res
}

func TestGrantRequestOtherStatesFailAtOnce(t *testing.T) {
	t.Parallel()
	e := newBrokerEnv(t)
	// Failing at once is the code path, not a duration: a call that waited
	// for the 60 s grant would end in the context's "cancelled" instead.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err := e.h.Do(ctx, mustCaller("w1", "r1"), Params{Op: "open", Args: openArgs, GrantWaitMS: 60000})
	if err == nil || faultCode(err) != "client_unavailable" || exitCode(err) != 3 {
		t.Fatalf("no client: %v", err)
	}
	f := e.dial(t)
	defer f.conn.CloseNow()
	// Connected but not ready: no prompt either.
	if _, err = e.h.Do(context.Background(), mustCaller("w1", "r1"), Params{Op: "open", Args: openArgs, GrantWaitMS: 60000}); faultCode(err) != "host_not_ready" {
		t.Fatalf("not ready: %v", err)
	}
	e.waitReady(t, f)
	// Without grantWaitMs the old immediate failure stays.
	if _, err = e.h.Do(context.Background(), mustCaller("w1", "r1"), Params{Op: "open", Args: openArgs}); faultCode(err) != "control_required" {
		t.Fatalf("no wait: %v", err)
	}
	// tabs never needs a grant.
	if _, err = e.h.Do(context.Background(), mustCaller("w1", "r1"), Params{Op: "tabs", GrantWaitMS: 60000}); err != nil {
		t.Fatal(err)
	}
}

func TestGrantRequestDisconnectFailsWaiters(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"before approval", "before grantState delivery"} {
		t.Run(name, func(t *testing.T) {
			e, f := grantPipeEnv(t)
			res := e.doAsync(mustCaller("w1", "r1"), Params{Op: "open", Args: openArgs, GrantWaitMS: 5000})
			f.readMap("grantRequest")
			if name == "before grantState delivery" {
				allowGrantWhilePeerIsNotReading(t, e.h, f)
			}
			_ = f.conn.CloseNow()
			select {
			case r := <-res:
				if faultCode(r.err) != "client_unavailable" || exitCode(r.err) != 3 {
					t.Fatalf("disconnect: %v", r.err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("disconnect did not release open waiter")
			}
		})
	}
}

func TestGrantRequestSwitchesFromAnotherWorkspaceAndRevokeIsUnchanged(t *testing.T) {
	t.Parallel()
	e, f := grantEnv(t)
	f.grant("w2")
	res := e.doAsync(mustCaller("w1", "r1"), Params{Op: "open", Args: openArgs, GrantWaitMS: 5000})
	req := f.readMap("grantRequest")
	if req["current"] != "w2" {
		t.Fatalf("current %+v", req)
	}
	f.send(map[string]any{"type": "grant", "token": "g_w1", "workspace": "w1"})
	cmd := f.nextCommand()
	f.reply(f.commandID(cmd), map[string]any{"tabState": map[string]any{"url": "https://example.com/", "title": "Example", "seq": 1}})
	if r := <-res; r.err != nil {
		t.Fatal(r.err)
	}
	// Revoke works as before: the next command without a wait fails at once.
	f.send(map[string]any{"type": "revoke", "token": "g_w1", "reason": "user"})
	f.readGrantState(false)
	if _, err := e.h.Do(context.Background(), mustCaller("w1", "r1"), Params{Op: "open", Args: openArgs}); faultCode(err) != "control_required" {
		t.Fatalf("after revoke: %v", err)
	}
	// A batch asks once before its first step.
	b := e.doAsync(mustCaller("w1", "r1"), Params{Op: "batch", GrantWaitMS: 300, Commands: []Params{{Op: "open", Args: openArgs}, {Op: "tabs"}}})
	f.readMap("grantRequest")
	if r := <-b; r.err == nil || faultCode(r.err) != "control_required" {
		t.Fatalf("batch: %v", r.err)
	}
	if _, err := e.h.Do(context.Background(), mustCaller("w1", "r1"), Params{Op: "open", Args: openArgs, GrantWaitMS: -1}); err == nil || exitCode(err) != 2 {
		t.Fatalf("negative wait: %v", err)
	}
}

func TestGrantRequestCallerCancellationClosesPromptAtOnce(t *testing.T) {
	e, f := grantEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	res := make(chan error, 1)
	go func() {
		_, err := e.h.Do(ctx, mustCaller("w1", "r1"), Params{Op: "open", Args: openArgs, GrantWaitMS: 5000})
		res <- err
	}()
	f.readMap("grantRequest")
	cancel()
	select {
	case err := <-res:
		if err == nil || faultCode(err) != "cancelled" {
			t.Fatalf("cancel: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("grant wait ignored caller cancellation")
	}
	// The Mac prompt is closed, not left until the 5s timeout.
	f.readMap("grantRequestCancel")
}

// D66 修订: one global grant (workspace "*") answers the prompts of every
// workspace, runs Agent commands in each, and one revoke ends all of them.
// loomd advertises it in hello so a Mac can tell an older loomd apart.
func TestGlobalGrantCoversEveryWorkspaceAndOneRevokeEndsIt(t *testing.T) {
	t.Parallel()
	e, f := grantPipeEnv(t)
	e.h.mu.Lock()
	hello := e.h.helloLocked(e.h.host)
	e.h.mu.Unlock()
	if !reflect.DeepEqual(hello["grantScopes"], []string{"workspace", "all"}) {
		t.Fatalf("hello grantScopes %v", hello["grantScopes"])
	}
	w1 := e.doAsync(mustCaller("w1", "r1"), Params{Op: "text", Tab: "t1", GrantWaitMS: 5000})
	f.readMap("grantRequest")
	w2 := e.doAsync(mustCaller("w2", "r2"), Params{Op: "text", Tab: "t1", GrantWaitMS: 5000})
	f.readMap("grantRequest")
	f.send(map[string]any{"type": "grant", "token": "g_all", "workspace": AllWorkspaces})
	if st := f.readGrantState(true); st["workspace"] != AllWorkspaces {
		t.Fatalf("grantState %+v", st)
	}
	f.readType("grantRequestCancel")
	f.readType("grantRequestCancel")
	// Both waiters pass the grant gate; t1 does not exist, as in TestGrantRequestPromptClosesAfterGrant.
	for name, res := range map[string]chan doResult{"w1": w1, "w2": w2} {
		if r := <-res; faultCode(r.err) != "tab_not_found" {
			t.Fatalf("%s after the global grant: %v", name, r.err)
		}
	}
	for _, ws := range []string{"w1", "w2"} {
		e.h.mu.Lock()
		_, _, err := e.h.requireGrantLocked(ws)
		state := e.h.hostStateLocked(ws)
		e.h.mu.Unlock()
		if err != nil || state["available"] != true {
			t.Fatalf("%s: err=%v state=%v", ws, err, state)
		}
	}
	f.send(map[string]any{"type": "revoke", "token": "g_all", "reason": "user"})
	f.readGrantState(false)
	for _, ws := range []string{"w1", "w2"} {
		e.h.mu.Lock()
		_, _, err := e.h.requireGrantLocked(ws)
		e.h.mu.Unlock()
		if faultCode(err) != "control_required" {
			t.Fatalf("%s after one revoke: %v", ws, err)
		}
	}
}

// A workspace grant still covers only its workspace.
func TestWorkspaceGrantStaysScoped(t *testing.T) {
	t.Parallel()
	e, f := grantPipeEnv(t)
	f.grant("w1")
	e.h.mu.Lock()
	_, _, own := e.h.requireGrantLocked("w1")
	_, _, other := e.h.requireGrantLocked("w2")
	e.h.mu.Unlock()
	if own != nil || faultCode(other) != "control_required" {
		t.Fatalf("w1=%v w2=%v", own, other)
	}
}

func waitCond(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func (f *fakeHost) drainUntilType(stopType string) []map[string]any {
	f.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var frames []map[string]any
	for {
		var m map[string]any
		if err := wsjson.Read(ctx, f.conn, &m); err != nil {
			f.t.Fatal(err)
		}
		if m["type"] == stopType {
			return frames
		}
		frames = append(frames, m)
	}
}

func TestExpireGrantStalledBehindFlushDoesNotEmitStaleInactiveAfterNewGrant(t *testing.T) {
	t.Parallel()
	var clkMu sync.Mutex
	now := time.Date(2026, 11, 8, 10, 0, 0, 0, time.UTC)
	var timerMu sync.Mutex
	var expireFn func()
	e, f := grantPipeEnvWith(t, func(o *Options) {
		o.Now = func() time.Time {
			clkMu.Lock()
			defer clkMu.Unlock()
			return now
		}
		o.AfterFunc = func(d time.Duration, fn func()) func() {
			timerMu.Lock()
			expireFn = fn
			timerMu.Unlock()
			return func() {}
		}
	})
	// Grant T1 and seed an in-progress download so expireGrant must flushDownloads.
	f.send(map[string]any{"type": "grant", "token": "g_T1", "workspace": "w1"})
	st := f.readGrantState(true)
	if st["token"] != "g_T1" {
		t.Fatalf("T1 grantState = %+v", st)
	}
	e.h.mu.Lock()
	e.h.dl.list["w1"] = append(e.h.dl.list["w1"], &Download{Seq: 1, Tab: "t1", Name: "f.bin", State: "downloading", ws: "w1"})
	e.h.mu.Unlock()

	timerMu.Lock()
	fireT1 := expireFn
	timerMu.Unlock()
	if fireT1 == nil {
		t.Fatal("expiry callback was not registered for T1")
	}

	// Stall expireGrant(T1) on dlSaveMu after it clears T1 under h.mu.
	e.h.dlSaveMu.Lock()
	releaseDownloads := sync.OnceFunc(e.h.dlSaveMu.Unlock)
	defer releaseDownloads()
	clkMu.Lock()
	now = now.Add(grantTTL + time.Second)
	clkMu.Unlock()
	expireDone := make(chan struct{})
	go func() {
		fireT1()
		close(expireDone)
	}()
	waitCond(t, "expireGrant(T1) clears hs.grant", func() bool {
		e.h.mu.Lock()
		defer e.h.mu.Unlock()
		return e.h.host != nil && e.h.host.grant == nil
	})

	// Commit T2 while expireGrant(T1) is stalled in flushDownloads.
	f.send(map[string]any{"type": "grant", "token": "g_T2", "workspace": "w1"})
	st2 := f.readGrantState(true)
	if st2["token"] != "g_T2" || st2["workspace"] != "w1" {
		t.Fatalf("T2 grantState = %+v", st2)
	}

	// Release dlSaveMu so expireGrant(T1) finishes; its stale inactive frame must be dropped.
	releaseDownloads()
	select {
	case <-expireDone:
	case <-time.After(5 * time.Second):
		t.Fatal("expireGrant(T1) did not finish")
	}

	// Flush socket with resync and verify no inactive grantState arrived after T2.
	f.send(map[string]any{"type": "resync", "revision": f.rev})
	for _, m := range f.drainUntilType("catalog") {
		if m["type"] == "grantState" {
			t.Fatalf("unexpected stale grantState after T2: %+v", m)
		}
	}
}

func TestGrantThenImmediateExpireNeverReordersActiveTrueAfterFalse(t *testing.T) {
	t.Parallel()
	var clkMu sync.Mutex
	now := time.Date(2026, 11, 8, 11, 0, 0, 0, time.UTC)
	var timerMu sync.Mutex
	var expireFn func()
	e, f := grantPipeEnvWith(t, func(o *Options) {
		o.Now = func() time.Time {
			clkMu.Lock()
			defer clkMu.Unlock()
			return now
		}
		o.AfterFunc = func(d time.Duration, fn func()) func() {
			timerMu.Lock()
			expireFn = fn
			timerMu.Unlock()
			return func() {}
		}
	})
	// Hold auditSaveMu so grant(T1) commits under h.mu and stalls before sendGrantState.
	e.h.auditSaveMu.Lock()
	releaseAudit := sync.OnceFunc(e.h.auditSaveMu.Unlock)
	defer releaseAudit()
	f.send(map[string]any{"type": "grant", "token": "g_T1", "workspace": "w1"})
	waitCond(t, "grant(T1) commits under h.mu", func() bool {
		e.h.mu.Lock()
		defer e.h.mu.Unlock()
		return e.h.host != nil && e.h.host.grant != nil && e.h.host.grant.token == "g_T1"
	})

	timerMu.Lock()
	fireT1 := expireFn
	timerMu.Unlock()

	// Expire T1 while grant(T1) is still stalled before sendGrantState.
	clkMu.Lock()
	now = now.Add(grantTTL + time.Second)
	clkMu.Unlock()
	expireDone := make(chan struct{})
	go func() {
		fireT1()
		close(expireDone)
	}()
	waitCond(t, "expireGrant(T1) supersedes grant(T1)", func() bool {
		e.h.mu.Lock()
		defer e.h.mu.Unlock()
		return e.h.host != nil && e.h.host.grant == nil
	})

	releaseAudit()
	st := f.readMap("grantState")
	if st["active"] != false || st["token"] != "g_T1" || st["reason"] != "expired" {
		t.Fatalf("expected the expired state first: %+v", st)
	}
	select {
	case <-expireDone:
	case <-time.After(5 * time.Second):
		t.Fatal("expireGrant(T1) did not complete")
	}

	// Send resync as a barrier; the superseded active:true frame must never arrive after active:false.
	f.send(map[string]any{"type": "resync", "revision": f.rev})
	for _, m := range f.drainUntilType("catalog") {
		if m["type"] == "grantState" {
			t.Fatalf("unexpected grantState after expiry: %+v", m)
		}
	}
}

func TestInactiveGrantStateCarriesTokenAndMalformedHeartbeatNoWildcard(t *testing.T) {
	t.Parallel()
	var clkMu sync.Mutex
	now := time.Date(2026, 11, 8, 12, 0, 0, 0, time.UTC)
	var timerMu sync.Mutex
	var expireFn func()
	_, f := grantPipeEnvWith(t, func(o *Options) {
		o.Now = func() time.Time {
			clkMu.Lock()
			defer clkMu.Unlock()
			return now
		}
		o.AfterFunc = func(d time.Duration, fn func()) func() {
			timerMu.Lock()
			expireFn = fn
			timerMu.Unlock()
			return func() {}
		}
	})
	// 1. Expire carries ended token.
	f.send(map[string]any{"type": "grant", "token": "g_exp", "workspace": "w1"})
	f.readGrantState(true)
	timerMu.Lock()
	fireExp := expireFn
	timerMu.Unlock()
	clkMu.Lock()
	now = now.Add(grantTTL + time.Second)
	clkMu.Unlock()
	expired := make(chan struct{})
	go func() {
		fireExp()
		close(expired)
	}()
	st := f.readGrantState(false)
	<-expired
	if st["token"] != "g_exp" || st["reason"] != "expired" {
		t.Fatalf("expire grantState = %+v", st)
	}

	// 2. Revoke carries ended token.
	f.send(map[string]any{"type": "grant", "token": "g_rev", "workspace": "w1"})
	f.readGrantState(true)
	f.send(map[string]any{"type": "revoke", "token": "g_rev", "reason": "user"})
	st = f.readGrantState(false)
	if st["token"] != "g_rev" || st["reason"] != "user" {
		t.Fatalf("revoke grantState = %+v", st)
	}

	// 3. Heartbeat hitting expiry carries ended token.
	f.send(map[string]any{"type": "grant", "token": "g_hb_exp", "workspace": "w1"})
	f.readGrantState(true)
	clkMu.Lock()
	now = now.Add(grantTTL + time.Second)
	clkMu.Unlock()
	f.send(map[string]any{"type": "heartbeat", "token": "g_hb_exp", "workspace": "w1"})
	st = f.readGrantState(false)
	if st["token"] != "g_hb_exp" || st["reason"] != "expired" {
		t.Fatalf("expired heartbeat grantState = %+v", st)
	}

	// 4. Stale heartbeat with another valid token carries that token; malformed heartbeat
	// with empty token emits NO wildcard grantState while a grant is active.
	f.send(map[string]any{"type": "grant", "token": "g_live", "workspace": "w1"})
	f.readGrantState(true)
	f.send(map[string]any{"type": "heartbeat", "token": "g_stale", "workspace": "w1"})
	st = f.readGrantState(false)
	if st["token"] != "g_stale" || st["reason"] != "expired" {
		t.Fatalf("stale heartbeat grantState = %+v", st)
	}
	f.send(map[string]any{"type": "heartbeat", "token": "", "workspace": "w1"})
	f.send(map[string]any{"type": "resync", "revision": f.rev})
	for _, m := range f.drainUntilType("catalog") {
		if m["type"] == "grantState" {
			t.Fatalf("malformed heartbeat emitted grantState while grant active: %+v", m)
		}
	}

	// 5. Rejected grant with unknown workspace echoes the rejected token.
	f.send(map[string]any{"type": "grant", "token": "g_badws", "workspace": "no-such-ws"})
	st = f.readGrantState(false)
	if st["token"] != "g_badws" || st["reason"] != "workspace_not_found" {
		t.Fatalf("rejected grant grantState = %+v", st)
	}
}

func TestGrantRequestCanceledFirstCallerHandsOffSendToSameKeyWaiter(t *testing.T) {
	t.Parallel()
	e, f := grantEnv(t)

	// Pre-canceled caller must not register a prompt or send grantRequest.
	preCtx, preCancel := context.WithCancel(context.Background())
	preCancel()
	if _, err := e.h.Do(preCtx, mustCaller("w1", "r1"), Params{Op: "text", Tab: "t1", GrantWaitMS: 5000}); faultCode(err) != "cancelled" {
		t.Fatalf("pre-canceled caller = %v", err)
	}
	e.h.mu.Lock()
	if len(e.h.grantReqs) != 0 {
		e.h.mu.Unlock()
		t.Fatal("pre-canceled caller mutated h.grantReqs")
	}
	hs := e.h.host
	e.h.mu.Unlock()

	// Gate outbound sends on hs.outMu so Caller A blocks before writing grantRequest.
	hs.outMu.Lock()
	ctxA, cancelA := context.WithCancel(context.Background())
	resA := make(chan doResult, 1)
	go func() {
		v, err := e.h.Do(ctxA, mustCaller("w1", "r1"), Params{Op: "text", Tab: "t1", GrantWaitMS: 5000})
		resA <- doResult{v, err}
	}()
	waitCond(t, "Caller A registers grantRequest", func() bool {
		e.h.mu.Lock()
		defer e.h.mu.Unlock()
		req := e.h.grantReqs["w1"]
		return req != nil && req.waiters == 1 && req.sentAgents == 0
	})

	// Same-key Caller B joins before A has written; B must also needSend.
	resB := e.doAsync(mustCaller("w1", "r1"), Params{Op: "text", Tab: "t1", GrantWaitMS: 5000})
	waitCond(t, "Caller B joins same grantRequest", func() bool {
		e.h.mu.Lock()
		defer e.h.mu.Unlock()
		req := e.h.grantReqs["w1"]
		return req != nil && req.waiters == 2 && req.sentAgents == 0
	})

	// Cancel A before releasing hs.outMu.
	cancelA()
	select {
	case r := <-resA:
		if faultCode(r.err) != "cancelled" {
			hs.outMu.Unlock()
			t.Fatalf("Caller A err = %v, want cancelled", r.err)
		}
	case <-time.After(5 * time.Second):
		hs.outMu.Unlock()
		t.Fatal("Caller A did not return on cancel")
	}

	// Release hs.outMu: Caller B must send the prompt so it does not hang.
	hs.outMu.Unlock()
	reqMsg := f.readMap("grantRequest")
	if !reflect.DeepEqual(agents(reqMsg), []string{"Claude · 修复登录 r1"}) {
		t.Fatalf("handed-off grantRequest = %+v", reqMsg)
	}
	f.send(map[string]any{"type": "grant", "token": "g_handoff", "workspace": "w1"})
	select {
	case r := <-resB:
		if faultCode(r.err) != "tab_not_found" {
			t.Fatalf("Caller B after grant = %v, want tab_not_found", r.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Caller B hung after grant")
	}

	// Also verify hand-off when Caller A already holds hs.outMu and cancels while
	// blocked on hs.wmu inside hs.send (never advancing sentAgents).
	f.send(map[string]any{"type": "revoke", "token": "g_handoff", "reason": "user"})
	f.readGrantState(false)

	hs.wmu.Lock()
	ctxA2, cancelA2 := context.WithCancel(context.Background())
	resA2 := make(chan doResult, 1)
	go func() {
		v, err := e.h.Do(ctxA2, mustCaller("w1", "r1"), Params{Op: "text", Tab: "t1", GrantWaitMS: 5000})
		resA2 <- doResult{v, err}
	}()
	waitCond(t, "Caller A2 registers and enters hs.send", func() bool {
		e.h.mu.Lock()
		defer e.h.mu.Unlock()
		req := e.h.grantReqs["w1"]
		return req != nil && req.waiters == 1 && req.sentAgents == 0
	})
	resB2 := e.doAsync(mustCaller("w1", "r1"), Params{Op: "text", Tab: "t1", GrantWaitMS: 5000})
	waitCond(t, "Caller B2 joins same grantRequest", func() bool {
		e.h.mu.Lock()
		defer e.h.mu.Unlock()
		req := e.h.grantReqs["w1"]
		return req != nil && req.waiters == 2 && req.sentAgents == 0
	})
	cancelA2()
	select {
	case r := <-resA2:
		if faultCode(r.err) != "cancelled" {
			hs.wmu.Unlock()
			t.Fatalf("Caller A2 err = %v, want cancelled", r.err)
		}
	case <-time.After(5 * time.Second):
		hs.wmu.Unlock()
		t.Fatal("Caller A2 did not return on wmu cancel")
	}
	hs.wmu.Unlock()
	reqMsg2 := f.readMap("grantRequest")
	if !reflect.DeepEqual(agents(reqMsg2), []string{"Claude · 修复登录 r1"}) {
		t.Fatalf("wmu handed-off grantRequest = %+v", reqMsg2)
	}
	f.send(map[string]any{"type": "grant", "token": "g_handoff2", "workspace": "w1"})
	select {
	case r := <-resB2:
		if faultCode(r.err) != "tab_not_found" {
			t.Fatalf("Caller B2 after grant = %v, want tab_not_found", r.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Caller B2 hung after grant")
	}
}

func TestGrantRequestPreemptedCallerDoesNotEmitGhostPromptAfterEnd(t *testing.T) {
	t.Parallel()
	t.Run("after_grant", func(t *testing.T) {
		t.Parallel()
		e, f := grantEnv(t)
		e.h.mu.Lock()
		hs := e.h.host
		e.h.mu.Unlock()

		hs.outMu.Lock()
		res := e.doAsync(mustCaller("w1", "r1"), Params{Op: "text", Tab: "t1", GrantWaitMS: 5000})
		waitCond(t, "Caller 1 queued on outMu", func() bool {
			e.h.mu.Lock()
			defer e.h.mu.Unlock()
			req := e.h.grantReqs["w1"]
			return req != nil && req.waiters == 1 && req.sentAgents == 0
		})
		f.send(map[string]any{"type": "grant", "token": "g_preempt", "workspace": "w1"})
		waitCond(t, "approval received while outbound queue is stalled", func() bool {
			e.h.mu.Lock()
			defer e.h.mu.Unlock()
			return hs.granting.covers("w1")
		})
		hs.outMu.Unlock()

		if r := <-res; faultCode(r.err) != "tab_not_found" {
			t.Fatalf("Caller 1 after grant = %v", r.err)
		}
		f.send(map[string]any{"type": "resync", "revision": f.rev})
		for _, m := range f.drainUntilType("catalog") {
			if m["type"] == "grantRequest" || m["type"] == "grantRequestCancel" {
				t.Fatalf("ghost prompt frame after grant: %+v", m)
			}
		}
	})

	t.Run("after_deny", func(t *testing.T) {
		t.Parallel()
		e, f := grantEnv(t)
		c1 := e.doAsync(mustCaller("w1", "r1"), Params{Op: "text", Tab: "t1", GrantWaitMS: 5000})
		first := f.readMap("grantRequest")

		e.h.mu.Lock()
		hs := e.h.host
		e.h.mu.Unlock()
		hs.outMu.Lock()
		c2 := e.doAsync(mustCaller("w1", "r2"), Params{Op: "text", Tab: "t1", GrantWaitMS: 5000})
		waitCond(t, "Caller 2 queued on outMu", func() bool {
			e.h.mu.Lock()
			defer e.h.mu.Unlock()
			req := e.h.grantReqs["w1"]
			return req != nil && req.waiters == 2 && len(req.agents) == 2
		})
		f.send(map[string]any{"type": "grantRequestResult", "id": first["id"], "allowed": false, "reason": "denied"})
		waitCond(t, "deny clears grantReqs", func() bool {
			e.h.mu.Lock()
			defer e.h.mu.Unlock()
			return e.h.grantReqs["w1"] == nil
		})
		hs.outMu.Unlock()

		for _, ch := range []chan doResult{c1, c2} {
			if r := <-ch; faultCode(r.err) != "control_required" {
				t.Fatalf("after deny = %v", r.err)
			}
		}
		f.send(map[string]any{"type": "resync", "revision": f.rev})
		for _, m := range f.drainUntilType("catalog") {
			if m["type"] == "grantRequest" {
				t.Fatalf("ghost grantRequest after deny: %+v", m)
			}
		}
	})
}

func TestGrantRequestConcurrentDistinctKeysNeverShrinkAgentsList(t *testing.T) {
	t.Parallel()
	e, f := grantEnv(t)
	e.h.mu.Lock()
	hs := e.h.host
	e.h.mu.Unlock()

	hs.outMu.Lock()
	c1 := e.doAsync(mustCaller("w1", "r1"), Params{Op: "text", Tab: "t1", GrantWaitMS: 5000})
	waitCond(t, "Caller 1 queued", func() bool {
		e.h.mu.Lock()
		defer e.h.mu.Unlock()
		req := e.h.grantReqs["w1"]
		return req != nil && len(req.agents) == 1
	})
	c2 := e.doAsync(mustCaller("w1", "r2"), Params{Op: "text", Tab: "t1", GrantWaitMS: 5000})
	waitCond(t, "Caller 2 merged before outMu unlock", func() bool {
		e.h.mu.Lock()
		defer e.h.mu.Unlock()
		req := e.h.grantReqs["w1"]
		return req != nil && len(req.agents) == 2
	})
	hs.outMu.Unlock()

	waitCond(t, "sentAgents reaches 2", func() bool {
		e.h.mu.Lock()
		defer e.h.mu.Unlock()
		req := e.h.grantReqs["w1"]
		return req != nil && req.sentAgents == 2
	})
	f.send(map[string]any{"type": "resync", "revision": f.rev})
	var prompts []map[string]any
	for _, m := range f.drainUntilType("catalog") {
		if m["type"] == "grantRequest" {
			prompts = append(prompts, m)
		}
	}
	if len(prompts) == 0 {
		t.Fatal("expected at least one grantRequest frame")
	}
	prev := 0
	for i, p := range prompts {
		list := agents(p)
		if len(list) < prev {
			t.Fatalf("prompt %d shrank agents list from %d to %d: %+v", i, prev, len(list), prompts)
		}
		prev = len(list)
	}
	lastAgents := agents(prompts[len(prompts)-1])
	if !reflect.DeepEqual(lastAgents, []string{"Claude · 修复登录 r1", "Claude · 修复登录 r2"}) {
		t.Fatalf("final agents = %v", lastAgents)
	}

	f.send(map[string]any{"type": "grantRequestResult", "id": prompts[0]["id"], "allowed": false, "reason": "denied"})
	<-c1
	<-c2
}
