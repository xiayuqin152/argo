package tpsmeter

import (
	"net/http"
	"strings"
	"testing"
)

// FT16-01: a failed calibration sample warns; a retry samples at once, out of
// the usual cadence, and a good page ends the warning. Switching the source
// off ends it too.
func TestGatewayFailureWarnsAndRetryClears(t *testing.T) {
	fake, g, c := newFake(t, status(http.StatusBadGateway), status(http.StatusBadGateway),
		page(metricsPage(100, 50, 4, 20, 4)), status(http.StatusBadGateway))
	changed := 0
	g.HealthChanged = func() { g.HealthWarnings(); changed++ } // like the board

	g.Speeds(t.Context())
	w := g.HealthWarnings()
	if len(w) != 1 || w[0].Key != "gateway" || w[0].Settings != "agent" || w[0].Retry == "" || !strings.Contains(w[0].Message, "HTTP 502") || changed != 1 {
		t.Fatalf("warning = %+v (changed %d)", w, changed)
	}
	// Within the cadence a view does not fetch again; a retry does.
	g.Speeds(t.Context())
	if fake.hits.Load() != 1 {
		t.Fatalf("hits = %d", fake.hits.Load())
	}
	if err := g.RetryHealth("gateway"); err == nil || len(g.HealthWarnings()) != 1 || changed != 1 {
		t.Fatalf("failed retry: %v %+v (changed %d)", err, g.HealthWarnings(), changed)
	}
	if err := g.RetryHealth("gateway"); err != nil || len(g.HealthWarnings()) != 0 || changed != 2 {
		t.Fatalf("good retry: %v %+v (changed %d)", err, g.HealthWarnings(), changed)
	}

	c.set(at(3600))
	g.Speeds(t.Context())
	g.SetSettings(GatewaySettings{})
	if len(g.HealthWarnings()) != 0 || changed != 4 {
		t.Fatalf("source off: %+v (changed %d)", g.HealthWarnings(), changed)
	}
}
