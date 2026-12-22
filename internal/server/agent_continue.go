package server

// 自动续跑增强 (docs/api.md v1.45): besides a native error, a run whose own
// plan (v1.40) still has pending steps is continued when it stops. It goes
// through the same idle-composer check, run-scoped cooldown and per-run
// accounting as the v1.22 error resume; this file never writes the PTY by
// another path.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/state"
	"loom/internal/agent/store"
	"loom/internal/paths"
	"loom/internal/ptyd"
	"loom/internal/sessions"
	"loom/internal/statefile"
)

const (
	continueStateFile = "auto_continue.json"

	continuePlanDefaultLimit = 3
	continuePlanMaxLimit     = 10
	maxContinueCachedStates  = 512
)

// continueSettings is the server-owned global switch file
// ($XDG_STATE_HOME/loom/auto-continue.json). The settings page writes it
// through the API; the engine needs it without a browser open.
type continueSettings struct {
	Plan      bool `json:"plan"`
	PlanLimit int  `json:"planLimit"`
	// Errors is 「出错后自动续跑」 (v1.22 rules, FT154-01): loomd claims
	// resume for an upstream error itself, with no page open.
	Errors bool `json:"errors"`
}

func (s continueSettings) withDefaults() continueSettings {
	if s.PlanLimit <= 0 {
		s.PlanLimit = continuePlanDefaultLimit
	}
	if s.PlanLimit > continuePlanMaxLimit {
		s.PlanLimit = continuePlanMaxLimit
	}
	return s
}

// continueState is one run's persisted automatic-continuation state. It lives
// next to the run in the Agent state directory (store.Dir).
type continueState struct {
	// PlanOverride overrides the global plan switch for this run. nil
	// inherits the global value.
	PlanOverride *bool `json:"planOverride,omitempty"`

	Plan planContinueState `json:"plan,omitzero"`
	// Error is loomd's last automatic 「续跑」 of an upstream error.
	Error errorContinueState `json:"error,omitzero"`
}

// errorContinueState is the outcome of loomd's automatic claim for the
// run's current error (FT154-01). Notified is the error identity whose stop
// (the consecutive limit) was already notified.
type errorContinueState struct {
	Error     string    `json:"error,omitempty"`
	Status    string    `json:"status,omitempty"` // sent, needs-you, failed, quota, stopped
	Reason    string    `json:"reason,omitempty"`
	Notified  string    `json:"notified,omitempty"`
	UpdatedAt time.Time `json:"updatedAt,omitzero"`
}

type planContinueState struct {
	// Sent counts the 「继续」 writes since the plan last made progress.
	Sent int `json:"sent,omitempty"`
	// NoProgress counts consecutive attempts whose plan did not change.
	NoProgress int `json:"noProgress,omitempty"`
	// LastDoneAt is the `done` evidence (state evidence time) already handled,
	// so one stopped turn is claimed at most once.
	LastDoneAt time.Time `json:"lastDoneAt,omitzero"`
	// LastSignature is the plan content at the last attempt.
	LastSignature string `json:"lastSignature,omitempty"`
	// Status is "" (idle), sent, needs-you, failed or stopped.
	Status    string    `json:"status,omitempty"`
	Reason    string    `json:"reason,omitempty"`
	UpdatedAt time.Time `json:"updatedAt,omitzero"`
}

// planContinueView is the API shape on an agent card, the team view and
// GET /api/agents/{run}/continue.
type planContinueView struct {
	Enabled    bool      `json:"enabled"`
	Override   *bool     `json:"override,omitempty"`
	Limit      int       `json:"limit"`
	Sent       int       `json:"sent"`
	NoProgress int       `json:"noProgress,omitempty"`
	Status     string    `json:"status,omitempty"`
	Reason     string    `json:"reason,omitempty"`
	UpdatedAt  time.Time `json:"updatedAt,omitzero"`
}

type continueView struct {
	Plan  planContinueView  `json:"plan"`
	Error errorContinueView `json:"error"`
}

// errorContinueView is the card's automatic 「续跑」 state: the global switch
// and what loomd did with the current error.
type errorContinueView struct {
	Enabled   bool      `json:"enabled"`
	Error     string    `json:"error,omitempty"`
	Status    string    `json:"status,omitempty"`
	Reason    string    `json:"reason,omitempty"`
	UpdatedAt time.Time `json:"updatedAt,omitzero"`
}

// continueTimer is one per-run deferred re-evaluation. gen identifies the
// current timer so a timer that already fired cannot clobber its replacement.
type continueTimer struct {
	gen  uint64
	stop func() bool
}

// continueEngine owns the persisted state. Plan continuation is event-driven
// by the run's existing state stream; a stop inside the run cooldown arms one
// timer for that run, and there is no background terminal scan.
//
// Lock hierarchy (strictly acyclic):
//   - errorClaims -> settingsMu -> mu
//   - errorClaims -> runLocks -> mu (via reconcileRetries)
//   - agentHub.mu -> mu (via drop only)
//
// mu is a strictly in-memory leaf lock: it never acquires another lock or
// performs disk I/O.
type continueEngine struct {
	s *Server

	// errorClaims keeps a settings update ordered with the final settings
	// check and write of a daemon error claim. Initial transcript/screen reads
	// stay outside it, so switching off can cancel an evaluation in flight.
	errorClaims    sync.RWMutex
	settingsMu     sync.Mutex // serializes continueSettingsKind.Load/Reject/Write
	runLocks       keyedLocks // serializes per-run store.Read/store.Write
	hostedMu        sync.Mutex
	hostedAt        time.Time
	hostedLive      *sessions.Live
	hostedLiveBound *sessions.Live
	hostedHCRoundMu sync.Mutex
	hostedHCRound   *hostedHCRoundSnap
	hostedWake      chan struct{}
	hostedExternal  func(context.Context, time.Time) (sessions.ExternalReport, error) // nil: c.hostedLive.External

	mu             sync.Mutex
	settings       continueSettings
	loaded         bool
	states         map[string]*continueState
	stateAccess    map[string]uint64
	stateAccessSeq uint64
	inFlight       map[string]*bool
	retries        map[string]*continueTimer
	retrySeq       uint64

	// Test hooks for deterministic I/O concurrency tests (nil uses disk I/O).
	writeStateFn    func(run, name string, value any) error
	readStateFn     func(run, name string, value any) error
	writeSettingsFn func(path string, value any) error

	now   func() time.Time
	after func(time.Duration, func()) *continueTimer

	once      sync.Once
	stopState func()
}

