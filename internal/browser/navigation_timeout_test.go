package browser

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"
)

func TestNavigationTimeoutArgs(t *testing.T) {
	t.Parallel()
	for _, op := range []string{"open", "goto", "back", "forward", "reload"} {
		t.Run(op, func(t *testing.T) {
			args := map[string]any{}
			if op == "open" || op == "goto" {
				args["url"] = "https://a.test/"
			}
			check := func() (map[string]any, error) {
				raw, _ := json.Marshal(args)
				return checkArgs(op, ops[op], raw)
			}
			if got, err := check(); err != nil || got["timeout"] != nil {
				t.Fatalf("default args changed: %v %v", got, err)
			}
			for _, ms := range []any{1, 15000, 45000, 585000} {
				args["timeout"] = ms
				if _, err := check(); err != nil {
					t.Errorf("timeout %v: %v", ms, err)
				}
			}
			for _, ms := range []any{0, -1, 585001, 600000, 1.5, "45000", true, nil} {
				args["timeout"] = ms
				if _, err := check(); err == nil || exitCode(err) != 2 {
					t.Errorf("timeout %v should be usage error: %v", ms, err)
				}
			}
		})
	}
	// Navigation's smaller range must not change actionability or wait.
	for _, tc := range []struct{ op, args string }{
		{"click", `{"ref":"e1","timeout":0}`},
		{"click", `{"ref":"e1","timeout":600000}`},
		{"wait", `{"load":true,"timeout":600000}`},
	} {
		if _, err := checkArgs(tc.op, ops[tc.op], json.RawMessage(tc.args)); err != nil {
			t.Errorf("existing %s timeout changed: %v", tc.op, err)
		}
	}
}

func TestNavigationTimeoutWireDeadline(t *testing.T) {
	for _, op := range []string{"open", "goto", "back", "forward", "reload"} {
		for _, tc := range []struct {
			name             string
			timeout, overall int64
			deadline         int64
		}{
			{"default", 0, 0, 30000},
			{"minimum", 1, 0, 30000},
			{"extended", 45000, 0, 60000},
			{"maximum", 585000, 0, 600000},
			{"overall override", 45000, 5000, 5000},
		} {
			t.Run(op+"/"+tc.name, func(t *testing.T) {
				e, f := sessionBrowser(t)
				c := Caller{WS: "w1", Run: "navigation"}
				if op != "open" {
					sessionOpenPage(t, e, f, c, "https://a.test/old", false)
				}
				args := map[string]any{}
				if op == "open" || op == "goto" {
					args["url"] = "https://a.test/new"
				}
				if tc.timeout != 0 {
					args["timeout"] = tc.timeout
				}
				raw, _ := json.Marshal(args)
				ch := e.doAsync(c, Params{Op: op, Args: raw, TimeoutMS: tc.overall})
				m := f.nextCommand()
				if m.Op != op || m.DeadlineMS != tc.deadline || m.DeadlineMS > 600000 {
					t.Fatalf("wire command: %+v", m)
				}
				if tc.timeout == 0 && m.Args["timeout"] != nil || tc.timeout != 0 && m.Args["timeout"] != float64(tc.timeout) {
					t.Fatalf("wire timeout: %v, want %d (0 means absent)", m.Args, tc.timeout)
				}
				select {
				case result := <-ch:
					t.Fatalf("command returned before the host finished: %+v", result)
				default:
				}
				if op == "open" {
					replySessionPage(f, m)
				} else {
					f.reply(f.commandID(m), map[string]any{"page": map[string]any{"url": "https://a.test/new", "title": "New", "committed": true}})
				}
				if result := <-ch; result.err != nil {
					t.Fatal(result.err)
				}
			})
		}
	}
}

func TestOpenTimeoutFollowsReusedPage(t *testing.T) {
	for _, path := range []string{"current", "explicit tab", "tab limit"} {
		t.Run(path, func(t *testing.T) {
			e, f := sessionBrowser(t)
			c := Caller{WS: "w1", Run: "navigation"}
			page, _ := sessionOpenPage(t, e, f, c, "https://a.test/old", false)
			args := map[string]any{"url": "https://a.test/new", "timeout": 45000}
			p := Params{Op: "open", TimeoutMS: 5000}
			if path == "explicit tab" {
				p.Tab = page.ID
			}
			if path == "tab limit" {
				e.h.opts.TabLimit = func() int { return 1 }
				args["new"] = true
			}
			p.Args, _ = json.Marshal(args)
			ch := e.doAsync(c, p)
			m := f.nextCommand()
			if m.Op != "goto" || messageTabID(m.Tab) != page.ID || m.Args["timeout"] != float64(45000) || m.DeadlineMS != 5000 {
				t.Fatalf("reused-page command lost timeout/deadline: %+v", m)
			}
			replySessionPage(f, m)
			result := <-ch
			if result.err != nil {
				t.Fatal(result.err)
			}
			reply := result.v.(map[string]any)
			if reply["navigation"] == nil || path == "tab limit" && reply["reason"] != reasonTabLimit {
				t.Fatalf("open result changed: %v", reply)
			}
		})
	}
}

