package ptyd

import (
	"bufio"
	"bytes"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"loom/internal/procid"
)

// stage61Payload builds total bytes of wrapped plain text ending with marker
// on its own line (so the marker stays contiguous on the screen).
func stage61Payload(total int, marker string) []byte {
	pre := total - len(marker)
	buf := bytes.Repeat([]byte("."), pre)
	limit := pre - 2
	for i := 19; i+1 < limit; i += 20 {
		buf[i], buf[i+1] = '\r', '\n'
	}
	buf[pre-2], buf[pre-1] = '\r', '\n'
	return append(buf, marker...)
}

func stage61Feed(term *terminal, p []byte) {
	term.replay.Write(p)
	term.vt.Feed(p)
	term.vt.Prune(term.replay.Start())
}

func stage61Terminal(ringSize, cols, rows int) *terminal {
	term := &terminal{
		meta:    Info{ID: "t", Alive: true, Cols: cols, Rows: rows},
		replay:  newRing(ringSize),
		vt:      newVT(),
		clients: map[*client]struct{}{},
	}
	term.vt.Resize(cols, rows)
	return term
}

// Finding: when every checkpoint rolled out of the ring while the stream is
// safe, ReplayPoint must not fall back to the stream end (which rebuilt a
// blank screen) and screen() must replay the retained bytes.
func TestStage61PrunedCheckpointsKeepSafeReplayAndScreen(t *testing.T) {
	t.Parallel()

	t.Run("safe_empty_checkpoints_replay_from_ring_start", func(t *testing.T) {
		// ring 4096 < checkpointEvery: a checkpoint at 16384 is pruned once
		// start passes it, while the next checkpoint (32768) has not been
		// reached yet. The stream is plain, safe text throughout.
		marker := "SAFE-EMPTY-CPS-MARKER"
		payload := stage61Payload(20481, marker)
		term := stage61Terminal(4096, 40, 6)
		t.Cleanup(term.resetScreen)
		stage61Feed(term, payload)

		start := term.replay.Start()
		if start != 16385 || len(term.vt.cps) != 0 || !term.vt.Safe() {
			t.Fatalf("fixture: start=%d cps=%v safe=%v", start, term.vt.cps, term.vt.Safe())
		}
		term.mu.Lock()
		cp := term.vt.ReplayPoint(start)
		c := &client{}
		ev, _ := term.snapshotLocked(c)
		term.mu.Unlock()
		if cp.off != start || cp.off == term.vt.pos {
			t.Fatalf("ReplayPoint = %+v, want offset %d", cp, start)
		}
		if ev.Offset != start || c.pos != start || c.awaitBoundary {
			t.Fatalf("snapshot = offset %d pos %d awaitBoundary %v, want %d", ev.Offset, c.pos, c.awaitBoundary, start)
		}

		sc := term.screen()
		if got := strings.Join(sc.Lines, "\n"); !strings.Contains(got, marker) {
			t.Fatalf("screen lost retained output: %q", got)
		}
	})

	t.Run("checkpoint_at_end_rebuilds_from_ring_start_with_modes", func(t *testing.T) {
		// A 32768-byte plain stream records checkpoints at 16384 and 32768;
		// with a 4096-byte ring, 16384 is pruned and the only remaining
		// checkpoint is at the stream end. The cursor was hidden at the start,
		// and the ring start lands inside a multi-byte rune.
		const total = 32768
		const start = total - 4096 // 28672
		marker := "RING-FALLBACK-MARKER"
		buf := bytes.Repeat([]byte("y"), total)
		tail := total - len(marker)
		for i := 19; i+1 < tail-2; i += 20 {
			if i+1 >= start-10 && i <= start+10 {
				continue
			}
			buf[i], buf[i+1] = '\r', '\n'
		}
		copy(buf, "\x1b[?25l")
		copy(buf[start-1:], []byte("中")) // E4 at start-1, B8/AD at start/start+1
		buf[tail-2], buf[tail-1] = '\r', '\n'
		copy(buf[tail:], marker)

		term := stage61Terminal(4096, 40, 6)
		t.Cleanup(term.resetScreen)
		stage61Feed(term, buf)

		if term.replay.Start() != start {
			t.Fatalf("ring start = %d, want %d", term.replay.Start(), start)
		}
		if len(term.vt.cps) != 1 || term.vt.cps[0].off != total {
			t.Fatalf("checkpoints = %+v, want only %d", term.vt.cps, total)
		}
		cp := term.vt.ReplayPoint(start)
		if cp.off != total {
			t.Fatalf("ReplayPoint(%d) = %+v, want verified checkpoint at end", start, cp)
		}
		if cp.modes&modeBit(25) != 0 {
			t.Fatalf("current modes lost hidden cursor: %+v", cp.modes)
		}
		// The retained base snapshot before start also has the cursor hidden.
		if base := term.vt.modesAt(start); base&modeBit(25) != 0 {
			t.Fatalf("modesAt(%d) = %+v, want hidden cursor before start", start, base)
		}

		sc := term.screen()
		got := strings.Join(sc.Lines, "\n")
		if !strings.Contains(got, marker) {
			t.Fatalf("screen lost retained output: %q", got)
		}
		if strings.ContainsRune(got, '\uFFFD') {
			t.Fatalf("screen starts inside a rune: %q", got)
		}
		if !sc.CursorHidden {
			t.Fatalf("screen rebuild lost hidden-cursor mode: %+v", sc)
		}
	})

	t.Run("prune_retains_modes_before_start", func(t *testing.T) {
		v := newVT()
		v.Feed([]byte("\x1b[?25l"))
		v.Feed(bytes.Repeat([]byte("x"), checkpointEvery))
		if len(v.cps) != 2 || v.cps[1].modes&modeBit(25) != 0 {
			t.Fatalf("fixture checkpoints: %+v", v.cps)
		}
		v.Feed([]byte("0123456789"))
		start := v.pos - 12 // beyond the 16384 checkpoint, below pos
		v.Prune(start)
		if !v.Safe() {
			t.Fatalf("fixture became unsafe")
		}
		if len(v.cps) != 0 {
			t.Fatalf("checkpoints after pruning %d: %+v", start, v.cps)
		}
		if got := v.modesAt(start); got&modeBit(25) != 0 {
			t.Fatalf("modesAt(%d) = %+v, want hidden cursor from pruned snapshot", start, got)
		}
		cp := v.ReplayPoint(start)
		if cp.off != start || cp.modes&modeBit(25) != 0 {
			t.Fatalf("ReplayPoint(%d) = %+v, want hidden-cursor point", start, cp)
		}
	})

	t.Run("unfinished_sequence_still_withholds_replay", func(t *testing.T) {
		v := newVT()
		v.Feed([]byte("\x1b]0;"))
		v.Feed(bytes.Repeat([]byte("z"), 3*checkpointEvery))
		v.Prune(10)
		cp := v.ReplayPoint(10)
		if cp.off != v.pos || v.Safe() {
			t.Fatalf("ReplayPoint inside OSC = %+v, want fallback end %d", cp, v.pos)
		}
		if cp.modes != v.modes {
			t.Fatalf("fallback modes = %+v, want current %+v", cp.modes, v.modes)
		}
	})
}

