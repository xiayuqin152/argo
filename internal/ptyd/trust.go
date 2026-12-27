package ptyd

import (
	"encoding/json"
	"errors"
	"log"
	"os"
	"path/filepath"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	termvt "github.com/charmbracelet/x/vt"
)

const (
	trustStartupWindow   = 30 * time.Second
	trustFocusWait       = 3 * time.Second
	trustAcceptWait      = 5 * time.Second
	claudeTrustRefusalMs = 150 * time.Millisecond
)

type trustPhase int

const (
	trustWaitScreen trustPhase = iota
	trustWaitFocus
	trustWaitComposer
	trustAccepted
	trustRejected
)

type trustObserver struct {
	done     atomic.Bool // fast-path once finished or closed: avoids acquiring mu in readLoop
	mu       sync.Mutex
	slot     *screenEmuSlot
	emu      *termvt.Emulator
	term     *terminal
	path     string
	run      string
	cols     int
	rows     int
	phase    trustPhase
	reason   string
	feedEnd  int64 // outputEnd of the last chunk actually fed into emu
	seenAt   time.Time
	closed   bool
	timer    *time.Timer // startup/focus/composer lifecycle
	timerGen uint64      // generation of the active lifecycle timer
	refusal  *time.Timer // native TrustDialog refusal window
}

func newTrustObserver(spec *TrustSpec, argv []string, agent json.RawMessage, cwd string, cols, rows int) (*trustObserver, error) {
	if spec == nil {
		return nil, nil
	}
	if spec.Kind != "claude-trust" {
		return nil, errors.New("unknown startup trust kind")
	}
	if spec.Engine != "claude" || spec.Run == "" || spec.Path == "" {
		return nil, errors.New("startup trust identity is incomplete")
	}
	clean := filepath.Clean(spec.Path)
	if !filepath.IsAbs(clean) || filepath.Clean(cwd) != clean {
		return nil, errors.New("startup trust path is not the terminal cwd")
	}
	if clean == "/" {
		return nil, errors.New("startup trust refuses the filesystem root")
	}
	realClean, err := filepath.EvalSymlinks(clean)
	if err != nil {
		return nil, errors.New("startup trust path cannot be resolved")
	}
	realClean = filepath.Clean(realClean)
	if realClean == "/" {
		return nil, errors.New("startup trust refuses the filesystem root")
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		cleanHome := filepath.Clean(home)
		realHome := ""
		if rh, err := filepath.EvalSymlinks(cleanHome); err == nil {
			realHome = filepath.Clean(rh)
		}
		if clean == cleanHome || realClean == cleanHome || (realHome != "" && (clean == realHome || realClean == realHome)) {
			return nil, errors.New("startup trust refuses home")
		}
	}
	if len(argv) < 3 || argv[1] != "_agent" || argv[2] != spec.Run {
		return nil, errors.New("startup trust is not this _agent launch")
	}
	var meta struct {
		Run    string `json:"run"`
		Engine string `json:"engine"`
	}
	if len(agent) == 0 || json.Unmarshal(agent, &meta) != nil || meta.Run != spec.Run || meta.Engine != "claude" {
		return nil, errors.New("startup trust agent metadata mismatch")
	}
	// Reuse screenEmuPool's VT emulator (which closes InputPipe immediately
	// and caps scrollback) so managed Claude launches avoid allocating a fresh
	// ~4.5 MiB emulator per launch.
	slot := acquireScreenEmulator(cols, rows)
	if slot == nil || slot.emu == nil {
		return nil, errors.New("screen emulator unavailable")
	}
	tr := &trustObserver{slot: slot, emu: slot.emu, path: clean, run: spec.Run, cols: cols, rows: rows, feedEnd: -1}
	tr.mu.Lock()
	tr.armLocked(trustStartupWindow)
	tr.mu.Unlock()
	return tr, nil
}

func (t *trustObserver) timeout() {
	if t == nil {
		return
	}
	t.mu.Lock()
	locked := true
	var slot *screenEmuSlot
	defer func() {
		if r := recover(); r != nil {
			log.Printf("ptyd: recovered VT emulator panic in trust timeout: %v\n%s", r, debug.Stack())
			if locked {
				t.abortPanicLocked("vt observer timeout panic")
				t.mu.Unlock()
			}
			slot = nil
		}
		releaseScreenEmulatorSlot(slot)
	}()
	slot = t.timeoutLocked()
	reason := t.reason
	t.mu.Unlock()
	locked = false
	if slot != nil {
		log.Printf("ptyd: native trust not confirmed: %s", reason)
	}
}

