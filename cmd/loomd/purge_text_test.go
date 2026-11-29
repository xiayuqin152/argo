package main

import (
	"context"
	"testing"

	"loom/internal/control"
	"loom/internal/statefile"
)

// BG123-01: an out-of-process extension purge notifies serve over the control
// socket via state.text-rewritten so in-memory caches reload scrubbed files.
func TestTextRewrittenControlNotifiesOwners(t *testing.T) {
	if isolate(t) {
		return
	}
	privateDirs(t)
	c := control.NewServer()
	defer c.Close()
	handleTextRewritten(c)
	socket, err := control.SocketPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Listen(socket); err != nil {
		t.Fatal(err)
	}
	notified := 0
	unsub := statefile.OnTextRewritten(func() { notified++ })
	defer unsub()
	if err := control.Call(context.Background(), textRewrittenMethod, nil, nil); err != nil {
		t.Fatalf("control.Call: %v", err)
	}
	if notified != 1 {
		t.Fatalf("notified = %d, want 1", notified)
	}
}
