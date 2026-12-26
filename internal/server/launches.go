package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"syscall"
	"time"

	"loom/internal/agent/store"
	"loom/internal/worktreesetup"
)

// Agent launches that wait for their worktree's initialisation (FT72-02).
//
// POST /api/agents {afterSetup:true} in a worktree whose initialisation has
// not succeeded writes a pending record into the future run's directory
// (beside where its manifest will be) and returns at once. loomd watches the
// initialisation and starts the Agent itself; a failed initialisation turns
// the record into 「启动被初始化挡住」 until the user retries, skips or
// cancels. The record survives page reloads, Mac restarts and loomd
// restarts; the page renders its placeholder tab from it (FT72-01).

const (
	pendingLaunchFile    = "launch-pending.json"
	pendingLaunchVersion = 1
	// Older servers leave unsupported records untouched instead of silently
	// dropping viewer intent (v2), images (v3), checkout identity (v4), or
	// an explicit launch model (v5).
	pendingViewerVersion   = 2
	pendingImagesVersion   = 3
	pendingCheckoutVersion = 4
	pendingModelVersion    = 5

	launchWaiting   = "waiting"   // the initialisation is still running
	launchBlocked   = "blocked"   // it failed, or the launch itself failed (Error)
	launchLaunching = "launching" // an attempt is under way
	launchStarted   = "started"   // view only: the Agent terminal exists

	launchDuplicateText = "已有一个 Agent 在等这个工作树初始化"
)

// launchPoll is how often a waiting launch looks at its initialisation.
var launchPoll = 300 * time.Millisecond

// startedKeep is how long a started launch stays visible, so a page that was
// away (reload, other host) still puts the Agent into the placeholder's slot.
var startedKeep = 10 * time.Minute

type pendingLaunch struct {
	Version      int          `json:"version"`
	ID           string       `json:"id"` // also the run id of the Agent it starts
	Created      time.Time    `json:"created"`
	Worktree     string       `json:"worktree"`
	GitDir       string       `json:"gitDir,omitempty"`
	CheckoutID   string       `json:"checkoutId,omitempty"`
	SetupStarted time.Time    `json:"setupStarted,omitzero"`
	Request      agentRequest `json:"request"`
	// Engine/Command of the profile when it was asked for: the placeholder's
	// logo and label without reading the profiles again.
	Engine  string `json:"engine,omitempty"`
	Command string `json:"command,omitempty"`
	State   string `json:"state"`
	// Error is why the launch itself failed after the initialisation
	// succeeded; empty when the initialisation is what blocks it.
	Error string `json:"error,omitempty"`
}

type launchView struct {
	ID       string                `json:"id"`
	WS       string                `json:"ws"`
	CWD      string                `json:"cwd"`
	Worktree string                `json:"worktree"`
	Profile  string                `json:"profile"`
	Engine   string                `json:"engine,omitempty"`
	Command  string                `json:"command,omitempty"`
	Context  string                `json:"context"`
	Leader   bool                  `json:"leader,omitempty"`
	Prompt   string                `json:"prompt,omitempty"`
	State    string                `json:"state"`
	Error    string                `json:"error,omitempty"`
	Created  time.Time             `json:"created"`
	Setup    *worktreesetup.Status `json:"setup,omitempty"`
	Terminal *terminalView         `json:"terminal,omitempty"`
}

type startedLaunch struct {
	view launchView
	at   time.Time
}

type launchHub struct {
	s        *Server
	loadOnce sync.Once
	mu       sync.Mutex
	recs     map[string]*pendingLaunch // immutable snapshots, replaced under mu
	started  map[string]startedLaunch
	// byTerminal names the launch an Agent terminal replaced; the terminal
	// view carries it so a page reload puts the terminal in that slot.
	byTerminal map[string]string
	kick       chan struct{}
}

func newLaunchHub(s *Server) *launchHub {
	return &launchHub{s: s, recs: map[string]*pendingLaunch{}, started: map[string]startedLaunch{}, byTerminal: map[string]string{}, kick: make(chan struct{}, 1)}
}

// start loads the records left on disk and runs the watch loop until the
// server closes.
func (h *launchHub) start() {
	h.s.goBG(func() {
		h.ensureLoaded()
		if h.s.waitForLoginPath(h.s.ctx) != nil {
			return
		}
		for {
			waiting := h.step()
			var tick <-chan time.Time
			var t *time.Timer
			if waiting {
				t = time.NewTimer(launchPoll)
				tick = t.C
			}
			select {
			case <-h.s.ctx.Done():
				return
			case <-h.kick:
			case <-tick:
			}
			if t != nil {
				t.Stop()
			}
		}
	})
}

