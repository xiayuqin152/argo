// Package drift compares running loomd components with the build serving
// the API (UD-03). An upgrade replaces serve only. The supervisor, ptyd
// and Agent wrappers keep their original binaries. Board lists them and
// handles requested restarts when they are safe.
package drift

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// Component is one row of 设置 › 关于.
type Component struct {
	Name  string `json:"name"`  // serve, supervise, ptyd, agents
	Label string `json:"label"` // what the user calls it
	PIDs  []int  `json:"pids"`
	// Build is the running binary: its install directory (<version>-<sha8>)
	// or its path.
	Build   string `json:"build"`
	Current bool   `json:"current"` // the same binary as serve
	Deleted bool   `json:"deleted,omitempty"`
	// Restart is "idle" when the board can restart it without loss once it
	// is idle; "" when it cannot (Why says why and how it gets current).
	Restart string `json:"restart,omitempty"`
	Why     string `json:"why,omitempty"`
	// BlockedBy names a dependency component that is not current yet;
	// BlockedReason says why this component cannot restart until it is.
	BlockedBy     string `json:"blockedBy,omitempty"`
	BlockedReason string `json:"blockedReason,omitempty"`
	// Pending: a restart was asked for and waits for Waiting (what is still
	// busy); GaveUp: automatic retries stopped after MaxAttempts failures;
	// Error is the last failed attempt.
	Pending bool   `json:"pending,omitempty"`
	GaveUp  bool   `json:"gaveUp,omitempty"`
	Waiting string `json:"waiting,omitempty"`
	Error   string `json:"error,omitempty"`
}

// Source describes one component to the board.
type Source struct {
	Name, Label string
	// PIDs are the live processes of the component (none: not running).
	PIDs func() []int
	// TransientAbsent reports whether an empty PIDs() result was caused by a
	// transient busy/handoff window while the daemon lock is still held, so
	// pending restarts are not cancelled prematurely.
	TransientAbsent func() bool
	// Why is shown when the component is stale and Restart is nil.
	Why string
	// Restart restarts the component without loss; nil when it cannot.
	Restart *Restarter
}

// Restarter is a lossless restart: Idle says whether nothing would be lost
// now (and what it waits for otherwise); Run performs it.
type Restarter struct {
	Idle func() (bool, string)
	Run  func(context.Context) error
	// Why is shown next to the button: what the restart does.
	Why string
	// ModeFunc optionally overrides Restart ("idle" or "hot") and Why dynamically.
	ModeFunc func() (mode, why string)
	// KeepPendingOnSuccess keeps Pending=true after Run returns nil when the
	// helper replaces serve asynchronously (e.g. supervise _restart-stack).
	KeepPendingOnSuccess bool
	// Requires names another source that must be current before this
	// component may restart. While it is stale Request fails with ErrBlocked
	// and Tick skips this restart. RequiresWhy explains the order.
	Requires    string
	RequiresWhy string
	// Gate, when set, returns a non-empty reason why this restart cannot
	// run now (for example an unverifiable supervisor). Request refuses and
	// Tick skips it; the component row carries BlockedReason.
	Gate func() string
}

// Identity tells processes apart by their executable.
type Identity interface {
	// Same reports whether pid runs this process's own binary.
	Same(pid int) bool
	// Executable is pid's binary path ("" when unknown) and whether that
	// file is gone (replaced or pruned since it started).
	Executable(pid int) (path string, deleted bool)
}

// MaxAttempts bounds the failed attempts of one requested restart.
const MaxAttempts = 3

const dispatchGrace = 15 * time.Second

type pending struct {
	attempts     int
	err          string
	dispatchedAt time.Time
	mode         string
	why          string
}

// Board is the component list and the queue of restarts that wait for idle.
type Board struct {
	sources []Source
	id      Identity
	self    string // this build, as Build shows it

	// Guard, when set, authorizes POST/DELETE component restarts before
	// anything is queued or withdrawn. Returning an error refuses with 403.
	Guard func(context.Context, string) error

	mu         sync.Mutex
	pending    map[string]*pending
	running    bool // a Tick is in progress
	activeName string
	activeMode string
	activeWhy  string
	cached     []Component // List at the end of the last Tick
	handoff    *HandoffReport
	wake       chan struct{}
}

