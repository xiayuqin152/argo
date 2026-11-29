// Package uibustest runs a ui bus behind the real auth guard and control
// socket, in a private temporary state directory, with fake Loom pages.
package uibustest

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"loom/internal/workspace/workspacetest"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
	"loom/internal/auth"
	"loom/internal/control"
	"loom/internal/events"
	"loom/internal/events/eventstest"
	"loom/internal/testisolate"
	"loom/internal/uibus"
	"loom/internal/workspace"
)

const Token = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

type Env struct {
	T     *testing.T
	Base  string
	Root  string // the workspace's root: a git repository with a.go committed
	Out   string // a directory outside every root
	WS    string // workspace id
	Bus   *uibus.Bus
	Srv   *httptest.Server
	Host  string
	Store *workspace.Store
	// Terminals maps a caller terminal id to its workspace (Bus.TerminalWS);
	// an unknown id is an error, as for a terminal ptyd no longer has.
	Terminals map[string]string
	presence  chan struct{}
	left      chan struct{}
}

// New isolates HOME and XDG_* in a short /tmp directory, makes a workspace
// with one git root, serves the bus routes behind auth and listens on the
// control socket.
func New(t *testing.T) *Env {
	t.Helper()
	base, err := os.MkdirTemp("/tmp", "loom-ui-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(base) })
	for _, d := range []string{"home", "state", "config", "cache", "out", "root"} {
		if err := os.MkdirAll(filepath.Join(base, d), 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", filepath.Join(base, "home"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "config"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(base, "cache"))
	t.Setenv("LOOM_RUN_ID", "")
	t.Setenv("LOOM_TERMINAL_ID", "")
	root := filepath.Join(base, "root")
	git := func(args ...string) {
		cmd := exec.Command("git", append([]string{"-C", root, "-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false"}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	git("init", "-q")
	if err := os.WriteFile(filepath.Join(root, "a.go"), []byte("package a\n"), 0600); err != nil {
		t.Fatal(err)
	}
	git("add", "a.go")
	git("commit", "-qm", "init")
	if err := os.WriteFile(filepath.Join(base, "out", "secret.txt"), []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	store := workspace.OpenAt(filepath.Join(base, "config", "loom", "workspaces.json"))
	r, err := workspace.MakeRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	w, err := workspacetest.Create(store, "t", []workspace.Root{r})
	if err != nil {
		t.Fatal(err)
	}
	bus := uibus.New(store)
	bus.Timeout = 2 * time.Second
	mux := http.NewServeMux()
	bus.Register(mux)
	feeds := events.New()
	bus.Feed(feeds)
	feeds.Register(mux)
	t.Cleanup(feeds.Close)
	listener, _ := testisolate.Listener(t, nil)
	srv := &httptest.Server{Listener: listener, Config: &http.Server{Handler: auth.New(Token, auth.MemorySessions(Token)).Wrap(mux)}}
	srv.Start()
	t.Cleanup(srv.Close)
	ctl := control.NewServer()
	bus.RegisterControl(ctl)
	sock, err := control.SocketPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := ctl.Listen(sock); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ctl.Close() })
	e := &Env{T: t, Base: base, Root: root, Out: filepath.Join(base, "out"), WS: w.ID, Bus: bus, Srv: srv, Host: strings.TrimPrefix(srv.URL, "http://"), Store: store, Terminals: map[string]string{}, presence: make(chan struct{}, 16), left: make(chan struct{}, 16)}
	bus.OnPresent = func() { e.presence <- struct{}{} }
	bus.OnLeave = func() { e.left <- struct{}{} }
	bus.TerminalWS = func(id string) (string, error) {
		ws, ok := e.Terminals[id]
		if !ok {
			return "", fmt.Errorf("没有终端 %s", id)
		}
		return ws, nil
	}
	return e
}

// Twin adds another workspace of the same project: the same roots.
func (e *Env) Twin(name string) string {
	e.T.Helper()
	w, err := e.Store.Get(e.WS)
	if err != nil {
		e.T.Fatal(err)
	}
	tw, err := e.Store.Create(name, w.ProjectID)
	if err != nil {
		e.T.Fatal(err)
	}
	return tw.ID
}

// BindRun writes the manifest of an agent run started in workspace ws.
func (e *Env) BindRun(run, ws string) {
	e.T.Helper()
	if err := store.Create(model.Manifest{Version: 1, ID: run, WorkspaceID: ws}); err != nil {
		e.T.Fatal(err)
	}
}

// Page is a fake Loom window with its "ui" feed subscribed.
type Page struct {
	env    *Env
	ws     string
	client *eventstest.Client
	Events chan uibus.Event
	// Frames carries everything else the window socket delivers to the ui
	// feed: a new hello after a re-subscribe, error frames.
	Frames chan eventstest.Frame
	// Reply decides the receipt for an event; nil acks ok. Returning
	// (nil, false) sends no receipt.
	Reply func(uibus.Event) (*uibus.Ack, bool)
}

// Connect opens a window socket, subscribes its ui feed to workspace ws and
// waits for the hello.
func (e *Env) Connect(ws string, reply func(uibus.Event) (*uibus.Ack, bool)) *Page {
	e.T.Helper()
	c := eventstest.Dial(e.T, e.Host, eventstest.Header(e.Host, Token), nil)
	c.Subscribe("ui", ws, nil)
	if hello := c.Next(5 * time.Second); hello.Src != "ui" || hello.WS != ws || hello.DataType() != "hello" {
		e.T.Fatalf("hello: %+v %s", hello, hello.Data)
	}
	p := &Page{env: e, ws: ws, client: c, Events: make(chan uibus.Event, 64), Frames: make(chan eventstest.Frame, 64), Reply: reply}
	go p.loop()
	return p
}

// Client is the page's window socket, for tests that subscribe, switch or
// send on it directly.
func (p *Page) Client() *eventstest.Client { return p.client }

func (p *Page) loop() {
	for {
		f, err := p.client.TryNext(time.Hour)
		if err != nil {
			return
		}
		var ev uibus.Event
		if f.Src != "ui" || json.Unmarshal(f.Data, &ev) != nil || ev.Type != "ui" {
			select {
			case p.Frames <- f:
			default:
			}
			continue
		}
		p.Events <- ev
		a := &uibus.Ack{ID: ev.ID, OK: true}
		send := true
		if p.Reply != nil {
			a, send = p.Reply(ev)
		}
		if send {
			p.env.PostAck(a)
		}
	}
}

// Present sends the page's presence report and waits until the bus took it.
func (p *Page) Present() {
	p.env.T.Helper()
	p.Send(`{"type":"present"}`)
	select {
	case <-p.env.presence:
	case <-time.After(3 * time.Second):
		p.env.T.Fatal("presence report not taken")
	}
}

// Leave sends 「我先走了」 and waits until the bus took it.
func (p *Page) Leave() {
	p.env.T.Helper()
	p.Send(`{"type":"leave"}`)
	select {
	case <-p.env.left:
	case <-time.After(3 * time.Second):
		p.env.T.Fatal("leave not taken")
	}
}

// Send writes one page → ui message on the page's subscription, as the
// page's presence reporter does; data is the message's JSON.
func (p *Page) Send(data string) {
	p.env.T.Helper()
	p.client.Send("ui", p.ws, json.RawMessage(data))
}

// Close disconnects the page and waits until the bus has dropped it.
func (p *Page) Close() {
	p.client.Conn.Close(1000, "")
	for range 100 {
		var st uibus.Status
		if control.Call(context.Background(), "ui.status", nil, &st) == nil && !st.Connected {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// PostAck posts a receipt and returns the HTTP status.
func (e *Env) PostAck(a any) int {
	b, _ := json.Marshal(a)
	req, _ := http.NewRequest(http.MethodPost, e.Srv.URL+"/api/ui/ack", bytes.NewReader(b))
	req.Header.Set("Authorization", "Bearer "+Token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0
	}
	resp.Body.Close()
	return resp.StatusCode
}
