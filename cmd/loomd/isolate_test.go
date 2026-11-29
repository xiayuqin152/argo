package main

import (
	"os"
	"testing"

	"loom/internal/testisolate"
)

// isolate runs a test that mutates process-wide environment in its own test
// process; see internal/testisolate. The test body itself is unchanged. The
// parent builds the shared loomd binary first so the child inherits it instead
// of rebuilding it.
func isolate(t *testing.T) bool {
	t.Helper()
	if os.Getenv("LOOM_TEST_ISOLATED_CHILD") != "1" && !testing.Short() {
		prepareSharedBuild()
	}
	return testisolate.Run(t)
}
