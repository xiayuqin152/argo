package browser

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestAskUser(t *testing.T) {
	for _, outcome := range []string{"complete", "unable", "timeout", "closed", "revoke", "disconnect"} {
		t.Run(outcome, func(t *testing.T) {
			e := newBrokerEnv(t)
			f := e.dial(t)
			defer f.conn.CloseNow()
			e.waitReady(t, f)
			f.grant("w1")
			tab, _ := sessionOpenPage(t, e, f, mustCaller("w1", "r1"), "https://a/", false)
			p := Params{Op: "ask-user", Tab: tab.ID, Args: json.RawMessage(`{"message":"请登录","timeout":3600}`)}
			if outcome == "timeout" {
				p.TimeoutMS = 100
			}
			done := make(chan error, 1)
			go func() {
				v, err := e.h.Do(context.Background(), mustCaller("w1", "r1"), p)
				if outcome == "complete" && err == nil {
					b, _ := json.Marshal(v)
					if !strings.Contains(string(b), "已登录") {
						done <- failed("missing feedback")
						return
					}
				}
				done <- err
			}()
			cmd := f.readType("command")
			if outcome != "timeout" && cmd.DeadlineMS != 3600000 {
				t.Fatalf("ask deadline %d", cmd.DeadlineMS)
			}
			// The same Agent cannot stack a second ask or write during help;
			// another Agent is refused earlier by the page-ownership check.
			dupCtx, dupCancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			defer dupCancel()
			if _, err := e.h.Do(dupCtx, mustCaller("w1", "r1"), p); err == nil || !strings.Contains(err.Error(), "已有") {
				t.Fatalf("duplicate: %v", err)
			}
			if _, err := e.h.Do(dupCtx, mustCaller("w1", "r1"), Params{Op: "reload", Tab: tab.ID}); err == nil || !strings.Contains(err.Error(), ErrTakeover) {
				t.Fatalf("write during help: %v", err)
			}
			switch outcome {
			case "complete":
				f.reply(f.commandID(cmd), map[string]any{"completed": true, "page": map[string]any{"url": "https://a/home", "title": "已登录", "navigated": true}})
			case "unable":
				f.send(map[string]any{"type": "reply", "id": f.commandID(cmd), "ok": false, "code": "failed", "error": "用户无法完成：没有手机"})
			case "closed":
				f.send(map[string]any{"type": "closed", "tab": tab.ID, "reason": "user_close"})
			case "revoke":
				f.send(map[string]any{"type": "revoke", "token": "g_test", "reason": "user"})
			case "disconnect":
				f.conn.CloseNow()
			}
			select {
			case err := <-done:
				want := 3
				if outcome == "complete" {
					want = 0
				}
				if outcome == "unable" {
					want = 1
				}
				got := 0
				if err != nil {
					got = exitCode(err)
				}
				if got != want {
					t.Fatalf("exit=%d want=%d err=%v", got, want, err)
				}
				if outcome == "unable" && !strings.Contains(err.Error(), "没有手机") {
					t.Fatal(err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("request did not end")
			}
		})
	}
}

func TestAskUserArgs(t *testing.T) {
	for _, raw := range []string{`{}`, `{"message":""}`, `{"message":"x","timeout":0}`, `{"message":"x","timeout":3601}`, `{"message":"x","timeout":1.5}`, `{"message":"` + strings.Repeat("中", 201) + `"}`,
		// B-02 untilUrl: an http(s) URL prefix, bounded.
		`{"message":"x","untilUrl":""}`, `{"message":"x","untilUrl":"javascript:alert(1)"}`, `{"message":"x","untilUrl":5}`, `{"message":"x","untilUrl":"https://a/` + strings.Repeat("x", 2048) + `"}`} {
		if _, err := checkArgs("ask-user", ops["ask-user"], json.RawMessage(raw)); err == nil || exitCode(err) != 2 {
			t.Fatalf("accepted %s: %v", raw, err)
		}
	}
	a, err := checkArgs("ask-user", ops["ask-user"], json.RawMessage(`{"message":"请登录"}`))
	if err != nil || a["timeout"] != float64(600) {
		t.Fatalf("defaults %v %v", a, err)
	}
	if a, err := checkArgs("ask-user", ops["ask-user"], json.RawMessage(`{"message":"请登录","untilUrl":"https://cloud.example.com/console"}`)); err != nil || a["untilUrl"] != "https://cloud.example.com/console" {
		t.Fatalf("untilUrl %v %v", a, err)
	}
}

// `point` names the control the user has to operate. It is a ref of the tab's
// own snapshot in any of the spellings the other commands accept, and is passed
// to the host normalized.
func TestAskUserPointArgs(t *testing.T) {
	for _, point := range []string{`""`, `5`, `null`, `"e"`, `"@x1"`, `"#submit"`, `"@e12 "`, `"@e12\n"`, `"@@e12"`, `"e1234567890"`, `"f2"`, `["e1"]`} {
		raw := `{"message":"请改责任人","point":` + point + `}`
		if _, err := checkArgs("ask-user", ops["ask-user"], json.RawMessage(raw)); err == nil || exitCode(err) != 2 {
			t.Fatalf("accepted %s: %v", raw, err)
		}
	}
	for in, want := range map[string]string{"@e12": "e12", "e12": "e12", "ref=e12": "e12", "@f2e15": "f2e15", "ref=@e3": "e3"} {
		raw := `{"message":"请改责任人","timeout":30,"point":"` + in + `"}`
		a, err := checkArgs("ask-user", ops["ask-user"], json.RawMessage(raw))
		if err != nil || a["point"] != want || a["timeout"] != float64(30) || a["message"] != "请改责任人" {
			t.Fatalf("%s: %v %v", in, a, err)
		}
	}
	// Without point nothing changes: no key is added for the host to see.
	a, err := checkArgs("ask-user", ops["ask-user"], json.RawMessage(`{"message":"请登录"}`))
	if _, has := a["point"]; err != nil || has {
		t.Fatalf("point appeared by itself: %v %v", a, err)
	}
	// point belongs to ask-user only; the other ops keep refusing it.
	for _, op := range []string{"click", "hover", "scroll", "snapshot", "wait"} {
		if _, err := checkArgs(op, ops[op], json.RawMessage(`{"ref":"e1","point":"e2"}`)); err == nil || exitCode(err) != 2 {
			t.Fatalf("%s accepted point: %v", op, err)
		}
	}
}

// The outline the Mac draws for `point` lives exactly as long as the host's
// ask-user task, so every way the request ends has to reach the host: a reply
// when the user answers, a cancel when the caller gives up, the wait runs out
// or the grant is withdrawn. A reply from a host that could not show the
// control still serves the request and says why.
func TestAskUserPointReachesHostAndEndsWithTheRequest(t *testing.T) {
	for _, outcome := range []string{"complete", "old_client", "unable", "timeout", "caller_cancel", "revoke"} {
		t.Run(outcome, func(t *testing.T) {
			e := newBrokerEnv(t)
			f := e.dial(t)
			defer f.conn.CloseNow()
			e.waitReady(t, f)
			f.grant("w1")
			tab, _ := sessionOpenPage(t, e, f, mustCaller("w1", "r1"), "https://a/", false)
			p := Params{Op: "ask-user", Tab: tab.ID, Args: json.RawMessage(`{"message":"把责任人改成 USDS 同事","timeout":3600,"point":"@e12"}`)}
			if outcome == "timeout" {
				p.TimeoutMS = 100
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			type result struct {
				v   any
				err error
			}
			done := make(chan result, 1)
			go func() {
				v, err := e.h.Do(ctx, mustCaller("w1", "r1"), p)
				done <- result{v, err}
			}()
			cmd := f.readType("command")
			if cmd.Op != "ask-user" || cmd.Args["point"] != "e12" || cmd.Args["message"] != "把责任人改成 USDS 同事" {
				t.Fatalf("host command: %+v", cmd)
			}
			id := f.commandID(cmd)
			switch outcome {
			case "complete":
				f.reply(id, map[string]any{"completed": true, "pointed": false, "pointNote": "找不到 e12：页面已变化，请重新 snapshot", "page": map[string]any{"url": "https://a/", "title": "设置"}})
			case "old_client":
				f.reply(id, map[string]any{"completed": true, "page": map[string]any{"url": "https://a/", "title": "设置"}})
			case "unable":
				f.send(map[string]any{"type": "reply", "id": id, "ok": false, "code": "failed", "error": "用户无法完成：没有权限"})
			case "caller_cancel":
				cancel()
			case "revoke":
				f.send(map[string]any{"type": "revoke", "token": "g_test", "reason": "user"})
			}
			if outcome != "complete" && outcome != "old_client" && outcome != "unable" {
				c := f.readType("cancel")
				if f.commandID(c) != id {
					t.Fatalf("cancel names another command: %+v", c)
				}
			}
			select {
			case r := <-done:
				switch outcome {
				case "complete":
					if r.err != nil {
						t.Fatal(r.err)
					}
					out := Format("ask-user", r.v.(map[string]any))
					if !strings.Contains(out, "没能在页面上描出") || !strings.Contains(out, "找不到 e12") || !strings.Contains(out, "https://a/") {
						t.Fatalf("the Agent is not told the control was not shown: %s", out)
					}
				case "old_client":
					if r.err != nil {
						t.Fatal(r.err)
					}
					if out := Format("ask-user", r.v.(map[string]any)); !strings.Contains(out, "没能在页面上描出") || !strings.Contains(out, "版本较旧") {
						t.Fatalf("a client that ignored point is not reported: %s", out)
					}
				case "unable":
					if r.err == nil || exitCode(r.err) != 1 {
						t.Fatalf("unable: %v", r.err)
					}
				default:
					if r.err == nil {
						t.Fatal("the request ended without an error")
					}
				}
			case <-time.After(5 * time.Second):
				t.Fatal("request did not end")
			}
			// Nothing of the ask is left on the broker: the tab can ask again.
			e.h.mu.Lock()
			left := e.h.asks[tab.ID]
			e.h.mu.Unlock()
			if left {
				t.Fatal("the tab is still reserved by the ended ask")
			}
		})
	}
}

func TestAssistanceFeedback(t *testing.T) {
	out := Format("ask-user", map[string]any{"completed": true, "page": map[string]any{"url": "https://a/home", "title": "已登录", "navigated": true}})
	if !strings.Contains(out, "https://a/home") || !strings.Contains(out, "已登录") {
		t.Fatal(out)
	}
	for _, op := range []string{"ask-user", "reload"} {
		_, err := newBrokerEnv(t).h.Do(context.Background(), mustCaller("w1", "r1"), Params{Op: op, TimeoutMS: 3600001})
		if err == nil || exitCode(err) != 2 {
			t.Fatalf("deadline ceiling %s: %v", op, err)
		}
	}
}

// B-01: an Agent's pending ask-user is visible to the Agent views (run, tab,
// message, deadline), announces start/reminder/end, and is gone afterwards.
// The reminder starts one minute before the deadline with a new identity.
func TestAskUserIsVisibleToAgentViews(t *testing.T) {
	e := newBrokerEnv(t)
	base := time.Date(2026, 11, 5, 12, 0, 0, 0, time.UTC)
	var clock sync.Mutex
	now := base
	e.h.now = func() time.Time { clock.Lock(); defer clock.Unlock(); return now }
	var remindIn time.Duration
	var remind func()
	stopped := false
	e.h.after = func(d time.Duration, fn func()) func() {
		clock.Lock()
		defer clock.Unlock()
		if d != 540*time.Second { // the grant's own expiry timers
			return func() {}
		}
		remindIn, remind = d, fn
		return func() { clock.Lock(); stopped = true; clock.Unlock() }
	}
	changes := make(chan struct{}, 8)
	e.h.OnAsk(func() { changes <- struct{}{} })
	f := e.dial(t)
	defer f.conn.CloseNow()
	e.waitReady(t, f)
	f.grant("w1")
	tab, _ := sessionOpenPage(t, e, f, mustCaller("w1", "r1"), "https://a/", false)
	done := make(chan error, 1)
	go func() {
		_, err := e.h.Do(context.Background(), mustCaller("w1", "r1"), Params{Op: "ask-user", Tab: tab.ID, Args: json.RawMessage(`{"message":"请完成登录","timeout":600}`)})
		done <- err
	}()
	cmd := f.readType("command")
	<-changes
	got := e.h.AgentAsks("r1")
	if len(got) != 1 || got[0].Tab != tab.ID || got[0].Message != "请完成登录" || got[0].Reminder ||
		!got[0].Started.Equal(base) || !got[0].Deadline.Equal(base.Add(600*time.Second)) || !strings.HasPrefix(got[0].ID, "browser-") {
		t.Fatalf("pending ask: %+v", got)
	}
	if other := e.h.AgentAsks("r2"); len(other) != 0 {
		t.Fatalf("another run sees the ask: %+v", other)
	}
	clock.Lock()
	in, fire := remindIn, remind
	clock.Unlock()
	if in != 540*time.Second || fire == nil {
		t.Fatalf("reminder scheduled in %v", in)
	}
	clock.Lock()
	now = base.Add(540 * time.Second)
	clock.Unlock()
	fire()
	<-changes
	r := e.h.AgentAsks("r1")
	if len(r) != 1 || !r[0].Reminder || r[0].ID != got[0].ID+".remind" {
		t.Fatalf("reminder: %+v", r)
	}
	// The grant's expiry reads the same clock; go back before replying.
	clock.Lock()
	now = base
	clock.Unlock()
	f.reply(f.commandID(cmd), map[string]any{"completed": true, "page": map[string]any{"url": "https://a/home", "title": "已登录"}})
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	<-changes
	if left := e.h.AgentAsks("r1"); len(left) != 0 {
		t.Fatalf("ask outlived its request: %+v", left)
	}
	clock.Lock()
	defer clock.Unlock()
	if !stopped {
		t.Fatal("the reminder timer was not stopped")
	}
}

// A short wait gets no reminder, and a caller without a run (a CLI started by
// hand) has no Agent view to show it in.
func TestAskUserReminderAndRunlessCaller(t *testing.T) {
	short := agentAsk{started: time.Unix(0, 0), deadline: time.Unix(119, 0)}
	if _, ok := short.remindAt(); ok {
		t.Fatal("a 119 s wait got a reminder")
	}
	long := agentAsk{started: time.Unix(0, 0), deadline: time.Unix(120, 0)}
	if at, ok := long.remindAt(); !ok || !at.Equal(time.Unix(60, 0)) {
		t.Fatalf("120 s wait reminder at %v %v", at, ok)
	}
	e := newBrokerEnv(t)
	f := e.dial(t)
	defer f.conn.CloseNow()
	e.waitReady(t, f)
	f.grant("w1")
	c := Caller{WS: "w1", Terminal: "term1"}
	tab, _ := sessionOpenPage(t, e, f, c, "https://a/", false)
	done := make(chan error, 1)
	go func() {
		_, err := e.h.Do(context.Background(), c, Params{Op: "ask-user", Tab: tab.ID, Args: json.RawMessage(`{"message":"请登录","timeout":600}`)})
		done <- err
	}()
	cmd := f.readType("command")
	if e.h.AgentAsks("") != nil {
		t.Fatal("an empty run matched")
	}
	e.h.askMu.Lock()
	n := len(e.h.agentAsks)
	e.h.askMu.Unlock()
	if n != 0 {
		t.Fatalf("a run-less ask was recorded: %d", n)
	}
	f.reply(f.commandID(cmd), map[string]any{"completed": true, "page": map[string]any{"url": "https://a/", "title": "a"}})
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
