package ptyd

import (
	"fmt"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"
)

func TestScreenCacheReuseAndInvalidation(t *testing.T) {
	term := &terminal{
		meta:   Info{Cols: 40, Rows: 6, Alive: true},
		replay: newRing(ReplaySize),
	}
	term.replay.Write([]byte("hello\r\n❯ draft"))

	first := term.screen()
	if !term.screenState.valid || term.screenState.end != term.replay.End() || term.screenState.emu == nil {
		t.Fatalf("cache not populated: valid=%v end=%d emu=%v", term.screenState.valid, term.screenState.end, term.screenState.emu != nil)
	}
	if !strings.Contains(strings.Join(first.Lines, "\n"), "❯ draft") {
		t.Fatalf("unexpected first screen: %+v", first.Lines)
	}

	// Mutating the returned Lines slice must not corrupt the cached screen.
	firstLinesCopy := slices.Clone(first.Lines)
	first.Lines[0] = "MUTATED"
	second := term.screen()
	if !slices.Equal(second.Lines, firstLinesCopy) || second.CursorX != first.CursorX || second.CursorY != first.CursorY {
		t.Fatalf("cached screen mutated or diverged: got %+v, want %+v", second.Lines, firstLinesCopy)
	}

	// Writing more output advances incrementally via replay.End().
	emuBefore := term.screenState.emu
	term.replay.Write([]byte(" more"))
	third := term.screen()
	if term.screenState.emu != emuBefore {
		t.Fatal("incremental write needlessly rebuilt the emulator")
	}
	if !strings.Contains(strings.Join(third.Lines, "\n"), "❯ draft more") {
		t.Fatalf("screen did not advance on replay write: %+v", third.Lines)
	}

	// Resizing rebuilds the emulator via meta.Cols / meta.Rows.
	term.mu.Lock()
	term.meta.Cols = 80
	term.meta.Rows = 12
	term.mu.Unlock()
	fourth := term.screen()
	if fourth.Cols != 80 || fourth.Rows != 12 {
		t.Fatalf("screen did not invalidate on resize: cols=%d rows=%d", fourth.Cols, fourth.Rows)
	}
	if term.screenState.emu == emuBefore {
		t.Fatal("resize did not rebuild the emulator")
	}
}

func TestScreenIncrementalParitySplitUTF8CSIAndQueries(t *testing.T) {
	term := &terminal{
		meta:   Info{Cols: 40, Rows: 8, Alive: true},
		replay: newRing(ReplaySize),
	}
	// Chunks deliberately split multi-byte UTF-8, CSI cursor/color sequences,
	// and terminal queries (DA1, DSR, OSC 10) across incremental screen() calls.
	utf8Word := []byte("你好世界")
	chunks := [][]byte{
		[]byte("line1\r\n"),
		utf8Word[:2], // split 3-byte UTF-8 rune
		utf8Word[2:5],
		utf8Word[5:],
		[]byte("\x1b["),                          // split CSI
		[]byte("31mRED\x1b"),                     // split SGR reset
		[]byte("[0m \x1b[c\x1b[6n\x1b]10;?\x07"), // DA1 + DSR + OSC query
		[]byte("\r\n\x1b[2;5HCURSOR"),
	}
	for i, chunk := range chunks {
		term.mu.Lock()
		term.replay.Write(chunk)
		term.mu.Unlock()
		got := term.screen()
		full := term.replay.Bytes()
		want := RenderScreen(full[leadingUTF8Continuations(full):], 40, 8)
		if !slices.Equal(got.Lines, want.Lines) || got.CursorX != want.CursorX || got.CursorY != want.CursorY || got.CursorHidden != want.CursorHidden {
			t.Fatalf("chunk %d diverged:\ngot:  %+v\nwant: %+v", i, got, want)
		}
	}
}

