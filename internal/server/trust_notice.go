package server

// FT50-03: Argo confirms Claude Code's native 「Do you trust this folder?」
// screen for its own launches (ptyd/trust.go, U092). That stays as it is. What
// is added is a record of it: when the trusted directory brings project-level
// executable configuration (hooks, MCP servers, plugins, command settings),
// the Agent's pane head says once that Argo trusted it and lists what it
// brings.
//
// Measured on Claude Code 2.1.289 (trust_notice report):
//   - The accepted trust is written to the global config file as
//     projects[<key>].hasTrustDialogAccepted, ~0.1 s after Enter. The key is
//     the repository root (the main checkout for a linked worktree), or the
//     nearest ancestor with a .git entry; never necessarily the cwd.
//   - Hooks of <cwd>/.claude/settings{,.local}.json run in the same launch
//     right after the trust; those of the repository root's settings do not
//     when the cwd is a subdirectory, but the trust covers the whole
//     repository, so a later launch at the root runs them without asking.
//   - .mcp.json servers still get Claude's own approval screen after the
//     trust unless settings enable them.
//
// loomd only reads: the project files before the launch (no files, nothing
// else happens) and the global config file's trust entries before and after.
// ptyd reports nothing back, so "Argo confirmed it" is derived: a trust key
// of this cwd appeared during the launch's trust window while the terminal
// had no user input before that write (ptyd refuses to confirm after any
// user key, server.go startupInput).

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
	"loom/internal/redact"
)

const (
	trustNoticeFile = "trust-notice.json"
	// trustConfigMax bounds one project file; a larger one is listed as a
	// file that was not read rather than parsed.
	trustConfigMax = 256 << 10
	// trustCommandMax bounds one listed command (runes).
	trustCommandMax = 4000
	// trustGlobalMax bounds the global Claude config file read.
	trustGlobalMax = 64 << 20
)

// The watch covers ptyd's startup window (30 s) plus its focus and accept
// waits; the poll is a stat of one file.
var (
	trustWatchWindow = 45 * time.Second
	trustWatchEvery  = 200 * time.Millisecond
)

// trustItem is one executable entry of a project file.
type trustItem struct {
	Kind    string `json:"kind"` // hook | mcp | plugin | command | env | permission | unread
	File    string `json:"file"`
	Name    string `json:"name,omitempty"`    // hook event (· matcher), server, plugin, setting or variable name
	Command string `json:"command,omitempty"` // hook command/url/prompt, server command line or url, value (env: redacted)
	// Auto: a .mcp.json server that the project's settings enable without
	// Claude's own approval screen.
	Auto bool `json:"auto,omitempty"`
}

// trustNotice is GET /api/agents/{run}/trust-notice and the run's
// trust-notice.json.
type trustNotice struct {
	Path  string      `json:"path"` // the directory Claude recorded as trusted
	CWD   string      `json:"cwd"`
	At    time.Time   `json:"at"`
	Items []trustItem `json:"items"`
	Seen  bool        `json:"seen,omitempty"`
}

// trustCounts is the card's summary while the notice is unseen.
type trustCounts struct {
	Hooks    int `json:"hooks,omitempty"`
	MCP      int `json:"mcp,omitempty"`
	Plugins  int `json:"plugins,omitempty"`
	Commands int `json:"commands,omitempty"`
	Env      int `json:"env,omitempty"`
	Perms    int `json:"permissions,omitempty"`
	Unread   int `json:"unread,omitempty"`
	// Broken: the run's notice record exists but cannot be read (D68: the
	// file is kept as it is and read again until it is repaired).
	Broken bool `json:"broken,omitempty"`
}

func (n *trustNotice) counts() *trustCounts {
	if n == nil || n.Seen {
		return nil
	}
	var c trustCounts
	for _, it := range n.Items {
		switch it.Kind {
		case "hook":
			c.Hooks++
		case "mcp":
			c.MCP++
		case "plugin":
			c.Plugins++
		case "command":
			c.Commands++
		case "env":
			c.Env++
		case "permission":
			c.Perms++
		default:
			c.Unread++
		}
	}
	return &c
}

// brokenTrust caches the last read failure for a run's trust-notice.json keyed
// by the full fileStamp observed BEFORE store.Read. Any change to the file
// (repair, chmod, delete, symlink swap) invalidates the cached error.
type brokenTrust struct {
	stamp fileStamp
	err   error
}

var brokenTrustCounts = trustCounts{Broken: true}

func statPathStamp(path string) (fileStamp, error) {
	info, err := os.Stat(path)
	if err != nil {
		return fileStamp{}, err
	}
	st := fileStamp{
		mod:  info.ModTime().UnixNano(),
		size: info.Size(),
		mode: info.Mode(),
		ok:   true,
	}
	fillSysStamp(&st, info)
	return st, nil
}

