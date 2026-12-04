package ptyd

import (
	"fmt"
	"io"
	"log"
	"runtime/debug"
	"slices"
	"strings"
	"sync"

	"github.com/charmbracelet/x/ansi"
	termvt "github.com/charmbracelet/x/vt"
)

// maxAltScreenIncrementalBytes caps how many bytes an alt-screen emulator
// processes incrementally before rebuilding from the 1 MiB replay buffer, since
// SetScrollbackSize only bounds the main screen's scrollback.
const maxAltScreenIncrementalBytes = 16 << 20

// maxCachedScreenEmulators bounds how many live terminals simultaneously pin a
// 1-line-scrollback (~150 KiB) VT emulator in memory. Raising this to 16
// avoids round-robin eviction/replay thrashing across multi-terminal workspaces
// while keeping total pinned emulator memory under ~2.5 MiB.
var maxCachedScreenEmulators = 16

var screenEmuCache struct {
	mu    sync.Mutex
	order []*terminalScreen // MRU at index 0, LRU at tail
}

func screenCacheTouch(st *terminalScreen) []*terminalScreen {
	screenEmuCache.mu.Lock()
	defer screenEmuCache.mu.Unlock()
	idx := -1
	for i, cur := range screenEmuCache.order {
		if cur == st {
			idx = i
			break
		}
	}
	if idx == 0 {
		// Already MRU.
	} else if idx > 0 {
		copy(screenEmuCache.order[1:idx+1], screenEmuCache.order[0:idx])
		screenEmuCache.order[0] = st
	} else {
		screenEmuCache.order = append(screenEmuCache.order, nil)
		copy(screenEmuCache.order[1:], screenEmuCache.order[:len(screenEmuCache.order)-1])
		screenEmuCache.order[0] = st
	}
	limit := maxCachedScreenEmulators
	if limit < 1 {
		limit = 1
	}
	if len(screenEmuCache.order) <= limit {
		return nil
	}
	evict := append([]*terminalScreen(nil), screenEmuCache.order[limit:]...)
	clear(screenEmuCache.order[limit:])
	screenEmuCache.order = screenEmuCache.order[:limit]
	return evict
}

func screenCacheRemove(st *terminalScreen) {
	screenEmuCache.mu.Lock()
	for i, cur := range screenEmuCache.order {
		if cur == st {
			copy(screenEmuCache.order[i:], screenEmuCache.order[i+1:])
			screenEmuCache.order[len(screenEmuCache.order)-1] = nil
			screenEmuCache.order = screenEmuCache.order[:len(screenEmuCache.order)-1]
			break
		}
	}
	screenEmuCache.mu.Unlock()
}

func screenCacheContains(st *terminalScreen) bool {
	screenEmuCache.mu.Lock()
	defer screenEmuCache.mu.Unlock()
	for _, cur := range screenEmuCache.order {
		if cur == st {
			return true
		}
	}
	return false
}

func evictScreenEmulators(victims []*terminalScreen) {
	for _, v := range victims {
		v.mu.Lock()
		if !screenCacheContains(v) {
			v.emu = nil
			v.fedBytes = 0
		}
		v.mu.Unlock()
	}
}

// Screen is what a terminal shows now, rebuilt from its buffered output: the
// rows as text and where the cursor is (0-based). Only as faithful as the
// buffered output is complete; a TUI that redraws its bottom lines is
// reproduced, a stream that began before the buffer is not guaranteed.
type Screen struct {
	Cols         int      `json:"cols"`
	Rows         int      `json:"rows"`
	Lines        []string `json:"lines"`
	CursorX      int      `json:"cursor_x"`
	CursorY      int      `json:"cursor_y"`
	CursorHidden bool     `json:"cursor_hidden,omitempty"`
}

// terminalScreen maintains an incremental VT emulator and the last rendered
// screen snapshot for one terminal. Zero-value safe; its mutex is always
// acquired outside terminal.mu (lock order: st.mu -> t.mu -> t.replayMu,
// and st.mu -> screenEmuCache.mu).
type terminalScreen struct {
	mu       sync.Mutex
	emu      *termvt.Emulator
	valid    bool
	end      int64
	cols     int
	rows     int
	fedBytes int64
	screen   Screen
}

