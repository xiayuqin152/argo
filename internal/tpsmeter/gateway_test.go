package tpsmeter

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"loom/internal/configfile"
)

// metricsPage renders the 模型网关 families the calibration reads, in the
// deployed gateway's shape (checked against its live /metrics once, U163):
// per model and connection type, plus families it must ignore.
func metricsPage(out, dur, durN, ttft, ttftN float64) string {
	return fmt.Sprintf(`# HELP modelgw_tokens_total Tokens processed by the gateway.
# TYPE modelgw_tokens_total counter
modelgw_tokens_total{model="kiro/claude-opus-5-5",provider="kiro",type="output"} %g
modelgw_tokens_total{model="kiro/claude-opus-5-5",provider="kiro",type="input"} 999999
modelgw_api_key_tokens_total{api_key="default",type="output"} 777777
modelgw_request_duration_seconds_bucket{connection_type="sse",model="kiro/claude-opus-5-5",provider="kiro",le="+Inf"} 1
modelgw_request_duration_seconds_sum{connection_type="sse",model="kiro/claude-opus-5-5",provider="kiro"} %g
modelgw_request_duration_seconds_count{connection_type="sse",model="kiro/claude-opus-5-5",provider="kiro"} %g
modelgw_request_duration_seconds_sum{connection_type="http",model="kiro/claude-opus-5-5",provider="kiro"} 1
modelgw_request_duration_seconds_count{connection_type="http",model="kiro/claude-opus-5-5",provider="kiro"} 1
modelgw_time_to_first_token_seconds_sum{connection_type="sse",model="kiro/claude-opus-5-5",provider="kiro"} %g
modelgw_time_to_first_token_seconds_count{connection_type="sse",model="kiro/claude-opus-5-5",provider="kiro"} %g
`, out, dur, durN, ttft, ttftN)
}

func TestParseMetrics(t *testing.T) {
	got, err := parseMetrics(strings.NewReader(metricsPage(100, 50, 4, 20, 4) +
		`modelgw_tokens_total{model="a\"b,c",type="output"} 7 1730000000000
modelgw_tokens_total{model="broken",type="output"
`))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]modelCounters{
		// The http series adds 1 s and 1 request to the sse series.
		"kiro/claude-opus-5-5": {output: 100, duration: 51, durationCount: 5, firstToken: 20, firstTokenCount: 4},
		`a"b,c`:                {output: 7},
	}
	if len(got) != len(want) {
		t.Fatalf("models: %+v", got)
	}
	for k, v := range want {
		if got[k] != v {
			t.Fatalf("%s = %+v, want %+v", k, got[k], v)
		}
	}
	if _, err := parseMetrics(strings.NewReader("# HELP go_goroutines\ngo_goroutines 12\n")); err == nil {
		t.Fatal("a page without 模型网关 families was accepted")
	}
}

const fakeMetricsURL = "http://gateway.test/metrics"

// fakeGateway serves scripted metrics responses through the real HTTP client
// without opening a socket.
type fakeGateway struct {
	t     *testing.T
	pages []func(http.ResponseWriter)
	hits  atomic.Int32
}

func (f *fakeGateway) RoundTrip(r *http.Request) (*http.Response, error) {
	if err := r.Context().Err(); err != nil {
		return nil, err
	}
	n := int(f.hits.Add(1))
	if r.Method != http.MethodGet || r.URL.String() != fakeMetricsURL || r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
		f.t.Errorf("unexpected request %s %s auth=%q", r.Method, r.URL, r.Header.Get("Authorization"))
	}
	w := httptest.NewRecorder()
	if n > len(f.pages) {
		f.t.Errorf("unexpected fetch %d", n)
		w.WriteHeader(http.StatusInternalServerError)
	} else {
		f.pages[n-1](w)
	}
	return w.Result(), nil
}

func page(body string) func(http.ResponseWriter) {
	return func(w http.ResponseWriter) { fmt.Fprint(w, body) }
}

