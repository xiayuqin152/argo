package browser

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestStage62TimeoutArgsForExtendedOps(t *testing.T) {
	t.Parallel()
	base := map[string]string{
		"eval":       `{"script":"1+1"}`,
		"snapshot":   `{}`,
		"find":       `{"role":"button"}`,
		"type":       `{"text":"hello"}`,
		"scroll":     `{"dx":0,"dy":120}`,
		"screenshot": `{}`,
		"pdf":        `{}`,
		"upload":     `{"paths":["/tmp/a.txt"]}`,
	}
	for op, rawBase := range base {
		t.Run(op, func(t *testing.T) {
			var args map[string]any
			if err := json.Unmarshal([]byte(rawBase), &args); err != nil {
				t.Fatal(err)
			}
			for _, ms := range []float64{1, 15000, 600000} {
				args["timeout"] = ms
				raw, _ := json.Marshal(args)
				got, err := checkArgs(op, ops[op], raw)
				if err != nil {
					t.Errorf("%s timeout %v rejected: %v", op, ms, err)
				} else if got["timeout"] != ms {
					t.Errorf("%s timeout = %v, want %v", op, got["timeout"], ms)
				}
			}
			for _, bad := range []any{0, -1, 600001, 1.5, "1000", true, nil} {
				args["timeout"] = bad
				raw, _ := json.Marshal(args)
				if _, err := checkArgs(op, ops[op], raw); err == nil || exitCode(err) != 2 {
					t.Errorf("%s accepted invalid timeout %v: %v", op, bad, err)
				}
			}
			delete(args, "timeout")
			raw, _ := json.Marshal(args)
			if got, err := checkArgs(op, ops[op], raw); err != nil || got["timeout"] != nil {
				t.Errorf("%s default args changed: %v %v", op, got, err)
			}
		})
	}
	// Existing actionability timeout 0 remains valid.
	if _, err := checkArgs("click", ops["click"], json.RawMessage(`{"ref":"e1","timeout":0}`)); err != nil {
		t.Errorf("click timeout 0 rejected: %v", err)
	}
}

func TestStage62TimeoutBudgetForExtendedOps(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		op   string
		args map[string]any
		want time.Duration
	}{
		{"eval explicit", "eval", map[string]any{"timeout": float64(45000)}, 60 * time.Second},
		{"snapshot explicit", "snapshot", map[string]any{"timeout": float64(45000)}, 60 * time.Second},
		{"find explicit capped", "find", map[string]any{"timeout": float64(600000)}, MaxTimeout},
		{"type explicit", "type", map[string]any{"timeout": float64(60000)}, 75 * time.Second},
		{"scroll short keeps default", "scroll", map[string]any{"timeout": float64(1000)}, DefaultTimeout},
		{"screenshot explicit", "screenshot", map[string]any{"timeout": float64(300000)}, 315 * time.Second},
		{"pdf explicit", "pdf", map[string]any{"timeout": float64(300000)}, 315 * time.Second},
		{"upload explicit capped", "upload", map[string]any{"timeout": float64(600000)}, MaxTimeout},
		{"screenshot default", "screenshot", map[string]any{}, CaptureTimeout},
		{"upload default", "upload", map[string]any{}, uploadTimeout},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := commandTimeout(Params{Op: tc.op}, tc.args); got != tc.want {
				t.Errorf("commandTimeout(%s, %v) = %v, want %v", tc.op, tc.args, got, tc.want)
			}
		})
	}
	if got := commandTimeout(Params{Op: "eval", TimeoutMS: 5000}, map[string]any{"timeout": float64(600000)}); got != 5*time.Second {
		t.Errorf("TimeoutMS override = %v, want 5s", got)
	}

	base := map[string]map[string]any{
		"eval":       {"script": "1+1"},
		"snapshot":   {},
		"find":       {"role": "button"},
		"type":       {"text": "hello"},
		"scroll":     {"dx": float64(0), "dy": float64(120)},
		"screenshot": {},
		"pdf":        {},
		"upload":     {"paths": []string{"/tmp/a.txt"}},
	}
	for op, args := range base {
		args["timeout"] = float64(600000)
		raw, _ := json.Marshal(args)
		got, err := CallTimeout(Params{Op: op, Args: raw, GrantWaitMS: 60000})
		if err != nil || got != 665*time.Second {
			t.Errorf("%s explicit timeout transport = (%v, %v), want 665s", op, got, err)
		}
		delete(args, "timeout")
		raw, _ = json.Marshal(args)
		if got, err := CallTimeout(Params{Op: op, Args: raw, GrantWaitMS: 60000}); err != nil || got != 0 {
			t.Errorf("%s default transport = (%v, %v), want 0 (control default)", op, got, err)
		}
	}
}

