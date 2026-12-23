package model

import (
	"encoding/json"
	"testing"
	"time"
)

func TestTerminalAgentIdentityMatchesTimeEquality(t *testing.T) {
	t.Parallel()

	utcTime := time.Date(2026, 12, 24, 10, 0, 0, 500000000, time.UTC)
	plus8Loc := time.FixedZone("UTC+8", 8*3600)
	plus8Time := utcTime.In(plus8Loc)

	current := TerminalAgentIdentity{
		Engine:  "claude",
		PID:     4242,
		Start:   "123456789",
		Started: utcTime,
		Session: "sess-1",
	}

	// JSON round-trip with non-Z RFC3339 offset (+08:00) must match UTC current identity.
	rawJSON := `{"engine":"claude","pid":4242,"start":"123456789","started":"2026-12-24T18:00:00.5+08:00","session":"sess-1"}`
	var fromOffset TerminalAgentIdentity
	if err := json.Unmarshal([]byte(rawJSON), &fromOffset); err != nil {
		t.Fatal(err)
	}
	if !fromOffset.Matches(current) || !current.Matches(fromOffset) {
		t.Fatalf("expected +08:00 identity %+v and UTC identity %+v to match", fromOffset, current)
	}

	withPlus8 := current
	withPlus8.Started = plus8Time
	if !withPlus8.Matches(current) || !current.Matches(withPlus8) {
		t.Fatalf("expected FixedZone +08:00 and UTC identities to match")
	}

	// Monotonic-bearing time.Now() must match stripped / UTC copy of the same instant.
	monoNow := time.Now()
	withMono := current
	withMono.Started = monoNow
	withoutMono := current
	withoutMono.Started = monoNow.UTC().Round(0)
	if !withMono.Matches(withoutMono) || !withoutMono.Matches(withMono) {
		t.Fatalf("expected monotonic-bearing Started and stripped UTC Started to match")
	}

	// Managed run identity (Run != "", zero Started) matches cleanly.
	managed := TerminalAgentIdentity{Run: "run-1", Engine: "codex", Session: "sess-m"}
	if !managed.Matches(managed) {
		t.Fatal("expected valid managed identity to match itself")
	}

	// Invalid identity and single-field mismatches must not match.
	invalid := TerminalAgentIdentity{Engine: "claude", Session: "sess-1"}
	if invalid.Matches(invalid) {
		t.Fatal("invalid identity must never match")
	}
	diffStarted := current
	diffStarted.Started = utcTime.Add(time.Nanosecond)
	if current.Matches(diffStarted) {
		t.Fatal("different Started instants must not match")
	}
	diffSession := current
	diffSession.Session = "sess-2"
	if current.Matches(diffSession) {
		t.Fatal("different Session must not match")
	}
	diffPID := current
	diffPID.PID = 9999
	if current.Matches(diffPID) {
		t.Fatal("different PID must not match")
	}
	diffStart := current
	diffStart.Start = "other"
	if current.Matches(diffStart) {
		t.Fatal("different Start must not match")
	}
	diffEngine := current
	diffEngine.Engine = "codex"
	if current.Matches(diffEngine) {
		t.Fatal("different Engine must not match")
	}
	diffRun := managed
	diffRun.Run = "run-2"
	if managed.Matches(diffRun) {
		t.Fatal("different Run must not match")
	}
}