func newContinueEngine(s *Server) *continueEngine {
	c := &continueEngine{
		s:           s,
		states:      map[string]*continueState{},
		stateAccess: map[string]uint64{},
		inFlight:    map[string]*bool{},
		retries:     map[string]*continueTimer{},
		hostedWake:  make(chan struct{}, 1),
		now:         time.Now,
	}
	c.after = func(d time.Duration, f func()) *continueTimer {
		// The callback runs as a Server goroutine, so Close waits for one
		// that already fired and refuses one that fires afterwards.
		t := time.AfterFunc(d, func() { s.goBG(f) })
		return &continueTimer{stop: t.Stop}
	}
	return c
}

// Start begins restoring state and listening to the existing Agent state
// stream. It is called by the daemon wiring, not by New, so unit tests that
// only exercise HTTP handlers do not scan terminals in the background.
func (c *continueEngine) Start() {
	c.once.Do(func() {
		if err := c.loadSettings(); err != nil {
			log.Printf("auto-continue settings: %v", err)
		}
		c.stopState = c.s.OnAgentState(func(ws, run, state string, _ time.Time) { c.onState(ws, run, state) })
		c.s.goBG(c.evaluateAll)
		c.s.goBG(c.runHostedErrors)
	})
}

// runHostedErrors polls hosted (tmux) sessions for upstream errors on its own
// goroutine so /proc+tmux scans never stall agentHub.poll's 1 Hz tick loop.
func (c *continueEngine) runHostedErrors() {
	every := c.s.timing.ExternalEvery
	if every <= 0 {
		every = 5 * time.Second
	}
	var t *time.Ticker
	defer func() {
		if t != nil {
			t.Stop()
		}
	}()
	for {
		st, err := c.settingsSnapshot()
		if err != nil || !st.Errors {
			if t != nil {
				t.Stop()
				t = nil
			}
			c.closeHostedLive()
			select {
			case <-c.s.ctx.Done():
				return
			case <-c.hostedWake:
			}
			continue
		}
		c.observeHostedErrors(c.now())
		st, err = c.settingsSnapshot()
		if err != nil || !st.Errors {
			if t != nil {
				t.Stop()
				t = nil
			}
			c.closeHostedLive()
			select {
			case <-c.s.ctx.Done():
				return
			case <-c.hostedWake:
			}
			continue
		}
		if t == nil {
			t = time.NewTicker(every)
		}
		select {
		case <-c.s.ctx.Done():
			return
		case <-t.C:
		case <-c.hostedWake:
		}
	}
}

func (c *continueEngine) Close() {
	c.mu.Lock()
	for run, t := range c.retries {
		if t.stop != nil {
			t.stop()
		}
		delete(c.retries, run)
	}
	c.mu.Unlock()
	c.closeHostedLive()
	if c.stopState != nil {
		c.stopState()
		c.stopState = nil
	}
}

// cancelRetry drops the run's pending deferred re-evaluation. It is safe to
// call for a run that has none.
func (c *continueEngine) cancelRetry(run string) {
	c.mu.Lock()
	if t := c.retries[run]; t != nil {
		if t.stop != nil {
			t.stop()
		}
		delete(c.retries, run)
	}
	c.mu.Unlock()
}

// scheduleRetry replaces the run's deferred re-evaluation (at most one per
// run). fireRetry only runs the newest one.
func (c *continueEngine) scheduleRetry(run string, after time.Duration) {
	if after <= 0 {
		after = autoResumeWait
	}
	c.mu.Lock()
	if t := c.retries[run]; t != nil {
		if t.stop != nil {
			t.stop()
		}
		delete(c.retries, run)
	}
	c.retrySeq++
	gen := c.retrySeq
	c.retries[run] = &continueTimer{gen: gen}
	c.mu.Unlock()
	t := c.after(after, func() { c.fireRetry(run, gen) })
	c.mu.Lock()
	if cur := c.retries[run]; cur != nil && cur.gen == gen {
		cur.stop = t.stop
	} else if t.stop != nil {
		t.stop()
	}
	c.mu.Unlock()
}

func (c *continueEngine) fireRetry(run string, gen uint64) {
	c.mu.Lock()
	cur := c.retries[run]
	if cur == nil || cur.gen != gen {
		c.mu.Unlock()
		return
	}
	delete(c.retries, run)
	c.mu.Unlock()
	c.evaluateRun(run)
}

// drop forgets a run that left the hub: its counters and any pending retry.
// Runs in one purely in-memory c.mu critical section so agentHub.prune/forget
// never block on disk I/O and concurrent I/Os cannot resurrect dropped runs.
func (c *continueEngine) drop(run string) {
	c.mu.Lock()
	if t := c.retries[run]; t != nil {
		if t.stop != nil {
			t.stop()
		}
		delete(c.retries, run)
	}
	delete(c.states, run)
	delete(c.stateAccess, run)
	if d := c.inFlight[run]; d != nil {
		*d = true
	}
	c.mu.Unlock()
}

// ---- settings ----

func (c *continueEngine) settingsPath() (string, error) {
	return paths.State("auto-continue.json")
}

func (c *continueEngine) ensureSettings() (continueSettings, error) {
	c.mu.Lock()
	if c.loaded {
		st := c.settings
		c.mu.Unlock()
		return st, nil
	}
	c.mu.Unlock()

	c.settingsMu.Lock()
	defer c.settingsMu.Unlock()
	return c.ensureSettingsWithLock()
}

