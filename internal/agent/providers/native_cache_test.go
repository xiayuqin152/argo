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

func TestNativeTurnsCodexDoesNotInferCacheTTL(t *testing.T) {
	s, appendRecords := nativeTurnFixture(t, "codex")
	appendRecords(map[string]any{"type": "event_msg", "timestamp": time.Now().UTC().Format(time.RFC3339Nano), "payload": map[string]any{"type": "token_count", "info": map[string]any{"last_token_usage": map[string]any{"input_tokens": 1000, "cached_input_tokens": 900, "total_tokens": 1100}}}})
	var tails NativeTurns
	a, err := tails.Snapshot(context.Background(), s)
	if err != nil || a.Usage.Cache != nil && !a.Usage.Cache.ExpiresAt.IsZero() {
		t.Fatalf("Codex inferred expiry: %+v %v", a.Usage.Cache, err)
	}
}
