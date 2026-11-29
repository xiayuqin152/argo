package providers

import (
	"testing"

	"loom/internal/testisolate"
)

// isolate runs a test that mutates process-wide environment in its own test
// process; see internal/testisolate. The test body itself is unchanged.
func isolate(t *testing.T) bool {
	t.Helper()
	return testisolate.Run(t)
}
