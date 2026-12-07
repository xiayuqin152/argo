package server

import (
	"slices"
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
	mu                sync.Mutex
	pid               int
	input, output     time.Time
	checked           time.Time
	procs             []providers.ForegroundProcess
	sessionPID        int
	sessionEngine     string
	sessionOwnerPID   int
	sessionOwnerStart string
	sessionInput      time.Time
	sessionChecked    time.Time
	sessionOK         bool
	session           providers.ManualSession
	screenKey         terminalScreenKey
	screen            *ptyd.Screen
	screenFlight      *screenFlight
	waitingSeen       []string // current manual CLI questions acknowledged by the UI
}

type screenFlight struct {
	done chan struct{}
	key  terminalScreenKey
	res  ptyd.Screen
	err  error
}

type terminalScreenKey struct {
	PID, Cols, Rows int
	Input, Output   time.Time
}

func compareScreenKey(a, b terminalScreenKey) int {
	if c := a.Output.Compare(b.Output); c != 0 {
		return c
	}
	return a.Input.Compare(b.Input)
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
	now := time.Now()
	o.mu.Lock()
	same := o.pid == info.PID && o.input.Equal(info.InputAt) && o.output.Equal(info.OutputAt) && now.Sub(o.checked) < quietProcessCheck && len(o.procs) > 0
	var procs []providers.ForegroundProcess
	if same {
		procs = o.procs
	}
	o.mu.Unlock()
	if same {
		for _, p := range procs {
			if p.Start != "" && providers.ProcessStart(p.PID) != p.Start {
				same = false
				break
			}
		}
	}
	if same {
		return procs
	}
	loaded := load(info.PID)
	o.mu.Lock()
	if !o.checked.After(now) {
		o.procs = loaded
		o.pid, o.input, o.output, o.checked = info.PID, info.InputAt, info.OutputAt, time.Now()
	}
	o.mu.Unlock()
	return loaded
}

// noteManualSession records a proven manual session so background polling can
// reuse the binding while the CLI process identity is unchanged without
// re-running proc/lsof scans.
func (c *terminalObservations) noteManualSession(info ptyd.Info, engine string, ownerPID int, ownerStart string, ms providers.ManualSession) {
	c.noteManualSessionAt(info, engine, ownerPID, ownerStart, ms, time.Now())
}

func (c *terminalObservations) noteManualSessionAt(info ptyd.Info, engine string, ownerPID int, ownerStart string, ms providers.ManualSession, at time.Time) {
	o := c.entry(info.ID)
	o.mu.Lock()
	if !o.sessionChecked.After(at) {
		o.sessionPID, o.sessionEngine = info.PID, engine
		o.sessionOwnerPID, o.sessionOwnerStart = ownerPID, ownerStart
		o.sessionInput = info.InputAt
		o.sessionChecked = time.Now()
		o.session, o.sessionOK = ms, true
	}
	o.mu.Unlock()
}

// clearManualSession drops a cached manual session when a fresh foreground
// probe started at `at` proved no session is bound, without clobbering newer
// observations.
func (c *terminalObservations) clearManualSession(id string, at time.Time) {
	o := c.entry(id)
	o.mu.Lock()
	if o.sessionOK && !o.sessionChecked.After(at) {
		o.session = providers.ManualSession{}
		o.sessionOK = false
		o.sessionChecked = time.Now()
	}
	o.mu.Unlock()
}

