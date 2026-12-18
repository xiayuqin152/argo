package uibus_test

import (
	"context"
	"encoding/json"
	"errors"
	"loom/internal/workspace/workspacetest"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"loom/internal/control"
	"loom/internal/events"
	"loom/internal/events/eventstest"
	"loom/internal/uibus"
	"loom/internal/uibus/uibustest"
	"loom/internal/workspace"
)

func call(method string, params any) (uibus.Result, error) {
	var r uibus.Result
	err := control.Call(context.Background(), method, params, &r)
	return r, err
}

func next(t *testing.T, p *uibustest.Page) uibus.Event {
	t.Helper()
	select {
	case ev := <-p.Events:
		return ev
	case <-time.After(3 * time.Second):
		t.Fatal("no event")
	}
	return uibus.Event{}
}

func TestEveryCommandReachesThePage(t *testing.T) {
	e := uibustest.New(t)
	p := e.Connect(e.WS, func(ev uibus.Event) (*uibus.Ack, bool) {
		a := &uibus.Ack{ID: ev.ID, OK: true}
		if ev.Op == "terminal.new" {
			a.Result = json.RawMessage(`{"terminal":"t9"}`)
		}
		return a, true
	})
	t.Setenv("LOOM_RUN_ID", "run1")
	t.Setenv("LOOM_TERMINAL_ID", "term1")
	e.BindRun("run1", e.WS)
	file := filepath.Join(e.Root, "a.go")
	os.WriteFile(file, []byte("package a\n// changed\n"), 0600)

	if _, err := call("ui.open", uibus.OpenParams{Path: file, Line: 2, Column: 3}); err != nil {
		t.Fatal(err)
	}
	ev := next(t, p)
	if ev.Type != "ui" || ev.Op != "open" || ev.Path != file || ev.Line != 2 || ev.Column != 3 || ev.WS != e.WS || ev.Run != "run1" || ev.Terminal != "term1" || ev.ID == "" {
		t.Fatalf("open event %+v", ev)
	}
	if _, err := call("ui.diff", uibus.DiffParams{Path: file}); err != nil {
		t.Fatal(err)
	}
	if ev := next(t, p); ev.Op != "diff" || ev.Path != file {
		t.Fatalf("diff event %+v", ev)
	}
	// A deleted file still has a diff.
	if _, err := call("ui.diff", uibus.DiffParams{Path: filepath.Join(e.Root, "gone.go")}); err != nil {
		t.Fatal(err)
	}
	next(t, p)
	sub := filepath.Join(e.Root, "sub")
	os.Mkdir(sub, 0700)
	if _, err := call("ui.changed", uibus.ChangedParams{Repo: sub}); err != nil {
		t.Fatal(err)
	}
	if ev := next(t, p); ev.Op != "changed" || ev.Repo != e.Root {
		t.Fatalf("changed event %+v", ev)
	}
	if _, err := call("ui.notify", uibus.NotifyParams{Title: "完成", Body: "测试通过", ID: "k"}); err != nil {
		t.Fatal(err)
	}
	if ev := next(t, p); ev.Op != "notify" || ev.Title != "完成" || ev.Body != "测试通过" || ev.Key != "k" {
		t.Fatalf("notify event %+v", ev)
	}
	r, err := call("ui.terminal.new", uibus.TerminalParams{Cwd: sub, Title: "构建"})
	if err != nil {
		t.Fatal(err)
	}
	if ev := next(t, p); ev.Op != "terminal.new" || ev.Cwd != sub || ev.Title != "构建" || ev.Focus {
		t.Fatalf("terminal event %+v", ev)
	}
	if string(r.Page) != `{"terminal":"t9"}` {
		t.Fatalf("ack result not passed back: %s", r.Page)
	}
	var st uibus.Status
	if err := control.Call(context.Background(), "ui.status", nil, &st); err != nil || !st.Connected || len(st.Pages) != 1 || st.Pages[0].WS != e.WS {
		t.Fatalf("status %+v %v", st, err)
	}
}

func TestOutsidePathsAreForbidden(t *testing.T) {
	e := uibustest.New(t)
	p := e.Connect(e.WS, nil)
	secret := filepath.Join(e.Out, "secret.txt")
	link := filepath.Join(e.Root, "link.txt")
	if err := os.Symlink(secret, link); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		method string
		params any
	}{
		{"ui.open", uibus.OpenParams{Path: secret}},
		{"ui.open", uibus.OpenParams{Path: link}}, // symlink escaping the root
		{"ui.open", uibus.OpenParams{Path: e.Root + "/../out/secret.txt"}},
		{"ui.diff", uibus.DiffParams{Path: filepath.Join(e.Out, "missing.txt")}},
		{"ui.changed", uibus.ChangedParams{Repo: e.Out}},
		{"ui.terminal.new", uibus.TerminalParams{Cwd: e.Out}},
		{"ui.terminal.new", uibus.TerminalParams{Cwd: "/"}},
	}
	for _, c := range cases {
		_, err := call(c.method, c.params)
		if err == nil || !strings.Contains(err.Error(), "拒绝访问") {
			t.Errorf("%s %+v: want forbidden, got %v", c.method, c.params, err)
		}
	}
	select {
	case ev := <-p.Events:
		t.Fatalf("forbidden call reached the page: %+v", ev)
	default:
	}
	// A missing file inside a root is not-found, and relative paths are usage errors.
	if _, err := call("ui.open", uibus.OpenParams{Path: filepath.Join(e.Root, "nope.go")}); err == nil || !strings.Contains(err.Error(), "不存在") {
		t.Fatalf("missing: %v", err)
	}
	if _, err := call("ui.open", uibus.OpenParams{Path: "a.go"}); control.ExitCode(err) != control.CodeUsage {
		t.Fatalf("relative: %v", err)
	}
}