func newScreenEmulator(cols, rows int) *termvt.Emulator {
	cols = max(cols, 1)
	rows = max(rows, 1)
	emu := termvt.NewEmulator(cols, rows)
	// Clamp DECSTBM ('r') and DECSLRM ('s') scroll margins in-place before
	// charmbracelet/x/vt's built-in handlers run (LIFO order). vt@v0.1.0 never
	// upper-clamps bottom/right margins to Height()/Width(), which panics inside
	// ultraviolet.(*Buffer).InsertLineArea / DeleteLineArea / InsertCellArea when
	// a scroll sequence exceeds the current emulator dimensions.
	emu.RegisterCsiHandler('r', func(params ansi.Params) bool {
		h := max(emu.Height(), 1)
		if len(params) > 0 {
			top := params[0].Param(1)
			if top < 1 {
				top = 1
			} else if top > h {
				top = h
			}
			params[0] = ansi.Param(ansi.Parameter(top, params[0].HasMore()))
		}
		if len(params) > 1 {
			bottom := params[1].Param(h)
			if bottom < 1 || bottom > h {
				bottom = h
			}
			params[1] = ansi.Param(ansi.Parameter(bottom, params[1].HasMore()))
		}
		return false
	})
	emu.RegisterCsiHandler('s', func(params ansi.Params) bool {
		w := max(emu.Width(), 1)
		if len(params) > 0 {
			left := params[0].Param(1)
			if left < 1 {
				left = 1
			} else if left > w {
				left = w
			}
			params[0] = ansi.Param(ansi.Parameter(left, params[0].HasMore()))
		}
		if len(params) > 1 {
			right := params[1].Param(w)
			if right < 1 || right > w {
				right = w
			}
			params[1] = ansi.Param(ansi.Parameter(right, params[1].HasMore()))
		}
		return false
	})
	// SetScrollbackSize(0) is a no-op in charmbracelet/x/vt; 1 caps main-screen
	// scrollback growth on long-running terminals.
	emu.SetScrollbackSize(1)
	// Close the internal query-response pipe immediately (without emu.Close())
	// so DA/DSR/OSC responses fail non-blockingly with io.ErrClosedPipe and no
	// drain goroutine is needed or leaked.
	if closer, ok := emu.InputPipe().(io.Closer); ok {
		_ = closer.Close()
	}
	return emu
}

// safeEmulatorWrite feeds p into emu, recovering any panic in the third-party
// VT emulator so callers never crash ptyd or leave locks held.
func safeEmulatorWrite(emu *termvt.Emulator, p []byte) (err error) {
	if emu == nil || len(p) == 0 {
		return nil
	}
	defer func() {
		if r := recover(); r != nil {
			log.Printf("ptyd: recovered VT emulator panic: %v\n%s", r, debug.Stack())
			err = fmt.Errorf("vt emulator panic: %v", r)
		}
	}()
	_, err = emu.Write(p)
	return err
}

func fallbackScreen(cols, rows int) Screen {
	return Screen{
		Cols:  cols,
		Rows:  rows,
		Lines: make([]string, max(rows, 1)),
	}
}

func snapshotEmulator(emu *termvt.Emulator, cols, rows int) Screen {
	pos := emu.CursorPosition()
	return Screen{
		Cols:         cols,
		Rows:         rows,
		Lines:        strings.Split(emu.String(), "\n"),
		CursorX:      pos.X,
		CursorY:      pos.Y,
		CursorHidden: emu.CursorHidden(),
	}
}

func cloneScreen(sc Screen) Screen {
	sc.Lines = slices.Clone(sc.Lines)
	return sc
}

// releaseScreenEmulator drops the live VT emulator (e.g. after readLoop exits)
// while keeping the last rendered snapshot for exact cache hits.
func (t *terminal) releaseScreenEmulator() {
	st := &t.screenState
	st.mu.Lock()
	st.emu = nil
	st.fedBytes = 0
	screenCacheRemove(st)
	st.mu.Unlock()
}

// resetScreen drops both the VT emulator and cached snapshot when closing.
func (t *terminal) resetScreen() {
	st := &t.screenState
	st.mu.Lock()
	st.emu = nil
	st.valid = false
	st.end = 0
	st.cols = 0
	st.rows = 0
	st.fedBytes = 0
	st.screen = Screen{}
	screenCacheRemove(st)
	st.mu.Unlock()
}

