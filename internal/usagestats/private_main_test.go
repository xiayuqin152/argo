package usagestats

import (
	"os"
	"testing"

	"loom/internal/testisolate"
)

func TestMain(m *testing.M) {
	// The controlled cleanup child shares its parent's private fixture.
	if os.Getenv("LOOM_SCAN_CLEANUP_RECEIPT") != "" {
		os.Exit(testisolate.Helper(m.Run))
	}
	os.Exit(testisolate.Main(m.Run))
}
