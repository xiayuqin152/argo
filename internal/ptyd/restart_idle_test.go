package ptyd

import (
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// daemons serves in-process daemons on one socket: start replaces the
// current one, as SpawnDaemon would.
type daemons struct {
	t      *testing.T
	socket string
	mu     sync.Mutex
	cur    *Server
	starts int
}

func (d *daemons) start() error {
	s := NewServer()
	if err := s.Listen(d.socket); err != nil {
		return err
	}
	go s.Serve()
	d.mu.Lock()
	d.cur, d.starts = s, d.starts+1
	d.mu.Unlock()
	d.t.Cleanup(s.Close)
	return nil
}

func (d *daemons) stop(int) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.cur.Close()
	return nil
}

func newDaemons(t *testing.T) (*daemons, *Client) {
	d := &daemons{t: t, socket: filepath.Join(shortTemp(t), "p.sock")}
	if err := d.start(); err != nil {
		t.Fatal(err)
	}
	c := &Client{Socket: d.socket, Spawn: d.start}
	closeObservation, err := c.Observe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeObservation)
	return d, c
}

func TestRestartIfIdleLeavesADaemonWithTerminalsAlone(t *testing.T) {
	d, c := newDaemons(t)
	if _, err := c.Create(CreateSpec{CWD: shortTemp(t), Command: []string{"sleep", "30"}}); err != nil {
		t.Fatal(err)
	}
	stopped := false
	err := c.RestartIfIdle(func(int) error { stopped = true; return nil })
	if !errors.Is(err, ErrHasTerminals) || stopped || d.starts != 1 {
		t.Fatalf("restart with a terminal: %v stopped=%v starts=%d", err, stopped, d.starts)
	}
}

// A terminal asked for while the idle daemon is being replaced waits and
// lands in the new daemon; it is never created in the one being stopped.
func TestRestartIfIdleHoldsTerminalCreation(t *testing.T) {
	d, c := newDaemons(t)
	var created atomic.Bool
	release := make(chan struct{})
	inStop := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- c.RestartIfIdle(func(pid int) error {
			close(inStop)
			<-release
			if created.Load() {
				t.Error("a terminal was created while the idle daemon was being stopped")
			}
			return d.stop(pid)
		})
	}()
	<-inStop
	createErr := make(chan error, 1)
	go func() {
		_, err := c.Create(CreateSpec{CWD: shortTemp(t), Command: []string{"sleep", "30"}})
		created.Store(true)
		createErr <- err
	}()
	time.Sleep(100 * time.Millisecond)
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := <-createErr; err != nil {
		t.Fatal(err)
	}
	list, err := c.List()
	if err != nil || len(list) != 1 || d.starts != 2 {
		t.Fatalf("after restart: %v %v starts=%d", list, err, d.starts)
	}
}

// A stop that fails leaves the daemon running and the gate open.
func TestRestartIfIdleFailureLeavesTheDaemonUsable(t *testing.T) {
	d, c := newDaemons(t)
	o := c.observationSession()
	o.mu.Lock()
	old := o.conn
	o.mu.Unlock()
	if err := c.RestartIfIdle(func(int) error { return errors.New("kill: permission denied") }); err == nil {
		t.Fatal("failure swallowed")
	}
	if _, err := c.List(); err != nil {
		t.Fatal(err)
	}
	o.mu.Lock()
	reused := o.conn == old
	o.mu.Unlock()
	if reused {
		t.Fatal("failed stop retained the old observation generation")
	}
	if _, err := c.Create(CreateSpec{CWD: shortTemp(t), Command: []string{"sleep", "30"}}); err != nil || d.starts != 1 {
		t.Fatalf("after a failed restart: %v starts=%d", err, d.starts)
	}
}

func TestObservationRejectsTheClosedDaemon(t *testing.T) {
	for _, op := range []string{"list", "get", "screen"} {
		t.Run(op, func(t *testing.T) {
			d, c := newDaemons(t)
			term, err := c.Create(CreateSpec{CWD: shortTemp(t), Command: []string{"/bin/cat"}})
			if err != nil {
				t.Fatal(err)
			}
			d.cur.Close()
			resp, err := c.observe(Request{Op: op, ID: term.ID})
			if !errors.Is(err, ErrUnavailable) || resp.OK || resp.PID != 0 {
				t.Fatalf("closed daemon %s remained authoritative: %+v %v", op, resp, err)
			}
		})
	}
}