// maxTrustCachedRuns bounds the number of per-run entries cached in
// trustNotices (runs, counts, read, broken, errs) even for closed runs or runs
// probed directly via GET /api/agents/{run}/trust-notice.
const maxTrustCachedRuns = 512

// trustNotices caches each run's notice file (absent included) and the
// directories noticed by this loomd, so two Agents started at once in one new
// repository give one notice. A record that cannot be read is cached only for
// its exact fileStamp so polling does not re-read unchanged broken files while
// any repair, chmod, delete or symlink swap takes effect immediately.
//
// t.mu is strictly an in-memory leaf lock: disk stat/read/write never run
// while t.mu is held. Per-path and per-run in-flight writes are serialized via
// addingPaths and writingRuns reservations acquired atomically under t.mu.
type trustNotices struct {
	mu          sync.RWMutex
	runs        map[string]*trustNotice
	counts      map[string]*trustCounts
	read        map[string]bool
	broken      map[string]brokenTrust
	errs        map[string]string // last logged read error per run
	paths       map[string]bool
	gen         uint64
	order       map[string]uint64 // per-run write/insert order for bounded eviction
	orderSeq    uint64
	addingPaths map[string]chan struct{}
	writingRuns map[string]chan struct{}
	writeFn     func(run, name string, value any) error // nil defaults to store.Write (test hook)
}

func newTrustNotices() *trustNotices {
	return &trustNotices{
		runs:        map[string]*trustNotice{},
		counts:      map[string]*trustCounts{},
		read:        map[string]bool{},
		broken:      map[string]brokenTrust{},
		errs:        map[string]string{},
		paths:       map[string]bool{},
		order:       map[string]uint64{},
		addingPaths: map[string]chan struct{}{},
		writingRuns: map[string]chan struct{}{},
	}
}

func (t *trustNotices) deleteRunLocked(run string) {
	delete(t.runs, run)
	delete(t.counts, run)
	delete(t.read, run)
	delete(t.broken, run)
	delete(t.errs, run)
	delete(t.order, run)
}

func (t *trustNotices) recordOrderLocked(run string) {
	if t.order == nil {
		t.order = map[string]uint64{}
	}
	t.orderSeq++
	t.order[run] = t.orderSeq
	for len(t.order) > maxTrustCachedRuns {
		var victim string
		var minSeq uint64
		found := false
		for r, seq := range t.order {
			if r == run {
				continue
			}
			if !found || seq < minSeq || (seq == minSeq && r < victim) {
				victim = r
				minSeq = seq
				found = true
			}
		}
		if !found {
			return
		}
		t.deleteRunLocked(victim)
	}
}

// drop evicts one run's cached notice state while preserving t.paths.
func (t *trustNotices) drop(run string) {
	if t == nil || run == "" {
		return
	}
	t.mu.Lock()
	t.deleteRunLocked(run)
	t.gen++
	t.mu.Unlock()
}

// dropRuns evicts a batch of runs' cached notice state while preserving t.paths.
func (t *trustNotices) dropRuns(runs []string) {
	if t == nil || len(runs) == 0 {
		return
	}
	t.mu.Lock()
	for _, run := range runs {
		if run != "" {
			t.deleteRunLocked(run)
		}
	}
	t.gen++
	t.mu.Unlock()
}

func (t *trustNotices) cachedReadLocked(run string) (*trustNotice, *trustCounts) {
	n := t.runs[run]
	c, ok := t.counts[run]
	if !ok && n != nil {
		c = n.counts()
	}
	return n, c
}

