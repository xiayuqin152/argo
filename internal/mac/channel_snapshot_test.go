package mac

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"loom/internal/channel"
)

func TestChannelSnapshotPrecedesConcurrentClose(t *testing.T) {
	e := newEnv(t)
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer unblock()
	e.hub.opts.Channels = func() []channel.Info {
		close(started)
		<-release
		return []channel.Info{{Spec: channel.Spec{Name: "forward", Kind: channel.ToMac, Port: 3000}}}
	}
	conn, _, err := e.dial("/api/mac/host", http.Header{"Authorization": {"Bearer " + testToken}})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("snapshot did not start")
	}
	done := make(chan error, 1)
	go func() { done <- e.hub.Request(ctx, "channel.close", map[string]string{"name": "forward"}) }()
	waitFor(t, func() bool {
		e.hub.mu.Lock()
		defer e.hub.mu.Unlock()
		return len(e.hub.host.pending) == 1
	})
	unblock()
	_, b, err := conn.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var snapshot struct {
		Type     string         `json:"type"`
		Channels []channel.Info `json:"channels"`
	}
	if err := json.Unmarshal(b, &snapshot); err != nil || snapshot.Type != "channels" || len(snapshot.Channels) != 1 || snapshot.Channels[0].Name != "forward" {
		t.Fatalf("first frame is not the snapshot: %s (%v)", b, err)
	}
	_, b, err = conn.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var req request
	if err := json.Unmarshal(b, &req); err != nil || req.Op != "channel.close" || req.Args["name"] != "forward" {
		t.Fatalf("second frame is not close: %s (%v)", b, err)
	}
	reply, err := json.Marshal(map[string]any{"id": req.ID, "result": map[string]any{}, "effect": "L0"})
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.Write(ctx, websocket.MessageText, reply); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