// New returns a board over sources; self is the serving build's label.
func New(id Identity, self string, sources ...Source) *Board {
	return &Board{sources: sources, id: id, self: self, pending: map[string]*pending{}, wake: make(chan struct{}, 1)}
}

// Wake requests an asynchronous Board.Run tick after an HTTP response has been
// flushed so immediate lossless restarts (e.g. ptyd) do not wait 10s.
func (b *Board) Wake() {
	if b == nil || b.wake == nil {
		return
	}
	select {
	case b.wake <- struct{}{}:
	default:
	}
}

func (s Source) restartModeAndWhy() (string, string) {
	if s.Restart == nil {
		return "", s.Why
	}
	if s.Restart.ModeFunc != nil {
		mode, why := s.Restart.ModeFunc()
		if mode == "" {
			mode = "idle"
		}
		if why == "" {
			why = s.Restart.Why
		}
		return mode, why
	}
	return "idle", s.Restart.Why
}

// ErrUnknown: no such component, or it cannot be restarted.
var ErrUnknown = errors.New("没有这个组件，或它不能无损重启")

// ErrCurrent: the component already runs this build.
var ErrCurrent = errors.New("这个组件已经是当前版本")

// ErrBlocked: a component this restart depends on is not current yet.
var ErrBlocked = errors.New("需要先完成依赖组件的重启")

type blockedError struct {
	By     string
	Reason string
}

func (e *blockedError) Error() string { return e.Reason }
func (e *blockedError) Unwrap() error { return ErrBlocked }

// blocked reports whether s cannot restart now because its dependency is
// stale or its Gate refuses. by names the dependency source when known.
func (b *Board) blocked(s Source) (by, reason string, ok bool) {
	r := s.Restart
	if r == nil {
		return "", "", false
	}
	if r.Gate != nil {
		if why := strings.TrimSpace(r.Gate()); why != "" {
			return r.Requires, why, true
		}
	}
	if r.Requires == "" {
		return "", "", false
	}
	dep := b.source(r.Requires)
	if dep == nil {
		return "", "", false
	}
	if b.current(*dep) {
		return "", "", false
	}
	why := strings.TrimSpace(r.RequiresWhy)
	if why == "" {
		label := dep.Label
		if label == "" {
			label = dep.Name
		}
		why = fmt.Sprintf("需要先重启%s并确认已是当前版本，再重启%s", label, s.Label)
	}
	return dep.Name, why, true
}

// List describes every running component, stale ones first.
func (b *Board) List() []Component {
	out := []Component{}
	for _, s := range b.sources {
		pids := s.PIDs()
		if len(pids) == 0 {
			b.mu.Lock()
			p := b.pending[s.Name]
			if p != nil && !p.dispatchedAt.IsZero() && time.Since(p.dispatchedAt) >= dispatchGrace {
				delete(b.pending, s.Name)
				p = nil
			}
			isRunningThis := b.activeName == s.Name
			active := isRunningThis || (p != nil && p.attempts < MaxAttempts)
			var errText, cachedMode, cachedWhy string
			if isRunningThis {
				cachedMode, cachedWhy = b.activeMode, b.activeWhy
			}
			if p != nil {
				errText = p.err
				if cachedMode == "" {
					cachedMode, cachedWhy = p.mode, p.why
				}
			}
			b.mu.Unlock()
			if active && (isRunningThis || (s.TransientAbsent != nil && s.TransientAbsent())) {
				mode, why := cachedMode, cachedWhy
				if mode == "" {
					mode, why = s.restartModeAndWhy()
				}
				out = append(out, Component{
					Name:    s.Name,
					Label:   s.Label,
					Build:   "正在切换",
					Current: false,
					Restart: mode,
					Why:     why,
					Pending: true,
					Error:   errText,
				})
			}
			continue
		}
		c := Component{Name: s.Name, Label: s.Label, PIDs: pids, Current: true}
		var stale []string
		for _, pid := range pids {
			if b.id.Same(pid) {
				continue
			}
			c.Current = false
			path, deleted := b.id.Executable(pid)
			c.Deleted = c.Deleted || deleted
			stale = append(stale, b.label(path, deleted))
		}
		if c.Current {
			c.Build = b.self
			b.mu.Lock()
			if p := b.pending[s.Name]; p != nil && !p.dispatchedAt.IsZero() {
				delete(b.pending, s.Name)
			}
			b.mu.Unlock()
		} else {
			c.Build = strings.Join(uniq(stale), "、")
			c.Restart, c.Why = s.restartModeAndWhy()
			if by, reason, blocked := b.blocked(s); blocked {
				c.BlockedBy, c.BlockedReason = by, reason
			}
		}
		if !c.Current {
			dispatched := false
			b.mu.Lock()
			if p := b.pending[s.Name]; p != nil {
				p.mode, p.why = c.Restart, c.Why
				if !p.dispatchedAt.IsZero() {
					if time.Since(p.dispatchedAt) >= dispatchGrace {
						delete(b.pending, s.Name)
					} else {
						c.Pending = true
						c.Error = p.err
						dispatched = true
					}
				} else if p.attempts >= MaxAttempts {
					c.GaveUp = true
					c.Pending = false
					c.Error = p.err
				} else {
					c.Pending = true
					c.Error = p.err
				}
			}
			b.mu.Unlock()
			if c.Pending && !c.GaveUp && !dispatched && s.Restart != nil {
				if ok, waiting := s.Restart.Idle(); !ok {
					c.Waiting = waiting
				}
			}
		}
		out = append(out, c)
	}
	sort.SliceStable(out, func(i, j int) bool { return !out[i].Current && out[j].Current })
	return out
}

