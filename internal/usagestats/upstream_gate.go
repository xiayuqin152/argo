package usagestats

import (
	"context"
	"fmt"
	"slices"
	"time"

	"loom/internal/agent/providers"
)

// UpstreamGateResponse is GET /api/upstream/gate. Burst is present while the
// configured threshold is active and during the following recovery window.
type UpstreamGateResponse struct {
	providers.UpstreamGate
	Burst *UpstreamBurst `json:"burst,omitempty"`
}

// Gate evaluates the opt-in passive admission gate. It first refreshes the
// passive index through the existing demand scan. That scan reads native
// transcripts and cache files only; it deliberately does not call Options.Runs
// (or any task/run store), so Gate remains safe when the providers queue lock
// is held (scheduled/automation/queue admission). Only a hold actually decided
// with the current thresholds may seed the following recovery window; a burst
// seen by the usage page or the Mac attention hint never changes gate state.
func (s *Service) Gate() (UpstreamGateResponse, error) {
	return s.gate(context.Background())
}

func (s *Service) gate(ctx context.Context) (UpstreamGateResponse, error) {
	limits, err := providers.LoadTaskLimits()
	if err != nil {
		return UpstreamGateResponse{}, err
	}
	if !limits.Upstream {
		// Default off stays cheap: no scan, no wait, just clear any gate state.
		s.clearUpstreamGateBurst()
		return UpstreamGateResponse{UpstreamGate: providers.UpstreamGate{Allowed: true, Mode: providers.UpstreamOpen, Limit: limits.Total}}, nil
	}
	// Admission must not decide on a pre-scan/empty index: synchronise with any
	// in-flight scan and propagate cancellation/scan errors rather than treating
	// the stale map as a successful open.
	if err := s.ensureFreshForAdmission(ctx); err != nil {
		return UpstreamGateResponse{}, err
	}
	now := s.now()
	key := upstreamGateKey(limits)
	gate := providers.UpstreamGate{Allowed: true, Mode: providers.UpstreamOpen, Limit: limits.Total}
	burst := s.upstreamBurst(limits.UpstreamHold, limits.UpstreamErrors, limits.UpstreamSessions)
	if burst != nil {
		s.rememberUpstreamBurst(burst, key)
		retryAt := burst.Latest.Add(limits.UpstreamHold)
		wait := max(0, retryAt.Sub(now))
		gate = providers.UpstreamGate{
			Allowed: false, Mode: providers.UpstreamHold, Limit: 0,
			Reason:  fmt.Sprintf("上游异常，暂缓 %s（%s；%d 个会话 %d 次）", upstreamWaitText(wait), upstreamKindLabel(burst.Kind), burst.Sessions, burst.Errors),
			WaitSec: int64(wait / time.Second), RetryAt: retryAt,
		}
	} else {
		s.mu.RLock()
		last, lastKey := s.lastUpstreamBurst, s.lastUpstreamGateKey
		if last != nil && lastKey == key && now.After(last.Latest.Add(limits.UpstreamHold)) && now.Before(last.Latest.Add(2*limits.UpstreamHold)) {
			copy := *last
			burst = &copy
			gate.Mode = providers.UpstreamRecovery
			gate.Limit = 1
			gate.Reason = "上游恢复中，后台任务限 1 个并发"
		}
		s.mu.RUnlock()
	}
	s.recordUpstreamGate(gate, burst)
	return UpstreamGateResponse{UpstreamGate: gate, Burst: burst}, nil
}

func upstreamGateKey(l providers.TaskLimits) string {
	return fmt.Sprintf("%s|%d|%d", l.UpstreamHold, l.UpstreamErrors, l.UpstreamSessions)
}

func (s *Service) rememberUpstreamBurst(burst *UpstreamBurst, key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if burst == nil {
		s.lastUpstreamBurst, s.lastUpstreamGateKey = nil, ""
		return
	}
	copy := *burst
	s.lastUpstreamBurst, s.lastUpstreamGateKey = &copy, key
}

func (s *Service) clearUpstreamGateBurst() {
	s.mu.Lock()
	s.lastUpstreamBurst, s.lastUpstreamGateKey = nil, ""
	s.mu.Unlock()
}

func upstreamWaitText(d time.Duration) string {
	d = d.Round(time.Second)
	if d < time.Minute {
		return fmt.Sprintf("%d 秒", int(d/time.Second))
	}
	return fmt.Sprintf("%d 分钟", int((d+30*time.Second)/time.Minute))
}

func (s *Service) recordUpstreamGate(gate providers.UpstreamGate, burst *UpstreamBurst) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.upstreamGateMode == gate.Mode {
		return
	}
	first := s.upstreamGateMode
	s.upstreamGateMode = gate.Mode
	if first == "" && gate.Mode == providers.UpstreamOpen {
		return
	}
	text := gate.Reason
	if gate.Mode == providers.UpstreamOpen {
		text = "上游恢复，后台任务名额已恢复"
	}
	kind := ""
	if burst != nil {
		kind = burst.Kind
	}
	s.upstreamGateEvents = append(s.upstreamGateEvents, UpstreamGateEvent{At: s.now(), Mode: gate.Mode, Kind: kind, Text: text})
	if len(s.upstreamGateEvents) > 64 {
		s.upstreamGateEvents = slices.Clone(s.upstreamGateEvents[len(s.upstreamGateEvents)-64:])
	}
}

// UpstreamTimeline returns the in-memory gate transitions in [from,to].
func (s *Service) UpstreamTimeline(from, to time.Time) []UpstreamGateEvent {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := []UpstreamGateEvent{}
	for _, e := range s.upstreamGateEvents {
		if !e.At.Before(from) && !e.At.After(to) {
			out = append(out, e)
		}
	}
	return out
}