func (c *continueEngine) ensureSettingsWithLock() (continueSettings, error) {
	c.mu.Lock()
	if c.loaded {
		st := c.settings
		c.mu.Unlock()
		return st, nil
	}
	c.mu.Unlock()

	defaults := continueSettings{}.withDefaults()
	path, err := c.settingsPath()
	if err != nil {
		return defaults, err
	}
	var st continueSettingsFile
	doc, err := continueSettingsKind.Load(path)
	if err != nil {
		c.mu.Lock()
		if !c.loaded {
			c.settings = defaults
		}
		cur := c.settings
		c.mu.Unlock()
		return cur, fmt.Errorf("读取自动续跑设置 %s：%v；自动续跑先按关闭处理，文件可读后下次读取自动恢复", path, err)
	}
	if doc.Data != nil {
		if err := json.Unmarshal(doc.Data, &st); err != nil {
			// Set aside and reported (/api/health); the engine runs on the
			// safe defaults (automatic continuation off).
			if _, err := continueSettingsKind.Reject(path, doc, err); err != nil {
				c.mu.Lock()
				if !c.loaded {
					c.settings = defaults
				}
				cur := c.settings
				c.mu.Unlock()
				return cur, err
			}
			st = continueSettingsFile{}
		}
	}
	loaded := st.continueSettings.withDefaults()
	c.mu.Lock()
	c.settings = loaded
	c.loaded = true
	c.mu.Unlock()
	return loaded, nil
}

func (c *continueEngine) loadSettings() error {
	_, err := c.ensureSettings()
	return err
}

func (c *continueEngine) settingsSnapshot() (continueSettings, error) {
	return c.ensureSettings()
}

func (c *continueEngine) saveSettings(st continueSettings) error {
	path, err := c.settingsPath()
	if err != nil {
		return err
	}
	v := continueSettingsFile{Version: continueSettingsKind.Current, continueSettings: st}
	c.mu.Lock()
	fn := c.writeSettingsFn
	c.mu.Unlock()
	if fn != nil {
		return fn(path, v)
	}
	return continueSettingsKind.Write(path, v)
}

// continueSettingsKind is auto-continue.json (D68); A2 wrote it without a
// version. Version 2 adds errors (FT154-01): a build that only knows 1
// opens it read-only instead of dropping the switch on its next write.
var continueSettingsKind = statefile.Register(statefile.Kind{
	Text: statefile.NoText,
	Name: "auto-continue", Class: "auto-continue", Label: "自动续跑设置",
	Root: statefile.StateRoot, Glob: "auto-continue.json", Current: 2, Legacy: 1,
	Steps: []statefile.Step{{From: 0, Up: statefile.SameShape}, {From: 1, Up: statefile.SameShape}},
})

// The per-run files stay in their A2 format (version 0, no field) and are
// backed up and restored with the runs. A broken one pauses that run's
// automatic continuation and is left in place.
var (
	runContinueKind = statefile.Register(statefile.Kind{
		Text: statefile.NoText,
		Name: "run-auto-continue", Class: "runs", Label: "Agent 自动续跑状态",
		Root: statefile.StateRoot, Glob: "sessions/*/" + continueStateFile, Current: 0, Legacy: 0, InPlace: true,
	})
	runAttentionKind = statefile.Register(statefile.Kind{
		Text: statefile.NoText,
		Name: "run-attention", Class: "runs", Label: "Agent 续接冷却记录",
		Root: statefile.StateRoot, Glob: "sessions/*/" + marksFile, Current: 0, Legacy: 0, InPlace: true,
	})
)

type continueSettingsFile struct {
	Version int `json:"version"`
	continueSettings
}

func (c *continueEngine) updateSettings(plan *bool, limit *int, errs *bool) (continueSettings, error) {
	st, err := func() (continueSettings, error) {
		c.errorClaims.Lock()
		defer c.errorClaims.Unlock()

		st, err := func() (continueSettings, error) {
			c.settingsMu.Lock()
			defer c.settingsMu.Unlock()
			cur, err := c.ensureSettingsWithLock()
			if err != nil {
				return cur, err
			}
			// The engine takes the new settings only once they are on disk, so a
			// failed write leaves it on what the file still says.
			next := cur
			if plan != nil {
				next.Plan = *plan
			}
			if limit != nil {
				next.PlanLimit = *limit
			}
			if errs != nil {
				next.Errors = *errs
			}
			next = next.withDefaults()
			if err := c.saveSettings(next); err != nil {
				return cur, err
			}
			c.mu.Lock()
			c.settings = next
			c.loaded = true
			c.mu.Unlock()
			return next, nil
		}()
		if err != nil {
			return st, err
		}
		c.reconcileRetries()
		if !st.Errors {
			if err := c.s.wakes.cancelContinues(); err != nil {
				return st, err
			}
		}
		return st, nil
	}()
	if err != nil {
		return st, err
	}
	if !st.Errors {
		c.tryCloseHostedLive()
	}
	if c.hostedWake != nil {
		select {
		case c.hostedWake <- struct{}{}:
		default:
		}
	}
	return st, nil
}

// ---- per-run state ----

func cloneContinueState(st continueState) continueState {
	st.PlanOverride = cloneBool(st.PlanOverride)
	return st
}

func (c *continueEngine) touchStateLocked(run string) {
	if c.stateAccess == nil {
		c.stateAccess = map[string]uint64{}
	}
	c.stateAccessSeq++
	c.stateAccess[run] = c.stateAccessSeq
}

func (c *continueEngine) putStateLocked(run string, st continueState) {
	if c.states == nil {
		c.states = map[string]*continueState{}
	}
	cp := cloneContinueState(st)
	c.states[run] = &cp
	c.touchStateLocked(run)
	for len(c.states) > maxContinueCachedStates {
		var victim string
		var minSeq uint64
		found := false
		for k := range c.states {
			if k == run || c.retries[k] != nil {
				continue
			}
			seq := c.stateAccess[k]
			if !found || seq < minSeq || (seq == minSeq && k < victim) {
				victim = k
				minSeq = seq
				found = true
			}
		}
		if !found {
			return
		}
		delete(c.states, victim)
		delete(c.stateAccess, victim)
	}
}