func TestOpenTimeoutKeepsSameURLShortcut(t *testing.T) {
	e, f := sessionBrowser(t)
	c := Caller{WS: "w1", Run: "navigation"}
	page, _ := sessionOpenPage(t, e, f, c, "https://a.test/same", false)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	reply, err := e.h.Do(ctx, c, Params{Op: "open", Args: json.RawMessage(`{"url":"https://a.test/same#part","timeout":45000}`)})
	if err != nil {
		t.Fatal(err)
	}
	out := reply.(map[string]any)
	if out["reason"] != reasonSameURL || out["reused"] != true || out["tab"].(Tab).ID != page.ID || len(ownTabs(e, c)) != 1 {
		t.Fatalf("same URL did not activate the existing page: %v", out)
	}
}

func TestNavigationTimeoutPreservesOtherCommandDeadlines(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		op       string
		args     string
		deadline time.Duration
	}{
		{"click", `{"timeout":5000}`, 30 * time.Second},
		{"click", `{"timeout":45000}`, time.Minute},
		{"click", `{"timeout":600000}`, 10 * time.Minute},
		{"wait", `{"timeout":45000}`, 50 * time.Second},
		{"wait", `{"ms":600000}`, 10 * time.Minute},
		{"screenshot", `{}`, 2 * time.Minute},
		{"pdf", `{}`, 2 * time.Minute},
		{"upload", `{}`, 5 * time.Minute},
	} {
		t.Run(fmt.Sprintf("%s/%s", tc.op, tc.args), func(t *testing.T) {
			var args map[string]any
			json.Unmarshal([]byte(tc.args), &args)
			if got := commandTimeout(Params{Op: tc.op}, args); got != tc.deadline {
				t.Errorf("deadline %v, want %v", got, tc.deadline)
			}
		})
	}
}

func TestNavigationCallTimeout(t *testing.T) {
	t.Parallel()
	for _, op := range []string{"open", "goto", "back", "forward", "reload"} {
		args := map[string]any{"timeout": 585000}
		if op == "open" || op == "goto" {
			args["url"] = "https://a.test/"
		}
		raw, _ := json.Marshal(args)
		p := Params{Op: op, Args: raw, GrantWaitMS: 60000}
		if got, err := NavigationCallTimeout(p); err != nil || got != 665*time.Second {
			t.Errorf("%s transport budget: %v %v", op, got, err)
		}
		p.GrantWaitMS = 600000
		if got, err := NavigationCallTimeout(p); err != nil || got != 1205*time.Second {
			t.Errorf("%s maximum grant budget: %v %v", op, got, err)
		}
		p.TimeoutMS = 5000
		if got, err := NavigationCallTimeout(p); err != nil || got != 610*time.Second {
			t.Errorf("%s overall override: %v %v", op, got, err)
		}
		p.TimeoutMS = 600001
		if _, err := NavigationCallTimeout(p); err == nil || exitCode(err) != 2 {
			t.Errorf("%s invalid overall deadline: %v", op, err)
		}
		p.TimeoutMS, p.GrantWaitMS = 0, 600001
		if _, err := NavigationCallTimeout(p); err == nil || exitCode(err) != 2 {
			t.Errorf("%s invalid grant budget: %v", op, err)
		}
		delete(args, "timeout")
		p.Args, _ = json.Marshal(args)
		p.GrantWaitMS = 60000
		if got, err := NavigationCallTimeout(p); err != nil || got != 0 {
			t.Errorf("%s changed default transport: %v %v", op, got, err)
		}
	}
	for _, p := range []Params{
		{Op: "click", Args: json.RawMessage(`{"ref":"e1","timeout":600000}`)},
		{Op: "wait", Args: json.RawMessage(`{"load":true,"timeout":600000}`)},
		{Op: "batch", Commands: []Params{{Op: "open", Args: json.RawMessage(`{"url":"https://a.test/","timeout":585000}`)}}},
	} {
		if got, err := NavigationCallTimeout(p); err != nil || got != 0 {
			t.Errorf("%s changed existing transport limit: %v %v", p.Op, got, err)
		}
	}
}

