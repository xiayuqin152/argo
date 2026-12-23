//go:build argo_test_bin

package main

import (
	"os"

	"loom/internal/agent/providers"
	"loom/internal/procid"
	"loom/internal/ptyd"
	"loom/internal/server"
)

func init() {
	testBinaryIsolated = true
	operatorAncestorBoundary = testBoundaryAllowsAncestor
	providers.SetTermScopeTestIsolatedForTest(testBoundaryAllowsAncestor)
	if unit := os.Getenv("ARGO_GO_TEST_OUTER_TERM_SCOPE"); unit != "" {
		providers.IgnoreOuterTermScopeUnitForTest(unit)
		ptyd.IgnoreOuterScopeUnitForTest(unit)
		server.IgnoreOuterScopeUnitForTest(unit)
	}
}

func testBoundaryAllowsAncestor(pid int, start string) bool {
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