func (h *launchHub) wake() {
	select {
	case h.kick <- struct{}{}:
	default:
	}
}

func (h *launchHub) ensureLoaded() { h.loadOnce.Do(h.load) }

// load reads every pending record. An attempt that was under way when loomd
// stopped either started (its run has a live terminal) or did not; it is
// never started a second time without the user.
func (h *launchHub) load() {
	root, err := store.Root()
	if err != nil {
		return
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return
	}
	var terms map[string]termInfo
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		var rec pendingLaunch
		b, err := os.ReadFile(filepath.Join(root, e.Name(), pendingLaunchFile))
		if err != nil {
			continue
		}
		if err := json.Unmarshal(b, &rec); err != nil || rec.Version < pendingLaunchVersion || rec.Version > pendingModelVersion || rec.ID != e.Name() {
			// Kept on disk untouched: a newer loomd may know it (D68).
			log.Printf("pending launch %s: unreadable record left in place: %v", e.Name(), err)
			continue
		}
		if rec.State == launchLaunching {
			if terms == nil {
				terms = h.agentTerminalsOrEmpty()
			}
			if t, ok := terms[rec.ID]; ok {
				h.finish(&rec, t.view, false)
				continue
			}
		}
		h.mu.Lock()
		if rec.State == launchLaunching {
			if err := h.setStateLocked(&rec, launchBlocked, "上次启动没有完成（Argo 重启了），可以重试"); err != nil {
				log.Printf("pending launch %s: %v", rec.ID, err)
			}
		} else {
			h.recs[rec.ID] = &rec
		}
		h.mu.Unlock()
	}
}

type termInfo struct{ view terminalView }

func (h *launchHub) agentTerminalsOrEmpty() map[string]termInfo {
	out := map[string]termInfo{}
	terms, err := h.s.agentTerminals()
	if err != nil {
		return out
	}
	for run, info := range terms {
		out[run] = termInfo{view: h.s.terminalView(info)}
	}
	return out
}

func writePending(rec *pendingLaunch) error {
	return store.Write(rec.ID, pendingLaunchFile, rec)
}

// setStateLocked saves the transition before publishing it. After a claimed
// attempt ends, a write failure leaves launching on disk and a blocked record
// in memory. Restart reconciles launching, and the user can still cancel or retry.
func (h *launchHub) setStateLocked(rec *pendingLaunch, state, reason string) error {
	next := *rec
	next.State, next.Error = state, reason
	err := writePending(&next)
	if err != nil {
		err = fmt.Errorf("保存待启动记录失败：%w", err)
		if rec.State != launchLaunching {
			return err
		}
		if state != launchBlocked {
			next.State, next.Error = launchBlocked, err.Error()
		}
	}
	h.recs[rec.ID] = &next
	return err
}

