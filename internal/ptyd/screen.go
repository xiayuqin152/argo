package ptyd

import (
	"fmt"
	"io"
	"log"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"
	ansiparser "github.com/charmbracelet/x/ansi/parser"
	termvt "github.com/charmbracelet/x/vt"

	"loom/internal/perfmode"
)

// maxAltScreenIncrementalBytes caps how many bytes an alt-screen emulator
// processes incrementally before rebuilding from the replay buffer, since
// SetScrollbackSize only bounds the main screen's scrollback.
const (
	maxAltScreenIncrementalBytes    = 64 << 20
	ecoMaxAltScreenIncrementalBytes = 4 << 20
	defaultCachedScreenEmulators    = 64
	ecoCachedScreenEmulators        = 4
	defaultScreenEmuIdleTTL         = 2 * time.Minute
	screenScratchIncrementalMin     = 64 << 10
)

// maxCachedScreenEmulators bounds how many live terminals simultaneously pin a
// VT emulator (~4.5 MiB each due to the 4 MiB ANSI parser data buffer) in memory,
// keeping active terminals incremental without LRU thrashing (capped at ~288 MiB
// in high mode, ~18 MiB in ARGO_PERFORMANCE_MODE=eco).
var maxCachedScreenEmulators = defaultCachedScreenEmulators

func effectiveAltScreenIncrementalBytes() int64 {
	return perfmode.Pick(int64(maxAltScreenIncrementalBytes), int64(ecoMaxAltScreenIncrementalBytes))
}

func effectiveCachedScreenEmulators() int {
	if maxCachedScreenEmulators == defaultCachedScreenEmulators {
		return perfmode.Pick(defaultCachedScreenEmulators, ecoCachedScreenEmulators)
	}
	return maxCachedScreenEmulators
}

// maxPooledScreenCells caps the high-water cell count of emulators retained in
// screenEmuPool so unusually large panes are discarded after use.
const maxPooledScreenCells = 65536

// screenPoolResetSeq flushes up to 3 trailing bytes of any interrupted 4-byte
// UTF-8 sequence, cancels any open ESC/CSI/OSC/DCS state via CAN (0x18), runs
// RIS (\x1bc) for a full terminal reset, and clears scrollback via ED 3.
const screenPoolResetSeq = "\x18\x18\x18\x18\x1bc\x1b[3J"

type emuOSCState struct {
	state   ansiparser.State
	utf8Rem uint8
}

func (s *emuOSCState) advance(b byte) (sanitize bool) {
	if s.state == ansiparser.Utf8State {
		if s.utf8Rem > 1 {
			s.utf8Rem--
		} else {
			s.utf8Rem = 0
			s.state = ansiparser.GroundState
		}
		return false
	}
	if s.state == ansiparser.OscStringState && b >= 0x80 {
		// Rewriting b to '?' keeps x/ansi in OscStringState (PutAction) and
		// prevents UTF-8 continuation byte 0x9C from acting as C1 ST.
		return true
	}
	next, _ := ansiparser.Table.Transition(s.state, b)
	s.state = next
	if next == ansiparser.Utf8State {
		switch {
		case b <= 0xdf:
			s.utf8Rem = 1
		case b <= 0xef:
			s.utf8Rem = 2
		default:
			s.utf8Rem = 3
		}
	}
	return false
}

type screenEmuSlot struct {
	emu      *termvt.Emulator
	altUsed  bool
	maxCells int
	oscState emuOSCState
}

// Indirections over third-party emulator calls let panic-recovery tests inject
// faults at each boundary without changing production call sites.
var (
	emulatorResize         = func(emu *termvt.Emulator, cols, rows int) { emu.Resize(cols, rows) }
	emulatorIsAltScreen    = func(emu *termvt.Emulator) bool { return emu.IsAltScreen() }
	emulatorCursorPosition = func(emu *termvt.Emulator) uv.Position { return emu.CursorPosition() }
	emulatorString         = func(emu *termvt.Emulator) string { return emu.String() }
	emulatorCursorHidden   = func(emu *termvt.Emulator) bool { return emu.CursorHidden() }
	emulatorCellAt         = func(emu *termvt.Emulator, x, y int) *uv.Cell { return emu.CellAt(x, y) }
	emulatorSanitizeOSC    = sanitizeEmulatorOSC
)

var errScreenEmulatorUnavailable = fmt.Errorf("screen emulator unavailable")

// sanitizeEmulatorOSC replaces non-ASCII bytes (>= 0x80) inside OSC payloads
// (\x1b] / 0x9D ... \x07 or \x1b\\) with '?' before feeding charmbracelet/x/vt@v0.1.0,
// tracking transitions with ansiparser.Table.Transition + UTF-8 continuation length
// so ESC+C0, interrupted UTF-8 before \x1b], and C1 0x9D OSC stay in lockstep with x/vt.
func sanitizeEmulatorOSC(p []byte, state *emuOSCState) []byte {
	scan := *state
	needCopy := false
	for i := 0; i < len(p); i++ {
		if scan.advance(p[i]) {
			needCopy = true
			break
		}
	}
	if !needCopy {
		*state = scan
		return p
	}
	st := *state
	out := make([]byte, len(p))
	copy(out, p)
	for i := 0; i < len(out); i++ {
		if st.advance(out[i]) {
			out[i] = '?'
		}
	}
	*state = st
	return out
}

func (s *screenEmuSlot) write(p []byte) error {
	if s == nil {
		return nil
	}
	return safeEmulatorWriteWithOSC(s.emu, p, &s.oscState)
}

func writeSlotOrEmu(slot *screenEmuSlot, emu *termvt.Emulator, p []byte) error {
	if slot != nil {
		return safeEmulatorWriteWithOSC(slot.emu, p, &slot.oscState)
	}
	return safeEmulatorWrite(emu, p)
}

func (s *screenEmuSlot) recordSize(cols, rows int) {
	w, h := max(cols, 1), max(rows, 1)
	if w > maxPooledScreenCells/h {
		s.maxCells = maxPooledScreenCells + 1
		return
	}
	if cells := w * h; cells > s.maxCells {
		s.maxCells = cells
	}
}