func TestStage62MCPTimeoutSchemasAndArgs(t *testing.T) {
	t.Parallel()
	schemas := map[string]map[string]any{}
	for _, raw := range MCPTools() {
		schemas[raw["name"].(string)] = raw
	}
	tools := []string{
		"browser_snapshot", "browser_find", "browser_type", "browser_scroll",
		"browser_screenshot", "browser_upload", "browser_eval",
	}
	for _, name := range tools {
		tool, ok := schemas[name]
		if !ok {
			t.Fatalf("missing tool %s", name)
		}
		props := tool["inputSchema"].(map[string]any)["properties"].(map[string]any)
		timeout, _ := props["timeout"].(map[string]any)
		if timeout == nil || timeout["type"] != "integer" || timeout["minimum"] != 1 || timeout["maximum"] != MaxTimeout.Milliseconds() {
			t.Errorf("%s timeout schema = %v", name, timeout)
		}
	}

	for _, tc := range []struct {
		tool, args, wantOp string
	}{
		{"browser_snapshot", `{"timeout":45000}`, "snapshot"},
		{"browser_find", `{"role":"button","timeout":45000}`, "find"},
		{"browser_type", `{"text":"hi","timeout":45000}`, "type"},
		{"browser_scroll", `{"dx":0,"dy":100,"timeout":45000}`, "scroll"},
		{"browser_screenshot", `{"timeout":45000}`, "screenshot"},
		{"browser_upload", `{"paths":["/abs/a.txt"],"timeout":45000}`, "upload"},
		{"browser_eval", `{"script":"1","timeout":45000}`, "eval"},
	} {
		var got Params
		m := &MCP{Dir: "/work", Call: func(_ context.Context, p Params) (json.RawMessage, error) {
			got = p
			if p.Op == "screenshot" {
				return json.RawMessage(`{"png":"iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+a0x8AAAAASUVORK5CYII=","width":1,"height":1}`), nil
			}
			return json.RawMessage(`{}`), nil
		}}
		var args map[string]any
		if err := json.Unmarshal([]byte(tc.args), &args); err != nil {
			t.Fatal(err)
		}
		if _, isErr := direct(t, m, tc.tool, args); isErr {
			t.Errorf("%s %s failed", tc.tool, tc.args)
			continue
		}
		if got.Op != tc.wantOp || !strings.Contains(string(got.Args), `"timeout":45000`) {
			t.Errorf("%s mapped to op=%q args=%s", tc.tool, got.Op, got.Args)
		}
	}

	// Invalid timeouts are rejected by the shared broker validation.
	e := newBrokerEnv(t)
	m := &MCP{Call: hubCall(e)}
	for _, tc := range []struct {
		tool string
		args map[string]any
	}{
		{"browser_eval", map[string]any{"script": "1", "timeout": 0}},
		{"browser_snapshot", map[string]any{"timeout": 600001}},
		{"browser_screenshot", map[string]any{"timeout": 1.5}},
	} {
		text, isErr := direct(t, m, tc.tool, tc.args)
		if !isErr || !strings.Contains(text, "1..600000") {
			t.Errorf("%s %v: isError=%v text=%q, want 1..600000 usage error", tc.tool, tc.args, isErr, text)
		}
	}
}

func stage62GrantRun(f *hostDispatchPeer, tab, run string) {
	f.h.mu.Lock()
	for i := range f.h.state.Tabs {
		if f.h.state.Tabs[i].ID == tab {
			f.h.state.Tabs[i].GrantedRuns = append(f.h.state.Tabs[i].GrantedRuns, run)
		}
	}
	f.h.mu.Unlock()
}

