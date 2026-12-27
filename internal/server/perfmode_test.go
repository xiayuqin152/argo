package server

import (
	"strconv"
	"testing"
	"time"

	"loom/internal/perfmode"
)

func TestUserTurnsCacheModeSwitch(t *testing.T) {
	t.Cleanup(func() { perfmode.Refresh() })
	switchTo := func(mode string) {
		t.Setenv(perfmode.EnvVar, mode)
		perfmode.Refresh()
	}
	var cache userTurnsCache
	st := fileStamp{ok: true}
	origin := terminalAgentIdentity{Engine: "codex", Session: "test"}
	body := make([]byte, ecoUserTurnsCacheMaxEntry+1)
	for range 2 {
		switchTo("high")
		for i := range ecoUserTurnsCacheMaxEntries + 1 {
			cache.put(origin, strconv.Itoa(i), st, fileStamp{}, []byte("x"), "small")
		}
		cache.put(origin, "large", st, fileStamp{}, body, "large")
		if _, _, ok := cache.get(origin, "large", st, fileStamp{}); !ok {
			t.Fatal("high discarded a valid entry")
		}
		switchTo("eco")
		if _, _, ok := cache.get(origin, "large", st, fileStamp{}); ok || cache.total != ecoUserTurnsCacheMaxEntries {
			t.Fatalf("eco retained oversized or excess entries: hit=%v bytes=%d", ok, cache.total)
		}
		if _, _, ok := cache.get(origin, "0", st, fileStamp{}); ok {
			t.Fatal("eco retained the least recently used entry")
		}
	}
	switchTo("high")
	for i := range ecoUserTurnsCacheMaxTotal/ecoUserTurnsCacheMaxEntry + 1 {
		cache.put(origin, strconv.Itoa(i), st, fileStamp{}, body[:ecoUserTurnsCacheMaxEntry], "medium")
	}
	switchTo("eco")
	if _, _, ok := cache.get(origin, "1", st, fileStamp{}); !ok || cache.total != ecoUserTurnsCacheMaxTotal {
		t.Fatalf("eco byte limit: hit=%v bytes=%d", ok, cache.total)
	}
}

func TestPerfModeServerCapsAndClosedRunPrune(t *testing.T) {
	t.Cleanup(func() { perfmode.Refresh() })

	t.Setenv(perfmode.EnvVar, "")
	perfmode.Refresh()
	if got := effectiveClosedCachedRuns(); got != 64 {
		t.Fatalf("high closed cached runs = %d, want 64", got)
	}
	if got := effectiveCompleteCacheTTL(); got != 30*time.Second {
		t.Fatalf("high complete TTL = %v, want 30s", got)
	}
	if got := effectiveCompleteCacheEntries(); got != 64 {
		t.Fatalf("high complete entries = %d, want 64", got)
	}
	if got := effectiveQuickCacheTTL(); got != 5*time.Minute {
		t.Fatalf("high quick TTL = %v, want 5m", got)
	}
	if got := effectiveQuickCacheRoots(); got != 64 {
		t.Fatalf("high quick roots = %d, want 64", got)
	}
	if n, entry, total := effectiveUserTurnsCacheLimits(); n != 256 || entry != 16<<20 || total != 128<<20 {
		t.Fatalf("high userTurns limits = (%d, %d, %d), want (256, 16MiB, 128MiB)", n, entry, total)
	}

	t.Setenv(perfmode.EnvVar, "eco")
	perfmode.Refresh()
	if got := effectiveClosedCachedRuns(); got != 0 {
		t.Fatalf("eco closed cached runs = %d, want 0", got)
	}
	if got := effectiveCompleteCacheTTL(); got != 2*time.Second {
		t.Fatalf("eco complete TTL = %v, want 2s", got)
	}
	if got := effectiveCompleteCacheEntries(); got != 8 {
		t.Fatalf("eco complete entries = %d, want 8", got)
	}
	if got := effectiveQuickCacheTTL(); got != 30*time.Second {
		t.Fatalf("eco quick TTL = %v, want 30s", got)
	}
	if got := effectiveQuickCacheRoots(); got != 8 {
		t.Fatalf("eco quick roots = %d, want 8", got)
	}
	if n, entry, total := effectiveUserTurnsCacheLimits(); n != 64 || entry != 4<<20 || total != 16<<20 {
		t.Fatalf("eco userTurns limits = (%d, %d, %d), want (64, 4MiB, 16MiB)", n, entry, total)
	}

	// Verify agentHub.prune immediately drops closed runs in eco mode (limit=0)
	// and retains them in high mode (limit=64).
	hub := &agentHub{runs: map[string]*agentRun{
		"live":   {lastAccess: 1},
		"closed": {lastAccess: 2},
	}}
	hub.prune(map[string]bool{"live": true})
	if _, kept := hub.runs["closed"]; kept {
		t.Fatalf("eco prune must drop closed run immediately")
	}

	t.Setenv(perfmode.EnvVar, "high")
	perfmode.Refresh()
	hub.runs["closed"] = &agentRun{lastAccess: 3}
	hub.prune(map[string]bool{"live": true})
	if e := hub.runs["closed"]; e == nil || !e.closed.Load() {
		t.Fatalf("high prune must retain closed run marked closed")
	}
}
