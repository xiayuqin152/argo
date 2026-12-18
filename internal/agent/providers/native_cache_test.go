package providers

import (
	"context"
	"testing"
	"time"
)

func TestNativeTurnsClaudeCacheFollowsLastAssistantUsage(t *testing.T) {
	s, appendRecords := nativeTurnFixture(t, "claude")
	now := time.Now().UTC().Truncate(time.Second)
	record := func(at time.Time, usage map[string]any) map[string]any {
		return map[string]any{"type": "assistant", "sessionId": s.ID, "uuid": at.String(), "timestamp": at.Format(time.RFC3339Nano), "message": map[string]any{"role": "assistant", "content": "answer", "usage": usage}}
	}
	var tails NativeTurns
	check := func(at time.Time, ttl time.Duration, tokens int) {
		t.Helper()
		a, err := tails.Snapshot(context.Background(), s)
		if err != nil || a.Usage.Cache == nil || !a.Usage.Cache.ExpiresAt.Equal(at.Add(ttl)) || a.Usage.Context != tokens {
			t.Fatalf("usage=%+v cache=%+v err=%v", a.Usage, a.Usage.Cache, err)
		}
	}
	appendRecords(record(now, map[string]any{"input_tokens": 1000, "cache_creation_input_tokens": 100_000, "cache_read_input_tokens": 200_000, "output_tokens": 7777, "cache_creation": map[string]any{"ephemeral_5m_input_tokens": 100_000}}))
	check(now, 5*time.Minute, 301_000)
	// The newest usage chooses its own tier, even if it is a smaller prompt.
	appendRecords(record(now.Add(time.Minute), map[string]any{"input_tokens": 12, "cache_read_input_tokens": 80, "cache_creation": map[string]any{"ephemeral_1h_input_tokens": 50, "ephemeral_5m_input_tokens": 100}}))
	check(now.Add(time.Minute), time.Hour, 92)
	// None of these events refresh the cache or claim another session's TTL.
	other := record(now.Add(2*time.Minute), map[string]any{"input_tokens": 9999})
	other["sessionId"] = "another-session"
	side := record(now.Add(3*time.Minute), map[string]any{"input_tokens": 9999})
	side["isSidechain"] = true
	user := record(now.Add(4*time.Minute), map[string]any{"input_tokens": 9999})
	user["type"] = "user"
	appendRecords(other, side, user, record(now.Add(5*time.Minute), nil), map[string]any{"type": "progress", "timestamp": now.Add(6 * time.Minute).Format(time.RFC3339Nano)})
	check(now.Add(time.Minute), time.Hour, 92)
	// Read-only usage has no write tier: per contract it selects 5m again.
	appendRecords(record(now.Add(7*time.Minute), map[string]any{"input_tokens": 10, "cache_read_input_tokens": 400_000}))
	check(now.Add(7*time.Minute), 5*time.Minute, 400_010)
	appendRecords(record(now.Add(8*time.Minute), map[string]any{"cache_creation": map[string]any{"ephemeral_1h_input_tokens": 0}}))
	check(now.Add(8*time.Minute), 5*time.Minute, 0)
	bad := record(now, map[string]any{"input_tokens": 1})
	bad["timestamp"] = "invalid"
	appendRecords(bad)
	a, err := tails.Snapshot(context.Background(), s)
	if err != nil || a.Usage.Cache != nil {
		t.Fatalf("invalid timestamp created cache: %+v %v", a.Usage.Cache, err)
	}
}

