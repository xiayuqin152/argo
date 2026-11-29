package providers

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
)

func TestTelemetryLoadIsIncrementalAndKeepsNativeUsage(t *testing.T) {
	if isolate(t) {
		return
	}
	base := t.TempDir()
	for _, key := range []string{"HOME", "XDG_STATE_HOME", "XDG_CONFIG_HOME", "XDG_CACHE_HOME", "XDG_RUNTIME_DIR"} {
		dir := filepath.Join(base, key)
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		t.Setenv(key, dir)
	}
	m := model.Manifest{Version: 1, ID: store.NewID(), RootSessionID: store.UUID(), Created: time.Now().UTC(), CWD: filepath.Join(base, "project"), NativeHome: filepath.Join(base, "claude"), Profile: model.Profile{Engine: "claude"}}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(m.NativeHome, "projects", ClaudeProjectPath(m.CWD), m.RootSessionID+".jsonl")
	writeLines(t, path, object{"type": "assistant", "uuid": "native-reply", "timestamp": "2026-10-31T00:00:00Z", "message": object{"role": "assistant", "content": []any{object{"type": "text", "text": "ready"}}, "usage": object{"input_tokens": 100, "output_tokens": 20, "cache_read_input_tokens": 900, "cache_creation_input_tokens": 100}}})
	dir, _ := store.Dir(m.ID)
	log := filepath.Join(dir, "otel.jsonl")
	first := model.RequestUsage{At: time.Date(2026, 10, 31, 0, 0, 0, 0, time.UTC), DurationMS: 312.5, InputTokens: 100, OutputTokens: 20, CacheReadTokens: 900, CacheCreationTokens: 100}
	writeLines(t, log, first)
	var loader Loader
	load := loader.Load
	s1 := load(m)
	u1 := s1.Agents[0].Usage
	if u1.Context != 1100 || u1.Telemetry == nil || u1.Telemetry.Requests != 1 || u1.Telemetry.CacheHitRate != 900.0/1100 {
		t.Fatalf("native and OTLP accounting: %+v telemetry %+v", u1, u1.Telemetry)
	}
	if s := load(m); s.Revision != s1.Revision || s.Agents[0].Usage.Telemetry.Requests != 1 {
		t.Fatal("unchanged export counted twice")
	}
	f, err := os.OpenFile(log, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	last := model.RequestUsage{At: first.At.Add(time.Second), Failed: true, StatusCode: 503, Error: "upstream unavailable", DurationMS: 100, Attempt: 2}
	if err := json.NewEncoder(f).Encode(last); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	s2 := load(m)
	u2 := s2.Agents[0].Usage.Telemetry
	if s2.Revision == s1.Revision || u2.Requests != 2 || u2.Errors != 1 || u2.DurationMS != 412.5 || u2.LastError == nil || u2.LastError.StatusCode != 503 || !u2.Latest.Failed {
		t.Fatalf("incremental accounting: %+v", u2)
	}
	if u1.Telemetry.Requests != 1 || u1.Telemetry.Errors != 0 || u1.Telemetry.LastError != nil {
		t.Fatal("new load mutated old snapshot")
	}
	// A cold parser after a daemon restart rebuilds exactly the same totals.
	loader = Loader{}
	if s := load(m); s.Agents[0].Usage.Telemetry.Requests != 2 || s.Agents[0].Usage.Telemetry.CacheHitRate != 900.0/1100 {
		t.Fatal("restart lost accounting")
	}
	other := m
	other.ID = store.NewID()
	if err := store.Create(other); err != nil {
		t.Fatal(err)
	}
	if s := Load(other); s.Agents[0].Usage.Telemetry != nil {
		t.Fatal("telemetry crossed run boundary")
	}
	// OTLP int64 counts must survive both wire parsing and incremental reads;
	// map[string]any would round this integer through float64.
	f, err = os.OpenFile(log, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	const large = int64(9007199254740993)
	if err := json.NewEncoder(f).Encode(model.RequestUsage{At: last.At.Add(time.Second), InputTokens: large}); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if s := load(m); s.Agents[0].Usage.Telemetry.InputTokens != large+100 {
		t.Fatal("OTLP integer lost precision in incremental reader")
	}
}