func TestOpenNavigationOverallDeadlineRollsBack(t *testing.T) {
	e, f := sessionBrowser(t)
	c := Caller{WS: "w1", Run: "navigation"}
	ch := e.doAsync(c, Params{Op: "open", TimeoutMS: 25, Args: json.RawMessage(`{"url":"https://a.test/","timeout":45000}`)})
	m := f.nextCommand()
	if m.DeadlineMS != 25 || m.Args["timeout"] != float64(45000) {
		t.Fatalf("overall override changed: %+v", m)
	}
	if result := <-ch; faultCode(result.err) != "timeout" {
		t.Fatalf("deadline did not cancel open: %v", result.err)
	}
	rollback := f.readType("rollback")
	if messageTabID(rollback.Tab) != messageTabID(m.Tab) || len(ownTabs(e, c)) != 0 {
		t.Fatalf("timed-out open was not rolled back: %+v", rollback)
	}
}

func TestCallTimeoutAskUserWaitAndNavigation(t *testing.T) {
	t.Parallel()
	// ask-user: default 600s, max 3600s, plus GrantWait + 15s, honoring TimeoutMS up to 1h.
	for _, tc := range []struct {
		name string
		p    Params
		want time.Duration
	}{
		{"ask-user default", Params{Op: "ask-user", Args: json.RawMessage(`{"message":"请登录"}`)}, 615 * time.Second},
		{"ask-user default with grant", Params{Op: "ask-user", Args: json.RawMessage(`{"message":"请登录"}`), GrantWaitMS: 60000}, 675 * time.Second},
		{"ask-user 1h with max grant", Params{Op: "ask-user", Args: json.RawMessage(`{"message":"请登录","timeout":3600}`), GrantWaitMS: 600000}, 4215 * time.Second},
		{"ask-user TimeoutMS 30m override", Params{Op: "ask-user", Args: json.RawMessage(`{"message":"请登录","timeout":3600}`), TimeoutMS: 1800000}, 1815 * time.Second},
		{"ask-user TimeoutMS 1h override", Params{Op: "ask-user", Args: json.RawMessage(`{"message":"请登录","timeout":60}`), TimeoutMS: 3600000}, 3615 * time.Second},
		{"wait ms 600s", Params{Op: "wait", Args: json.RawMessage(`{"ms":600000}`)}, 615 * time.Second},
		{"wait load timeout 600s with grant", Params{Op: "wait", Args: json.RawMessage(`{"load":true,"timeout":600000}`), GrantWaitMS: 60000}, 675 * time.Second},
		{"wait text timeout 45s", Params{Op: "wait", Args: json.RawMessage(`{"text":"done","timeout":45000}`)}, 65 * time.Second},
		{"wait load default with max grant", Params{Op: "wait", Args: json.RawMessage(`{"load":true}`), GrantWaitMS: 600000}, 645 * time.Second},
		{"wait TimeoutMS override", Params{Op: "wait", Args: json.RawMessage(`{"load":true,"timeout":600000}`), TimeoutMS: 5000}, 20 * time.Second},
		{"open explicit navigation delegates", Params{Op: "open", Args: json.RawMessage(`{"url":"https://a.test/","timeout":585000}`), GrantWaitMS: 60000}, 665 * time.Second},
		{"open default keeps control default", Params{Op: "open", Args: json.RawMessage(`{"url":"https://a.test/"}`), GrantWaitMS: 60000}, 0},
		{"click keeps control default", Params{Op: "click", Args: json.RawMessage(`{"ref":"e1","timeout":600000}`)}, 0},
		{"batch keeps control default", Params{Op: "batch", Commands: []Params{{Op: "ask-user", Args: json.RawMessage(`{"message":"请登录"}`)}}}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := CallTimeout(tc.p)
			if err != nil || got != tc.want {
				t.Fatalf("CallTimeout(%+v) = (%v, %v), want (%v, nil)", tc.p, got, err, tc.want)
			}
		})
	}
	for _, bad := range []Params{
		{Op: "ask-user", Args: json.RawMessage(`{"message":"请登录"}`), TimeoutMS: 3600001},
		{Op: "ask-user", Args: json.RawMessage(`{"message":"请登录"}`), GrantWaitMS: 600001},
		{Op: "ask-user", Args: json.RawMessage(`{"message":"请登录","timeout":3601}`)},
		{Op: "wait", Args: json.RawMessage(`{"load":true}`), TimeoutMS: 600001},
		{Op: "wait", Args: json.RawMessage(`{"load":true}`), GrantWaitMS: 600001},
		{Op: "wait", Args: json.RawMessage(`{"load":true,"timeout":600001}`)},
	} {
		if _, err := CallTimeout(bad); err == nil || exitCode(err) != 2 {
			t.Errorf("CallTimeout(%+v) = %v, want usage error", bad, err)
		}
	}
}