func TestStage62TimeoutDiagnosticHintsAndPhases(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		op     string
		want   []string
		absent []string
	}{
		{"ask-user", []string{"可传 --timeout <秒>（1..3600）调大等待时间", "请勿原样盲目重试"}, []string{"最高 600000", "--timeout <毫秒>", "585000"}},
		{"open", []string{"若页面加载较慢，可传 --timeout <毫秒>（最高 585000）调大", "请勿原样盲目重试"}, []string{"600000", "1..3600"}},
		{"goto", []string{"若页面加载较慢，可传 --timeout <毫秒>（最高 585000）调大"}, []string{"600000", "1..3600"}},
		{"back", []string{"若页面加载较慢，可传 --timeout <毫秒>（最高 585000）调大"}, []string{"600000"}},
		{"forward", []string{"若页面加载较慢，可传 --timeout <毫秒>（最高 585000）调大"}, []string{"600000"}},
		{"reload", []string{"若页面加载较慢，可传 --timeout <毫秒>（最高 585000）调大"}, []string{"600000"}},
		{"click", []string{"若页面加载或异步脚本耗时较长，可传 --timeout <毫秒>（最高 600000）调大", "请勿原样盲目重试"}, []string{"585000", "1..3600"}},
		{"eval", []string{"若页面加载或异步脚本耗时较长，可传 --timeout <毫秒>（最高 600000）调大"}, []string{"585000"}},
		{"snapshot", []string{"可传 --timeout <毫秒>（最高 600000）"}, []string{"585000"}},
		{"find", []string{"可传 --timeout <毫秒>（最高 600000）"}, []string{"585000"}},
		{"type", []string{"可传 --timeout <毫秒>（最高 600000）"}, []string{"585000"}},
		{"scroll", []string{"可传 --timeout <毫秒>（最高 600000）"}, []string{"585000"}},
		{"screenshot", []string{"可传 --timeout <毫秒>（最高 600000）"}, []string{"585000"}},
		{"pdf", []string{"可传 --timeout <毫秒>（最高 600000）"}, []string{"585000"}},
		{"upload", []string{"可传 --timeout <毫秒>（最高 600000）"}, []string{"585000"}},
		{"wait", []string{"可传 --timeout <毫秒>（最高 600000）"}, []string{"585000"}},
		{"text", []string{"请检查本地客户端页面状态，请勿原样盲目重试"}, []string{"--timeout", "600000", "585000", "1..3600"}},
		{"tabs", []string{"请检查本地客户端页面状态，请勿原样盲目重试"}, []string{"--timeout", "600000"}},
		{"console", []string{"请检查本地客户端页面状态，请勿原样盲目重试"}, []string{"--timeout", "600000"}},
		{"network", []string{"请检查本地客户端页面状态，请勿原样盲目重试"}, []string{"--timeout", "600000"}},
		{"close", []string{"请检查本地客户端页面状态，请勿原样盲目重试"}, []string{"--timeout", "600000"}},
		{"dialog", []string{"请检查本地客户端页面状态，请勿原样盲目重试"}, []string{"--timeout", "600000"}},
		{"use", []string{"请检查本地客户端页面状态，请勿原样盲目重试"}, []string{"--timeout", "600000"}},
		{"history", []string{"请检查本地客户端页面状态，请勿原样盲目重试"}, []string{"--timeout", "600000"}},
		{"downloads", []string{"请检查本地客户端页面状态，请勿原样盲目重试"}, []string{"--timeout", "600000"}},
	} {
		msg := timeoutDiagnostic(tc.op, "t1", 30*time.Second, timeoutPhaseQueued)
		for _, want := range tc.want {
			if !strings.Contains(msg, want) {
				t.Errorf("%s timeout diagnostic lacks %q: %s", tc.op, want, msg)
			}
		}
		for _, absent := range tc.absent {
			if strings.Contains(msg, absent) {
				t.Errorf("%s timeout diagnostic unexpectedly contains %q: %s", tc.op, absent, msg)
			}
		}
	}
	for _, tc := range []struct {
		phase int32
		want  string
	}{
		{timeoutPhaseQueued, "阶段：排队未发出"},
		{timeoutPhaseSending, "阶段：正在发往 Mac"},
		{timeoutPhaseSent, "阶段：已发往 Mac 等待页面或脚本响应"},
	} {
		msg := timeoutDiagnostic("eval", "t1", 30*time.Second, tc.phase)
		if !strings.Contains(msg, tc.want) {
			t.Errorf("phase %d diagnostic lacks %q: %s", tc.phase, tc.want, msg)
		}
	}
}