func status(code int) func(http.ResponseWriter) {
	return func(w http.ResponseWriter) { w.WriteHeader(code) }
}

func newFake(t *testing.T, pages ...func(http.ResponseWriter)) (*fakeGateway, *Gateway, *clock) {
	f := &fakeGateway{t: t, pages: pages}
	c := newClock(t0)
	g := NewGateway(GatewaySettings{MetricsURL: fakeMetricsURL}, nil, c.now)
	g.client.Transport = f
	return f, g, c
}

// Two samples 10 s or more apart give Δoutput ÷ (Δduration − Δfirst token);
// reads in between do not fetch.
func TestGatewaySpeedFromTwoSamples(t *testing.T) {
	f, g, c := newFake(t, page(metricsPage(1000, 100, 10, 40, 10)), page(metricsPage(1600, 130, 13, 50, 13)))
	if s := g.Speeds(t.Context()); s == nil || !s.Sampling || len(s.Speeds) != 0 || s.Error != "" {
		t.Fatalf("first: %+v", s)
	}
	c.set(at(5))
	g.Speeds(t.Context())
	if f.hits.Load() != 1 {
		t.Fatalf("fetched %d times within %v", f.hits.Load(), gatewayEvery)
	}
	c.set(at(10))
	s := g.Speeds(t.Context())
	// Δout 600, Δdur 30, Δttft 10 → 30 t/s generating, 20 end to end.
	if len(s.Speeds) != 1 || s.Window != 10 || s.Sampling {
		t.Fatalf("speeds: %+v", s)
	}
	if got := s.Speeds[0]; got.Model != "kiro/claude-opus-5-5" || got.Generation != 30 || got.EndToEnd != 20 || got.Requests != 3 || got.Partial {
		t.Fatalf("speed: %+v", got)
	}
}

// A request without a first token (failed, not streamed) marks the speed
// partial.
func TestGatewaySpeedPartial(t *testing.T) {
	_, g, c := newFake(t, page(metricsPage(1000, 100, 10, 40, 10)), page(metricsPage(1600, 130, 13, 50, 12)))
	g.Speeds(t.Context())
	c.set(at(10))
	if s := g.Speeds(t.Context()); len(s.Speeds) != 1 || !s.Speeds[0].Partial {
		t.Fatalf("speeds: %+v", s)
	}
}

// A failed fetch (error status, redirect elsewhere, non-模型网关 page) is
// reported, adds no sample and is retried on the next due read; a restart
// (counters went down) starts sampling over.
func TestGatewayFailuresRetryWithoutResidue(t *testing.T) {
	elsewhere := func(w http.ResponseWriter) {
		w.Header().Set("Location", "/elsewhere") // followed, the fake fails the test
		w.WriteHeader(http.StatusFound)
	}
	f, g, c := newFake(t,
		status(http.StatusInternalServerError), elsewhere, page("go_goroutines 3\n"),
		page(metricsPage(1000, 100, 10, 40, 10)), page(metricsPage(1600, 130, 13, 50, 13)),
		page(metricsPage(10, 1, 1, 0.5, 1)))
	for i, want := range []string{"HTTP 500", "HTTP 302", "没有 modelgw_tokens_total"} {
		c.set(at(float64(10 * i)))
		s := g.Speeds(t.Context())
		if !strings.Contains(s.Error, want) || s.Sampling || len(g.samples) != 0 {
			t.Fatalf("failure %d: %+v (samples %d)", i, s, len(g.samples))
		}
	}
	c.set(at(30))
	if s := g.Speeds(t.Context()); s.Error != "" || !s.Sampling {
		t.Fatalf("recovered: %+v", s)
	}
	c.set(at(40))
	if s := g.Speeds(t.Context()); len(s.Speeds) != 1 {
		t.Fatalf("after two good samples: %+v", s)
	}
	c.set(at(50))
	if s := g.Speeds(t.Context()); !s.Sampling || len(g.samples) != 1 {
		t.Fatalf("after restart: %+v", s)
	}
	if f.hits.Load() != 6 {
		t.Fatalf("fetches: %d", f.hits.Load())
	}
}