func TestScreenRingWrapAndAltScreenRebuild(t *testing.T) {
	// Ring wrap: once start > st.end, screen() falls back to full replay.
	term := &terminal{
		meta:   Info{Cols: 40, Rows: 6, Alive: true},
		replay: newRing(256),
	}
	term.replay.Write([]byte("initial\r\n"))
	_ = term.screen()
	emu1 := term.screenState.emu
	// Overflow the 256-byte ring so replay.Start() moves past st.end.
	term.replay.Write([]byte(strings.Repeat("wrapline\r\n", 40) + "AFTER-WRAP"))
	got := term.screen()
	if term.screenState.emu == emu1 {
		t.Fatal("ring wrap did not trigger full rebuild")
	}
	full := term.replay.Bytes()
	want := RenderScreen(full[leadingUTF8Continuations(full):], 40, 6)
	if !slices.Equal(got.Lines, want.Lines) || !strings.Contains(strings.Join(got.Lines, "\n"), "AFTER-WRAP") {
		t.Fatalf("ring-wrap screen diverged:\ngot:  %+v\nwant: %+v", got, want)
	}

	// Alt-screen memory cap: once fedBytes >= maxAltScreenIncrementalBytes on
	// alt screen, screen() rebuilds the emulator instead of growing unboundedly.
	altTerm := &terminal{
		meta:   Info{Cols: 40, Rows: 6, Alive: true},
		replay: newRing(ReplaySize),
	}
	altTerm.replay.Write([]byte("\x1b[?1049h\x1b[Halt-frame-1"))
	_ = altTerm.screen()
	altEmu := altTerm.screenState.emu
	if !altEmu.IsAltScreen() {
		t.Fatal("expected emulator to be in alt screen")
	}
	altTerm.screenState.mu.Lock()
	altTerm.screenState.fedBytes = maxAltScreenIncrementalBytes
	altTerm.screenState.mu.Unlock()
	altTerm.replay.Write([]byte("\x1b[Halt-frame-2"))
	altGot := altTerm.screen()
	if altTerm.screenState.emu == altEmu {
		t.Fatal("alt-screen fedBytes cap did not trigger rebuild")
	}
	if !strings.Contains(strings.Join(altGot.Lines, "\n"), "alt-frame-2") {
		t.Fatalf("unexpected alt-screen output after rebuild: %+v", altGot.Lines)
	}
}

func TestScreenExitedReleasesEmulatorAndNoGoroutineLeaks(t *testing.T) {
	// Warm up runtime and record baseline goroutines.
	runtime.GC()
	before := runtime.NumGoroutine()

	for i := 0; i < 32; i++ {
		term := &terminal{
			meta:   Info{Cols: 40, Rows: 6, Alive: true},
			replay: newRing(ReplaySize),
		}
		// Include DA/DSR/OSC queries that would block or leak if InputPipe were not closed.
		term.replay.Write([]byte(fmt.Sprintf("frame-%d \x1b[c\x1b[6n\x1b]11;?\x07", i)))
		_ = term.screen()
		// Mark terminal exited and outputDone; screen() must keep exact cache
		// while releasing st.emu.
		term.mu.Lock()
		term.meta.Alive = false
		term.outputDone = true
		term.mu.Unlock()
		sc := term.screen()
		if !strings.Contains(strings.Join(sc.Lines, "\n"), fmt.Sprintf("frame-%d", i)) {
			t.Fatalf("exited screen lost output: %+v", sc.Lines)
		}
		if term.screenState.emu != nil || !term.screenState.valid {
			t.Fatalf("exited screen did not release emulator while keeping cache: emu=%v valid=%v", term.screenState.emu, term.screenState.valid)
		}
		// Subsequent call stays an exact cache hit without reallocating emu.
		sc2 := term.screen()
		if !slices.Equal(sc.Lines, sc2.Lines) || term.screenState.emu != nil {
			t.Fatalf("second exited screen call reallocated emulator or changed lines")
		}
		term.resetScreen()
		if term.screenState.valid || term.screenState.emu != nil {
			t.Fatalf("resetScreen left state behind: valid=%v emu=%v", term.screenState.valid, term.screenState.emu != nil)
		}
	}

	runtime.GC()
	time.Sleep(10 * time.Millisecond)
	after := runtime.NumGoroutine()
	if after > before+4 {
		t.Fatalf("goroutines leaked across screen renders: before=%d after=%d", before, after)
	}
}

func TestScreenConcurrentAccessReleaseAndReset(t *testing.T) {
	term := &terminal{
		meta:    Info{Cols: 60, Rows: 10, Alive: true},
		replay:  newRing(ReplaySize),
		clients: map[*client]struct{}{},
	}
	term.cond = sync.NewCond(&term.mu)

	stop := make(chan struct{})
	var wg sync.WaitGroup
	// Writer goroutine simulating readLoop output + occasional resizes.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 200; i++ {
			term.mu.Lock()
			term.replay.Write([]byte(fmt.Sprintf("tick %d \x1b[32m✓\x1b[0m\r\n", i)))
			if i%50 == 25 {
				term.meta.Cols = 60 + (i % 20)
			}
			term.mu.Unlock()
			if i%40 == 0 {
				term.releaseScreenEmulator()
			}
		}
		close(stop)
	}()

	// Concurrent screen() readers.
	for r := 0; r < 4; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				sc := term.screen()
				if len(sc.Lines) > 0 {
					sc.Lines[0] = "caller-mutated"
				}
				select {
				case <-stop:
					return
				default:
				}
			}
		}()
	}

	wg.Wait()
	term.close()
	if term.screenState.emu != nil || term.screenState.valid {
		t.Fatalf("close() did not reset screen state: emu=%v valid=%v", term.screenState.emu, term.screenState.valid)
	}
}

