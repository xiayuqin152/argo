package desktop_test

import (
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"loom/internal/desktop"
	"loom/internal/ptyd"
	"loom/internal/server"
	"loom/internal/testisolate"
	"loom/internal/workspace"
)

func TestMain(m *testing.M) { os.Exit(testisolate.Main(m.Run)) }

type latencyEcho struct{}

func (latencyEcho) Register(m *http.ServeMux) {
	m.HandleFunc("POST /api/echo", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.Copy(w, r.Body)
	})
}

// Run with -benchtime=200x -count=1. GET uses the actual server health API;
// POST echoes a small JSON body through a test-only registrar behind the guard.
// PTY is deliberately absent, so the health result is deterministic and does
// not start a daemon. All HOME/XDG state is in the benchmark's temp directory.
func BenchmarkLoopbackHostRouting(b *testing.B) {
	base := b.TempDir()
	for _, key := range []string{"HOME", "XDG_STATE_HOME", "XDG_CONFIG_HOME", "XDG_CACHE_HOME"} {
		b.Setenv(key, base)
	}
	s, err := server.New(strings.Repeat("b", 64), workspace.OpenAt(filepath.Join(base, "workspaces.json")),
		&ptyd.Client{Socket: filepath.Join(base, "absent.sock")},
		fstest.MapFS{"index.html": {Data: []byte("<!doctype html><title>latency</title>")}}, "/bin/false", latencyEcho{})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { s.Close() })
	s.RG = func() string { return "" }
	desktop.MeasureLoopbackHostRouting(b, s.Handler())
}