// removePending commits deletion of the record before cleaning up an empty
// directory. A failed directory cleanup leaves the deletion committed.
func removePending(id string) error {
	dir, err := store.Dir(id)
	if err != nil {
		return err
	}
	if err := os.Remove(filepath.Join(dir, pendingLaunchFile)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.Remove(dir); err != nil && !errors.Is(err, os.ErrNotExist) && !errors.Is(err, syscall.ENOTEMPTY) && !errors.Is(err, syscall.EEXIST) {
		log.Printf("pending launch %s: remove empty run directory: %v", id, err)
	}
	return nil
}

// Validate before reading a replacement's log. Bind v1–3 records (and early
// v4 records carrying only GitDir) only after locating the original path and
// a usable setup record.
func (r *pendingLaunch) setup() (*pendingLaunch, worktreesetup.Status) {
	c, id, err := launchCheckout(r.Request.CWD)
	legacy := r.CheckoutID == "" && (r.Version < pendingCheckoutVersion || r.GitDir != "")
	if err != nil || !c.Worktree || c.Path != r.Worktree || r.GitDir != "" && c.GitDir != r.GitDir || !legacy && id != r.CheckoutID {
		return r, worktreesetup.Status{Worktree: r.Worktree, State: worktreesetup.StateUnknown, Error: "待启动的工作树或启动目录已变化，请恢复原目录或取消"}
	}
	st := c.Status()
	switch {
	case st.State == worktreesetup.StateUnknown:
		return r, st
	case st.State == worktreesetup.StateNone || st.Started.Before(r.SetupStarted):
		return r, worktreesetup.Status{Worktree: r.Worktree, State: worktreesetup.StateUnknown, Error: "等待的初始化记录已丢失或回退，请恢复后重试"}
	case legacy || st.Started.After(r.SetupStarted):
		next := *r
		next.Version, next.CheckoutID, next.SetupStarted = max(r.Version, pendingCheckoutVersion), id, st.Started
		if next.GitDir == "" {
			next.GitDir = c.GitDir
		}
		return &next, st
	}
	return r, st
}

// add records a launch blocked by st (POST /api/agents {afterSetup:true}).
func (h *launchHub) add(w http.ResponseWriter, req agentRequest, launch resolvedAgent, st worktreesetup.Status) {
	h.ensureLoaded()
	h.mu.Lock()
	for _, r := range h.recs {
		if r.Worktree == st.Worktree {
			id := r.ID
			h.mu.Unlock()
			writeJSON(w, http.StatusConflict, map[string]any{"error": launchDuplicateText, "code": "launch_pending", "pending": id})
			return
		}
	}
	version := pendingCheckoutVersion
	if req.Model != "" {
		version = pendingModelVersion
	}
	rec := &pendingLaunch{
		Version: version, ID: store.NewID(), Created: time.Now().UTC(),
		Worktree: st.Worktree, GitDir: st.GitDir, CheckoutID: launch.checkoutID, SetupStarted: st.Started,
		Request: req, Engine: launch.profile.Engine, Command: launch.profile.Command, State: launchWaiting,
	}
	if st.State == worktreesetup.StateFailed || st.State == worktreesetup.StateUnknown {
		rec.State = launchBlocked
	}
	err := store.CreatePending(rec.ID)
	if err == nil {
		if err = writePending(rec); err != nil {
			_ = removePending(rec.ID)
		}
	}
	if err != nil {
		h.mu.Unlock()
		fail(w, err)
		return
	}
	h.recs[rec.ID] = rec
	view := h.viewOf(rec, &st)
	h.mu.Unlock()
	h.changed(req.WS)
	h.wake()
	writeJSON(w, http.StatusAccepted, map[string]any{"pending": rec.ID, "launch": view})
}

// changed tells every page of ws that its launch list moved: one agents
// event without a run (the page re-reads GET /api/launches).
func (h *launchHub) changed(ws string) {
	h.s.agents.publish(agentEvent{WS: ws, Launch: true})
}

// viewOf is rec's API view; with st nil it reads the setup status, so it is
// never called under h.mu then.
func (h *launchHub) viewOf(rec *pendingLaunch, st *worktreesetup.Status) launchView {
	r := rec.Request
	v := launchView{ID: rec.ID, WS: r.WS, CWD: r.CWD, Worktree: rec.Worktree, Profile: r.Profile, Engine: rec.Engine, Command: rec.Command, Context: r.Context, Leader: r.Leader, Prompt: r.Prompt, State: rec.State, Error: rec.Error, Created: rec.Created}
	if st == nil {
		_, cur := rec.setup()
		st = &cur
	}
	v.Setup = st
	return v
}

// step looks at every waiting launch once; it reports whether any is still
// waiting.
func (h *launchHub) step() bool {
	h.mu.Lock()
	h.pruneLocked(time.Now())
	var waiting []*pendingLaunch
	for _, r := range h.recs {
		if r.State == launchWaiting {
			waiting = append(waiting, r)
		}
	}
	h.mu.Unlock()
	still := false
	ctx := h.s.launchContext()
	for _, r := range waiting {
		if ctx.Err() != nil {
			return false
		}
		checked, st := r.setup()
		next := launchBlocked
		reason := ""
		switch st.State {
		case worktreesetup.StatePending, worktreesetup.StateRunning:
			still = true
			if checked == r {
				continue
			}
			next = launchWaiting
		case worktreesetup.StateSucceeded:
			next = launchLaunching
		case worktreesetup.StateUnknown:
			reason = st.Error
		}
		h.mu.Lock()
		// An action may have replaced the record while we read setup status.
		if h.recs[r.ID] != r {
			h.mu.Unlock()
			continue
		}
		err := h.setStateLocked(checked, next, reason)
		current := h.recs[r.ID]
		h.mu.Unlock()
		if err != nil {
			log.Printf("pending launch %s: %v", r.ID, err)
			still = true
		} else if next == launchBlocked {
			h.changed(r.Request.WS)
		} else if next == launchLaunching {
			_, _ = h.launch(ctx, current, false)
		}
	}
	return still
}

// launch starts a claimed record's Agent. A failure keeps the record (and
// the user's prompt) as blocked with the reason.
func (h *launchHub) launch(ctx context.Context, r *pendingLaunch, skip bool) (terminalView, error) {
	req := r.Request
	launch, err := h.s.resolveAgent(ctx, &req)
	if err == nil && (launch.checkoutID != r.CheckoutID || r.GitDir != "" && launch.gitDir != r.GitDir) {
		err = errLaunchChanged
	}
	var view terminalView
	if err == nil {
		launch.setupStarted, launch.skipSetup = r.SetupStarted, skip
		info, lerr := h.s.startAgent(ctx, r.ID, true, req, launch)
		if err = lerr; err == nil {
			view = h.s.terminalView(info)
		}
	}
	if err != nil {
		h.mu.Lock()
		saveErr := h.setStateLocked(r, launchBlocked, "启动 Agent 失败："+err.Error())
		h.mu.Unlock()
		h.changed(req.WS)
		if saveErr != nil {
			log.Printf("pending launch %s: %v", r.ID, saveErr)
			err = errors.Join(err, saveErr)
		}
		return terminalView{}, err
	}
	h.finish(r, view, true)
	view.Launch = r.ID
	return view, nil
}

// finish replaces the pending record by the started Agent terminal.
func (h *launchHub) finish(r *pendingLaunch, view terminalView, publish bool) {
	view.Launch = r.ID
	if err := removePending(r.ID); err != nil {
		log.Printf("pending launch %s: remove record: %v", r.ID, err)
	}
	h.mu.Lock()
	delete(h.recs, r.ID)
	v := h.viewOf(r, &worktreesetup.Status{})
	v.Setup, v.State, v.Error, v.Terminal = nil, launchStarted, "", &view
	h.started[r.ID] = startedLaunch{view: v, at: time.Now()}
	h.byTerminal[view.ID] = r.ID
	h.mu.Unlock()
	if publish {
		h.changed(r.Request.WS)
	}
}

// pruneLocked forgets launches started more than startedKeep ago. Every
// reader prunes: the watch loop sleeps while nothing waits.
func (h *launchHub) pruneLocked(now time.Time) {
	for id, s := range h.started {
		if now.Sub(s.at) > startedKeep {
			delete(h.started, id)
			delete(h.byTerminal, s.view.Terminal.ID)
		}
	}
}

// launchOf names the pending launch that terminal replaced, if recent.
func (h *launchHub) launchOf(terminal string) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.pruneLocked(time.Now())
	return h.byTerminal[terminal]
}