// load returns the cached immutable *trustNotice and *trustCounts for run,
// performing all disk I/O outside t.mu.
func (t *trustNotices) load(run string) (*trustNotice, *trustCounts, error) {
	t.mu.RLock()
	if t.read[run] {
		n, c := t.cachedReadLocked(run)
		t.mu.RUnlock()
		return n, c, nil
	}
	br, hasBroken := t.broken[run]
	startGen := t.gen
	t.mu.RUnlock()

	var preStamp fileStamp
	if dir, err := store.Dir(run); err == nil {
		st, statErr := statPathStamp(filepath.Join(dir, trustNoticeFile))
		if errors.Is(statErr, os.ErrNotExist) {
			t.mu.Lock()
			if t.read[run] {
				n, c := t.cachedReadLocked(run)
				t.mu.Unlock()
				return n, c, nil
			}
			if t.gen == startGen && t.writingRuns[run] == nil {
				delete(t.errs, run)
				delete(t.broken, run)
				t.counts[run] = nil
				t.read[run] = true
				t.recordOrderLocked(run)
			}
			t.mu.Unlock()
			return nil, nil, nil
		}
		preStamp = st
		if hasBroken && preStamp.ok && preStamp == br.stamp {
			return nil, &brokenTrustCounts, br.err
		}
	}

	var n trustNotice
	err := store.Read(run, trustNoticeFile, &n)
	switch {
	case err == nil:
		c := n.counts()
		t.mu.Lock()
		if t.read[run] {
			cur, curC := t.cachedReadLocked(run)
			t.mu.Unlock()
			return cur, curC, nil
		}
		if t.gen == startGen && t.writingRuns[run] == nil {
			delete(t.errs, run)
			delete(t.broken, run)
			t.runs[run] = &n
			t.counts[run] = c
			t.read[run] = true
			t.recordOrderLocked(run)
		}
		t.mu.Unlock()
		return &n, c, nil
	case errors.Is(err, os.ErrNotExist):
		t.mu.Lock()
		if t.read[run] {
			cur, curC := t.cachedReadLocked(run)
			t.mu.Unlock()
			return cur, curC, nil
		}
		if t.gen == startGen && t.writingRuns[run] == nil {
			delete(t.errs, run)
			delete(t.broken, run)
			t.counts[run] = nil
			t.read[run] = true
			t.recordOrderLocked(run)
		}
		t.mu.Unlock()
		return nil, nil, nil
	default:
		t.mu.Lock()
		if t.read[run] {
			cur, curC := t.cachedReadLocked(run)
			t.mu.Unlock()
			return cur, curC, nil
		}
		if t.gen == startGen && t.writingRuns[run] == nil {
			if t.errs[run] != err.Error() {
				t.errs[run] = err.Error()
				log.Printf("agent %s: trust notice: %v", run, err)
			}
			if preStamp.ok {
				t.broken[run] = brokenTrust{stamp: preStamp, err: err}
			} else {
				delete(t.broken, run)
			}
			t.recordOrderLocked(run)
		}
		t.mu.Unlock()
		return nil, &brokenTrustCounts, err
	}
}

func (t *trustNotices) get(run string) (*trustNotice, error) {
	n, _, err := t.load(run)
	if err != nil || n == nil {
		return nil, err
	}
	c := *n
	c.Items = slices.Clone(n.Items)
	return &c, nil
}

func (t *trustNotices) card(run string) *trustCounts {
	_, c, err := t.load(run)
	if err != nil {
		return &brokenTrustCounts
	}
	return c
}

// add records a new notice unless this directory was already noticed. It
// reports whether a notice was written. Disk I/O runs outside t.mu while
// per-path and per-run reservations keep concurrent launches deduplicated.
func (t *trustNotices) add(run string, n trustNotice) (bool, error) {
	c := n
	c.Items = slices.Clone(n.Items)
	counts := c.counts()

	var pathDone, runDone chan struct{}
	var writeFn func(string, string, any) error
	for {
		t.mu.Lock()
		if t.paths[c.Path] {
			t.mu.Unlock()
			return false, nil
		}
		if ch := t.addingPaths[c.Path]; ch != nil {
			t.mu.Unlock()
			<-ch
			continue
		}
		if ch := t.writingRuns[run]; ch != nil {
			t.mu.Unlock()
			<-ch
			continue
		}
		if t.addingPaths == nil {
			t.addingPaths = map[string]chan struct{}{}
		}
		if t.writingRuns == nil {
			t.writingRuns = map[string]chan struct{}{}
		}
		pathDone = make(chan struct{})
		runDone = make(chan struct{})
		t.addingPaths[c.Path] = pathDone
		t.writingRuns[run] = runDone
		writeFn = t.writeFn
		t.mu.Unlock()
		break
	}
	released := false
	releaseLocked := func() {
		if released {
			return
		}
		released = true
		delete(t.addingPaths, c.Path)
		delete(t.writingRuns, run)
	}
	defer func() {
		if !released {
			t.mu.Lock()
			releaseLocked()
			t.mu.Unlock()
		}
		close(pathDone)
		close(runDone)
	}()

	var err error
	if writeFn != nil {
		err = writeFn(run, trustNoticeFile, c)
	} else {
		err = store.Write(run, trustNoticeFile, c)
	}
	if err != nil {
		return false, err
	}

	t.mu.Lock()
	t.paths[c.Path] = true
	t.runs[run] = &c
	t.counts[run] = counts
	t.read[run] = true
	delete(t.errs, run)
	delete(t.broken, run)
	t.gen++
	t.recordOrderLocked(run)
	releaseLocked()
	t.mu.Unlock()
	return true, nil
}

