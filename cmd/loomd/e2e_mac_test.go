package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// TestE2EMacAndChannels runs serve with a fake Mac host: loomd mac goes
// through the control socket and the host WebSocket, loomd channel opens a
// private socket and announces it to the host.
func TestE2EMacAndChannels(t *testing.T) {
	t.Parallel()
	e := newE2E(t)
	e.startDaemon()
	tok, err := e.loomd("token")
	if err != nil {
		t.Fatal(err)
	}
	e.token = strings.TrimSpace(tok)
	exitCode := func(err error) int {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return ee.ExitCode()
		}
		return 0
	}
	if out, err := e.loomd("mac", "status"); exitCode(err) != 3 {
		t.Fatalf("no host: %v %s", err, out)
	}
	origin := fmt.Sprintf("http://127.0.0.1:%d", e.port())
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, fmt.Sprintf("ws://127.0.0.1:%d/api/mac/host", e.port()), &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer " + e.token}, "Origin": {origin}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	ops := make(chan string, 16)
	go func() {
		for {
			_, b, err := conn.Read(context.Background())
			if err != nil {
				return
			}
			var r struct {
				Type string          `json:"type"`
				ID   int64           `json:"id"`
				Op   string          `json:"op"`
				Args json.RawMessage `json:"args"`
			}
			json.Unmarshal(b, &r)
			if r.Type != "" {
				continue
			}
			ops <- r.Op + " " + string(r.Args)
			out, _ := json.Marshal(map[string]any{"id": r.ID, "result": map[string]any{"on": true}, "effect": "L0"})
			conn.Write(context.Background(), websocket.MessageText, out)
		}
	}()
	out, err := e.loomd("mac", "status", "--json")
	if err != nil || !strings.Contains(out, `"on":true`) || !strings.Contains(out, `"effect":"L0"`) {
		t.Fatalf("status: %v %s", err, out)
	}
	if op := <-ops; op != "status {}" {
		t.Fatalf("host got %q", op)
	}
	if out, err := e.loomd("channel", "open", "--from-mac", "127.0.0.1:3000"); err != nil {
		t.Fatalf("channel open: %v %s", err, out)
	}
	if op := <-ops; !strings.HasPrefix(op, `channel.open {"kind":"from-mac","name":"mac-3000"`) {
		t.Fatalf("host got %q", op)
	}
	sock := e.channelSocket("mac-3000")
	if st, err := os.Stat(sock); err != nil || st.Mode().Perm() != 0600 {
		t.Fatalf("socket %v %v", st, err)
	}
	if out, _ := e.loomd("channel", "list"); !strings.Contains(out, "mac-3000") {
		t.Fatalf("list %s", out)
	}
	if out, err := e.loomd("channel", "close", "mac-3000"); err != nil {
		t.Fatalf("close: %v %s", err, out)
	}
	if _, err := os.Stat(sock); !os.IsNotExist(err) {
		t.Fatalf("socket after close: %v", err)
	}
}