func (c *continueEngine) loadState(run string) (continueState, error) {
	c.mu.Lock()
	if cur := c.states[run]; cur != nil {
		cp := cloneContinueState(*cur)
		c.touchStateLocked(run)
		c.mu.Unlock()
		return cp, nil
	}
	c.mu.Unlock()

	unlock := c.runLocks.lock(run)
	defer unlock()

	c.mu.Lock()
	if cur := c.states[run]; cur != nil {
		cp := cloneContinueState(*cur)
		c.touchStateLocked(run)
		c.mu.Unlock()
		return cp, nil
	}
	dropped := false
	if c.inFlight == nil {
		c.inFlight = map[string]*bool{}
	}
	c.inFlight[run] = &dropped
	readFn := c.readStateFn
	c.mu.Unlock()

	cleaned := false
	defer func() {
		if !cleaned {
			c.mu.Lock()
			if c.inFlight[run] == &dropped {
				delete(c.inFlight, run)
			}
			c.mu.Unlock()
		}
	}()

	var st continueState
	var err error
	if readFn != nil {
		err = readFn(run, continueStateFile, &st)
	} else {
		err = store.Read(run, continueStateFile, &st)
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return continueState{}, err
	}

	c.mu.Lock()
	if c.inFlight[run] == &dropped {
		delete(c.inFlight, run)
	}
	cleaned = true
	if !dropped && c.states[run] == nil {
		c.putStateLocked(run, st)
	}
	c.mu.Unlock()
	return cloneContinueState(st), nil
}

// stateFor returns a copy, safe to use after the engine lock is released.
func (c *continueEngine) stateFor(run string) (continueState, error) {
	return c.loadState(run)
}

// mutate applies fn under the run's lock, persists the result outside c.mu,
// and publishes the updated snapshot on success.
func (c *continueEngine) mutate(run string, fn func(*continueState)) (continueState, error) {
	unlock := c.runLocks.lock(run)
	defer unlock()

	var base continueState
	haveBase := false
	dropped := false
	c.mu.Lock()
	if cur := c.states[run]; cur != nil {
		base = cloneContinueState(*cur)
		haveBase = true
	}
	if c.inFlight == nil {
		c.inFlight = map[string]*bool{}
	}
	c.inFlight[run] = &dropped
	readFn := c.readStateFn
	writeFn := c.writeStateFn
	c.mu.Unlock()

	cleaned := false
	defer func() {
		if !cleaned {
			c.mu.Lock()
			if c.inFlight[run] == &dropped {
				delete(c.inFlight, run)
			}
			c.mu.Unlock()
		}
	}()

	if !haveBase {
		var err error
		if readFn != nil {
			err = readFn(run, continueStateFile, &base)
		} else {
			err = store.Read(run, continueStateFile, &base)
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return continueState{}, err
		}
	}

	next := cloneContinueState(base)
	fn(&next)
	var err error
	if writeFn != nil {
		err = writeFn(run, continueStateFile, &next)
	} else {
		err = store.Write(run, continueStateFile, &next)
	}
	if err != nil {
		return cloneContinueState(next), err
	}

	c.mu.Lock()
	if c.inFlight[run] == &dropped {
		delete(c.inFlight, run)
	}
	cleaned = true
	if !dropped {
		c.putStateLocked(run, next)
	}
	c.mu.Unlock()
	return cloneContinueState(next), nil
}

func (c *continueEngine) setOverride(run string, plan *bool, set bool) (continueState, error) {
	st, err := c.mutate(run, func(st *continueState) {
		if set {
			st.PlanOverride = cloneBool(plan)
		}
	})
	if err != nil {
		return st, err
	}
	// Turning this run's switch off also drops a deferred re-evaluation that
	// was armed while it was on (a nil override may inherit a global off).
	settings, _ := c.ensureSettings()
	if !planEnabled(settings, &st) {
		c.cancelRetry(run)
	}
	return st, nil
}

// reconcileRetries drops deferred re-evaluations whose effective switch is now
// off after the global setting changed.
func (c *continueEngine) reconcileRetries() {
	c.mu.Lock()
	runs := make([]string, 0, len(c.retries))
	for run := range c.retries {
		runs = append(runs, run)
	}
	c.mu.Unlock()
	for _, run := range runs {
		settings, _, enabled, settingsErr, stateErr := c.planCheck(run)
		if settingsErr == nil && stateErr == nil && !enabled && !settings.Errors {
			c.cancelRetry(run)
		}
	}
}

// ---- effective switch and view ----

func planEnabled(settings continueSettings, st *continueState) bool {
	if st != nil && st.PlanOverride != nil {
		return *st.PlanOverride
	}
	return settings.Plan
}

// planCheck loads global settings, the run's persisted continuation state, and
// the effective plan switch, using a single-lock in-memory fast path when warm.
func (c *continueEngine) planCheck(run string) (settings continueSettings, st continueState, enabled bool, settingsErr, stateErr error) {
	c.mu.Lock()
	if c.loaded {
		if cur := c.states[run]; cur != nil {
			settings = c.settings
			st = cloneContinueState(*cur)
			c.touchStateLocked(run)
			c.mu.Unlock()
			return settings, st, planEnabled(settings, &st), nil, nil
		}
	}
	c.mu.Unlock()

	settings, settingsErr = c.ensureSettings()
	if settingsErr != nil {
		return settings, continueState{}, false, settingsErr, nil
	}
	st, stateErr = c.loadState(run)
	if stateErr != nil {
		return settings, continueState{}, false, nil, stateErr
	}
	return settings, st, planEnabled(settings, &st), nil, nil
}

func buildContinueView(settings continueSettings, st *continueState) continueView {
	plan := planContinueView{
		Enabled:    planEnabled(settings, st),
		Limit:      settings.PlanLimit,
		Sent:       st.Plan.Sent,
		NoProgress: st.Plan.NoProgress,
		Status:     st.Plan.Status,
		Reason:     st.Plan.Reason,
		UpdatedAt:  st.Plan.UpdatedAt,
		Override:   cloneBool(st.PlanOverride),
	}
	errs := errorContinueView{
		Enabled:   settings.Errors,
		Error:     st.Error.Error,
		Status:    st.Error.Status,
		Reason:    st.Error.Reason,
		UpdatedAt: st.Error.UpdatedAt,
	}
	return continueView{Plan: plan, Error: errs}
}