// GET /api/launches?ws=
func (s *Server) listLaunches(w http.ResponseWriter, r *http.Request) {
	h := s.launches
	h.ensureLoaded()
	ws := r.URL.Query().Get("ws")
	h.mu.Lock()
	h.pruneLocked(time.Now())
	var recs []*pendingLaunch
	for _, rec := range h.recs {
		if ws == "" || rec.Request.WS == ws {
			recs = append(recs, rec)
		}
	}
	out := []launchView{}
	for _, st := range h.started {
		if ws == "" || st.view.WS == ws {
			out = append(out, st.view)
		}
	}
	h.mu.Unlock()
	// Status reads take the setup state lock; not under h.mu.
	for _, rec := range recs {
		out = append(out, h.viewOf(rec, nil))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Created.Before(out[j].Created) })
	writeJSON(w, http.StatusOK, out)
}

// lockAction returns an actionable record with h.mu held, or replies and
// releases the lock when the record is gone or already launching.
func (h *launchHub) lockAction(w http.ResponseWriter, r *http.Request) *pendingLaunch {
	h.ensureLoaded()
	h.mu.Lock()
	rec := h.recs[r.PathValue("id")]
	if rec == nil {
		h.mu.Unlock()
		launchGone(w)
		return nil
	}
	if rec.State != launchWaiting && rec.State != launchBlocked {
		h.mu.Unlock()
		launchingConflict(w)
		return nil
	}
	return rec
}

// Cancel only removes the pending record. Retry and skip can change setup.
func (h *launchHub) lockSetupAction(w http.ResponseWriter, r *http.Request) (*pendingLaunch, worktreesetup.Status) {
	rec := h.lockAction(w, r)
	if rec == nil {
		return nil, worktreesetup.Status{}
	}
	if _, err := h.s.terminalLaunchCWD(rec.Request.WS, rec.Request.CWD, rec.Request.Context); err != nil {
		h.mu.Unlock()
		fail(w, err)
		return nil, worktreesetup.Status{}
	}
	rec, st := rec.setup()
	if st.State == worktreesetup.StateUnknown {
		h.mu.Unlock()
		fail(w, fmt.Errorf("%w：%s", worktreesetup.ErrConflict, st.Error))
		return nil, st
	}
	return rec, st
}

