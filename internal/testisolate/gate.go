package testisolate

import (
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const gateArgument = "--argo-test-gate"

// Gate holds fixture commands in a blocking read. Release lets current and
// future readers proceed; Close (also t.Cleanup) cancels unreleased readers.
// The socket closes on owner exit, including SIGKILL, without a polling shell.
type Gate struct {
	listener *net.UnixListener
	scope    *Scope
	command  string
	settled  chan struct{}
	accepted chan struct{}
	done     chan struct{}
	finish   sync.Once
	close    sync.Once
	readers  sync.WaitGroup
	released bool
	serveErr error
	closeErr error
}

func NewGate(t *testing.T) *Gate {
	t.Helper()
	// Unix socket paths must remain short even for deeply nested subtests.
	dir, err := os.MkdirTemp("", "argo-test-gate-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	_, scope, err := TrackEnv(os.Environ(), dir)
	if err != nil {
		t.Fatal(err)
	}
	return newGate(t, dir, scope)
}

func newGate(t *testing.T, dir string, scope *Scope) *Gate {
	t.Helper()
	socket := filepath.Join(dir, "gate.sock")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		listener.Close()
		t.Fatal(err)
	}
	quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'" }
	g := &Gate{listener: listener, scope: scope,
		command: quote(exe) + " " + gateArgument + " " + quote(socket),
		settled: make(chan struct{}), accepted: make(chan struct{}), done: make(chan struct{})}
	t.Cleanup(func() {
		if err := g.Close(); err != nil {
			t.Error(err)
		}
	})
	go g.serve()
	return g
}

// Command is a shell command; callers must propagate its nonzero cancel exit
// (for example, Command()+" || exit $?") before performing fixture work.
func (g *Gate) Command() string { return g.command }

func (g *Gate) Release() { g.finish.Do(func() { g.released = true; close(g.settled) }) }

func (g *Gate) serve() {
	defer close(g.done)
	var first sync.Once
	for {
		conn, err := g.listener.AcceptUnix()
		if err != nil {
			if !errors.Is(err, net.ErrClosed) {
				g.serveErr = err
			}
			return
		}
		first.Do(func() { close(g.accepted) })
		g.readers.Add(1)
		go func() {
			defer g.readers.Done()
			defer conn.Close()
			<-g.settled
			if g.released {
				_, _ = conn.Write([]byte{1})
			}
		}()
	}
}

func (g *Gate) Close() error {
	g.close.Do(func() {
		g.finish.Do(func() { close(g.settled) })
		listenerErr := g.listener.Close()
		<-g.done // no more readers.Add before Wait
		g.readers.Wait()
		g.closeErr = errors.Join(listenerErr, g.serveErr, g.scope.Close())
	})
	return g.closeErr
}

// Main and Helper dispatch before running tests or starting another watcher.
func gateProcess() (int, bool) {
	if len(os.Args) < 3 || os.Args[1] != gateArgument {
		return 0, false
	}
	conn, err := net.DialTimeout("unix", os.Args[2], 4*time.Second)
	if err == nil {
		defer conn.Close()
		var release [1]byte
		_, err = io.ReadFull(conn, release[:])
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "fixture gate cancelled:", err)
		return 125, true
	}
	return 0, true
}
