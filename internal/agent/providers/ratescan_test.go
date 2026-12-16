package providers

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRateScannerCancelInsideImage(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rate.jsonl")
	first := encoded(t, kiroLine("first", 1, 10, 20, 0, 0))
	image := kiroLine("image", 2, 30, 40, 0, 0)
	obj(image["message"])["content"] = []object{{"type": "image", "source": object{
		"type": "base64", "data": meterPNG(t, 7<<20),
	}}}
	rest := encoded(t, image, kiroLine("last", 3, 50, 60, 0, 0))
	mustWrite(t, path, first+rest)

	s := NewRateScanner("claude", path, 0)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	// Deliver the first LF and a full image fragment before cancelling
	// inside the next source read, independent of disk speed.
	source := s.file.reader
	s.file.reader = func(ctx context.Context, f *os.File) io.Reader {
		r := source(ctx, f)
		return io.MultiReader(io.LimitReader(r, int64(len(first))+(256<<10)), &cancellingTranscriptReader{Reader: r, cancel: cancel})
	}
	got, err := s.ReadContext(ctx)
	t.Logf("cancel: read=%d offset=%d file=%d", s.BytesRead(), s.Offset(), len(first)+len(rest))
	if !errors.Is(err, context.Canceled) || len(got) != 1 || got[0].Key != "first" ||
		s.Offset() != int64(len(first)) || s.BytesRead() != s.Offset()+(512<<10) {
		t.Fatalf("interrupted read: events=%+v err=%v", got, err)
	}
	if stamp := s.Stamp(); stamp != (TranscriptStamp{}) {
		t.Fatalf("interrupted read published %+v", stamp)
	}

	s.file.reader = source
	got, err = s.Read()
	if err != nil || len(got) != 2 || got[0].Key != "image" || got[0].Output != 40 || got[1].Key != "last" ||
		s.Offset() != int64(len(first)+len(rest)) || s.BytesRead() != int64(len(rest)) {
		t.Fatalf("resume: events=%+v offset=%d bytes=%d err=%v", got, s.Offset(), s.BytesRead(), err)
	}
	if more, err := s.Read(); err != nil || len(more) != 0 || s.BytesRead() != 0 {
		t.Fatalf("warm: events=%+v bytes=%d err=%v", more, s.BytesRead(), err)
	}
	if info, err := os.Stat(path); err != nil || s.Stamp() != StampTranscript(info) {
		t.Fatalf("resumed scan has wrong stamp: %+v, %v", s.Stamp(), err)
	}
}

func TestRateScannerStampDuringAppend(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rate.jsonl")
	mustWrite(t, path, encoded(t, kiroLine("first", 1, 10, 20, 0, 0)))
	s := NewRateScanner("claude", path, 0)
	source := s.file.reader
	s.file.reader = func(ctx context.Context, f *os.File) io.Reader {
		// The descriptor's initial stat predates the second complete line.
		appendRaw(t, path, encoded(t, kiroLine("second", 2, 10, 30, 0, 0)))
		return source(ctx, f)
	}
	if events, err := s.Read(); err != nil || len(events) != 2 || s.Stamp() != (TranscriptStamp{}) {
		t.Fatalf("growing scan: %v, %v, stamp %+v", events, err, s.Stamp())
	}
	s.file.reader = source
	if events, err := s.Read(); err != nil || len(events) != 0 || s.Stamp().Size != s.Offset() || s.BytesRead() != 0 {
		t.Fatalf("caught up: %v, %v, stamp %+v, read %d", events, err, s.Stamp(), s.BytesRead())
	}
}