// view returns the API state for a run. A corrupt per-run state file returns
// an error together with a usable fallback (global defaults, never limit 0);
// the card ignores the error, the HTTP/control paths report it.
func (c *continueEngine) view(run string) (continueView, error) {
	c.mu.Lock()
	if c.loaded {
		if cur := c.states[run]; cur != nil {
			settings := c.settings
			st := cloneContinueState(*cur)
			c.touchStateLocked(run)
			c.mu.Unlock()
			return buildContinueView(settings, &st), nil
		}
	}
	c.mu.Unlock()

	settings, err := c.ensureSettings()
	if err != nil {
		log.Printf("auto-continue settings: %v", err)
	}
	st, err := c.loadState(run)
	if err != nil {
		log.Printf("auto-continue state %s: %v", run, err)
		limit := settings.PlanLimit
		if limit <= 0 {
			limit = continuePlanDefaultLimit
		}
		return continueView{Plan: planContinueView{Enabled: false, Limit: limit}, Error: errorContinueView{Enabled: settings.Errors}}, fmt.Errorf("读取自动续跑状态失败：%v；这个 run 的自动续跑已暂停，%s 保持原样；%s", err, continueStateFile, runContinueKind.RestoreHint(runFile(run, continueStateFile)))
	}
	return buildContinueView(settings, &st), nil
}

func cloneBool(p *bool) *bool {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

// ---- plan continuation ----

// planSignature is the plan's content identity. A different signature means
// the agent made progress (a step changed status or the list changed), which
// resets both the send count and the no-progress streak.
func planSignature(p *model.Plan) string {
	if p == nil {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%d/%d\n", p.Done, p.Total)
	for _, it := range p.Items {
		b.WriteString(it.Status)
		b.WriteByte(0)
		b.WriteString(it.Text)
		b.WriteByte(1)
	}
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:8])
}

func planUnfinished(p *model.Plan) bool { return p != nil && p.Done < p.Total }

// planDecision is the pure decision for one stopped turn. The caller writes
// the PTY only when Send is true; needs-you etc. leave Sent unchanged.
type planDecision struct {
	Send       bool
	Stop       bool
	Reason     string
	Sent       int
	NoProgress int
	Signature  string
}

// decidePlanContinuation applies the v1.45 rules:
//   - a finished plan or no plan never continues;
//   - a changed plan resets the count and the no-progress streak;
//   - two consecutive attempts without a plan change stop;
//   - the configured limit is a hard ceiling per progress window.
func decidePlanContinuation(st planContinueState, p *model.Plan, limit int) planDecision {
	if !planUnfinished(p) {
		return planDecision{}
	}
	return decidePlanContinuationSig(st, p, planSignature(p), limit)
}

func decidePlanContinuationSig(st planContinueState, p *model.Plan, sig string, limit int) planDecision {
	if !planUnfinished(p) {
		return planDecision{}
	}
	if limit <= 0 {
		limit = continuePlanDefaultLimit
	}
	if sig == "" {
		sig = planSignature(p)
	}
	out := planDecision{Sent: st.Sent, NoProgress: st.NoProgress, Signature: sig}
	if st.LastSignature != "" && st.LastSignature != sig {
		// Progress: the plan changed since the previous attempt.
		out.Sent, out.NoProgress = 0, 0
	}
	if st.LastSignature != "" && st.LastSignature == sig && st.Sent > 0 {
		out.NoProgress++
	}
	if out.NoProgress >= 2 {
		out.Stop = true
		out.Reason = "计划未推进，已停止自动续跑"
		return out
	}
	if out.Sent >= limit {
		out.Stop = true
		out.Reason = fmt.Sprintf("已达到 %d 次上限，已停止自动续跑", limit)
		return out
	}
	out.Send = true
	return out
}

// onState is the bridge from the existing Agent state events: a normal stop
// with an unfinished plan and an upstream error are ours; waiting/working
// stay with the state model.
func (c *continueEngine) onState(ws, run, stateName string) {
	switch stateName {
	case string(state.Done):
		c.handleDone(ws, run)
		return
	case string(state.Error):
		c.handleError(ws, run)
		return
	}
	// Working, waiting or a removed run: a deferred retry from a cooldown no
	// longer applies.
	c.cancelRetry(run)
}

// handleError is 「出错后自动续跑」 run by loomd (FT154-01): with the switch on
// it claims like any client (claimResume: once per error, the run cooldown,
// three consecutive attempts, quota, needs-you), so no page has to be open.
// A cooldown or a failed write is tried again when it ends; the stop at the
// consecutive limit is notified once per error.
func (c *continueEngine) handleError(ws, run string) {
	settings, err := c.settingsSnapshot()
	if err != nil {
		log.Printf("auto-continue settings: %v", err)
		return // do not act on unknown settings
	}
	if !settings.Errors {
		c.cancelRetry(run)
		return
	}
	res, err := c.s.claimResume(run, resumeClaim{Auto: true, daemon: true})
	if err != nil {
		log.Printf("auto-resume %s: %v", run, err)
		return
	}
	switch {
	case res.Reason == "cooldown", res.Reason == "failed", res.Reason == "quota" && res.RetryAfterMS > 0:
		// A quota with a known reset is tried once after it (cli_gaps).
		c.scheduleRetry(run, time.Duration(res.RetryAfterMS)*time.Millisecond)
	default:
		c.cancelRetry(run)
	}
	status := map[string]string{"ok": "sent", "needs-you": "needs-you", "held": "needs-you", "failed": "failed", "quota": "quota", "limit": "stopped"}[res.Reason]
	if status == "" {
		return // duplicate, cooldown, not-error, stale, not-upstream, exited: nothing new to show
	}
	notify := false
	now := c.now()
	if _, err := c.mutate(run, func(st *continueState) {
		notify = status == "stopped" && st.Error.Notified != res.Error
		st.Error = errorContinueState{Error: res.Error, Status: status, Reason: res.Message, Notified: st.Error.Notified, UpdatedAt: now.UTC()}
		if notify {
			st.Error.Notified = res.Error
		}
	}); err != nil {
		log.Printf("auto-continue state %s: %v", run, err)
	}
	c.changed(run, ws)
	if notify {
		c.notice(run, "stopped", res.Message)
	}
}

// changed tells the existing Agent event stream that the run's continuation
// state moved, so the sidebar and tab strip refresh without a new poller.
func (c *continueEngine) changed(run, ws string) {
	if ws == "" {
		if info, err := continueTerminal(c.s, run); err == nil {
			ws = info.WS
		}
	}
	if ws != "" {
		c.s.agents.publish(agentEvent{Run: run, WS: ws})
	}
}

