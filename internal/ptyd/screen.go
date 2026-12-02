package ptyd

import (
	"io"
	"slices"
	"strings"
	"sync"

	termvt "github.com/charmbracelet/x/vt"
)

// maxAltScreenIncrementalBytes caps how many bytes an alt-screen emulator
// processes incrementally before rebuilding from the 1 MiB replay buffer, since
// SetScrollbackSize only bounds the main screen's scrollback.
const maxAltScreenIncrementalBytes = 16 << 20

// maxCachedScreenEmulators bounds how many live terminals simultaneously pin a
// ~4.2 MiB VT emulator in memory. Evicted terminals keep their cached Screen
// snapshot so idle cache hits remain O(1) while pinning zero emulator bytes.
var maxCachedScreenEmulators = 4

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
	emu := termvt.NewEmulator(cols, rows)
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
		evictScreenEmulators(victims)
		return out
	}

	if st.emu != nil && st.cols == cols && st.rows == rows && st.end >= start && st.end < end && (!st.emu.IsAltScreen() || st.fedBytes < maxAltScreenIncrementalBytes) {
		readStart, readLen := st.end, int(end-st.end)
		t.replay.RLock()
		t.mu.Unlock()
		delta := t.replay.readAtLocked(readStart, readLen)
		t.replay.RUnlock()
		st.emu.Write(delta) //nolint:errcheck
		st.fedBytes += int64(len(delta))
	} else {
		t.replay.RLock()
		t.mu.Unlock()
		full := t.replay.bytesLocked()
		t.replay.RUnlock()
		full = full[leadingUTF8Continuations(full):]
		st.emu = newScreenEmulator(cols, rows)
		st.emu.Write(full) //nolint:errcheck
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
	evictScreenEmulators(victims)
	return out
}

// RenderScreen replays terminal output into a cols×rows emulator and returns
// what it shows at the end.
func RenderScreen(out []byte, cols, rows int) Screen {
	emu := newScreenEmulator(cols, rows)
	emu.Write(out) //nolint:errcheck
	return snapshotEmulator(emu, cols, rows)
}
