package server

import (
	"errors"
	"log"
	"os"
	"strings"
	"sync"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
)

const (
	defaultNativeTitlePollEvery = 500 * time.Millisecond
	defaultNativeTitleMaxWait   = 5 * time.Minute
)

type syncedNativeTitle struct {
	sessionID string
	title     string
}

type pendingNativeTitle struct {
	title    string
	oldTitle string
	gen      uint64
}

type nativeTitleSyncer struct {
	s         *Server
	pollEvery time.Duration
	maxWait   time.Duration

	mu          sync.Mutex
	pending     map[string]*pendingNativeTitle
	watching    map[string]bool
	active      map[string]int
	latestGen   map[string]uint64
	synced      map[string]syncedNativeTitle
	pendingPrev map[string][]string
	nextGen     uint64

	runLocks keyedLocks
}

func newNativeTitleSyncer(s *Server) *nativeTitleSyncer {
	return &nativeTitleSyncer{
		s:           s,
		pollEvery:   defaultNativeTitlePollEvery,
		maxWait:     defaultNativeTitleMaxWait,
		pending:     map[string]*pendingNativeTitle{},
		watching:    map[string]bool{},
		active:      map[string]int{},
		latestGen:   map[string]uint64{},
		synced:      map[string]syncedNativeTitle{},
		pendingPrev: map[string][]string{},
	}
}

func isRetryableNativeTitleErr(err error) bool {
	return errors.Is(err, providers.ErrNativeTranscriptPending) ||
		errors.Is(err, providers.ErrNativeTranscriptMidWrite)
}

func (n *nativeTitleSyncer) recordPendingPrevLocked(runID, title string) {
	clean := model.TitleLine(strings.TrimSpace(title))
	if clean == "" {
		return
	}
	for _, existing := range n.pendingPrev[runID] {
		if existing == clean {
			return
		}
	}
	n.pendingPrev[runID] = append(n.pendingPrev[runID], clean)
}

// advanceGen allocates a monotonic sync generation for runID while recording
// oldTitle for guarded clears and marking an in-flight sync caller (balanced
// by finishSync in syncManaged). It acquires only n.mu (a leaf lock) so it can
// be called under agentHub.withManifest without violating lock order.
func (n *nativeTitleSyncer) advanceGen(runID, oldTitle string, cancelPending bool) uint64 {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.nextGen++
	gen := n.nextGen
	n.latestGen[runID] = gen
	n.active[runID]++
	n.recordPendingPrevLocked(runID, oldTitle)
	if cancelPending {
		if cur := n.pending[runID]; cur != nil {
			n.recordPendingPrevLocked(runID, cur.oldTitle)
		}
		delete(n.pending, runID)
	}
	return gen
}

func (n *nativeTitleSyncer) cancel(runID string) {
	if n == nil || runID == "" {
		return
	}
	n.mu.Lock()
	delete(n.pending, runID)
	delete(n.latestGen, runID)
	delete(n.pendingPrev, runID)
	delete(n.synced, runID)
	n.mu.Unlock()
}

// dropRuns removes cached synced-title entries for evicted runs that have no
// in-flight sync, watcher, or pending delayed sync.
func (n *nativeTitleSyncer) dropRuns(runs []string) {
	if n == nil || len(runs) == 0 {
		return
	}
	n.mu.Lock()
	for _, id := range runs {
		if id == "" {
			continue
		}
		if n.active[id] == 0 && !n.watching[id] && n.pending[id] == nil {
			delete(n.synced, id)
		}
	}
	n.mu.Unlock()
}

func (n *nativeTitleSyncer) finishSync(runID string) {
	n.mu.Lock()
	if n.active[runID] <= 1 {
		delete(n.active, runID)
	} else {
		n.active[runID]--
	}
	if n.active[runID] == 0 && !n.watching[runID] && n.pending[runID] == nil {
		delete(n.latestGen, runID)
		delete(n.pendingPrev, runID)
	}
	n.mu.Unlock()
}

func (n *nativeTitleSyncer) previousTitlesForClear(runID, sessionID string) []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	var out []string
	if prevs := n.pendingPrev[runID]; len(prevs) > 0 {
		out = append(out, prevs...)
	}
	if s, ok := n.synced[runID]; ok && s.sessionID == sessionID && s.title != "" {
		out = append(out, s.title)
	}
	return out
}