func TestStage62HostTimeoutDiagnosticsQueued(t *testing.T) {
	f := newHostDispatchPeer(t)
	stage62GrantRun(f, "t1", "r1")
	f.hs.outMu.Lock()
	_, _, err := f.h.callHost(f.ctx, Caller{WS: "w1", Run: "r1"}, f.hs, "fixture-grant", "t1", "click", map[string]any{"ref": "e1"}, 25*time.Millisecond, 1, nil)
	f.hs.outMu.Unlock()
	if err == nil || faultCode(err) != "timeout" {
		t.Fatalf("queued timeout err = %v, want timeout", err)
	}
	for _, want := range []string{
		"浏览器命令超时",
		"操作 click",
		"标签 t1",
		"预算 0.025s",
		"阶段：排队未发出",
		"--timeout <毫秒>（最高 600000）",
		"请勿原样盲目重试",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("timeout diagnostic lacks %q: %s", want, err)
		}
	}
	f.clean()
	f.neighbour()
}

func TestStage62HostTimeoutDiagnosticsSent(t *testing.T) {
	f := newHostDispatchPeer(t)
	stage62GrantRun(f, "t1", "r1")
	ch := make(chan error, 1)
	go func() {
		_, _, err := f.h.callHost(f.ctx, Caller{WS: "w1", Run: "r1"}, f.hs, "fixture-grant", "t1", "eval", map[string]any{"script": "1"}, 60*time.Millisecond, 1, nil)
		ch <- err
	}()
	m := f.read("command")
	if m.Op != "eval" || messageTabID(m.Tab) != "t1" {
		t.Fatalf("unexpected wire command: %+v", m)
	}
	err := <-ch
	if err == nil || faultCode(err) != "timeout" {
		t.Fatalf("sent timeout err = %v, want timeout", err)
	}
	for _, want := range []string{
		"浏览器命令超时",
		"操作 eval",
		"标签 t1",
		"阶段：已发往 Mac 等待页面或脚本响应",
		"请勿原样盲目重试",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("timeout diagnostic lacks %q: %s", want, err)
		}
	}
	f.clean()
}

func TestStage62HostTimeoutDiagnosticsSending(t *testing.T) {
	f := newHostDispatchPeer(t)
	stage62GrantRun(f, "t1", "r1")
	f.hs.wmu.Lock()
	ch := make(chan error, 1)
	go func() {
		_, _, err := f.h.callHost(f.ctx, Caller{WS: "w1", Run: "r1"}, f.hs, "fixture-grant", "t1", "eval", map[string]any{"script": "1"}, 200*time.Millisecond, 1, nil)
		ch <- err
	}()
	waitCond(t, "sendCommand enters the write phase", func() bool {
		f.h.mu.Lock()
		defer f.h.mu.Unlock()
		for _, p := range f.hs.pending {
			if p.phase != nil && p.phase.Load() == timeoutPhaseSending {
				return true
			}
		}
		return false
	})
	err := <-ch
	f.hs.wmu.Unlock()
	if err == nil || faultCode(err) != "timeout" {
		t.Fatalf("sending timeout err = %v, want timeout", err)
	}
	for _, want := range []string{
		"浏览器命令超时",
		"操作 eval",
		"标签 t1",
		"阶段：正在发往 Mac",
		"可传 --timeout <毫秒>（最高 600000）调大",
		"请勿原样盲目重试",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("sending timeout diagnostic lacks %q: %s", want, err)
		}
	}
	f.clean()
	f.neighbour()
}

func TestStage62HostTimeoutDiagnosticsNoTimeoutOp(t *testing.T) {
	f := newHostDispatchPeer(t)
	stage62GrantRun(f, "t1", "r1")
	ch := make(chan error, 1)
	go func() {
		_, _, err := f.h.callHost(f.ctx, Caller{WS: "w1", Run: "r1"}, f.hs, "fixture-grant", "t1", "text", map[string]any{}, 60*time.Millisecond, 1, nil)
		ch <- err
	}()
	m := f.read("command")
	if m.Op != "text" || messageTabID(m.Tab) != "t1" {
		t.Fatalf("unexpected wire command: %+v", m)
	}
	err := <-ch
	if err == nil || faultCode(err) != "timeout" {
		t.Fatalf("text timeout err = %v, want timeout", err)
	}
	for _, want := range []string{
		"浏览器命令超时",
		"操作 text",
		"标签 t1",
		"阶段：已发往 Mac 等待页面或脚本响应",
		"请检查本地客户端页面状态，请勿原样盲目重试",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("text timeout diagnostic lacks %q: %s", want, err)
		}
	}
	if strings.Contains(err.Error(), "--timeout") {
		t.Errorf("text timeout diagnostic must not suggest --timeout: %s", err)
	}
	f.clean()
}