func TestNoPageIsDisconnected(t *testing.T) {
	e := uibustest.New(t)
	file := filepath.Join(e.Root, "a.go")
	_, err := call("ui.open", uibus.OpenParams{Path: file})
	if control.ExitCode(err) != control.CodeDisconnected {
		t.Fatalf("no page: %v", err)
	}
	p := e.Connect(e.WS, nil)
	p.Close()
	if _, err := call("ui.notify", uibus.NotifyParams{Title: "x", ID: "k"}); control.ExitCode(err) != control.CodeDisconnected {
		t.Fatalf("closed page: %v", err)
	}
	// A failed delivery gives back the id: the same id goes through once a page is there.
	e.Connect(e.WS, nil)
	if r, err := call("ui.notify", uibus.NotifyParams{Title: "x", ID: "k"}); err != nil || r.Deduped {
		t.Fatalf("after reconnect: %+v %v", r, err)
	}
}

func TestNotifyDedupeAndRateLimit(t *testing.T) {
	e := uibustest.New(t)
	p := e.Connect(e.WS, nil)
	if _, err := call("ui.notify", uibus.NotifyParams{Title: "a", ID: "same"}); err != nil {
		t.Fatal(err)
	}
	next(t, p)
	r, err := call("ui.notify", uibus.NotifyParams{Title: "a again", ID: "same"})
	if err != nil || !r.Deduped {
		t.Fatalf("dedupe: %+v %v", r, err)
	}
	for i := range uibus.NotifyLimit - 1 {
		if _, err := call("ui.notify", uibus.NotifyParams{Title: "n"}); err != nil {
			t.Fatalf("notify %d: %v", i, err)
		}
		next(t, p)
	}
	_, err = call("ui.notify", uibus.NotifyParams{Title: "over"})
	if err == nil || !strings.Contains(err.Error(), "太频繁") {
		t.Fatalf("rate limit: %v", err)
	}
	select {
	case ev := <-p.Events:
		t.Fatalf("limited notify reached the page: %+v", ev)
	default:
	}
}

func TestPageErrorsAndTimeouts(t *testing.T) {
	e := uibustest.New(t)
	e.Bus.Timeout = 300 * time.Millisecond
	file := filepath.Join(e.Root, "a.go")
	e.Connect(e.WS, func(ev uibus.Event) (*uibus.Ack, bool) {
		if ev.Op == "diff" {
			return nil, false // never answers
		}
		return &uibus.Ack{ID: ev.ID, OK: false, Error: "文件预览还没打开"}, true
	})
	if _, err := call("ui.open", uibus.OpenParams{Path: file}); err == nil || !strings.Contains(err.Error(), "文件预览还没打开") {
		t.Fatalf("page error: %v", err)
	}
	if _, err := call("ui.diff", uibus.DiffParams{Path: file}); err == nil || !strings.Contains(err.Error(), "没有回应") || control.ExitCode(err) != control.CodeFailed {
		t.Fatalf("timeout: %v", err)
	}
	// Receipts for unknown or expired ids are refused.
	if code := e.PostAck(uibus.Ack{ID: "nope", OK: true}); code != http.StatusNotFound {
		t.Fatalf("unknown ack: %d", code)
	}
}

func TestEventsPreferThePageOnTheWorkspace(t *testing.T) {
	e := uibustest.New(t)
	other := filepath.Join(e.Base, "home", "other")
	os.MkdirAll(other, 0700)
	w2, err := workspacetest.Create(e.Store, "o", []workspace.Root{{Path: other, Name: "other", Kind: workspace.KindFolder}})
	if err != nil {
		t.Fatal(err)
	}
	pOther := e.Connect(w2.ID, nil)
	pMine := e.Connect(e.WS, nil)
	if _, err := call("ui.open", uibus.OpenParams{Path: filepath.Join(e.Root, "a.go")}); err != nil {
		t.Fatal(err)
	}
	next(t, pMine)
	select {
	case ev := <-pOther.Events:
		t.Fatalf("page on another workspace got %+v", ev)
	case <-time.After(100 * time.Millisecond):
	}
}