func TestRateScannerCodexInputAccounting(t *testing.T) {
	for _, kind := range []string{"token_usage_record", "event_msg"} {
		t.Run(kind, func(t *testing.T) {
			for _, test := range []struct {
				name               string
				usage              object
				input, read, write int64
			}{
				{"cached subset", object{"input_tokens": 500, "cached_input_tokens": 400}, 100, 400, 0},
				{"cache write subset", object{"input_tokens": 500, "cached_input_tokens": 400, "cache_write_input_tokens": 30}, 70, 400, 30},
				{"cache exceeds input", object{"input_tokens": 500, "cached_input_tokens": 600}, 0, 500, 0},
				{"cache write exceeds remainder", object{"input_tokens": 500, "cached_input_tokens": 400, "cache_write_input_tokens": 200}, 0, 400, 100},
				{"missing cache", object{"input_tokens": 500}, 500, 0, 0},
				{"missing input", object{"cached_input_tokens": 400, "cache_write_input_tokens": 30}, 0, 0, 0},
				{"zero input", object{"input_tokens": 0, "cached_input_tokens": 0, "cache_write_input_tokens": 0}, 0, 0, 0},
				{"missing counters", object{}, 0, 0, 0},
			} {
				t.Run(test.name, func(t *testing.T) {
					test.usage["output_tokens"] = 300
					payload := object{"response_id": "response", "usage": test.usage}
					if kind == "event_msg" {
						payload = object{"type": "token_count", "info": object{"last_token_usage": test.usage, "total_token_usage": object{"total_tokens": 800}}}
					}
					name := filepath.Join(t.TempDir(), "rollout.jsonl")
					writeLines(t, name, native("turn_context", object{"model": "cache-model"}, 0), native(kind, payload, 1))
					events, err := NewRateScanner("codex", name, 0).Read()
					if err != nil || len(events) != 1 {
						t.Fatalf("events=%+v err=%v", events, err)
					}
					got := events[0]
					if got.Input != test.input || got.CacheRead != test.read || got.CacheWrite != test.write || got.Output != 300 || got.Model != "cache-model" || got.Quality != UsageComponents {
						t.Fatalf("normalized usage=%+v; want input=%d read=%d write=%d output=300", got, test.input, test.read, test.write)
					}
				})
			}
		})
	}
}

func TestRateScannerCodexNativeAccounting(t *testing.T) {
	name := filepath.Join(t.TempDir(), "rollout.jsonl")
	mustWrite(t, name, strings.Join(readCodexUsageSample(t), ""))
	events, err := NewRateScanner("codex", name, 0).Read()
	if err != nil || len(events) != 5 {
		t.Fatalf("events=%+v err=%v", events, err)
	}
	first := events[0]
	if first.Input != 749 || first.CacheRead != 259072 || first.Output != 901 || first.Input+first.CacheRead+first.Output != 260722 || first.Quality != UsageComponents {
		t.Fatalf("real Codex 0.163 first call=%+v", first)
	}
	usage, err := NewUsageScanner("codex", name, 0, "", "").Read()
	if err != nil || len(usage) != 4 || usage[0].Input != first.Input || usage[0].CacheRead != first.CacheRead || usage[0].Output != first.Output {
		t.Fatalf("native scanner accounting differs: rate=%+v usage=%+v err=%v", first, usage, err)
	}
}

