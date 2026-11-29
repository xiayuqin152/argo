//go:build linux || darwin

package providers

import (
	"sync"
	"syscall"
)

// This exited child cannot change groups. Until its sole parent calls Wait,
// it retains the kernel PGID allocation even after the CLI leader is reaped.
// The mutex excludes that Wait during group signalling. The kernel selects
// current members, so a late setsid does not widen the cancellation target.
type heldTaskGroup struct {
	mu     sync.Mutex
	reap   func() error
	worker TaskMeta
	anchor int
	closed bool
}

var signalHeldTaskGroup = func(pgid int, sig syscall.Signal) error { return syscall.Kill(-pgid, sig) }

func (g *heldTaskGroup) Signal(worker TaskMeta, sig syscall.Signal) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed || worker.PID != g.worker.PID || worker.ProcessStart != g.worker.ProcessStart {
		return errTaskGroupUnverified
	}
	return signalHeldTaskGroup(g.worker.PID, sig)
}

func (g *heldTaskGroup) Close() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return nil
	}
	g.closed = true
	return g.reap()
}