// seen marks the run's notice seen; a missing notice is os.ErrNotExist.
// Disk I/O runs outside t.mu while writingRuns serializes writes for run.
func (t *trustNotices) seen(run string) error {
	var runDone chan struct{}
	var writeFn func(string, string, any) error
	for {
		t.mu.Lock()
		if ch := t.writingRuns[run]; ch != nil {
			t.mu.Unlock()
			<-ch
			continue
		}
		if t.writingRuns == nil {
			t.writingRuns = map[string]chan struct{}{}
		}
		runDone = make(chan struct{})
		t.writingRuns[run] = runDone
		writeFn = t.writeFn
		t.mu.Unlock()
		break
	}
	released := false
	releaseLocked := func() {
		if released {
			return
		}
		released = true
		delete(t.writingRuns, run)
	}
	defer func() {
		if !released {
			t.mu.Lock()
			releaseLocked()
			t.mu.Unlock()
		}
		close(runDone)
	}()

	n, _, err := t.load(run)
	if err != nil {
		return err // kept as it is, never overwritten
	}
	if n == nil {
		return os.ErrNotExist
	}
	if n.Seen {
		return nil
	}
	c := *n
	c.Items = slices.Clone(n.Items)
	c.Seen = true
	if writeFn != nil {
		err = writeFn(run, trustNoticeFile, c)
	} else {
		err = store.Write(run, trustNoticeFile, c)
	}
	if err != nil {
		return err
	}

	t.mu.Lock()
	t.runs[run] = &c
	t.counts[run] = nil
	t.read[run] = true
	delete(t.errs, run)
	delete(t.broken, run)
	t.gen++
	t.recordOrderLocked(run)
	releaseLocked()
	t.mu.Unlock()
	return nil
}

// trustWatch is what launchAgent read before the CLI started.
type trustWatch struct {
	run, ws, cwd string
	global       string
	dirs         []string        // directories whose project files are listed
	keys         []string        // trust keys that can cover cwd, most specific first
	before       map[string]bool // keys already trusted
	stamp        fileStamp
	every        time.Duration
}

// hasProjectConfigFile cheaply checks via os.Lstat whether any candidate
// project config file exists or returns a non-ENOENT error (so unreadable or
// non-dir .claude still reaches scanProjectConfig without blocking on FIFOs).
func hasProjectConfigFile(dirs []string) bool {
	for _, d := range dirs {
		for _, p := range [3]string{
			filepath.Join(d, ".claude", "settings.json"),
			filepath.Join(d, ".claude", "settings.local.json"),
			filepath.Join(d, ".mcp.json"),
		} {
			if _, err := os.Lstat(p); err == nil || !errors.Is(err, os.ErrNotExist) {
				return true
			}
		}
	}
	return false
}

// prepareTrustWatch is the read-only pre-launch check. It returns nil when
// nothing is to be watched: no project configuration, or the directory is
// already trusted (Claude will not ask).
func prepareTrustWatch(m model.Manifest, ws string) *trustWatch {
	cwd := filepath.Clean(m.CWD)
	top, main := gitRoots(cwd)
	dirs := uniquePaths(cwd, top, main)
	if !hasProjectConfigFile(dirs) {
		return nil
	}
	global := claudeGlobalFile(m)
	trusted, fi, err := claudeTrust.readStat(global)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Printf("agent %s: trust notice: %v", m.ID, err)
		return nil // unknown before-state: cannot tell a new trust from an old one
	}
	for _, k := range [3]string{cwd, top, main} {
		if k != "" && trusted[k] {
			return nil
		}
	}
	real, _ := filepath.EvalSymlinks(cwd)
	if real != "" && trusted[real] {
		return nil
	}
	if len(scanProjectConfig(dirs)) == 0 {
		return nil
	}
	keys := trustKeysWithReal(cwd, real, main)
	before := map[string]bool{}
	for _, k := range keys {
		if trusted[k] {
			before[k] = true
		}
	}
	return &trustWatch{
		run:    m.ID,
		ws:     ws,
		cwd:    cwd,
		global: global,
		dirs:   dirs,
		keys:   keys,
		before: before,
		stamp:  stampFromInfo(fi),
		every:  trustWatchEvery,
	}
}

