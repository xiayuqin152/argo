// Package diag is the read-only runtime observation point of the long-running
// processes (`loomd serve` and `loomd ptyd`) for soak tests and diagnosis. It
// is off unless LOOM_DEBUG_PPROF=1 is set. When on, it serves the Go pprof
// profiles and a small stats document over a unix socket in loomd's private
// state directory: never a TCP port, same uid only (0600 socket, peer check),
// like the control and ptyd sockets.
package diag

import (
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"strconv"
	"time"

	"loom/internal/acceptloop"
	"loom/internal/paths"
	"loom/internal/peercred"
)

// Env enables the diagnostics when its value is exactly "1".
const Env = "LOOM_DEBUG_PPROF"

// Socket names inside the state directory.
const (
	ServeSocket = "debug-serve.sock"
	PtydSocket  = "debug-ptyd.sock"
)

// maxProfileSeconds bounds a CPU profile request.
const maxProfileSeconds = 60

// Enabled reports whether the diagnostics are switched on.
func Enabled() bool { return os.Getenv(Env) == "1" }

// SocketPath is where the named diagnostics socket lives.
func SocketPath(name string) (string, error) {
	dir, err := paths.StateDir()
	if err != nil {
		return "", err
	}
	return paths.EnsureSocketPath(filepath.Join(dir, name))
}

// Stats is the document served at /debug/stats.
type Stats struct {
	PID         int     `json:"pid"`
	UptimeSec   float64 `json:"uptimeSec"`
	Goroutines  int     `json:"goroutines"`
	HeapAlloc   uint64  `json:"heapAlloc"`
	HeapInuse   uint64  `json:"heapInuse"`
	HeapObjects uint64  `json:"heapObjects"`
	Sys         uint64  `json:"sys"`
	NumGC       uint32  `json:"numGC"`
}

var started = time.Now()

// Start serves the diagnostics on the named socket when LOOM_DEBUG_PPROF=1 and
// returns the function that stops it. Off, it does nothing and the returned
// function is a no-op.
func Start(name string) (func(), error) {
	if !Enabled() {
		return func() {}, nil
	}
	path, err := SocketPath(name)
	if err != nil {
		return nil, err
	}
	if err := paths.PrivateSocketDir(filepath.Dir(path)); err != nil {
		return nil, err
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0600); err != nil {
		ln.Close()
		return nil, err
	}
	srv := &http.Server{Handler: handler(), ReadHeaderTimeout: 10 * time.Second}
	go srv.Serve(&sameUser{UnixListener: ln, uid: os.Getuid()})
	return func() { srv.Close() }, nil
}

func handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /debug/stats", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("gc") == "1" {
			runtime.GC()
		}
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(Stats{
			PID: os.Getpid(), UptimeSec: time.Since(started).Seconds(), Goroutines: runtime.NumGoroutine(),
			HeapAlloc: m.HeapAlloc, HeapInuse: m.HeapInuse, HeapObjects: m.HeapObjects, Sys: m.Sys, NumGC: m.NumGC,
		})
	})
	// /debug/pprof/profile?seconds=N is the CPU profile; every other name is a
	// runtime profile (heap, goroutine, allocs, block, mutex, threadcreate).
	// debug=0 is the binary pprof format; heap and allocs run a GC first with gc=1.
	mux.HandleFunc("GET /debug/pprof/{name}", func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("name")
		debug, _ := strconv.Atoi(r.URL.Query().Get("debug"))
		if name == "profile" {
			seconds, err := strconv.Atoi(r.URL.Query().Get("seconds"))
			if err != nil || seconds < 1 || seconds > maxProfileSeconds {
				http.Error(w, "seconds must be 1-60", http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/octet-stream")
			if err := pprof.StartCPUProfile(w); err != nil {
				http.Error(w, err.Error(), http.StatusConflict)
				return
			}
			select {
			case <-time.After(time.Duration(seconds) * time.Second):
			case <-r.Context().Done():
			}
			pprof.StopCPUProfile()
			return
		}
		p := pprof.Lookup(name)
		if p == nil {
			http.Error(w, "unknown profile "+name, http.StatusNotFound)
			return
		}
		if r.URL.Query().Get("gc") == "1" {
			runtime.GC()
		}
		if debug > 0 {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		} else {
			w.Header().Set("Content-Type", "application/octet-stream")
		}
		p.WriteTo(w, debug)
	})
	return mux
}

// sameUser accepts only connections of the current user.
type sameUser struct {
	*net.UnixListener
	uid int
}

func (l *sameUser) Accept() (net.Conn, error) {
	for {
		c, err := acceptloop.Next(l.UnixListener, "diag")
		if err != nil {
			return nil, err
		}
		if uc, ok := c.(*net.UnixConn); ok && peercred.Check(uc, l.uid) == nil {
			return c, nil
		}
		c.Close()
	}
}