// manualSession returns a cached bound manual session while the CLI process
// identity and user input are unchanged (ignoring streaming OutputAt ticks
// until quietProcessCheck elapses), and never holds o.mu across proc/disk reads.
func (c *terminalObservations) manualSession(info ptyd.Info, engine string, ownerPID int, ownerStart string, load func() (providers.ManualSession, bool)) (providers.ManualSession, bool) {
	o := c.entry(info.ID)
	now := time.Now()
	o.mu.Lock()
	cached := o.session
	same := o.sessionOK && o.sessionPID == info.PID && o.sessionEngine == engine &&
		o.sessionOwnerPID == ownerPID && o.sessionOwnerStart == ownerStart &&
		o.sessionInput.Equal(info.InputAt) &&
		now.Sub(o.sessionChecked) < quietProcessCheck
	o.mu.Unlock()
	if same && (cached.ProcessStart == "" || providers.ProcessStart(cached.PID) == cached.ProcessStart) {
		if engine == "claude" {
			if refreshed, ok := providers.RefreshManualSessionProcess(cached); ok {
				return refreshed, true
			}
		} else {
			return cached, true
		}
	}
	ms, ok := load()
	o.mu.Lock()
	if !o.sessionChecked.After(now) {
		o.sessionPID, o.sessionEngine = info.PID, engine
		o.sessionOwnerPID, o.sessionOwnerStart = ownerPID, ownerStart
		o.sessionInput = info.InputAt
		o.sessionChecked = time.Now()
		o.session, o.sessionOK = ms, ok
	}
	o.mu.Unlock()
	return ms, ok
}

func (s *Server) peekManualScreen(info ptyd.Info) (ptyd.Screen, bool) {
	if info.OutputAt.IsZero() {
		return ptyd.Screen{}, false
	}
	o := s.terminalObservations.entry(info.ID)
	o.mu.Lock()
	defer o.mu.Unlock()
	key := terminalScreenKey{PID: info.PID, Cols: info.Cols, Rows: info.Rows, Input: info.InputAt.UTC(), Output: info.OutputAt.UTC()}
	if o.screen != nil && o.screenKey == key {
		return *o.screen, true
	}
	return ptyd.Screen{}, false
}

func (s *Server) manualScreen(info ptyd.Info) (ptyd.Screen, error) {
	o := s.terminalObservations.entry(info.ID)
	key := terminalScreenKey{PID: info.PID, Cols: info.Cols, Rows: info.Rows, Input: info.InputAt.UTC(), Output: info.OutputAt.UTC()}
	o.mu.Lock()
	if !info.OutputAt.IsZero() && o.screen != nil && o.screenKey == key {
		sc := *o.screen
		o.mu.Unlock()
		return sc, nil
	}
	if o.screenFlight != nil && o.screenFlight.key == key {
		flight := o.screenFlight
		o.mu.Unlock()
		<-flight.done
		return flight.res, flight.err
	}
	flight := &screenFlight{done: make(chan struct{}), key: key}
	if o.screenFlight == nil || compareScreenKey(key, o.screenFlight.key) >= 0 {
		o.screenFlight = flight
	}
	o.mu.Unlock()

	screen, err := resumeScreen(s, info.ID)
	flight.res, flight.err = screen, err

	o.mu.Lock()
	if err == nil && !key.Output.IsZero() &&
		(o.screen == nil || compareScreenKey(key, o.screenKey) > 0 || (compareScreenKey(key, o.screenKey) == 0 && o.screenFlight == flight)) {
		sc := screen
		o.screenKey, o.screen = key, &sc
	}
	if o.screenFlight == flight {
		o.screenFlight = nil
	}
	o.mu.Unlock()
	close(flight.done)
	return screen, err
}

// noteLiveScreen drops a cached display screen when a live delivery guard
// observed different screen contents (e.g., an in-place screen update or test
// mock swap whose OutputAt did not advance).
func (c *terminalObservations) noteLiveScreen(id string, screen ptyd.Screen) {
	c.mu.Lock()
	o := c.terms[id]
	c.mu.Unlock()
	if o == nil {
		return
	}
	o.mu.Lock()
	if o.screen != nil && (o.screen.CursorX != screen.CursorX || o.screen.CursorY != screen.CursorY || !slices.Equal(o.screen.Lines, screen.Lines)) {
		o.screen = nil
	}
	o.mu.Unlock()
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
