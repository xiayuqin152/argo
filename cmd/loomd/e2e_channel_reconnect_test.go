package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"loom/internal/channel"
)

// A real isolated loomd, with a fake Mac: an offline close must disappear
// from the reconnect snapshot, while other channels survive a daemon restart.
func TestE2EChannelSnapshotAfterOfflineCloseAndRestart(t *testing.T) {
	t.Parallel()
	e := newE2E(t) // gateway.listen=127.0.0.1:0
	e.startDaemon()
	token, err := e.loomd("token")
	if err != nil {
		t.Fatal(err)
	}
	e.token = strings.TrimSpace(token)
	dial := func(path string) *websocket.Conn {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		origin := fmt.Sprintf("http://127.0.0.1:%d", e.port())
		conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(origin, "http")+path, &websocket.DialOptions{
			HTTPClient: client,
			HTTPHeader: http.Header{"Authorization": {"Bearer " + e.token}, "Origin": {origin}},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.CloseNow() })
		return conn
	}
	read := func(conn *websocket.Conn, out any) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, b, err := conn.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(b, out); err != nil {
			t.Fatalf("decode %s: %v", b, err)
		}
	}
	connect := func() (*websocket.Conn, []channel.Info) {
		t.Helper()
		conn := dial("/api/mac/host")
		var snapshot struct {
			Type     string         `json:"type"`
			Channels []channel.Info `json:"channels"`
		}
		read(conn, &snapshot)
		if snapshot.Type != "channels" || snapshot.Channels == nil {
			t.Fatalf("missing authoritative snapshot: %+v", snapshot)
		}
		return conn, snapshot.Channels
	}
	host, initial := connect()
	if len(initial) != 0 {
		t.Fatalf("initial channels: %+v", initial)
	}
	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		for {
			_, b, err := host.Read(context.Background())
			if err != nil {
				return
			}
			var req struct{ ID int64 }
			if err := json.Unmarshal(b, &req); err != nil {
				t.Error(err)
				return
			}
			reply, err := json.Marshal(map[string]any{"id": req.ID, "result": map[string]any{}, "effect": "L0"})
			if err != nil {
				t.Error(err)
				return
			}
			if err := host.Write(context.Background(), websocket.MessageText, reply); err != nil {
				return
			}
		}
	}()
	port := freePort(t)
	for _, name := range []string{"closed", "kept"} {
		channelPort := port
		if name == "closed" {
			channelPort = freePort(t)
		}
		if out, err := e.loomd("channel", "open", "--name", name, "--to-mac", fmt.Sprint(channelPort)); err != nil {
			t.Fatalf("open %s: %v %s", name, err, out)
		}
	}
	host.CloseNow()
	<-readerDone
	// Observe the server's disconnect, rather than racing its host cleanup.
	events := dial("/api/mac/events")
	for {
		var event struct {
			Type      string `json:"type"`
			Connected bool   `json:"connected"`
		}
		read(events, &event)
		if event.Type == "host" && !event.Connected {
			break
		}
	}
	events.CloseNow()
	if out, err := e.loomd("channel", "close", "closed"); err != nil {
		t.Fatalf("offline close: %v %s", err, out)
	}
	state, err := os.ReadFile(filepath.Join(e.base, "state", "loom", "channels", "channels.json"))
	if err != nil {
		t.Fatal(err)
	}
	var saved []channel.Info // the bare list every build reads (BG53-01)
	err = json.Unmarshal(state, &saved)
	if err != nil || len(saved) != 1 || saved[0].Name != "kept" {
		t.Fatalf("offline close did not persist: %s (%v)", state, err)
	}
	for _, restart := range []bool{false, true} {
		if restart {
			if out, err := e.loomd("stop"); err != nil {
				t.Fatalf("stop: %v %s", err, out)
			}
			e.startDaemon()
		}
		conn, current := connect()
		if len(current) != 1 || current[0].Name != "kept" || current[0].Kind != channel.ToMac || current[0].Port != port {
			t.Fatalf("reconnect after restart=%v: %+v", restart, current)
		}
		conn.CloseNow()
	}
}
