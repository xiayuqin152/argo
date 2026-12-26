package server

import (
	"context"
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
	mu             sync.Mutex
	terms          map[string]*terminalObservation
	exitedSessions map[string]manualHistory
}

type manualHistory struct {
	providers.ManualSession
	after *agentMeta // managed release already visible when this CLI was observed
	owner providers.ArgoSession
}

func (h manualHistory) follows(release *agentMeta) bool {
	if h.after == nil || release == nil {
		return h.after == release
	}
	return h.after.Run == release.Run && sameChatLaunch(h.after.Launch, release.Launch)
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
	lastRepaint       time.Time
	lastRepaintScreen *ptyd.Screen
	waitingSeen       []string // current manual CLI questions acknowledged by the UI
	// Done-turn unread tracking for a hand-started CLI: owning CLI process and
	// native session, whether its first observation was seeded, when its
	// latest done turn was acknowledged, the last real completed turn, and
	// whether a real active turn was observed before it ended.
	doneOwner         string
	doneSessionID     string
	doneSessionSource string
	doneInit          bool
	doneSeenAt        time.Time
	doneUnseenAt      time.Time
	doneArmed         bool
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

func (c *terminalObservations) lookup(id string) *terminalObservation {
	c.mu.Lock()
	o := c.terms[id]
	c.mu.Unlock()
	return o
}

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
	c.recordManualSession(c.entry(info.ID), info, engine, ownerPID, ownerStart, ms, true, at)
}