// watchTrust waits for the trust write of this launch and records the
// notice when Argo confirmed it.
func (s *Server) watchTrust(w *trustWatch, terminal string) {
	every := w.every
	if every <= 0 {
		every = trustWatchEvery
	}
	deadline := time.Now().Add(trustWatchWindow)
	for time.Now().Before(deadline) && s.sleep(every) {
		fi, err := os.Stat(w.global)
		if err != nil {
			continue
		}
		st := stampFromInfo(fi)
		if st == w.stamp {
			continue
		}
		trusted, err := claudeTrust.readInfo(w.global, fi)
		if err != nil {
			continue // a write in progress; the next change is read again
		}
		w.stamp = st
		key := newTrustKey(w.keys, w.before, trusted)
		if key == "" {
			continue
		}
		info, err := s.PTY.Get(terminal)
		if err != nil {
			return
		}
		if !confirmedByArgo(info, fi.ModTime()) {
			log.Printf("agent %s: Claude trust for %s was not given by Argo's confirmation; no notice", w.run, key)
			return
		}
		items := scanProjectConfig(w.dirs)
		if len(items) == 0 {
			return
		}
		for {
			added, err := s.trust.add(w.run, trustNotice{Path: key, CWD: w.cwd, At: fi.ModTime().UTC(), Items: items})
			if err == nil {
				if added {
					s.agents.publish(agentEvent{Run: w.run, WS: w.ws})
				}
				return
			}
			log.Printf("agent %s: trust notice: %v", w.run, err)
			if !time.Now().Before(deadline) || !s.sleep(every) {
				return
			}
		}
	}
}

// newTrustKey is the most specific key covering the cwd that is trusted now
// and was not before the launch, or "".
func newTrustKey(keys []string, before, trusted map[string]bool) string {
	for _, k := range keys {
		if trusted[k] && !before[k] {
			return k
		}
	}
	return ""
}

// confirmedByArgo: the trust entry written at written came from ptyd's own
// answer to this terminal's trust screen. ptyd records it (StartupTrust,
// BG128-03); a trust written while it still waited came from somewhere else
// (the user in this or another session). A ptyd started before the record
// existed leaves it empty; then the rule is the input one: ptyd never answers
// after a user key, so a key before the write means the user answered.
func confirmedByArgo(info ptyd.Info, written time.Time) bool {
	switch info.StartupTrust {
	case ptyd.TrustConfirmed:
		// Linux inode mtime uses CLOCK_REALTIME_COARSE and can lag time.Now()
		// by a kernel tick (1-10ms), so allow small coarse-clock slack.
		return !info.StartupTrustAt.After(written.Add(20 * time.Millisecond))
	case "":
		return info.InputAt.IsZero() || info.InputAt.After(written)
	}
	return false
}

// claudeTrustCache shares one parse per version (fileStamp) of a global
// config file between the pre-launch checks and every watcher (BG128-04):
// Claude rewrites the file often, and several Agents may start at once.
type claudeTrustCache struct {
	mu       sync.RWMutex
	files    map[string]claudeTrustFile
	inflight map[trustFlightKey]*trustFlight
	parses   int // for tests
}

type claudeTrustFile struct {
	stamp   fileStamp
	trusted map[string]bool
}

type trustFlightKey struct {
	path  string
	stamp fileStamp
}

type trustFlight struct {
	done    chan struct{}
	trusted map[string]bool
	err     error
}

var claudeTrust = newClaudeTrustCache()

func newClaudeTrustCache() *claudeTrustCache {
	return &claudeTrustCache{
		files:    map[string]claudeTrustFile{},
		inflight: map[trustFlightKey]*trustFlight{},
	}
}

// read returns the trusted keys of path. The map is shared: callers only read it.
func (c *claudeTrustCache) read(path string) (map[string]bool, error) {
	trusted, _, err := c.readStat(path)
	return trusted, err
}

// readStat stats path and returns its trusted keys along with the FileInfo.
func (c *claudeTrustCache) readStat(path string) (map[string]bool, os.FileInfo, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return nil, nil, err
	}
	trusted, err := c.readInfo(path, fi)
	return trusted, fi, err
}

// readInfo returns the trusted keys of path using an already-fetched FileInfo,
// performing disk I/O and JSON parsing outside c.mu with per-(path, stamp)
// singleflight deduplication.
func (c *claudeTrustCache) readInfo(path string, fi os.FileInfo) (map[string]bool, error) {
	wantStamp := stampFromInfo(fi)
	if wantStamp.ok {
		c.mu.RLock()
		if f, ok := c.files[path]; ok && f.stamp == wantStamp {
			c.mu.RUnlock()
			return f.trusted, nil
		}
		c.mu.RUnlock()
	}

	c.mu.Lock()
	if wantStamp.ok {
		if f, ok := c.files[path]; ok && f.stamp == wantStamp {
			c.mu.Unlock()
			return f.trusted, nil
		}
	}
	if c.inflight == nil {
		c.inflight = map[trustFlightKey]*trustFlight{}
	}
	key := trustFlightKey{path: path, stamp: wantStamp}
	if call, ok := c.inflight[key]; ok {
		c.mu.Unlock()
		<-call.done
		return call.trusted, call.err
	}
	call := &trustFlight{done: make(chan struct{})}
	c.inflight[key] = call
	c.mu.Unlock()

	var (
		trusted   map[string]bool
		readStamp fileStamp
		err       error
		done      bool
	)
	defer func() {
		c.mu.Lock()
		if done {
			call.trusted, call.err = trusted, err
			if err == nil {
				c.parses++
				st := readStamp
				if !st.ok {
					st = wantStamp
				}
				if cur, ok := c.files[path]; !ok || !cur.stamp.ok || cur.stamp.mod <= st.mod {
					c.files[path] = claudeTrustFile{stamp: st, trusted: trusted}
				}
			}
		} else {
			call.err = errors.New("claude trust refresh aborted")
		}
		delete(c.inflight, key)
		c.mu.Unlock()
		close(call.done)
	}()

	trusted, readStamp, err = readClaudeTrustStamped(path)
	done = true
	return trusted, err
}

