package main

import (
	"os"
	"testing"

	"loom/internal/procid"
	"loom/internal/testisolate"
)

func init() {
	operatorAncestorBoundary = func(pid int, start string) bool {
		testOwner := os.Getenv("ARGO_GO_TEST_OWNER")
		testScope := os.Getenv("ARGO_GO_TEST_SCOPE")
		testHome := os.Getenv("LOOM_TEST_HOME")
		if testOwner == "" && testScope == "" && testHome == "" {
			return false
		}
		env, ok := procid.Env(pid, start, "ARGO_GO_TEST_OWNER", "ARGO_GO_TEST_SCOPE", "LOOM_TEST_HOME")
		if !ok {
			return false
		}
		if testOwner != "" && env["ARGO_GO_TEST_OWNER"] != testOwner {
			return false
		}
		if testScope != "" && env["ARGO_GO_TEST_SCOPE"] != testScope {
			return false
		}
		if testHome != "" && env["LOOM_TEST_HOME"] != testHome {
			return false
		}
		return true
	}
}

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