// Finding: a ring start inside a closed escape sequence or multi-byte rune
// must not leak the sequence tail or continuation bytes into replays/screens;
// the output after the sequence stays available.
func TestStage61ReplaySkipsClosedSequencesAtRingStart(t *testing.T) {
	t.Parallel()

	t.Run("closed_osc", func(t *testing.T) {
		prefix := "BEFORE\r\n"
		osc := "\x1b]0;OSC-LEAK-TOKEN-" + strings.Repeat("Z", 5000) + "\x07"
		suffix := "\r\nAFTER-CLOSED-OSC\r\n"
		buf := []byte(prefix + osc + suffix)
		term := stage61Terminal(4096, 40, 6)
		t.Cleanup(term.resetScreen)
		stage61Feed(term, buf)

		start := term.replay.Start()
		seqEnd := int64(len(prefix) + len(osc))
		if start <= int64(len(prefix)) || start >= seqEnd {
			t.Fatalf("fixture: start=%d osc=[%d,%d)", start, len(prefix), seqEnd)
		}
		if len(term.vt.cps) != 0 || !term.vt.Safe() {
			t.Fatalf("fixture: cps=%v safe=%v", term.vt.cps, term.vt.Safe())
		}
		cp := term.vt.ReplayPoint(start)
		if cp.off != seqEnd {
			t.Fatalf("ReplayPoint(%d) = %+v, want %d after closed OSC", start, cp, seqEnd)
		}
		term.mu.Lock()
		c := &client{}
		ev, _ := term.snapshotLocked(c)
		term.mu.Unlock()
		if ev.Offset != seqEnd || c.pos != seqEnd || c.awaitBoundary {
			t.Fatalf("snapshot = offset %d pos %d await %v, want %d", ev.Offset, c.pos, c.awaitBoundary, seqEnd)
		}
		data := term.replay.ReadAt(cp.off, int(term.replay.End()-cp.off))
		if bytes.Contains(data, []byte("OSC-LEAK-TOKEN")) || bytes.Contains(data, []byte("ZZZZ")) ||
			!bytes.Contains(data, []byte("AFTER-CLOSED-OSC")) {
			t.Fatalf("replay leaked OSC payload or lost body: %q", data)
		}
		got := strings.Join(term.screen().Lines, "\n")
		if !strings.Contains(got, "AFTER-CLOSED-OSC") ||
			strings.Contains(got, "OSC-LEAK-TOKEN") || strings.Contains(got, "ZZZZ") {
			t.Fatalf("screen leaked OSC payload or lost body: %q", got)
		}
	})

	t.Run("closed_csi", func(t *testing.T) {
		prefix := "BEFORE-CSI\r\n"
		csi := "\x1b[" + strings.Repeat("1;", 2200) + "31m"
		suffix := "\r\nAFTER-CLOSED-CSI\r\n"
		buf := []byte(prefix + csi + suffix)
		term := stage61Terminal(4096, 40, 6)
		t.Cleanup(term.resetScreen)
		stage61Feed(term, buf)

		start := term.replay.Start()
		seqEnd := int64(len(prefix) + len(csi))
		if start <= int64(len(prefix)) || start >= seqEnd {
			t.Fatalf("fixture: start=%d csi=[%d,%d)", start, len(prefix), seqEnd)
		}
		if len(term.vt.cps) != 0 || !term.vt.Safe() {
			t.Fatalf("fixture: cps=%v safe=%v", term.vt.cps, term.vt.Safe())
		}
		cp := term.vt.ReplayPoint(start)
		if cp.off != seqEnd {
			t.Fatalf("ReplayPoint(%d) = %+v, want %d after closed CSI", start, cp, seqEnd)
		}
		term.mu.Lock()
		c := &client{}
		ev, _ := term.snapshotLocked(c)
		term.mu.Unlock()
		if ev.Offset != seqEnd || c.pos != seqEnd || c.awaitBoundary {
			t.Fatalf("snapshot = offset %d pos %d await %v, want %d", ev.Offset, c.pos, c.awaitBoundary, seqEnd)
		}
		data := term.replay.ReadAt(cp.off, int(term.replay.End()-cp.off))
		if bytes.Contains(data, []byte("1;1;1;")) || !bytes.Contains(data, []byte("AFTER-CLOSED-CSI")) {
			t.Fatalf("replay leaked CSI or lost body: %q", data)
		}
		got := strings.Join(term.screen().Lines, "\n")
		if !strings.Contains(got, "AFTER-CLOSED-CSI") ||
			strings.Contains(got, "1;1;1;") || strings.Contains(got, "31m") {
			t.Fatalf("screen leaked CSI or lost body: %q", got)
		}
	})

	t.Run("closed_utf8", func(t *testing.T) {
		const total = 5000
		const start = total - 4096 // 904
		suffix := "\r\nAFTER-CLOSED-UTF8\r\n"
		buf := bytes.Repeat([]byte("a"), total)
		copy(buf[total-len(suffix):], suffix)
		copy(buf[start-1:], []byte("中")) // E4 at 903, B8/AD at start/start+1
		term := stage61Terminal(4096, 40, 6)
		t.Cleanup(term.resetScreen)
		stage61Feed(term, buf)

		if term.replay.Start() != start {
			t.Fatalf("ring start = %d, want %d", term.replay.Start(), start)
		}
		seqEnd := int64(start + 2) // after the 3-byte rune
		if !term.vt.Safe() || len(term.vt.cps) != 0 {
			t.Fatalf("fixture: safe=%v cps=%v", term.vt.Safe(), term.vt.cps)
		}
		cp := term.vt.ReplayPoint(start)
		if cp.off != seqEnd {
			t.Fatalf("ReplayPoint(%d) = %+v, want %d after rune", start, cp, seqEnd)
		}
		data := term.replay.ReadAt(cp.off, int(term.replay.End()-cp.off))
		if len(data) == 0 || leadingUTF8Continuations(data) != 0 {
			t.Fatalf("replay starts mid-rune: %q", clip(data))
		}
		got := strings.Join(term.screen().Lines, "\n")
		if !strings.Contains(got, "AFTER-CLOSED-UTF8") || strings.ContainsRune(got, '\uFFFD') {
			t.Fatalf("screen corrupted at rune boundary: %q", got)
		}
	})
}