func (s *screenEmuSlot) resize(cols, rows int) (err error) {
	if s == nil || s.emu == nil {
		return errScreenEmulatorUnavailable
	}
	cols, rows = max(cols, 1), max(rows, 1)
	defer func() {
		if r := recover(); r != nil {
			log.Printf("ptyd: recovered VT emulator panic in resize: %v\n%s", r, debug.Stack())
			s.emu = nil // discard the damaged emulator; never return it to the pool
			err = fmt.Errorf("vt emulator resize panic: %v", r)
		}
	}()
	emulatorResize(s.emu, cols, rows)
	s.recordSize(cols, rows)
	return nil
}

var screenEmuPool sync.Pool

func newScreenEmulatorSlot(cols, rows int) *screenEmuSlot {
	cols, rows = max(cols, 1), max(rows, 1)
	emu := newScreenEmulator(cols, rows)
	slot := &screenEmuSlot{emu: emu}
	slot.recordSize(cols, rows)
	emu.SetCallbacks(termvt.Callbacks{
		AltScreen: func(on bool) {
			if on {
				slot.altUsed = true
			}
		},
	})
	return slot
}

func acquireScreenEmulator(cols, rows int) (slot *screenEmuSlot) {
	cols, rows = max(cols, 1), max(rows, 1)
	defer func() {
		if r := recover(); r != nil {
			log.Printf("ptyd: recovered VT emulator panic in acquire: %v\n%s", r, debug.Stack())
			slot = nil
		}
	}()
	if v := screenEmuPool.Get(); v != nil {
		s := v.(*screenEmuSlot)
		if err := s.resize(cols, rows); err == nil {
			return s
		}
		// resize discarded the damaged pooled emulator; allocate a fresh one.
	}
	return newScreenEmulatorSlot(cols, rows)
}

func releaseScreenEmulatorSlot(slot *screenEmuSlot) {
	if slot == nil || slot.emu == nil {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			log.Printf("ptyd: recovered VT emulator panic while releasing slot: %v\n%s", r, debug.Stack())
			slot.emu = nil // discard the damaged emulator; never return it to the pool
		}
	}()
	if slot.altUsed || emulatorIsAltScreen(slot.emu) || slot.maxCells > maxPooledScreenCells {
		return
	}
	slot.oscState = emuOSCState{}
	if err := slot.write([]byte(screenPoolResetSeq)); err != nil {
		return
	}
	slot.oscState = emuOSCState{}
	if slot.altUsed || emulatorIsAltScreen(slot.emu) {
		return
	}
	screenEmuPool.Put(slot)
}

var screenScratchPool sync.Pool

func getScreenScratchBuf(n int) (*[]byte, []byte) {
	if bp, ok := screenScratchPool.Get().(*[]byte); ok && cap(*bp) >= n {
		return bp, (*bp)[:n]
	}
	b := make([]byte, n)
	return &b, b
}

func putScreenScratchBuf(bp *[]byte) {
	if bp == nil || cap(*bp) > ReplaySize {
		return
	}
	*bp = (*bp)[:0]
	screenScratchPool.Put(bp)
}

func readReplayScratchLocked(r *ring, off int64, maxLen int) (*[]byte, []byte) {
	if maxLen <= 0 || off < r.startLocked() {
		return nil, nil
	}
	n := int(min(int64(maxLen), r.end-off))
	if n <= 0 {
		return nil, nil
	}
	bp, buf := getScreenScratchBuf(n)
	got := r.readIntoLocked(buf, off)
	if got <= 0 {
		putScreenScratchBuf(bp)
		return nil, nil
	}
	return bp, buf[:got]
}

type screenCacheEntry struct {
	st      *terminalScreen
	lastFed time.Time
}

var screenEmuCache struct {
	mu          sync.Mutex
	order       []screenCacheEntry // MRU at index 0, LRU at tail
	idleTimer   *time.Timer
	idleTimerAt time.Time
	sweepGen    uint64
	idleTTL     time.Duration    // 0 uses defaultScreenEmuIdleTTL
	nowFn       func() time.Time // nil uses time.Now
}

func screenCacheNowLocked() time.Time {
	if screenEmuCache.nowFn != nil {
		return screenEmuCache.nowFn()
	}
	return time.Now()
}

func screenCacheIdleTTLLocked() time.Duration {
	if screenEmuCache.idleTTL > 0 {
		return screenEmuCache.idleTTL
	}
	return defaultScreenEmuIdleTTL
}

func stopIdleSweepLocked() {
	if screenEmuCache.idleTimer != nil {
		screenEmuCache.idleTimer.Stop()
		screenEmuCache.idleTimer = nil
	}
	screenEmuCache.idleTimerAt = time.Time{}
	screenEmuCache.sweepGen++
}

func armIdleSweepLocked(now time.Time) {
	if len(screenEmuCache.order) == 0 {
		stopIdleSweepLocked()
		return
	}
	ttl := screenCacheIdleTTLLocked()
	if ttl <= 0 {
		return
	}
	earliest := screenEmuCache.order[0].lastFed
	for _, e := range screenEmuCache.order[1:] {
		if e.lastFed.Before(earliest) {
			earliest = e.lastFed
		}
	}
	if earliest.IsZero() {
		earliest = now
	}
	target := earliest.Add(ttl)
	if screenEmuCache.idleTimer != nil && !target.Before(screenEmuCache.idleTimerAt) {
		return
	}
	if screenEmuCache.idleTimer != nil {
		screenEmuCache.idleTimer.Stop()
	}
	delay := target.Sub(now)
	if delay < time.Millisecond {
		delay = time.Millisecond
	}
	screenEmuCache.sweepGen++
	gen := screenEmuCache.sweepGen
	screenEmuCache.idleTimerAt = now.Add(delay)
	screenEmuCache.idleTimer = time.AfterFunc(delay, func() {
		sweepIdleScreenEmulators(gen)
	})
}

