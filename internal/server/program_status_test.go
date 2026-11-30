package server

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// Sequences captured from Claude Code 2.1.318 in a PTY that answered its
// OSC 7501 probe (and 2.1.289 under TERM_PROGRAM=ghostty for 9;4), see the
// osc_signals report.
const (
	capIdle     = "\x1b]7501;state=idle:app=claude-code\x1b\\"
	capWorking  = "\x1b]7501;state=working:app=claude-code\x07"
	capBlocked  = "\x1b]7501;state=blocked:app=claude-code:kind=permission:msg=YXBwcm92ZSBCYXNoOiB0b3VjaCAvdG1wL29zYy1zaWctd29yay9uZXZlci1ydW4teA==\x1b\\"
	capDone     = "\x1b]7501;state=done:app=claude-code\x1b\\"
	capClear    = "\x1b]7501;state=clear\x1b\\"
	capProgress = "\x1b]9;4;3;\x07"
	capNotify   = "\x1b]777;notify;Claude Code;Claude needs your permission\x07"
)

type seenSignal struct {
	status *termStatus
	notify int
}

func scanAll(chunks ...string) []seenSignal {
	var sc oscScanner
	var out []seenSignal
	for _, c := range chunks {
		sc.feed([]byte(c), func(osc []byte) {
			st, n := parseSignal(osc)
			if st != nil || n != 0 {
				out = append(out, seenSignal{st, n})
			}
		})
	}
	return out
}

func TestParseProgramStatus(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		in     string
		id     string
		state  string // "-" no status
		notify int
	}{
		{capIdle, "", "idle", 0},
		{capWorking, "", "working", 0},
		{capBlocked, "", "blocked", 0},
		{capDone, "", "done", 0},
		{capClear, "", "", 0},
		// Per-job secondary statuses carry an id and are tracked in termSignals.secondary.
		{"\x1b]7501;state=working:app=claude-code:id=job-1\x07", "job-1", "working", 0},
		{"\x1b]7501;state=blocked:app=claude-code:id=job-1\x07", "job-1", "blocked", 0},
		{"\x1b]7501;state=clear:id=job-1\x07", "job-1", "", 0},
		{"\x1b]7501;{\"state\":\"working\",\"id\":\"wf-2\"}\x1b\\", "wf-2", "working", 0},
		{"\x1b]7501;{\"state\":\"done\",\"id\":\"wf-2\"}\x1b\\", "wf-2", "done", 0},
		// The CLI's own probe, an unknown state and an unrelated OSC are not reports.
		{"\x1b]7501;?\x1b\\", "", "-", 0},
		{"\x1b]7501;state=rebooting:app=x\x07", "", "-", 0},
		{"\x1b]0;✳ Claude Code\x07", "", "-", 0},
		// Progress versus notifications.
		{capProgress, "", "-", 2},
		{"\x1b]9;4;0;\x07", "", "-", 2},
		{"\x1b]9;Claude needs your permission\x07", "", "-", 1},
		{"\x1b]9;4 tests failed\x07", "", "-", 1},
		{"\x1b]99;needs you\x07", "", "-", 1},
		{capNotify, "", "-", 1},
		{"\x1b]777;something;x\x07", "", "-", 0},
	} {
		got := scanAll(tc.in)
		var want []seenSignal
		if tc.state != "-" || tc.notify != 0 {
			want = []seenSignal{{nil, tc.notify}}
			if tc.state != "-" {
				want[0].status = &termStatus{ID: tc.id, State: tc.state}
			}
		}
		if len(got) != len(want) || len(got) == 1 && (got[0].notify != want[0].notify || (got[0].status == nil) != (want[0].status == nil) || got[0].status != nil && (got[0].status.State != want[0].status.State || got[0].status.ID != want[0].status.ID)) {
			t.Fatalf("%q: got %+v, want %+v", tc.in, got, want)
		}
	}
}

