// Package ptydtest runs an isolated, in-process terminal daemon for tests.
package ptydtest

import (
	"errors"
	"sync"
	"syscall"
	"testing"
	"time"

	"loom/internal/procid"
	"loom/internal/procsig"
	"loom/internal/ptyd"
)

var signalsOnce sync.Once

// Start mirrors loomd ptyd's signal setup and owns every process it starts.
// Register it before the API server's cleanup so its callers stop creating
// terminals before we collect and end the terminal process groups.
func Start(t testing.TB, socket string) *ptyd.Client {
	t.Helper()
	signalsOnce.Do(func() {
		ptyd.IgnoreOuterScopeForTest()
		procsig.Absorb(syscall.SIGHUP, syscall.SIGINT, syscall.SIGPIPE)
	})
	daemon := ptyd.NewServer()
	if err := daemon.Listen(socket); err != nil {
		t.Fatal(err)
	}
	served := make(chan error, 1)
	go func() { served <- daemon.Serve() }()
	client := &ptyd.Client{Socket: socket}
	t.Cleanup(func() {
		// An interactive shell puts its foreground CLI and background jobs
		// in separate process groups. Close's shell-group hangup alone is
		// insufficient when one of those jobs ignores HUP. Snapshot the
		// exact descendants before closing the shell and losing parentage.
		terms, err := client.List()
		if err != nil {
			t.Errorf("list test terminals for cleanup: %v", err)
		}
		var owned []procid.Info
		for _, term := range terms {
			if !term.Alive {
				continue
			}
			for _, pid := range procid.Tree(term.PID) {
				if p, ok := procid.Stat(pid); ok && !p.Zombie {
					owned = append(owned, p)
				}
			}
		}
		ended := map[int]bool{}
		for i := len(owned) - 1; i >= 0; i-- {
			p := owned[i]
			if p.PGID <= 0 || p.PGID == syscall.Getpgrp() {
				t.Errorf("unsafe test terminal process group: %+v", p)
				continue
			}
			current, ok := procid.Stat(p.PID)
			if ended[p.PGID] || !ok || current.Start != p.Start || current.PGID != p.PGID {
				continue
			}
			if err := syscall.Kill(-p.PGID, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
				t.Errorf("kill test terminal group %d: %v", p.PGID, err)
			}
			ended[p.PGID] = true
		}
		daemon.Close()
		if err := <-served; err != nil {
			t.Errorf("serve test ptyd: %v", err)
		}
		deadline := time.Now().Add(3 * time.Second)
		for _, p := range owned {
			for procid.Start(p.PID) == p.Start {
				if time.Now().After(deadline) {
					t.Errorf("test terminal process survived cleanup: pid=%d start=%s", p.PID, p.Start)
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
		}
	})
	return client
}
