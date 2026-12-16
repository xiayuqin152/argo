package providers

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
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
	first := model.RequestUsage{At: time.Date(2026, 10, 31, 0, 0, 0, 0, time.UTC), Model: "A", DurationMS: 312.5, InputTokens: 100, OutputTokens: 20, CacheReadTokens: 900, CacheCreationTokens: 100}
	writeLines(t, log, first, first, model.RequestUsage{Session: "nested", Model: "B", InputTokens: 70})
	want := model.UsageByModel{{Model: "A", Input: 100, Output: 20, CacheRead: 900, CacheWrite: 100}}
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
	if got := s2.Agents[0].Usage.ByModel; !slices.Equal(got, want) {
		t.Fatalf("duplicate, nested or zero-token attempt changed bill: %+v", got)
	}
	if s2.Revision == s1.Revision || u2.Requests != 2 || u2.Errors != 1 || u2.DurationMS != 412.5 || u2.LastError == nil || u2.LastError.StatusCode != 503 || !u2.Latest.Failed {
		t.Fatalf("incremental accounting: %+v", u2)
	}
	if u1.Telemetry.Requests != 1 || u1.Telemetry.Errors != 0 || u1.Telemetry.LastError != nil {
		t.Fatal("new load mutated old snapshot")
	}
	// A cold parser after a daemon restart rebuilds exactly the same totals.
	loader = Loader{}
	reloaded := load(m).Agents[0].Usage
	if reloaded.Telemetry.Requests != 2 || reloaded.Telemetry.CacheHitRate != 900.0/1100 {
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
	if err := json.NewEncoder(f).Encode(model.RequestUsage{At: last.At.Add(time.Second), Model: "A", InputTokens: large}); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	after := load(m).Agents[0].Usage
	if after.Telemetry.InputTokens != large+100 || len(after.ByModel) != 1 || after.ByModel[0].Input != large+100 {
		t.Fatal("OTLP integer lost precision in incremental reader")
	}
	if !slices.Equal(reloaded.ByModel, want) {
		t.Fatalf("new load mutated old bill: %+v", reloaded.ByModel)
	}
}

func TestTelemetryLateSessionOwnership(t *testing.T) {
	if isolate(t) {
		return
	}
	m := hookRun(t, "otel-resume")
	dir := mustDir(t, m)
	m.NativeHome = dir
	early := model.RequestUsage{Session: "resumed", RequestID: "b", Model: "B", InputTokens: 20}
	root := model.RequestUsage{Session: "root", RequestID: "a", Model: "A", InputTokens: 10}
	writeLines(t, filepath.Join(dir, "otel.jsonl"), early, early, root,
		model.RequestUsage{Session: "nested", RequestID: "c", Model: "C", InputTokens: 100})
	var loader Loader
	first := loader.Load(m).Agents[0].Usage
	if u := first.Telemetry; u == nil || u.Requests != 1 || u.InputTokens != 10 {
		t.Fatalf("before ownership: %+v", u)
	}
	writeLines(t, filepath.Join(dir, "events.jsonl"),
		HookEvent{Event: "SessionStart", SessionID: "nested", AgentID: "child"},
		HookEvent{Event: "SessionStart", SessionID: "resumed", Source: "resume"})
	want := model.UsageByModel{{Model: "B", Input: 20}, {Model: "A", Input: 10}}
	for range 2 {
		snap, ok := loader.Refresh(m)
		if !ok {
			t.Fatal("late hook required a full native transcript reload")
		}
		got := snap.Agents[0].Usage
		if u := got.Telemetry; u == nil || u.Requests != 2 || u.InputTokens != 30 || u.Latest != root || !slices.Equal(got.ByModel, want) {
			t.Fatalf("after ownership: %+v models=%+v", u, got.ByModel)
		}
	}
	if first.Telemetry.Requests != 1 || !slices.Equal(first.ByModel, want[1:]) {
		t.Fatal("late hook mutated the original snapshot")
	}
}

func TestTelemetryReplacementRebuildsModelTotals(t *testing.T) {
	if isolate(t) {
		return
	}
	m := hookRun(t, "otel-replaced")
	path := filepath.Join(mustDir(t, m), "otel.jsonl")
	writeLines(t, path, model.RequestUsage{RequestID: "1", Model: "A", InputTokens: 100})
	var loader Loader
	first := loader.Load(m).Agents[0].Usage
	writeLines(t, path+".next", model.RequestUsage{RequestID: "1", Model: "B", InputTokens: 200})
	if err := os.Rename(path+".next", path); err != nil {
		t.Fatal(err)
	}
	if _, ok := loader.Refresh(m); ok {
		t.Error("incremental refresh accepted a replaced telemetry log")
	}
	next := loader.Load(m).Agents[0].Usage
	if next.Telemetry == nil || next.Telemetry.InputTokens != 200 || !slices.Equal(next.ByModel, model.UsageByModel{{Model: "B", Input: 200}}) {
		t.Errorf("replaced telemetry kept the previous bill: %+v", next.ByModel)
	}
	if first.Telemetry == nil || first.Telemetry.InputTokens != 100 || !slices.Equal(first.ByModel, model.UsageByModel{{Model: "A", Input: 100}}) {
		t.Errorf("old snapshot mutated: %+v", first.ByModel)
	}
	writeLines(t, path, model.RequestUsage{RequestID: "1", Model: "A", InputTokens: 300})
	stamp := time.Now().Add(time.Second)
	if err := os.Chtimes(path, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	if got := loader.Load(m).Agents[0].Usage; got.Telemetry == nil || got.Telemetry.InputTokens != 300 ||
		!slices.Equal(got.ByModel, model.UsageByModel{{Model: "A", Input: 300}}) {
		t.Errorf("same-size telemetry rewrite kept stale counters: %+v", got.ByModel)
	}
	if err := os.Truncate(path, 0); err != nil {
		t.Fatal(err)
	}
	if got := loader.Load(m).Agents[0].Usage; got.Telemetry != nil || len(got.ByModel) != 0 {
		t.Errorf("truncated telemetry kept the previous bill: %+v", got.ByModel)
	}
	writeLines(t, path, model.RequestUsage{RequestID: "1", Model: "C", InputTokens: 50})
	if got := loader.Load(m).Agents[0].Usage; got.Telemetry == nil || got.Telemetry.InputTokens != 50 {
		t.Fatalf("telemetry did not resume: %+v", got.ByModel)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if got := loader.Load(m).Agents[0].Usage; got.Telemetry != nil || len(got.ByModel) != 0 {
		t.Errorf("deleted telemetry kept the previous bill: %+v", got.ByModel)
	}
}