func (c *continueEngine) handleDone(ws, run string) {
	settings, _, enabled, settingsErr, stateErr := c.planCheck(run)
	if settingsErr != nil {
		log.Printf("auto-continue settings: %v", settingsErr)
		return // do not act on unknown settings
	}
	if stateErr != nil {
		log.Printf("auto-continue state %s: %v", run, stateErr)
		return
	}
	if !enabled {
		if !settings.Errors {
			c.cancelRetry(run)
		}
		return
	}
	info, err := continueTerminal(c.s, run)
	if err != nil || !info.Alive {
		return
	}
	v, err := continueTeamView(c.s, run, info.ID)
	if err != nil {
		return
	}
	c.handleDoneView(run, info, v)
}

func (c *continueEngine) handleDoneView(run string, info ptyd.Info, v teamView) {
	if !info.Alive || v.State != state.Done || v.Interrupted {
		return
	}
	if v.autoContinueHeld || v.Wakeup != nil {
		c.cancelRetry(run)
		return
	}
	settings, st, enabled, settingsErr, stateErr := c.planCheck(run)
	if settingsErr != nil {
		log.Printf("auto-continue settings: %v", settingsErr)
		return // do not act on unknown settings
	}
	if stateErr != nil {
		log.Printf("auto-continue state %s: %v", run, stateErr)
		return
	}
	if !enabled {
		c.cancelRetry(run)
		return
	}
	plan := v.Plan
	doneAt := v.evidenceAt
	if doneAt.IsZero() {
		doneAt = v.StateStartedAt
	}
	if !planUnfinished(plan) {
		c.cancelRetry(run)
		// The plan finished: drop a stale 「已停止」 mark so the card stops
		// showing an automatic-continuation state that no longer applies.
		// A cancel is stale only once a newer turn has finished; an
		// evaluation that read the plan before the cancel arrived must not
		// erase the user's explicit cancel. Without done evidence there is
		// no newer turn, so the mark stays.
		stale := st.Plan.Status != ""
		if stale && st.Plan.Status == "stopped" && (doneAt.IsZero() || !doneAt.After(st.Plan.UpdatedAt)) {
			stale = false
		}
		if stale {
			if _, err := c.mutate(run, func(st *continueState) { st.Plan = planContinueState{} }); err != nil {
				log.Printf("auto-continue state %s: %v", run, err)
			}
		}
		return
	}
	sig := planSignature(plan)
	if st.Plan.Status == "stopped" {
		if st.Plan.LastSignature == sig {
			// Cancel and both automatic stops (no progress, limit reached) hold
			// for the plan version they stopped. A newer done carrying the same
			// plan is still that version: stay silent — no 「继续」 and no second
			// stop notification.
			c.cancelRetry(run)
			return
		}
		// A different plan signature is a new version: drop the stop mark and
		// let the switch evaluate it from fresh counters.
		cleared, err := c.mutate(run, func(st *continueState) { st.Plan = planContinueState{} })
		if err != nil {
			log.Printf("auto-continue state %s: %v", run, err)
			return
		}
		st = cleared
	}
	now := c.now()
	if doneAt.IsZero() {
		doneAt = now
	}
	if !st.Plan.LastDoneAt.IsZero() && st.Plan.LastDoneAt.Equal(doneAt) {
		return // this stopped turn was already handled
	}
	decision := decidePlanContinuationSig(st.Plan, plan, sig, settings.PlanLimit)
	if decision.Stop {
		c.cancelRetry(run)
		c.stopPlan(run, info.WS, decision.Reason, decision.Signature, doneAt, now)
		return
	}
	if !decision.Send {
		return
	}
	res := c.sendContinue(run, v, resumeText(stopCause{Clock: c.s.userClock(doneAt, now), PlanLeft: plan.Total - plan.Done}))
	if res.Reason == "duplicate" {
		return
	}
	if res.Reason == "queued" {
		// The user's own message goes first (AG-04). This stopped turn is
		// not claimed and nothing is consumed: the turn the message starts
		// ends in a new done, which is evaluated afresh.
		c.cancelRetry(run)
		now = c.now()
		if _, err := c.mutate(run, func(st *continueState) {
			st.Plan.Status = "queued"
			st.Plan.Reason = res.Message
			st.Plan.UpdatedAt = now.UTC()
		}); err != nil {
			log.Printf("auto-continue state %s: %v", run, err)
		}
		c.changed(run, info.WS)
		return
	}
	if res.Reason == "cooldown" {
		// This stopped turn is NOT claimed: LastDoneAt stays at the previous
		// turn, so the deferred re-evaluation below can deliver it once the
		// shared run cooldown ends. Without this the card would stay on
		// 「冷却中，稍后再试」 forever.
		now = c.now()
		if _, err := c.mutate(run, func(st *continueState) {
			st.Plan.Status = "sent"
			st.Plan.Reason = "冷却中，稍后再试"
			st.Plan.UpdatedAt = now.UTC()
		}); err != nil {
			log.Printf("auto-continue state %s: %v", run, err)
		}
		c.changed(run, info.WS)
		c.scheduleRetry(run, time.Duration(res.RetryAfterMS)*time.Millisecond)
		return
	}
	c.cancelRetry(run)
	updated, err := c.mutate(run, func(st *continueState) {
		st.Plan.LastDoneAt = doneAt.UTC()
		st.Plan.UpdatedAt = now.UTC()
		switch res.Reason {
		case "ok":
			// Only a delivered 「继续」 consumes the allowance and records the
			// plan version it answered.
			st.Plan.Sent = decision.Sent + 1
			st.Plan.NoProgress = decision.NoProgress
			st.Plan.LastSignature = decision.Signature
			st.Plan.Status = "sent"
			st.Plan.Reason = ""
		case "needs-you":
			// The input box or a dialog is in the way; nothing was typed, so
			// this attempt neither consumes the allowance nor counts as a
			// plan-progress check.
			st.Plan.Status = "needs-you"
			st.Plan.Reason = "输入框里有内容或不在空闲状态"
		case "held":
			// Stopped by 「打断」: the same, the user decides what comes next.
			st.Plan.Status = "needs-you"
			st.Plan.Reason = heldContinue
		case "failed":
			st.Plan.Status = "failed"
			st.Plan.Reason = firstText(res.Message, "发送「继续」失败")
		case "exited":
			st.Plan.Status = "failed"
			st.Plan.Reason = "Agent 终端已退出"
		}
	})
	if err != nil {
		log.Printf("auto-continue state %s: %v", run, err)
	}
	c.changed(run, info.WS)
	if res.Reason == "failed" {
		c.notice(run, "failed", "自动续跑失败："+firstText(res.Message, "发送「继续」失败"))
		return
	}
	if res.Reason == "ok" && updated.Plan.Sent >= settings.PlanLimit {
		c.stopPlan(run, info.WS, fmt.Sprintf("已达到 %d 次上限，已停止自动续跑", settings.PlanLimit), decision.Signature, doneAt, now)
	}
}