func TestNativeTurnsClaudeCacheIgnoresSyntheticErrorsAndSubagents(t *testing.T) {
	s, appendRecords := nativeTurnFixture(t, "claude")
	t0 := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	makeAssistant := func(at time.Time, modelName string, usage map[string]any) map[string]any {
		return map[string]any{
			"type": "assistant", "sessionId": s.ID, "uuid": "u-" + at.Format(time.RFC3339Nano),
			"timestamp": at.Format(time.RFC3339Nano),
			"message": map[string]any{
				"role": "assistant", "model": modelName, "content": "answer", "usage": usage,
			},
		}
	}

	var tails NativeTurns
	check := func(wantAt time.Time, wantTTL time.Duration, wantTokens int, wantModel string) {
		t.Helper()
		a, err := tails.Snapshot(context.Background(), s)
		if err != nil {
			t.Fatalf("Snapshot: %v", err)
		}
		if a.Usage.Context != wantTokens || !a.Usage.At.Equal(wantAt) || a.Usage.Model != wantModel {
			t.Fatalf("usage = %+v, want context=%d at=%v model=%q", a.Usage, wantTokens, wantAt, wantModel)
		}
		if a.Usage.Cache == nil || !a.Usage.Cache.ExpiresAt.Equal(wantAt.Add(wantTTL)) {
			t.Fatalf("cache = %+v, want expires=%v", a.Usage.Cache, wantAt.Add(wantTTL))
		}
	}

	// Normal assistant turn sets 180k context and a 1h prompt cache TTL.
	appendRecords(makeAssistant(t0, "claude-opus-4-6", map[string]any{
		"input_tokens":                1000,
		"cache_creation_input_tokens": 79_000,
		"cache_read_input_tokens":     100_000,
		"cache_creation":              map[string]any{"ephemeral_1h_input_tokens": 79_000},
	}))
	check(t0, time.Hour, 180_000, "claude-opus-4-6")

	// Wire path: synthetic API error (zero tokens), API error with non-zero tokens,
	// <synthetic> model with non-zero tokens, and subagent parent_tool_use_id.
	wireErrZero := makeAssistant(t0.Add(10*time.Minute), "<synthetic>", map[string]any{
		"input_tokens": 0, "cache_creation_input_tokens": 0, "cache_read_input_tokens": 0,
	})
	wireErrZero["isApiErrorMessage"] = true

	wireErrNonZero := makeAssistant(t0.Add(11*time.Minute), "claude-opus-4-6", map[string]any{"input_tokens": 500})
	wireErrNonZero["isApiErrorMessage"] = true

	wireSyntheticNonZero := makeAssistant(t0.Add(12*time.Minute), "<synthetic>", map[string]any{"input_tokens": 700})

	wireSubagent := makeAssistant(t0.Add(13*time.Minute), "claude-haiku-4-5", map[string]any{"input_tokens": 500})
	wireSubagent["isSidechain"] = false
	wireSubagent["parent_tool_use_id"] = "toolu_sub_wire"

	appendRecords(wireErrZero, wireErrNonZero, wireSyntheticNonZero, wireSubagent)
	check(t0, time.Hour, 180_000, "claude-opus-4-6")

	// Fallback path: non-bool isMeta forces *json.UnmarshalTypeError -> fallback() -> applyRecord + claudeCache.
	fallbackErrZero := makeAssistant(t0.Add(14*time.Minute), "<synthetic>", map[string]any{
		"input_tokens": 0, "cache_creation_input_tokens": 0, "cache_read_input_tokens": 0,
	})
	fallbackErrZero["isMeta"] = "force-fallback"
	fallbackErrZero["isApiErrorMessage"] = true

	fallbackErrNonZero := makeAssistant(t0.Add(15*time.Minute), "claude-opus-4-6", map[string]any{"input_tokens": 600})
	fallbackErrNonZero["isMeta"] = "force-fallback"
	fallbackErrNonZero["isApiErrorMessage"] = true

	fallbackSyntheticNonZero := makeAssistant(t0.Add(16*time.Minute), "<synthetic>", map[string]any{"input_tokens": 800})
	fallbackSyntheticNonZero["isMeta"] = "force-fallback"

	fallbackSubagent := makeAssistant(t0.Add(17*time.Minute), "claude-haiku-4-5", map[string]any{"input_tokens": 400})
	fallbackSubagent["isMeta"] = "force-fallback"
	fallbackSubagent["isSidechain"] = false
	fallbackSubagent["parent_tool_use_id"] = "toolu_sub_fallback"

	appendRecords(fallbackErrZero, fallbackErrNonZero, fallbackSyntheticNonZero, fallbackSubagent)
	check(t0, time.Hour, 180_000, "claude-opus-4-6")

	// Confirm the fallback path still updates usage/cache for genuine assistant records.
	tReal := t0.Add(18 * time.Minute)
	fallbackReal := makeAssistant(tReal, "claude-sonnet-4-6", map[string]any{
		"input_tokens": 2000, "cache_read_input_tokens": 50_000,
	})
	fallbackReal["isMeta"] = "force-fallback"
	appendRecords(fallbackReal)
	check(tReal, 5*time.Minute, 52_000, "claude-sonnet-4-6")
}

func TestNativeTurnsCodexDoesNotInferCacheTTL(t *testing.T) {
	s, appendRecords := nativeTurnFixture(t, "codex")
	appendRecords(map[string]any{"type": "event_msg", "timestamp": time.Now().UTC().Format(time.RFC3339Nano), "payload": map[string]any{"type": "token_count", "info": map[string]any{"last_token_usage": map[string]any{"input_tokens": 1000, "cached_input_tokens": 900, "total_tokens": 1100}}}})
	var tails NativeTurns
	a, err := tails.Snapshot(context.Background(), s)
	if err != nil || a.Usage.Cache != nil && !a.Usage.Cache.ExpiresAt.IsZero() {
		t.Fatalf("Codex inferred expiry: %+v %v", a.Usage.Cache, err)
	}
}
