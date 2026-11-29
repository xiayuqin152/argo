package server

import (
	"sync"
	"time"

	"loom/internal/agent/providers"
	"loom/internal/ptyd"
)

// terminalObservations avoids rescanning quiet process trees and rebuilding
// unchanged screens on every display poll. Native transcripts are still read
// each time. Writers use unmanagedOf and the live screen guards directly.
type terminalObservations struct {
	mu    sync.Mutex
	terms map[string]*terminalObservation
}

type terminalObservation struct {
	mu            sync.Mutex
	pid           int
	input, output time.Time
	checked       time.Time
	procs         []providers.ForegroundProcess
	screenKey     terminalScreenKey
	screen        *ptyd.Screen
	waitingSeen   []string // current manual CLI questions acknowledged by the UI
}

type terminalScreenKey struct {
	PID, Cols, Rows int
	Input, Output   time.Time
}

// A silent job can change without terminal I/O. Recheck its tree periodically;
// input/output and an exited/replaced observed process invalidate immediately.
const quietProcessCheck = 5 * time.Second

func (c *terminalObservations) entry(id string) *terminalObservation {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.terms == nil {
		c.terms = map[string]*terminalObservation{}
	}
	if c.terms[id] == nil {
		c.terms[id] = &terminalObservation{}
	}
	return c.terms[id]
}

func (c *terminalObservations) foreground(info ptyd.Info, load func(int) []providers.ForegroundProcess) []providers.ForegroundProcess {
	o := c.entry(info.ID)
	o.mu.Lock()
	defer o.mu.Unlock()
	now := time.Now()
	same := o.pid == info.PID && o.input.Equal(info.InputAt) && o.output.Equal(info.OutputAt) && now.Sub(o.checked) < quietProcessCheck && len(o.procs) > 0
	if same {
		for _, p := range o.procs {
			if p.Start != "" && providers.ProcessStart(p.PID) != p.Start {
				same = false
				break
			}
		}
	}
	if !same {
		o.procs = load(info.PID)
		o.pid, o.input, o.output, o.checked = info.PID, info.InputAt, info.OutputAt, now
	}
	return o.procs
}

func (s *Server) manualScreen(info ptyd.Info) (ptyd.Screen, error) {
	o := s.terminalObservations.entry(info.ID)
	o.mu.Lock()
	defer o.mu.Unlock()
	key := terminalScreenKey{PID: info.PID, Cols: info.Cols, Rows: info.Rows, Input: info.InputAt.UTC(), Output: info.OutputAt.UTC()}
	if !info.OutputAt.IsZero() && o.screen != nil && o.screenKey == key {
		return *o.screen, nil
	}
	screen, err := resumeScreen(s, info.ID)
	if err == nil {
		o.screenKey, o.screen = key, &screen
	}
	return screen, err
}

func (c *terminalObservations) keep(alive map[string]bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for id := range c.terms {
		if !alive[id] {
			delete(c.terms, id)
		}
	}
}

func (c *terminalObservations) remove(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.terms, id)
}