func (c *continueEngine) stopPlan(run, ws, reason, signature string, doneAt, now time.Time) {
	c.cancelRetry(run)
	if _, err := c.mutate(run, func(st *continueState) {
		st.Plan.Status = "stopped"
		st.Plan.Reason = reason
		st.Plan.LastSignature = signature
		st.Plan.LastDoneAt = doneAt.UTC()
		st.Plan.UpdatedAt = now.UTC()
	}); err != nil {
		log.Printf("auto-continue state %s: %v", run, err)
		return
	}
	c.changed(run, ws)
	c.notice(run, "stopped", reason)
}

// evaluateAll re-evaluates every live run; it runs after start and whenever
// the global switch or a per-run override turns on, so a run that stopped
// before the switch existed is picked up too.
func (c *continueEngine) evaluateAll() {
	terms, err := c.s.agentTerminals()
	if err != nil {
		return
	}
	for run, info := range terms {
		if !info.Alive {
			continue
		}
		settings, _, planEnabled, settingsErr, stateErr := c.planCheck(run)
		if settingsErr != nil || (!settings.Errors && (stateErr != nil || !planEnabled)) {
			continue
		}
		v, err := continueTeamView(c.s, run, info.ID)
		if err != nil {
			continue
		}
		c.evaluateView(info, run, v)
	}
}

// evaluateView runs the handler of the run's current state, if it has one.
func (c *continueEngine) evaluateView(info ptyd.Info, run string, v teamView) {
	switch v.State {
	case state.Done:
		c.handleDoneView(run, info, v)
	case state.Error:
		c.handleError(info.WS, run)
	}
}

func (c *continueEngine) evaluateRun(run string) {
	settings, _, planEnabled, settingsErr, stateErr := c.planCheck(run)
	if settingsErr != nil || (!settings.Errors && (stateErr != nil || !planEnabled)) {
		return
	}
	info, err := continueTerminal(c.s, run)
	if err != nil || !info.Alive {
		return
	}
	v, err := continueTeamView(c.s, run, info.ID)
	if err != nil {
		return
	}
	c.evaluateView(info, run, v)
}

// sendContinue is the one safe writer used by plan continuation; text is
// what it types before the Enter (resumeText). It uses the
// same screen check, needs-you verdict, run cooldown and AutoResumeAt
// accounting as the v1.22 error claim; a failed write is never recorded as
// consumed. The user's own messages go first (AG-04): with any queued, or one
// just delivered and not yet picked up (v is the stopped turn's view), it
// writes nothing and reports "queued". Deliver checks that again under the
// run's queue lock right before its write (DeliverOptions.UserFirst), so the
// delivery loop, which reacts to the same state change, cannot interleave a
// message with the sentence.
func (c *continueEngine) sendContinue(run string, v teamView, text string) resumeResult {
	info, err := continueTerminal(c.s, run)
	if err != nil {
		return resumeResult{Reason: "exited", Message: "终端已退出"}
	}
	if !info.Alive {
		return resumeResult{Reason: "exited", Message: "终端已退出"}
	}
	e, err := c.s.agents.entry(run)
	if err != nil {
		return resumeResult{Reason: "exited", Message: "没有这个 Agent"}
	}
	now := c.now()
	e.mu.Lock()
	if e.marksErr != nil {
		// The cooldown and per-error accounting cannot be trusted; typing
		// 「继续」 would be unthrottled. Report the real cause instead.
		defer e.mu.Unlock()
		return resumeResult{Reason: "failed", Message: marksErrorMessage(e.manifest.ID, e.marksErr)}
	}
	e.mu.Unlock()
	// Do not hold the run lock while waiting for a queued delivery: it may
	// be waiting for a desktop submit that needs the run's native-state check.
	// Deliver rechecks held/user-first under q.mu before the eventual write.
	q, err := c.s.queue.get(run)
	if err != nil {
		return resumeResult{Reason: "failed", Message: heldUnknown(err)}
	}
	q.mu.Lock()
	stoppedNow := q.heldNow()
	why := userFirst(q, target{info: info, view: v.View, evidenceAt: v.evidenceAt}, time.Now())
	q.mu.Unlock()
	c.s.queue.release(run, q)
	if stoppedNow {
		return resumeResult{Reason: "held", Message: heldContinue}
	}
	if why != "" {
		return resumeResult{Reason: "queued", Message: why}
	}
	e.mu.Lock()
	if e.resuming {
		e.mu.Unlock()
		return resumeResult{Reason: "duplicate"}
	}
	if !e.marks.AutoResumeAt.IsZero() {
		if wait := autoResumeWait - now.Sub(e.marks.AutoResumeAt); wait > 0 {
			e.mu.Unlock()
			return resumeResult{Reason: "cooldown", RetryAfterMS: wait.Milliseconds()}
		}
	}
	if c.s.pageDraftHold(info.ID) != "" || !c.s.composerIdle(info.ID, e.manifest.Profile) {
		e.mu.Unlock()
		return resumeResult{Reason: "needs-you", Message: managedAutomaticInputUnavailable}
	}
	// The same writer as 「续跑」 (claimResume): Deliver needs mu.
	e.resuming = true
	e.mu.Unlock()
	if c.s.agents.stoppedDuringResume(e) {
		err = errInterruptHeld{}
	} else {
		err = c.s.autoContinue(run, model.AutoInput{At: now.UTC(), Text: text, Reason: model.AutoPlanContinue}, func() error { return continueInput(c.s, run, text) })
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.resuming = false
	var held errHeld
	var stopped errInterruptHeld
	var first errUserFirst
	switch {
	case err != nil && (terminalGone(err) || errors.Is(err, errNoAgent)):
		return resumeResult{Reason: "exited", Message: "终端已退出"}
	case errors.As(err, &stopped):
		// Persona Stop or 「打断」 landed during the checks. Nothing was typed.
		return resumeResult{Reason: "held", Message: heldContinue}
	case errors.As(err, &first):
		return resumeResult{Reason: "queued", Message: first.msg}
	case errors.As(err, &held):
		return resumeResult{Reason: "needs-you", Message: held.msg}
	case err != nil:
		return resumeResult{Reason: "failed", Message: err.Error()}
	}
	e.marks.AutoResumeAt = now.UTC()
	if saveErr := e.saveMarks(); saveErr != nil {
		return resumeResult{Sent: true, Reason: "ok", Message: "已发送；续跑状态未能写入：" + saveErr.Error()}
	}
	return resumeResult{Sent: true, Reason: "ok"}
}

func firstText(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// notice sends one notification when automatic continuation stops or fails.
func (c *continueEngine) notice(run, status, body string) {
	if c.s.ContinueNotice == nil {
		return
	}
	ws := ""
	if info, err := c.s.agentViewTerminal(run); err == nil {
		ws = info.WS
	}
	c.s.ContinueNotice(ws, run, status, body)
}

// ---- HTTP ----

type planContinueBody struct {
	Plan json.RawMessage `json:"plan"`
}

func boolRaw(raw json.RawMessage) (value *bool, set bool, err error) {
	if raw == nil {
		return nil, false, nil
	}
	var v *bool
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, true, invalid("plan 必须是 true、false 或 null")
	}
	return v, true, nil
}

func (s *Server) continueSettings(w http.ResponseWriter, r *http.Request) {
	st, err := s.continues.settingsSnapshot()
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, continueSettingsView{st, continueSettings{}.withDefaults()})
}

