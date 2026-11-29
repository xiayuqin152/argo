package providers

import (
	"os"
	"path/filepath"
	"testing"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
)

func otelLoad(t *testing.T, m model.Manifest, st *runState, lines ...string) *model.TelemetryUsage {
	t.Helper()
	dir, _ := store.Dir(m.ID)
	f, err := os.OpenFile(filepath.Join(dir, "otel.jsonl"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range lines {
		f.WriteString(l + "\n")
	}
	f.Close()
	s := model.Snapshot{Agents: []model.Agent{{ID: "root"}}}
	st.loadTelemetry(m, &s)
	return s.Agents[0].Usage.Telemetry
}

// Audit #8: an exporter retry writes the same request twice; it counts once,
// also across polls.
func TestTelemetryCountsARequestOnce(t *testing.T) {
	if isolate(t) {
		return
	}
	m := hookRun(t, "otel-dup")
	var st runState
	line := `{"at":"2026-11-01T10:00:00Z","session":"root","requestId":"req-1","durationMs":10,"inputTokens":100,"outputTokens":10}`
	u := otelLoad(t, m, &st, line, line)
	if u.Requests != 1 || u.InputTokens != 100 {
		t.Fatalf("requests=%d input=%d, want 1/100", u.Requests, u.InputTokens)
	}
	u = otelLoad(t, m, &st, line, `{"at":"2026-11-01T10:00:01Z","session":"root","requestId":"req-2","inputTokens":5}`)
	if u.Requests != 2 || u.InputTokens != 105 {
		t.Fatalf("after another poll requests=%d input=%d, want 2/105", u.Requests, u.InputTokens)
	}
	// without a request id the instant, session and model identify it
	u = otelLoad(t, m, &st, `{"at":"2026-11-01T10:00:09Z","session":"root","model":"m","inputTokens":1}`, `{"at":"2026-11-01T10:00:09Z","session":"root","model":"m","inputTokens":1}`)
	if u.Requests != 3 {
		t.Fatalf("anonymous requests=%d, want 3", u.Requests)
	}
	// a failed attempt and its retry are different requests
	u = otelLoad(t, m, &st,
		`{"at":"2026-11-01T10:00:10Z","session":"root","requestId":"r3","failed":true,"attempt":1}`,
		`{"at":"2026-11-01T10:00:12Z","session":"root","requestId":"r3","attempt":2,"inputTokens":1}`)
	if u.Requests != 5 || u.Errors != 1 {
		t.Fatalf("requests=%d errors=%d, want 5/1", u.Requests, u.Errors)
	}
}

// Audit #8: only the run's own sessions count; a nested Claude is not one.
func TestTelemetryIgnoresOtherSessions(t *testing.T) {
	if isolate(t) {
		return
	}
	m := hookRun(t, "otel-nested")
	hook(t, map[string]any{"hook_event_name": "UserPromptSubmit", "session_id": "root"})
	var st runState
	st.hooks.read(filepath.Join(mustDir(t, m), "events.jsonl")) // what loadClaude reads before the telemetry
	u := otelLoad(t, m, &st,
		`{"at":"2026-11-01T10:00:00Z","session":"root","requestId":"a","inputTokens":100}`,
		`{"at":"2026-11-01T10:00:01Z","session":"nested-claude","requestId":"b","inputTokens":900}`)
	if u.Requests != 1 || u.InputTokens != 100 {
		t.Fatalf("requests=%d input=%d, want only the run's session", u.Requests, u.InputTokens)
	}
}

func mustDir(t *testing.T, m model.Manifest) string {
	t.Helper()
	dir, err := store.Dir(m.ID)
	if err != nil {
		t.Fatal(err)
	}
	return dir
}