func TestScreenEmulatorLRUEvictionKeepsExactCacheHits(t *testing.T) {
	prev := maxCachedScreenEmulators
	maxCachedScreenEmulators = 2
	t.Cleanup(func() { maxCachedScreenEmulators = prev })

	terms := make([]*terminal, 5)
	for i := range terms {
		terms[i] = &terminal{
			meta:   Info{Cols: 40, Rows: 6, Alive: true},
			replay: newRing(ReplaySize),
		}
		terms[i].replay.Write([]byte(fmt.Sprintf("terminal-%d ready", i)))
		t.Cleanup(terms[i].resetScreen)
	}

	// Render all 5 terminals in order; only the 2 most recent should retain emu.
	wants := make([]Screen, len(terms))
	for i, term := range terms {
		wants[i] = term.screen()
	}
	liveEmu := 0
	for i, term := range terms {
		term.screenState.mu.Lock()
		hasEmu := term.screenState.emu != nil
		valid := term.screenState.valid
		term.screenState.mu.Unlock()
		if !valid {
			t.Fatalf("terminal %d lost cached screen snapshot on eviction", i)
		}
		if hasEmu {
			liveEmu++
		}
	}
	if liveEmu > 2 {
		t.Fatalf("live cached emulators = %d, want <= 2", liveEmu)
	}

	// Evicted idle terminal 0 must still return an exact cache hit with 0 emu realloc.
	hit := terms[0].screen()
	if !slices.Equal(hit.Lines, wants[0].Lines) || hit.CursorX != wants[0].CursorX || hit.CursorY != wants[0].CursorY {
		t.Fatalf("evicted cache hit diverged: got %+v want %+v", hit, wants[0])
	}
	terms[0].screenState.mu.Lock()
	if terms[0].screenState.emu != nil {
		terms[0].screenState.mu.Unlock()
		t.Fatal("idle evicted cache hit needlessly reallocated emulator")
	}
	terms[0].screenState.mu.Unlock()

	// New output on evicted terminal 0 cleanly rebuilds and updates.
	terms[0].replay.Write([]byte(" +more"))
	updated := terms[0].screen()
	if !strings.Contains(strings.Join(updated.Lines, "\n"), "terminal-0 ready +more") {
		t.Fatalf("evicted terminal did not update on new output: %+v", updated.Lines)
	}
}

func BenchmarkScreen1MiBScrolling(b *testing.B) {
	line := []byte("\x1b[32mINFO\x1b[0m build step output 0123456789abcdef\r\n")
	payload := make([]byte, 0, ReplaySize)
	for len(payload)+len(line) <= ReplaySize {
		payload = append(payload, line...)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = RenderScreen(payload, 100, 30)
	}
}

// renderFullReference replays out from byte 0 into a brand-new unpooled
// emulator without fast-forwarding, serving as the ground-truth oracle for
// fastForwardScrollingTail and pool reuse parity tests.
func renderFullReference(out []byte, cols, rows int) Screen {
	emu := newScreenEmulator(cols, rows)
	if err := safeEmulatorWrite(emu, out); err != nil {
		return fallbackScreen(cols, rows)
	}
	return snapshotEmulator(emu, cols, rows)
}

func assertScreenEqual(t *testing.T, what string, got, want Screen) {
	t.Helper()
	if got.Cols != want.Cols || got.Rows != want.Rows ||
		got.CursorX != want.CursorX || got.CursorY != want.CursorY ||
		got.CursorHidden != want.CursorHidden || !slices.Equal(got.Lines, want.Lines) ||
		!slices.Equal(got.DimRows, want.DimRows) {
		t.Fatalf("%s diverged:\ngot:  %+v\nwant: %+v", what, got, want)
	}
}

