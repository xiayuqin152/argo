package ptyd

import (
	"bytes"
	"encoding/json"
	"net"
	"os"
	"sync"
	"testing"
	"time"
)

func TestTerminalSearchExitOnlyBridge(t *testing.T) {
	outputPath := os.Getenv("LOOM_TERMINAL_BRIDGE_OUT")
	term := &terminal{replay: newRing(ReplaySize), vt: newVT(), clients: make(map[*client]struct{}), meta: Info{Alive: true}}
	term.cond = sync.NewCond(&term.mu)
	output := append([]byte("\x1b]0;"), bytes.Repeat([]byte("UNSAFE_NEEDLE"), ReplaySize/13+2)...)
	term.mu.Lock()
	for len(output) > 0 {
		count := min(len(output), 32<<10)
		term.replay.Write(output[:count])
		term.vt.Feed(output[:count])
		term.vt.Prune(term.replay.Start())
		output = output[count:]
	}
	term.mu.Unlock()
	server, viewer := net.Pipe()
	deadline := time.Now().Add(5 * time.Second)
	server.SetDeadline(deadline)
	viewer.SetDeadline(deadline)
	done := make(chan struct{})
	service := &Server{terms: map[string]*terminal{"bridge": term}}
	go func() { defer close(done); service.attach(server, Request{ID: "bridge"}) }()
	defer func() {
		viewer.Close()
		server.Close()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("attach bridge did not finish")
		}
	}()
	var response Response
	if err := readJSON(viewer, &response); err != nil || !response.OK {
		t.Fatalf("attach: %+v, %v", response, err)
	}
	term.mu.Lock()
	code := 17
	term.meta.Alive, term.meta.ExitCode = false, &code
	term.queueLocked(Event{Type: "exit", Code: &code})
	term.closedClients = true
	term.notifyAllLocked()
	term.mu.Unlock()
	kind, data, err := ReadFrame(viewer)
	if err != nil || kind == FrameData {
		t.Fatalf("unsafe stream frame kind=%v err=%v", kind, err)
	}
	var event Event
	if err := json.Unmarshal(data, &event); err != nil || event.Type != "exit" || event.Code == nil || *event.Code != 17 {
		t.Fatalf("not exit-only: %+v, %v", event, err)
	}
	if outputPath != "" {
		if err := os.WriteFile(outputPath, append(data, '\n'), 0600); err != nil {
			t.Fatal(err)
		}
	}
}
