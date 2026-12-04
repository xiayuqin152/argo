package providers

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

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