func TestScreenFastForwardParityAndEdgeCases(t *testing.T) {
	makeLines := func(n int, prefix string) string {
		var sb strings.Builder
		for i := 0; i < n; i++ {
			fmt.Fprintf(&sb, "\x1b[32m%s-%03d\x1b[0m payload\r\n", prefix, i)
		}
		return sb.String()
	}

	cases := []struct {
		name        string
		cols, rows  int
		payload     string
		wantSkipped bool
		wantDimRows []int
	}{
		{
			name:        "plain_scrolling_sgr",
			cols:        40,
			rows:        6,
			payload:     makeLines(100, "line") + "prompt> ",
			wantSkipped: true,
		},
		{
			name:        "wrapped_utf8_and_osc_titles",
			cols:        24,
			rows:        6,
			payload:     strings.Repeat("\x1b]0;构建 ✓\x07你好世界-long-wrapped-line-0123456789\r\n", 40) + "\x1b]7;file:///work\x1b\\TAIL-你好",
			wantSkipped: true,
		},
		{
			name:        "decstbm_pinned_header_not_skipped",
			cols:        40,
			rows:        6,
			payload:     "\x1b[1;1HHEADER\x1b[2;6r\x1b[2;1H" + makeLines(40, "body"),
			wantSkipped: false,
		},
		{
			name:        "charset_dec_special_graphics_not_skipped",
			cols:        40,
			rows:        6,
			payload:     "\x1b(0" + strings.Repeat("qqqq\r\n", 40) + "qqq",
			wantSkipped: false,
		},
		{
			name:        "bare_lf_only_not_skipped",
			cols:        40,
			rows:        6,
			payload:     strings.Repeat("abc\n", 30) + "end",
			wantSkipped: false,
		},
		{
			name:        "bare_lf_mixed_with_crlf",
			cols:        40,
			rows:        6,
			payload:     "head\nmid\r\n" + makeLines(30, "row") + "x\ny",
			wantSkipped: true,
		},
		{
			name:        "hidden_cursor_mode_25l_not_skipped",
			cols:        40,
			rows:        6,
			payload:     "\x1b[?25l" + makeLines(40, "hid") + "tail",
			wantSkipped: false,
		},
		{
			name:        "ris_clears_decstbm_and_allows_skip",
			cols:        40,
			rows:        6,
			payload:     "\x1b[2;6r\x1b(0\x1b[?25l" + makeLines(20, "before") + "\x1bc" + makeLines(40, "after") + "done",
			wantSkipped: true,
		},
		{
			name:        "ris_followed_by_dirty_jumps_to_ris",
			cols:        40,
			rows:        6,
			payload:     makeLines(50, "old") + "\x1bc\x1b[?25lFRESH",
			wantSkipped: true,
		},
		{
			name:        "csi_2J_resets_ring_and_skips_after_enough_lines",
			cols:        40,
			rows:        6,
			payload:     makeLines(20, "pre") + "\x1b[2J\x1b[H" + makeLines(20, "post") + "last",
			wantSkipped: true,
		},
		{
			name:        "csi_2J_near_end_does_not_skip_over_clear",
			cols:        40,
			rows:        6,
			payload:     makeLines(20, "pre") + "\x1b[2J\x1b[HONLY",
			wantSkipped: false,
		},
		{
			name:        "cup_near_end_resets_ring",
			cols:        40,
			rows:        6,
			payload:     makeLines(4, "top") + "\x1b[1;1HOVERWRITE\r\nNEXT\r\n",
			wantSkipped: false,
		},
		{
			name:        "cup_followed_by_rows_short_overwrites_preserves_suffix",
			cols:        40,
			rows:        6,
			payload:     makeLines(20, "pre") + "\x1b[1;1H" + strings.Repeat("x\r\n", 6),
			wantSkipped: false,
		},
		{
			name:        "cuu_followed_by_rows_short_overwrites_preserves_suffix",
			cols:        40,
			rows:        6,
			payload:     makeLines(20, "pre") + "\x1b[5A" + strings.Repeat("x\r\n", 6),
			wantSkipped: false,
		},
		{
			name:        "cup_followed_by_2rows_minus_1_overwrites_skips_safely",
			cols:        40,
			rows:        6,
			payload:     makeLines(20, "pre") + "\x1b[1;1H" + strings.Repeat("x\r\n", 11) + "tail",
			wantSkipped: true,
		},
		{
			name:        "invalid_utf8_before_ris_does_not_false_trigger_ris",
			cols:        40,
			rows:        6,
			payload:     "keep\r\n" + string([]byte{0xe4, 0x1b, 'c'}) + "after",
			wantSkipped: false,
		},
		{
			name:        "persistent_faint_across_scrolling_lines_not_skipped",
			cols:        40,
			rows:        6,
			payload:     "\x1b[2m" + strings.Repeat("dim-line\r\n", 20) + "dim-tail",
			wantSkipped: false,
			wantDimRows: []int{0, 1, 2, 3, 4, 5},
		},
		{
			name:        "persistent_faint_after_normal_lines_cuts_before_faint",
			cols:        40,
			rows:        6,
			payload:     makeLines(20, "norm") + "\x1b[2m" + strings.Repeat("dim-line\r\n", 20) + "dim-tail",
			wantSkipped: true,
			wantDimRows: []int{0, 1, 2, 3, 4, 5},
		},
		{
			name:        "multi_param_faint_preserved_across_underline_none_and_rgb_zero",
			cols:        40,
			rows:        6,
			payload:     "\x1b[1;2;36m\x1b[4:0m\x1b[38;2;0;0;0m\x1b[38:2::0:0:0m" + strings.Repeat("still-dim\r\n", 20) + "dim-tail",
			wantSkipped: false,
			wantDimRows: []int{0, 1, 2, 3, 4, 5},
		},
		{
			name:        "faint_cleared_by_sgr_22_allows_skip",
			cols:        40,
			rows:        6,
			payload:     "\x1b[2m" + strings.Repeat("dim\r\n", 10) + "\x1b[22m" + makeLines(20, "norm") + "tail",
			wantSkipped: true,
		},
		{
			name:        "faint_cleared_by_sgr_0_allows_skip",
			cols:        40,
			rows:        6,
			payload:     "\x1b[2m" + strings.Repeat("dim\r\n", 10) + "\x1b[0m" + makeLines(20, "norm") + "tail",
			wantSkipped: true,
		},
		{
			name:        "faint_cleared_by_empty_sgr_allows_skip",
			cols:        40,
			rows:        6,
			payload:     "\x1b[2m" + strings.Repeat("dim\r\n", 10) + "\x1b[m" + makeLines(20, "norm") + "tail",
			wantSkipped: true,
		},
		{
			name:        "faint_cleared_by_ris_allows_skip",
			cols:        40,
			rows:        6,
			payload:     "\x1b[2m" + strings.Repeat("dim\r\n", 10) + "\x1bc" + makeLines(20, "after-ris") + "tail",
			wantSkipped: true,
		},
		{
			name:        "faint_cleared_by_trailing_semicolon_allows_skip",
			cols:        40,
			rows:        6,
			payload:     "\x1b[2;m" + strings.Repeat("norm\r\n", 20) + "tail",
			wantSkipped: true,
		},
		{
			name:        "faint_cleared_with_dim_rows_still_visible_preserves_partial_dim_rows",
			cols:        40,
			rows:        6,
			payload:     makeLines(10, "pre") + "\x1b[2m" + strings.Repeat("dim\r\n", 10) + "\x1b[0m" + makeLines(3, "post") + "tail",
			wantSkipped: true,
			wantDimRows: []int{0, 1},
		},
		{
			name:        "non_faint_multi_param_sgr_still_skips",
			cols:        40,
			rows:        6,
			payload:     strings.Repeat("\x1b[38;5;2m\x1b[38;2;0;2;22m\x1b[38:2::0:2:22m\x1b[4:2m\x1b[1;31;44mtext\r\n", 20) + "tail",
			wantSkipped: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			data := []byte(tc.payload)
			cut, _ := fastForwardScrollingTail(data, defaultModes, tc.rows, 0)
			if tc.wantSkipped && cut == 0 {
				t.Fatalf("expected fastForwardScrollingTail to skip, got cut=0")
			}
			if !tc.wantSkipped && cut != 0 {
				t.Fatalf("expected fastForwardScrollingTail NOT to skip, got cut=%d", cut)
			}
			want := renderFullReference(data, tc.cols, tc.rows)
			if !slices.Equal(want.DimRows, tc.wantDimRows) {
				t.Fatalf("reference DimRows = %v, want %v", want.DimRows, tc.wantDimRows)
			}
			got := RenderScreen(data, tc.cols, tc.rows)
			assertScreenEqual(t, "RenderScreen/"+tc.name, got, want)

			// Verify parity on terminal.screen() with vt state enabled too.
			term := &terminal{
				meta:   Info{Cols: tc.cols, Rows: tc.rows, Alive: true},
				replay: newRing(ReplaySize),
				vt:     newVT(),
			}
			term.vt.Resize(tc.cols, tc.rows)
			t.Cleanup(term.resetScreen)
			term.replay.Write(data)
			term.vt.Feed(data)
			gotTerm := term.screen()
			assertScreenEqual(t, "terminal.screen/"+tc.name, gotTerm, want)
		})
	}

	// Verify RIS after initModes(?25l) resets cursor visibility to visible even when
	// fast-forwarding to a \r\n boundary well past the RIS.
	t.Run("ris_overrides_wrapped_initModes_25l", func(t *testing.T) {
		term := &terminal{
			meta:   Info{Cols: 40, Rows: 6, Alive: true},
			replay: newRing(40 << 10),
			vt:     newVT(),
		}
		term.vt.Resize(40, 6)
		t.Cleanup(term.resetScreen)
		feed := func(p []byte) {
			term.replay.Write(p)
			term.vt.Feed(p)
			term.vt.Prune(term.replay.Start())
		}
		feed([]byte("\x1b[?25l"))
		pad := []byte(makeLines(20, "wrap"))
		for term.replay.End() < 60<<10 {
			feed(pad)
		}
		feed([]byte("\x1bc" + makeLines(40, "visible") + "END"))
		sc := term.screen()
		if sc.CursorHidden {
			t.Fatal("RIS after wrapped ?25l failed to restore visible cursor")
		}
		if !strings.Contains(strings.Join(sc.Lines, "\n"), "END") {
			t.Fatalf("missing END: %+v", sc.Lines)
		}
	})

	// Verify shrinking via Resize onto an occupied row does not fast-forward
	// across the resize boundary and drop pre-resize row suffixes.
	t.Run("resize_shrink_onto_occupied_row_preserves_suffix", func(t *testing.T) {
		pre := []byte("OLD0\r\nOLD1\r\nOLD2_LONG\r\nOLD3\r\n")
		post := []byte("a\r\nb\r\n")

		// Ground-truth full replay without fast-forward.
		ref := newScreenEmulator(40, 10)
		if err := safeEmulatorWrite(ref, pre); err != nil {
			t.Fatal(err)
		}
		ref.Resize(40, 3)
		if err := safeEmulatorWrite(ref, post); err != nil {
			t.Fatal(err)
		}
		want := snapshotEmulator(ref, 40, 3)

		term := &terminal{
			meta:   Info{Cols: 40, Rows: 10, Alive: true},
			replay: newRing(ReplaySize),
			vt:     newVT(),
		}
		term.vt.Resize(40, 10)
		t.Cleanup(term.resetScreen)
		term.replay.Write(pre)
		term.vt.Feed(pre)
		term.meta.Cols, term.meta.Rows = 40, 3
		term.vt.Resize(40, 3)
		term.replay.Write(post)
		term.vt.Feed(post)

		got := term.screen()
		assertScreenEqual(t, "resize_shrink_onto_occupied_row", got, want)
	})
}