// Finding: while a long OSC is still open, screen must not render its payload
// as text; once it terminates and body output follows, rendering resumes.
func TestStage61UnfinishedOSCPayloadIsNotRendered(t *testing.T) {
	t.Parallel()

	t.Run("whole_ring_inside_unfinished_osc", func(t *testing.T) {
		osc := "\x1b]0;LEAKPAYLOAD-" + strings.Repeat("Z", 5000)
		term := stage61Terminal(4096, 40, 6)
		t.Cleanup(term.resetScreen)
		stage61Feed(term, []byte(osc))

		start := term.replay.Start()
		if start <= int64(len("\x1b]0;")) || term.vt.Safe() {
			t.Fatalf("fixture: start=%d safe=%v", start, term.vt.Safe())
		}
		if cp := term.vt.ReplayPoint(start); cp.off != term.vt.pos {
			t.Fatalf("ReplayPoint(%d) = %+v, want withheld end %d", start, cp, term.vt.pos)
		}
		term.mu.Lock()
		c := &client{flow: true}
		ev, _ := term.snapshotLocked(c)
		term.mu.Unlock()
		if ev.Offset != term.vt.pos || !c.awaitBoundary {
			t.Fatalf("snapshot offset=%d await=%v, want withheld at %d", ev.Offset, c.awaitBoundary, term.vt.pos)
		}
		got := strings.Join(term.screen().Lines, "\n")
		if strings.Contains(got, "LEAKPAYLOAD") || strings.Contains(got, "ZZZ") {
			t.Fatalf("screen rendered OSC payload: %q", got)
		}

		// More payload arrives while the OSC is still open: the cached/blank
		// screen must not start rendering bytes that belong to the sequence.
		stage61Feed(term, []byte("MOREPAYLOAD"))
		got = strings.Join(term.screen().Lines, "\n")
		if strings.Contains(got, "LEAKPAYLOAD") || strings.Contains(got, "ZZZ") || strings.Contains(got, "MOREPAYLOAD") {
			t.Fatalf("screen rendered growing OSC payload: %q", got)
		}

		stage61Feed(term, []byte("\x07\r\nBODY-AFTER-OSC\r\n"))
		if !term.vt.Safe() {
			t.Fatal("terminator did not close the OSC")
		}
		got = strings.Join(term.screen().Lines, "\n")
		if !strings.Contains(got, "BODY-AFTER-OSC") {
			t.Fatalf("screen did not resume after OSC terminator: %q", got)
		}
		if strings.Contains(got, "LEAKPAYLOAD") || strings.Contains(got, "ZZZ") {
			t.Fatalf("screen leaked OSC payload after resume: %q", got)
		}
	})

	t.Run("safe_prefix_before_unfinished_osc", func(t *testing.T) {
		prefix := bytes.Repeat([]byte("."), 3600)
		marker := "VISIBLE-BEFORE-OSC"
		copy(prefix[len(prefix)-len(marker):], marker)
		prefix[len(prefix)-len(marker)-2], prefix[len(prefix)-len(marker)-1] = '\r', '\n'
		osc := "\x1b]0;" + strings.Repeat("Z", 600)
		buf := append(append([]byte(nil), prefix...), osc...)
		term := stage61Terminal(4096, 40, 6)
		t.Cleanup(term.resetScreen)
		stage61Feed(term, buf)

		start := term.replay.Start()
		seqStart := int64(len(prefix))
		if start >= seqStart || term.vt.Safe() {
			t.Fatalf("fixture: start=%d seqStart=%d safe=%v", start, seqStart, term.vt.Safe())
		}
		cp := term.vt.ReplayPoint(start)
		if cp.off >= seqStart || cp.off < start {
			t.Fatalf("ReplayPoint(%d) = %+v, want safe point in [%d, %d)", start, cp, start, seqStart)
		}
		term.mu.Lock()
		c := &client{flow: true}
		ev, _ := term.snapshotLocked(c)
		term.mu.Unlock()
		if ev.Offset != cp.off || c.awaitBoundary {
			t.Fatalf("snapshot offset=%d await=%v, want offset %d", ev.Offset, c.awaitBoundary, cp.off)
		}
		got := strings.Join(term.screen().Lines, "\n")
		if !strings.Contains(got, marker) || strings.Contains(got, "ZZZ") {
			t.Fatalf("screen missing safe prefix or leaked OSC payload: %q", got)
		}
	})
}

