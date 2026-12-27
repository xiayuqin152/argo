package ptyd

import (
	"strings"
	"testing"
	"time"

	uv "github.com/charmbracelet/ultraviolet"
	termvt "github.com/charmbracelet/x/vt"
)

// withEmulatorHook replaces one emulator function seam and returns its restore.
func withEmulatorHook[T any](target *T, replacement T) func() {
	old := *target
	*target = replacement
	return func() { *target = old }
}

func assertFallbackScreen(t *testing.T, sc Screen, cols, rows int) {
	t.Helper()
	if sc.Cols != cols || sc.Rows != rows || len(sc.Lines) != max(rows, 1) {
		t.Fatalf("not a fallback screen: %+v", sc)
	}
	for i, line := range sc.Lines {
		if line != "" {
			t.Fatalf("fallback line %d = %q, want empty", i, line)
		}
	}
	if sc.CursorX != 0 || sc.CursorY != 0 || sc.CursorHidden || len(sc.DimRows) != 0 {
		t.Fatalf("fallback screen carries state: %+v", sc)
	}
}

func TestStage62SafeEmulatorWriteCoversSanitizePanic(t *testing.T) {
	emu := newScreenEmulator(10, 2)
	restore := withEmulatorHook(&emulatorSanitizeOSC, func([]byte, *emuOSCState) []byte {
		panic("injected sanitize panic")
	})
	defer restore()
	if err := safeEmulatorWriteWithOSC(emu, []byte("hello"), &emuOSCState{}); err == nil {
		t.Fatal("sanitize panic was not recovered as an error")
	}
}

func TestStage62SnapshotEmulatorPanicReturnsFallback(t *testing.T) {
	cases := []struct {
		name string
		set  func(*termvt.Emulator, int, int)
	}{
		{"cursor position", func(emu *termvt.Emulator, x, y int) {
			restore := withEmulatorHook(&emulatorCursorPosition, func(*termvt.Emulator) uv.Position {
				panic("injected cursor panic")
			})
			defer restore()
			sc := snapshotEmulator(emu, x, y)
			assertFallbackScreen(t, sc, x, y)
		}},
		{"string", func(emu *termvt.Emulator, x, y int) {
			restore := withEmulatorHook(&emulatorString, func(*termvt.Emulator) string {
				panic("injected string panic")
			})
			defer restore()
			sc := snapshotEmulator(emu, x, y)
			assertFallbackScreen(t, sc, x, y)
		}},
		{"cursor hidden", func(emu *termvt.Emulator, x, y int) {
			restore := withEmulatorHook(&emulatorCursorHidden, func(*termvt.Emulator) bool {
				panic("injected hidden panic")
			})
			defer restore()
			sc := snapshotEmulator(emu, x, y)
			assertFallbackScreen(t, sc, x, y)
		}},
		{"cell at", func(emu *termvt.Emulator, x, y int) {
			restore := withEmulatorHook(&emulatorCellAt, func(*termvt.Emulator, int, int) *uv.Cell {
				panic("injected cell panic")
			})
			defer restore()
			sc := snapshotEmulator(emu, x, y)
			assertFallbackScreen(t, sc, x, y)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			emu := newScreenEmulator(10, 2)
			_, _ = emu.Write([]byte("hello"))
			tc.set(emu, 10, 2)
		})
	}
	// Checked snapshot exposes the error so callers can discard the emulator.
	emu := newScreenEmulator(10, 2)
	restore := withEmulatorHook(&emulatorString, func(*termvt.Emulator) string {
		panic("injected checked snapshot panic")
	})
	defer restore()
	if sc, err := snapshotEmulatorChecked(emu, 8, 2); err == nil {
		t.Fatal("snapshot panic was not reported")
	} else {
		assertFallbackScreen(t, sc, 8, 2)
	}
}

func TestStage62SlotResizePanicDiscardsSlot(t *testing.T) {
	drainScreenEmuPool()
	slot := acquireScreenEmulator(10, 2)
	if slot == nil || slot.emu == nil {
		t.Fatal("failed to acquire screen emulator")
	}
	restore := withEmulatorHook(&emulatorResize, func(*termvt.Emulator, int, int) {
		panic("injected resize panic")
	})
	err := slot.resize(20, 4)
	restore()
	if err == nil || slot.emu != nil {
		t.Fatalf("resize panic: err=%v emu=%v", err, slot.emu != nil)
	}
	releaseScreenEmulatorSlot(slot)
	if got := screenEmuPool.Get(); got != nil {
		t.Fatalf("damaged slot returned to pool: %p", got)
	}

	// A pooled slot whose resize panics is discarded and replaced.
	drainScreenEmuPool()
	pooled := newScreenEmulatorSlot(10, 2)
	screenEmuPool.Put(pooled)
	restore = withEmulatorHook(&emulatorResize, func(*termvt.Emulator, int, int) {
		panic("injected pooled resize panic")
	})
	fresh := acquireScreenEmulator(5, 3)
	restore()
	if fresh == nil || fresh == pooled || fresh.emu == nil {
		t.Fatalf("acquire did not replace the damaged pooled slot: fresh=%v", fresh)
	}
	if got := screenEmuPool.Get(); got != nil {
		t.Fatalf("damaged pooled slot returned to pool: %p", got)
	}
	releaseScreenEmulatorSlot(fresh)
	drainScreenEmuPool()
}

func TestStage62ReleaseSlotIsAltScreenPanicDropsSlot(t *testing.T) {
	drainScreenEmuPool()
	slot := newScreenEmulatorSlot(10, 2)
	restore := withEmulatorHook(&emulatorIsAltScreen, func(*termvt.Emulator) bool {
		panic("injected IsAltScreen panic")
	})
	releaseScreenEmulatorSlot(slot)
	restore()
	if slot.emu != nil {
		t.Fatal("damaged slot retained its emulator")
	}
	if got := screenEmuPool.Get(); got != nil {
		t.Fatalf("damaged slot returned to pool: %p", got)
	}
}