func TestScreenPoolResetMidUTF8MidOSCAndDiscardAltOrPanickedOrOversized(t *testing.T) {
	// 1. Mid-UTF8 and mid-OSC dirty states are cleanly scrubbed by screenPoolResetSeq.
	for _, dirtyTail := range []struct {
		name string
		raw  []byte
	}{
		{"mid_3byte_utf8", []byte("stale\r\n" + string([]byte{0xe4, 0xb8}))},
		{"mid_4byte_utf8", []byte("stale\r\n" + string([]byte{0xf0, 0x9f}))},
		{"mid_osc", []byte("stale\r\n\x1b]0;unterminated title")},
		{"mid_csi", []byte("stale\r\n\x1b[31;1")},
		{"decstbm_and_25l", []byte("\x1b[2;5r\x1b[?25l\x1b(0qqq")},
	} {
		t.Run("reset_"+dirtyTail.name, func(t *testing.T) {
			slot := newScreenEmulatorSlot(40, 6)
			if err := safeEmulatorWrite(slot.emu, dirtyTail.raw); err != nil {
				t.Fatal(err)
			}
			// Simulate pool release + re-acquire reset sequence directly on slot.
			if err := safeEmulatorWrite(slot.emu, []byte(screenPoolResetSeq)); err != nil {
				t.Fatal(err)
			}
			slot.resize(40, 6)
			if err := safeEmulatorWrite(slot.emu, []byte("CLEAN-LINE")); err != nil {
				t.Fatal(err)
			}
			sc := snapshotEmulator(slot.emu, 40, 6)
			want := renderFullReference([]byte("CLEAN-LINE"), 40, 6)
			assertScreenEqual(t, dirtyTail.name, sc, want)
		})
	}

	// 2. Alt-screen-touched slot is marked altUsed and NEVER pooled.
	t.Run("alt_screen_slot_never_pooled", func(t *testing.T) {
		slot := newScreenEmulatorSlot(40, 6)
		// Enter and leave alt screen: even though IsAltScreen() is now false,
		// altUsed must stay true so scrs[1] is discarded.
		if err := safeEmulatorWrite(slot.emu, []byte("\x1b[?1049hALT\x1b[?1049lMAIN")); err != nil {
			t.Fatal(err)
		}
		if slot.emu.IsAltScreen() {
			t.Fatal("expected back on main screen")
		}
		if !slot.altUsed {
			t.Fatal("AltScreen callback did not mark slot.altUsed")
		}
		// Drain pool, release alt slot, confirm pool does not hand it back.
		for screenEmuPool.Get() != nil {
		}
		releaseScreenEmulatorSlot(slot)
		if got := screenEmuPool.Get(); got != nil {
			t.Fatalf("alt-screen-touched slot was pooled: %p", got)
		}
	})

	// 3. Oversized slot (> maxPooledScreenCells) is never pooled.
	t.Run("oversized_slot_never_pooled", func(t *testing.T) {
		slot := newScreenEmulatorSlot(300, 300) // 90,000 > 65,536
		for screenEmuPool.Get() != nil {
		}
		releaseScreenEmulatorSlot(slot)
		if got := screenEmuPool.Get(); got != nil {
			t.Fatalf("oversized slot was pooled: %p", got)
		}
	})

	// 4. Panicked slot is discarded (not pooled).
	t.Run("panicked_slot_never_pooled", func(t *testing.T) {
		slot := newScreenEmulatorSlot(40, 6)
		slot.emu.RegisterCsiHandler('z', func(ansi.Params) bool {
			panic("injected panic")
		})
		term := &terminal{
			meta:   Info{Cols: 40, Rows: 6, Alive: true},
			replay: newRing(ReplaySize),
		}
		term.screenState.emuSlot = slot
		term.screenState.emu = slot.emu
		term.screenState.cols = 40
		term.screenState.rows = 6
		term.screenState.end = 0
		term.replay.Write([]byte("\x1b[z"))
		for screenEmuPool.Get() != nil {
		}
		_ = term.screen()
		if got := screenEmuPool.Get(); got != nil {
			t.Fatalf("panicked slot was pooled: %p", got)
		}
	})
}