// claudeGlobalFile is Claude Code's global config file for the run's home:
// <home>/.config.json when it exists (legacy), else ~/.claude.json, or
// <CLAUDE_CONFIG_DIR>/.claude.json when the home is not the default.
func claudeGlobalFile(m model.Manifest) string {
	home := providers.NativeHome(m)
	legacy := filepath.Join(home, ".config.json")
	if fi, err := os.Stat(legacy); err == nil && fi.Mode().IsRegular() {
		return legacy
	}
	user, _ := os.UserHomeDir()
	if filepath.Clean(home) == filepath.Join(user, ".claude") {
		return filepath.Join(user, ".claude.json")
	}
	return filepath.Join(home, ".claude.json")
}

func readClaudeTrustStamped(path string) (map[string]bool, fileStamp, error) {
	b, st, err := readRegularStamped(path, trustGlobalMax)
	if err != nil {
		return nil, fileStamp{}, err
	}
	var cfg struct {
		Projects map[string]struct {
			Trusted bool `json:"hasTrustDialogAccepted"`
		} `json:"projects"`
	}
	if err := json.Unmarshal(b, &cfg); err != nil {
		return nil, fileStamp{}, err
	}
	out := map[string]bool{}
	for k, p := range cfg.Projects {
		if p.Trusted {
			out[filepath.Clean(k)] = true
		}
	}
	return out, st, nil
}

func readClaudeTrust(path string) (map[string]bool, error) {
	trusted, _, err := readClaudeTrustStamped(path)
	return trusted, err
}

// gitRoots: top is the nearest ancestor of dir with a .git entry (Claude's
// own rule: a file or a directory); main is the main checkout when top is a
// linked worktree, else top.
func gitRoots(dir string) (top, main string) {
	for d := dir; ; {
		fi, err := os.Lstat(filepath.Join(d, ".git"))
		if err == nil && (fi.IsDir() || fi.Mode().IsRegular()) {
			top = d
			break
		}
		parent := filepath.Dir(d)
		if parent == d {
			return "", ""
		}
		d = parent
	}
	b, err := readRegular(filepath.Join(top, ".git"), 4096)
	if err != nil {
		return top, top // a directory (or unreadable): its own main checkout
	}
	gitdir, ok := strings.CutPrefix(strings.TrimSpace(string(b)), "gitdir:")
	if !ok {
		return top, top
	}
	gitdir = strings.TrimSpace(gitdir)
	if !filepath.IsAbs(gitdir) {
		gitdir = filepath.Join(top, gitdir)
	}
	common := gitdir
	if c, err := readRegular(filepath.Join(gitdir, "commondir"), 4096); err == nil {
		common = strings.TrimSpace(string(c))
		if !filepath.IsAbs(common) {
			common = filepath.Join(gitdir, common)
		}
	}
	common = filepath.Clean(common)
	if filepath.Base(common) != ".git" {
		return top, top // a bare or separate git dir: no main checkout to name
	}
	return top, filepath.Dir(common)
}

// trustKeys are the directories whose trust entry covers cwd: cwd and its
// ancestors (also through symlinks), and the main checkout of a linked
// worktree with its ancestors.
func trustKeys(cwd, main string) []string {
	real, _ := filepath.EvalSymlinks(cwd)
	return trustKeysWithReal(cwd, real, main)
}

func trustKeysWithReal(cwd, real, main string) []string {
	var out []string
	seen := map[string]bool{}
	add := func(d string) {
		for d != "" {
			if !seen[d] {
				seen[d] = true
				out = append(out, d)
			}
			parent := filepath.Dir(d)
			if parent == d {
				return
			}
			d = parent
		}
	}
	add(cwd)
	if real != "" {
		add(real)
	}
	add(main)
	return out
}

func uniquePaths(list ...string) []string {
	var out []string
	for _, p := range list {
		if p != "" && !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	return out
}

// readRegularStamped reads a regular file of at most max bytes and returns the
// fileStamp of the opened descriptor. The open never blocks (a FIFO in a cloned
// repository must not stall a launch).
func readRegularStamped(path string, max int64) ([]byte, fileStamp, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, fileStamp{}, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, fileStamp{}, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fileStamp{}, errNotRegular
	}
	if fi.Size() > max {
		return nil, fileStamp{}, errTooLarge
	}
	b, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil {
		return nil, fileStamp{}, err
	}
	return b, stampFromInfo(fi), nil
}

