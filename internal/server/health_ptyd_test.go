package server

import (
	"net"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"loom/internal/ptyd"
)

// A terminal daemon that accepts the connection and never answers (stopped,
// swapping, swamped) must not hold GET /api/health: the Mac decides loomd is
// open when health answers within 3 s, and before the bound health took the
// ptyd client's full 5 s, so its 20 s wait failed with the gateway and the
// HTTP server both fine.
func TestHealthDoesNotWaitForAStalledTerminalDaemon(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	sock := filepath.Join(t.TempDir(), "stalled.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			t.Cleanup(func() { c.Close() }) // held open, never answered
		}
	}()
	e.s.PTY = &ptyd.Client{Socket: sock}
	var h struct {
		PTYD    bool   `json:"ptyd"`
		Version string `json:"version"`
	}
	start := time.Now()
	e.api(http.MethodGet, "/api/health", nil, &h)
	if took := time.Since(start); took > 2500*time.Millisecond {
		t.Fatalf("health took %v behind a stalled ptyd; the Mac gives it 3 s", took)
	}
	if h.PTYD || h.Version == "" {
		t.Fatalf("health: %+v, want ptyd false and the rest of the answer", h)
	}
}