func (t *terminal) screen() Screen {
	st := &t.screenState
	var victims []*terminalScreen
	st.mu.Lock()
	stLocked := true
	defer func() {
		if stLocked {
			st.mu.Unlock()
		}
	}()

	t.mu.Lock()
	start := t.replay.Start()
	end := t.replay.End()
	cols, rows := t.meta.Cols, t.meta.Rows
	done := !t.meta.Alive && t.outputDone

	if st.valid && st.end == end && st.cols == cols && st.rows == rows {
		t.mu.Unlock()
		if done {
			st.emu = nil
			st.fedBytes = 0
			screenCacheRemove(st)
		} else if st.emu != nil {
			victims = screenCacheTouch(st)
		}
		out := cloneScreen(st.screen)
		st.mu.Unlock()
		stLocked = false
		evictScreenEmulators(victims)
		return out
	}

	hasResizeSince := t.vt != nil && len(t.vt.sizes) > 0 && t.vt.sizes[len(t.vt.sizes)-1].Offset > st.end
	if st.emu != nil && st.cols == cols && st.rows == rows && st.end >= start && st.end < end && !hasResizeSince && (!st.emu.IsAltScreen() || st.fedBytes < maxAltScreenIncrementalBytes) {
		readStart, readLen := st.end, int(end-st.end)
		t.replay.RLock()
		t.mu.Unlock()
		delta := t.replay.readAtLocked(readStart, readLen)
		t.replay.RUnlock()
		if err := safeEmulatorWrite(st.emu, delta); err != nil {
			st.emu = nil
			st.fedBytes = 0
			screenCacheRemove(st)
			if st.valid && st.cols == cols && st.rows == rows {
				return cloneScreen(st.screen)
			}
			return fallbackScreen(cols, rows)
		}
		st.fedBytes += int64(len(delta))
	} else if t.vt != nil && t.vt.pos == end {
		cp := t.vt.ReplayPoint(start)
		prefix := cp.modes.Restore()
		g0, sizes := t.vt.GeometryFrom(cp.off)
		t.replay.RLock()
		t.mu.Unlock()
		var data []byte
		if end > cp.off {
			data = t.replay.readAtLocked(cp.off, int(end-cp.off))
		}
		t.replay.RUnlock()

		initCols, initRows := g0.Cols, g0.Rows
		if initCols <= 0 || initRows <= 0 {
			initCols, initRows = cols, rows
		}
		curCols, curRows := max(initCols, 1), max(initRows, 1)
		emu := newScreenEmulator(curCols, curRows)
		var writeErr error
		if len(prefix) > 0 {
			writeErr = safeEmulatorWrite(emu, prefix)
		}
		dataEnd := cp.off + int64(len(data))
		curOff := cp.off
		for _, sz := range sizes {
			if writeErr != nil {
				break
			}
			segEnd := min(sz.Offset, dataEnd)
			if segEnd > curOff {
				writeErr = safeEmulatorWrite(emu, data[curOff-cp.off:segEnd-cp.off])
				curOff = segEnd
			}
			if writeErr == nil && sz.Cols > 0 && sz.Rows > 0 {
				nc, nr := max(sz.Cols, 1), max(sz.Rows, 1)
				if nc != curCols || nr != curRows {
					emu.Resize(nc, nr)
					curCols, curRows = nc, nr
				}
			}
		}
		if writeErr == nil && curOff < dataEnd {
			writeErr = safeEmulatorWrite(emu, data[curOff-cp.off:])
		}
		if writeErr == nil {
			targetCols, targetRows := max(cols, 1), max(rows, 1)
			if curCols != targetCols || curRows != targetRows {
				emu.Resize(targetCols, targetRows)
			}
		}
		if writeErr != nil {
			st.emu = nil
			st.fedBytes = 0
			screenCacheRemove(st)
			if st.valid && st.cols == cols && st.rows == rows {
				return cloneScreen(st.screen)
			}
			return fallbackScreen(cols, rows)
		}
		st.emu = emu
		st.fedBytes = int64(len(prefix) + len(data))
	} else {
		t.replay.RLock()
		t.mu.Unlock()
		full := t.replay.bytesLocked()
		t.replay.RUnlock()
		full = full[leadingUTF8Continuations(full):]
		emu := newScreenEmulator(cols, rows)
		if err := safeEmulatorWrite(emu, full); err != nil {
			st.emu = nil
			st.fedBytes = 0
			screenCacheRemove(st)
			if st.valid && st.cols == cols && st.rows == rows {
				return cloneScreen(st.screen)
			}
			return fallbackScreen(cols, rows)
		}
		st.emu = emu
		st.fedBytes = int64(len(full))
	}

	sc := snapshotEmulator(st.emu, cols, rows)
	st.valid = true
	st.end = end
	st.cols = cols
	st.rows = rows
	st.screen = sc
	if done {
		st.emu = nil
		st.fedBytes = 0
		screenCacheRemove(st)
	} else {
		victims = screenCacheTouch(st)
	}
	out := cloneScreen(sc)
	st.mu.Unlock()
	stLocked = false
	evictScreenEmulators(victims)
	return out
}

// RenderScreen replays terminal output into a cols×rows emulator and returns
// what it shows at the end.
func RenderScreen(out []byte, cols, rows int) Screen {
	emu := newScreenEmulator(cols, rows)
	if err := safeEmulatorWrite(emu, out); err != nil {
		return fallbackScreen(cols, rows)
	}
	return snapshotEmulator(emu, cols, rows)
}