// Finding: modesAt must reflect every tracked mode change at its exact offset,
// including changes between a pruned checkpoint and the replay start.
func TestStage61ModeChangesExactAtReplayOffsets(t *testing.T) {
	t.Parallel()

	t.Run("all_tracked_modes_recorded_at_exact_offsets", func(t *testing.T) {
		v := newVT()
		v.Feed([]byte("a"))           // pos=1
		v.Feed([]byte("\x1b[?1049h")) // change at offset 9
		if v.modesAt(8)&altModes != 0 || v.modesAt(9)&modeBit(1049) == 0 {
			t.Fatalf("1049h: modesAt(8)=%+v modesAt(9)=%+v", v.modesAt(8), v.modesAt(9))
		}
		v.Feed([]byte("\x1b[?25l")) // 6 bytes, change at offset 15
		if v.modesAt(14)&modeBit(25) == 0 || v.modesAt(15)&modeBit(25) != 0 {
			t.Fatalf("25l: modesAt(14)=%+v modesAt(15)=%+v", v.modesAt(14), v.modesAt(15))
		}
		if len(v.modePoints) != 2 {
			t.Fatalf("modePoints changed for non-alt mode: %+v", v.modePoints)
		}
	})

	t.Run("alt_screen_switch_between_checkpoint_and_start", func(t *testing.T) {
		term := stage61Terminal(4096, 40, 6)
		const end = 22096
		const start = end - 4096 // 18000
		for _, p := range [][]byte{
			bytes.Repeat([]byte("x"), 16384), // checkpoint at 16384
			bytes.Repeat([]byte("x"), 116),   // pos=16500
			[]byte("\x1b[?1049h"),            // pos=16508, alt on
			bytes.Repeat([]byte("x"), end-16508),
		} {
			stage61Feed(term, p)
		}
		if term.replay.Start() != start || len(term.vt.cps) != 0 || !term.vt.Safe() {
			t.Fatalf("fixture: start=%d cps=%v safe=%v", term.replay.Start(), term.vt.cps, term.vt.Safe())
		}
		if term.vt.modesAt(start)&altModes == 0 {
			t.Fatalf("modesAt(%d) = %+v, want alt screen active", start, term.vt.modesAt(start))
		}
		cp := term.vt.ReplayPoint(start)
		if cp.off != start || cp.modes&altModes == 0 {
			t.Fatalf("ReplayPoint(%d) = %+v, want alt-screen modes at start", start, cp)
		}
		if prefix := cp.modes.Restore(); !bytes.Contains(prefix, []byte("\x1b[?1049h")) {
			t.Fatalf("replay prefix %q missing ?1049h", prefix)
		}
	})

	t.Run("alt_screen_off_and_cursor_hidden_after_switch", func(t *testing.T) {
		term := stage61Terminal(4096, 40, 6)
		const end = 22096
		const start = end - 4096 // 18000
		for _, p := range [][]byte{
			bytes.Repeat([]byte("x"), 16384), // checkpoint at 16384
			bytes.Repeat([]byte("x"), 116),   // pos=16500
			[]byte("\x1b[?1049h"),            // pos=16508
			bytes.Repeat([]byte("x"), 492),   // pos=17000
			[]byte("\x1b[?1049l"),            // pos=17008, back to main
			bytes.Repeat([]byte("x"), 92),    // pos=17100
			[]byte("\x1b[?25l"),              // 6 bytes, pos=17106, cursor hidden
			bytes.Repeat([]byte("x"), end-17106),
		} {
			stage61Feed(term, p)
		}
		if term.replay.Start() != start || len(term.vt.cps) != 0 || !term.vt.Safe() {
			t.Fatalf("fixture: start=%d cps=%v safe=%v", term.replay.Start(), term.vt.cps, term.vt.Safe())
		}
		modes := term.vt.modesAt(start)
		if modes&altModes != 0 || modes&modeBit(25) != 0 {
			t.Fatalf("modesAt(%d) = %+v, want main screen with hidden cursor", start, modes)
		}
		cp := term.vt.ReplayPoint(start)
		if cp.off != start || cp.modes != modes {
			t.Fatalf("ReplayPoint(%d) = %+v, want modes %+v", start, cp, modes)
		}
		prefix := cp.modes.Restore()
		if bytes.Contains(prefix, []byte("\x1b[?1049h")) || !bytes.Contains(prefix, []byte("\x1b[?25l")) {
			t.Fatalf("replay prefix %q should hide cursor without alt screen", prefix)
		}
	})
}

