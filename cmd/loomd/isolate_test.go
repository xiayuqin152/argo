package main

import (
	"os"
	"os/exec"
	"runtime"
	"testing"

	"loom/internal/agent/providers"
	"loom/internal/procid"
	"loom/internal/testisolate"
	"loom/internal/userscope"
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

// runOutsideInheritedTermScopeForTest moves a test's production-binary child
// command out of an inherited outer argo-term-*/loom-term-* scope into a
// transient non-terminal scope when `go test` itself runs inside an Argo
// terminal. Production binaries ignore test env vars and enforce Fix 2's
// terminal-scope authority check against the host state directory, so a test
// executing an un-tagged production binary must run outside the outer Agent's
// terminal scope.
func runOutsideInheritedTermScopeForTest(cmd *exec.Cmd) {
	if runtime.GOOS != "linux" || providers.IgnoredOuterTermScope() == "" {
		return
	}
	if !userscope.IsTerminalScopeUnit(userscope.CurrentUnit()) {
		return
	}
	bin, err := exec.LookPath("systemd-run")
	if err != nil {
		if _, serr := os.Stat("/usr/bin/systemd-run"); serr == nil {
			bin = "/usr/bin/systemd-run"
		} else {
			return
		}
	}
	if err := exec.Command(bin, "--user", "--scope", "--quiet", "--collect", "--", "true").Run(); err != nil {
		return
	}
	unit := userscope.DaemonUnit("test")
	args := []string{bin, "--user", "--scope", "--quiet", "--collect", "--unit=" + unit, "--", cmd.Path}
	cmd.Args = append(args, cmd.Args[1:]...)
	cmd.Path = bin
}