func TestStage62HostPrefersBufferedMacReply(t *testing.T) {
	p := &pendingCall{ch: make(chan hostReply, 1)}
	rep := hostReply{Code: "failed", Error: "脚本执行失败：ReferenceError: x is not defined"}
	p.ch <- rep
	got, ok := takeBufferedReply(p)
	if !ok || got.Code != rep.Code || got.Error != rep.Error {
		t.Fatalf("takeBufferedReply = (%+v, %v), want buffered reply", got, ok)
	}
	if _, ok := takeBufferedReply(&pendingCall{ch: make(chan hostReply, 1)}); ok {
		t.Fatal("takeBufferedReply consumed from an empty channel")
	}

	// A concrete Mac error delivered before the deadline is returned as-is,
	// not replaced by the generic timeout diagnostic.
	f := newHostDispatchPeer(t)
	stage62GrantRun(f, "t1", "r1")
	ch := make(chan error, 1)
	go func() {
		_, _, err := f.h.callHost(f.ctx, Caller{WS: "w1", Run: "r1"}, f.hs, "fixture-grant", "t1", "eval", map[string]any{"script": "1"}, 2*time.Second, 1, nil)
		ch <- err
	}()
	m := f.read("command")
	f.h.handleReply(f.hs, hostMessage{Type: "reply", Epoch: "fixture-epoch", ID: m.ID, OK: false, Code: "failed", Error: "页面脚本抛出异常：boom"})
	err := <-ch
	if err == nil || !strings.Contains(err.Error(), "页面脚本抛出异常：boom") || strings.Contains(err.Error(), "浏览器命令超时") {
		t.Fatalf("concrete Mac error was not preferred: %v", err)
	}
	f.clean()
}

func TestStage62TakeoverGuidance(t *testing.T) {
	e := newBrokerEnv(t)
	f := e.dial(t)
	defer f.conn.CloseNow()
	tab := takenTab(t, e, f)
	err := <-click(e)
	if err == nil || faultCode(err) != "takeover" {
		t.Fatalf("takeover err = %v, want takeover", err)
	}
	msg := err.Error()
	for _, want := range []string{
		ErrTakeover,
		"标签 " + tab,
		"被拒操作：click",
		"tabs、snapshot、text、console、network",
		"请勿对该标签重复重试写操作",
		"交还 Agent",
		"open --new",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("takeover guidance lacks %q: %s", want, msg)
		}
	}
	out := Format("tabs", map[string]any{
		"current": tab,
		"tabs": []any{map[string]any{
			"id": tab, "owner": "agent:r1", "title": "Example", "url": "https://example.com/",
			"takeover": true, "agentWaiting": true,
		}},
	})
	if !strings.Contains(out, "[用户接管中]") || !strings.Contains(out, "[Agent 等待交还]") {
		t.Errorf("tabs format does not mark takeover/agentWaiting: %q", out)
	}
}