// Cached is List as of the last Tick (nil before the first): what
// /api/health shows without asking any component (BG60-04).
func (b *Board) Cached() []Component {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.cached
}

// Request asks for a restart of name once it is idle. It is refused for a
// component that cannot be restarted, is already current or waits for a
// stale dependency.
func (b *Board) Request(name string) error {
	s := b.source(name)
	if s == nil || s.Restart == nil {
		return ErrUnknown
	}
	if b.current(*s) {
		return ErrCurrent
	}
	if by, reason, blocked := b.blocked(*s); blocked {
		return &blockedError{By: by, Reason: reason}
	}
	mode, why := s.restartModeAndWhy()
	b.mu.Lock()
	p := b.pending[name]
	if p == nil || p.attempts >= MaxAttempts || (!p.dispatchedAt.IsZero() && time.Since(p.dispatchedAt) >= dispatchGrace) {
		b.pending[name] = &pending{mode: mode, why: why} // a new click after giving up or expired dispatch tries again
		// Publish the queued report together with the request. A concurrent
		// Tick or Cancel must never be overwritten by a late notification.
		if name == "ptyd" && mode == "hot" {
			b.handoff = &HandoffReport{Status: HandoffQueued, At: time.Now().UTC()}
		}
	}
	b.mu.Unlock()
	return nil
}

// Cancel withdraws a requested restart until it starts running.
func (b *Board) Cancel(name string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.pending[name] == nil || b.activeName == name {
		return
	}
	delete(b.pending, name)
	if name == "ptyd" && b.handoff != nil && b.handoff.Status == HandoffQueued {
		b.handoff = &HandoffReport{Status: HandoffCanceled, At: time.Now().UTC()}
	}
}

