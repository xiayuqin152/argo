package supervise

import (
	"os"
	"testing"

	"loom/internal/testisolate"
)

func TestMain(m *testing.M) {
	// Fake serve helpers share the parent test process's private context so they
	// do not spawn nested resource watchers or intercept SIGTERM.
	if os.Getenv("FAKE_PLAN") != "" {
		os.Exit(testisolate.Helper(m.Run))
	}
	os.Exit(testisolate.Main(m.Run))
}
