package browser

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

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

// readGrantState waits for the transition to active/inactive. The command and
// its grant's grantState are written by different goroutines, so a command
// frame can arrive first and leave that grantState in the socket; matching
// only the frame type would consume the stale one and race the next request
// against a revoke that has not been processed yet.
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
	e, f := grantEnv(t)
	res := e.doAsync(mustCaller("w1", "r1"), Params{Op: "open", Args: openArgs, GrantWaitMS: 5000})
	req := f.readMap("grantRequest")
	if req["id"] != "q1" || req["workspace"] != "w1" || req["workspaceName"] != "项目-w1" || req["current"] != "" ||
		!reflect.DeepEqual(agents(req), []string{"Claude · 修复登录 r1"}) {
		t.Fatalf("grantRequest %+v", req)
	}
	select {
	case r := <-res:
		t.Fatalf("returned before the user answered: %+v", r)
	case <-time.After(100 * time.Millisecond):
	}
	// The native user allows: an ordinary grant for this connection.
	f.send(map[string]any{"type": "grant", "token": "g_test", "workspace": "w1"})
	cmd := f.nextCommand()
	if cmd.Op != "open" {
		t.Fatalf("command %+v", cmd)
	}
	f.reply(f.commandID(cmd), map[string]any{"tabState": map[string]any{"url": "https://example.com/", "title": "Example", "seq": 1}})
	if r := <-res; r.err != nil {
		t.Fatal(r.err)
	}
}

func TestGrantRequestPromptClosesAfterGrant(t *testing.T) {
	t.Parallel()
	e, f := grantEnv(t)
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
	e, f := grantEnv(t)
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
	e, f := grantEnv(t)
	res := e.doAsync(mustCaller("w1", "r1"), Params{Op: "open", Args: openArgs, GrantWaitMS: 5000})
	f.readMap("grantRequest")
	f.conn.CloseNow()
	r := <-res
	if r.err == nil || faultCode(r.err) != "client_unavailable" || exitCode(r.err) != 3 {
		t.Fatalf("disconnect: %v", r.err)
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
	e, f := grantEnv(t)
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
	e, f := grantEnv(t)
	f.grant("w1")
	e.h.mu.Lock()
	_, _, own := e.h.requireGrantLocked("w1")
	_, _, other := e.h.requireGrantLocked("w2")
	e.h.mu.Unlock()
	if own != nil || faultCode(other) != "control_required" {
		t.Fatalf("w1=%v w2=%v", own, other)
	}
}