func (n *nativeTitleSyncer) noteSynced(runID, sessionID, title string) {
	clean := model.TitleLine(strings.TrimSpace(title))
	n.mu.Lock()
	if clean == "" {
		delete(n.synced, runID)
	} else if sessionID != "" {
		n.synced[runID] = syncedNativeTitle{sessionID: sessionID, title: clean}
	}
	n.mu.Unlock()
}

func (s *Server) syncManagedNativeTitle(m model.Manifest, oldTitle, newTitle string, gen uint64) {
	if m.Profile.Engine != "claude" && m.Profile.Engine != "codex" {
		return
	}
	n := s.nativeTitles
	if n == nil {
		target, ok := resolveManagedNativeTitleTarget(m, oldTitle)
		if !ok {
			return
		}
		written, err := providers.WriteNativeTitle(target, newTitle)
		if err != nil && !isRetryableNativeTitleErr(err) {
			log.Printf("native title sync (%s %s): %v", m.Profile.Engine, m.ID, err)
			return
		}
		if written {
			s.afterNativeTitleWrite(m.ID, target, newTitle)
		}
		return
	}
	n.syncManaged(m, oldTitle, newTitle, gen)
}

func (n *nativeTitleSyncer) syncManaged(m model.Manifest, oldTitle, newTitle string, gen uint64) {
	runID := m.ID
	if gen == 0 {
		gen = n.advanceGen(runID, oldTitle, strings.TrimSpace(newTitle) == "")
	}
	defer n.finishSync(runID)

	unlock := n.runLocks.lock(runID)
	defer unlock()

	n.mu.Lock()
	superseded := n.latestGen[runID] != gen
	n.mu.Unlock()
	if superseded {
		return
	}

	curM, err := store.Manifest(runID)
	if err != nil {
		n.clearPendingIfCurrent(runID, gen)
		return
	}
	effectiveTitle := strings.TrimSpace(curM.Title)
	if effectiveTitle != strings.TrimSpace(newTitle) {
		n.clearPendingIfCurrent(runID, gen)
		return
	}

	target, hasSession := resolveManagedNativeTitleTarget(curM, oldTitle)
	if hasSession && effectiveTitle == "" {
		target.PreviousTitles = n.previousTitlesForClear(runID, target.SessionID)
	}
	var writeErr error
	if hasSession {
		var written bool
		written, writeErr = providers.WriteNativeTitle(target, effectiveTitle)
		if writeErr == nil {
			n.noteSynced(runID, target.SessionID, effectiveTitle)
			if written {
				n.s.afterNativeTitleWrite(runID, target, effectiveTitle)
			}
			n.clearPendingIfCurrent(runID, gen)
			return
		}
		if !isRetryableNativeTitleErr(writeErr) {
			log.Printf("native title sync (%s %s): %v", curM.Profile.Engine, runID, writeErr)
			n.clearPendingIfCurrent(runID, gen)
			return
		}
	}

	midWrite := errors.Is(writeErr, providers.ErrNativeTranscriptMidWrite)
	// Transcript is pending, mid-write, or no session ID has been bound yet.
	if effectiveTitle == "" && !midWrite {
		n.noteSynced(runID, "", "")
		n.clearPendingIfCurrent(runID, gen)
		return
	}
	if !midWrite && !n.s.isManagedRunLive(curM) {
		n.clearPendingIfCurrent(runID, gen)
		return
	}

	n.mu.Lock()
	if n.latestGen[runID] != gen {
		n.mu.Unlock()
		return
	}
	n.pending[runID] = &pendingNativeTitle{
		title:    effectiveTitle,
		oldTitle: oldTitle,
		gen:      gen,
	}
	startWatcher := !n.watching[runID]
	if startWatcher {
		n.watching[runID] = true
	}
	n.mu.Unlock()

	if startWatcher {
		if !n.s.goBG(func() { n.watchRun(runID) }) {
			n.mu.Lock()
			delete(n.watching, runID)
			if cur := n.pending[runID]; cur != nil && cur.gen == gen {
				delete(n.pending, runID)
			}
			n.mu.Unlock()
		}
	}
}

func (n *nativeTitleSyncer) clearPendingIfCurrent(runID string, gen uint64) {
	n.mu.Lock()
	if n.latestGen[runID] == gen {
		delete(n.pending, runID)
		delete(n.pendingPrev, runID)
	}
	n.mu.Unlock()
}

func (n *nativeTitleSyncer) finishWatch(runID string, gen uint64) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	if cur := n.pending[runID]; cur != nil && cur.gen != gen {
		return false
	}
	delete(n.pending, runID)
	delete(n.watching, runID)
	if n.active[runID] == 0 {
		delete(n.latestGen, runID)
		delete(n.pendingPrev, runID)
	}
	return true
}