func TestPageRoutesNeedAuth(t *testing.T) {
	e := uibustest.New(t)
	// The window socket: no token, then a cross-site Origin.
	h := http.Header{}
	h.Set("Origin", "http://"+e.Host)
	if _, resp, err := eventstest.TryDial(e.Host, h, nil); err == nil || resp == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("events without token: %v", err)
	}
	h.Set("Authorization", "Bearer "+uibustest.Token)
	h.Set("Origin", "http://evil.example")
	if _, resp, err := eventstest.TryDial(e.Host, h, nil); err == nil || resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("events cross-site: %v", err)
	}
	// An unknown workspace is refused on the subscription, not by the socket.
	c := eventstest.Dial(t, e.Host, eventstest.Header(e.Host, uibustest.Token), nil)
	c.Subscribe("ui", "nope", nil)
	if f := c.NextError("ui", 3*time.Second); f.Code != events.CodeNotFound {
		t.Fatalf("events unknown ws: %+v", f)
	}
	resp, err := http.Post(e.Srv.URL+"/api/ui/ack", "application/json", strings.NewReader(`{"id":"x","ok":true}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("ack without token: %d", resp.StatusCode)
	}
}

// The window socket keeps one ui subscription; subscribing again moves the
// page to the other workspace without a new connection.
func TestSwitchingTheWindowWorkspaceMovesThePage(t *testing.T) {
	e := uibustest.New(t)
	other := filepath.Join(e.Base, "home", "other")
	os.MkdirAll(other, 0700)
	w2, err := workspacetest.Create(e.Store, "o", []workspace.Root{{Path: other, Name: "other", Kind: workspace.KindFolder}})
	if err != nil {
		t.Fatal(err)
	}
	p := e.Connect(e.WS, nil)
	status := func() uibus.Status {
		var st uibus.Status
		if err := control.Call(context.Background(), "ui.status", nil, &st); err != nil {
			t.Fatal(err)
		}
		return st
	}
	if st := status(); len(st.Pages) != 1 || st.Pages[0].WS != e.WS {
		t.Fatalf("before: %+v", st)
	}
	c := p.Client()
	c.Subscribe("ui", w2.ID, nil)
	if hello := nextFrame(t, p); hello.WS != w2.ID || hello.DataType() != "hello" {
		t.Fatalf("snapshot after switching: %+v", hello)
	}
	deadline := time.Now().Add(3 * time.Second)
	for st := status(); len(st.Pages) != 1 || st.Pages[0].WS != w2.ID; st = status() {
		if time.Now().After(deadline) {
			t.Fatalf("after switching: %+v", st)
		}
		time.Sleep(10 * time.Millisecond)
	}
	// An event for the new workspace reaches it; the page replies as usual.
	if _, err := call("ui.notify", uibus.NotifyParams{Title: "n"}); err != nil {
		t.Fatal(err)
	}
	if ev := next(t, p); ev.Op != "notify" {
		t.Fatalf("%+v", ev)
	}
	c.Unsubscribe("ui")
	deadline = time.Now().Add(3 * time.Second)
	for st := status(); st.Connected; st = status() {
		if time.Now().After(deadline) {
			t.Fatalf("after unsubscribing: %+v", st)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Presence travels on the window socket and only counts while the ui
// subscription names the workspace the page is showing.
func TestPresenceComesOverTheWindowSocket(t *testing.T) {
	e := uibustest.New(t)
	var seen atomic.Int32
	e.Bus.OnPresent = func() { seen.Add(1) }
	p := e.Connect(e.WS, nil)
	c := p.Client()
	c.Send("ui", e.WS, map[string]any{"type": "present"})
	waitCount(t, &seen, 1)
	c.Send("ui", e.WS, map[string]any{"type": "other"})
	c.Send("ui", "w-not-mine", map[string]any{"type": "present"}) // written for a workspace the window left
	if f := nextFrame(t, p); f.Code != events.CodeStale {
		t.Fatalf("stale presence: %+v", f)
	}
	c.Unsubscribe("ui")
	c.Send("ui", e.WS, map[string]any{"type": "present"})
	if f := nextFrame(t, p); f.Code != events.CodeStale {
		t.Fatalf("presence without a subscription: %+v", f)
	}
	if seen.Load() != 1 {
		t.Fatalf("presence counted %d times", seen.Load())
	}
}

func waitCount(t *testing.T, n *atomic.Int32, want int32) {
	t.Helper()
	for deadline := time.Now().Add(3 * time.Second); n.Load() < want; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("count %d, want %d", n.Load(), want)
		}
	}
}

func nextFrame(t *testing.T, p *uibustest.Page) eventstest.Frame {
	t.Helper()
	select {
	case f := <-p.Frames:
		return f
	case <-time.After(3 * time.Second):
		t.Fatal("no frame")
	}
	return eventstest.Frame{}
}

// FT23-01: 「我先走了」 travels on the same ui subscription as presence, so a
// present the page sent before it can never land after it.
func TestPresenceAndLeavingArriveInPageOrder(t *testing.T) {
	e := uibustest.New(t)
	got := make(chan string, 8)
	e.Bus.OnPresent = func() { got <- "present" }
	e.Bus.OnLeave = func() { got <- "leave" }
	p := e.Connect(e.WS, nil)
	for _, m := range []string{`{"type":"present"}`, `{"type":"leave"}`, `{"type":"bogus"}`, `"a string"`, `{"type":"present"}`} {
		p.Send(m)
	}
	for _, want := range []string{"present", "leave", "present"} {
		select {
		case g := <-got:
			if g != want {
				t.Fatalf("got %s, want %s", g, want)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("no %s", want)
		}
	}
	select {
	case g := <-got:
		t.Fatalf("unexpected %s", g)
	case <-time.After(100 * time.Millisecond):
	}
}

// WF-08: Post is one-way: every page gets the notice, no receipt is waited for.
func TestPostReachesEveryPageWithoutAReceipt(t *testing.T) {
	e := uibustest.New(t)
	if e.Bus.Post(uibus.Event{Op: "review.replied", Run: "run-1", Note: "n1"}) {
		t.Fatal("no page: Post must say it was not taken")
	}
	p := e.Connect(e.WS, func(ev uibus.Event) (*uibus.Ack, bool) { return nil, false }) // never answers
	start := time.Now()
	if !e.Bus.Post(uibus.Event{Op: "review.replied", Run: "run-1", Repo: e.Root, Note: "n1", Line: 3}) {
		t.Fatal("Post was not taken")
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("Post waited %v", d)
	}
	if ev := next(t, p); ev.Type != "ui" || ev.Op != "review.replied" || ev.Run != "run-1" || ev.Note != "n1" || ev.Line != 3 || ev.ID == "" {
		t.Fatalf("notice %+v", ev)
	}
}

// FT64-02: $BROWSER in Argo terminals is `loomd ui url`; the page opens the
// link the way a ⌘/Ctrl+click on a terminal link does. Only http(s) with a
// host passes, unchanged, as one line.
func TestURLReachesThePageOnlyAsHTTP(t *testing.T) {
	e := uibustest.New(t)
	if _, err := call("ui.url", uibus.URLParams{URL: "https://example.com/a?b=1#c"}); control.ExitCode(err) != control.CodeDisconnected {
		t.Fatalf("no page: %v", err)
	}
	p := e.Connect(e.WS, nil)
	e.Terminals["term1"] = e.WS
	t.Setenv("LOOM_TERMINAL_ID", "term1")
	r, err := call("ui.url", uibus.URLParams{URL: "https://example.com/a?b=1#c"})
	if err != nil {
		t.Fatal(err)
	}
	if ev := next(t, p); ev.Op != "url" || ev.URL != "https://example.com/a?b=1#c" || ev.Terminal != "term1" {
		t.Fatalf("url event %+v", ev)
	}
	if r.Op != "url" {
		t.Fatalf("result %+v", r)
	}
	for _, bad := range []string{"", "javascript:alert(1)", "file:///etc/passwd", "https://", "https://a b", "http://x\n", "ftp://x/y", strings.Repeat("https://x/"+"a", 1) + strings.Repeat("a", 8200)} {
		if _, err := call("ui.url", uibus.URLParams{URL: bad}); control.ExitCode(err) != control.CodeUsage {
			t.Errorf("%q: %v", bad, err)
		}
	}
	select {
	case ev := <-p.Events:
		t.Fatalf("a refused URL reached the page: %+v", ev)
	case <-time.After(100 * time.Millisecond):
	}
}

// BG121-02: a link is opened once, by one page (the first rankLocked puts
// among those showing the caller's workspace: the newest without presence), and each caller gets at most URLLimit a minute.
func TestURLOnePageAndRateLimitPerCaller(t *testing.T) {
	e := uibustest.New(t)
	e.Terminals["term1"], e.Terminals["term2"] = e.WS, e.WS
	old := e.Connect(e.WS, nil)
	time.Sleep(10 * time.Millisecond)
	newest := e.Connect(e.WS, nil)
	t.Setenv("LOOM_TERMINAL_ID", "term1")
	for i := range uibus.URLLimit {
		if _, err := call("ui.url", uibus.URLParams{URL: "https://example.test/" + strconv.Itoa(i)}); err != nil {
			t.Fatalf("url %d: %v", i, err)
		}
		if ev := next(t, newest); ev.Op != "url" || ev.WS != e.WS {
			t.Fatalf("event %+v", ev)
		}
	}
	if _, err := call("ui.url", uibus.URLParams{URL: "https://example.test/over"}); err == nil || !strings.Contains(err.Error(), "太频繁") {
		t.Fatalf("rate limit: %v", err)
	}
	t.Setenv("LOOM_TERMINAL_ID", "term2") // another caller has its own budget
	if _, err := call("ui.url", uibus.URLParams{URL: "https://example.test/term2"}); err != nil {
		t.Fatal(err)
	}
	next(t, newest)
	for _, p := range []*uibustest.Page{old, newest} {
		select {
		case ev := <-p.Events:
			t.Fatalf("a link reached a second page: %+v", ev)
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func frame(t *testing.T, p *uibustest.Page) string {
	t.Helper()
	select {
	case f := <-p.Frames:
		return string(f.Data)
	case <-time.After(3 * time.Second):
		t.Fatal("no frame")
	}
	return ""
}

// FT16-01: every ui subscription gets the health snapshot right after hello, and
// Broadcast reaches every page without waiting for a receipt.
func TestSnapshotFirstThenBroadcast(t *testing.T) {
	e := uibustest.New(t)
	n := 0
	e.Bus.Snapshot = func() []byte { n++; return []byte(`{"type":"health","seq":` + strconv.Itoa(n) + `,"warnings":[]}`) }
	a := e.Connect(e.WS, nil)
	b := e.Connect(e.WS, nil)
	if got := frame(t, a); got != `{"type":"health","seq":1,"warnings":[]}` {
		t.Fatalf("first page snapshot %s", got)
	}
	if got := frame(t, b); got != `{"type":"health","seq":2,"warnings":[]}` {
		t.Fatalf("second page snapshot %s", got)
	}
	e.Bus.Broadcast([]byte(`{"type":"health","seq":3,"warnings":[{"component":"notify","message":"x"}]}`))
	for _, p := range []*uibustest.Page{a, b} {
		if got := frame(t, p); !strings.Contains(got, `"seq":3`) {
			t.Fatalf("broadcast %s", got)
		}
	}
}

// FT16-01 merge: the snapshot reads state files (unreadable runs, restart
// records); taking it must not hold the bus, or every other page's events
// wait behind one connecting page.
func TestSlowSnapshotDoesNotHoldOtherPages(t *testing.T) {
	e := uibustest.New(t)
	b := e.Connect(e.WS, nil)
	release := make(chan struct{})
	entered := make(chan struct{})
	e.Bus.Snapshot = func() []byte {
		close(entered)
		<-release
		return []byte(`{"type":"health","seq":0,"warnings":[]}`)
	}
	done := make(chan struct{})
	go func() { defer close(done); e.Connect(e.WS, nil) }()
	<-entered
	posted := make(chan bool, 1)
	go func() { posted <- e.Bus.Post(uibus.Event{Op: "review.replied", Run: "r", Note: "n"}) }()
	select {
	case ok := <-posted:
		if !ok {
			t.Fatal("Post was not taken")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Post waited for another page's snapshot")
	}
	if ev := next(t, b); ev.Op != "review.replied" {
		t.Fatalf("event %+v", ev)
	}
	close(release)
	<-done
}

func TestTerminalEdit(t *testing.T) {
	e := uibustest.New(t)
	e.Terminals["target"] = e.WS
	p := e.Connect(e.WS, nil)
	for _, action := range []string{"split", "focus", "set-title"} {
		res, err := call("ui.terminal."+action, uibus.TerminalEditParams{ID: "target", Direction: "down", Title: "窗口标题"})
		if err != nil || res.Op != "terminal."+action {
			t.Fatalf("%s: %+v %v", action, res, err)
		}
		ev := next(t, p)
		if ev.WS != e.WS || ev.TargetTerminal != "target" || ev.Direction != "down" || ev.Title != "窗口标题" {
			t.Fatalf("target event %+v", ev)
		}
	}
	for _, tc := range []struct {
		method string
		p      uibus.TerminalEditParams
	}{
		{"ui.terminal.focus", uibus.TerminalEditParams{}},
		{"ui.terminal.split", uibus.TerminalEditParams{ID: "target", Direction: "invalid"}},
		{"ui.terminal.set-title", uibus.TerminalEditParams{ID: "target", Title: strings.Repeat("x", 201)}},
	} {
		if _, err := call(tc.method, tc.p); control.ExitCode(err) != control.CodeUsage {
			t.Fatalf("invalid %+v: %v", tc, err)
		}
	}
	other := e.Twin("other")
	e.Terminals["caller"] = other
	t.Setenv("LOOM_TERMINAL_ID", "caller")
	if _, err := call("ui.terminal.focus", uibus.TerminalEditParams{ID: "target"}); control.ExitCode(err) != control.CodeUsage {
		t.Fatalf("cross workspace: %v", err)
	}
	select {
	case ev := <-p.Events:
		t.Fatalf("unexpected event %+v", ev)
	default:
	}
}

func TestTerminalEditUsesTerminalWSForPreferredWS(t *testing.T) {
	e := uibustest.New(t)
	ws2 := e.Twin("ws2")
	otherWS := e.Twin("ws3")
	p2 := e.Connect(ws2, nil)
	e.Bus.TerminalWS = nil
	var seenPreferred []string
	e.Bus.TerminalWSFor = func(id, preferredWS string) (string, error) {
		seenPreferred = append(seenPreferred, id+":"+preferredWS)
		switch id {
		case "caller-ws2":
			return ws2, nil
		case "caller-other":
			return otherWS, nil
		case "hc-shared":
			if preferredWS == ws2 {
				return ws2, nil
			}
			return e.WS, nil
		default:
			return "", &control.Error{Msg: "not found", Code: control.CodeFailed}
		}
	}

	t.Setenv("LOOM_TERMINAL_ID", "caller-ws2")
	for _, action := range []string{"focus", "set-title", "split"} {
		res, err := call("ui.terminal."+action, uibus.TerminalEditParams{ID: "hc-shared", Direction: "right", Title: "shared"})
		if err != nil || res.Op != "terminal."+action {
			t.Fatalf("%s(hc-shared) from ws2: %+v %v", action, res, err)
		}
		ev := next(t, p2)
		if ev.WS != ws2 || ev.TargetTerminal != "hc-shared" {
			t.Fatalf("%s event = %+v, want WS=%s TargetTerminal=hc-shared", action, ev, ws2)
		}
	}

	// Non-matching workspace caller still resolves hc-shared to e.WS and is rejected.
	t.Setenv("LOOM_TERMINAL_ID", "caller-other")
	if _, err := call("ui.terminal.focus", uibus.TerminalEditParams{ID: "hc-shared"}); control.ExitCode(err) != control.CodeUsage {
		t.Fatalf("cross workspace focus(hc-shared): %v", err)
	}
	wantCall := "hc-shared:" + ws2
	found := false
	for _, c := range seenPreferred {
		if c == wantCall {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("TerminalWSFor did not receive preferredWS=%s for hc-shared: %v", ws2, seenPreferred)
	}
}

func TestSplitTerminalPreservesTargetWorkspaceAndIsolation(t *testing.T) {
	e := uibustest.New(t)
	ws2 := e.Twin("ws2")
	wsDeep := e.Twin("ws-deep")
	wsOther := e.Twin("ws-other")
	p1 := e.Connect(e.WS, nil)
	p2 := e.Connect(ws2, nil)
	e.Bus.TerminalWS = nil
	e.Bus.TerminalWSFor = func(id, preferredWS string) (string, error) {
		switch id {
		case "t-ws1":
			return e.WS, nil
		case "t-ws2":
			return ws2, nil
		case "hc-shared":
			if preferredWS == ws2 {
				return ws2, nil
			}
			return e.WS, nil
		case "hc-deep":
			return wsDeep, nil
		case "hc-other":
			return wsOther, nil
		default:
			return "", &control.Error{Msg: "not found", Code: control.CodeFailed}
		}
	}

	ctx := context.Background()

	// Unbound / direct HTTP / approved external-Agent caller preserves ws2 for hc-shared.
	if _, err := e.Bus.SplitTerminal(ctx, control.Caller{}, ws2, "hc-shared", "right"); err != nil {
		t.Fatalf("SplitTerminal(unbound, ws2, hc-shared): %v", err)
	}
	if ev := next(t, p2); ev.Op != "terminal.split" || ev.WS != ws2 || ev.TargetTerminal != "hc-shared" || ev.Direction != "right" {
		t.Fatalf("unbound split event = %+v, want WS=%s TargetTerminal=hc-shared Direction=right", ev, ws2)
	}
	select {
	case ev := <-p1.Events:
		t.Fatalf("unbound split misrouted to ws1: %+v", ev)
	default:
	}

	// Plain user inside the shared external terminal itself targeting ws2 routes to ws2.
	if _, err := e.Bus.SplitTerminal(ctx, control.Caller{Terminal: "hc-shared"}, ws2, "hc-shared", "down"); err != nil {
		t.Fatalf("SplitTerminal(terminal=hc-shared, ws2, hc-shared): %v", err)
	}
	if ev := next(t, p2); ev.Op != "terminal.split" || ev.WS != ws2 || ev.TargetTerminal != "hc-shared" || ev.Direction != "down" {
		t.Fatalf("external caller split event = %+v, want WS=%s TargetTerminal=hc-shared Direction=down", ev, ws2)
	}

	// Cross-workspace caller (owned by ws1) targeting ws2 is rejected.
	if _, err := e.Bus.SplitTerminal(ctx, control.Caller{Terminal: "t-ws1"}, ws2, "hc-shared", "right"); control.ExitCode(err) != control.CodeUsage {
		t.Fatalf("ws1 terminal targeting ws2: err = %v, want CodeUsage", err)
	}
	// Wrong target workspace for hc-shared is rejected even for an unbound caller.
	if _, err := e.Bus.SplitTerminal(ctx, control.Caller{}, wsOther, "hc-shared", "right"); control.ExitCode(err) != control.CodeUsage {
		t.Fatalf("unbound split with non-matching wsOther: err = %v, want CodeUsage", err)
	}
	// Deeper-root terminal hc-deep is rejected when requested under ws2.
	if _, err := e.Bus.SplitTerminal(ctx, control.Caller{}, ws2, "hc-deep", "right"); control.ExitCode(err) != control.CodeUsage {
		t.Fatalf("unbound split of hc-deep under ws2: err = %v, want CodeUsage", err)
	}
	// External caller inside hc-shared cannot split a terminal owned by ws1 under ws2.
	if _, err := e.Bus.SplitTerminal(ctx, control.Caller{Terminal: "hc-shared"}, ws2, "t-ws1", "right"); control.ExitCode(err) != control.CodeUsage {
		t.Fatalf("hc-shared caller splitting t-ws1 under ws2: err = %v, want CodeUsage", err)
	}
	select {
	case ev := <-p1.Events:
		t.Fatalf("rejected splits leaked event to ws1: %+v", ev)
	case ev := <-p2.Events:
		t.Fatalf("rejected splits leaked event to ws2: %+v", ev)
	default:
	}
}

type fakeURLTabs struct {
	reuse     map[string]string // url → tab
	expected  []string
	adopt     chan string // what Expect's wait returns
	cancelled int
	// NavTarget answers navTab/navReason; navFresh records its `fresh`.
	navTab, navReason string
	navFresh          []bool
	navigated         []string // tab|url|claim
	navigateReasons   []string
	navigateErr       error
}

func (f *fakeURLTabs) NavTarget(c control.Request, ws string, fresh bool) (string, string) {
	f.navFresh = append(f.navFresh, fresh)
	return f.navTab, f.navReason
}

func (f *fakeURLTabs) NavigateURL(ctx context.Context, c control.Request, ws, tab, url, claim, reason string) (any, error) {
	f.navigated = append(f.navigated, tab+"|"+url+"|"+claim)
	f.navigateReasons = append(f.navigateReasons, reason)
	if f.navigateErr != nil {
		return nil, f.navigateErr
	}
	return map[string]any{"state": "loaded"}, nil
}

func (f *fakeURLTabs) Reuse(c control.Request, ws, url string) (string, bool) {
	tab, ok := f.reuse[url]
	return tab, ok
}

func (f *fakeURLTabs) Expect(c control.Request, ws, url string) (string, func(context.Context, time.Duration) string, func()) {
	f.expected = append(f.expected, c.Run+"|"+ws+"|"+url)
	return "ctoken-" + url, func(ctx context.Context, d time.Duration) string {
		select {
		case id := <-f.adopt:
			return id
		case <-time.After(d):
			return ""
		}
	}, func() { f.cancelled++ }
}

// `ui url` for a page the caller already has open sends nothing to the window
// (and spends none of the link budget); a link the window opens in Argo says
// which native tab shows it once the Mac adopted it.
func TestURLReusesAnOpenPageAndReportsTheNewTab(t *testing.T) {
	e := uibustest.New(t)
	tabs := &fakeURLTabs{reuse: map[string]string{"https://open.test/": "t7"}, adopt: make(chan string, 1)}
	e.Bus.Tabs = tabs
	e.Terminals["term1"] = e.WS
	t.Setenv("LOOM_TERMINAL_ID", "term1")
	p := e.Connect(e.WS, func(ev uibus.Event) (*uibus.Ack, bool) {
		return &uibus.Ack{ID: ev.ID, OK: true, Result: json.RawMessage(`{"opened":"argo"}`)}, true
	})
	for i := 0; i < uibus.URLLimit+2; i++ {
		r, err := call("ui.url", uibus.URLParams{URL: "https://open.test/"})
		if err != nil || !r.Reused || r.Tab != "t7" || r.Op != "url" {
			t.Fatalf("reuse %d: %+v %v", i, r, err)
		}
	}
	select {
	case ev := <-p.Events:
		t.Fatalf("a reused page was sent to the window: %+v", ev)
	case <-time.After(100 * time.Millisecond):
	}

	tabs.adopt <- "t9"
	r, err := call("ui.url", uibus.URLParams{URL: "https://new.test/x"})
	if err != nil {
		t.Fatal(err)
	}
	// The window gets the claim token to carry onto the native open.
	if ev := next(t, p); ev.URL != "https://new.test/x" || ev.Claim != "ctoken-https://new.test/x" {
		t.Fatalf("event %+v", ev)
	}
	if r.Tab != "t9" || r.Reused {
		t.Fatalf("result %+v", r)
	}
	if len(tabs.expected) != 1 || !strings.HasSuffix(tabs.expected[0], "|"+e.WS+"|https://new.test/x") {
		t.Fatalf("expected claims: %v", tabs.expected)
	}
}

// A link that was only offered (a toast with 打开) or went to the system
// browser never gets a native tab: no wait, claim withdrawn.
func TestURLDoesNotWaitForATabThatWillNotCome(t *testing.T) {
	e := uibustest.New(t)
	tabs := &fakeURLTabs{adopt: make(chan string, 1)}
	e.Bus.Tabs = tabs
	e.Connect(e.WS, func(ev uibus.Event) (*uibus.Ack, bool) {
		return &uibus.Ack{ID: ev.ID, OK: true, Result: json.RawMessage(`{"opened":"offer"}`)}, true
	})
	start := time.Now()
	r, err := call("ui.url", uibus.URLParams{URL: "https://offer.test/"})
	if err != nil {
		t.Fatal(err)
	}
	if r.Tab != "" || tabs.cancelled != 1 {
		t.Fatalf("result %+v cancelled=%d", r, tabs.cancelled)
	}
	if d := time.Since(start); d > uibus.URLTabWait {
		t.Fatalf("waited %v for a tab that cannot come", d)
	}
}

// An Agent with a page of its own gets the link there: the window is told which
// tab (reuse) and, when it opens the link in Argo, leaves the native tab out
// ({"reused":true}); the hub then moves that tab and reports why no tab opened.
func TestURLMovesTheCallersOwnPageInsteadOfOpeningATab(t *testing.T) {
	e := uibustest.New(t)
	tabs := &fakeURLTabs{adopt: make(chan string, 1), navTab: "t3", navReason: "current_page"}
	e.Bus.Tabs = tabs
	e.Terminals["term1"] = e.WS
	t.Setenv("LOOM_TERMINAL_ID", "term1")
	p := e.Connect(e.WS, func(ev uibus.Event) (*uibus.Ack, bool) {
		return &uibus.Ack{ID: ev.ID, OK: true, Result: json.RawMessage(`{"opened":"argo","reused":true}`)}, true
	})
	start := time.Now()
	r, err := call("ui.url", uibus.URLParams{URL: "https://move.test/a"})
	if err != nil {
		t.Fatal(err)
	}
	if ev := next(t, p); ev.Reuse != "t3" || ev.Claim != "ctoken-https://move.test/a" {
		t.Fatalf("event %+v", ev)
	}
	if r.Tab != "t3" || !r.Reused || r.Reason != "current_page" || string(r.Navigation) != `{"state":"loaded"}` {
		t.Fatalf("result %+v", r)
	}
	if len(tabs.navigated) != 1 || tabs.navigated[0] != "t3|https://move.test/a|ctoken-https://move.test/a" {
		t.Fatalf("navigated %v", tabs.navigated)
	}
	if tabs.cancelled != 1 {
		t.Fatalf("the claim for a native tab that will not come stays: cancelled=%d", tabs.cancelled)
	}
	if d := time.Since(start); d > uibus.URLTabWait {
		t.Fatalf("waited %v for a native tab", d)
	}
	// --new is passed on to the hub's choice.
	tabs.navTab, tabs.navReason = "t1", "tab_limit"
	r, err = call("ui.url", uibus.URLParams{URL: "https://move.test/b", New: true})
	if err != nil || r.Reason != "tab_limit" || r.Tab != "t1" {
		t.Fatalf("new at the limit: %+v %v", r, err)
	}
	if len(tabs.navFresh) != 2 || tabs.navFresh[0] || !tabs.navFresh[1] {
		t.Fatalf("fresh flags %v", tabs.navFresh)
	}
	if strings.Join(tabs.navigateReasons, ",") != "current_page,tab_limit" {
		t.Fatalf("navigation lost the server-selected reuse reasons: %v", tabs.navigateReasons)
	}
}

// Without a target the link opens a native tab as before; a window that does
// not answer {"reused":true} (an older page opens the tab itself), or opens the
// link elsewhere, never has its page moved.
func TestURLMovesNoPageUnlessTheWindowLeavesTheLinkToTheHub(t *testing.T) {
	for _, tc := range []struct {
		name, ack, tab, reason string
		wantTab                string
		cancelled              int
	}{
		{"no target", `{"opened":"argo"}`, "", "", "t9", 0},
		{"older page opens it itself", `{"opened":"argo"}`, "t3", "current_page", "t9", 0},
		{"system browser", `{"opened":"system","reused":true}`, "t3", "current_page", "", 1},
		{"offered", `{"opened":"offer"}`, "t3", "current_page", "", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := uibustest.New(t)
			tabs := &fakeURLTabs{adopt: make(chan string, 1), navTab: tc.tab, navReason: tc.reason}
			e.Bus.Tabs = tabs
			e.Terminals["term1"] = e.WS
			t.Setenv("LOOM_TERMINAL_ID", "term1")
			e.Connect(e.WS, func(ev uibus.Event) (*uibus.Ack, bool) {
				return &uibus.Ack{ID: ev.ID, OK: true, Result: json.RawMessage(tc.ack)}, true
			})
			tabs.adopt <- "t9"
			r, err := call("ui.url", uibus.URLParams{URL: "https://elsewhere.test/"})
			if err != nil {
				t.Fatal(err)
			}
			if r.Tab != tc.wantTab || r.Reused || len(tabs.navigated) != 0 || tabs.cancelled != tc.cancelled {
				t.Fatalf("result %+v navigated=%v cancelled=%d", r, tabs.navigated, tabs.cancelled)
			}
		})
	}
}

// A move that fails is an error of the link, not a silent success.
func TestURLReportsAFailedMoveOfTheCallersPage(t *testing.T) {
	e := uibustest.New(t)
	tabs := &fakeURLTabs{adopt: make(chan string, 1), navTab: "t3", navReason: "current_page", navigateErr: errors.New("页面加载超时")}
	e.Bus.Tabs = tabs
	e.Terminals["term1"] = e.WS
	t.Setenv("LOOM_TERMINAL_ID", "term1")
	e.Connect(e.WS, func(ev uibus.Event) (*uibus.Ack, bool) {
		return &uibus.Ack{ID: ev.ID, OK: true, Result: json.RawMessage(`{"opened":"argo","reused":true}`)}, true
	})
	if _, err := call("ui.url", uibus.URLParams{URL: "https://slow.test/"}); err == nil || !strings.Contains(err.Error(), "页面加载超时") {
		t.Fatalf("err %v", err)
	}
}
