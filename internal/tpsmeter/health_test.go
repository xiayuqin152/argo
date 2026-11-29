package tpsmeter

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// FT16-01: a failed calibration sample warns; a retry samples at once, out of
// the usual cadence, and a good page ends the warning. Switching the source
// off ends it too.
func TestGatewayFailureWarnsAndRetryClears(t *testing.T) {
	fake := &fakeGateway{t: t, pages: []func(http.ResponseWriter){
		func(w http.ResponseWriter) { w.WriteHeader(http.StatusBadGateway) },
		func(w http.ResponseWriter) { w.WriteHeader(http.StatusBadGateway) },
		func(w http.ResponseWriter) { _, _ = w.Write([]byte(metricsPage(100, 50, 4, 20, 4))) },
	}}
	srv := httptest.NewServer(fake)
	defer srv.Close()
	now := time.Unix(1_800_000_000, 0)
	g := NewGateway(GatewaySettings{MetricsURL: srv.URL + "/metrics"}, srv.Client(), func() time.Time { return now })
	changed := 0
	g.HealthChanged = func() { g.HealthWarnings(); changed++ } // like the board

	g.Speeds(context.Background())
	w := g.HealthWarnings()
	if len(w) != 1 || w[0].Key != "gateway" || w[0].Settings != "agent" || w[0].Retry == "" || !strings.Contains(w[0].Message, "HTTP 502") || changed != 1 {
		t.Fatalf("warning = %+v (changed %d)", w, changed)
	}
	// Within the cadence a view does not fetch again; a retry does.
	g.Speeds(context.Background())
	if fake.hits.Load() != 1 {
		t.Fatalf("hits = %d", fake.hits.Load())
	}
	if err := g.RetryHealth("gateway"); err == nil || len(g.HealthWarnings()) != 1 || changed != 1 {
		t.Fatalf("failed retry: %v %+v (changed %d)", err, g.HealthWarnings(), changed)
	}
	if err := g.RetryHealth("gateway"); err != nil || len(g.HealthWarnings()) != 0 || changed != 2 {
		t.Fatalf("good retry: %v %+v (changed %d)", err, g.HealthWarnings(), changed)
	}

	fake.pages = append(fake.pages, func(w http.ResponseWriter) { w.WriteHeader(http.StatusBadGateway) })
	now = now.Add(time.Hour)
	g.Speeds(context.Background())
	g.SetSettings(GatewaySettings{})
	if len(g.HealthWarnings()) != 0 || changed != 4 {
		t.Fatalf("source off: %+v (changed %d)", g.HealthWarnings(), changed)
	}
}