// The setting: validated, stored in Argo's config.json next to other keys,
// returned by GET, and the history carries the calibration only when on.
func TestGatewaySettingsEndpoints(t *testing.T) {
	for _, tc := range []struct {
		url string
		ok  bool
	}{
		{"", true}, {"http://192.0.2.1:9001/metrics", true}, {"https://gw.example/metrics", true},
		{"ftp://gw/metrics", false}, {"/metrics", false}, {"http://admin:secret@gw/metrics", false},
	} {
		if err := (GatewaySettings{MetricsURL: tc.url}).Validate(); (err == nil) != tc.ok {
			t.Errorf("Validate(%q) = %v", tc.url, err)
		}
	}
	if err := configfile.Update(func(cfg map[string]json.RawMessage) error {
		cfg["other"] = json.RawMessage(`{"keep":true}`)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	r := newRig(t, time.Second)
	gw := NewGateway(GatewaySettings{}, nil, r.clock.now)
	gw.client.Transport = &fakeGateway{t: t, pages: []func(http.ResponseWriter){page(metricsPage(1, 1, 1, 0, 1))}}
	r.svc.opts.Gateway = gw
	mux := http.NewServeMux()
	r.svc.Register(mux)
	call := func(method, body string) (int, string) {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(method, "/api/tps/settings", strings.NewReader(body)))
		return rec.Code, rec.Body.String()
	}
	if h := r.svc.History(t.Context(), HistoryQuery{Range: 15 * time.Minute, Step: time.Second}); h.Gateway != nil {
		t.Fatal("calibration on by default")
	}
	if code, body := call("PUT", `{"gatewayMetricsURL":"http://u:p@gw/metrics"}`); code != http.StatusBadRequest || !strings.Contains(body, "不能包含账号") {
		t.Fatalf("bad PUT: %d %s", code, body)
	}
	want := fakeMetricsURL
	if code, body := call("PUT", `{"gatewayMetricsURL":" `+want+` "}`); code != http.StatusOK {
		t.Fatalf("PUT: %d %s", code, body)
	}
	if code, body := call("GET", ""); code != http.StatusOK || !strings.Contains(body, want) {
		t.Fatalf("GET: %d %s", code, body)
	}
	cfg, _, err := configfile.Read()
	var other struct{ Keep bool }
	json.Unmarshal(cfg["other"], &other)
	if err != nil || !strings.Contains(string(cfg["tps"]), want) || !other.Keep {
		t.Fatalf("config: %v %s %s", err, cfg["tps"], cfg["other"])
	}
	if loaded, err := LoadGatewaySettings(); err != nil || loaded.MetricsURL != want {
		t.Fatalf("load: %+v %v", loaded, err)
	}
	if h := r.svc.History(t.Context(), HistoryQuery{Range: 15 * time.Minute, Step: time.Second}); h.Gateway == nil || !h.Gateway.Sampling {
		t.Fatalf("history gateway: %+v", h.Gateway)
	}
	if code, _ := call("PUT", `{"gatewayMetricsURL":""}`); code != http.StatusOK || gw.Settings().MetricsURL != "" || len(gw.samples) != 0 {
		t.Fatalf("turning off: %d %+v", code, gw.samples)
	}
}

// reasoningPage is one model per 模型网关 token semantic, each with
// reasoning tokens recorded (BG197-01): the Gemini family (separate
// reasoning) keeps them outside output, subset and independent providers
// inside, an unclassified provider leaves it unknown.
func reasoningPage(k float64) string {
	var b strings.Builder
	for _, m := range []struct{ provider, model string }{
		{"gemini", "gemini-3.8-flash"}, {"codex", "gpt-6.1"}, {"claude", "claude-opus-5-5"}, {"kiro", "kiro/claude-opus-5-5"},
	} {
		fmt.Fprintf(&b, "modelgw_tokens_total{model=%q,provider=%q,type=\"output\"} %g\n", m.model, m.provider, 100*k)
		fmt.Fprintf(&b, "modelgw_tokens_total{model=%q,provider=%q,type=\"reasoning\"} %g\n", m.model, m.provider, 50*k)
		fmt.Fprintf(&b, "modelgw_request_duration_seconds_sum{connection_type=\"sse\",model=%q,provider=%q} %g\n", m.model, m.provider, 10*k)
		fmt.Fprintf(&b, "modelgw_request_duration_seconds_count{connection_type=\"sse\",model=%q,provider=%q} %g\n", m.model, m.provider, k)
		fmt.Fprintf(&b, "modelgw_time_to_first_token_seconds_sum{connection_type=\"sse\",model=%q,provider=%q} %g\n", m.model, m.provider, 5*k)
		fmt.Fprintf(&b, "modelgw_time_to_first_token_seconds_count{connection_type=\"sse\",model=%q,provider=%q} %g\n", m.model, m.provider, k)
	}
	return b.String()
}

// BG197-01: generated tokens follow each provider's token semantic, the same
// table 模型网关's core.TokenUsageSemanticFor uses.
func TestGatewayReasoningBySemantic(t *testing.T) {
	_, g, c := newFake(t, page(reasoningPage(1)), page(reasoningPage(2)))
	g.Speeds(t.Context())
	c.set(at(10))
	got := map[string]GatewaySpeed{}
	for _, s := range g.Speeds(t.Context()).Speeds {
		got[s.Model] = s
	}
	// Δ: output 100, reasoning 50, duration 10, first token 5 → 5 s generating.
	for model, want := range map[string]GatewaySpeed{
		"gemini-3.8-flash":     {Generation: 30, EndToEnd: 15},
		"gpt-6.1":              {Generation: 20, EndToEnd: 10},
		"claude-opus-5-5":      {Generation: 20, EndToEnd: 10},
		"kiro/claude-opus-5-5": {Generation: 20, EndToEnd: 10, ReasoningUnclear: true},
	} {
		s := got[model]
		if s.Generation != want.Generation || s.EndToEnd != want.EndToEnd || s.ReasoningUnclear != want.ReasoningUnclear {
			t.Errorf("%s = %+v, want %+v", model, s, want)
		}
	}
}

// BG197-02: samples older than the window are dropped, so a read after a
// long pause starts sampling again instead of reporting the pause's average.
func TestGatewayDropsSamplesOlderThanWindow(t *testing.T) {
	_, g, c := newFake(t, page(metricsPage(1000, 100, 10, 40, 10)), page(metricsPage(1600, 130, 13, 50, 13)),
		page(metricsPage(9000, 900, 90, 400, 90)))
	g.Speeds(t.Context())
	c.set(at(10))
	if s := g.Speeds(t.Context()); s.Window != 10 {
		t.Fatalf("window: %+v", s)
	}
	c.set(at(10).Add(time.Hour))
	if s := g.Speeds(t.Context()); !s.Sampling || s.Window != 0 || len(s.Speeds) != 0 {
		t.Fatalf("after an hour: %+v", s)
	}
}

// BG197-03: a reader whose request is cancelled still completes the shared
// sample; the next reader sees no error.
func TestGatewaySampleOutlivesCancelledReader(t *testing.T) {
	f, g, c := newFake(t, page(metricsPage(1000, 100, 10, 40, 10)))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if s := g.Speeds(ctx); s.Error != "" {
		t.Fatalf("cancelled reader: %+v", s)
	}
	c.set(at(5))
	if s := g.Speeds(t.Context()); s.Error != "" || !s.Sampling || len(g.samples) != 1 || f.hits.Load() != 1 {
		t.Fatalf("next reader: %+v samples %d hits %d", s, len(g.samples), f.hits.Load())
	}
}