func TestRateScannerCodexTotalOnly(t *testing.T) {
	for _, kind := range []string{"token_usage_record", "event_msg"} {
		t.Run(kind, func(t *testing.T) {
			for _, test := range []struct {
				name          string
				usage         object
				input, output int64
				quality       UsageQuality
			}{
				{"total only", object{"total_tokens": 800}, 800, 0, UsageTotalOnly},
				{"explicit zero parts", object{"input_tokens": 0, "cached_input_tokens": 0, "output_tokens": 0, "total_tokens": 800}, 800, 0, UsageTotalOnly},
				{"invalid parts", object{"input_tokens": -5, "cached_input_tokens": -1, "output_tokens": -3, "total_tokens": 800}, 800, 0, UsageTotalOnly},
				{"input present", object{"input_tokens": 100, "total_tokens": 800}, 100, 0, UsageComponents},
				{"output present", object{"output_tokens": 300, "total_tokens": 800}, 0, 300, UsageComponents},
				{"cache present", object{"cached_input_tokens": 400, "total_tokens": 800}, 0, 0, UsageComponents},
				{"cache write present", object{"cache_write_input_tokens": 30, "total_tokens": 800}, 0, 0, UsageComponents},
				{"no per-call total", object{}, 0, 0, UsageUnknown},
				{"zero per-call total", object{"total_tokens": 0}, 0, 0, UsageUnknown},
			} {
				t.Run(test.name, func(t *testing.T) {
					payload := object{"response_id": "response", "usage": test.usage, "thread_token_usage": object{"total_tokens": 5000}}
					if kind == "event_msg" {
						payload = object{"type": "token_count", "info": object{"last_token_usage": test.usage, "total_token_usage": object{"total_tokens": 5000}}}
					}
					name := filepath.Join(t.TempDir(), "rollout.jsonl")
					writeLines(t, name, native("turn_context", object{"model": "legacy-model"}, 0), native(kind, payload, 1))
					events, err := NewRateScanner("codex", name, 0).Read()
					if err != nil || len(events) != 1 {
						t.Fatalf("events=%+v err=%v", events, err)
					}
					got := events[0]
					if got.Input != test.input || got.Output != test.output || got.CacheRead != 0 || got.CacheWrite != 0 || got.Total != 5000 || got.Model != "legacy-model" || got.Quality != test.quality {
						t.Fatalf("total-only usage=%+v; want input=%d output=%d cumulative=5000", got, test.input, test.output)
					}
					if kind == "event_msg" && test.input == 800 {
						usage, err := NewUsageScanner("codex", name, 0, "", "").Read()
						if err != nil || len(usage) != 1 || usage[0].Input != got.Input || usage[0].Output != 0 {
							t.Fatalf("legacy UsageScanner differs: usage=%+v err=%v", usage, err)
						}
					}
				})
			}
		})
	}
}

func TestRateScannerClaudeOver256KiBAndLargeIrrelevantLines(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "claude-rate-large.jsonl")
	bigText := strings.Repeat("x", 300<<10)
	longAssistant := `{"parentUuid":"p1","isSidechain":false,"message":{"model":"claude-sonnet-4-5-20250929","id":"msg-big","role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Write","input":{"content":"` + bigText + `"}}],"usage":{"input_tokens":500,"output_tokens":320,"cache_read_input_tokens":100,"cache_creation_input_tokens":50}},"type":"assistant","timestamp":"2026-11-02T10:00:01Z","cwd":"/work/a","uuid":"u-big"}` + "\n"
	longSystem := `{"parentUuid":"p2","type":"system","hookInfos":[{"output":"` + bigText + `"}],"subtype":"stop_hook_summary","timestamp":"2026-11-02T10:00:05Z","cwd":"/work/a"}` + "\n"
	// >8 MiB irrelevant progress record must be rejected before assembling long.
	hugeProgress := `{"type":"progress","data":"` + strings.Repeat("P", maxRecord+(256<<10)) + `","timestamp":"2026-11-02T10:00:06Z"}` + "\n"
	if err := os.WriteFile(path, []byte(longAssistant+longSystem+hugeProgress), 0600); err != nil {
		t.Fatal(err)
	}
	events, err := NewRateScanner("claude", path, 0).Read()
	if err != nil {
		t.Fatalf("RateScanner.Read err = %v", err)
	}
	if len(events) != 2 {
		t.Fatalf("events = %+v, want 2 (usage + turn_end)", events)
	}
	if events[0].Kind != RateUsage || events[0].Key != "msg-big" || events[0].Output != 320 || events[0].Input != 500 {
		t.Fatalf("events[0] = %+v", events[0])
	}
	if events[1].Kind != RateTurnEnd {
		t.Fatalf("events[1] = %+v, want RateTurnEnd", events[1])
	}
}
