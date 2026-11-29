package checkpoints

import (
	"fmt"

	"loom/internal/health"
)

func (s *Service) healthChanged() {
	if s.onHealth != nil {
		s.onHealth()
	}
}

// HealthWarnings lists the workspaces whose last automatic checkpoint failed
// while the automatic switch is on. With the switch off nothing is promised,
// so nothing is warned.
func (s *Service) HealthWarnings() []health.Warning {
	s.mu.Lock()
	on := s.settings.Auto
	errs := make(map[string]AutoError, len(s.settings.AutoErrors))
	for ws, e := range s.settings.AutoErrors {
		errs[ws] = e
	}
	s.mu.Unlock()
	if !on {
		return nil
	}
	var out []health.Warning
	for ws, e := range errs {
		name := ws
		if w, err := s.ws.Get(ws); err == nil {
			name = w.Name
		}
		out = append(out, health.Warning{
			Key:      ws,
			Message:  fmt.Sprintf("工作区「%s」的自动检查点创建失败：%s", name, e.Message),
			Retry:    "立即再创建一次",
			Settings: "agent",
		})
	}
	return out
}

// RetryHealth creates the failed automatic checkpoint once, for the same run,
// and records the result like the automatic worker does.
func (s *Service) RetryHealth(ws string) error {
	s.mu.Lock()
	e, ok := s.settings.AutoErrors[ws]
	on := s.settings.Auto
	s.mu.Unlock()
	if !ok || !on {
		return health.ErrResolved
	}
	origin := Origin{Run: e.Run}
	if e.Run != "" && s.agentInfo != nil {
		if info, ok := s.agentInfo(e.Run); ok {
			origin.AgentInfo = info
		}
	}
	_, err := s.CreateFor(ws, TriggerAuto, "", "", origin)
	s.recordAuto(ws, e.Run, err)
	return err
}
