package ptyd

import (
	"fmt"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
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
		[]byte("\x1b["),      // split CSI
		[]byte("31mRED\x1b"), // split SGR reset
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