func launchGone(w http.ResponseWriter) {
	writeJSON(w, http.StatusNotFound, map[string]any{"error": "这个待启动的 Agent 已不存在（已启动或已取消）", "code": "launch_gone"})
}

func launchingConflict(w http.ResponseWriter) {
	writeJSON(w, http.StatusConflict, map[string]any{"error": "Agent 正在启动", "code": "launch_launching"})
}

// POST /api/launches/{id}/cancel: the Agent is not started; the
// initialisation itself keeps running (it belongs to the worktree).
func (s *Server) cancelLaunch(w http.ResponseWriter, r *http.Request) {
	h := s.launches
	rec := h.lockAction(w, r)
	if rec == nil {
		return
	}
	if err := removePending(rec.ID); err != nil {
		h.mu.Unlock()
		fail(w, err)
		return
	}
	delete(h.recs, rec.ID)
	h.mu.Unlock()
	h.changed(rec.Request.WS)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// POST /api/launches/{id}/skip: start now. A running initialisation
// is stopped first, so the Agent never runs beside it (v1.43 rule).
func (s *Server) skipLaunch(w http.ResponseWriter, r *http.Request) {
	h := s.launches
	s.wsDeleteMu.RLock()
	prev, st := h.lockSetupAction(w, r)
	if prev == nil {
		s.wsDeleteMu.RUnlock()
		return
	}
	if err := h.setStateLocked(prev, launchLaunching, ""); err != nil {
		h.mu.Unlock()
		s.wsDeleteMu.RUnlock()
		fail(w, err)
		return
	}
	rec := h.recs[prev.ID]
	h.mu.Unlock()
	var err error
	if st.State == worktreesetup.StatePending || st.State == worktreesetup.StateRunning {
		ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
		_, err = st.Cancel(ctx)
		cancel()
	}
	s.wsDeleteMu.RUnlock()
	if err != nil {
		h.mu.Lock()
		saveErr := h.setStateLocked(rec, prev.State, prev.Error)
		h.mu.Unlock()
		if saveErr != nil {
			h.changed(rec.Request.WS)
		}
		h.wake()
		fail(w, errors.Join(err, saveErr))
		return
	}
	view, err := h.launch(r.Context(), rec, st.State != worktreesetup.StateSucceeded)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, view)
}

// POST /api/launches/{id}/retry: run the initialisation again (or,
// when it had succeeded and the launch failed, try the launch again). The
// check and the rerun happen under h.mu, so a skip that claimed the record
// meanwhile never has an initialisation started beside its Agent.
func (s *Server) retryLaunch(w http.ResponseWriter, r *http.Request) {
	h := s.launches
	s.wsDeleteMu.RLock()
	defer s.wsDeleteMu.RUnlock()
	rec, st := h.lockSetupAction(w, r)
	if rec == nil {
		return
	}
	if st.State == worktreesetup.StateFailed {
		// Claim on disk before starting another setup. If the daemon stops
		// before it can save waiting, recovery leaves the launch blocked.
		if err := h.setStateLocked(rec, launchLaunching, ""); err != nil {
			h.mu.Unlock()
			fail(w, err)
			return
		}
		claimed := h.recs[rec.ID]
		var err error
		st, err = st.Retry()
		if err != nil {
			saveErr := h.setStateLocked(claimed, rec.State, rec.Error)
			h.mu.Unlock()
			if saveErr != nil {
				h.changed(rec.Request.WS)
			} else if rec.State == launchWaiting {
				h.wake()
			}
			fail(w, errors.Join(err, saveErr))
			return
		}
		next := *claimed
		next.SetupStarted = st.Started
		rec = &next
	}
	if err := h.setStateLocked(rec, launchWaiting, ""); err != nil {
		h.mu.Unlock()
		if rec.State == launchLaunching {
			h.changed(rec.Request.WS)
		}
		fail(w, err)
		return
	}
	view := h.recs[rec.ID]
	h.mu.Unlock()
	h.changed(rec.Request.WS)
	h.wake()
	writeJSON(w, http.StatusAccepted, h.viewOf(view, &st))
}
