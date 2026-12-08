package review

import (
	"testing"

	"loom/internal/perfmode"
)

func TestPerfModeReflogCacheLimit(t *testing.T) {
	t.Cleanup(func() { perfmode.Refresh() })

	t.Setenv(perfmode.EnvVar, "high")
	perfmode.Refresh()
	if got := effectiveReflogCache(); got != 1024 {
		t.Fatalf("high reflog cache = %d, want 1024", got)
	}

	t.Setenv(perfmode.EnvVar, "eco")
	perfmode.Refresh()
	if got := effectiveReflogCache(); got != 128 {
		t.Fatalf("eco reflog cache = %d, want 128", got)
	}
}
