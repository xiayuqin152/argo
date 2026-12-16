package tpsmeter

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"loom/internal/agent/providers"
	"loom/internal/usagestats"
)

func performanceStamp(t *testing.T, path string) providers.TranscriptStamp {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return providers.StampTranscript(info)
}

func wantPerformance(t *testing.T, s *Service, engine, path string, stamp providers.TranscriptStamp, want Performance) {
	t.Helper()
	got, ok := s.Performance(engine, path, stamp)
	if ok != (want != Performance{}) || got != want {
		t.Fatalf("performance(%s, %s) = %+v, %v, want %+v", engine, path, got, ok, want)
	}
}

func TestPerformanceExactTranscriptAndCopies(t *testing.T) {
	r := newRig(t, time.Second)
	r.clock.set(at(12))
	s := r.svc
	a, b := r.path("a.jsonl"), r.path("b.jsonl")
	write(t, a, user(0), assistant(10, "shared", "M", 100, 20000))
	write(t, b, user(2), assistant(4, "shared", "M", 0, 0), assistant(5, "shared", "M", 66, 0))
	first, fork := performanceStamp(t, a), performanceStamp(t, b)
	wantPerformance(t, s, "claude", a, first, Performance{})
	q := HistoryQuery{Range: time.Minute, Step: time.Minute, Since: at(0)}
	h := s.History(t.Context(), q)
	if h.Stats.Requests != 1 || h.Stats.Output != 100 || h.Rate.Rate != 8 {
		t.Fatalf("copy changed aggregate: %+v %+v", h.Stats, h.Rate)
	}
	if sources := s.Sources(time.Minute); len(sources) != 1 || sources[0].Source != a || sources[0].Output != 100 {
		t.Fatalf("unexpected sources: %+v", sources)
	}
	stats := s.Stats()
	wantPerformance(t, s, "claude", a, first, Performance{OutputPerSecond: 10})
	wantPerformance(t, s, "claude", b, fork, Performance{OutputPerSecond: 22})
	wantPerformance(t, s, "codex", a, first, Performance{})
	wantPerformance(t, s, "claude", b, first, Performance{})
	wantPerformance(t, s, "claude", a, providers.TranscriptStamp{}, Performance{})
	wantPerformance(t, s, "claude", filepath.Join(t.TempDir(), "a.jsonl"), first, Performance{})
	if got := s.Stats(); got != stats || got.Ticks != 0 || r.watching.Load() != 0 {
		t.Fatalf("lookups triggered collection: %v -> %v", stats, got)
	}
	if err := os.Remove(a); err != nil {
		t.Fatal(err)
	}
	if h := s.History(t.Context(), q); h.Stats.Requests != 1 || h.Stats.Output != 66 {
		t.Fatalf("copy promotion: %+v", h.Stats)
	}
	wantPerformance(t, s, "claude", a, first, Performance{})
	wantPerformance(t, s, "claude", b, fork, Performance{OutputPerSecond: 22})
}