func (n *nativeTitleSyncer) watchRun(runID string) {
	deadline := time.Now().Add(n.maxWait)
	for {
		if !n.s.sleep(n.pollEvery) {
			n.mu.Lock()
			delete(n.pending, runID)
			delete(n.watching, runID)
			if n.active[runID] == 0 {
				delete(n.latestGen, runID)
				delete(n.pendingPrev, runID)
			}
			n.mu.Unlock()
			return
		}

		n.mu.Lock()
		ent := n.pending[runID]
		if ent == nil {
			delete(n.watching, runID)
			if n.active[runID] == 0 {
				delete(n.latestGen, runID)
				delete(n.pendingPrev, runID)
			}
			n.mu.Unlock()
			return
		}
		wanted := *ent
		n.mu.Unlock()

		ended := !n.s.isManagedRunLive(model.Manifest{ID: runID})

		unlock := n.runLocks.lock(runID)

		n.mu.Lock()
		superseded := n.latestGen[runID] != wanted.gen
		n.mu.Unlock()
		if superseded {
			unlock()
			deadline = time.Now().Add(n.maxWait)
			continue
		}

		curM, err := store.Manifest(runID)
		if err != nil {
			unlock()
			if errors.Is(err, os.ErrNotExist) {
				if n.finishWatch(runID, wanted.gen) {
					return
				}
				deadline = time.Now().Add(n.maxWait)
				continue
			}
			if ended || time.Now().After(deadline) {
				if n.finishWatch(runID, wanted.gen) {
					return
				}
				deadline = time.Now().Add(n.maxWait)
			}
			continue
		}
		effectiveTitle := strings.TrimSpace(curM.Title)
		if effectiveTitle != strings.TrimSpace(wanted.title) {
			unlock()
			if n.finishWatch(runID, wanted.gen) {
				return
			}
			deadline = time.Now().Add(n.maxWait)
			continue
		}

		target, hasSession := resolveManagedNativeTitleTarget(curM, wanted.oldTitle)
		if hasSession && effectiveTitle == "" {
			target.PreviousTitles = n.previousTitlesForClear(runID, target.SessionID)
		}
		var werr error
		if hasSession {
			var written bool
			written, werr = providers.WriteNativeTitle(target, effectiveTitle)
			if werr == nil {
				n.noteSynced(runID, target.SessionID, effectiveTitle)
				if written {
					n.s.afterNativeTitleWrite(runID, target, effectiveTitle)
				}
				unlock()
				if n.finishWatch(runID, wanted.gen) {
					return
				}
				deadline = time.Now().Add(n.maxWait)
				continue
			}
			if !isRetryableNativeTitleErr(werr) || (effectiveTitle == "" && errors.Is(werr, providers.ErrNativeTranscriptPending)) {
				if !errors.Is(werr, providers.ErrNativeTranscriptPending) {
					log.Printf("native title delayed sync (%s %s): %v", curM.Profile.Engine, runID, werr)
				}
				unlock()
				if n.finishWatch(runID, wanted.gen) {
					return
				}
				deadline = time.Now().Add(n.maxWait)
				continue
			}
		}
		unlock()

		midWrite := errors.Is(werr, providers.ErrNativeTranscriptMidWrite)
		if (!midWrite && (ended || effectiveTitle == "")) || time.Now().After(deadline) {
			if n.finishWatch(runID, wanted.gen) {
				return
			}
			deadline = time.Now().Add(n.maxWait)
		}
	}
}

func (s *Server) syncUnmanagedNativeTitle(info ptyd.Info, oldTitle, newTitle string) {
	var ms providers.ManualSession
	useHistory := true
	if info.Alive && info.PID > 0 {
		engine, _, _, bound, ok := s.bindUnmanagedSession(info, false)
		if ok {
			if bound.ProcessStart != "" && providers.ProcessStart(bound.PID) != bound.ProcessStart {
				return
			}
			ms = bound
			useHistory = false
		} else if engine != "" {
			// A live foreground CLI is present but not bound yet; never fall
			// back to an older session while it is starting.
			return
		}
	}
	if useHistory {
		// No live CLI binding: the manual CLI exited (possibly the shell is
		// still open). Use the preserved proven history so renaming or
		// clearing the tab still updates the native title record.
		history, ok := s.lastManualSession(info.ID)
		if !ok || !history.follows(endedAgentOf(info)) {
			return
		}
		ms = history.ManualSession
	}
	if (ms.Engine != "claude" && ms.Engine != "codex") || ms.ID == "" {
		return
	}
	home := ms.NativeHome()
	if home == "" {
		return
	}
	target := providers.NativeTitleTarget{
		Engine:        ms.Engine,
		NativeHome:    home,
		SessionID:     ms.ID,
		Transcript:    ms.Transcript,
		CWD:           ms.CWD,
		PreviousTitle: oldTitle,
	}
	written, err := providers.WriteNativeTitle(target, strings.TrimSpace(newTitle))
	if err != nil {
		if !errors.Is(err, providers.ErrNativeTranscriptPending) {
			log.Printf("native title sync (unmanaged %s %s): %v", ms.Engine, info.ID, err)
		}
		return
	}
	if written {
		s.notifySessionsNativeTitle(target)
	}
}

