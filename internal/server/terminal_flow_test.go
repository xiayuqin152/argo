package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// The page's terminal socket with flow control: the first text frame is the
// snapshot, acknowledgements keep a 3 MB flood flowing to the end, and a
// reattach with since= resumes without replay.
func TestTerminalIOFlowSnapshotAndResume(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	a, _ := e.repos()
	id := e.workspace(a)
	var term terminalView
	e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": id, "cwd": a, "command": []string{"/bin/sh"}, "cols": 100, "rows": 30}, &term)
	path := "/api/terminals/" + term.ID + "/io?"
	conn, _, err := e.dial(path+"flow=1", nil)
	if err != nil {
		t.Fatal(err)
	}
	conn.SetReadLimit(1 << 20)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	kind, first, err := conn.Read(ctx)
	if err != nil || kind != websocket.MessageText {
		t.Fatalf("first frame: %v %v", kind, err)
	}
	var snap struct {
		Type   string          `json:"type"`
		Modes  map[string]bool `json:"modes"`
		Cols   int             `json:"cols"`
		Rows   int             `json:"rows"`
		Offset int64           `json:"offset"`
		End    int64           `json:"end"`
		Prefix int             `json:"prefix"`
		Resume bool            `json:"resume"`
	}
	if json.Unmarshal(first, &snap); snap.Type != "snapshot" || snap.Cols != 100 || snap.Rows != 30 || !snap.Modes["25"] || snap.Modes["1049"] || snap.Resume || snap.Offset != 0 || snap.End < snap.Offset {
		t.Fatalf("snapshot %s", first)
	}
	conn.Write(ctx, websocket.MessageBinary, []byte("head -c 3000000 /dev/zero | tr '\\0' q; echo; echo FLOOD-$((40+2))\n"))
	var got int64
	var screen []byte
	for !bytes.Contains(screen, []byte("FLOOD-42")) {
		kind, data, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("after %d bytes: %v", got, err)
		}
		if kind == websocket.MessageText {
			if strings.Contains(string(data), `"gap"`) {
				t.Fatalf("gap for an acknowledging page: %s", data)
			}
			continue
		}
		got += int64(len(data))
		screen = append(screen, data...)
		if len(screen) > 1<<20 {
			screen = screen[len(screen)-4096:]
		}
		conn.Write(ctx, websocket.MessageText, []byte(`{"type":"ack","n":`+strconv.Itoa(len(data))+`}`))
	}
	if got < 3_000_000 {
		t.Fatalf("%d bytes", got)
	}
	time.Sleep(100 * time.Millisecond)
	conn.CloseNow()

	e.api(http.MethodPost, "/api/terminals/"+term.ID+"/input", map[string]any{"data": "echo after-$((1+2))\n"}, nil)
	conn, _, err = e.dial(path+"flow=1&since="+strconv.FormatInt(got, 10), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	out, control := readScreen(t, conn, "after-3")
	if len(control) == 0 || control[0]["type"] != "snapshot" || control[0]["resume"] != true || strings.Contains(out, "FLOOD-42") {
		t.Fatalf("resume: %v %q", control, out)
	}
	if _, resp, err := e.dial(path+"since=-1", nil); err == nil || resp == nil || resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad since: %v %v", err, resp)
	}
}

// A terminal that no longer exists answers the upgrade and closes with 4004,
// which the page takes as "gone" (no reconnect cycle); other failures stay HTTP.
func TestTerminalIOGoneClosesWith4004(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	conn, _, err := e.dial("/api/terminals/nope-"+strconv.Itoa(int(time.Now().UnixNano()%1000))+"/io?flow=1", nil)
	if err != nil {
		t.Fatalf("upgrade refused: %v", err)
	}
	defer conn.CloseNow()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, _, err = conn.Read(ctx)
	if got := websocket.CloseStatus(err); got != 4004 {
		t.Fatalf("close status %d (%v), want 4004", got, err)
	}
}

// A terminal closed while a page is attached ends that page's socket with 4004
// too, not with a retryable 1001 (audit #10).
func TestTerminalIOClosedWhileAttachedCloses4004(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	a, _ := e.repos()
	id := e.workspace(a)
	var term terminalView
	e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": id, "cwd": a, "command": []string{"/bin/sh"}}, &term)
	conn, _, err := e.dial("/api/terminals/"+term.ID+"/io?flow=1", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	e.api(http.MethodDelete, "/api/terminals/"+term.ID, nil, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for {
		if _, _, err := conn.Read(ctx); err != nil {
			if got := websocket.CloseStatus(err); got != 4004 {
				t.Fatalf("close status %d (%v), want 4004", got, err)
			}
			return
		}
	}
}