// Finding: endGroup must not signal a process group whose pid was reused by a
// new process with a different start token.
func TestStage61EndGroupSkipsReusedPID(t *testing.T) {
	prevGrace := killGrace
	killGrace = 100 * time.Millisecond
	t.Cleanup(func() { killGrace = prevGrace })

	spawn := func(t *testing.T) (*exec.Cmd, func()) {
		t.Helper()
		cmd := exec.Command("/bin/sh", "-c", "trap '' HUP; echo ready; exec sleep 30")
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		cleanup := func() {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			_ = cmd.Wait()
		}
		line, err := bufio.NewReader(stdout).ReadString('\n')
		if err != nil || line != "ready\n" {
			cleanup()
			t.Fatalf("child not ready: %q %v", line, err)
		}
		return cmd, cleanup
	}

	t.Run("reused_pid_is_not_signalled", func(t *testing.T) {
		cmd, cleanup := spawn(t)
		defer cleanup()
		pid := cmd.Process.Pid
		actual := procid.Start(pid)
		if actual == "" {
			t.Skip("process start token unavailable")
		}
		term := &terminal{meta: Info{PID: pid}, shellStart: actual + "-old"}
		term.endGroup()
		time.Sleep(250 * time.Millisecond)
		if err := syscall.Kill(pid, 0); err != nil {
			t.Fatalf("reused pid group was signalled: %v", err)
		}
	})

	t.Run("matching_leader_start_is_cleaned_up", func(t *testing.T) {
		cmd, cleanup := spawn(t)
		defer cleanup()
		pid := cmd.Process.Pid
		actual := procid.Start(pid)
		if actual == "" {
			t.Skip("process start token unavailable")
		}
		term := &terminal{meta: Info{PID: pid}, shellStart: actual}
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		term.endGroup()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("matching leader process group was not killed after grace")
		}
		// Wait already reaped it in this subtest.
	})
}