func (t *trustObserver) timeoutGen(gen uint64) {
	if t == nil {
		return
	}
	t.mu.Lock()
	locked := true
	var slot *screenEmuSlot
	defer func() {
		if r := recover(); r != nil {
			log.Printf("ptyd: recovered VT emulator panic in trust timer: %v\n%s", r, debug.Stack())
			if locked {
				t.abortPanicLocked("vt observer timer panic")
				t.mu.Unlock()
			}
			slot = nil
		}
		releaseScreenEmulatorSlot(slot)
	}()
	if t.closed || t.timerGen != gen {
		t.mu.Unlock()
		locked = false
		return
	}
	slot = t.timeoutLocked()
	reason := t.reason
	t.mu.Unlock()
	locked = false
	if slot != nil {
		log.Printf("ptyd: native trust not confirmed: %s", reason)
	}
}

// timeoutLocked finishes the observer on lifecycle timeout; caller holds t.mu
// and must release the returned slot outside the lock.
func (t *trustObserver) timeoutLocked() *screenEmuSlot {
	if t.closed {
		return nil
	}
	switch t.phase {
	case trustWaitFocus:
		return t.finishLocked(trustRejected, "native focus did not move after Down")
	case trustWaitComposer:
		return t.finishLocked(trustRejected, "composer did not appear after Enter")
	default:
		return t.finishLocked(trustRejected, "native trust startup timed out")
	}
}

func (t *trustObserver) armLocked(d time.Duration) {
	if t.timer != nil {
		t.timer.Stop()
	}
	t.timerGen++
	gen := t.timerGen
	t.timer = time.AfterFunc(d, func() {
		t.timeoutGen(gen)
	})
}

// native TrustDialog refuses input for 150ms after it opens. The dialog is
// observed after that open, so waiting the source-defined window from the
// first exact screen is safe; the screen is re-evaluated at the end rather
// than freezing the earlier snapshot.
func (t *trustObserver) armRefusalLocked(d time.Duration) {
	if t.refusal != nil {
		t.refusal.Stop()
	}
	if d <= 0 {
		d = time.Millisecond
	}
	t.refusal = time.AfterFunc(d, t.refusalExpired)
}

func (t *trustObserver) refusalExpired() {
	if t == nil {
		return
	}
	t.mu.Lock()
	locked := true
	var slot *screenEmuSlot
	defer func() {
		if r := recover(); r != nil {
			log.Printf("ptyd: recovered VT emulator panic in trust refusal timer: %v\n%s", r, debug.Stack())
			if locked {
				t.abortPanicLocked("vt emulator panic")
				t.mu.Unlock()
			}
			slot = nil
		}
		releaseScreenEmulatorSlot(slot)
	}()
	if t.closed || t.term == nil || t.phase != trustWaitScreen || t.seenAt.IsZero() || t.feedEnd < 0 {
		t.mu.Unlock()
		locked = false
		return
	}
	if left := claudeTrustRefusalMs - time.Since(t.seenAt); left > 0 {
		t.armRefusalLocked(left)
		t.mu.Unlock()
		locked = false
		return
	}
	slot = t.evaluateLocked()
	t.mu.Unlock()
	locked = false
}

// resizeLocked is called while holding trust.mu. A same-size resize is
// idempotent. Before any key, a real geometry change invalidates the current
// screen/feed boundary and waits for a real output chunk; after a key it aborts
// the confirmation and returns any detached slot to release outside trust.mu.
func (t *trustObserver) resizeLocked(cols, rows int) (slot *screenEmuSlot) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("ptyd: recovered VT emulator panic in trust resize: %v\n%s", r, debug.Stack())
			t.abortPanicLocked("vt resize failed")
			slot = nil
		}
	}()
	if t.closed || t.slot == nil || t.emu == nil || (t.cols == cols && t.rows == rows) {
		return nil
	}
	if t.phase == trustWaitScreen {
		if err := t.slot.resize(cols, rows); err != nil {
			log.Printf("ptyd: native trust observer stopped: %v", err)
			t.abortPanicLocked("vt resize failed")
			return nil
		}
		t.cols, t.rows = cols, rows
		t.feedEnd = -1
		return nil
	}
	slot = t.finishLocked(trustRejected, "terminal geometry changed after confirmation started")
	log.Printf("ptyd: native trust not confirmed: %s", t.reason)
	return slot
}

func (t *trustObserver) stopTimersLocked() {
	t.timerGen++
	if t.timer != nil {
		t.timer.Stop()
		t.timer = nil
	}
	if t.refusal != nil {
		t.refusal.Stop()
		t.refusal = nil
	}
}

// active reports a startup trust protocol still in progress; its screen checks
// compare output offsets, so nothing should make the program print meanwhile.
func (t *trustObserver) active() bool {
	if t == nil || t.done.Load() {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return !t.closed
}

func (t *trustObserver) close() {
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return
	}
	t.closed = true
	t.done.Store(true)
	t.stopTimersLocked()
	slot := t.slot
	t.slot = nil
	t.emu = nil
	t.term = nil
	t.mu.Unlock()
	releaseScreenEmulatorSlot(slot)
}

func (t *trustObserver) finishLocked(phase trustPhase, reason string) *screenEmuSlot {
	t.phase, t.reason, t.closed = phase, reason, true
	t.done.Store(true)
	t.stopTimersLocked()
	slot := t.slot
	t.slot = nil
	t.emu = nil
	t.term = nil
	return slot
}

