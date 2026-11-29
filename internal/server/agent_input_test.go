package server

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/ptyd"
)

// Plain HTTP data is the terminal keyboard/DA fallback. An older daemon that
// accepts raw input must keep working even though it has no launch guard.
func TestTerminalKeyboardHTTPUsesRawInput(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "p.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	requests := make(chan ptyd.Request, 2)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			func() {
				defer conn.Close()
				conn.SetDeadline(time.Now().Add(3 * time.Second))
				if _, _, err := ptyd.ReadFrame(conn); err != nil {
					return
				}
				ptyd.WriteJSON(conn, ptyd.Response{OK: true, Version: ptyd.Version})
				_, data, err := ptyd.ReadFrame(conn)
				if err != nil {
					return
				}
				var request ptyd.Request
				if json.Unmarshal(data, &request) != nil {
					return
				}
				requests <- request
				if request.Op != "input" {
					ptyd.WriteJSON(conn, ptyd.Response{Error: "old daemon only accepts raw input"})
					return
				}
				ptyd.WriteJSON(conn, ptyd.Response{OK: true})
			}()
		}
	}()
	t.Cleanup(func() { listener.Close(); <-done })
	s := &Server{PTY: &ptyd.Client{Socket: socket}}
	for _, user := range []bool{true, false} {
		body, _ := json.Marshal(map[string]any{"data": "keyboard-or-DA", "user": user})
		r := httptest.NewRequest(http.MethodPost, "/api/terminals/t1/input", strings.NewReader(string(body)))
		r.SetPathValue("id", "t1")
		w := httptest.NewRecorder()
		s.inputTerminal(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("raw input user=%v: %d %s", user, w.Code, w.Body)
		}
		request := <-requests
		if request.Op != "input" || request.ID != "t1" || string(request.Data) != "keyboard-or-DA" || request.User == nil || *request.User != user {
			t.Fatalf("raw input changed: op=%s id=%s data=%q user=%v", request.Op, request.ID, request.Data, request.User)
		}
	}
}