// Finding: bulk reads (list/manifest) reuse a recently verified foreground
// directory while explicit single-terminal reads probe the process now and
// update that cache.
func TestStage61ForegroundCwdShortCache(t *testing.T) {
	t.Parallel()

	pgrp := os.Getpid()
	var calls atomic.Int32
	var answer atomic.Value
	answer.Store("/a")
	term := &terminal{
		meta: Info{ID: "t", Alive: true, CWD: "/start"},
		cwd: cwdLookup{
			proc: func(int) string {
				calls.Add(1)
				return answer.Load().(string)
			},
			ttl: 200 * time.Millisecond,
		},
	}

	if got := term.foregroundCwd(pgrp); got != "/a" || calls.Load() != 1 {
		t.Fatalf("first lookup = %q after %d calls", got, calls.Load())
	}
	for i := 0; i < 10; i++ {
		if got := term.foregroundCwd(pgrp); got != "/a" {
			t.Fatalf("cached lookup = %q", got)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("cached reads probed %d times", calls.Load())
	}

	answer.Store("/b")
	if got := term.foregroundCwdFresh(pgrp); got != "/b" || calls.Load() != 2 {
		t.Fatalf("fresh lookup = %q after %d calls", got, calls.Load())
	}
	if got := term.foregroundCwd(pgrp); got != "/b" || calls.Load() != 2 {
		t.Fatalf("bulk lookup after refresh = %q after %d calls", got, calls.Load())
	}

	answer.Store("/c")
	time.Sleep(250 * time.Millisecond)
	if got := term.foregroundCwd(pgrp); got != "/c" || calls.Load() != 3 {
		t.Fatalf("expired cache lookup = %q after %d calls", got, calls.Load())
	}

	// A cached entry whose leader Start token no longer matches the live pid
	// (pid reuse) is discarded instead of reused.
	answer.Store("/d")
	term.cwdCache.mu.Lock()
	term.cwdCache.valid, term.cwdCache.pgrp, term.cwdCache.start, term.cwdCache.dir, term.cwdCache.at =
		true, pgrp, "reused-start-token", "/stale", time.Now()
	term.cwdCache.mu.Unlock()
	if got := term.foregroundCwd(pgrp); got != "/d" || calls.Load() != 4 {
		t.Fatalf("reused-pid cache lookup = %q after %d calls", got, calls.Load())
	}
}

func TestStage61InfoFreshVersusListCached(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	var answer atomic.Value
	answer.Store("/one")
	term := &terminal{
		meta: Info{ID: "t", Alive: true, CWD: "/start"},
		cwd: cwdLookup{
			proc: func(int) string {
				calls.Add(1)
				return answer.Load().(string)
			},
			ttl: time.Minute,
		},
	}
	if got := term.info().CwdNow; got != "/one" || calls.Load() != 1 {
		t.Fatalf("info() = %q after %d probes", got, calls.Load())
	}
	if got := term.infoCached().CwdNow; got != "/one" || calls.Load() != 1 {
		t.Fatalf("infoCached() = %q after %d probes", got, calls.Load())
	}
	answer.Store("/two")
	if got := term.infoCached().CwdNow; got != "/one" {
		t.Fatalf("infoCached() after chdir = %q, want cached /one", got)
	}
	if got := term.info().CwdNow; got != "/two" || calls.Load() != 2 {
		t.Fatalf("fresh info() after chdir = %q after %d probes", got, calls.Load())
	}
	if got := term.infoCached().CwdNow; got != "/two" || calls.Load() != 2 {
		t.Fatalf("infoCached() after refresh = %q after %d probes", got, calls.Load())
	}
}