func TestTermSignalsSecondaryStatuses(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	sig := termSignals{ok: true}
	if sig.hasWorkingSecondary() {
		t.Fatal("empty signals should not report working secondary")
	}

	// Working and blocked secondary statuses are tracked without disturbing primary.
	sig.applyStatus(termStatus{State: "done"}, base)
	sig.applyStatus(termStatus{ID: "job-1", State: "working"}, base.Add(time.Second))
	sig.applyStatus(termStatus{ID: "job-2", State: "blocked"}, base.Add(2*time.Second))
	if sig.status.State != "done" {
		t.Fatalf("primary status mutated by secondary: %+v", sig.status)
	}
	if at, ok := sig.secondaryWorking(); !ok || !at.Equal(base.Add(time.Second)) {
		t.Fatalf("secondaryWorking = (%v, %v), want (%v, true)", at, ok, base.Add(time.Second))
	}

	// Cloned snapshot is independent of subsequent mutations.
	snap := sig.clone()
	sig.applyStatus(termStatus{ID: "job-1", State: "done"}, base.Add(3*time.Second))
	if !snap.hasWorkingSecondary() {
		t.Fatal("clone lost secondary entry on later mutation")
	}
	if sig.hasWorkingSecondary() {
		t.Fatal("done secondary job should no longer report working")
	}
	if len(sig.secondary) != 1 {
		t.Fatalf("expected only blocked job-2 remaining, got %+v", sig.secondary)
	}

	// Clearing or marking idle removes the secondary entry.
	sig.applyStatus(termStatus{ID: "job-2", State: "idle"}, base.Add(4*time.Second))
	if sig.secondary != nil {
		t.Fatalf("expected nil map after last secondary cleared, got %+v", sig.secondary)
	}
	sig.applyStatus(termStatus{ID: "job-3", State: "working"}, base.Add(5*time.Second))
	sig.applyStatus(termStatus{ID: "job-3", State: ""}, base.Add(6*time.Second))
	if sig.hasWorkingSecondary() || sig.secondary != nil {
		t.Fatalf("clear must drop secondary entry: %+v", sig.secondary)
	}

	// Bounded to maxSecondaryStatuses (64) entries by evicting oldest.
	for i := 0; i < maxSecondaryStatuses+10; i++ {
		sig.applyStatus(termStatus{ID: fmt.Sprintf("j-%03d", i), State: "working"}, base.Add(time.Duration(i)*time.Second))
	}
	if len(sig.secondary) != maxSecondaryStatuses {
		t.Fatalf("secondary len = %d, want %d", len(sig.secondary), maxSecondaryStatuses)
	}
	if _, evicted := sig.secondary["j-000"]; evicted {
		t.Fatal("oldest secondary entry j-000 should have been evicted")
	}
	if _, kept := sig.secondary[fmt.Sprintf("j-%03d", maxSecondaryStatuses+9)]; !kept {
		t.Fatal("newest secondary entry should be retained")
	}
}

// Output may split a sequence anywhere, including between ESC and '\'.
func TestOscScannerSplits(t *testing.T) {
	t.Parallel()
	stream := "plain \x1b[1mbold\x1b[0m " + capWorking + "text" + capProgress + capBlocked + "\x1b[c" + capDone
	for cut := 1; cut < len(stream); cut++ {
		got := scanAll(stream[:cut], stream[cut:])
		if len(got) != 4 || got[0].status.State != "working" || got[1].notify != 2 || got[2].status.State != "blocked" || got[3].status.State != "done" {
			t.Fatalf("cut %d: %+v", cut, got)
		}
	}
	var one []string
	for i := range stream {
		one = append(one, stream[i:i+1])
	}
	if got := scanAll(one...); len(got) != 4 {
		t.Fatalf("byte by byte: %+v", got)
	}
}

func TestOscScannerEdges(t *testing.T) {
	t.Parallel()
	// A payload longer than oscKeep (7501's base64 msg may run to kilobytes)
	// keeps its leading fields.
	long := "\x1b]7501;state=blocked:app=claude-code:kind=question:msg=" + strings.Repeat("QUJD", 3000) + "\x1b\\"
	if got := scanAll(long, capDone); len(got) != 2 || got[0].status.State != "blocked" || got[1].status.State != "done" {
		t.Fatalf("long payload: %+v", got)
	}
	// ESC inside an OSC ends it unterminated (no dispatch) and starts the next
	// sequence; CAN cancels.
	if got := scanAll("\x1b]7501;state=blocked\x1b" + capWorking[1:]); len(got) != 1 || got[0].status.State != "working" {
		t.Fatalf("aborted OSC: %+v", got)
	}
	if got := scanAll("\x1b]7501;state=blocked\x18" + capIdle); len(got) != 1 || got[0].status.State != "idle" {
		t.Fatalf("cancelled OSC: %+v", got)
	}
}
