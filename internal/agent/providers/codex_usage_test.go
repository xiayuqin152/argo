package providers

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"loom/internal/agent/model"
)

// testdata/codex-usage.jsonl holds five consecutive token_count records from
// a real Codex 0.163 rollout (only the session_meta is replaced): the second
// repeats the first call, the last is a 264k-token call with no cache read.
func readCodexUsageSample(t *testing.T) []string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "codex-usage.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.SplitAfter(string(b), "\n")
	return lines[:len(lines)-1] // the empty string after the last newline
}

func TestCodexTokenCountFillsConsumptionAndCache(t *testing.T) {
	t.Parallel()
	lines := readCodexUsageSample(t)
	path := filepath.Join(t.TempDir(), "root.jsonl")
	// The first read stops inside the repeated record, as if Codex were
	// still writing it; the rest arrives on the next poll.
	half := len(lines[2]) / 2
	mustWrite(t, path, lines[0]+lines[1]+lines[2][:half])
	c := newCodexCollector(model.Agent{ID: "root", Status: model.Unknown})
	if err := c.parse(path, "root"); err != nil {
		t.Fatal(err)
	}
	a := c.agents["root"]
	first := a.Usage.Telemetry
	if first == nil || first.Requests != 1 {
		t.Fatalf("first read: %+v", first)
	}
	appendRaw(t, path, lines[2][half:]+strings.Join(lines[3:], ""))
	if err := c.parse(path, "root"); err != nil {
		t.Fatal(err)
	}
	want := model.TelemetryUsage{Requests: 4, InputTokens: 16336686 - 15893120, OutputTokens: 80748, CacheReadTokens: 15893120, CacheHitRate: 15893120.0 / 16336686}
	if got := a.Usage.Telemetry; got == nil || *got != want {
		t.Fatalf("telemetry = %+v, want %+v", got, want)
	}
	cache := a.Usage.Cache
	if cache == nil || !cache.Observed || cache.Warm || !cache.ExpiresAt.IsZero() || cache.Requests != 4 || cache.Misses != 1 || cache.HitRatio != want.CacheHitRate {
		t.Fatalf("cache = %+v", cache)
	}
	if a.Usage.Source != "codex" || a.Usage.Context != 265278 {
		t.Fatalf("usage = %+v", a.Usage)
	}
	if first.Requests != 1 {
		t.Fatalf("an earlier snapshot's telemetry changed: %+v", first)
	}
}

// Every token_count shape seen in real rollouts, and the ones a CLI version
// may lack: the page shows 「—」 for what the record does not hold.
func TestCodexTokenCountShapes(t *testing.T) {
	t.Parallel()
	tokens := func(input, cached, write, output float64) object {
		u := object{"input_tokens": input, "cache_write_input_tokens": write, "output_tokens": output, "total_tokens": input + output}
		if cached >= 0 {
			u["cached_input_tokens"] = cached
		}
		return u
	}
	for _, tc := range []struct {
		name      string
		info      any
		telemetry *model.TelemetryUsage
		hit       float64 // -2: no cache
	}{
		// Codex 0.153 against a cache-writing upstream: input includes the write.
		{"cache write", object{"total_token_usage": tokens(4921, 0, 4918, 5), "last_token_usage": tokens(4921, 0, 4918, 5)},
			&model.TelemetryUsage{Requests: 1, InputTokens: 3, OutputTokens: 5, CacheCreationTokens: 4918}, 0},
		{"no cached field", object{"total_token_usage": tokens(30000, -1, 0, 10), "last_token_usage": tokens(30000, -1, 0, 10)},
			&model.TelemetryUsage{Requests: 1, InputTokens: 30000, OutputTokens: 10}, -2},
		{"no total", object{"last_token_usage": tokens(1000, 500, 0, 10)}, nil, -2},
		{"info null", nil, nil, -2},
	} {
		path := filepath.Join(t.TempDir(), "root.jsonl")
		writeLines(t, path, codexMeta("root", "", ""), native("event_msg", object{"type": "token_count", "info": tc.info}, 1))
		c := newCodexCollector(model.Agent{ID: "root", Status: model.Unknown})
		if err := c.parse(path, "root"); err != nil {
			t.Fatal(err)
		}
		u := c.agents["root"].Usage
		if (u.Telemetry == nil) != (tc.telemetry == nil) || u.Telemetry != nil && *u.Telemetry != *tc.telemetry {
			t.Errorf("%s: telemetry = %+v, want %+v", tc.name, u.Telemetry, tc.telemetry)
		}
		if tc.hit == -2 && u.Cache != nil || tc.hit != -2 && (u.Cache == nil || u.Cache.HitRatio != tc.hit) {
			t.Errorf("%s: cache = %+v", tc.name, u.Cache)
		}
	}
}

// A hand-started Codex's tail still holds the cumulative total; how many
// calls made it is unknown there, not zero.
func TestManualCodexTailReadsTheSessionTotal(t *testing.T) {
	t.Parallel()
	u, ok := usageFromRecords("codex", []byte(strings.Join(readCodexUsageSample(t), "")))
	if !ok || u.Source != "codex" || u.Telemetry == nil || u.Telemetry.Requests != -1 || u.Telemetry.CacheReadTokens != 15893120 || u.Telemetry.OutputTokens != 80748 {
		t.Fatalf("usage = %+v telemetry %+v", u, u.Telemetry)
	}
	if u.Cache == nil || u.Cache.Requests != -1 || u.Cache.Misses != -1 || u.Cache.HitRatio != 15893120.0/16336686 {
		t.Fatalf("cache = %+v", u.Cache)
	}
}
