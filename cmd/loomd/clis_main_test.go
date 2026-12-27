package main

import (
	"os"
	"testing"

	"loom/internal/agent/providers"
	"loom/internal/loginenv"
	"loom/internal/testisolate"
)

// Keep the package default HOME/XDG private through shared-build cleanup too.
func TestMain(m *testing.M) {
	providers.IgnoreOuterTermScopeForTest()
	if unit := providers.IgnoredOuterTermScope(); unit != "" && os.Getenv("ARGO_GO_TEST_OUTER_TERM_SCOPE") == "" {
		_ = os.Setenv("ARGO_GO_TEST_OUTER_TERM_SCOPE", unit)
	}
	// The doctor's login-shell snapshot ends with `<this binary> _env`
	// (loginenv); answer it as loomd does instead of running the tests.
	if len(os.Args) > 1 && os.Args[1] == "_env" {
		loginenv.Dump(os.Stdout)
		os.Exit(0)
	}
	if os.Getenv("ARGO_TEST_V141_CLI_CHILD") != "" || os.Getenv("ARGO_TEST_V148_ORPHAN_DAEMON_CHILD") != "" {
		os.Exit(testisolate.Helper(m.Run))
	}
	os.Exit(testisolate.Main(func() int { return runTests(m) }))
}

func runTests(m *testing.M) int {
	code := m.Run()
	removeSharedBuild()
	return code
}
