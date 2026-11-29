package server

import (
	"testing"

	"loom/internal/testisolate"
)

// isolate runs a test that changes process-wide environment in its own test
// process; see internal/testisolate. newEnv installs HOME/XDG/PATH with
// t.Setenv, which Go forbids in a parallel test and which cannot be shared
// with another test running at the same time.
func isolate(t *testing.T) bool {
	t.Helper()
	return testisolate.Run(t)
}
