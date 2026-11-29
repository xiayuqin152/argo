package main

import (
	"errors"
	"testing"

	"loom/internal/agent/providers"
	"loom/internal/control"
)

// docs/api.md v1.36: a start that refuses during validation (including an
// already existing race name) is a usage error: nothing was created and the
// same command cannot succeed later. A pick refusal is an operation failure.
func TestRaceStartValidationRefusalsAreUsageErrors(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"invalid", "conflict"} {
		err := raceStartError(&providers.RaceError{Kind: kind, Msg: "refused"})
		if code := control.ExitCode(err); code != control.CodeUsage {
			t.Fatalf("start %s: exit %d, want %d (%v)", kind, code, control.CodeUsage, err)
		}
	}
	if code := control.ExitCode(raceStartError(errors.New("member failed to start"))); code != control.CodeFailed {
		t.Fatalf("start runtime failure: exit %d, want %d", code, control.CodeFailed)
	}
	if code := control.ExitCode(raceError(&providers.RaceError{Kind: "conflict", Msg: "pick refused"})); code != control.CodeFailed {
		t.Fatalf("pick conflict: exit %d, want %d", code, control.CodeFailed)
	}
}