func (s *Server) afterNativeTitleWrite(runID string, target providers.NativeTitleTarget, title string) {
	if s.agents != nil {
		s.agents.invalidateSnapshot(runID, target.Engine, target.SessionID, title)
	}
	s.notifySessionsNativeTitle(target)
}

func (s *Server) notifySessionsNativeTitle(target providers.NativeTitleTarget) {
	if s.sessions == nil {
		return
	}
	transcript := target.Transcript
	if target.Engine == "claude" && transcript == "" && target.CWD != "" && target.NativeHome != "" && target.SessionID != "" {
		transcript = providers.ClaudeTranscriptPath(target.NativeHome, target.CWD, target.SessionID)
	}
	s.sessions.SyncNativeTitle(s.ctx, target.Engine, target.NativeHome, target.SessionID, transcript)
}

func resolveManagedNativeTitleTarget(m model.Manifest, oldTitle string) (providers.NativeTitleTarget, bool) {
	engine := m.Profile.Engine
	if engine != "claude" && engine != "codex" {
		return providers.NativeTitleTarget{}, false
	}
	b, err := providers.ReadBinding(m.ID)
	if errors.Is(err, os.ErrNotExist) {
		b = providers.Binding{SessionID: m.RootSessionID, Transcript: m.Transcript}
	} else if err != nil {
		return providers.NativeTitleTarget{}, false
	}
	b.SessionID = strings.TrimSpace(b.SessionID)
	b.Transcript = strings.TrimSpace(b.Transcript)
	if b.Transcript == "" && b.SessionID == strings.TrimSpace(m.RootSessionID) {
		b.Transcript = strings.TrimSpace(m.Transcript)
	}
	if engine == "codex" {
		b = providers.LiveCodexBindingFor(m, b)
	}
	if b.SessionID == "" {
		return providers.NativeTitleTarget{}, false
	}
	home := providers.RunSessionHomeFor(m, b)
	if home == "" {
		return providers.NativeTitleTarget{}, false
	}
	if engine == "claude" && b.Transcript != "" {
		if _, err := os.Stat(b.Transcript); errors.Is(err, os.ErrNotExist) {
			if resolved := providers.ClaudeTranscriptPath(home, m.CWD, b.SessionID); resolved != "" && resolved != b.Transcript {
				if _, rerr := os.Stat(resolved); rerr == nil {
					b.Transcript = resolved
				}
			}
		}
	}
	return providers.NativeTitleTarget{
		Engine:        engine,
		NativeHome:    home,
		SessionID:     b.SessionID,
		Transcript:    b.Transcript,
		CWD:           m.CWD,
		PreviousTitle: oldTitle,
	}, true
}

func managedRunExited(m model.Manifest) bool {
	rt, err := store.ReadLaunchRuntime(m)
	if err != nil {
		return false
	}
	return !rt.EndTime().IsZero()
}

func (s *Server) isManagedRunLive(m model.Manifest) bool {
	if _, restarting := s.restarting.Load(m.ID); restarting {
		return true
	}
	if cur, err := store.Manifest(m.ID); err == nil {
		m = cur
	}
	if !managedRunExited(m) {
		if s.PTY != nil {
			if info, err := s.agentTerminal(m.ID); err == nil && info.Alive {
				meta := agentOf(info)
				if meta == nil || meta.Launch == "" || m.LaunchID == "" || meta.Launch == m.LaunchID {
					return true
				}
			}
		}
		if rt, err := store.ReadLaunchRuntime(m); err == nil && rt.EndTime().IsZero() && providers.RunProcessAlive(m.ID) {
			return true
		}
	}
	_, restarting := s.restarting.Load(m.ID)
	return restarting
}