func TestStage62MissingVsForeignWorkspaceTab(t *testing.T) {
	e, f := sessionBrowser(t)
	w1Page, _ := sessionOpenPage(t, e, f, Caller{WS: "w1", User: true}, "https://w1.example/page", false)
	w2Page, _ := sessionOpenPage(t, e, f, Caller{WS: "w2", User: true}, "https://secret-w2.example/private", false)
	agent := mustCaller("w1", "r1")

	// Missing/closed tab: distinct from another workspace's tab.
	_, err := e.h.Do(context.Background(), agent, Params{Op: "snapshot", Tab: "t999"})
	if err == nil || faultCode(err) != "tab_not_found" {
		t.Fatalf("missing tab err = %v, want tab_not_found", err)
	}
	for _, want := range []string{"标签 t999 不存在或已关闭", "tabs 查看当前 workspace 可用标签", "open --new"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("missing-tab error lacks %q: %s", want, err)
		}
	}

	// Another workspace's tab: do not leak its workspace id, URL or title.
	_, err = e.h.Do(context.Background(), agent, Params{Op: "snapshot", Tab: w2Page.ID})
	if err == nil || faultCode(err) != "tab_not_found" {
		t.Fatalf("foreign-workspace tab err = %v, want tab_not_found", err)
	}
	for _, want := range []string{"标签 " + w2Page.ID + " 属于其他工作区", "找不到本 workspace 的标签", "请切到对应工作区", "open --new"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("foreign-tab error lacks %q: %s", want, err)
		}
	}
	for _, secret := range []string{"w2", w2Page.URL, w2Page.Title} {
		if secret != "" && strings.Contains(err.Error(), secret) {
			t.Errorf("foreign-tab error leaked %q: %s", secret, err)
		}
	}

	// Explicit --tab open distinguishes missing vs other workspace too.
	openArgs, _ := json.Marshal(map[string]any{"url": "https://next.example/"})
	_, err = e.h.Do(context.Background(), agent, Params{Op: "open", Tab: "t999", Args: openArgs})
	if err == nil || faultCode(err) != "tab_not_found" || !strings.Contains(err.Error(), "标签 t999 不存在或已关闭") {
		t.Fatalf("open missing --tab err = %v", err)
	}
	_, err = e.h.Do(context.Background(), agent, Params{Op: "open", Tab: w2Page.ID, Args: openArgs})
	if err == nil || faultCode(err) != "tab_not_found" || !strings.Contains(err.Error(), "属于其他工作区") || strings.Contains(err.Error(), "secret-w2.example") {
		t.Fatalf("open foreign-workspace --tab err = %v", err)
	}

	// The same workspace's user page still fails with the ownership message.
	_, err = e.h.Do(context.Background(), agent, Params{Op: "snapshot", Tab: w1Page.ID})
	if err == nil || faultCode(err) != "forbidden" {
		t.Fatalf("same-workspace foreign owner err = %v, want forbidden", err)
	}

	// Page grant/revoke endpoints distinguish both cases and keep 404.
	status, out := userPageRequest(t, e, "POST", "/api/browser/grant?ws=w1", map[string]any{"tab": w2Page.ID, "run": "r1"})
	if status != 404 || out["code"] != "tab_not_found" || !strings.Contains(out["error"].(string), "属于其他工作区") {
		t.Fatalf("grant foreign-workspace tab: %d %+v", status, out)
	}
	if strings.Contains(out["error"].(string), "secret-w2.example") || strings.Contains(out["error"].(string), "w2") {
		t.Fatalf("grant foreign error leaked workspace/page: %+v", out)
	}
	status, out = userPageRequest(t, e, "POST", "/api/browser/grant?ws=w1", map[string]any{"tab": "t999", "run": "r1"})
	if status != 404 || out["code"] != "tab_not_found" || !strings.Contains(out["error"].(string), "不存在或已关闭") {
		t.Fatalf("grant missing tab: %d %+v", status, out)
	}
	status, out = userPageRequest(t, e, "DELETE", "/api/browser/grant?ws=w1&tab="+w2Page.ID, nil)
	if status != 404 || out["code"] != "tab_not_found" || !strings.Contains(out["error"].(string), "属于其他工作区") {
		t.Fatalf("revoke foreign-workspace tab: %d %+v", status, out)
	}
	status, out = userPageRequest(t, e, "DELETE", "/api/browser/grant?ws=w1&tab=t999", nil)
	if status != 404 || out["code"] != "tab_not_found" || !strings.Contains(out["error"].(string), "不存在或已关闭") {
		t.Fatalf("revoke missing tab: %d %+v", status, out)
	}
}

func TestStage62DownloadTabErrorsDistinguishForeignWorkspace(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", filepath.Join(t.TempDir(), "state"))
	e, f := sessionBrowser(t)
	w2Page, _ := sessionOpenPage(t, e, f, Caller{WS: "w2", User: true}, "https://secret-w2.example/file", false)

	status, out := e.postDownload(t, f.epoch, "t999", "d62001", "a.txt", "x", nil)
	if status != 404 || out["code"] != "tab_not_found" || !strings.Contains(out["error"].(string), "不存在或已关闭") {
		t.Fatalf("download missing tab: %d %+v", status, out)
	}
	status, out = e.postDownload(t, f.epoch, w2Page.ID, "d62002", "a.txt", "x", nil)
	if status != 404 || out["code"] != "tab_not_found" || !strings.Contains(out["error"].(string), "属于其他工作区") {
		t.Fatalf("download foreign-workspace tab: %d %+v", status, out)
	}
	if strings.Contains(out["error"].(string), "secret-w2.example") || strings.Contains(out["error"].(string), "w2") {
		t.Fatalf("download foreign error leaked workspace/page: %+v", out)
	}
}