// abortPanicLocked rejects the observer and drops a damaged emulator without
// returning it to the pool. Caller holds t.mu.
func (t *trustObserver) abortPanicLocked(reason string) {
	t.phase, t.reason, t.closed = trustRejected, reason, true
	t.done.Store(true)
	t.stopTimersLocked()
	t.slot = nil
	t.emu = nil
	t.term = nil
}

// observe feeds the terminal output into the approved VT emulator. feedEnd is
// the daemon output boundary that this exact emulator snapshot represents.
func (t *trustObserver) observe(term *terminal, chunk []byte, outputEnd int64) {
	if t == nil || t.done.Load() {
		return
	}
	t.mu.Lock()
	locked := true
	var slot *screenEmuSlot
	defer func() {
		if r := recover(); r != nil {
			log.Printf("ptyd: recovered VT emulator panic in trust observe: %v\n%s", r, debug.Stack())
			if locked {
				t.abortPanicLocked("vt emulator panic")
				t.mu.Unlock()
			}
			slot = nil
		}
		releaseScreenEmulatorSlot(slot)
	}()
	if t.closed || t.emu == nil {
		t.mu.Unlock()
		locked = false
		return
	}
	if err := writeSlotOrEmu(t.slot, t.emu, chunk); err != nil {
		// Discard a failed/panicked emulator instead of returning it to the pool.
		t.slot = nil
		t.finishLocked(trustRejected, "vt write failed")
		t.mu.Unlock()
		locked = false
		log.Printf("ptyd: native trust observer stopped: %v", err)
		return
	}
	t.feedEnd = outputEnd
	slot = t.evaluateLocked()
	t.mu.Unlock()
	locked = false
}

func (t *trustObserver) evaluateLocked() (slot *screenEmuSlot) {
	if t.feedEnd < 0 || t.term == nil || t.emu == nil {
		return nil
	}
	defer func() {
		if r := recover(); r != nil {
			log.Printf("ptyd: recovered VT emulator panic in trust evaluation: %v\n%s", r, debug.Stack())
			t.abortPanicLocked("vt emulator panic")
			slot = nil
		}
	}()
	match := claudeTrustMatchText(emulatorString(t.emu), t.path)
	switch t.phase {
	case trustWaitScreen:
		switch match.action {
		case trustActionComposer:
			return t.finishLocked(trustAccepted, "")
		case trustActionDown:
			if t.seenAt.IsZero() {
				t.seenAt = time.Now()
				t.armRefusalLocked(claudeTrustRefusalMs)
				return nil
			}
			if left := claudeTrustRefusalMs - time.Since(t.seenAt); left > 0 {
				t.armRefusalLocked(left)
				return nil
			}
			if err := t.term.startupInput(1, []byte("\x1b[B"), t.path, t.run, t.feedEnd, t.cols, t.rows); err != nil {
				slot := t.finishLocked(trustRejected, err.Error())
				log.Printf("ptyd: native trust Down not sent: %v", err)
				return slot
			}
			t.phase = trustWaitFocus
			t.armLocked(trustFocusWait)
			log.Printf("ptyd: native trust Down sent after native refusal window")
		case trustActionEnter:
			slot := t.finishLocked(trustRejected, "cancel-first focus was not the first screen")
			log.Printf("ptyd: native trust not confirmed: %s", t.reason)
			return slot
		case trustActionReject:
			slot := t.finishLocked(trustRejected, match.reason)
			log.Printf("ptyd: native trust not confirmed: %s", t.reason)
			return slot
		}
	case trustWaitFocus:
		switch match.action {
		case trustActionComposer:
			return t.finishLocked(trustAccepted, "composer appeared after Down")
		case trustActionEnter:
			if err := t.term.startupInput(2, []byte("\r"), t.path, t.run, t.feedEnd, t.cols, t.rows); err != nil {
				slot := t.finishLocked(trustRejected, err.Error())
				log.Printf("ptyd: native trust Enter not sent: %v", err)
				return slot
			}
			t.phase = trustWaitComposer
			t.armLocked(trustAcceptWait)
			log.Printf("ptyd: native trust Enter sent after focus moved")
		case trustActionDown:
			// The renderer may still show the old focus for a moment.
		case trustActionReject:
			slot := t.finishLocked(trustRejected, match.reason)
			log.Printf("ptyd: native trust not confirmed: %s", t.reason)
			return slot
		}
	case trustWaitComposer:
		switch match.action {
		case trustActionComposer:
			slot := t.finishLocked(trustAccepted, "")
			log.Printf("ptyd: native Claude directory trust confirmed for %s", t.path)
			return slot
		case trustActionReject:
			slot := t.finishLocked(trustRejected, match.reason)
			log.Printf("ptyd: native trust not confirmed: %s", t.reason)
			return slot
		}
	}
	return nil
}