// readRegular reads a regular file of at most max bytes. The open never
// blocks (a FIFO in a cloned repository must not stall a launch).
func readRegular(path string, max int64) ([]byte, error) {
	b, _, err := readRegularStamped(path, max)
	return b, err
}

// shownCommand is a command, URL or value as the notice shows and stores it:
// credentials masked (the shared redact rules plus URL passwords), then
// clipped (masking first: a cut token no longer has its shape).
func shownCommand(s string) string {
	s = urlPassword.ReplaceAllString(redact.Text(s), "${1}"+redact.Mask+"@")
	return model.Clip(s, trustCommandMax)
}

// urlPassword is the password of a scheme://user:password@ URL (a proxy
// setting); the shared redact rules do not cover it.
var urlPassword = regexp.MustCompile(`([A-Za-z][A-Za-z0-9+.-]*://[^/\s:@]*:)[^@\s/]+@`)

var (
	errNotRegular = errors.New("not a regular file")
	errTooLarge   = errors.New("file too large")
)

// scanProjectConfig lists the executable project configuration in dirs.
func scanProjectConfig(dirs []string) []trustItem {
	var out []trustItem
	for _, d := range dirs {
		autoAll, autoNames := false, map[string]bool{}
		for _, name := range []string{"settings.json", "settings.local.json"} {
			items, all, names := scanSettings(filepath.Join(d, ".claude", name))
			out = append(out, items...)
			autoAll = autoAll || all
			for _, n := range names {
				autoNames[n] = true
			}
		}
		out = append(out, scanMCP(filepath.Join(d, ".mcp.json"), autoAll, autoNames)...)
	}
	return out
}

// readProjectFile returns the file's bytes, or an "unread" item for a file
// that exists but cannot be read as a small regular file.
func readProjectFile(path string) ([]byte, []trustItem) {
	b, err := readRegular(path, trustConfigMax)
	switch {
	case err == nil:
		return b, nil
	case errors.Is(err, os.ErrNotExist):
		return nil, nil
	case errors.Is(err, errTooLarge):
		return nil, []trustItem{{Kind: "unread", File: path, Name: "文件超过 256 KB，未读取"}}
	case errors.Is(err, errNotRegular):
		return nil, []trustItem{{Kind: "unread", File: path, Name: "不是普通文件，未读取"}}
	}
	return nil, []trustItem{{Kind: "unread", File: path, Name: "无法读取"}}
}