// Tick runs the requested restarts whose component is idle now. A restart
// is re-checked right before it runs; a failed one stays requested (with
// its error) and is retried on later ticks, at most MaxAttempts times.
func (b *Board) Tick(ctx context.Context) {
	b.mu.Lock()
	if b.running {
		b.mu.Unlock()
		return
	}
	names := make([]string, 0, len(b.pending))
	var dispatched []string
	now := time.Now()
	for n, p := range b.pending {
		if !p.dispatchedAt.IsZero() {
			if now.Sub(p.dispatchedAt) >= dispatchGrace {
				delete(b.pending, n)
			} else {
				dispatched = append(dispatched, n)
			}
			continue
		}
		if p.attempts < MaxAttempts {
			names = append(names, n)
		}
	}
	b.running = true
	b.mu.Unlock()
	defer func() {
		list := b.List()
		b.mu.Lock()
		b.running, b.cached = false, list
		b.mu.Unlock()
	}()
	for _, n := range dispatched {
		if s := b.source(n); s != nil && b.current(*s) {
			b.mu.Lock()
			if p := b.pending[n]; p != nil && !p.dispatchedAt.IsZero() {
				delete(b.pending, n)
			}
			b.mu.Unlock()
		}
	}
	sort.Strings(names)
	for _, n := range names {
		s := b.source(n)
		if s == nil || s.Restart == nil {
			continue
		}
		if b.current(*s) {
			b.Cancel(n) // done (or replaced by someone else)
			continue
		}
		if _, _, blocked := b.blocked(*s); blocked {
			continue // wait until the dependency is confirmed current
		}
		if ok, _ := s.Restart.Idle(); !ok {
			continue
		}
		mode, why := s.restartModeAndWhy()
		b.mu.Lock()
		// Re-check under the lock: a Cancel during the checks above must win.
		if p := b.pending[n]; p == nil || p.attempts >= MaxAttempts || !p.dispatchedAt.IsZero() {
			b.mu.Unlock()
			continue
		}
		b.activeName, b.activeMode, b.activeWhy = n, mode, why
		tracking := n == "ptyd" && (mode == "hot" || b.handoff != nil && b.handoff.Status == HandoffQueued)
		if tracking {
			b.handoff = &HandoffReport{Status: HandoffRunning, At: time.Now().UTC()}
		}
		b.mu.Unlock()
		err := s.Restart.Run(ctx)
		b.mu.Lock()
		b.activeName, b.activeMode, b.activeWhy = "", "", ""
		if tracking && b.handoff != nil {
			if b.handoff.Status == HandoffRunning {
				b.handoff = &HandoffReport{Status: HandoffUnknown, At: time.Now().UTC(), Reason: "未收到交接结果"}
			}
			// After dispatch the replacement might already be serving.
			// Do not replay a handoff just because its observation failed.
			if err != nil && (b.handoff.Status == HandoffUnknown || b.handoff.Status == HandoffPartial) {
				delete(b.pending, n)
			}
		}
		if p := b.pending[n]; p != nil {
			if err != nil {
				p.attempts++
				p.err = err.Error()
				if p.attempts >= MaxAttempts {
					p.err = fmt.Sprintf("重启失败 %d 次，已放弃：%v", p.attempts, err)
				}
			} else if s.Restart.KeepPendingOnSuccess {
				p.dispatchedAt = time.Now()
				p.err = ""
			} else {
				delete(b.pending, n)
			}
		}
		b.mu.Unlock()
	}
}

// Run ticks every interval (or on Wake) until ctx ends.
func (b *Board) Run(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	b.Tick(ctx) // the cache /api/health shows
	for {
		select {
		case <-ctx.Done():
			return
		case <-b.wake:
			b.Tick(ctx)
		case <-t.C:
			b.Tick(ctx)
		}
	}
}

func (b *Board) source(name string) *Source {
	for i := range b.sources {
		if b.sources[i].Name == name {
			return &b.sources[i]
		}
	}
	return nil
}

func (b *Board) current(s Source) bool {
	pids := s.PIDs()
	if len(pids) == 0 && s.TransientAbsent != nil && s.TransientAbsent() {
		return false
	}
	for _, pid := range pids {
		if !b.id.Same(pid) {
			return false
		}
	}
	return true
}

// installDir is <version>-<sha8> (internal/install) or previous-<sha8>.
var installDir = regexp.MustCompile(`^[0-9A-Za-z._+-]+-[0-9a-f]{8}$`)

// label names a stale binary: its install directory, else its path. It
// never runs the binary: the pid may belong to another program by now.
func (b *Board) label(path string, deleted bool) string {
	if path == "" {
		return "未知"
	}
	if dir := filepath.Base(filepath.Dir(path)); installDir.MatchString(dir) {
		return dir
	}
	if deleted {
		return path + "（已删除）"
	}
	return path
}

func uniq(in []string) []string {
	seen := map[string]bool{}
	out := in[:0]
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

// SelfLabel is how this process's own build is shown: its install
// directory, else version and commit.
func SelfLabel(version, commit string) string {
	if exe, err := os.Executable(); err == nil {
		if dir := filepath.Base(filepath.Dir(exe)); installDir.MatchString(dir) {
			return dir
		}
	}
	return strings.TrimSpace(version + " " + commit)
}
