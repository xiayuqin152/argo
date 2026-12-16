package tpsmeter

import (
	"context"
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

func codexPerformanceRig(t *testing.T) (*Service, *clock, string) {
	t.Helper()
	home := usagestats.Home{Engine: "codex", Path: t.TempDir()}
	path := filepath.Join(home.Path, "sessions", "rollout-session.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	clock := newClock(at(30))
	s := New(Options{Homes: func() []usagestats.Home { return []usagestats.Home{home} }, Now: clock.now})
	t.Cleanup(s.Close)
	return s, clock, path
}

func TestPerformanceLatestMeasurements(t *testing.T) {
	s, clock, path := codexPerformanceRig(t)
	check := func(want Performance, lines ...line) {
		t.Helper()
		write(t, path, lines...)
		stamp := performanceStamp(t, path)
		wantPerformance(t, s, "codex", path, stamp, Performance{})
		s.Sources(time.Minute)
		wantPerformance(t, s, "codex", path, stamp, want)
	}
	total := line{"total_tokens": 150}
	usage := line{"output_tokens": 100, "input_tokens": 50}
	check(Performance{OutputPerSecond: 25},
		codex(0, "event_msg", line{"type": "task_started", "turn_id": "t"}),
		codex(4, "event_msg", line{"type": "token_count",
			"info": line{"last_token_usage": usage, "total_token_usage": total}}))
	// The provisional call receives its turn and response IDs, then a native TTFT.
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
	// A future turn end must not shorten the measured interval either.
	check(Performance{OutputPerSecond: 30, TTFTMs: 1000},
		codex(100, "event_msg", line{"type": "task_complete", "turn_id": "next", "time_to_first_token_ms": 1500}))
	check(Performance{OutputPerSecond: 30, TTFTMs: 250},
		codex(14, "event_msg", line{"type": "turn_aborted", "turn_id": "partial", "time_to_first_token_ms": 250}),
		codex(15, "event_msg", line{"type": "task_complete", "time_to_first_token_ms": 0}))
	// Polling an idle service must age out both values without running Prune.
	stamp := performanceStamp(t, path)
	clock.set(at(11).Add(Retention))
	wantPerformance(t, s, "codex", path, stamp, Performance{TTFTMs: 250})
	clock.set(at(15).Add(Retention))
	wantPerformance(t, s, "codex", path, stamp, Performance{})
}

func TestPerformanceCacheCorrection(t *testing.T) {
	for _, split := range []line{{"cached_input_tokens": 20}, {"input_tokens": 0, "output_tokens": 0, "total_tokens": 150}} {
		s, _, path := codexPerformanceRig(t)
		// The full thread total can supply output even on a cache-only report.
		total := line{"total_tokens": 150, "input_tokens": 50, "output_tokens": 100}
		write(t, path,
			codex(0, "event_msg", line{"type": "task_started", "turn_id": "t"}),
			codex(4, "event_msg", line{"type": "token_count", "turn_id": "t", "info": line{
				"last_token_usage": line{"input_tokens": 50, "output_tokens": 100}, "total_token_usage": total}}))
		s.Sources(time.Minute)
		total["cached_input_tokens"] = 20
		write(t, path, codex(6, "token_usage_record", line{"turn_id": "t", "response_id": "r",
			"thread_token_usage": total, "usage": split}))
		h := s.History(t.Context(), HistoryQuery{Range: time.Minute, Step: time.Second, Since: at(0)})
		wantPerformance(t, s, "codex", path, performanceStamp(t, path), Performance{OutputPerSecond: 25})
		if h.Stats.Requests != 1 || h.Usage.Output[4] != 100 || h.Usage.Input[4] != 30 || h.Usage.CacheRead[4] != 20 {
			t.Fatalf("cache correction moved or duplicated the call: %+v", h.Usage)
		}
	}
}

func TestPerformanceExpiredReplay(t *testing.T) {
	s, clock, path := codexPerformanceRig(t)
	count := func(sec float64, total int) line {
		return codex(sec, "event_msg", line{"type": "token_count", "info": line{
			"last_token_usage": line{"input_tokens": 50, "output_tokens": 100}, "total_token_usage": line{"total_tokens": total}}})
	}
	write(t, path, codex(0, "event_msg", line{"type": "task_started"}), count(4, 150))
	s.Sources(time.Minute)
	clock.set(at(5).Add(Retention))
	s.Sources(time.Minute)
	// A new turn starts with the previous token_count, after its request
	// has left the window. The new call is still in flight.
	next := Retention.Seconds() + 6
	clock.set(at(next + 2))
	write(t, path, codex(next, "event_msg", line{"type": "task_started"}), count(next+1, 150))
	h := s.History(t.Context(), HistoryQuery{Range: time.Minute, Step: time.Second})
	wantPerformance(t, s, "codex", path, performanceStamp(t, path), Performance{})
	if h.Stats.Requests != 0 || h.Stats.Output != 0 || h.Rate.InFlight != 1 {
		t.Fatalf("expired call billed again: %+v %+v", h.Stats, h.Rate)
	}
	write(t, path, count(next+2, 300))
	s.Sources(time.Minute)
	wantPerformance(t, s, "codex", path, performanceStamp(t, path), Performance{OutputPerSecond: 50})
}

func TestPerformanceToolInSameTurn(t *testing.T) {
	s, _, path := codexPerformanceRig(t)
	total := line{"total_tokens": 100}
	usage := line{"output_tokens": 100}
	write(t, path,
		codex(0, "event_msg", line{"type": "task_started", "turn_id": "t"}),
		codex(4, "event_msg", line{"type": "token_count", "info": line{"last_token_usage": usage, "total_token_usage": total}}),
		codex(6, "response_item", line{"type": "function_call_output"}),
		codex(7, "token_usage_record", line{"response_id": "first", "turn_id": "t", "usage": usage, "thread_token_usage": total}),
		codex(8, "response_item", line{"type": "function_call_output", "turn_id": "t"}),
		codex(10, "token_usage_record", line{"response_id": "second", "turn_id": "t", "usage": line{"output_tokens": 60}}),
		codex(11, "event_msg", line{"type": "task_complete", "turn_id": "t", "time_to_first_token_ms": 1000}))
	h := s.History(t.Context(), HistoryQuery{Range: time.Minute, Step: time.Second, Since: at(0)})
	wantPerformance(t, s, "codex", path, performanceStamp(t, path), Performance{OutputPerSecond: 30, TTFTMs: 1000})
	if h.Usage.TTFTRequests[4] != 1 || h.Usage.TTFTRequests[10] != 0 || h.Stats.Output != 160 {
		t.Fatalf("TTFT belongs to the first call only: %+v", h.Usage)
	}
}

func TestPerformanceAfterTurnEnd(t *testing.T) {
	r := newRig(t, time.Second)
	r.clock.set(at(20))
	path := r.path("s.jsonl")
	write(t, path, user(0), assistant(5, "first", "M", 50, 0), stop(6), assistant(15, "no-dispatch", "M", 200, 0))
	h := r.svc.History(t.Context(), HistoryQuery{Range: time.Minute, Step: time.Second})
	wantPerformance(t, r.svc, "claude", path, performanceStamp(t, path), Performance{OutputPerSecond: 10})
	if h.Stats.Requests != 2 || h.Stats.Output != 250 {
		t.Fatalf("unmeasured call lost its usage: %+v", h.Stats)
	}
}

func TestPerformanceClockRollback(t *testing.T) {
	s, clock, path := codexPerformanceRig(t)
	write(t, path,
		codex(0, "event_msg", line{"type": "task_started"}),
		codex(2, "token_usage_record", line{"response_id": "first", "usage": line{"output_tokens": 10}}),
		codex(3, "response_item", line{"type": "function_call_output"}),
		codex(8, "token_usage_record", line{"response_id": "second", "usage": line{"output_tokens": 100}}),
		codex(9, "event_msg", line{"type": "task_complete", "time_to_first_token_ms": 500}))
	stamp := performanceStamp(t, path)
	s.Sources(time.Minute)
	wantPerformance(t, s, "codex", path, stamp, Performance{OutputPerSecond: 20, TTFTMs: 500})
	clock.set(at(5))
	s.Sources(time.Minute)
	wantPerformance(t, s, "codex", path, stamp, Performance{OutputPerSecond: 5})
	write(t, path, codex(5, "event_msg", line{"type": "task_complete", "time_to_first_token_ms": 200}))
	s.Sources(time.Minute)
	wantPerformance(t, s, "codex", path, performanceStamp(t, path), Performance{OutputPerSecond: 5, TTFTMs: 200})
}

func TestPerformanceWrittenDuringDiscovery(t *testing.T) {
	s, clock, path := codexPerformanceRig(t)
	clock.set(at(3))
	write(t, path, codex(0, "event_msg", line{"type": "task_started", "turn_id": "t"}))
	s.History(cancelOnProgress{t.Context(), func() {
		if tf := s.files[path]; tf != nil && tf.scanner == nil && clock.now().Equal(at(3)) {
			clock.set(at(5))
			write(t, path,
				codex(4, "token_usage_record", line{"turn_id": "t", "response_id": "r", "usage": line{"output_tokens": 60}}),
				codex(5, "event_msg", line{"type": "task_complete", "turn_id": "t", "time_to_first_token_ms": 1000}))
		}
	}}, HistoryQuery{Range: time.Minute, Step: time.Second})
	wantPerformance(t, s, "codex", path, performanceStamp(t, path), Performance{OutputPerSecond: 20, TTFTMs: 1000})
}

func TestPerformanceCancelDuringSecondFile(t *testing.T) {
	r := newRig(t, time.Second)
	r.clock.set(at(10))
	path, other := r.path("a.jsonl"), r.path("b.jsonl")
	write(t, path, user(0), assistant(2, "first", "M", 10, 0))
	write(t, other, user(1), assistant(3, "split", "M", 12, 0))
	prefix := fileSize(t, other)
	write(t, other, assistant(5, "split", "M", 40, 0))
	stamp := performanceStamp(t, other)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	q := HistoryQuery{Range: time.Minute, Step: time.Second}
	r.svc.History(cancelOnProgress{ctx, func() {
		if tf := r.svc.files[other]; tf != nil && tf.scanner != nil && tf.scanner.Offset() == prefix {
			cancel()
		}
	}}, q)
	if ctx.Err() == nil {
		t.Fatal("did not cancel between split records")
	}
	wantPerformance(t, r.svc, "claude", path, performanceStamp(t, path), Performance{OutputPerSecond: 5})
	wantPerformance(t, r.svc, "claude", other, stamp, Performance{})
	if h := r.svc.History(t.Context(), q); h.Stats.Output != 50 || h.Stats.Requests != 2 {
		t.Fatalf("resumed totals: %+v", h.Stats)
	}
	wantPerformance(t, r.svc, "claude", other, stamp, Performance{OutputPerSecond: 10})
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
