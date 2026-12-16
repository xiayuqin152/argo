package server

import (
	"fmt"
	"strings"
	"sync"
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
			st, ok, n := parseSignal(osc)
			if ok || n != 0 {
				var ptr *termStatus
				if ok {
					cp := st
					ptr = &cp
				}
				out = append(out, seenSignal{ptr, n})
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

func TestProgramStatusExactLimitPreservesJobID(t *testing.T) {
	const head, tail = "7501;state=working:msg=", ":id=job"
	body := head + strings.Repeat("a", oscKeep-len(head)-len(tail)) + tail
	for _, suffix := range []string{"\x07", ":title=more\x07"} {
		if got := scanAll("\x1b]"+body, suffix); len(got) != 1 || got[0].status == nil || got[0].status.ID != "job" {
			t.Fatalf("complete job at oscKeep lost its ID before %q: %+v", suffix, got)
		}
	}
	if got := scanAll("\x1b]"+body, "-continued\x07"); len(got) != 0 {
		t.Fatalf("truncated job ID became a report: %+v", got)
	}
}

func TestProgramStatusParseEdgesAndOwnership(t *testing.T) {
	t.Parallel()
	// Bare state token clears prior state.
	if st, ok, n := parseSignal([]byte("7501;state=working:state")); ok || n != 0 || st != (termStatus{}) {
		t.Fatalf("bare state token should clear state: got (%+v, %v, %d)", st, ok, n)
	}
	// Repeated keys are last-wins.
	if st, ok, n := parseSignal([]byte("7501;state=working:id=first:state=done:id=second")); !ok || n != 0 || st.State != "done" || st.ID != "second" {
		t.Fatalf("repeated keys last-wins failed: got (%+v, %v, %d)", st, ok, n)
	}
	// id containing '=' splits on first '=' only.
	if st, ok, n := parseSignal([]byte("7501;state=working:id=k=v=z:app=claude")); !ok || n != 0 || st.State != "working" || st.ID != "k=v=z" {
		t.Fatalf("id with '=' failed: got (%+v, %v, %d)", st, ok, n)
	}
	// state=clear returns hasStatus=true with empty State.
	if st, ok, n := parseSignal([]byte("7501;state=clear:id=job-9")); !ok || n != 0 || st.State != "" || st.ID != "job-9" {
		t.Fatalf("state=clear failed: got (%+v, %v, %d)", st, ok, n)
	}
	// Buffer ownership: mutating input buffer after parseSignal does not corrupt returned strings.
	buf := []byte("7501;state=working:id=job-own")
	st, ok, _ := parseSignal(buf)
	if !ok || st.State != "working" || st.ID != "job-own" {
		t.Fatalf("unexpected parse: %+v %v", st, ok)
	}
	for i := range buf {
		buf[i] = 'X'
	}
	if st.State != "working" || st.ID != "job-own" {
		t.Fatalf("returned strings aliased input buffer: %+v", st)
	}
}

func TestProgramStatusSWARControlBytes(t *testing.T) {
	t.Parallel()
	// Embedded control bytes (< 0x20) other than 0x07/0x1b/0x18/0x1a and UTF-8 (>= 0x80)
	// must be preserved verbatim across 8-byte SWAR boundaries.
	payload := "0;prefix-12345678\nmiddle\twith\x00nul-and-中文-12345678"
	var got []byte
	var sc oscScanner
	sc.feed([]byte("\x1b]"+payload+"\x07"), func(osc []byte) {
		got = append([]byte(nil), osc...)
	})
	if string(got) != payload {
		t.Fatalf("SWAR corrupted payload: got %q, want %q", got, payload)
	}
	// Also test ST terminator after control byte and SUB (0x1a) cancellation.
	got = nil
	sc.reset()
	sc.feed([]byte("\x1b]7501;state=working\x1a\x1b]"+payload+"\x1b\\"), func(osc []byte) {
		got = append([]byte(nil), osc...)
	})
	if string(got) != payload {
		t.Fatalf("SWAR ST/SUB failed: got %q, want %q", got, payload)
	}
}

func TestProgramStatusSnapshotAndSecondaryCache(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

	// Zero-At working secondary entry must still report hasSecondaryWork = true.
	sig := termSignals{ok: true}
	sig.applyStatus(termStatus{ID: "z1", State: "working"}, time.Time{})
	snap := sig.snapshot()
	if snap.secondary != nil {
		t.Fatalf("snapshot should nil out secondary map, got %+v", snap.secondary)
	}
	if at, ok := snap.secondaryWorking(); !ok || !at.IsZero() {
		t.Fatalf("zero-At secondaryWorking = (%v, %v), want (zero, true)", at, ok)
	}

	// Newer working entry updates secondaryWorkAt; clearing it falls back to remaining working entry.
	sig.applyStatus(termStatus{ID: "w2", State: "working"}, base.Add(5*time.Second))
	if at, ok := sig.snapshot().secondaryWorking(); !ok || !at.Equal(base.Add(5*time.Second)) {
		t.Fatalf("secondaryWorking after w2 = (%v, %v), want (%v, true)", at, ok, base.Add(5*time.Second))
	}
	sig.applyStatus(termStatus{ID: "w2", State: "done"}, base.Add(6*time.Second))
	if at, ok := sig.snapshot().secondaryWorking(); !ok || !at.IsZero() {
		t.Fatalf("secondaryWorking after w2 done = (%v, %v), want (zero, true)", at, ok)
	}
	sig.applyStatus(termStatus{ID: "z1", State: "blocked"}, base.Add(7*time.Second))
	if _, ok := sig.snapshot().secondaryWorking(); ok {
		t.Fatal("blocked-only secondary should not report working")
	}
	if at, ok := sig.snapshot().secondaryBlocked(); !ok || !at.Equal(base.Add(7*time.Second)) {
		t.Fatalf("secondaryBlocked after z1 blocked = (%v, %v), want (%v, true)", at, ok, base.Add(7*time.Second))
	}

	// Zero-At blocked secondary entry must report hasSecondaryBlock = true.
	sigZeroBlk := termSignals{ok: true}
	sigZeroBlk.applyStatus(termStatus{ID: "zb", State: "blocked"}, time.Time{})
	if at, ok := sigZeroBlk.snapshot().secondaryBlocked(); !ok || !at.IsZero() {
		t.Fatalf("zero-At secondaryBlocked = (%v, %v), want (zero, true)", at, ok)
	}
	if _, ok := sigZeroBlk.snapshot().secondaryWorking(); ok {
		t.Fatal("zero-At blocked secondary must not report working")
	}

	// Primary state=clear clears all secondary working and blocked entries.
	sig.applyStatus(termStatus{ID: "w3", State: "working"}, base.Add(8*time.Second))
	sig.applyStatus(termStatus{ID: "", State: ""}, base.Add(9*time.Second))
	if sig.secondary != nil {
		t.Fatalf("primary clear must clear secondary map, got %+v", sig.secondary)
	}
	if _, ok := sig.snapshot().secondaryWorking(); ok {
		t.Fatal("primary clear must clear cached secondaryWorking")
	}
	if _, ok := sig.snapshot().secondaryBlocked(); ok {
		t.Fatal("primary clear must clear cached secondaryBlocked")
	}

	// Struct literal with secondary populated directly (without applyStatus) still works via fallback.
	lit := termSignals{
		ok:        true,
		secondary: map[string]termStatus{"direct": {ID: "direct", State: "working", At: base}},
	}
	if at, ok := lit.secondaryWorking(); !ok || !at.Equal(base) {
		t.Fatalf("struct literal fallback secondaryWorking = (%v, %v), want (%v, true)", at, ok, base)
	}
	if _, ok := lit.secondaryBlocked(); ok {
		t.Fatal("working-only struct literal must not report secondaryBlocked")
	}
	litBlk := termSignals{
		ok:        true,
		secondary: map[string]termStatus{"blk": {ID: "blk", State: "blocked", At: base.Add(time.Second)}},
	}
	if at, ok := litBlk.secondaryBlocked(); !ok || !at.Equal(base.Add(time.Second)) {
		t.Fatalf("struct literal fallback secondaryBlocked = (%v, %v), want (%v, true)", at, ok, base.Add(time.Second))
	}
	if _, ok := litBlk.secondaryWorking(); ok {
		t.Fatal("blocked-only struct literal must not report secondaryWorking")
	}

	// Owner change in terminalSignals resets secondary working and blocked caches.
	ch := make(chan struct{})
	close(ch)
	w := &signalWatch{ready: ch, owner: "100/start"}
	w.signals.ok = true
	w.signals.notifyAt = base
	w.signals.applyStatus(termStatus{State: "working"}, base)
	w.signals.applyStatus(termStatus{ID: "bg", State: "working"}, base)
	w.signals.applyStatus(termStatus{ID: "bg-blk", State: "blocked"}, base.Add(time.Second))
	s := &Server{signalWatch: map[string]*signalWatch{"t1": w}}
	if _, ok := s.terminalSignals("t1", "100/start", false).secondaryWorking(); !ok {
		t.Fatal("expected working secondary before owner change")
	}
	if _, ok := s.terminalSignals("t1", "100/start", false).secondaryBlocked(); !ok {
		t.Fatal("expected blocked secondary before owner change")
	}
	afterOwner := s.terminalSignals("t1", "200/new", false)
	if !afterOwner.ok || !afterOwner.notifyAt.IsZero() || afterOwner.status != (termStatus{}) {
		t.Fatalf("owner change kept a prior status or notification: %+v", afterOwner)
	}
	if _, ok := afterOwner.secondaryWorking(); ok {
		t.Fatal("owner change must clear cached secondary working state")
	}
	if _, ok := afterOwner.secondaryBlocked(); ok {
		t.Fatal("owner change must clear cached secondary blocked state")
	}
}

func TestProgramStatusJSONAndTruncation(t *testing.T) {
	t.Parallel()

	// At the exact limit the scanner saw the whole payload. A malformed
	// report must not gain a working state from truncated-prefix recovery.
	const prefix = `7501;{"state":"working","msg":"`
	atLimit := prefix + strings.Repeat("X", oscKeep-len(prefix))
	if got := scanAll("\x1b]"+atLimit, "\x07"); len(got) != 0 {
		t.Fatalf("malformed full JSON counted as a report: %+v", got)
	}

	// >256B JSON OSC 7501 payloads (up to 8 KiB) parse intact via json.Unmarshal.
	midJSON := fmt.Sprintf("\x1b]7501;{\"state\":\"blocked\",\"id\":\"wf-big\",\"msg\":\"%s\"}\x1b\\", strings.Repeat("A", 4096))
	if got := scanAll(midJSON); len(got) != 1 || got[0].status == nil || got[0].status.State != "blocked" || got[0].status.ID != "wf-big" {
		t.Fatalf("4KiB JSON payload failed: %+v", got)
	}

	// >8 KiB JSON truncated at oscKeep recovers top-level state and id.
	bigMsg := strings.Repeat("Q", oscKeep+512)
	for _, tc := range []struct {
		name      string
		payload   string
		wantOK    bool
		wantID    string
		wantState string
	}{
		{
			name:      "truncated inside large msg string",
			payload:   fmt.Sprintf("\x1b]7501;{\"state\":\"working\",\"id\":\"wf-1\",\"msg\":\"%s\"}\x1b\\", bigMsg),
			wantOK:    true,
			wantID:    "wf-1",
			wantState: "working",
		},
		{
			name:      "truncated inside nested object ignoring inner state/id",
			payload:   fmt.Sprintf("\x1b]7501;{\"state\":\"done\",\"id\":\"wf-2\",\"meta\":{\"state\":\"blocked\",\"id\":\"inner\",\"blob\":\"%s\"}}\x1b\\", bigMsg),
			wantOK:    true,
			wantID:    "wf-2",
			wantState: "done",
		},
		{
			name:      "truncated inside array with escaped id",
			payload:   fmt.Sprintf("\x1b]7501;{\"state\":\"blocked\",\"id\":\"wf-\\\"q\\\"\",\"items\":[1,true,null,\"%s\"]}\x1b\\", bigMsg),
			wantOK:    true,
			wantID:    `wf-"q"`,
			wantState: "blocked",
		},
		{
			name:      "truncated primary state=clear",
			payload:   fmt.Sprintf("\x1b]7501;{\"state\":\"clear\",\"msg\":\"%s\"}\x1b\\", bigMsg),
			wantOK:    true,
			wantID:    "",
			wantState: "",
		},
		{
			name:    "truncated right after id key rejected",
			payload: fmt.Sprintf("\x1b]7501;{\"state\":\"working\",\"pad\":\"%s\",\"id\":\"job-1234567890\"}\x1b\\", strings.Repeat("P", oscKeep-37)),
			wantOK:  false,
		},
		{
			name:    "truncated right after id colon rejected",
			payload: fmt.Sprintf("\x1b]7501;{\"state\":\"working\",\"pad\":\"%s\",\"id\":\"job-1234567890\"}\x1b\\", strings.Repeat("P", oscKeep-38)),
			wantOK:  false,
		},
		{
			name:    "truncated mid-id value rejected",
			payload: fmt.Sprintf("\x1b]7501;{\"state\":\"working\",\"pad\":\"%s\",\"id\":\"job-1234567890\"}\x1b\\", strings.Repeat("P", oscKeep-45)),
			wantOK:  false,
		},
		{
			name:    "truncated right after second state key rejected",
			payload: fmt.Sprintf("\x1b]7501;{\"state\":\"working\",\"pad\":\"%s\",\"state\":\"done\"}\x1b\\", strings.Repeat("P", oscKeep-40)),
			wantOK:  false,
		},
		{
			name:    "truncated right after second state colon rejected",
			payload: fmt.Sprintf("\x1b]7501;{\"state\":\"working\",\"pad\":\"%s\",\"state\":\"done\"}\x1b\\", strings.Repeat("P", oscKeep-41)),
			wantOK:  false,
		},
		{
			name:    "truncated mid-state value rejected",
			payload: fmt.Sprintf("\x1b]7501;{\"pad\":\"%s\",\"state\":\"working\"}\x1b\\", strings.Repeat("P", oscKeep-26)),
			wantOK:  false,
		},
		{
			name:    "short malformed JSON rejected",
			payload: "\x1b]7501;{\"state\":\"working\",\"msg\":\"unterminated\x1b\\",
			wantOK:  false,
		},
		{
			name:    "short trailing comma JSON rejected",
			payload: "\x1b]7501;{\"state\":\"working\",}\x1b\\",
			wantOK:  false,
		},
		{
			name:    "long JSON with syntax error before EOF rejected (trailing comma)",
			payload: fmt.Sprintf("\x1b]7501;{\"state\":\"working\",,\"msg\":\"%s\"}\x1b\\", bigMsg),
			wantOK:  false,
		},
		{
			name:    "long JSON with invalid escape before EOF rejected",
			payload: fmt.Sprintf("\x1b]7501;{\"state\":\"working\",\"bad\":\"\\x\",\"msg\":\"%s\"}\x1b\\", bigMsg),
			wantOK:  false,
		},
		{
			name:    "long JSON with bad number leading zero rejected",
			payload: fmt.Sprintf("\x1b]7501;{\"state\":\"working\",\"n\":01,\"msg\":\"%s\"}\x1b\\", bigMsg),
			wantOK:  false,
		},
		{
			name:    "long JSON with non-string state rejected",
			payload: fmt.Sprintf("\x1b]7501;{\"state\":123,\"msg\":\"%s\"}\x1b\\", bigMsg),
			wantOK:  false,
		},
		{
			name:    "long JSON with unescaped control byte in string rejected",
			payload: fmt.Sprintf("\x1b]7501;{\"state\":\"working\",\"msg\":\"line1\n%s\"}\x1b\\", bigMsg),
			wantOK:  false,
		},
		{
			name:      "key=val truncated trailing bare state token ignored",
			payload:   fmt.Sprintf("\x1b]7501;state=working:id=kv-1:msg=%s:state=done\x1b\\", strings.Repeat("K", oscKeep-37)),
			wantOK:    true,
			wantID:    "kv-1",
			wantState: "working",
		},
		{
			name:    "key=val truncated only state field ignored",
			payload: fmt.Sprintf("\x1b]7501;msg=%s:state=done_extra\x1b\\", strings.Repeat("K", oscKeep-20)),
			wantOK:  false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := scanAll(tc.payload)
			if !tc.wantOK {
				if len(got) != 0 {
					t.Fatalf("got %+v, want rejected", got)
				}
				return
			}
			if len(got) != 1 || got[0].status == nil {
				t.Fatalf("got %+v, want 1 status", got)
			}
			if got[0].status.ID != tc.wantID || got[0].status.State != tc.wantState {
				t.Fatalf("got %+v, want ID=%q State=%q", *got[0].status, tc.wantID, tc.wantState)
			}
		})
	}
}

func TestProgramStatusConcurrentReadWrite(t *testing.T) {
	ch := make(chan struct{})
	close(ch)
	w := &signalWatch{ready: ch, owner: "1/a"}
	w.signals.ok = true
	s := &Server{signalWatch: map[string]*signalWatch{"t1": w}}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		now := time.Now()
		for i := 0; i < 500; i++ {
			w.mu.Lock()
			if i%2 == 0 {
				w.signals.applyStatus(termStatus{ID: "job-1", State: "working"}, now.Add(time.Duration(i)*time.Millisecond))
			} else {
				w.signals.applyStatus(termStatus{ID: "job-1", State: "done"}, now.Add(time.Duration(i)*time.Millisecond))
			}
			w.mu.Unlock()
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 500; i++ {
			snap := s.terminalSignals("t1", "1/a", false)
			_, _ = snap.secondaryWorking()
		}
	}()
	wg.Wait()
}

func TestProgramStatusZeroAlloc(t *testing.T) {
	inputs := [][]byte{
		[]byte("7501;state=working:app=claude-code"),
		[]byte("7501;state=clear"),
		[]byte("9;4;3;"),
		[]byte("9;Claude needs your permission"),
		[]byte("777;notify;Claude Code;needs permission"),
		[]byte("0;window title"),
	}
	for _, in := range inputs {
		allocs := testing.AllocsPerRun(100, func() {
			_, _, _ = parseSignal(in)
		})
		if allocs != 0 {
			t.Fatalf("parseSignal(%q) allocated %.2f times, want 0", in, allocs)
		}
	}

	var sc oscScanner
	chunk := []byte("plain output " + capWorking + capProgress + capBlocked + capDone + capNotify)
	// Warm sc.buf capacity once.
	sc.feed(chunk, func(osc []byte) { _, _, _ = parseSignal(osc) })
	allocs := testing.AllocsPerRun(100, func() {
		sc.feed(chunk, func(osc []byte) {
			_, _, _ = parseSignal(osc)
		})
	})
	if allocs != 0 {
		t.Fatalf("oscScanner.feed + parseSignal allocated %.2f times, want 0", allocs)
	}

	sig := termSignals{ok: true}
	sig.applyStatus(termStatus{ID: "j1", State: "working"}, time.Now())
	sig.applyStatus(termStatus{ID: "j2", State: "blocked"}, time.Now())
	allocs = testing.AllocsPerRun(100, func() {
		snap := sig.snapshot()
		_, _ = snap.secondaryWorking()
		_, _ = snap.secondaryBlocked()
	})
	if allocs != 0 {
		t.Fatalf("snapshot + secondaryWorking/secondaryBlocked allocated %.2f times, want 0", allocs)
	}

	lit := termSignals{
		ok:        true,
		secondary: map[string]termStatus{"j2": {ID: "j2", State: "blocked", At: time.Now()}},
	}
	allocs = testing.AllocsPerRun(100, func() {
		_, _ = lit.secondaryWorking()
		_, _ = lit.secondaryBlocked()
	})
	if allocs != 0 {
		t.Fatalf("struct-literal secondaryWorking/secondaryBlocked allocated %.2f times, want 0", allocs)
	}
}