// continueSettingsView answers /api/agents/continue/settings with the
// defaults of a host where the user never set them (FT154-03).
type continueSettingsView struct {
	continueSettings
	Defaults continueSettings `json:"defaults"`
}

func (s *Server) updateContinueSettings(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Plan      *bool `json:"plan"`
		PlanLimit *int  `json:"planLimit"`
		Errors    *bool `json:"errors"`
	}
	if err := decode(r, 1<<14, &body); err != nil {
		fail(w, err)
		return
	}
	if body.PlanLimit != nil && (*body.PlanLimit < 1 || *body.PlanLimit > continuePlanMaxLimit) {
		fail(w, invalid("最多续跑次数只能是 1–%d", continuePlanMaxLimit))
		return
	}
	st, err := s.continues.updateSettings(body.Plan, body.PlanLimit, body.Errors)
	if err != nil {
		fail(w, err)
		return
	}
	s.goBG(s.continues.evaluateAll)
	writeJSON(w, http.StatusOK, continueSettingsView{st, continueSettings{}.withDefaults()})
}

func (s *Server) agentContinue(w http.ResponseWriter, r *http.Request) {
	run := r.PathValue("run")
	info, err := s.agentViewTerminal(run)
	if err != nil {
		agentFail(w, err)
		return
	}
	if _, err := s.agents.team(run, info.ID); err != nil {
		agentFail(w, err)
		return
	}
	v, err := s.continues.view(run)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

func (s *Server) setAgentContinue(w http.ResponseWriter, r *http.Request) {
	run := r.PathValue("run")
	info, err := s.agentViewTerminal(run)
	if err != nil {
		agentFail(w, err)
		return
	}
	var body planContinueBody
	if err := decode(r, 1<<14, &body); err != nil {
		fail(w, err)
		return
	}
	plan, set, err := boolRaw(body.Plan)
	if err != nil {
		fail(w, err)
		return
	}
	if !set {
		fail(w, invalid("需要 plan"))
		return
	}
	if _, err := s.continues.setOverride(run, plan, set); err != nil {
		fail(w, err)
		return
	}
	s.agents.publish(agentEvent{Run: run, WS: info.WS})
	s.goBG(func() { s.continues.evaluateRun(run) })
	v, err := s.continues.view(run)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

func (s *Server) cancelAgentContinue(w http.ResponseWriter, r *http.Request) {
	run := r.PathValue("run")
	if _, err := s.cancelContinue(run); err != nil {
		agentFail(w, err)
		return
	}
	v, err := s.continues.view(run)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

// cancelContinue stops the run's plan continuation for the current plan
// version. It is shared by the API and `loomd agent continue --cancel`.
func (s *Server) cancelContinue(run string) (teamView, error) {
	s.continues.cancelRetry(run)
	info, err := s.agentViewTerminal(run)
	if err != nil {
		return teamView{}, err
	}
	now := time.Now()
	v, err := s.agents.team(run, info.ID)
	if err != nil {
		return teamView{}, err
	}
	sig := ""
	doneAt := v.evidenceAt
	if v.Plan != nil {
		sig = planSignature(v.Plan)
	}
	if _, err := s.continues.mutate(run, func(st *continueState) {
		st.Plan.Status = "stopped"
		st.Plan.Reason = "已取消自动续跑"
		st.Plan.LastSignature = sig
		if !doneAt.IsZero() {
			st.Plan.LastDoneAt = doneAt.UTC()
		}
		st.Plan.UpdatedAt = now.UTC()
	}); err != nil {
		return teamView{}, err
	}
	s.agents.publish(agentEvent{Run: run, WS: info.WS})
	return v, nil
}

// test hooks for the safe writer and the state source, replaceable in unit
// tests so the rules can be exercised without a live CLI.
var (
	continueTerminal = func(s *Server, run string) (ptyd.Info, error) { return s.agentTerminal(run) }
	continueTeamView = func(s *Server, run, terminal string) (teamView, error) {
		return s.agents.team(run, terminal)
	}
	continueInput = func(s *Server, run, text string) error {
		res, err := resumeDeliver(s, run, text, true)
		if err == nil && !res.handedOff() {
			err = errResumeQueued
		}
		return err
	}
)
