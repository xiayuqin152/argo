package index

import (
	"testing"
	"time"

	"loom/internal/perfmode"
)

func TestPerfModeDefaultIdleTimeout(t *testing.T) {
	t.Cleanup(func() { perfmode.Refresh() })

	t.Setenv(perfmode.EnvVar, "")
	perfmode.Refresh()
	mHigh, err := NewManager(Options{CacheDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer mHigh.Close()
	if mHigh.idleAfter != 24*time.Hour {
		t.Fatalf("high idleAfter = %v, want 24h", mHigh.idleAfter)
	}

	t.Setenv(perfmode.EnvVar, "eco")
	perfmode.Refresh()
	mEco, err := NewManager(Options{CacheDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer mEco.Close()
	if mEco.idleAfter != 30*time.Minute {
		t.Fatalf("eco idleAfter = %v, want 30m", mEco.idleAfter)
	}
}