func sweepIdleScreenEmulators(gen uint64) {
	screenEmuCache.mu.Lock()
	if gen != screenEmuCache.sweepGen {
		screenEmuCache.mu.Unlock()
		return
	}
	screenEmuCache.idleTimer = nil
	screenEmuCache.idleTimerAt = time.Time{}
	now := screenCacheNowLocked()
	ttl := screenCacheIdleTTLLocked()
	var expired []*terminalScreen
	kept := screenEmuCache.order[:0]
	for _, cur := range screenEmuCache.order {
		if !cur.lastFed.IsZero() && now.Sub(cur.lastFed) >= ttl {
			expired = append(expired, cur.st)
			continue
		}
		kept = append(kept, cur)
	}
	if len(kept) < len(screenEmuCache.order) {
		clear(screenEmuCache.order[len(kept):])
		screenEmuCache.order = kept
	}
	armIdleSweepLocked(now)
	screenEmuCache.mu.Unlock()
	evictScreenEmulators(expired)
}

func screenCacheTouchLocked(st *terminalScreen, lastFed, now time.Time, ttl time.Duration) []*terminalScreen {
	idx := -1
	for i, cur := range screenEmuCache.order {
		if cur.st == st {
			idx = i
			break
		}
	}
	entry := screenCacheEntry{st: st, lastFed: lastFed}
	if idx == 0 {
		screenEmuCache.order[0] = entry
	} else if idx > 0 {
		copy(screenEmuCache.order[1:idx+1], screenEmuCache.order[0:idx])
		screenEmuCache.order[0] = entry
	} else {
		screenEmuCache.order = append(screenEmuCache.order, screenCacheEntry{})
		copy(screenEmuCache.order[1:], screenEmuCache.order[:len(screenEmuCache.order)-1])
		screenEmuCache.order[0] = entry
	}
	limit := effectiveCachedScreenEmulators()
	if limit < 1 {
		limit = 1
	}
	var evict []*terminalScreen
	kept := screenEmuCache.order[:1]
	for _, cur := range screenEmuCache.order[1:] {
		if !cur.lastFed.IsZero() && now.Sub(cur.lastFed) >= ttl {
			evict = append(evict, cur.st)
			continue
		}
		kept = append(kept, cur)
	}
	if len(kept) < len(screenEmuCache.order) {
		clear(screenEmuCache.order[len(kept):])
		screenEmuCache.order = kept
	}
	if len(screenEmuCache.order) > limit {
		for _, cur := range screenEmuCache.order[limit:] {
			evict = append(evict, cur.st)
		}
		clear(screenEmuCache.order[limit:])
		screenEmuCache.order = screenEmuCache.order[:limit]
	}
	armIdleSweepLocked(now)
	return evict
}

// screenCacheRecordFed updates st's incremental-feed timestamp and LRU position,
// returning the recorded timestamp and any evicted terminals.
func screenCacheRecordFed(st *terminalScreen) (time.Time, []*terminalScreen) {
	screenEmuCache.mu.Lock()
	defer screenEmuCache.mu.Unlock()
	now := screenCacheNowLocked()
	ttl := screenCacheIdleTTLLocked()
	return now, screenCacheTouchLocked(st, now, now, ttl)
}

// screenCacheTouchIfFresh refreshes st's LRU position without extending lastFed.
// If st has already aged past the idle TTL, it removes st and returns kept=false
// so the caller detaches st.emu while keeping st.screen intact.
func screenCacheTouchIfFresh(st *terminalScreen, lastFed time.Time) (kept bool, victims []*terminalScreen) {
	screenEmuCache.mu.Lock()
	defer screenEmuCache.mu.Unlock()
	now := screenCacheNowLocked()
	ttl := screenCacheIdleTTLLocked()
	if !lastFed.IsZero() && now.Sub(lastFed) >= ttl {
		screenCacheRemoveLocked(st)
		return false, nil
	}
	return true, screenCacheTouchLocked(st, lastFed, now, ttl)
}

func screenCacheRemoveLocked(st *terminalScreen) {
	for i, cur := range screenEmuCache.order {
		if cur.st == st {
			copy(screenEmuCache.order[i:], screenEmuCache.order[i+1:])
			screenEmuCache.order[len(screenEmuCache.order)-1] = screenCacheEntry{}
			screenEmuCache.order = screenEmuCache.order[:len(screenEmuCache.order)-1]
			break
		}
	}
	if len(screenEmuCache.order) == 0 {
		stopIdleSweepLocked()
	}
}

func screenCacheRemove(st *terminalScreen) {
	screenEmuCache.mu.Lock()
	screenCacheRemoveLocked(st)
	screenEmuCache.mu.Unlock()
}

func screenCacheContains(st *terminalScreen) bool {
	screenEmuCache.mu.Lock()
	defer screenEmuCache.mu.Unlock()
	for _, cur := range screenEmuCache.order {
		if cur.st == st {
			return true
		}
	}
	return false
}

func evictScreenEmulators(victims []*terminalScreen) {
	for _, v := range victims {
		v.mu.Lock()
		var slot *screenEmuSlot
		if !screenCacheContains(v) {
			slot = v.detachEmuLocked()
		}
		v.mu.Unlock()
		releaseScreenEmulatorSlot(slot)
	}
}

// KeyboardState is local to one incarnation of one PTY. An empty ID is a
// legacy screen. Seq zero is a valid snapshot before the first keystroke.
type KeyboardState struct {
	ID  string `json:"id"`
	Seq uint64 `json:"seq"`
}

func (t *terminal) keyboardLocked() KeyboardState {
	if t.keyboard.ID == "" {
		t.keyboard.ID = randomInstanceID()
	}
	return t.keyboard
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
	DimRows      []int    `json:"dim_rows,omitempty"`

	Keyboard KeyboardState `json:"keyboard,omitzero"`
}

// terminalScreen maintains an incremental VT emulator and the last rendered
// screen snapshot for one terminal. Zero-value safe; its mutex is always
// acquired outside terminal.mu (lock order: st.mu -> t.mu -> t.replayMu,
// and st.mu -> screenEmuCache.mu).
type terminalScreen struct {
	mu       sync.Mutex
	emu      *termvt.Emulator
	emuSlot  *screenEmuSlot
	valid    bool
	end      int64
	cols     int
	rows     int
	fedBytes int64
	lastFed  time.Time
	screen   Screen
}

func (st *terminalScreen) detachEmuLocked() *screenEmuSlot {
	slot := st.emuSlot
	st.emuSlot = nil
	st.emu = nil
	st.fedBytes = 0
	st.lastFed = time.Time{}
	return slot
}