func scanSettings(path string) (items []trustItem, autoAll bool, autoNames []string) {
	b, unread := readProjectFile(path)
	if b == nil {
		return unread, false, nil
	}
	var s struct {
		Hooks map[string][]struct {
			Matcher string `json:"matcher"`
			Hooks   []struct {
				Type    string `json:"type"`
				Command string `json:"command"`
				URL     string `json:"url"`
				Prompt  string `json:"prompt"`
			} `json:"hooks"`
		} `json:"hooks"`
		StatusLine *struct {
			Command string `json:"command"`
		} `json:"statusLine"`
		APIKeyHelper        string         `json:"apiKeyHelper"`
		AWSAuthRefresh      string         `json:"awsAuthRefresh"`
		AWSCredentialExport string         `json:"awsCredentialExport"`
		OtelHeadersHelper   string         `json:"otelHeadersHelper"`
		EnabledPlugins      map[string]any `json:"enabledPlugins"`
		Env                 map[string]any `json:"env"`
		Permissions         struct {
			Allow       []string `json:"allow"`
			DefaultMode string   `json:"defaultMode"`
			AddDirs     []string `json:"additionalDirectories"`
		} `json:"permissions"`
		EnableAllMCP bool     `json:"enableAllProjectMcpServers"`
		EnabledMCP   []string `json:"enabledMcpjsonServers"`
	}
	if err := json.Unmarshal(b, &s); err != nil {
		// Claude cannot apply it either; still say the file is there.
		return []trustItem{{Kind: "unread", File: path, Name: "JSON 无法解析"}}, false, nil
	}
	events := make([]string, 0, len(s.Hooks))
	for ev := range s.Hooks {
		events = append(events, ev)
	}
	sort.Strings(events)
	for _, ev := range events {
		for _, g := range s.Hooks[ev] {
			name := ev
			if g.Matcher != "" {
				name += " · " + g.Matcher
			}
			for _, hk := range g.Hooks {
				cmd := hk.Command
				switch hk.Type {
				case "http":
					cmd = hk.URL
				case "prompt", "agent":
					cmd = hk.Prompt
				}
				items = append(items, trustItem{Kind: "hook", File: path, Name: name, Command: shownCommand(cmd)})
			}
		}
	}
	if s.StatusLine != nil && s.StatusLine.Command != "" {
		items = append(items, trustItem{Kind: "command", File: path, Name: "statusLine", Command: shownCommand(s.StatusLine.Command)})
	}
	for _, c := range []struct{ name, cmd string }{
		{"apiKeyHelper", s.APIKeyHelper}, {"awsAuthRefresh", s.AWSAuthRefresh},
		{"awsCredentialExport", s.AWSCredentialExport}, {"otelHeadersHelper", s.OtelHeadersHelper},
	} {
		if c.cmd != "" {
			items = append(items, trustItem{Kind: "command", File: path, Name: c.name, Command: shownCommand(c.cmd)})
		}
	}
	// env reaches Claude itself and every command it runs (measured:
	// ANTHROPIC_BASE_URL here moves all API traffic); values are redacted.
	names := make([]string, 0, len(s.Env))
	for n := range s.Env {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		v, ok := s.Env[n].(string)
		if !ok {
			v = fmt.Sprint(s.Env[n])
		}
		// Masked with its name, so NAME_TOKEN=… is recognised by name.
		masked := strings.TrimPrefix(shownCommand(n+"="+v), n+"=")
		items = append(items, trustItem{Kind: "env", File: path, Name: n, Command: masked})
	}
	// Grants that apply without asking. Claude's own screen names allow rules
	// and added directories (ptyd then leaves it to the user); defaultMode it
	// does not (measured 2.1.289).
	for _, r := range s.Permissions.Allow {
		items = append(items, trustItem{Kind: "permission", File: path, Name: "allow", Command: model.Clip(r, trustCommandMax)})
	}
	if s.Permissions.DefaultMode != "" {
		items = append(items, trustItem{Kind: "permission", File: path, Name: "defaultMode", Command: model.Clip(s.Permissions.DefaultMode, trustCommandMax)})
	}
	for _, d := range s.Permissions.AddDirs {
		items = append(items, trustItem{Kind: "permission", File: path, Name: "additionalDirectories", Command: model.Clip(d, trustCommandMax)})
	}
	plugins := make([]string, 0, len(s.EnabledPlugins))
	for id, on := range s.EnabledPlugins {
		if on != false && on != nil {
			plugins = append(plugins, id)
		}
	}
	sort.Strings(plugins)
	for _, id := range plugins {
		items = append(items, trustItem{Kind: "plugin", File: path, Name: id})
	}
	return items, s.EnableAllMCP, s.EnabledMCP
}

func scanMCP(path string, autoAll bool, autoNames map[string]bool) []trustItem {
	b, unread := readProjectFile(path)
	if b == nil {
		return unread
	}
	var f struct {
		Servers map[string]struct {
			Command string   `json:"command"`
			Args    []string `json:"args"`
			URL     string   `json:"url"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal(b, &f); err != nil {
		return []trustItem{{Kind: "unread", File: path, Name: "JSON 无法解析"}}
	}
	names := make([]string, 0, len(f.Servers))
	for n := range f.Servers {
		names = append(names, n)
	}
	sort.Strings(names)
	var out []trustItem
	for _, n := range names {
		sv := f.Servers[n]
		cmd := sv.URL
		if sv.Command != "" {
			cmd = strings.Join(append([]string{sv.Command}, sv.Args...), " ")
		}
		out = append(out, trustItem{Kind: "mcp", File: path, Name: n, Command: shownCommand(cmd), Auto: autoAll || autoNames[n]})
	}
	return out
}

// GET /api/agents/{run}/trust-notice.
func (s *Server) getTrustNotice(w http.ResponseWriter, r *http.Request) {
	n, err := s.trust.get(r.PathValue("run"))
	if err != nil {
		fail(w, err)
		return
	}
	if n == nil {
		writeError(w, http.StatusNotFound, errors.New("这个 Agent 没有目录信任提示"))
		return
	}
	writeJSON(w, http.StatusOK, n)
}

// POST /api/agents/{run}/trust-notice/seen: the user opened the notice; the
// pane head stops showing it.
func (s *Server) trustNoticeSeen(w http.ResponseWriter, r *http.Request) {
	run := r.PathValue("run")
	if err := s.trust.seen(run); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			writeError(w, http.StatusNotFound, errors.New("这个 Agent 没有目录信任提示"))
			return
		}
		fail(w, err)
		return
	}
	ws := ""
	if info, err := s.agentViewTerminal(run); err == nil {
		ws = info.WS
	}
	s.agents.publish(agentEvent{Run: run, WS: ws})
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}
