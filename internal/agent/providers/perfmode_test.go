package providers

import (
	"testing"
	"time"

	"loom/internal/perfmode"
)

func TestPerfModeProviderCaps(t *testing.T) {
	t.Cleanup(func() { perfmode.Refresh() })

	t.Setenv(perfmode.EnvVar, "high")
	perfmode.Refresh()
	if got := effectiveCLIRulesMaxInstanceCmdCacheEntries(); got != 1024 {
		t.Fatalf("high clirules entries = %d, want 1024", got)
	}
	if got := effectiveCLIRulesMaxInstanceCmdCacheBytes(); got != 256<<20 {
		t.Fatalf("high clirules bytes = %d, want 256MiB", got)
	}
	if got := effectiveMaxManualTails(); got != 256 {
		t.Fatalf("high maxManualTails = %d, want 256", got)
	}
	if got := effectiveManualTailIdle(); got != 24*time.Hour {
		t.Fatalf("high manualTailIdle = %v, want 24h", got)
	}
	if got := effectiveNativeTurnStaleAge(); got != 12*time.Hour {
		t.Fatalf("high nativeTurnStaleAge = %v, want 12h", got)
	}

	t.Setenv(perfmode.EnvVar, "eco")
	perfmode.Refresh()
	if got := effectiveCLIRulesMaxInstanceCmdCacheEntries(); got != 128 {
		t.Fatalf("eco clirules entries = %d, want 128", got)
	}
	if got := effectiveCLIRulesMaxInstanceCmdCacheBytes(); got != 64<<20 {
		t.Fatalf("eco clirules bytes = %d, want 64MiB", got)
	}
	if got := effectiveMaxManualTails(); got != 32 {
		t.Fatalf("eco maxManualTails = %d, want 32", got)
	}
	if got := effectiveManualTailIdle(); got != 10*time.Minute {
		t.Fatalf("eco manualTailIdle = %v, want 10m", got)
	}
	if got := effectiveNativeTurnStaleAge(); got != 30*time.Minute {
		t.Fatalf("eco nativeTurnStaleAge = %v, want 30m", got)
	}
}