func TestSGRUpdateFaintMatchesEmulator(t *testing.T) {
	params := []string{
		"",
		"0",
		"00",
		"1",
		"2",
		"02",
		"22",
		"022",
		"32",
		"39",
		"90",
		";",
		"2;",
		"2:",
		";2",
		"2;;",
		"1;2",
		"2;1",
		"2;0",
		"0;2",
		"2;22",
		"22;2",
		"2;22;2",
		"2;0;22",
		"38;5;0",
		"38;5;2",
		"38;5;22",
		"48;5;2",
		"58;5;2",
		"38;2;0;0;0",
		"38;2;2;2;2",
		"38;2;0;2;22",
		"38;2;1;2;3;2",
		"38;2;1;2;3;0",
		"38:2::0:0:0",
		"38:2::2:2:2",
		"38:2:0:1:2:3",
		"38:2::1:2:3;2",
		"38:2::1:2:3;0",
		"38;2;2",
		"4:0",
		"4:1",
		"4:2",
		"4:3",
		"4:4",
		"4:5",
		"4:6",
		"4:",
		"4;0",
		"4;2",
		strings.Repeat("1;", 30) + "2",
		"2;" + strings.Repeat("1;", 29) + "0",
		strings.Repeat("1;", 31) + "2",
		"2;" + strings.Repeat("1;", 30) + "0",
		strings.Repeat("1;", 31) + "2;",
		"2;" + strings.Repeat("1;", 30) + "0;",
		strings.Repeat("1;", 32) + "2",
		"2;" + strings.Repeat("1;", 32) + "0",
		strings.Repeat("1;", 40) + "2",
		"2147483647",
		"2147483648",
		"2147483650",
		"21474836472",
	}

	for _, initFaint := range []bool{false, true} {
		for _, raw := range params {
			emu := newScreenEmulator(10, 2)
			var seq strings.Builder
			if initFaint {
				seq.WriteString("\x1b[2m")
			}
			seq.WriteString("\x1b[")
			seq.WriteString(raw)
			seq.WriteString("mX")
			if err := safeEmulatorWrite(emu, []byte(seq.String())); err != nil {
				t.Fatalf("raw=%q initFaint=%v write err: %v", raw, initFaint, err)
			}
			want := len(snapshotEmulator(emu, 10, 2).DimRows) == 1
			got := sgrUpdateFaint([]byte(raw), initFaint)
			if got != want {
				t.Fatalf("sgrUpdateFaint(%q, %v) = %v, want %v", raw, initFaint, got, want)
			}
		}
	}

	// Verify empty and single-parameter fast paths allocate nothing.
	for _, sample := range [][]byte{nil, []byte("0"), []byte("2"), []byte("7"), []byte("22"), []byte("27"), []byte("32")} {
		allocs := testing.AllocsPerRun(100, func() {
			_ = sgrUpdateFaint(sample, false)
			_ = sgrUpdateFaint(sample, true)
			_ = sgrUpdateDimAttrs(sample, 0)
			_ = sgrUpdateDimAttrs(sample, dimTrackedAttrs)
		})
		if allocs != 0 {
			t.Fatalf("sgrUpdateFaint/sgrUpdateDimAttrs(%q) allocated %.2f times/op, want 0", sample, allocs)
		}
	}
}