func TestStage62RenderScreenPanicFallback(t *testing.T) {
	drainScreenEmuPool()
	restore := withEmulatorHook(&emulatorString, func(*termvt.Emulator) string {
		panic("injected RenderScreen snapshot panic")
	})
	sc := RenderScreen([]byte("hello"), 20, 3)
	restore()
	assertFallbackScreen(t, sc, 20, 3)
	if got := screenEmuPool.Get(); got != nil {
		t.Fatalf("damaged RenderScreen slot returned to pool: %p", got)
	}
}

func TestStage62TerminalScreenPanicKeepsLastSnapshotAndUnlocks(t *testing.T) {
	assertUnlocked := func(t *testing.T, term *terminal) {
		t.Helper()
		if !term.mu.TryLock() {
			t.Fatal("terminal.mu was left locked after recovered panic")
		}
		term.mu.Unlock()
		if !term.screenState.mu.TryLock() {
			t.Fatal("screenState.mu was left locked after recovered panic")
		}
		term.screenState.mu.Unlock()
	}
	for _, tc := range []struct {
		name string
		set  func() func()
	}{
		{"snapshot", func() func() {
			return withEmulatorHook(&emulatorString, func(*termvt.Emulator) string {
				panic("injected terminal snapshot panic")
			})
		}},
		{"alt screen check", func() func() {
			return withEmulatorHook(&emulatorIsAltScreen, func(*termvt.Emulator) bool {
				panic("injected terminal alt-screen panic")
			})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			drainScreenEmuPool()
			term := &terminal{
				meta:   Info{Cols: 40, Rows: 6, Alive: true},
				replay: newRing(ReplaySize),
			}
			term.replay.Write([]byte("hello\r\n"))
			first := term.screen()
			if !strings.Contains(strings.Join(first.Lines, "\n"), "hello") {
				t.Fatalf("initial screen: %+v", first)
			}
			term.replay.Write([]byte(" more"))
			restore := tc.set()
			got := term.screen()
			restore()
			if !strings.Contains(strings.Join(got.Lines, "\n"), "hello") {
				t.Fatalf("panic did not preserve the last valid snapshot: %+v", got)
			}
			if term.screenState.emu != nil {
				t.Fatal("damaged terminal emulator was retained")
			}
			assertUnlocked(t, term)
			if got := screenEmuPool.Get(); got != nil {
				t.Fatalf("damaged terminal slot returned to pool: %p", got)
			}
		})
	}
}

func TestStage62TrustObserverPanicRecovery(t *testing.T) {
	newObserver := func(t *testing.T) *trustObserver {
		t.Helper()
		drainScreenEmuPool()
		slot := acquireScreenEmulator(80, 24)
		if slot == nil || slot.emu == nil {
			t.Fatal("failed to acquire trust emulator")
		}
		return &trustObserver{
			slot: slot, emu: slot.emu, path: "/tmp/example-work", run: "run-1",
			cols: 80, rows: 24, phase: trustWaitScreen, feedEnd: -1,
		}
	}
	assertRejected := func(t *testing.T, tr *trustObserver, dropped *screenEmuSlot) {
		t.Helper()
		if dropped != nil {
			t.Fatalf("panic path returned a slot to release: %p", dropped)
		}
		if !tr.mu.TryLock() {
			t.Fatal("trustObserver.mu was left locked after recovered panic")
		}
		defer tr.mu.Unlock()
		if tr.phase != trustRejected || !tr.closed || !tr.done.Load() || tr.slot != nil || tr.emu != nil || tr.term != nil {
			t.Fatalf("trust observer did not converge: phase=%v closed=%v done=%v slot=%v emu=%v term=%v",
				tr.phase, tr.closed, tr.done.Load(), tr.slot, tr.emu, tr.term)
		}
		if got := screenEmuPool.Get(); got != nil {
			t.Fatalf("damaged trust slot returned to pool: %p", got)
		}
	}

	t.Run("observe evaluate panic", func(t *testing.T) {
		tr := newObserver(t)
		tr.term = &terminal{}
		restore := withEmulatorHook(&emulatorString, func(*termvt.Emulator) string {
			panic("injected trust evaluation panic")
		})
		tr.observe(tr.term, []byte("hello"), 5)
		restore()
		assertRejected(t, tr, nil)
	})

	t.Run("observe write panic", func(t *testing.T) {
		tr := newObserver(t)
		tr.term = &terminal{}
		restore := withEmulatorHook(&emulatorSanitizeOSC, func([]byte, *emuOSCState) []byte {
			panic("injected trust write panic")
		})
		tr.observe(tr.term, []byte("hello"), 5)
		restore()
		assertRejected(t, tr, nil)
	})

	t.Run("resize panic", func(t *testing.T) {
		tr := newObserver(t)
		restore := withEmulatorHook(&emulatorResize, func(*termvt.Emulator, int, int) {
			panic("injected trust resize panic")
		})
		tr.mu.Lock()
		dropped := tr.resizeLocked(100, 30)
		tr.mu.Unlock()
		restore()
		assertRejected(t, tr, dropped)
	})

	t.Run("refusal timer panic", func(t *testing.T) {
		tr := newObserver(t)
		tr.term = &terminal{}
		tr.seenAt = time.Now().Add(-time.Second)
		tr.feedEnd = 0
		restore := withEmulatorHook(&emulatorString, func(*termvt.Emulator) string {
			panic("injected trust refusal timer panic")
		})
		tr.refusalExpired()
		restore()
		assertRejected(t, tr, nil)
	})
}
