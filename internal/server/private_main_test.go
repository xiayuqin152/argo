package server

import (
	"errors"
	"os"
	"testing"

	"loom/internal/agent/providers"
	"loom/internal/testisolate"
	"loom/internal/userscope"
)

// TestMain gives the tests a private HOME/XDG, an empty agent CLI detection
// directory and a PATH without any installed agent CLI, so no test ever runs
// a CLI from the real PATH. A test binary re-run as a helper process keeps
// its parent's context.
func TestMain(m *testing.M) {
	providers.IgnoreOuterTermScopeForTest()
	if unit := providers.IgnoredOuterTermScope(); unit != "" && os.Getenv("ARGO_GO_TEST_OUTER_TERM_SCOPE") == "" {
		_ = os.Setenv("ARGO_GO_TEST_OUTER_TERM_SCOPE", unit)
	}
	if outerUnit, _, err := userscope.Members(os.Getpid()); err == nil && outerUnit != "" {
		origScopeMembers := scopeMembers
		scopeMembers = func(pid int) (string, []int, error) {
			unit, pids, err := origScopeMembers(pid)
			if err == nil && unit == outerUnit {
				return "", nil, errors.New("inherited outer test-runner scope")
			}
			return unit, pids, err
		}
	}
	if os.Getenv("LOOM_REPLY_HOOK_CHILD") == "1" {
		os.Exit(testisolate.Helper(m.Run))
	}
	os.Exit(testisolate.Main(m.Run))
}
