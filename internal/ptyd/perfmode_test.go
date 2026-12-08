package ptyd

import (
	"testing"

	"loom/internal/perfmode"
)

func TestPerfModeScreenCaps(t *testing.T) {
	t.Cleanup(func() { perfmode.Refresh() })

	t.Setenv(perfmode.EnvVar, "high")
	perfmode.Refresh()
	if got := effectiveAltScreenIncrementalBytes(); got != 64<<20 {
		t.Fatalf("high alt-screen incremental cap = %d, want %d", got, 64<<20)
	}
	if got := effectiveCachedScreenEmulators(); got != 64 {
		t.Fatalf("high cached screen emulators = %d, want 64", got)
	}

	t.Setenv(perfmode.EnvVar, "eco")
	perfmode.Refresh()
	if got := effectiveAltScreenIncrementalBytes(); got != 4<<20 {
		t.Fatalf("eco alt-screen incremental cap = %d, want %d", got, 4<<20)
	}
	if got := effectiveCachedScreenEmulators(); got != 4 {
		t.Fatalf("eco cached screen emulators = %d, want 4", got)
	}

	// Explicit test override still wins over mode default.
	prev := maxCachedScreenEmulators
	maxCachedScreenEmulators = 2
	t.Cleanup(func() { maxCachedScreenEmulators = prev })
	if got := effectiveCachedScreenEmulators(); got != 2 {
		t.Fatalf("explicit override = %d, want 2", got)
	}
}