func TestDimRowsFocusedSoftwareCursorGhostSuggestion(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name        string
		row         string
		wantDimRows []int
	}{
		{
			name:        "unfocused_cjk_ghost_text",
			row:         "❯ \x1b[2m推送并合并 PR\x1b[22m",
			wantDimRows: []int{0},
		},
		{
			name:        "focused_cjk_software_cursor_ghost_text",
			row:         "❯ \x1b[7m推\x1b[27m\x1b[2m送并合并 PR\x1b[22m",
			wantDimRows: []int{0},
		},
		{
			name:        "focused_ascii_software_cursor_ghost_text",
			row:         "❯ \x1b[7mR\x1b[27m\x1b[2mun tests\x1b[22m",
			wantDimRows: []int{0},
		},
		{
			name:        "focused_codex_software_cursor_ghost_text",
			row:         "› \x1b[7mR\x1b[27m\x1b[2mun tests\x1b[22m",
			wantDimRows: []int{0},
		},
		{
			name:        "focused_bordered_claude_ghost_text",
			row:         "│ ❯ \x1b[7m推\x1b[27m\x1b[2m送 PR\x1b[22m │",
			wantDimRows: []int{0},
		},
		{
			name:        "real_user_text_with_block_cursor_not_dim",
			row:         "❯ \x1b[7mR\x1b[27mun tests",
			wantDimRows: nil,
		},
		{
			name:        "single_reverse_ascii_cell_not_dim",
			row:         "❯ \x1b[7ma\x1b[27m",
			wantDimRows: nil,
		},
		{
			name:        "single_reverse_cjk_cell_not_dim",
			row:         "❯ \x1b[7m推\x1b[27m",
			wantDimRows: nil,
		},
		{
			name:        "focused_reverse_plus_mixed_non_faint_tail_not_dim",
			row:         "❯ \x1b[7mR\x1b[27m\x1b[2mun \x1b[22mtests",
			wantDimRows: nil,
		},
		{
			name:        "non_prompt_row_with_reverse_plus_faint_not_dim",
			row:         "  \x1b[7mR\x1b[27m\x1b[2mun tests\x1b[22m",
			wantDimRows: nil,
		},
		{
			name:        "empty_prompt_with_reverse_space_cursor_not_dim",
			row:         "❯ \x1b[7m \x1b[27m",
			wantDimRows: nil,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sc := RenderScreen([]byte(tc.row), 80, 4)
			if !slices.Equal(sc.DimRows, tc.wantDimRows) {
				t.Fatalf("DimRows = %v, want %v (lines=%q)", sc.DimRows, tc.wantDimRows, sc.Lines)
			}
		})
	}

	// Persistent SGR 7 across scrolling lines must preserve full-replay parity.
	t.Run("persistent_reverse_fast_forward_parity", func(t *testing.T) {
		payload := []byte("\x1b[7m" + strings.Repeat("scroll\r\n", 20) + "❯ R\x1b[27m\x1b[2mun tests\x1b[22m")
		cut, _ := fastForwardScrollingTail(payload, defaultModes, 6, 0)
		if cut != 0 {
			t.Fatalf("expected persistent SGR 7 not to fast-forward, got cut=%d", cut)
		}
		want := renderFullReference(payload, 40, 6)
		got := RenderScreen(payload, 40, 6)
		assertScreenEqual(t, "persistent_reverse_fast_forward_parity", got, want)
		if !slices.Equal(got.DimRows, []int{5}) {
			t.Fatalf("DimRows = %v, want [5]", got.DimRows)
		}
	})
}

