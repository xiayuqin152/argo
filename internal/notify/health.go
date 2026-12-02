package notify

import (
	"fmt"

	"loom/internal/health"
)

// deliveryKey is what a target's failures are counted against: where and how
// it sends. Renaming a target or changing its events keeps the count.
func deliveryKey(t Target) string {
	if isPush(t) {
		return eventIdentity("notify-delivery", t.ID)
	}
	return eventIdentity("notify-delivery", t.Kind, t.URL, t.Secret)
}

// HealthWarnings lists the enabled targets whose last FailWarnAfter or more
// messages failed in a row with their current delivery settings.
func (s *Service) HealthWarnings() []health.Warning {
	s.mu.RLock()
	targets := append([]Target{}, s.cfg.Targets...)
	s.mu.RUnlock()
	var out []health.Warning
	for _, t := range targets {
		if !t.Enabled || isPush(t) {
			continue
		}
		rt := s.runtimeIfPresent(t.ID)
		if rt == nil {
			continue
		}
		rt.mu.Lock()
		fails, key, last := rt.fails, rt.failKey, rt.lastError
		rt.mu.Unlock()
		if fails < FailWarnAfter || key != deliveryKey(t) {
			continue
		}
		out = append(out, health.Warning{
			Key:      t.ID,
			Message:  fmt.Sprintf("通知目标「%s」连续 %d 次发送失败：%s", t.Name, fails, last),
			Retry:    "发一条测试消息",
			Settings: "notify",
		})
	}
	return out
}

// RetryHealth sends one test message to the target; its result is recorded
// like any other message, so a success ends the warning.
func (s *Service) RetryHealth(key string) error {
	_, err := s.Test(key)
	return err
}
