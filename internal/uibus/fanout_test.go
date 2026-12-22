package uibus_test

import (
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/uibus"
	"loom/internal/uibus/uibustest"
)

// got reports which pages received an event, after a short wait.
func got(pages ...*uibustest.Page) []bool {
	time.Sleep(300 * time.Millisecond)
	out := make([]bool, len(pages))
	for i, p := range pages {
		select {
		case <-p.Events:
			out[i] = true
		default:
		}
	}
	return out
}

// Both calls follow the same workspace switch. The second is still waiting
// when the window actually disconnects.
func TestAckAfterWorkspaceSwitch(t *testing.T) {
	e := uibustest.New(t)
	p := e.Connect(elsewhere(t, e), func(uibus.Event) (*uibus.Ack, bool) { return nil, false })
	open := func() (uibus.Event, <-chan error) {
		done := make(chan error, 1)
		go func() {
			_, err := call("ui.open", uibus.OpenParams{Path: filepath.Join(e.Root, "a.go")})
			done <- err
		}()
		return next(t, p), done
	}
	first, acked := open()
	second, lost := open()
	sub := p.Client().Subscribe("ui", first.WS, nil)
	if hello := nextFrame(t, p); hello.Sub != sub || hello.WS != e.WS || hello.DataType() != "hello" {
		t.Fatalf("switch: %+v", hello)
	}
	code := e.PostAck(uibus.Ack{ID: first.ID, OK: true})
	if err := <-acked; code != http.StatusOK || err != nil {
		t.Fatalf("ack after switch: HTTP %d, call: %v", code, err)
	}
	p.Client().Conn.CloseNow()
	if err := <-lost; err == nil || !strings.Contains(err.Error(), "断开") {
		t.Fatalf("disconnect after switch: %v", err)
	}
	if code := e.PostAck(uibus.Ack{ID: second.ID, OK: true}); code != http.StatusNotFound {
		t.Fatalf("late ack: HTTP %d", code)
	}
}

// BG3-02: one call runs on one page. Two pages (a Mac window and a browser
// tab) used to both run `ui terminal.new` and `ui notify`: two terminals,
// two notifications. Both when the pages show the target workspace and when
// none does (the event then also carries a switch).
func TestOneCallRunsOnOnePage(t *testing.T) {
	e := uibustest.New(t)
	other := elsewhere(t, e)
	calls := []struct {
		method string
		params any
	}{
		{"ui.terminal.new", uibus.TerminalParams{Cwd: e.Root}},
		{"ui.notify", uibus.NotifyParams{Title: "完成"}},
	}
	for _, ws := range []string{e.WS, other} {
		p1, p2 := e.Connect(ws, nil), e.Connect(ws, nil)
		for _, c := range calls {
			if _, err := call(c.method, c.params); err != nil {
				t.Fatalf("%s on %s: %v", c.method, ws, err)
			}
			if r := got(p1, p2); r[0] == r[1] {
				t.Fatalf("%s with pages on %s: received %v, want exactly one", c.method, ws, r)
			}
		}
		p1.Close()
		p2.Close()
	}
}

// The page that gets it is the one the user used last (presence reports),
// else the newest connection (a reload replaces the old page). 「我先走了」
// (FT23-01) clears a page's presence until its next report.
func TestEventGoesToTheLastUsedPage(t *testing.T) {
	e := uibustest.New(t)
	file := filepath.Join(e.Root, "a.go")
	old, fresh := e.Connect(e.WS, nil), e.Connect(e.WS, nil)
	for _, step := range []struct {
		present, leave *uibustest.Page
		want           *uibustest.Page
	}{{nil, nil, fresh}, {old, nil, old}, {fresh, nil, fresh}, {nil, fresh, old}} {
		if step.present != nil {
			step.present.Present()
		}
		if step.leave != nil {
			step.leave.Leave()
		}
		if _, err := call("ui.open", uibus.OpenParams{Path: file}); err != nil {
			t.Fatal(err)
		}
		next(t, step.want)
		other := old
		if step.want == old {
			other = fresh
		}
		quiet(t, other)
	}
}

// A page that drops before its receipt fails the call at once rather than
// after the ack timeout, leaves nothing pending, and the retry reaches the
// remaining page.
func TestPageGoneBeforeReceipt(t *testing.T) {
	e := uibustest.New(t)
	e.Bus.Timeout = 5 * time.Second
	stay := e.Connect(e.WS, nil)
	lost := make(chan string, 1)
	gone := e.Connect(e.WS, func(ev uibus.Event) (*uibus.Ack, bool) { lost <- ev.ID; return nil, false })
	gone.Present()
	go func() { <-time.After(200 * time.Millisecond); gone.Close() }()
	t0 := time.Now()
	_, err := call("ui.terminal.new", uibus.TerminalParams{Cwd: e.Root})
	if err == nil || !strings.Contains(err.Error(), "断开") || time.Since(t0) > 3*time.Second {
		t.Fatalf("dropped page: %v after %v", err, time.Since(t0))
	}
	select {
	case id := <-lost:
		if e.PostAck(uibus.Ack{ID: id, OK: true}) != 404 {
			t.Fatalf("receipt of the dropped event %s still pending", id)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the present page never got the event")
	}
	if _, err := call("ui.terminal.new", uibus.TerminalParams{Cwd: e.Root}); err != nil {
		t.Fatal(err)
	}
	next(t, stay)
}

// The merge with WF-08 keeps both rules: a one-way Post notice (it only marks
// a pane head) still reaches every page, while events run on one.
func TestPostStillReachesEveryPage(t *testing.T) {
	e := uibustest.New(t)
	p1, p2 := e.Connect(e.WS, nil), e.Connect(elsewhere(t, e), nil)
	if !e.Bus.Post(uibus.Event{Op: "review.replied", Run: "run-1", Note: "n1"}) {
		t.Fatal("Post was not taken")
	}
	if r := got(p1, p2); !r[0] || !r[1] {
		t.Fatalf("Post reached %v, want both pages", r)
	}
}
