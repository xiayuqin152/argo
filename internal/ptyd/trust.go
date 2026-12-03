package ptyd

import (
	"encoding/json"
	"errors"
	"log"
	"os"
	"path/filepath"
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
	done    atomic.Bool // fast-path once finished or closed: avoids acquiring mu in readLoop
	mu      sync.Mutex
	emu     *termvt.Emulator
	term    *terminal
	path    string
	run     string
	cols    int
	rows    int
	phase   trustPhase
	reason  string
	feedEnd int64 // outputEnd of the last chunk actually fed into emu
	seenAt  time.Time
	closed  bool
	timer   *time.Timer // startup/focus/composer lifecycle
	refusal *time.Timer // native TrustDialog refusal window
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
	if home, err := os.UserHomeDir(); err == nil && clean == filepath.Clean(home) {
		return nil, errors.New("startup trust refuses home")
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
	// Close InputPipe immediately and cap scrollback (via newScreenEmulator)
	// so no drain goroutine is spawned and no unbounded scrollback accumulates.
	emu := newScreenEmulator(cols, rows)
	tr := &trustObserver{emu: emu, path: clean, run: spec.Run, cols: cols, rows: rows, feedEnd: -1}
	tr.timer = time.AfterFunc(trustStartupWindow, tr.timeout)
	return tr, nil
}

func (t *trustObserver) timeout() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return
	}
	switch t.phase {
	case trustWaitFocus:
		t.finishLocked(trustRejected, "native focus did not move after Down")
	case trustWaitComposer:
		t.finishLocked(trustRejected, "composer did not appear after Enter")
	default:
		t.finishLocked(trustRejected, "native trust startup timed out")
	}
	log.Printf("ptyd: native trust not confirmed: %s", t.reason)
}

func (t *trustObserver) armLocked(d time.Duration) {
	if t.timer != nil {
		t.timer.Stop()
	}
	t.timer = time.AfterFunc(d, t.timeout)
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
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed || t.term == nil || t.phase != trustWaitScreen || t.seenAt.IsZero() || t.feedEnd < 0 {
		return
	}
	if left := claudeTrustRefusalMs - time.Since(t.seenAt); left > 0 {
		t.armRefusalLocked(left)
		return
	}
	t.evaluateLocked()
}

// resizeLocked is called while holding trust.mu and t.mu. A same-size resize
// is idempotent. Before any key, a real geometry change invalidates the
// current screen/feed boundary and waits for a real output chunk; after a key
// it aborts the confirmation.
func (t *trustObserver) resizeLocked(cols, rows int) {
	if t.closed || t.emu == nil || (t.cols == cols && t.rows == rows) {
		return
	}
	if t.phase == trustWaitScreen {
		t.cols, t.rows = cols, rows
		t.emu.Resize(max(cols, 1), max(rows, 1))
		t.feedEnd = -1
		return
	}
	t.finishLocked(trustRejected, "terminal geometry changed after confirmation started")
	log.Printf("ptyd: native trust not confirmed: %s", t.reason)
}

func (t *trustObserver) stopTimersLocked() {
	if t.timer != nil {
		t.timer.Stop()
	}
	if t.refusal != nil {
		t.refusal.Stop()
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
	defer t.mu.Unlock()
	if t.closed {
		return
	}
	t.closed = true
	t.done.Store(true)
	t.stopTimersLocked()
	t.emu = nil
	t.term = nil
}

func (t *trustObserver) finishLocked(phase trustPhase, reason string) {
	t.phase, t.reason, t.closed = phase, reason, true
	t.done.Store(true)
	t.stopTimersLocked()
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
	defer t.mu.Unlock()
	if t.closed || t.emu == nil {
		return
	}
	if err := safeEmulatorWrite(t.emu, chunk); err != nil {
		t.finishLocked(trustRejected, "vt write failed")
		log.Printf("ptyd: native trust observer stopped: %v", err)
		return
	}
	t.feedEnd = outputEnd
	t.evaluateLocked()
}

func (t *trustObserver) evaluateLocked() {
	if t.feedEnd < 0 || t.term == nil || t.emu == nil {
		return
	}
	match := claudeTrustMatchText(t.emu.String(), t.path)
	switch t.phase {
	case trustWaitScreen:
		switch match.action {
		case trustActionComposer:
			t.finishLocked(trustAccepted, "")
		case trustActionDown:
			if t.seenAt.IsZero() {
				t.seenAt = time.Now()
				t.armRefusalLocked(claudeTrustRefusalMs)
				return
			}
			if left := claudeTrustRefusalMs - time.Since(t.seenAt); left > 0 {
				t.armRefusalLocked(left)
				return
			}
			if err := t.term.startupInput(1, []byte("\x1b[B"), t.path, t.run, t.feedEnd, t.cols, t.rows); err != nil {
				t.finishLocked(trustRejected, err.Error())
				log.Printf("ptyd: native trust Down not sent: %v", err)
				return
			}
			t.phase = trustWaitFocus
			t.armLocked(trustFocusWait)
			log.Printf("ptyd: native trust Down sent after native refusal window")
		case trustActionEnter:
			t.finishLocked(trustRejected, "cancel-first focus was not the first screen")
			log.Printf("ptyd: native trust not confirmed: %s", t.reason)
		case trustActionReject:
			t.finishLocked(trustRejected, match.reason)
			log.Printf("ptyd: native trust not confirmed: %s", t.reason)
		}
	case trustWaitFocus:
		switch match.action {
		case trustActionComposer:
			t.finishLocked(trustAccepted, "composer appeared after Down")
		case trustActionEnter:
			if err := t.term.startupInput(2, []byte("\r"), t.path, t.run, t.feedEnd, t.cols, t.rows); err != nil {
				t.finishLocked(trustRejected, err.Error())
				log.Printf("ptyd: native trust Enter not sent: %v", err)
				return
			}
			t.phase = trustWaitComposer
			t.armLocked(trustAcceptWait)
			log.Printf("ptyd: native trust Enter sent after focus moved")
		case trustActionDown:
			// The renderer may still show the old focus for a moment.
		case trustActionReject:
			t.finishLocked(trustRejected, match.reason)
			log.Printf("ptyd: native trust not confirmed: %s", t.reason)
		}
	case trustWaitComposer:
		switch match.action {
		case trustActionComposer:
			t.finishLocked(trustAccepted, "")
			log.Printf("ptyd: native Claude directory trust confirmed for %s", t.path)
		case trustActionReject:
			t.finishLocked(trustRejected, match.reason)
			log.Printf("ptyd: native trust not confirmed: %s", t.reason)
		}
	}
}