func (st *terminalScreen) discardEmuLocked() {
	st.emuSlot = nil
	st.emu = nil
	st.fedBytes = 0
	st.lastFed = time.Time{}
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
	// Clamp O(n) CSI repeat/erase/tab loops in charmbracelet/x/vt@v0.1.0 before
	// built-in handlers execute (LIFO order) so 2.15B parameters cannot CPU-DoS
	// screen() or trustObserver. Only rewrite params[0] when n > limit so 0,
	// missing params, and HasMore() semantics stay exact.
	clampFirstParam := func(cmd int, limitFn func() int) {
		emu.RegisterCsiHandler(cmd, func(params ansi.Params) bool {
			if len(params) > 0 {
				limit := limitFn()
				if n := params[0].Param(0); n > limit {
					params[0] = ansi.Param(ansi.Parameter(limit, params[0].HasMore()))
				}
			}
			return false
		})
	}
	clampFirstParam('b', func() int {
		w := int64(max(emu.Width(), 1))
		h := int64(max(emu.Height(), 1))
		if w > 65535/h {
			return 65535
		}
		return int(max(w*h, 1))
	})
	clampWidth := func() int { return max(emu.Width(), 1) }
	clampFirstParam('X', clampWidth)
	clampFirstParam('I', clampWidth)
	clampFirstParam('Z', clampWidth)
	// Rewrite ED 2 (\x1b[2J) to ED 3 (\x1b[3J) so screen clears do not clone
	// every non-empty row into scrs[0]/scrs[1] scrollback.
	emu.RegisterCsiHandler('J', func(params ansi.Params) bool {
		if len(params) > 0 && params[0].Param(0) == 2 {
			params[0] = ansi.Param(ansi.Parameter(3, params[0].HasMore()))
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
func safeEmulatorWrite(emu *termvt.Emulator, p []byte) error {
	var oscState emuOSCState
	return safeEmulatorWriteWithOSC(emu, p, &oscState)
}

func safeEmulatorWriteWithOSC(emu *termvt.Emulator, p []byte, oscState *emuOSCState) (err error) {
	if emu == nil || len(p) == 0 {
		return nil
	}
	defer func() {
		if r := recover(); r != nil {
			log.Printf("ptyd: recovered VT emulator panic: %v\n%s", r, debug.Stack())
			err = fmt.Errorf("vt emulator panic: %v", r)
		}
	}()
	clean := emulatorSanitizeOSC(p, oscState)
	_, err = emu.Write(clean)
	return err
}

func fallbackScreen(cols, rows int) Screen {
	return Screen{
		Cols:  cols,
		Rows:  rows,
		Lines: make([]string, max(rows, 1)),
	}
}

func isDimSpaceCell(content string) bool {
	return content == "" || content == " " || content == "\t" || content == " " || strings.TrimSpace(content) == ""
}

func isDimBoxEdgeCell(content string) bool {
	return content == "│" || content == "┃"
}

func isDimLeadingSkipCell(content string) bool {
	return isDimSpaceCell(content) || isDimBoxEdgeCell(content)
}

func dimRowsOf(emu *termvt.Emulator, cols, rows int) []int {
	w := min(cols, emu.Width())
	h := min(rows, emu.Height())
	if w <= 0 || h <= 0 {
		return nil
	}
	var dimRows []int
	for y := 0; y < h; y++ {
		x := 0
		hasLeadingBorder := false
		for x < w {
			c := emulatorCellAt(emu, x, y)
			if c == nil || c.Width <= 0 {
				x++
				continue
			}
			if isDimLeadingSkipCell(c.Content) {
				if isDimBoxEdgeCell(c.Content) {
					hasLeadingBorder = true
				}
				x += c.Width
				continue
			}
			break
		}
		hasPrompt := false
		if x < w {
			if c := emulatorCellAt(emu, x, y); c != nil && (c.Content == "❯" || c.Content == "›") {
				hasPrompt = true
				x += max(c.Width, 1)
				for x < w {
					sc := emulatorCellAt(emu, x, y)
					if sc == nil || sc.Width <= 0 {
						x++
						continue
					}
					if isDimSpaceCell(sc.Content) {
						x += sc.Width
						continue
					}
					break
				}
			}
		}
		endX := w
		if hasLeadingBorder {
			for endX > x {
				c := emulatorCellAt(emu, endX-1, y)
				if c == nil || c.Width <= 0 || isDimSpaceCell(c.Content) {
					endX--
					continue
				}
				if isDimBoxEdgeCell(c.Content) {
					endX--
				}
				break
			}
		}
		visible := 0
		allFaint := true
		firstCellReverse := false
		remainingAllFaint := true
		for ; x < endX; x++ {
			c := emulatorCellAt(emu, x, y)
			if c == nil || c.Width <= 0 || isDimSpaceCell(c.Content) {
				continue
			}
			visible++
			faint := c.Style.Attrs&uv.AttrFaint != 0
			if !faint {
				allFaint = false
			}
			if visible == 1 {
				firstCellReverse = c.Style.Attrs&uv.AttrReverse != 0
			} else if !faint {
				remainingAllFaint = false
			}
			if !allFaint && !(hasPrompt && firstCellReverse && remainingAllFaint) {
				break
			}
		}
		if visible > 0 && (allFaint || (hasPrompt && visible >= 2 && firstCellReverse && remainingAllFaint)) {
			dimRows = append(dimRows, y)
		}
	}
	return dimRows
}

func snapshotEmulator(emu *termvt.Emulator, cols, rows int) Screen {
	sc, _ := snapshotEmulatorChecked(emu, cols, rows)
	return sc
}

func snapshotEmulatorChecked(emu *termvt.Emulator, cols, rows int) (sc Screen, err error) {
	if emu == nil {
		return fallbackScreen(cols, rows), errScreenEmulatorUnavailable
	}
	defer func() {
		if r := recover(); r != nil {
			log.Printf("ptyd: recovered VT emulator panic in snapshot: %v\n%s", r, debug.Stack())
			sc = fallbackScreen(cols, rows)
			err = fmt.Errorf("vt emulator snapshot panic: %v", r)
		}
	}()
	pos := emulatorCursorPosition(emu)
	return Screen{
		Cols:         cols,
		Rows:         rows,
		Lines:        strings.Split(emulatorString(emu), "\n"),
		CursorX:      pos.X,
		CursorY:      pos.Y,
		CursorHidden: emulatorCursorHidden(emu),
		DimRows:      dimRowsOf(emu, cols, rows),
	}, nil
}

func cloneScreen(sc Screen) Screen {
	sc.Lines = slices.Clone(sc.Lines)
	sc.DimRows = slices.Clone(sc.DimRows)
	return sc
}

// fastForwardScrollingTail performs a strict-allowlist single-pass scan over
// data to find a byte offset >= minCut where a fresh emulator produces the
// exact same visible screen, cursor position, cursor visibility, and dim rows
// as replaying from offset 0.
//
// It returns (cut, resetModes):
//   - cut == 0: no safe skip found; caller must replay from offset 0.
//   - cut > 0: caller may replay data[cut:] directly; if resetModes is true,
//     a clean RIS (\x1bc) occurred at or before cut so initModes must NOT be
//     re-applied before data[cut:].
func fastForwardScrollingTail(data []byte, initModes modeSet, rows, minCut int) (cut int, resetModes bool) {
	n := len(data)
	if n == 0 {
		return 0, false
	}
	if rows < 1 {
		rows = 1
	}
	if minCut < 0 {
		minCut = 0
	}
	if minCut >= n {
		return 0, false
	}

	dirty := initModes&altModes != 0 || initModes&modeBit(7) == 0
	var dimAttrs uint8
	// After any resize (minCut > 0) or vertical/erase/scroll op, the cursor may
	// sit above pre-existing non-blank rows (or be clamped onto an occupied row),
	// so rows \r\n boundaries only guarantee 1 scroll; 2*rows-1 consecutive
	// clean \r\n boundaries are required to scroll all pre-existing rows off.
	needScrollClear := minCut > 0
	sawRIS := false
	lastRIS := -1

	var ringBuf [128]int
	var ring []int
	if rows <= len(ringBuf) {
		ring = ringBuf[:rows]
	} else {
		ring = make([]int, rows)
	}
	ringCount := 0

	finish := func() (int, bool) {
		need := rows
		if needScrollClear {
			need = 2*rows - 1
		}
		if !dirty && ringCount >= need {
			rnCut := ring[ringCount%rows]
			if rnCut > minCut && rnCut > lastRIS && rnCut > 0 {
				return rnCut, sawRIS
			}
		}
		if lastRIS >= minCut && lastRIS > 0 {
			return lastRIS, true
		}
		return 0, false
	}
	bail := func() (int, bool) {
		// On invalid UTF-8 / raw C1 / malformed embedded controls we cannot
		// safely track parser resynchronization past this point; still honor
		// any clean RIS verified strictly before the anomaly.
		if lastRIS >= minCut && lastRIS > 0 {
			return lastRIS, true
		}
		return 0, false
	}

	for i := 0; i < n; {
		b := data[i]
		// Printable ASCII fast path.
		if b >= 0x20 && b <= 0x7e {
			i++
			continue
		}
		if b == '\r' {
			if i+1 < n && data[i+1] == '\n' {
				i += 2
				if !dirty && dimAttrs == 0 && i > minCut {
					ring[ringCount%rows] = i
					ringCount++
				}
				continue
			}
			i++
			continue
		}
		if b == '\n' {
			// Bare LF moves down one line without resetting X; never moves up.
			i++
			continue
		}
		if b == '\t' || b == '\b' || b == 0x07 || b == 0x00 || b == 0x7f {
			i++
			continue
		}
		if b == 0x0b || b == 0x0c {
			// VT/FF act as vertical movement.
			ringCount = 0
			needScrollClear = true
			i++
			continue
		}
		if b >= 0x80 {
			r, sz := utf8.DecodeRune(data[i:])
			if (r == utf8.RuneError && sz == 1) || r <= 0x9f {
				return bail()
			}
			i += sz
			continue
		}
		if b != 0x1b {
			// Any other C0 control (e.g. SO 0x0e, SI 0x0f, CAN, SUB).
			dirty = true
			ringCount = 0
			i++
			continue
		}

		// ESC sequence.
		if i+1 >= n {
			dirty = true
			ringCount = 0
			break
		}
		next := data[i+1]
		switch next {
		case 'c':
			// RIS: full terminal reset clears all persistent state and scrollback.
			i += 2
			dirty = false
			dimAttrs = 0
			sawRIS = true
			lastRIS = i
			ringCount = 0
			if i >= minCut {
				needScrollClear = false
			}
		case '[':
			// CSI sequence.
			j := i + 2
			var priv byte
			if j < n && data[j] >= '<' && data[j] <= '?' {
				priv = data[j]
				j++
			}
			malformed := false
			for j < n && data[j] >= 0x30 && data[j] <= 0x3f {
				if data[j] >= '<' {
					malformed = true
				}
				j++
			}
			hasInter := false
			for j < n && data[j] >= 0x20 && data[j] <= 0x2f {
				hasInter = true
				j++
			}
			if j >= n {
				dirty = true
				ringCount = 0
				i = n
				continue
			}
			final := data[j]
			if final < 0x40 || final > 0x7e {
				if final == 0x1b {
					dirty = true
					ringCount = 0
					i = j
					continue
				}
				return bail()
			}
			paramStart := i + 2
			i = j + 1
			if malformed {
				dirty = true
				ringCount = 0
				continue
			}
			if priv == 0 && !hasInter {
				switch final {
				case 'm':
					// SGR: track AttrFaint and AttrReverse so every recorded cut starts clean.
					dimAttrs = sgrUpdateDimAttrs(data[paramStart:j], dimAttrs)
				case 'C', 'D', 'G', '`', 'a', 'K', 'X', '@', 'P', 'I', 'Z', 'c', 'n':
					// Horizontal/query-only: no persistent state, no vertical move.
				case 'A', 'B', 'E', 'F', 'H', 'f', 'd', 'e', 'J', 'L', 'M', 'S', 'T':
					// Vertical / erase / scroll op: no persistent state, resets \r\n ring.
					ringCount = 0
					needScrollClear = true
				default:
					// DECSTBM ('r'), DECSLRM/SCOSC ('s'), SCORC ('u'), ANSI SM/RM
					// ('h'/'l', incl. LNM), TBC ('g'), REP ('b'), or unknown.
					dirty = true
					ringCount = 0
				}
			} else if !hasInter && ((priv == '>' && final == 'c') || (priv == '?' && final == 'n')) {
				// DA2 / DECXCPR query-only.
			} else {
				// All DEC private modes (?h/?l: ?25l, ?1049h, ?6h, ?7l, ?69h, ?1048h,
				// etc.), tabstop resets (?5W), DECSCUSR, DECRQM, etc.
				dirty = true
				ringCount = 0
			}
		case ']':
			// OSC sequence terminated by BEL (0x07) or ST (\x1b\\).
			j := i + 2
			closed := false
			for j < n {
				c := data[j]
				if c == 0x07 {
					i = j + 1
					closed = true
					break
				}
				if c == 0x1b {
					if j+1 < n && data[j+1] == '\\' {
						i = j + 2
						closed = true
						break
					}
					dirty = true
					ringCount = 0
					i = j
					closed = true
					break
				}
				if c == 0x18 || c == 0x1a {
					dirty = true
					ringCount = 0
					i = j + 1
					closed = true
					break
				}
				if c >= 0x80 {
					r, sz := utf8.DecodeRune(data[j:])
					if (r == utf8.RuneError && sz == 1) || r <= 0x9f {
						return bail()
					}
					j += sz
					continue
				}
				j++
			}
			if !closed {
				dirty = true
				ringCount = 0
				i = n
			}
		case 'D', 'M', 'E':
			// IND / RI / NEL: vertical movement without persistent state.
			ringCount = 0
			needScrollClear = true
			i += 2
		case 'P', 'X', '^', '_':
			// DCS / SOS / PM / APC string: mark dirty and advance to ST (\x1b\\).
			dirty = true
			ringCount = 0
			j := i + 2
			closed := false
			for j < n {
				c := data[j]
				if c == 0x1b {
					if j+1 < n && data[j+1] == '\\' {
						i = j + 2
						closed = true
						break
					}
					i = j
					closed = true
					break
				}
				if c == 0x18 || c == 0x1a {
					i = j + 1
					closed = true
					break
				}
				if c >= 0x80 {
					r, sz := utf8.DecodeRune(data[j:])
					if (r == utf8.RuneError && sz == 1) || r <= 0x9f {
						return bail()
					}
					j += sz
					continue
				}
				j++
			}
			if !closed {
				i = n
			}
		default:
			// Charsets (\x1b(0, \x1b)0, \x1bn, \x1bo, ...), HTS (\x1bH),
			// DECSC/DECRC (\x1b7/\x1b8), keypad modes, or unknown ESC.
			dirty = true
			ringCount = 0
			j := i + 1
			for j < n && data[j] >= 0x20 && data[j] <= 0x2f {
				j++
			}
			if j < n && data[j] >= 0x30 && data[j] <= 0x7e {
				i = j + 1
			} else if j < n && data[j] == 0x1b {
				i = j
			} else {
				return bail()
			}
		}
	}

	return finish()
}

const dimTrackedAttrs = uv.AttrFaint | uv.AttrReverse

// sgrUpdateFaint returns the updated uv.AttrFaint state after applying an SGR
// CSI sequence with raw parameter bytes (everything between "\x1b[" and "m")
// to a pen whose current faint state is faint.
func sgrUpdateFaint(raw []byte, faint bool) bool {
	var attrs uint8
	if faint {
		attrs = uv.AttrFaint
	}
	return sgrUpdateDimAttrs(raw, attrs)&uv.AttrFaint != 0
}

// sgrUpdateDimAttrs returns the updated dimTrackedAttrs (uv.AttrFaint |
// uv.AttrReverse) after applying an SGR CSI sequence with raw parameter bytes
// (everything between "\x1b[" and "m").
//
// The empty and single-parameter fast paths allocate nothing. Multi-parameter
// sequences mirror ansi.Parser (MaxParamsSize == 32) into a stack-allocated
// [32]ansi.Param and delegate to uv.ReadStyle so subparameters (4:0, 4:2,
// 38:2::r:g:b), extended colors (38;5;n, 38;2;r;g;b), trailing separators, and
// >32-parameter truncation match vt.Emulator identically.
func sgrUpdateDimAttrs(raw []byte, attrs uint8) uint8 {
	if len(raw) == 0 {
		return 0
	}
	val := 0
	for _, b := range raw {
		if b < '0' || b > '9' {
			return sgrUpdateDimAttrsMulti(raw, attrs)
		}
		if val == ansiparser.MissingParam {
			val = 0
		}
		val = val*10 + int(b-'0')
	}
	p := val & ansiparser.ParamMask
	switch p {
	case 0, ansiparser.MissingParam:
		return 0
	case 2:
		return attrs | uv.AttrFaint
	case 7:
		return attrs | uv.AttrReverse
	case 22:
		return attrs &^ uv.AttrFaint
	case 27:
		return attrs &^ uv.AttrReverse
	default:
		return attrs
	}
}

func sgrUpdateDimAttrsMulti(raw []byte, attrs uint8) uint8 {
	var params [ansiparser.MaxParamsSize]ansi.Param
	params[0] = ansiparser.MissingParam
	n := 0
	for _, b := range raw {
		if n >= len(params) {
			break
		}
		if b >= '0' && b <= '9' {
			if params[n] == ansiparser.MissingParam {
				params[n] = 0
			}
			params[n] = params[n]*10 + ansi.Param(b-'0')
		}
		if b == ':' {
			params[n] |= ansiparser.HasMoreFlag
		}
		if b == ';' || b == ':' {
			n++
			if n < len(params) {
				params[n] = ansiparser.MissingParam
			}
		}
	}
	if n > 0 && n < len(params)-1 || n == 0 && params[0] != ansiparser.MissingParam {
		n++
	}

	var pen uv.Style
	pen.Attrs = attrs & dimTrackedAttrs
	uv.ReadStyle(params[:n], &pen)
	return pen.Attrs & dimTrackedAttrs
}

// releaseScreenEmulator drops the live VT emulator (e.g. after readLoop exits)
// while keeping the last rendered snapshot for exact cache hits.
func (t *terminal) releaseScreenEmulator() {
	st := &t.screenState
	st.mu.Lock()
	slot := st.detachEmuLocked()
	screenCacheRemove(st)
	st.mu.Unlock()
	releaseScreenEmulatorSlot(slot)
}

// resetScreen drops both the VT emulator and cached snapshot when closing.
func (t *terminal) resetScreen() {
	st := &t.screenState
	st.mu.Lock()
	slot := st.detachEmuLocked()
	st.valid = false
	st.end = 0
	st.cols = 0
	st.rows = 0
	st.screen = Screen{}
	screenCacheRemove(st)
	st.mu.Unlock()
	releaseScreenEmulatorSlot(slot)
}

func (t *terminal) screen() (result Screen) {
	st := &t.screenState
	var victims []*terminalScreen
	var releaseSlot *screenEmuSlot
	var scratchBuf *[]byte
	var cols, rows int
	var keys KeyboardState
	st.mu.Lock()
	stLocked := true
	tLocked := false
	unlockT := func() {
		if tLocked {
			t.mu.Unlock()
			tLocked = false
		}
	}
	defer func() {
		if r := recover(); r != nil {
			log.Printf("ptyd: recovered VT emulator panic in terminal screen: %v\n%s", r, debug.Stack())
			if stLocked {
				st.discardEmuLocked()
				screenCacheRemove(st)
				if st.valid && (cols == 0 && rows == 0 || st.cols == cols && st.rows == rows) {
					result = cloneScreen(st.screen)
				} else {
					result = fallbackScreen(cols, rows)
				}
			} else {
				result = fallbackScreen(cols, rows)
			}
			result.Keyboard = keys
		}
		unlockT()
		if stLocked {
			st.mu.Unlock()
		}
		putScreenScratchBuf(scratchBuf)
		releaseScreenEmulatorSlot(releaseSlot)
		evictScreenEmulators(victims)
	}()

	t.mu.Lock()
	tLocked = true
	// Input can change without an echo. Never cache it with the pixels.
	keys = t.keyboardLocked()
	defer func() { result.Keyboard = keys }()
	start := t.replay.Start()
	end := t.replay.End()
	cols, rows = t.meta.Cols, t.meta.Rows
	done := !t.meta.Alive && t.outputDone

	if st.valid && st.end == end && st.cols == cols && st.rows == rows {
		unlockT()
		if done {
			releaseSlot = st.detachEmuLocked()
			screenCacheRemove(st)
		} else if st.emu != nil {
			var kept bool
			kept, victims = screenCacheTouchIfFresh(st, st.lastFed)
			if !kept {
				releaseSlot = st.detachEmuLocked()
			}
		}
		out := cloneScreen(st.screen)
		st.mu.Unlock()
		stLocked = false
		return out
	}

	hasResizeSince := t.vt != nil && len(t.vt.sizes) > 0 && t.vt.sizes[len(t.vt.sizes)-1].Offset > st.end
	incremental := false
	if st.emu != nil && st.cols == cols && st.rows == rows && st.end >= start && st.end < end && !hasResizeSince {
		alt, altErr := emulatorIsAltScreenChecked(st.emu)
		if altErr != nil {
			st.discardEmuLocked()
			screenCacheRemove(st)
			unlockT()
			if st.valid && st.cols == cols && st.rows == rows {
				out := cloneScreen(st.screen)
				st.mu.Unlock()
				stLocked = false
				return out
			}
			st.mu.Unlock()
			stLocked = false
			return fallbackScreen(cols, rows)
		}
		incremental = !alt || st.fedBytes < effectiveAltScreenIncrementalBytes()
	}
	if incremental {
		readStart, readLen := st.end, int(end-st.end)
		t.replay.RLock()
		unlockT()
		var delta []byte
		if readLen >= screenScratchIncrementalMin {
			scratchBuf, delta = readReplayScratchLocked(t.replay, readStart, readLen)
		} else {
			delta = t.replay.readAtLocked(readStart, readLen)
		}
		t.replay.RUnlock()
		if err := writeSlotOrEmu(st.emuSlot, st.emu, delta); err != nil {
			st.discardEmuLocked()
			screenCacheRemove(st)
			if st.valid && st.cols == cols && st.rows == rows {
				return cloneScreen(st.screen)
			}
			return fallbackScreen(cols, rows)
		}
		st.fedBytes += int64(len(delta))
	} else if t.vt != nil && t.vt.pos == end {
		cp := t.vt.ReplayPoint(start)
		if cp.off >= end && !t.vt.Safe() {
			// The retained window lies entirely inside an open escape
			// sequence or character: feeding it from start would render the
			// payload as text. Keep the previous snapshot (or a blank screen)
			// and drop the emulator so the next safe rebuild starts clean.
			releaseSlot = st.detachEmuLocked()
			screenCacheRemove(st)
			unlockT()
			if st.valid && st.cols == cols && st.rows == rows {
				out := cloneScreen(st.screen)
				st.mu.Unlock()
				stLocked = false
				return out
			}
			return fallbackScreen(cols, rows)
		}
		if cp.off >= end && end > start && t.vt.Safe() {
			// No checkpoint at or before end survived, but the stream is
			// between sequences: [lastSeqEnd, pos] is ground-only, so the
			// retained bytes from there are a safe replay boundary.
			if off := max(start, t.vt.lastSeqEnd); off < end {
				cp = checkpoint{off, t.vt.modesAt(off)}
			}
		}
		prefix := cp.modes.Restore()
		g0, sizes := t.vt.GeometryFrom(cp.off)
		t.replay.RLock()
		unlockT()
		var data []byte
		if end > cp.off {
			scratchBuf, data = readReplayScratchLocked(t.replay, cp.off, int(end-cp.off))
		}
		t.replay.RUnlock()

		initCols, initRows := g0.Cols, g0.Rows
		if initCols <= 0 || initRows <= 0 {
			initCols, initRows = cols, rows
		}
		finalCols, finalRows := max(initCols, 1), max(initRows, 1)
		minCut := 0
		for _, sz := range sizes {
			if sz.Offset > cp.off {
				off := int(min(sz.Offset-cp.off, int64(len(data))))
				if off > minCut {
					minCut = off
				}
			}
			if sz.Cols > 0 && sz.Rows > 0 {
				finalCols, finalRows = max(sz.Cols, 1), max(sz.Rows, 1)
			}
		}
		ffRows := max(finalRows, max(rows, 1))
		if cut, resetModes := fastForwardScrollingTail(data, cp.modes, ffRows, minCut); cut > 0 {
			data = data[cut:]
			sizes = nil
			initCols, initRows = finalCols, finalRows
			if resetModes {
				prefix = nil
			}
		}

		curCols, curRows := max(initCols, 1), max(initRows, 1)
		// Acquire replacement before releasing old st.emuSlot so st.emu != oldEmu.
		slot := acquireScreenEmulator(curCols, curRows)
		var emu *termvt.Emulator
		var writeErr error
		if slot == nil || slot.emu == nil {
			writeErr = errScreenEmulatorUnavailable
		} else {
			emu = slot.emu
			if len(prefix) > 0 {
				writeErr = slot.write(prefix)
			}
		}
		dataEnd := cp.off + int64(len(data))
		curOff := cp.off
		for _, sz := range sizes {
			if writeErr != nil {
				break
			}
			segEnd := min(sz.Offset, dataEnd)
			if segEnd > curOff {
				writeErr = slot.write(data[curOff-cp.off : segEnd-cp.off])
				curOff = segEnd
			}
			if writeErr == nil && sz.Cols > 0 && sz.Rows > 0 {
				nc, nr := max(sz.Cols, 1), max(sz.Rows, 1)
				if nc != curCols || nr != curRows {
					if err := slot.resize(nc, nr); err != nil {
						writeErr = err
						break
					}
					curCols, curRows = nc, nr
				}
			}
		}
		if writeErr == nil && curOff < dataEnd {
			writeErr = slot.write(data[curOff-cp.off:])
		}
		if writeErr == nil {
			targetCols, targetRows := max(cols, 1), max(rows, 1)
			if curCols != targetCols || curRows != targetRows {
				if err := slot.resize(targetCols, targetRows); err != nil {
					writeErr = err
				}
			}
		}
		if writeErr != nil {
			releaseSlot = st.detachEmuLocked()
			screenCacheRemove(st)
			if st.valid && st.cols == cols && st.rows == rows {
				return cloneScreen(st.screen)
			}
			return fallbackScreen(cols, rows)
		}
		releaseSlot = st.emuSlot
		st.emuSlot = slot
		st.emu = emu
		st.fedBytes = int64(len(prefix) + len(data))
	} else {
		t.replay.RLock()
		unlockT()
		var full []byte
		scratchBuf, full = readReplayScratchLocked(t.replay, t.replay.startLocked(), t.replay.bufferedLenLocked())
		t.replay.RUnlock()
		full = full[leadingUTF8Continuations(full):]
		if cut, _ := fastForwardScrollingTail(full, defaultModes, max(rows, 1), 0); cut > 0 {
			full = full[cut:]
		}
		// Acquire replacement before releasing old st.emuSlot so st.emu != oldEmu.
		slot := acquireScreenEmulator(cols, rows)
		var writeErr error
		if slot == nil || slot.emu == nil {
			writeErr = errScreenEmulatorUnavailable
		} else {
			writeErr = slot.write(full)
		}
		if writeErr != nil {
			releaseSlot = st.detachEmuLocked()
			screenCacheRemove(st)
			if st.valid && st.cols == cols && st.rows == rows {
				return cloneScreen(st.screen)
			}
			return fallbackScreen(cols, rows)
		}
		releaseSlot = st.emuSlot
		st.emuSlot = slot
		st.emu = slot.emu
		st.fedBytes = int64(len(full))
	}

	sc, snapErr := snapshotEmulatorChecked(st.emu, cols, rows)
	if snapErr != nil {
		st.discardEmuLocked()
		screenCacheRemove(st)
		unlockT()
		if st.valid && st.cols == cols && st.rows == rows {
			out := cloneScreen(st.screen)
			st.mu.Unlock()
			stLocked = false
			return out
		}
		st.mu.Unlock()
		stLocked = false
		return fallbackScreen(cols, rows)
	}
	st.valid = true
	st.end = end
	st.cols = cols
	st.rows = rows
	st.screen = sc
	if done {
		doneSlot := st.detachEmuLocked()
		screenCacheRemove(st)
		out := cloneScreen(sc)
		st.mu.Unlock()
		stLocked = false
		releaseScreenEmulatorSlot(doneSlot)
		return out
	}
	st.lastFed, victims = screenCacheRecordFed(st)
	out := cloneScreen(sc)
	st.mu.Unlock()
	stLocked = false
	return out
}

func emulatorIsAltScreenChecked(emu *termvt.Emulator) (alt bool, err error) {
	if emu == nil {
		return false, errScreenEmulatorUnavailable
	}
	defer func() {
		if r := recover(); r != nil {
			log.Printf("ptyd: recovered VT emulator panic in IsAltScreen: %v\n%s", r, debug.Stack())
			err = fmt.Errorf("vt emulator alt-screen panic: %v", r)
		}
	}()
	return emulatorIsAltScreen(emu), nil
}

// RenderScreen replays terminal output into a cols×rows emulator and returns
// what it shows at the end.
func RenderScreen(out []byte, cols, rows int) (sc Screen) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("ptyd: recovered VT emulator panic in RenderScreen: %v\n%s", r, debug.Stack())
			sc = fallbackScreen(cols, rows)
		}
	}()
	if cut, _ := fastForwardScrollingTail(out, defaultModes, max(rows, 1), 0); cut > 0 {
		out = out[cut:]
	}
	slot := acquireScreenEmulator(cols, rows)
	if slot == nil || slot.emu == nil {
		return fallbackScreen(cols, rows)
	}
	if err := slot.write(out); err != nil {
		return fallbackScreen(cols, rows)
	}
	got, err := snapshotEmulatorChecked(slot.emu, cols, rows)
	if err != nil {
		return fallbackScreen(cols, rows)
	}
	releaseScreenEmulatorSlot(slot)
	return got
}