func (c *terminalObservations) recordManualSession(o *terminalObservation, info ptyd.Info, engine string, ownerPID int, ownerStart string, ms providers.ManualSession, ok bool, at time.Time) {
	if len(info.Agent) != 0 {
		return // an unmanaged request can arrive after an in-place attach
	}
	keepHistory := ok && info.ID != "" && ms.Identity().Valid()
	var owner providers.ArgoSession
	if keepHistory {
		owner, _ = ms.ClaudeOwner()
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.sessionChecked.After(at) {
		return
	}
	o.sessionPID, o.sessionEngine = info.PID, engine
	o.sessionOwnerPID, o.sessionOwnerStart = ownerPID, ownerStart
	o.sessionInput = info.InputAt
	o.sessionChecked = time.Now()
	o.session, o.sessionOK = ms, ok

	if !keepHistory {
		return
	}
	history := manualHistory{ms, endedAgentOf(info), owner}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.terms[info.ID] != o {
		return // removed during the probe
	}
	if c.exitedSessions == nil {
		c.exitedSessions = map[string]manualHistory{}
	}
	c.exitedSessions[info.ID] = history
}

// A successful in-place attach supersedes the last manual CLI. Invalidate
// probes started before the handoff as well as the cached live binding.
func (c *terminalObservations) startManagedSession(id string) {
	o := c.entry(id)
	o.mu.Lock()
	defer o.mu.Unlock()
	o.session, o.sessionOK = providers.ManualSession{}, false
	o.sessionChecked = time.Now()
	c.mu.Lock()
	delete(c.exitedSessions, id)
	c.mu.Unlock()
}

// lastManualSession returns the last proven manual session bound to terminal id,
// preserved across PTY exit until the terminal itself is removed from ptyd.
func (s *Server) lastManualSession(id string) (manualHistory, bool) {
	if id == "" {
		return manualHistory{}, false
	}
	c := &s.terminalObservations
	c.mu.Lock()
	ms, ok := c.exitedSessions[id]
	c.mu.Unlock()
	return ms, ok && !s.claimedByPeer(context.Background(), id, ms.ManualSession)
}

// Managed and hand-started peers may prove ownership after a /clear guess
// was cached. Snapshot direct evidence before comparing directory aliases.
func (s *Server) otherClaudeSessions(ctx context.Context, id string, procs []providers.ForegroundProcess) []providers.ArgoSession {
	owners := s.managedNativeSessionsContext(ctx)
	c := &s.terminalObservations
	c.mu.Lock()
	defer c.mu.Unlock()
	for key, h := range c.exitedSessions {
		if key != id && h.owner.ID != "" && !slices.ContainsFunc(procs, func(p providers.ForegroundProcess) bool {
			return h.PID == p.PID && h.ProcessStart == p.Start
		}) {
			owners = append(owners, h.owner)
		}
	}
	return owners
}

func (s *Server) claimedByPeer(ctx context.Context, id string, ms providers.ManualSession) bool {
	if ms.Binding != "new-transcript" {
		return false
	}
	procs := []providers.ForegroundProcess{{PID: ms.PID, Start: ms.ProcessStart}}
	return ms.ClaudeTranscriptClaimed(s.otherClaudeSessions(ctx, id, procs))
}

// clearManualSession drops a cached manual session when a fresh foreground
// probe started at `at` proved no session is bound, without clobbering newer
// observations.
func (c *terminalObservations) clearManualSession(id string, at time.Time) {
	o := c.lookup(id)
	if o == nil {
		return
	}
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
func (s *Server) manualSession(info ptyd.Info, engine string, ownerPID int, ownerStart string, load func() (providers.ManualSession, bool)) (providers.ManualSession, bool) {
	return s.manualSessionProbe(info, engine, ownerPID, ownerStart, func() (providers.ManualSession, bool, bool) {
		ms, ok := load()
		return ms, ok, false
	})
}

// peekManualSession returns the previously cached manual session if it matches
// the exact same live process incarnation (and for Claude passes live session
// file refresh). Used to preserve a proven binding across transient FD probe
// failures without reviving an exited or rotated process.
func (s *Server) peekManualSession(ctx context.Context, id, engine string, ownerPID int, ownerStart string) (providers.ManualSession, bool) {
	if id == "" {
		return providers.ManualSession{}, false
	}
	o := s.terminalObservations.lookup(id)
	if o == nil {
		return providers.ManualSession{}, false
	}
	o.mu.Lock()
	cached := o.session
	same := o.sessionOK && o.sessionEngine == engine &&
		o.sessionOwnerPID == ownerPID && o.sessionOwnerStart == ownerStart
	o.mu.Unlock()
	if !same || cached.PID <= 0 || cached.ProcessStart == "" {
		return providers.ManualSession{}, false
	}
	return s.refreshManualSession(ctx, id, cached)
}

func (s *Server) refreshManualSession(ctx context.Context, id string, cached providers.ManualSession) (providers.ManualSession, bool) {
	if cached.ProcessStart != "" && providers.ProcessStart(cached.PID) != cached.ProcessStart {
		return providers.ManualSession{}, false
	}
	if s.claimedByPeer(ctx, id, cached) || ctx.Err() != nil {
		return providers.ManualSession{}, false
	}
	return providers.RefreshManualSessionProcess(cached)
}

// manualSessionProbe is manualSession whose loader also reports probeDegraded
// when a transient FD probe failure occurred while no binding was found. On
// probeDegraded, a previously proven binding for the exact same live process
// incarnation is preserved instead of being clobbered.
func (s *Server) manualSessionProbe(info ptyd.Info, engine string, ownerPID int, ownerStart string, load func() (providers.ManualSession, bool, bool)) (providers.ManualSession, bool) {
	return s.manualSessionProbeContext(context.Background(), info, engine, ownerPID, ownerStart, load)
}

func (s *Server) manualSessionProbeContext(ctx context.Context, info ptyd.Info, engine string, ownerPID int, ownerStart string, load func() (providers.ManualSession, bool, bool)) (providers.ManualSession, bool) {
	c := &s.terminalObservations
	o := c.entry(info.ID)
	now := time.Now()
	o.mu.Lock()
	cached := o.session
	same := o.sessionOK && o.sessionPID == info.PID && o.sessionEngine == engine &&
		o.sessionOwnerPID == ownerPID && o.sessionOwnerStart == ownerStart &&
		o.sessionInput.Equal(info.InputAt) &&
		now.Sub(o.sessionChecked) < quietProcessCheck
	o.mu.Unlock()
	if same {
		if refreshed, ok := s.refreshManualSession(ctx, info.ID, cached); ok {
			return refreshed, true
		}
	}
	if ctx.Err() != nil {
		return providers.ManualSession{}, false
	}
	ms, ok, degraded := load()
	if !ok && degraded && ctx.Err() == nil {
		ms, ok = s.peekManualSession(ctx, info.ID, engine, ownerPID, ownerStart)
	}
	if ctx.Err() != nil {
		return providers.ManualSession{}, false
	}
	c.recordManualSession(o, info, engine, ownerPID, ownerStart, ms, ok, now)
	return ms, ok
}

// tryClaimRepaint rate-limits non-destructive SIGWINCH repaints per terminal
// so polling loops (waitChatDraft 25ms, deliverAll 1s) never spam SIGWINCH.
func (c *terminalObservations) tryClaimRepaint(id string, now time.Time, cooldown time.Duration) bool {
	if id == "" {
		return false
	}
	o := c.entry(id)
	o.mu.Lock()
	defer o.mu.Unlock()
	if cooldown > 0 && !o.lastRepaint.IsZero() && now.Sub(o.lastRepaint) < cooldown {
		return false
	}
	o.lastRepaint = now
	return true
}

// tryClaimRepaintScreen extends tryClaimRepaint with same-screen backoff: when
// an earlier repaint already observed the exact same screen (e.g. a real user
// draft or persistent blank/dialog screen in a 1s deliverAll loop), skip
// re-signaling for 15*cooldown so periodic loops do not spam SIGWINCH every tick.
func (c *terminalObservations) tryClaimRepaintScreen(id string, before ptyd.Screen, now time.Time, cooldown time.Duration) bool {
	if id == "" {
		return false
	}
	o := c.entry(id)
	o.mu.Lock()
	defer o.mu.Unlock()
	if cooldown > 0 && !o.lastRepaint.IsZero() {
		elapsed := now.Sub(o.lastRepaint)
		if elapsed < cooldown {
			return false
		}
		if o.lastRepaintScreen != nil && screensEqual(before, *o.lastRepaintScreen) && elapsed < 15*cooldown {
			return false
		}
	}
	o.lastRepaint = now
	return true
}

func (c *terminalObservations) noteRepaintScreen(id string, sc ptyd.Screen) {
	if id == "" {
		return
	}
	o := c.entry(id)
	cp := sc
	cp.Lines = slices.Clone(sc.Lines)
	cp.DimRows = slices.Clone(sc.DimRows)
	o.mu.Lock()
	o.lastRepaintScreen = &cp
	o.mu.Unlock()
}

func (s *Server) peekManualScreen(info ptyd.Info) (ptyd.Screen, bool) {
	if info.OutputAt.IsZero() {
		return ptyd.Screen{}, false
	}
	o := s.terminalObservations.lookup(info.ID)
	if o == nil {
		return ptyd.Screen{}, false
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	key := terminalScreenKey{PID: info.PID, Cols: info.Cols, Rows: info.Rows, Input: info.InputAt.UTC(), Output: info.OutputAt.UTC()}
	if o.screen != nil && o.screenKey == key {
		return *o.screen, true
	}
	return ptyd.Screen{}, false
}

// Tests can supply a synthetic screen for both requests and background reads.
var (
	resumeScreenMu sync.RWMutex
	resumeScreen   func(*Server, string) (ptyd.Screen, error)
)

func currentResumeScreen() func(*Server, string) (ptyd.Screen, error) {
	resumeScreenMu.RLock()
	fn := resumeScreen
	resumeScreenMu.RUnlock()
	return fn
}

func swapResumeScreen(fn func(*Server, string) (ptyd.Screen, error)) func() {
	resumeScreenMu.Lock()
	prev := resumeScreen
	resumeScreen = fn
	resumeScreenMu.Unlock()
	return func() {
		resumeScreenMu.Lock()
		resumeScreen = prev
		resumeScreenMu.Unlock()
	}
}

func (s *Server) screen(id string) (ptyd.Screen, error) {
	return s.screenContext(context.Background(), id)
}

func (s *Server) screenContext(ctx context.Context, id string) (ptyd.Screen, error) {
	if fn := currentResumeScreen(); fn != nil {
		return fn(s, id)
	}
	return s.PTY.ScreenContext(ctx, id)
}

func (s *Server) manualScreen(info ptyd.Info) (ptyd.Screen, error) {
	return s.manualScreenContext(context.Background(), info)
}

func (s *Server) manualScreenContext(ctx context.Context, info ptyd.Info) (ptyd.Screen, error) {
	o := s.terminalObservations.entry(info.ID)
	key := terminalScreenKey{PID: info.PID, Cols: info.Cols, Rows: info.Rows, Input: info.InputAt.UTC(), Output: info.OutputAt.UTC()}
	for {
		if err := ctx.Err(); err != nil {
			return ptyd.Screen{}, err
		}
		o.mu.Lock()
		if !info.OutputAt.IsZero() && o.screen != nil && o.screenKey == key {
			sc := *o.screen
			o.mu.Unlock()
			return sc, nil
		}
		flight := o.screenFlight
		if flight == nil || flight.key != key {
			break
		}
		o.mu.Unlock()
		select {
		case <-ctx.Done():
			return ptyd.Screen{}, ctx.Err()
		case <-flight.done:
			// The previous reader's cancellation belongs to that caller.
			if flight.err != context.Canceled && flight.err != context.DeadlineExceeded {
				return flight.res, flight.err
			}
		}
	}
	flight := &screenFlight{done: make(chan struct{}), key: key}
	if o.screenFlight == nil || compareScreenKey(key, o.screenFlight.key) >= 0 {
		o.screenFlight = flight
	}
	o.mu.Unlock()

	screen, err := s.screenContext(ctx, info.ID)
	if ctx.Err() != nil {
		screen, err = ptyd.Screen{}, ctx.Err()
	}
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
	if o.screen != nil && !screensEqual(*o.screen, screen) {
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
	for id := range c.exitedSessions {
		if _, exists := alive[id]; !exists {
			delete(c.exitedSessions, id)
		}
	}
}

func (c *terminalObservations) remove(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.terms, id)
	delete(c.exitedSessions, id)
}
