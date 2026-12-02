package digest

import (
	"errors"

	"loom/internal/health"
)

func (s *Service) healthChanged() {
	if s.opts.HealthChanged != nil {
		s.opts.HealthChanged()
	}
}

// HealthWarnings reports the last daily review that was not delivered while
// the review is on. A later successful send (scheduled or 「立即发送」), an
// empty day that is skipped by choice, or turning the review off ends it.
func (s *Service) HealthWarnings() []health.Warning {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.cfg.Enabled || s.state.LastOK || s.state.LastError == "" || s.state.LastSentAt == nil {
		return nil
	}
	return []health.Warning{{
		Key:      "daily",
		Message:  "每日回顾最近一次发送失败：" + s.state.LastError,
		Retry:    "重新发送这一期回顾",
		Settings: "notify",
	}}
}

// RetryHealth sends the review of the last scheduled round again: the day of
// its plan up to the plan time (today so far when no round was scheduled yet,
// i.e. only a manual send failed).
func (s *Service) RetryHealth(key string) error {
	if len(s.HealthWarnings()) == 0 {
		return health.ErrResolved
	}
	loc := s.loc()
	s.mu.Lock()
	w := Today(s.opts.Now(), loc)
	if p := s.state.LastSentPlan; p != nil {
		w = Window{From: startOfLocalDay(*p, loc), To: p.In(loc), Loc: loc}
	}
	s.mu.Unlock()
	resp, err := s.SendNow(nil, w, "")
	if err != nil {
		return err
	}
	if resp.Skipped == "empty" {
		// Nothing to send and the user chose to skip empty days: the round
		// is settled the way the scheduler settles it.
		s.mu.Lock()
		s.state.LastOK, s.state.LastError, s.state.LastResults = true, "", nil
		err = s.persistStateLocked()
		s.mu.Unlock()
		s.healthChanged()
		return err
	}
	if ok, text := deliveryOutcome(resp.Results); !ok {
		return errors.New(text)
	}
	return nil
}