func TestUTF8Continuation0x9CInOSCDoesNotLeakIntoPromptCellGrid(t *testing.T) {
	t.Parallel()
	frame := []byte("\x1b[?1049h\x1b[2J\x1b[H" +
		"\x1b[2;1H────────────────────────────────────────" +
		"\x1b[3;1H❯ \x1b[7m \x1b[27m" +
		"\x1b[4;1H────────────────────────────────────────" +
		"\x1b[5;1H  ⏵⏵ auto mode on" +
		"\x1b[3;3H\x1b]0;✳ Claude Code · 本轮会话\x07")
	sc := RenderScreen(frame, 80, 8)
	if strings.TrimSpace(sc.Lines[2]) != "❯" {
		t.Fatalf("prompt row polluted by UTF-8 OSC title: got %q, want %q", sc.Lines[2], "❯")
	}
	if sc.CursorX != 2 || sc.CursorY != 2 {
		t.Fatalf("cursor = (%d,%d), want (2,2)", sc.CursorX, sc.CursorY)
	}

	slot := acquireScreenEmulator(80, 8)
	defer releaseScreenEmulatorSlot(slot)
	splitAt := len(frame) - len("\x9c\xb3 Claude Code · 本轮会话\x07")
	if err := slot.write(frame[:splitAt]); err != nil {
		t.Fatal(err)
	}
	if err := slot.write(frame[splitAt:]); err != nil {
		t.Fatal(err)
	}
	splitSc := snapshotEmulator(slot.emu, 80, 8)
	if strings.TrimSpace(splitSc.Lines[2]) != "❯" {
		t.Fatalf("split-chunk prompt row polluted by UTF-8 OSC title: got %q, want %q", splitSc.Lines[2], "❯")
	}

	// Edge cases: ESC+C0+], interrupted UTF-8 lead byte before \x1b], and raw C1 0x9D OSC.
	t.Run("esc_c0_and_c1_0x9d_and_interrupted_utf8", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			osc  string
		}{
			{"esc_cr_osc", "\x1b\r]0;✳ Claude Code\x07"},
			{"c1_0x9d_osc", "\x9d0;✳ Claude Code\x07"},
		} {
			raw := []byte("\x1b[?1049h\x1b[2J\x1b[H\x1b[3;1H❯ \x1b[3;3H" + tc.osc)
			got := RenderScreen(raw, 80, 6)
			if strings.TrimSpace(got.Lines[2]) != "❯" {
				t.Fatalf("%s leaked OSC payload into prompt row: %q", tc.name, got.Lines[2])
			}
		}

		// Interrupted UTF-8 lead byte \xe2 before \x1b] must NOT falsely enter OSC mode or corrupt CJK/❯ glyphs.
		brokenUTF8 := []byte("\x1b[?1049h\x1b[2J\x1b[H\xe2\x1b]中文\r\n❯ hello")
		gotBroken := RenderScreen(brokenUTF8, 80, 6)
		if !strings.Contains(gotBroken.Lines[0], "中文") || !strings.Contains(gotBroken.Lines[1], "❯ hello") {
			t.Fatalf("interrupted UTF-8 desynced OSC sanitizer: lines=%q", gotBroken.Lines)
		}
	})
}

