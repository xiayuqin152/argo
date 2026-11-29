package model

import (
	"testing"
	"time"
)

func TestEndRefines(t *testing.T) {
	for _, c := range []struct {
		cur, next string
		want      bool
	}{
		{"", EndPTYDRestart, true},
		{"", EndUserClose, true},
		{EndHangup, EndUserClose, true},
		{EndHangup, EndPTYDRestart, true},
		{EndPTYDRestart, EndPTYDRestart, false},
		{EndUserClose, EndPTYDRestart, false},
		// The CLI ended by itself before any hangup: nothing replaces it.
		{EndExit, EndPTYDRestart, false},
		{EndExit, EndUserClose, false},
		{EndSignal(6), EndPTYDRestart, false},
	} {
		if got := EndRefines(c.cur, c.next); got != c.want {
			t.Errorf("EndRefines(%q, %q) = %v, want %v", c.cur, c.next, got, c.want)
		}
	}
	if EndSignal(9) != "signal:9" {
		t.Fatal(EndSignal(9))
	}
}

func TestEndReadsTheLostNoteOnlyForTheSameRunningLaunch(t *testing.T) {
	at := time.Date(2026, 11, 5, 20, 0, 0, 0, time.UTC)
	running := Runtime{LaunchID: "L1"}
	lost := EndNote{LaunchID: "L1", LostAt: &at}
	if r, when := running.End(lost); r != EndPTYDLost || !when.Equal(at) {
		t.Fatalf("running + lost note: %q %v", r, when)
	}
	if r, _ := running.End(EndNote{LaunchID: "L0", LostAt: &at}); r != "" {
		t.Fatalf("another launch's note: %q", r)
	}
	if r, _ := running.End(EndNote{LaunchID: "L1"}); r != "" {
		t.Fatalf("note without LostAt: %q", r)
	}
	// Once the wrapper writes its own end, that is the reason.
	exited := Runtime{LaunchID: "L1", Exited: &at, EndReason: EndHangup}
	if r, _ := exited.End(lost); r != EndHangup {
		t.Fatalf("ended launch: %q", r)
	}
}
