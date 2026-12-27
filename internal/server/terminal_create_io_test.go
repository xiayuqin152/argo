package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/coder/websocket"
)

// N8: one upgrade creates the terminal and is its io socket. The page's
// parameters are POST's (sourceTerminal still names the directory the shell
// is in now); the created frame comes first, then the ordinary stream.
func TestCreateTerminalIOCreatesAndAttaches(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	a, _ := e.repos()
	id := e.workspace(a)
	var source terminalView
	e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": id, "cwd": a}, &source)
	e.api(http.MethodPost, "/api/terminals/"+source.ID+"/input", map[string]any{"data": "cd src\n"}, nil)
	waitCwdNow(t, e, source.ID, filepath.Join(a, "src"))

	conn, created := createIO(t, e, url.Values{"ws": {id}, "cwd": {a}, "sourceTerminal": {source.ID}, "context": {"root:" + a}, "cols": {"100"}, "rows": {"30"}, "display": {viewerDisplayJSON}})
	defer conn.CloseNow()
	if created.CWD != filepath.Join(a, "src") || created.Context != "root:"+a || !created.Alive {
		t.Fatalf("created: %+v", created)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	conn.Write(ctx, websocket.MessageText, []byte(`{"type":"created"}`))
	kind, first, err := conn.Read(ctx)
	if err != nil || kind != websocket.MessageText || !strings.Contains(string(first), `"type":"snapshot"`) || !strings.Contains(string(first), `"cols":100`) {
		t.Fatalf("after created: %v %s %v", kind, first, err)
	}
	conn.Write(ctx, websocket.MessageBinary, []byte("echo made-$((40+2))\n"))
	readIOUntil(t, ctx, conn, "made-42")
	conn.Close(websocket.StatusNormalClosure, "")
	// Acknowledged: the terminal outlives its first socket like any other.
	time.Sleep(200 * time.Millisecond)
	var got terminalView
	e.api(http.MethodGet, "/api/terminals/"+created.ID, nil, &got)
	if !got.Alive {
		t.Fatalf("acknowledged terminal ended with its socket: %+v", got)
	}
}

// A refusal is the POST answer: the same status (as close code 4000+status)
// and the same error body (text, detail, code), whole in an error frame, and
// as much of the text as fits in the close reason.
func TestCreateTerminalIORefusesWithThePostText(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	a, _ := e.repos()
	id := e.workspace(a)
	for _, c := range []struct {
		name string
		q    url.Values
	}{
		{"unknown workspace", url.Values{"ws": {"wnope"}, "cwd": {a}}},
		{"cwd outside", url.Values{"ws": {id}, "cwd": {e.home}}},
		{"cwd a file", url.Values{"ws": {id}, "cwd": {filepath.Join(a, "README.md")}}},
		{"context control", url.Values{"ws": {id}, "cwd": {a}, "context": {"x\x1b[31m"}}},
		{"cols not a number", url.Values{"ws": {id}, "cwd": {a}, "cols": {"wide"}}},
		{"display missing colors", url.Values{"ws": {id}, "cwd": {a}, "display": {`{"fg":"#ffff00"}`}}},
	} {
		t.Run(c.name, func(t *testing.T) {
			status, want := http.StatusBadRequest, map[string]any{"error": "请求无效：cols 无效"} // JSON cannot carry it; the text is the query's own
			if c.q.Has("display") {
				want["error"] = "请求无效：display 无效"
			} else if c.q.Get("cols") == "" {
				w := e.do(http.MethodPost, "/api/terminals", map[string]any{"ws": c.q.Get("ws"), "cwd": c.q.Get("cwd"), "context": c.q.Get("context")}, bearer)
				status, want = w.Code, nil
				if json.Unmarshal(w.Body.Bytes(), &want) != nil || status == http.StatusOK || want["error"] == "" {
					t.Fatalf("POST: %d %s", w.Code, w.Body)
				}
			}
			before := terminalCount(t, e, id)
			conn, _, err := e.dial("/api/terminals/new/io?flow=1&"+c.q.Encode(), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.CloseNow()
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_, frame, err := conn.Read(ctx)
			var got map[string]any
			if err != nil || json.Unmarshal(frame, &got) != nil || got["type"] != "error" || got["status"] != float64(status) {
				t.Fatalf("error frame %s %v, want status %d", frame, err, status)
			}
			delete(got, "type")
			delete(got, "status")
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("error frame body %v, POST body %v", got, want)
			}
			_, _, err = conn.Read(ctx)
			var ce websocket.CloseError
			if text, _ := want["error"].(string); !errors.As(err, &ce) || int(ce.Code) != 4000+status || ce.Reason == "" || !strings.HasPrefix(text, ce.Reason) {
				t.Fatalf("close %v, want %d %q", err, 4000+status, text)
			}
			if n := terminalCount(t, e, id); n != before {
				t.Fatalf("a refused create left a terminal: %d → %d", before, n)
			}
		})
	}
}

// The terminal is the page's only once the page has said it got the created
// frame. A socket that ends before that (the page went away while the PTY was
// starting, the frame never read) takes the terminal with it.
func TestCreateTerminalIOWithoutAckLeavesNoTerminal(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	a, _ := e.repos()
	id := e.workspace(a)
	conn, created := createIO(t, e, url.Values{"ws": {id}, "cwd": {a}})
	conn.CloseNow()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		w := e.do(http.MethodGet, "/api/terminals/"+created.ID, nil, bearer)
		if w.Code == http.StatusNotFound && terminalCount(t, e, id) == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("terminal %s left after its unacknowledged socket closed: %d %s", created.ID, w.Code, w.Body)
		}
	}
}

