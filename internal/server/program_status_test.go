package server

import (
	"strings"
	"testing"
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
		state  string // "-" no status
		notify int
	}{
		{capIdle, "idle", 0},
		{capWorking, "working", 0},
		{capBlocked, "blocked", 0},
		{capDone, "done", 0},
		{capClear, "", 0},
		// A CLI's per-job statuses carry an id and do not describe the terminal.
		{"\x1b]7501;state=blocked:app=claude-code:id=job-1\x07", "-", 0},
		{"\x1b]7501;state=clear:id=job-1\x07", "-", 0},
		// The CLI's own probe, an unknown state and an unrelated OSC are not reports.
		{"\x1b]7501;?\x1b\\", "-", 0},
		{"\x1b]7501;state=rebooting:app=x\x07", "-", 0},
		{"\x1b]0;✳ Claude Code\x07", "-", 0},
		// Progress versus notifications.
		{capProgress, "-", 2},
		{"\x1b]9;4;0;\x07", "-", 2},
		{"\x1b]9;Claude needs your permission\x07", "-", 1},
		{"\x1b]9;4 tests failed\x07", "-", 1},
		{"\x1b]99;needs you\x07", "-", 1},
		{capNotify, "-", 1},
		{"\x1b]777;something;x\x07", "-", 0},
	} {
		got := scanAll(tc.in)
		var want []seenSignal
		if tc.state != "-" || tc.notify != 0 {
			want = []seenSignal{{nil, tc.notify}}
			if tc.state != "-" {
				want[0].status = &termStatus{State: tc.state}
			}
		}
		if len(got) != len(want) || len(got) == 1 && (got[0].notify != want[0].notify || (got[0].status == nil) != (want[0].status == nil) || got[0].status != nil && got[0].status.State != want[0].status.State) {
			t.Fatalf("%q: got %+v, want %+v", tc.in, got, want)
		}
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