func TestPerformanceLatestMeasurements(t *testing.T) {
	home := usagestats.Home{Engine: "codex", Path: t.TempDir()}
	path := filepath.Join(home.Path, "sessions", "rollout-session.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	clock := newClock(at(30))
	s := New(Options{Homes: func() []usagestats.Home { return []usagestats.Home{home} }, Now: clock.now})
	defer s.Close()
	check := func(want Performance, lines ...line) {
		t.Helper()
		write(t, path, lines...)
		stamp := performanceStamp(t, path)
		wantPerformance(t, s, home.Engine, path, stamp, Performance{})
		s.Sources(time.Minute)
		wantPerformance(t, s, home.Engine, path, stamp, want)
	}
	total := line{"total_tokens": 150}
	usage := line{"output_tokens": 100, "input_tokens": 50}
	check(Performance{OutputPerSecond: 25},
		codex(0, "event_msg", line{"type": "task_started", "turn_id": "t"}),
		codex(4, "event_msg", line{"type": "token_count", "turn_id": "t",
			"info": line{"last_token_usage": usage, "total_token_usage": total}}))
	// The provisional call receives its response ID and a native TTFT.
	check(Performance{OutputPerSecond: 20, TTFTMs: 1000},
		codex(6, "token_usage_record", line{"response_id": "first", "turn_id": "t", "usage": usage, "thread_token_usage": total}),
		codex(7, "event_msg", line{"type": "task_complete", "turn_id": "t", "time_to_first_token_ms": 1000}))
	// A newer measured call, then an unfinished one and an older replay.
	check(Performance{OutputPerSecond: 30, TTFTMs: 1000},
		codex(8, "event_msg", line{"type": "task_started", "turn_id": "next"}),
		codex(10, "token_usage_record", line{"response_id": "second", "turn_id": "next", "usage": line{"output_tokens": 60}}),
		codex(11, "response_item", line{"type": "function_call_output"}),
		codex(12, "token_usage_record", line{"response_id": "empty", "usage": line{"total_tokens": 100}}),
		codex(13, "token_usage_record", line{"response_id": "first", "usage": usage, "thread_token_usage": total}))
	check(Performance{OutputPerSecond: 30, TTFTMs: 250},
		codex(14, "event_msg", line{"type": "turn_aborted", "turn_id": "partial", "time_to_first_token_ms": 250}),
		codex(15, "event_msg", line{"type": "task_complete", "time_to_first_token_ms": 0}))
	// Polling an idle service must age out both values without running Prune.
	stamp := performanceStamp(t, path)
	clock.set(at(11).Add(Retention))
	wantPerformance(t, s, home.Engine, path, stamp, Performance{TTFTMs: 250})
	clock.set(at(15).Add(Retention))
	wantPerformance(t, s, home.Engine, path, stamp, Performance{})
}

func TestPerformanceOnlyMeasuredOutput(t *testing.T) {
	r := newRig(t, time.Second)
	r.clock.set(at(20))
	write(t, r.path("speed.jsonl"), user(0), assistant(5, "speed", "M", 500, 0))
	path := r.path("target.jsonl")
	write(t, path, assistant(6, "estimated", "M", 300, 0), user(7), assistant(7, "instant", "M", 25, 0),
		user(8), assistant(10, "pending", "M", 0, 0), user(11), assistant(100, "future", "M", 80, 0))
	r.svc.Sources(time.Minute)
	wantPerformance(t, r.svc, "claude", path, performanceStamp(t, path), Performance{})
	write(t, path, user(11), assistant(12, "earlier", "M", 7, 0),
		user(12), assistant(15, "good", "M", 1, 10000), user(16), assistant(19, "still-open", "M", 0, 0))
	r.svc.Sources(time.Minute)
	wantPerformance(t, r.svc, "claude", path, performanceStamp(t, path), Performance{OutputPerSecond: 1.0 / 3})
	// The aggregate clamps this split's end to the scan time. It must not
	// hide the previous reliable measurement on the same transcript.
	write(t, path, assistant(100, "good", "M", 500, 0))
	r.svc.Sources(time.Minute)
	wantPerformance(t, r.svc, "claude", path, performanceStamp(t, path), Performance{OutputPerSecond: 7})
}

func TestPerformanceSameSizeRewrite(t *testing.T) {
	r := newRig(t, time.Second)
	r.clock.set(at(10))
	s := r.svc
	path := r.path("s.jsonl")
	write(t, path, user(0), assistant(5, "a", "M", 25, 0))
	s.Sources(time.Minute)
	first := performanceStamp(t, path)
	wantPerformance(t, s, "claude", path, first, Performance{OutputPerSecond: 5})
	if err := os.Truncate(path, 0); err != nil {
		t.Fatal(err)
	}
	write(t, path, user(0), assistant(5, "b", "M", 45, 0))
	if err := os.Chtimes(path, first.ModTime, first.ModTime); err != nil {
		t.Fatal(err)
	}
	second := performanceStamp(t, path)
	wantPerformance(t, s, "claude", path, second, Performance{})
	s.Sources(time.Minute)
	wantPerformance(t, s, "claude", path, first, Performance{})
	wantPerformance(t, s, "claude", path, second, Performance{OutputPerSecond: 9})
	// An unrelated append advances the version without adding a rate event.
	write(t, path, line{"type": "summary"})
	s.Sources(time.Minute)
	wantPerformance(t, s, "claude", path, performanceStamp(t, path), Performance{OutputPerSecond: 9})
}

func TestPerformanceConcurrentRefresh(t *testing.T) {
	r := newRig(t, time.Second)
	s := r.svc
	r.clock.set(at(10))
	path := r.path("s.jsonl")
	write(t, path, user(0), assistant(2, "split", "M", 10, 0))
	first := performanceStamp(t, path)
	s.Sources(time.Minute)
	write(t, path, assistant(4, "split", "M", 40, 0))
	second := performanceStamp(t, path)
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 1000 {
				if p, ok := s.Performance("claude", path, first); ok && p.OutputPerSecond != 5 {
					t.Errorf("earlier page got %+v", p)
					return
				}
				if p, ok := s.Performance("claude", path, second); ok && p.OutputPerSecond != 10 {
					t.Errorf("later page got %+v", p)
					return
				}
			}
		}()
	}
	h := s.History(t.Context(), HistoryQuery{Range: time.Minute, Step: time.Second})
	wantPerformance(t, s, "claude", path, first, Performance{})
	s.Close()
	wg.Wait()
	wantPerformance(t, s, "claude", path, second, Performance{})
	if stats := s.Stats(); h.Stats.Requests != 1 || h.Stats.Output != 40 || stats.Reads != 2 || stats.BytesRead != second.Size {
		t.Fatalf("split counted twice: %+v %+v", h.Stats, stats)
	}
}