func TestCloseReasonCutsAtARune(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"short", "short"},
		{strings.Repeat("a", 123), strings.Repeat("a", 123)},
		{strings.Repeat("a", 124), strings.Repeat("a", 123)},
		{"a" + strings.Repeat("终", 41), "a" + strings.Repeat("终", 40)}, // 124 bytes: the last rune would be split
		{strings.Repeat("终", 41), strings.Repeat("终", 41)},             // exactly 123
	} {
		got := closeReason(c.in)
		if got != c.want || !utf8.ValidString(got) || len(got) > 123 {
			t.Errorf("closeReason(%d bytes) = %d bytes %q", len(c.in), len(got), got)
		}
	}
}

// createIO opens the create socket and reads its created frame.
func createIO(t *testing.T, e *env, q url.Values) (*websocket.Conn, terminalView) {
	t.Helper()
	conn, _, err := e.dial("/api/terminals/new/io?flow=1&"+q.Encode(), nil)
	if err != nil {
		t.Fatal(err)
	}
	conn.SetReadLimit(1 << 20)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	kind, data, err := conn.Read(ctx)
	var msg struct {
		Type     string
		Terminal terminalView
	}
	if err != nil || kind != websocket.MessageText || json.Unmarshal(data, &msg) != nil || msg.Type != "created" || msg.Terminal.ID == "" {
		conn.CloseNow()
		t.Fatalf("created frame: %v %s %v", kind, data, err)
	}
	return conn, msg.Terminal
}

func readIOUntil(t *testing.T, ctx context.Context, conn *websocket.Conn, want string) {
	t.Helper()
	var screen []byte
	for !bytes.Contains(screen, []byte(want)) {
		kind, data, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("waiting for %q: %v (%q)", want, err, screen)
		}
		if kind == websocket.MessageBinary {
			screen = append(screen, data...)
			conn.Write(ctx, websocket.MessageText, []byte(`{"type":"ack","n":`+strconv.Itoa(len(data))+`}`))
		}
	}
}

func waitCwdNow(t *testing.T, e *env, id, want string) {
	t.Helper()
	var got terminalView
	for deadline := time.Now().Add(10 * time.Second); got.CwdNow != want; time.Sleep(20 * time.Millisecond) {
		e.api(http.MethodGet, "/api/terminals/"+id, nil, &got)
		if time.Now().After(deadline) {
			t.Fatalf("cwdNow: %+v", got)
		}
	}
}

func terminalCount(t *testing.T, e *env, ws string) int {
	t.Helper()
	var list []terminalView
	e.api(http.MethodGet, "/api/terminals?ws="+url.QueryEscape(ws), nil, &list)
	return len(list)
}
