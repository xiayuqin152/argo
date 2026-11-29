package tpsmeter

import (
	"context"
	"time"

	"loom/internal/health"
)

// HealthWarnings reports a calibration source whose last sample failed. The
// gateway is sampled only while the TPS view asks for it, so the warning
// stays until the next sample or a retry.
func (g *Gateway) HealthWarnings() []health.Warning {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.settings.MetricsURL == "" || g.err == "" {
		return nil
	}
	return []health.Warning{{
		Key:      "gateway",
		Message:  "TPS 校准源 " + hostOf(g.settings.MetricsURL) + " 采样失败：" + g.err,
		Retry:    "立即重新采样",
		Settings: "agent",
	}}
}

// RetryHealth samples the configured source now, outside the usual cadence.
func (g *Gateway) RetryHealth(string) error {
	g.mu.Lock()
	src := g.settings.MetricsURL
	g.last = g.now()
	g.mu.Unlock()
	if src == "" {
		return health.ErrResolved
	}
	ctx, cancel := context.WithTimeout(context.Background(), gatewayTimeout+time.Second)
	defer cancel()
	return g.sample(ctx, src)
}
