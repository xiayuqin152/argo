package checkpoints

import (
	"errors"
	"time"

	"loom/internal/workspace"
)

// Attach connects the automatic trigger to the server's existing Agent state
// event stream. register subscribes a callback and returns its stop function.
// The subscription exists only while the automatic switch is on, so Argo does
// not run an extra scanner for a disabled feature.
func (s *Service) Attach(register func(func(ws, run, state string, at time.Time)) func()) {
	s.attachMu.Lock()
	s.attach = register
	s.attachMu.Unlock()
	s.syncAuto()
}

// syncAuto starts or stops the Agent state subscription to match the setting.
func (s *Service) syncAuto() {
	on := s.autoEnabled()
	s.attachMu.Lock()
	defer s.attachMu.Unlock()
	if on && s.attach != nil && s.stopWatch == nil {
		s.stopWatch = s.attach(func(ws, run, state string, _ time.Time) { s.ObserveAgent(ws, run, state) })
		s.autoOn = true
	}
	if !on && s.stopWatch != nil {
		s.stopWatch()
		s.stopWatch = nil
		s.autoOn = false
	}
}

// Close stops the subscription and the automatic worker (tests and daemon
// shutdown). It is idempotent.
func (s *Service) Close() {
	s.attachMu.Lock()
	if s.stopWatch != nil {
		s.stopWatch()
		s.stopWatch = nil
	}
	s.attachMu.Unlock()
	s.autoMu.Lock()
	if !s.autoClosed {
		s.autoClosed = true
		close(s.autoDone)
	}
	s.autoMu.Unlock()
}

// autoJob is one queued automatic checkpoint: the workspace and the Agent
// run whose transition into working asked for it.
type autoJob struct{ ws, run string }

func autoKey(ws, run string) string { return ws + "\x00" + run }

// ObserveAgent is the only automatic-trigger entry point. The server calls it
// with the state events it already derives from managed Agent terminals
// (working | waiting | done | error, "" when the run went away). Every
// transition into working queues one background checkpoint for that run:
// from done (a new turn), from waiting/error (the Agent goes on after the
// user answered or after a retry) and from an unknown state (loomd just
// started or the switch was just turned on while the Agent works). One run
// gets at most one per minimum interval, so a second Agent starting in the
// same workspace still gets its own. The call never blocks terminal input or
// an HTTP request. After Close it does nothing.
func (s *Service) ObserveAgent(ws, run, state string) {
	if ws == "" || run == "" {
		return
	}
	s.autoMu.Lock()
	defer s.autoMu.Unlock()
	if s.autoClosed {
		return
	}
	key := autoKey(ws, run)
	if state != "working" {
		if state == "" {
			delete(s.seenAgents, run)
			delete(s.lastAuto, key)
		} else {
			s.seenAgents[run] = state
		}
		return
	}
	prev, seen := s.seenAgents[run]
	s.seenAgents[run] = "working"
	if seen && prev == "working" {
		return
	}
	if !s.autoEnabled() {
		return
	}
	now := s.now()
	if last, ok := s.lastAuto[key]; ok && now.Sub(last) < s.minInterval {
		return
	}
	if s.pending[key] {
		return
	}
	s.autoWorker.Do(func() { go s.autoLoop() })
	select {
	case s.autoChain <- autoJob{ws: ws, run: run}:
		s.lastAuto[key] = now
		s.pending[key] = true
	default:
		// The queue is full: mark the interval anyway so a burst cannot turn
		// into a retry loop.
		s.lastAuto[key] = now
	}
}

func (s *Service) autoLoop() {
	for {
		select {
		case job := <-s.autoChain:
			s.autoMu.Lock()
			delete(s.pending, autoKey(job.ws, job.run))
			closed := s.autoClosed
			s.autoMu.Unlock()
			if closed || !s.autoEnabled() {
				continue
			}
			origin := Origin{Run: job.run}
			if s.agentInfo != nil {
				if info, ok := s.agentInfo(job.run); ok {
					origin.AgentInfo = info
				}
			}
			_, err := s.CreateFor(job.ws, TriggerAuto, "", "", origin)
			s.recordAuto(job.ws, job.run, err)
		case <-s.autoDone:
			return
		}
	}
}

// recordAuto keeps only the latest failure per workspace, with the run that
// asked for it (「重试」 redoes that run's checkpoint); success clears it.
func (s *Service) recordAuto(ws, run string, err error) {
	s.mu.Lock()
	defer s.healthChanged()
	defer s.mu.Unlock()
	if s.settings.AutoErrors == nil {
		s.settings.AutoErrors = map[string]AutoError{}
	}
	if err == nil {
		if _, ok := s.settings.AutoErrors[ws]; !ok {
			return
		}
		delete(s.settings.AutoErrors, ws)
	} else if errors.Is(err, workspace.ErrNotFound) {
		// The workspace was deleted while this automatic snapshot waited.
		// Do not leave a failure row for a workspace that no longer exists.
		if _, ok := s.settings.AutoErrors[ws]; !ok {
			return
		}
		delete(s.settings.AutoErrors, ws)
	} else {
		s.settings.AutoErrors[ws] = AutoError{At: s.now().UTC(), Message: err.Error(), Run: run}
	}
	_ = s.saveSettingsLocked()
}
