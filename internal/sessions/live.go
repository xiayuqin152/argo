package sessions

// External sessions (UD-01): native conversations that run outside Argo, or
// ended there recently, which the user may choose to look at. This file only
// reads: Claude Code's own process registry (<home>/sessions/<pid>.json), the
// user's own /proc entries and the record files. It never signals a process,
// writes a native file. Selected launch-environment keys label a confirmed
// same-user process's terminal host; they never establish session identity.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/state"
	"loom/internal/binname"
	"loom/internal/paths"
	"loom/internal/perfmode"
	"loom/internal/procid"
)

// RecentlyEnded is how long a conversation without a live process stays in
// the external list after its last record.
const RecentlyEnded = 30 * time.Minute

// External is one conversation outside Argo.
type External struct {
	Engine string `json:"engine"` // claude | codex
	// CLI is the command the conversation runs under: a wrapper the user
	// knows it by (a wrapper name), else the engine's own CLI. An
	// ended row has no process to look at and carries the engine.
	CLI   string `json:"cli"`
	ID    string `json:"id"`
	Title string `json:"title"`
	CWD   string `json:"cwd,omitempty"`
	// Live is true while a CLI process provably runs this conversation.
	Live bool   `json:"live"`
	Host string `json:"host,omitempty"`
	// Evidence names what established the row: "claude-registry" (Claude's
	// own process registry), "process-fd" / "argv-session" / "new-transcript"
	// (providers.BindManualSession) or "transcript" (an ended record file).
	Evidence string `json:"evidence"`
	PID      int    `json:"pid,omitempty"`
	// Status and WaitingFor come from the native registry or the existing
	// providers transcript parser, empty when the source has none.
	// Claude Code 2.1.289 writes busy (a turn or delegated
	// work runs), idle, waiting (a dialog needs the user; WaitingFor says
	// which: "permission prompt", "dialog open", "input needed", "worker
	// request", "sandbox request", "goal proposal") and accepts shell, which
	// its own list shows as working.
	Status     string    `json:"status,omitempty"`
	WaitingFor string    `json:"waitingFor,omitempty"`
	StatusAt   time.Time `json:"statusAt,omitzero"`
	// Entrypoint is how Claude was started: cli (a terminal), sdk-cli
	// (claude -p), sdk-ts, …
	Entrypoint string    `json:"entrypoint,omitempty"`
	Created    time.Time `json:"created,omitzero"`
	Updated    time.Time `json:"updated,omitzero"`
	// EndedAt is when this observer saw a previously live process disappear.
	// It is memory-only; old transcript mtimes do not erase a fresh exit.
	EndedAt    time.Time `json:"endedAt,omitzero"`
	EndedError string    `json:"endedError,omitempty"`
	// The native turn is a transient projection, never persisted or counted
	// as Argo work. Registry Status remains the CLI's unmodified state.
	TurnState   string    `json:"turnState,omitempty"`
	TurnAt      time.Time `json:"turnAt,omitzero"`
	Interrupted bool      `json:"interrupted,omitempty"`
	Reply       string    `json:"reply,omitempty"`
	ReplyAt     time.Time `json:"replyAt,omitzero"`
	ReadError   string    `json:"readError,omitempty"`
	// Inferred from the bound Claude transcript's latest assistant usage.
	// A positive ephemeral_1h_* counter selects 1h, otherwise 5m. These
	// estimates are memory-only and are not a server-reported cache expiry.
	CacheExpiresAt  time.Time `json:"cacheExpiresAt,omitzero"`
	CacheTokens     int       `json:"cacheTokens,omitempty"`
	CacheTTLSeconds int       `json:"cacheTTLSeconds,omitempty"`
	ContextTokens   int       `json:"-"`
	ContextWindow   int       `json:"-"`
	UsageSource     string    `json:"-"`
	// Home and Transcript are for the daemon only, as in Session.
	Home            string `json:"-"`
	Transcript      string `json:"-"`
	ProcessStart    string `json:"-"`
	MetadataVersion uint64 `json:"-"`
	recordPath      string
	record          recordVersion
}

// RecordCandidate carries the source identity even before a live registry row
// has a readable transcript. The bool reports whether the transcript is bound.
func (e External) RecordCandidate() (Session, bool) {
	path := e.Transcript
	if path == "" {
		path = e.recordPath
	}
	home := e.Home
	if home == "" {
		home = providers.TranscriptHome(e.Engine, path)
	}
	return Session{Engine: e.Engine, ID: e.ID, Home: home, Transcript: path, CWD: e.CWD,
		Title: e.Title, Created: e.Created, Updated: e.Updated, record: e.record}, e.Transcript != ""
}

func (e External) sourceKey() sourceKey {
	s, _ := e.RecordCandidate()
	return sessionSourceKey(s)
}

// SameProcessSource identifies one CLI incarnation observing one record,
// including the interval before its transcript metadata has loaded.
func (e External) SameProcessSource(other External) bool {
	return e.Engine == other.Engine && e.ID == other.ID && e.Home == other.Home &&
		e.PID == other.PID && e.ProcessStart == other.ProcessStart && e.recordPath == other.recordPath &&
		(e.Transcript == "" || other.Transcript == "" || e.Transcript == other.Transcript)
}

// ExternalReport is one observation. The counts make a source this build
// cannot read visible instead of silently dropping it.
type ExternalReport struct {
	// Observation orders snapshots built under Live.mu, independent of cold I/O.
	Observation uint64 `json:"-"`
	// Supported is false where processes cannot be listed (only Linux can).
	Supported bool       `json:"supported"`
	Sessions  []External `json:"sessions"`
	// Unrecognized counts Claude registry files whose format this build
	// does not know (a missing pid/sessionId/cwd/kind/procStart, or an
	// unknown kind or status).
	Unrecognized int `json:"unrecognized"`
	// Unbound counts, per engine, live CLI process trees outside Argo whose
	// conversation no evidence proves (for Claude typically a custom
	// CLAUDE_CONFIG_DIR that no profile declares as native_home).
	Unbound map[string]int `json:"unbound,omitempty"`
}

// The process sources; tests replace them with a synthetic table.
var (
	listPIDs        = procid.PIDs
	listPIDsIn      = procid.PIDsBetween
	lastPID         = procid.LastPID
	readProcess     = procid.Read
	exists          = procid.Exists
	startedAt       = procid.Started
	bindSession     = providers.BindManualSession
	processSessions = providers.ProcessSessions
	processEnv      = procid.Env
)

// Live is the long-lived external-session source: the record index plus a
// process table carried between rounds, so a round does not re-read every
// process of a machine with thousands. It is safe for concurrent use; rounds
// build process snapshots one at a time; cold metadata reads may overlap.
type Live struct {
	ix     *Index
	ctx    context.Context
	cancel context.CancelFunc
	calls  sync.WaitGroup
	closed bool
	// Automation observes only native homes explicitly read by this index.
	// The sidebar keeps its broader discovery of outside record files.
	inHomes bool

	mu     sync.Mutex
	argoHC func(hcID, cwd string, shellPID int) bool
	procs  map[int]liveProc
	agents map[int]bool // agent CLI processes seen in the last round
	round  int
	// step is /proc's position-per-pid offset from the last full listing;
	// cursors are LastPID at the previous two rounds, newest first.
	step    int64
	cursors [2]int
	// touched and bound carry a live row's record read and binding between
	// rounds; see touch and bind.
	touched map[string]touchedRecord
	bound   map[string]boundTree
	ended   []Session // the index's recent sessions at the last idle look
	// registry is Claude's registry files as last read.
	registry    map[string]registryFile
	recent      map[sourceKey]External
	recentRound int // latest round that updated recent; prevents out-of-order regression
	// Codex has no Claude-style process registry. Reuse the same bounded,
	// incremental native parser that supplies hand-started terminal state.
	tails providers.ManualTails
}

type touchedRecord struct {
	session Session
	ok      bool
	loading bool
	version uint64
}

type boundTree struct {
	sessions []providers.ManualSession
	at       time.Time
}

type procTermEnv struct {
	inMux  bool
	loomID string
	hcID   string
}

type liveProc struct {
	info       procid.Info
	ok         bool         // false: gone or a zombie when first read
	engine     string       // claude | codex when this process is an agent CLI
	host       string       // lazy display label, scoped to this process incarnation
	termEnv    *procTermEnv // cached launch-time terminal env keys, scoped to this process incarnation
	claudeHome string       // resolved from the process, independent of copied registry files
	// young is until when the process is re-read every round: procYoung
	// after its start.
	young time.Time
}

const (
	// procRotation spreads the re-reading of unchanged processes: each round
	// re-reads one in procRotation of them, so a process that exec'd into an
	// agent CLI long after it started is seen, and one that exited leaves
	// the table, within procRotation rounds (2 min at the expanded group's
	// 5 s).
	procRotation = 24
	// procYoung is how long a process is re-read every round after it
	// started: a fork is usually followed by an exec (or a setuid) within it.
	procYoung = 10 * time.Second
	// recordRotation spreads the two per-row lookups of a live session, once
	// every recordRotation rounds (1 min at 5 s), each row on its own turn:
	// its library entry is looked up again (see touch), and its CLI process
	// tree re-bound. A re-bind reads every open descriptor of the CLI (Codex
	// holds about 90) and the rollout's first record; on the dev machine 22
	// Codex CLIs cost 2.5 ms each. In between the last result stands; a
	// Codex /new is seen within recordRotation rounds.
	recordRotation = 12
)

// NewLive returns a source over ix.
func NewLive(ix *Index) *Live {
	ctx, cancel := context.WithCancel(context.Background())
	return &Live{ix: ix, ctx: ctx, cancel: cancel, procs: map[int]liveProc{}, touched: map[string]touchedRecord{}, bound: map[string]boundTree{}, registry: map[string]registryFile{}}
}

// Close cancels and joins both observations and their native parsers.
func (l *Live) Close() {
	l.cancel()
	l.tails.Close()
	l.mu.Lock()
	l.closed = true
	l.mu.Unlock()
	l.calls.Wait()
}

// NewLiveInHomes keeps foreign copies of a session ID from shadowing a
// configured native home's conversation in an automation observer.
func NewLiveInHomes(ix *Index) *Live {
	l := NewLive(ix)
	l.inHomes = true
	return l
}

// SetArgoHCTerminal configures a predicate reporting whether a live herdr-core
// terminal (identified by HC_TERMINAL_ID, cwd, or shell PID) is already
// displayed as an Argo workspace terminal and should therefore be excluded
// from External Sessions rather than duplicated.
func (l *Live) SetArgoHCTerminal(fn func(hcID, cwd string, shellPID int) bool) {
	l.mu.Lock()
	l.argoHC = fn
	l.mu.Unlock()
}

// turn reports a key's turn of the record rotation in this round.
func (l *Live) turn(key string) bool {
	h := fnv.New32a()
	h.Write([]byte(key))
	return int(h.Sum32()%recordRotation) == l.round%recordRotation
}

// touch finds a live row's library entry. A file the index already holds is
// taken as last read there (looked up again on the file's turn of the record
// rotation); only a file it holds nothing to show for is read, with Touch.
// Reading every live transcript's new bytes each round would cost more than
// the rest of the round together (68 live CLIs on the dev machine: ~20 ms of
// parsing), and only titles would change; the index's own scans bring those.
// In between, the file's mtime still moves Updated. A scan in progress is not
// waited for: the row keeps its last entry, or has none yet.
type touchTask struct {
	engine, id, home, path string
	cached                 bool
	version                uint64
}

// touch reads only the index's published entry while Live.mu is held. A cold
// read is queued for the caller's lock-free phase, not started here: every
// proven registry/process row can be published before titles catch up.
func (l *Live) touch(engine, id, home, path string, used map[string]bool, cold *[]touchTask) (Session, bool, uint64) {
	used[path] = true
	t, cached := l.touched[path]
	if t.loading {
		return t.session, t.ok, t.version
	}
	if !cached || l.turn(path) {
		s, ok, busy := l.ix.peek(path)
		if busy {
			return t.session, t.ok, t.version
		}
		if !ok {
			t.loading = true
			l.touched[path] = t
			*cold = append(*cold, touchTask{engine: engine, id: id, home: home, path: path, cached: cached, version: uint64(l.round)})
			return t.session, t.ok, t.version
		}
		t, cached = touchedRecord{session: s, ok: ok, version: uint64(l.round)}, true
		l.touched[path] = t
	}
	if !cached {
		return Session{}, false, 0
	}
	// Only unscanned writes need an mtime estimate. The index excludes
	// title-only edits from the time of the last conversation activity.
	if info, err := os.Stat(path); err == nil && info.ModTime().After(t.session.record.stamp.ModTime) && info.ModTime().After(t.session.Updated) {
		t.session.Updated = info.ModTime()
	}
	return t.session, t.ok, t.version
}

// finishTouch publishes a cold result into the existing cache. A failed first
// read is retried by the next observation; an earlier good entry is preserved.
func (l *Live) finishTouch(task touchTask, session Session, ok, success bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !success && !task.cached {
		delete(l.touched, task.path)
		return
	}
	t := l.touched[task.path]
	if success {
		t.session, t.ok, t.version = session, ok, task.version
		key := sourceKey{task.engine, task.id, task.home, task.path}
		if row, found := l.recent[key]; ok && session.ID == task.id && found && row.MetadataVersion < task.version {
			row.enrich(session, task.version)
			l.recent[key] = row
		}
	}
	t.loading = false
	l.touched[task.path] = t
}

// bind is providers.BindManualSession for one CLI process tree, reused while
// the tree's processes are the same ones, except on the tree's turn of the
// record rotation. A reused PID must not inherit the old process's session.
func (l *Live) bind(g agentTree, used map[string]bool, claims *claudeClaims) *providers.ManualSession {
	var key strings.Builder
	key.WriteString(g.engine)
	fg := make([]providers.ForegroundProcess, 0, len(g.members))
	for _, p := range g.members {
		fmt.Fprintf(&key, " %d/%s", p.PID, p.Start)
		fg = append(fg, providers.ForegroundProcess{PID: p.PID, PPID: p.PPID, Name: p.Name, Argv: p.Argv, Start: p.Start})
	}
	k := key.String()
	used[k] = true
	b, cached := l.bound[k]
	if !cached || l.turn(k) {
		b = boundTree{}
		if m, ok := bindSession(g.engine, fg); ok {
			b.sessions = []providers.ManualSession{m}
		}
		l.bound[k] = b
	}
	if len(b.sessions) == 0 {
		return nil
	}
	if guess := claims.observe(b.sessions[0], fg); guess != nil {
		return guess
	}
	return &b.sessions[0]
}

// refresh updates the process table. Listing all of /proc costs about as much
// as the rest of a round together (2300 pids: 3 ms idle, 12 ms at load 60), so
// a round lists only the pids allocated since the round before last: Linux
// allocates pids cyclically, LastPID tells where the allocation is, and
// PIDsBetween reads just that range of the directory. The round before last,
// not the last, because a pid is allocated a moment before its process
// appears in /proc. The first round, a wrap of the pid space, or a /proc whose
// positions are not uniform per pid fall back to the full listing.
//
// Of the known processes, young ones are re-read every round, every other
// one on its turn of the rotation; hot pids (registered Claude CLIs and the
// agent processes of the previous round) are in addition checked for still
// existing every round. A process gone at a re-read or check leaves the
// table.
func (l *Live) refresh(now time.Time, hot map[int]bool, c providers.ProcessClassifier) (procTable, bool) {
	last, lastOK := lastPID()
	bound := l.cursors[1]
	full := l.step == 0 || !lastOK || bound == 0 || last < l.cursors[0]
	var fresh []int
	if !full {
		pids, ok := listPIDsIn(bound, last, l.step)
		if ok {
			fresh = pids
		} else {
			full = true
		}
	}
	if full {
		listing, ok := listPIDs()
		if !ok {
			return procTable{}, false
		}
		l.step, fresh = listing.Step, listing.PIDs
		present := make(map[int]bool, len(fresh))
		for _, pid := range fresh {
			present[pid] = true
		}
		for pid := range l.procs {
			if !present[pid] {
				delete(l.procs, pid)
			}
		}
	}
	if lastOK {
		l.cursors = [2]int{last, l.cursors[0]}
	} else {
		l.cursors = [2]int{}
	}

	uid := uint32(os.Getuid())
	// argv is read for a process that may be an agent CLI (or ptyd), again
	// only when its name changed (an exec) or on its rotation turn: reading
	// /proc/<pid>/cmdline takes the target's mm lock, which a busy Node CLI
	// holds often.
	read := func(pid int, cur liveProc, turn bool) liveProc {
		same := false
		p, ok := readProcess(pid, func(p procid.Info) bool {
			same = !turn && cur.ok && cur.info.Argv != nil && p.Start == cur.info.Start && p.Name == cur.info.Name
			return !same && (binname.Is(p.Name) || p.Name == "herdr-core" || p.Name == "hc" || c.MayBeAgent(p.Name) || isShell(p.Name))
		})
		if same {
			p.Argv = cur.info.Argv
		}
		if cur.info.Start != p.Start || cur.info.Name != p.Name {
			cur = liveProc{}
		}
		cur.info, cur.ok, cur.engine = p, ok, ""
		if cur.young.IsZero() {
			// Another user's process has no start to tell its age by; it is
			// re-read on its rotation turn only.
			cur.young = now
			if started, ok := startedAt(p.Start); ok {
				cur.young = started.Add(procYoung)
			}
		}
		if ok && p.UID == uid && c.MayBeAgent(p.Name) {
			if e, _ := c.Engine(providers.ForegroundProcess{PID: p.PID, Name: p.Name, Argv: p.Argv}); e == "claude" || e == "codex" {
				cur.engine = e
			}
		}
		return cur
	}
	added := map[int]bool{}
	for _, pid := range fresh {
		if _, known := l.procs[pid]; !known {
			l.procs[pid] = read(pid, liveProc{}, true)
			added[pid] = true
		}
	}
	for pid, cur := range l.procs {
		turn := pid%procRotation == l.round%procRotation
		if added[pid] || !(hot[pid] || now.Before(cur.young) || turn) {
			continue
		}
		if hot[pid] && !turn && !now.Before(cur.young) {
			// A known CLI: is it still there? Within a rotation its pid
			// cannot be reused (allocation is cyclic over pid_max).
			if !exists(pid) {
				delete(l.procs, pid)
			}
			continue
		}
		if cur = read(pid, cur, turn); !cur.ok {
			delete(l.procs, pid) // exited, or a zombie: not alive either way
			continue
		}
		l.procs[pid] = cur
	}

	var live []procid.Info
	engines := map[int]string{}
	for pid, cur := range l.procs {
		if cur.ok && cur.info.UID == uid {
			live = append(live, cur.info)
			if cur.engine != "" {
				engines[pid] = cur.engine
			}
		}
	}
	t := newProcTable(live)
	t.engines = engines
	return t, true
}

// claudeRegistration is one <home>/sessions/<pid>.json written by Claude Code
// (2.1.289). Pointers tell a missing field from an empty one. The file is not
// a public interface, so every field this code relies on is checked.
type claudeRegistration struct {
	PID             *int    `json:"pid"`
	SessionID       *string `json:"sessionId"`
	CWD             *string `json:"cwd"`
	Kind            *string `json:"kind"`
	ProcStart       *string `json:"procStart"`
	Status          *string `json:"status"`
	WaitingFor      string  `json:"waitingFor"`
	Entrypoint      string  `json:"entrypoint"`
	StartedAt       float64 `json:"startedAt"`
	UpdatedAt       float64 `json:"updatedAt"`
	StatusUpdatedAt float64 `json:"statusUpdatedAt"`
}

// Claude Code's own accepted values (its registry reader drops others).
var (
	claudeKinds    = map[string]bool{"interactive": true, "bg": true, "daemon": true, "daemon-worker": true}
	claudeStatuses = map[string]bool{"busy": true, "shell": true, "idle": true, "waiting": true}
)

type liveClaude struct {
	reg  claudeRegistration
	home string
}

// A peer's registration, open file or verified launch can arrive after a
// /clear inference was cached. Resolve guesses against the entire observation
// without changing the evidence cached for the next one.
type claudeClaims struct {
	owners  []providers.ArgoSession
	guesses []claudeGuess
}

type claudeGuess struct {
	session *providers.ManualSession
	procs   []providers.ForegroundProcess
}

func (c *claudeClaims) register(e liveClaude) {
	c.owners = append(c.owners, providers.ArgoSession{Engine: "claude", ID: *e.reg.SessionID, Home: e.home, CWD: *e.reg.CWD})
}

func (c *claudeClaims) observe(m providers.ManualSession, fg []providers.ForegroundProcess) *providers.ManualSession {
	if owner, ok := m.ClaudeOwner(); ok {
		c.owners = append(c.owners, owner)
	}
	if m.Binding != "new-transcript" {
		return nil
	}
	guess := m
	c.guesses = append(c.guesses, claudeGuess{&guess, fg})
	return &guess
}

func (c *claudeClaims) resolve() {
	for _, g := range c.guesses {
		if g.session.ClaudeTranscriptClaimed(c.owners) {
			*g.session, _ = providers.BindManualSessionWithManaged("claude", g.procs, c.owners...)
		}
	}
}

// A copied profile can include a matching PID and start token. Use the
// process's home when known, retaining registry-only discovery otherwise.
func (l *Live) registeredClaude(table procTable, c liveClaude) (procid.Info, bool) {
	p, ok := table.byPID[*c.reg.PID]
	if !ok || p.Start != *c.reg.ProcStart || table.engines[p.PID] == "codex" {
		return procid.Info{}, false
	}
	cur := l.procs[p.PID]
	if cur.claudeHome == "" {
		cur.claudeHome = providers.ClaudeProcessHome(providers.ForegroundProcess{PID: p.PID, Start: p.Start}, "")
		l.procs[p.PID] = cur
	}
	return p, cur.claudeHome == "" || cur.claudeHome == c.home
}

// registryFile is one registry file as last read, by size and mtime.
type registryFile struct {
	size int64
	mod  time.Time
	reg  claudeRegistration
	ok   bool
}

// readClaudeRegistry reads one home's registry. Entries are returned whether
// or not their process is alive; bad lists the pids of unrecognized files. A
// file whose size and mtime are those cache holds is not read again (Claude
// rewrites its file on every status change), except on the file's turn of
// the record rotation: two rewrites of the same size within one mtime tick
// would otherwise hide the second. cache may be nil.
func readClaudeRegistry(home string, cache map[string]registryFile, used map[string]bool, turn func(string) bool) (entries []liveClaude, bad []int) {
	dir := filepath.Join(home, "sessions")
	names, err := os.ReadDir(dir)
	if err != nil {
		return nil, nil
	}
	for _, e := range names {
		name := e.Name()
		stem, ok := strings.CutSuffix(name, ".json")
		if !ok || e.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(stem)
		if err != nil || strconv.Itoa(pid) != stem {
			continue // Claude Code itself only reads canonical <pid>.json
		}
		path := filepath.Join(dir, name)
		info, err := e.Info()
		if err != nil {
			continue // removed between list and stat: the process exited
		}
		f, cached := cache[path]
		if !cached || f.size != info.Size() || !f.mod.Equal(info.ModTime()) || turn(path) {
			r, ok, err := readClaudeRegistration(path, pid)
			if err != nil {
				continue
			}
			f = registryFile{size: info.Size(), mod: info.ModTime(), reg: r, ok: ok}
			if cache != nil {
				cache[path] = f
			}
		}
		if used != nil {
			used[path] = true
		}
		if !f.ok {
			bad = append(bad, pid)
			continue
		}
		entries = append(entries, liveClaude{reg: f.reg, home: home})
	}
	return entries, bad
}

// Both the incremental observer and final delivery read the same native
// registry schema. Final delivery deliberately bypasses the observer cache.
func readClaudeRegistration(path string, pid int) (r claudeRegistration, ok bool, err error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return r, false, err
	}
	ok = json.Unmarshal(b, &r) == nil && validRegistration(r, pid)
	return r, ok, nil
}

// CurrentStatus reads only the bound process's own native registry record.
// An absent registry allows older FD-bound CLIs; a present but unprovable record
// refuses delivery rather than treating it as an idle conversation.
func CurrentStatus(s Session, pid int, start string) (string, time.Time, error) {
	if s.Engine != "claude" {
		return "", time.Time{}, nil
	}
	// A relative CLAUDE_CONFIG_DIR belongs to the process, not a candidate
	// transcript which could come from a different checkout.
	home := providers.ClaudeProcessHome(providers.ForegroundProcess{PID: pid, Start: start}, "")
	if home == "" {
		return "", time.Time{}, errors.New("无法核实原生会话登记来源")
	}
	r, ok, err := readClaudeRegistration(filepath.Join(home, "sessions", strconv.Itoa(pid)+".json"), pid)
	if errors.Is(err, os.ErrNotExist) {
		return "", time.Time{}, nil
	}
	if err != nil {
		return "", time.Time{}, err
	}
	// A registration can appear between binding the descriptor and this
	// final check. Its status belongs only to the registered native home.
	boundHome := s.Home
	if boundHome == "" {
		boundHome = providers.TranscriptHome(s.Engine, s.Transcript)
	}
	if boundHome != "" && boundHome != home && !providers.SameSessionDir(boundHome, home) {
		return "", time.Time{}, ErrSourceChanged
	}
	if !ok || *r.ProcStart != start || *r.SessionID != s.ID || !providers.SameSessionDir(*r.CWD, s.CWD) || procid.Start(pid) != start {
		return "", time.Time{}, errors.New("原生会话登记已变化，无法确认当前状态")
	}
	status := ""
	if r.Status != nil {
		status = *r.Status
	}
	return status, millis(r.StatusUpdatedAt), nil
}

func validRegistration(r claudeRegistration, pid int) bool {
	if r.PID == nil || *r.PID != pid || r.SessionID == nil || !safeID(*r.SessionID) ||
		r.CWD == nil || !filepath.IsAbs(*r.CWD) || r.Kind == nil || !claudeKinds[*r.Kind] ||
		r.ProcStart == nil || *r.ProcStart == "" {
		return false
	}
	return r.Status == nil || claudeStatuses[*r.Status]
}

func millis(v float64) time.Time {
	if v <= 0 {
		return time.Time{}
	}
	return time.UnixMilli(int64(v))
}

type sessionKey struct{ engine, id string }

func cloneExternalReport(rep ExternalReport) ExternalReport {
	out := rep
	out.Sessions = append([]External(nil), rep.Sessions...)
	if rep.Unbound != nil {
		out.Unbound = make(map[string]int, len(rep.Unbound))
		for engine, count := range rep.Unbound {
			out.Unbound[engine] = count
		}
	}
	return out
}

// EnrichFrom merges only newer metadata for the same proven process/session.
// State and episode identity always belong to the receiving observation.
func (rep ExternalReport) EnrichFrom(older ExternalReport) ExternalReport {
	rep = cloneExternalReport(rep)
	for i := range rep.Sessions {
		e := &rep.Sessions[i]
		for _, s := range older.Sessions {
			if s.MetadataVersion <= e.MetadataVersion || !e.SameProcessSource(s) {
				continue
			}
			record, _ := s.RecordCandidate()
			e.enrich(record, s.MetadataVersion)
		}
	}
	return rep
}

// External observes the conversations outside Argo. owned lists the native
// sessions Argo itself owns (providers.ArgoSessions): an active owner hides a
// live row, any owner hides an ended one. Ended rows come from the index as
// it was last scanned; this call never lists a record directory. A CLI that
// loomd started (startedByArgo) is not external, nor one in the foreground of
// an Argo terminal: the sidebar already shows it as that terminal's agent.
//
// The optional publish callback runs after all registry/process-proven rows
// are built, before any cold Touch. Cold enrichment then runs sequentially
// without Live.mu, so other observations can still return their known rows.
func (l *Live) External(ctx context.Context, owned []providers.ArgoSession, now time.Time, publish ...func(ExternalReport)) (ExternalReport, error) {
	parentCtx := ctx
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(l.ctx, cancel)
	defer func() { stop(); cancel() }()
	l.mu.Lock()
	if err := ctx.Err(); err != nil {
		l.mu.Unlock()
		return ExternalReport{}, err
	}
	if l.closed || l.ctx.Err() != nil {
		l.mu.Unlock()
		return ExternalReport{}, context.Canceled
	}
	l.calls.Add(1)
	defer l.calls.Done()
	l.round++
	round := l.round
	ix := l.ix
	argoHC := l.argoHC
	rep := ExternalReport{Observation: uint64(round), Sessions: []External{}}
	ix.mu.Lock()
	claudeHomes, codexHomes := ix.homes()
	ix.mu.Unlock()
	type registry struct {
		home    string
		entries []liveClaude
		bad     []int
	}
	var registries []registry
	hot := map[int]bool{}
	registryNow := map[string]bool{}
	touchedNow, boundNow := map[string]bool{}, map[string]bool{}
	locked := true
	unlock := func() {
		if !locked {
			return
		}
		for k := range l.registry {
			if !registryNow[k] {
				delete(l.registry, k)
			}
		}
		for k := range l.touched {
			if !touchedNow[k] && !l.touched[k].loading {
				delete(l.touched, k)
			}
		}
		for k := range l.bound {
			if !boundNow[k] {
				delete(l.bound, k)
			}
		}
		l.mu.Unlock()
		locked = false
	}
	var cold []touchTask
	coldDone := 0
	// Register cold cleanup before defer unlock() so unlock runs first (LIFO)
	// and l.mu is never held when finishTouch acquires it.
	defer func() {
		for _, pending := range cold[coldDone:] {
			l.finishTouch(pending, Session{}, false, false)
		}
	}()
	defer unlock()
	for _, home := range claudeHomes {
		entries, bad := readClaudeRegistry(home, l.registry, registryNow, l.turn)
		registries = append(registries, registry{home, entries, bad})
		for _, c := range entries {
			hot[*c.reg.PID] = true
		}
		for _, pid := range bad {
			hot[pid] = true
		}
	}
	for pid := range l.agents {
		hot[pid] = true
	}
	classify := providers.NewProcessClassifier()
	table, ok := l.refresh(now, hot, classify)
	if !ok {
		return rep, fmt.Errorf("无法读取进程列表，请稍后重试")
	}
	rep.Supported = true
	owners := make(map[sessionKey][]providers.ArgoSession)
	for _, o := range owned {
		k := sessionKey{o.Engine, o.ID}
		owners[k] = append(owners[k], o)
	}

	// A workspace job can also appear via the recent index or a prior
	// observation. Exclude only its own source and launch directory.
	inWorkspace := map[sourceKey]string{}
	isOwned := func(e External, live bool) bool {
		if !live {
			if dir, ok := inWorkspace[e.sourceKey()]; ok && matchesLaunchCWD(e.CWD, dir) {
				return true
			}
		}
		for _, o := range owners[sessionKey{e.Engine, e.ID}] {
			if live && !o.Active {
				continue
			}
			if o.MatchesHome(e.Home) && o.MatchesRecord(e.Transcript, e.CWD) {
				return true
			}
		}
		return false
	}

	type hostTask struct {
		row        int
		proc       procid.Info
		engine     string
		entrypoint string
	}
	var needHosts []hostTask
	seen := map[sourceKey]bool{}
	add := func(e External) (int, bool) {
		if l.inHomes && e.Live {
			homes := claudeHomes
			if e.Engine == "codex" {
				homes = codexHomes
			}
			if !slices.Contains(homes, e.Home) {
				return -1, false
			}
		}
		k := e.sourceKey()
		if seen[k] || isOwned(e, e.Live) {
			return -1, false
		}
		seen[k] = true
		row := len(rep.Sessions)
		if e.Live {
			p := table.byPID[e.PID]
			e.ProcessStart = p.Start
			cur := l.procs[e.PID]
			if cur.host != "" {
				e.Host = cur.host
			} else {
				needHosts = append(needHosts, hostTask{row: row, proc: p, engine: e.Engine, entrypoint: e.Entrypoint})
			}
		}
		rep.Sessions = append(rep.Sessions, e)
		return row, true
	}

	// 1. Claude's registry: the CLI's own record of its live sessions.
	registered := map[int]bool{}
	claims := claudeClaims{owners: slices.Clip(owned)}
	for _, reg := range registries {
		home, entries, bad := reg.home, reg.entries, reg.bad
		rep.Unrecognized += len(bad)
		for _, pid := range bad {
			// Counted once, as unrecognized, not again as an unbound process.
			if _, alive := table.byPID[pid]; alive {
				registered[pid] = true
			}
		}
		for _, c := range entries {
			r := c.reg
			p, ok := l.registeredClaude(table, c)
			if !ok {
				continue
			}
			registered[p.PID] = true
			claims.register(c)
			if *r.Kind != "interactive" || table.startedByArgo(p) {
				continue // --bg jobs are Argo's background group
			}
			e := External{
				Engine: "claude", CLI: table.cliOf(p, "claude", classify), ID: *r.SessionID, CWD: *r.CWD, Live: true, Evidence: "claude-registry",
				PID: p.PID, ProcessStart: p.Start, WaitingFor: r.WaitingFor, StatusAt: millis(r.StatusUpdatedAt),
				Entrypoint: r.Entrypoint, Created: millis(r.StartedAt), Updated: millis(r.UpdatedAt), Home: home,
			}
			if r.Status != nil {
				e.Status = *r.Status
			}
			if e.Status != "waiting" {
				e.WaitingFor = ""
			}
			// Claude writes the transcript under the launch cwd's project
			// directory; a session that has not written yet has none.
			path := filepath.Join(home, "projects", providers.ClaudeProjectPath(e.CWD), e.ID+".jsonl")
			e.recordPath = path
			if table.inArgoTerminal(p, func() string { return e.CWD }, argoHC, l.termEnvOf) {
				inWorkspace[e.sourceKey()] = e.CWD
				continue
			}
			if row, ok := add(e); ok {
				if s, ok, version := l.touch("claude", e.ID, home, path, touchedNow, &cold); ok && s.ID == e.ID {
					rep.Sessions[row].enrich(s, version)
				}
			}
		}
	}

	// 2. Every other agent CLI process tree, bound only by its own evidence.
	spelled := map[string]string{} // indexedPath's resolved homes, this round
	trees := table.agentTrees()
	type observedTree struct {
		group   agentTree
		session *providers.ManualSession
	}
	observed := make([]observedTree, 0, len(trees))
	l.agents = map[int]bool{}
	for _, group := range trees {
		for _, p := range group.members {
			l.agents[p.PID] = true
		}
		if !group.registered(registered) && !table.startedByArgo(group.top) {
			observed = append(observed, observedTree{group, l.bind(group, boundNow, &claims)})
		}
	}
	claims.resolve()
	var codexStates []struct {
		row     int
		session providers.ManualSession
	}
	for _, obs := range observed {
		group, m := obs.group, obs.session
		if m == nil || !safeID(m.ID) {
			if !group.interactive() || table.inArgoTerminal(group.top, func() string { return procid.Cwd(group.top.PID) }, argoHC, l.termEnvOf) {
				continue
			}
			if rep.Unbound == nil {
				rep.Unbound = map[string]int{}
			}
			rep.Unbound[group.engine]++
			continue
		}
		// The wrapper names the command. The process holding the record
		// supplies the identity verified again when sending input.
		e := External{Engine: m.Engine, CLI: table.cliOf(group.top, m.Engine, classify), ID: m.ID, CWD: m.CWD, Live: true, Evidence: m.Binding, PID: m.PID}
		var touchHome, touchPath string
		if home := recordHome(m.Engine, m.Transcript); home != "" {
			homes := claudeHomes
			if m.Engine == "codex" {
				homes = codexHomes
			}
			home, path := indexedPath(homes, home, m.Transcript, spelled)
			e.Home, e.Transcript, e.recordPath = home, path, path
			touchHome, touchPath = home, path
		} else {
			e.Transcript = m.Transcript
		}
		if table.inArgoTerminal(table.byPID[m.PID], func() string { return m.CWD }, argoHC, l.termEnvOf) {
			inWorkspace[e.sourceKey()] = e.CWD
			continue
		}
		if row, ok := add(e); ok {
			if touchPath != "" {
				if s, ok, version := l.touch(m.Engine, m.ID, touchHome, touchPath, touchedNow, &cold); ok && s.ID == m.ID {
					rep.Sessions[row].enrich(s, version)
				}
			}
			if m.Engine == "codex" {
				codexStates = append(codexStates, struct {
					row     int
					session providers.ManualSession
				}{row, *m})
			}
		}
	}
	// 3. Recently ended, from the index's published state; the last round's
	// while a scan holds it.
	if recent, busy := ix.recent(now.Add(-RecentlyEnded)); !busy {
		l.ended = recent
	}
	for _, s := range l.ended {
		if now.Sub(s.Updated) > RecentlyEnded {
			continue
		}
		add(External{
			Engine: s.Engine, CLI: s.Engine, ID: s.ID, Title: s.Title, CWD: s.CWD, Evidence: "transcript",
			Created: s.Created, Updated: s.Updated, Home: s.Home, Transcript: s.Transcript, record: s.record,
		})
	}

	// Run potentially slow host resolution (tmux subprocesses) and warm Codex
	// transcript tail reads without holding Live.mu so concurrent observers are
	// never blocked on I/O.
	type resolvedHost struct {
		pid   int
		start string
		host  string
	}
	var resolvedHosts []resolvedHost
	if len(needHosts) > 0 || len(codexStates) > 0 {
		unlock()
		for _, h := range needHosts {
			if err := ctx.Err(); err != nil {
				return ExternalReport{}, err
			}
			host := table.hostOf(ctx, h.proc, h.engine, h.entrypoint)
			rep.Sessions[h.row].Host = host
			if host != "" {
				resolvedHosts = append(resolvedHosts, resolvedHost{pid: h.proc.PID, start: h.proc.Start, host: host})
			}
		}
		// Project ready native state before publication. Cold native parsers have
		// their own bounded owner and do not block the first observation.
		for _, st := range codexStates {
			if err := ctx.Err(); err != nil {
				return ExternalReport{}, err
			}
			if snap, ready := l.tails.SnapshotContext(parentCtx, st.session); ready && len(snap.Agents) > 0 {
				projectExternalCodexStatus(&rep.Sessions[st.row], snap, now)
			}
		}
		l.mu.Lock()
		for _, rh := range resolvedHosts {
			if cur, ok := l.procs[rh.pid]; ok && cur.info.Start == rh.start && cur.host == "" {
				cur.host = rh.host
				l.procs[rh.pid] = cur
			}
		}
		l.mergeRecentLocked(&rep, round, now, table, isOwned)
		l.mu.Unlock()
	} else {
		l.mergeRecentLocked(&rep, round, now, table, isOwned)
		unlock()
	}
	sortSessions := func() {
		sort.SliceStable(rep.Sessions, func(i, j int) bool {
			a, b := rep.Sessions[i], rep.Sessions[j]
			if a.Live != b.Live {
				return a.Live
			}
			if !a.Updated.Equal(b.Updated) {
				return a.Updated.After(b.Updated)
			}
			if a.Engine != b.Engine {
				return a.Engine < b.Engine
			}
			if a.ID != b.ID {
				return a.ID < b.ID
			}
			if a.Home != b.Home {
				return a.Home < b.Home
			}
			return a.sourceKey().transcript < b.sourceKey().transcript
		})
	}
	sortSessions()
	if len(publish) > 0 && publish[0] != nil {
		publish[0](cloneExternalReport(rep))
	}
	for _, task := range cold {
		s, ok, err := ix.Touch(ctx, task.engine, task.home, task.path)
		if ctxErr := ctx.Err(); ctxErr != nil {
			return rep, ctxErr
		}
		if closeErr := l.ctx.Err(); closeErr != nil {
			return rep, closeErr
		}
		if err != nil {
			l.finishTouch(task, Session{}, false, false)
			coldDone++
			continue
		}
		l.finishTouch(task, s, ok, true)
		coldDone++
		if ok && s.ID == task.id {
			for row := range rep.Sessions {
				if e := &rep.Sessions[row]; e.Engine == task.engine && e.ID == task.id && e.Home == task.home && e.recordPath == task.path {
					e.enrich(s, task.version)
				}
			}
		}
	}
	sortSessions()
	if err := ctx.Err(); err != nil {
		return rep, err
	}
	if err := l.ctx.Err(); err != nil {
		return rep, err
	}
	return rep, nil
}

func matchesLaunchCWD(observed, launch string) bool {
	return observed == "" || observed == launch || providers.SameSessionDir(observed, launch)
}

// enrich fills a live row from its index entry: the library's title and the
// record times.
func (e *External) enrich(s Session, version uint64) {
	// Registry paths are predicted from a lossy project name. A different
	// launch cwd can encode to the same directory, even for the same ID.
	if e.Evidence == "claude-registry" && !matchesLaunchCWD(s.CWD, e.CWD) {
		return
	}
	e.Title, e.Transcript, e.record, e.MetadataVersion = s.Title, s.Transcript, s.record, version
	if e.CWD == "" {
		e.CWD = s.CWD
	}
	if !s.Created.IsZero() && (e.Created.IsZero() || s.Created.Before(e.Created)) {
		e.Created = s.Created
	}
	if s.Updated.After(e.Updated) {
		e.Updated = s.Updated
	}
}

// recordHome is the native home a record file belongs to: <home>/projects/
// <dir>/<id>.jsonl for Claude, <home>/sessions/…/<file>.jsonl for Codex.
func recordHome(engine, path string) string {
	if home := providers.TranscriptHome(engine, path); recordOf(engine, home, path) {
		return home
	}
	return ""
}

// indexedPath spells a record path the way the index does. An open
// descriptor names the resolved file (/real/home/u/.codex/...), while the
// index lists its homes as configured (/home/u/.codex, a symlink); without
// this the same transcript would be read again, from its first byte, under a
// second key. A home of none of the index's homes is kept as it is.
// resolved memoizes EvalSymlinks per home for one round.
func indexedPath(homes []string, home, path string, resolved map[string]string) (string, string) {
	realOf := func(dir string) string {
		r, ok := resolved[dir]
		if !ok {
			r, _ = filepath.EvalSymlinks(dir) // "" when it cannot be resolved
			resolved[dir] = r
		}
		return r
	}
	real := realOf(home)
	rel, err := filepath.Rel(home, path)
	if real == "" || err != nil {
		return home, path
	}
	for _, h := range homes {
		if h == home {
			return home, path
		}
		if realOf(h) == real {
			return h, filepath.Join(h, rel)
		}
	}
	return home, path
}

type procTable struct {
	byPID    map[int]procid.Info
	children map[int][]int
	engines  map[int]string // pid → claude | codex, for agent CLI processes
}

// Return the direct parent even at a session boundary so a launcher or
// PTY holder can identify its child. Only follow ancestors in this terminal.
func (t procTable) terminalParent(p procid.Info) (procid.Info, bool) {
	parent, ok := t.byPID[p.PPID]
	if !ok || parent.PID == p.PID {
		return procid.Info{}, false
	}
	name := strings.ToLower(parent.Name)
	mux := strings.HasPrefix(name, "tmux") || name == "screen" || strings.HasPrefix(name, "screen-")
	same := p.Session == 0 || parent.Session == 0 || p.Session == parent.Session
	return parent, same && !mux
}

func newProcTable(procs []procid.Info) procTable {
	t := procTable{byPID: make(map[int]procid.Info, len(procs)), children: map[int][]int{}}
	for _, p := range procs {
		t.byPID[p.PID] = p
	}
	for _, p := range procs {
		if _, ok := t.terminalParent(p); ok {
			t.children[p.PPID] = append(t.children[p.PPID], p.PID)
		}
	}
	return t
}

// projectExternalCodexStatus projects multi-agent Codex status (lead + any
// discovered subagents) onto an External session row via state.Of.
func projectExternalCodexStatus(e *External, snap model.Snapshot, now time.Time) {
	if len(snap.Agents) == 0 {
		return
	}
	lead := snap.Agents[0]
	res := state.Of(snap, time.Time{}, now)
	switch res.State {
	case state.Waiting:
		var ask *model.Ask
		for i := range snap.Agents {
			a := &snap.Agents[i]
			if a.OwnsRunner() || a.Ask == nil || a.Status.Ended() || a.Ask.At.IsZero() {
				continue
			}
			if ask == nil || a.Ask.At.Before(ask.At) {
				ask = a.Ask
			}
		}
		if ask != nil {
			e.Status, e.WaitingFor, e.StatusAt = "waiting", ask.Text, ask.At
		}
	case state.Working:
		e.Status = "busy"
		e.StatusAt = res.At
	case state.Done, state.Error:
		e.StatusAt = lead.StatusAt
		if lead.Status == model.Done || lead.Status.Ended() {
			e.Status = "idle"
		}
	}
}

// mergeRecentLocked merges process-proven live rows and recently-ended
// transitions into l.recent under l.mu, guarded by round monotonicity so
// overlapping External calls never regress l.recent.
func (l *Live) mergeRecentLocked(rep *ExternalReport, round int, now time.Time, table procTable, isOwned func(External, bool) bool) {
	if l.recent == nil {
		l.recent = map[sourceKey]External{}
	}
	liveNow := make(map[sourceKey]bool, len(rep.Sessions))
	if round > l.recentRound {
		l.recentRound = round
		for _, row := range rep.Sessions {
			if row.Live {
				key := row.sourceKey()
				liveNow[key] = true
				l.recent[key] = row
			}
		}
		for key, old := range l.recent {
			if isOwned(old, false) {
				delete(l.recent, key)
				continue
			} // resumed/adopted by Argo
			if liveNow[key] {
				continue
			}
			if old.EndedAt.IsZero() {
				if current, alive := table.byPID[old.PID]; alive && current.Start == old.ProcessStart {
					// /clear or rebinding in a still-running CLI is not a process exit.
					delete(l.recent, key)
					continue
				}
				old.EndedAt = now
				old.Live = false
				old.PID = 0
				l.recent[key] = old
			}
			if now.Sub(old.EndedAt) > RecentlyEnded {
				delete(l.recent, key)
				continue
			}
			// Keep the actual CLI/home/record identity, even if the library's last
			// scan did not include this file or it was idle longer than 30 minutes.
			if i := slices.IndexFunc(rep.Sessions, func(r External) bool { return r.sourceKey() == key }); i >= 0 {
				// A final rename may have reached the index after the last
				// live observation. Keep the observed exit for that same file.
				indexed := rep.Sessions[i]
				if indexed.Title != old.Title && indexed.record.stamp.Identity == old.record.stamp.Identity {
					s, _ := indexed.RecordCandidate()
					old.enrich(s, uint64(round))
					l.recent[key] = old
				}
				rep.Sessions[i] = old
			} else {
				rep.Sessions = append(rep.Sessions, old)
			}
		}
		return
	}
	// A newer round already committed to l.recent; keep l.recent untouched and
	// merge only already-ended rows for this older observation.
	for _, row := range rep.Sessions {
		if row.Live {
			liveNow[row.sourceKey()] = true
		}
	}
	for key, old := range l.recent {
		if isOwned(old, false) || liveNow[key] || old.EndedAt.IsZero() || now.Sub(old.EndedAt) > RecentlyEnded {
			continue
		}
		if i := slices.IndexFunc(rep.Sessions, func(r External) bool { return r.sourceKey() == key }); i >= 0 {
			rep.Sessions[i] = old
		} else {
			rep.Sessions = append(rep.Sessions, old)
		}
	}
}

// isPtyd recognises Argo's terminal daemon (`loomd ptyd`, internal/ptyd).
func isPtyd(p procid.Info) bool {
	return binname.Is(p.Name) && len(p.Argv) == 2 && p.Argv[1] == "ptyd"
}

func isHerdrHolder(p procid.Info) bool {
	return p.Name == "herdr-core" || p.Name == "hc"
}

func readProcTermEnv(p procid.Info) (procTermEnv, bool) {
	env, ok := processEnv(p.PID, p.Start, "LOOM_TERMINAL_ID", "HC_TERMINAL_ID", "HERDR_PANE_ID", "TMUX", "STY")
	if !ok {
		return procTermEnv{}, false
	}
	return procTermEnv{
		inMux:  env["TMUX"] != "" || env["STY"] != "" || env["HERDR_PANE_ID"] != "",
		loomID: env["LOOM_TERMINAL_ID"],
		hcID:   env["HC_TERMINAL_ID"],
	}, true
}

// termEnvOf returns launch-time terminal environment keys for p, cached per
// process incarnation under l.mu. Failed reads (!ok) are not cached so
// transient execve/read races recover on the next round.
func (l *Live) termEnvOf(p procid.Info) (procTermEnv, bool) {
	cur, known := l.procs[p.PID]
	if known && cur.termEnv != nil && cur.info.Start == p.Start && cur.info.Name == p.Name {
		return *cur.termEnv, true
	}
	te, ok := readProcTermEnv(p)
	if !ok {
		return procTermEnv{}, false
	}
	if known && cur.info.Start == p.Start && cur.info.Name == p.Name {
		cached := te
		cur.termEnv = &cached
		l.procs[p.PID] = cur
	}
	return te, true
}

// inArgoTerminal reports a process in the foreground job of a terminal shown
// in an Argo workspace: either a ptyd child, an Argo-created terminal running
// on herdr-core (LOOM_TERMINAL_ID), or an unowned herdr-core terminal
// (HC_TERMINAL_ID) matched to an Argo workspace via argoHC. A background job
// of the same terminal, or a herdr-core session outside Argo workspaces, stays
// external.
func (t procTable) inArgoTerminal(p procid.Info, cwdOf func() string, argoHC func(hcID, cwd string, shellPID int) bool, envOf func(procid.Info) (procTermEnv, bool)) bool {
	if p.TPGID <= 0 || p.PGID != p.TPGID {
		return false
	}
	shellPID := 0
	if p.PID == p.Session {
		shellPID = p.PID
	}
	cur := p
	for depth := 0; depth < 64; depth++ {
		parent, follow := t.terminalParent(cur)
		if parent.PID == 0 {
			break
		}
		if isPtyd(parent) {
			return cur.Session == p.Session
		}
		if isHerdrHolder(parent) {
			if cur.Session != 0 && p.Session != 0 && cur.Session != p.Session {
				return false
			}
			shellPID = cur.PID
			break
		}
		if cur.PID == p.Session && shellPID == 0 {
			shellPID = cur.PID
		}
		if !follow {
			return false
		}
		cur = parent
	}
	if envOf == nil {
		envOf = readProcTermEnv
	}
	te, ok := envOf(p)
	if !ok || te.inMux {
		return false
	}
	if te.loomID != "" {
		return true
	}
	if te.hcID != "" && argoHC != nil {
		cwd := ""
		if cwdOf != nil {
			cwd = cwdOf()
		}
		return argoHC(te.hcID, cwd, shellPID)
	}
	return false
}

// cliOf names the CLI p runs as (FT113-01), from argv only: the wrapper that
// started it when its parent is a known CLI of the same engine (wrapper
// scripts run claude without exec, so the script stays its parent); else a
// known CLI named in its --settings path (a wrapper that exec'd claude with
// a settings file of its own, e.g. /run/user/1001/mycli/settings.X.json);
// else p's own CLI name; else the engine.
func (t procTable) cliOf(p procid.Info, engine string, c providers.ProcessClassifier) string {
	if parent, ok := t.terminalParent(p); ok {
		if e, name := c.Engine(providers.ForegroundProcess{PID: parent.PID, Name: parent.Name, Argv: parent.Argv}); e == engine && name != "" {
			return name
		}
	}
	if name := settingsCLI(p.Argv, engine, c); name != "" {
		return name
	}
	if e, name := c.Engine(providers.ForegroundProcess{PID: p.PID, Name: p.Name, Argv: p.Argv}); e == engine && name != "" {
		return name
	}
	return engine
}

// settingsCLI is the known CLI of engine that a --settings path names: a
// word of the file name or of its directory's name, the file first. Words
// split at punctuation; a hyphenated command (my-cli) matches whole.
func settingsCLI(argv []string, engine string, c providers.ProcessClassifier) string {
	path := ""
	for i, a := range argv {
		if a == "--settings" && i+1 < len(argv) {
			path = argv[i+1]
		} else if v, ok := strings.CutPrefix(a, "--settings="); ok {
			path = v
		}
	}
	if path == "" {
		return ""
	}
	for _, name := range []string{filepath.Base(path), filepath.Base(filepath.Dir(path))} {
		words := strings.FieldsFunc(name, func(r rune) bool {
			return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_')
		})
		for _, w := range words {
			for _, part := range append([]string{w}, strings.FieldsFunc(w, func(r rune) bool { return r == '-' || r == '_' })...) {
				if c.Known(part, engine) {
					return part
				}
			}
		}
	}
	return ""
}

// startedByArgo reports a CLI that loomd itself started: its nearest ancestor
// that is a loomd process or an agent CLI is a loomd other than ptyd (an
// Argo run's wrapper, a task runner, serve's own `claude agents --json`).
// A CLI started by another agent CLI, or by a shell in an Argo terminal, is
// not; for the terminal, inArgoTerminal decides.
func (t procTable) startedByArgo(p procid.Info) bool {
	cur := p
	for depth := 0; depth < 64; depth++ {
		parent, follow := t.terminalParent(cur)
		if binname.Is(parent.Name) {
			return !isPtyd(parent)
		}
		if !follow || t.engines[parent.PID] != "" {
			return false
		}
		cur = parent
	}
	return false
}

// agentTree is one CLI: the topmost process of an engine and every process of
// the same engine below it (a node/shell wrapper and the CLI it runs).
type agentTree struct {
	engine  string
	top     procid.Info
	members []procid.Info
}

func (g agentTree) registered(pids map[int]bool) bool {
	for _, p := range g.members {
		if pids[p.PID] {
			return true
		}
	}
	return false
}

func (t procTable) agentTrees() []agentTree {
	engineOf := t.engines
	var out []agentTree
	for pid, engine := range engineOf {
		if t.underSameEngine(pid, engine, engineOf) {
			continue
		}
		g := agentTree{engine: engine, top: t.byPID[pid]}
		queue := []int{pid}
		for len(queue) > 0 {
			cur := queue[0]
			queue = queue[1:]
			if engineOf[cur] == engine {
				g.members = append(g.members, t.byPID[cur])
			}
			queue = append(queue, t.children[cur]...)
		}
		sort.Slice(g.members, func(i, j int) bool { return g.members[i].PID < g.members[j].PID })
		out = append(out, g)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].top.PID < out[j].top.PID })
	return out
}

func (t procTable) underSameEngine(pid int, engine string, engineOf map[int]string) bool {
	cur := t.byPID[pid]
	for depth := 0; depth < 64; depth++ {
		parent, ok := t.terminalParent(cur)
		if !ok {
			return false
		}
		if engineOf[parent.PID] == engine {
			return true
		}
		cur = parent
	}
	return false
}

// LiveSession identifies a native Claude/Codex session that has a live CLI
// process running right now. Home is the session's native config directory
// when known, or "" when unresolved.
type LiveSession struct {
	Engine string
	ID     string
	Home   string
}

const liveSessionsCacheTTL = time.Second

func (ix *Index) liveNow() time.Time {
	if ix.opts.Now != nil {
		return ix.opts.Now()
	}
	return time.Now()
}

// LiveSessions returns all native Claude/Codex sessions backed by a live CLI
// process right now, reusing a persistent incremental Live process table with a
// brief TTL snapshot cache without holding ix.mu during /proc reads.
func (ix *Index) LiveSessions() []LiveSession {
	if ix == nil {
		return nil
	}
	ix.mu.Lock()
	claudeHomes, codexHomes := ix.homes()
	ix.mu.Unlock()

	now := ix.liveNow()
	ix.liveMu.Lock()
	defer ix.liveMu.Unlock()

	if !ix.liveCacheAt.IsZero() && !now.Before(ix.liveCacheAt) && now.Sub(ix.liveCacheAt) < liveSessionsCacheTTL &&
		slices.Equal(ix.liveCacheClaude, claudeHomes) && slices.Equal(ix.liveCacheCodex, codexHomes) {
		return slices.Clone(ix.liveCache)
	}

	const (
		liveSessionsBoundTTL         = 10 * time.Second
		liveSessionsNegativeBoundTTL = 5 * time.Second
	)
	liveSessionsIncrementalWindow := perfmode.Pick(30*time.Minute, 30*time.Second)
	if ix.live == nil || ix.liveCacheAt.IsZero() || now.Before(ix.liveCacheAt) || now.Sub(ix.liveCacheAt) > liveSessionsIncrementalWindow {
		if ix.live != nil {
			ix.live.Close()
		}
		ix.live = NewLive(ix)
		ix.liveCacheAt = time.Time{}
	}
	l := ix.live
	l.round++

	type registry struct {
		home    string
		entries []liveClaude
	}
	var registries []registry
	hot := map[int]bool{}
	registryNow := map[string]bool{}
	boundNow := map[string]bool{}
	for _, home := range claudeHomes {
		entries, bad := readClaudeRegistry(home, l.registry, registryNow, l.turn)
		registries = append(registries, registry{home: home, entries: entries})
		for _, c := range entries {
			hot[*c.reg.PID] = true
		}
		for _, pid := range bad {
			hot[pid] = true
		}
	}
	for pid := range l.agents {
		hot[pid] = true
	}

	c := providers.NewProcessClassifier()
	table, ok := l.refresh(now, hot, c)
	for k := range l.registry {
		if !registryNow[k] {
			delete(l.registry, k)
		}
	}
	if !ok {
		return nil
	}

	var out []LiveSession
	seen := map[LiveSession]bool{}
	add := func(engine, id, home string) {
		if engine == "" || id == "" {
			return
		}
		ls := LiveSession{Engine: engine, ID: id, Home: home}
		if seen[ls] {
			return
		}
		seen[ls] = true
		out = append(out, ls)
	}

	// Step A: Claude <home>/sessions/<pid>.json registries.
	registered := map[int]bool{}
	var claims claudeClaims
	for _, reg := range registries {
		for _, e := range reg.entries {
			r := e.reg
			p, ok := l.registeredClaude(table, e)
			if !ok {
				continue
			}
			registered[p.PID] = true
			claims.register(e)
			add("claude", *r.SessionID, reg.home)
		}
	}

	// Step B: Cache all bound records per process, including more than
	// one open rollout while the CLI is changing sessions.
	spelled := map[string]string{}
	addRecord := func(m providers.ManualSession, p procid.Info) {
		if safeID(m.ID) {
			add(m.Engine, m.ID, resolveLiveSessionHome(m, p, claudeHomes, codexHomes, spelled))
		}
	}
	trees := table.agentTrees()
	l.agents = map[int]bool{}
	for _, g := range trees {
		for _, p := range g.members {
			l.agents[p.PID] = true
		}
	}
	for _, g := range trees {
		for _, p := range g.members {
			if registered[p.PID] {
				continue
			}
			k := fmt.Sprintf("%s %d %s", g.engine, p.PID, p.Start)
			boundNow[k] = true
			b, cached := l.bound[k]
			ttl := liveSessionsBoundTTL
			if cached && len(b.sessions) == 0 {
				ttl = liveSessionsNegativeBoundTTL
			}
			fg := providers.ForegroundProcess{PID: p.PID, Name: p.Name, Argv: p.Argv, Start: p.Start}
			if !cached || l.turn(k) || b.at.IsZero() || now.Before(b.at) || now.Sub(b.at) >= ttl {
				b = boundTree{sessions: processSessions(g.engine, fg), at: now}
				l.bound[k] = b
			}
			for _, m := range b.sessions {
				if claims.observe(m, []providers.ForegroundProcess{fg}) == nil {
					addRecord(m, p)
				}
			}
		}
	}
	claims.resolve()
	for _, g := range claims.guesses {
		addRecord(*g.session, table.byPID[g.session.PID])
	}
	for k := range l.bound {
		if !boundNow[k] {
			delete(l.bound, k)
		}
	}

	ix.liveCache = slices.Clone(out)
	ix.liveCacheAt = now
	ix.liveCacheClaude = slices.Clone(claudeHomes)
	ix.liveCacheCodex = slices.Clone(codexHomes)
	return out
}

func resolveLiveSessionHome(m providers.ManualSession, p procid.Info, claudeHomes, codexHomes []string, spelled map[string]string) string {
	if home := recordHome(m.Engine, m.Transcript); home != "" {
		homes := claudeHomes
		if m.Engine == "codex" {
			homes = codexHomes
		}
		home, _ = indexedPath(homes, home, m.Transcript, spelled)
		return home
	}
	key := "CLAUDE_CONFIG_DIR"
	if m.Engine == "codex" {
		key = "CODEX_HOME"
	}
	env, ok := processEnv(p.PID, p.Start, key, "HOME")
	if !ok {
		return ""
	}
	cwd := m.CWD
	if dir := env[key]; cwd == "" && dir != "" && !filepath.IsAbs(dir) {
		cwd = procid.Cwd(p.PID)
	}
	return providers.ProcessSessionHome(m.Engine, cwd, env)
}

// Owner is a live CLI process that runs a native session.
type Owner struct {
	PID   int
	Start string // process incarnation read with the session binding
	// Evidence is how the process was tied to the session, as External's.
	Evidence string
	// Where it runs (providers.Owner*), and for an Argo terminal the
	// terminal's shell (ptyd.Info.PID), so a caller can jump there.
	Where string
	Shell int
}

// SessionOwner finds a live CLI process that runs engine's session id right
// now, from the same evidence External uses (Claude's registry with its
// start identity, a process tree bound by BindManualSession) but without
// External's exclusions: whichever program holds the session, a second CLI
// must not write to the same transcript. It reads /proc afresh, no cache.
// Where processes cannot be listed it reports no owner. Processes skip names
// (nil: none) are passed over. Each CLI process is judged on its own
// evidence and reported by its own pid: CLIs nested under another CLI of the
// same engine are one agent tree (two Argo terminals whose ptyd runs inside
// a Claude Code session), and passing over one of them must not pass over
// the other, nor report the tree's top (BG199-01).
func (ix *Index) SessionOwner(engine, id string, skip func(pid int) bool) (Owner, bool) {
	return ix.sessionOwner(engine, "", id, skip)
}

func (ix *Index) sessionOwner(engine, home, id string, skip func(pid int) bool) (Owner, bool) {
	owner, _, ok := ix.findSessionOwner(engine, home, id, skip, nil)
	return owner, ok
}

// BoundSession requires one unambiguous owning process (allowing a wrapper or
// CLI and its descendants sharing one native record, while skipping an
// unregistered wrapper around a registered Claude child) and one unambiguous
// native binding per matching process. SessionOwner only needs evidence of
// occupation.
func (ix *Index) BoundSession(engine string, match func(providers.ManualSession) bool) (Owner, providers.ManualSession, bool) {
	return ix.findSessionOwner(engine, "", "", nil, match)
}

type boundCandidate struct {
	proc    procid.Info
	session providers.ManualSession
	unique  bool
}

func (t procTable) terminalAncestor(ancestorPID int, p procid.Info) bool {
	if ancestorPID <= 0 || p.PID <= 0 {
		return false
	}
	cur := p
	for depth := 0; depth < 64; depth++ {
		if cur.PID == ancestorPID {
			return true
		}
		parent, ok := t.terminalParent(cur)
		if !ok {
			return false
		}
		cur = parent
	}
	return false
}

// isRegisteredWrapper reports an unregistered member of g that launched a
// registered member of g in the same process group (such as a shell wrapper
// around a registered Claude CLI).
func (t procTable) isRegisteredWrapper(g agentTree, p procid.Info, registered map[int]bool) bool {
	if registered[p.PID] {
		return false
	}
	for _, r := range g.members {
		if !registered[r.PID] || r.PID == p.PID {
			continue
		}
		if p.PGID != 0 && r.PGID != 0 && p.PGID != r.PGID {
			continue
		}
		if t.terminalAncestor(p.PID, r) {
			return true
		}
	}
	return false
}

func sameManualRecord(a, b providers.ManualSession) bool {
	if a.ID != b.ID {
		return false
	}
	if a.Transcript == b.Transcript {
		return true
	}
	if !paths.SameDir(a.Transcript, b.Transcript) {
		return false
	}
	ha := providers.SessionDir(providers.TranscriptHome(a.Engine, a.Transcript))
	hb := providers.SessionDir(providers.TranscriptHome(b.Engine, b.Transcript))
	return ha == "" || hb == "" || ha == hb
}

func (t procTable) selectBoundOwner(candidates []boundCandidate) (Owner, providers.ManualSession, bool) {
	if len(candidates) == 0 {
		return Owner{}, providers.ManualSession{}, false
	}
	for _, c := range candidates {
		if !c.unique {
			return Owner{}, providers.ManualSession{}, false
		}
	}
	if len(candidates) == 1 {
		c := candidates[0]
		if c.proc.PID == 0 {
			return Owner{}, providers.ManualSession{}, false
		}
		return t.owner(c.proc, c.session.Binding), c.session, true
	}
	first := candidates[0]
	for _, c := range candidates[1:] {
		if !sameManualRecord(first.session, c.session) {
			return Owner{}, providers.ManualSession{}, false
		}
	}
	var chosen boundCandidate
	owners := 0
	for _, c := range candidates {
		isAncestor := true
		for _, other := range candidates {
			if !t.terminalAncestor(c.proc.PID, other.proc) {
				isAncestor = false
				break
			}
		}
		if isAncestor {
			chosen = c
			owners++
		}
	}
	if owners != 1 || chosen.proc.PID == 0 {
		return Owner{}, providers.ManualSession{}, false
	}
	return t.owner(chosen.proc, chosen.session.Binding), chosen.session, true
}

func (ix *Index) findSessionOwner(engine, home, id string, skip func(int) bool, match func(providers.ManualSession) bool) (Owner, providers.ManualSession, bool) {
	if skip == nil {
		skip = func(int) bool { return false }
	}
	if home != "" {
		home = providers.SessionDir(home)
		if home == "" {
			return Owner{}, providers.ManualSession{}, false
		}
	}
	c := providers.NewProcessClassifier()
	live := NewLive(ix)
	defer live.Close()
	table, ok := live.refresh(time.Now(), nil, c)
	if !ok || id == "" && match == nil {
		return Owner{}, providers.ManualSession{}, false
	}
	var claims claudeClaims
	registered := map[int]bool{}
	if engine == "claude" {
		homes := []string{home}
		if home == "" {
			ix.mu.Lock()
			homes, _ = ix.homes()
			ix.mu.Unlock()
		}
		for _, home := range homes {
			entries, _ := readClaudeRegistry(home, nil, nil, func(string) bool { return true })
			for _, e := range entries {
				if p, ok := live.registeredClaude(table, e); ok {
					registered[p.PID] = true
					claims.register(e)
					if match == nil && *e.reg.SessionID == id && !skip(p.PID) {
						return table.owner(p, "claude-registry"), providers.ManualSession{}, true
					}
				}
			}
		}
	}
	spelled := map[string]string{}
	var owner Owner
	var target providers.ManualSession
	var candidates []boundCandidate
	var guessUnique []bool
	consider := func(m providers.ManualSession, p procid.Info, unique bool) bool {
		if match != nil {
			if m.ID == "" || !match(m) {
				return false
			}
			candidates = append(candidates, boundCandidate{proc: p, session: m, unique: unique})
			return false
		}
		if m.ID != id || skip(p.PID) {
			return false
		}
		if home != "" {
			ownerHome := resolveLiveSessionHome(m, p, nil, nil, spelled)
			// An unresolved owner could still be writing in the requested home.
			if ownerHome != "" && providers.SessionDir(ownerHome) != home {
				return false
			}
		}
		owner, target = table.owner(p, m.Binding), m
		return true
	}
	for _, g := range table.agentTrees() {
		if g.engine != engine {
			continue
		}
		for _, p := range g.members {
			if engine != "claude" && match == nil && skip(p.PID) {
				continue
			}
			if match != nil && table.isRegisteredWrapper(g, p, registered) {
				continue
			}
			fg := providers.ForegroundProcess{PID: p.PID, Name: p.Name, Argv: p.Argv, Start: p.Start}
			records := processSessions(engine, fg)
			for _, m := range records {
				// A skipped CLI still excludes its launch from other CLIs' guesses.
				if claims.observe(m, []providers.ForegroundProcess{fg}) != nil {
					guessUnique = append(guessUnique, len(records) == 1)
					continue
				}
				if consider(m, p, len(records) == 1) {
					return owner, target, owner.PID != 0
				}
			}
		}
	}
	claims.resolve()
	for i, g := range claims.guesses {
		if consider(*g.session, table.byPID[g.session.PID], guessUnique[i]) {
			break
		}
	}
	if match != nil {
		return table.selectBoundOwner(candidates)
	}
	return owner, target, owner.PID != 0
}

func init() { providers.RegisterExternalSessionOwner(externalOwner) }

// externalOwner uses the requested native home. Legacy calls without one scan
// the library's configured Claude registries and accept any bound home.
func externalOwner(engine, home, id string, skip func(pid int) bool) (providers.ExternalSessionError, bool) {
	ix := New(Options{})
	if engine == "claude" && home == "" {
		if profiles, err := providers.SnapshotProfiles(); err == nil {
			for _, p := range profiles {
				if p.Engine == engine && p.NativeHome != "" {
					ix.AddHome(engine, p.NativeHome)
				}
			}
		}
	}
	o, ok := ix.sessionOwner(engine, home, id, skip)
	return providers.ExternalSessionError{PID: o.PID, Where: o.Where, Shell: o.Shell, Evidence: o.Evidence}, ok
}

// owner says where p runs, nearest evidence first: an Argo terminal (any
// process below one of ptyd's shells, a run wrapper's CLI included), a CLI
// loomd started outside a terminal (startedByArgo), an orphan
// adopted by init or the user's systemd (its terminal or wrapper died:
// nobody can exit it there).
func (t procTable) owner(p procid.Info, evidence string) Owner {
	o := Owner{PID: p.PID, Start: p.Start, Evidence: evidence}
	switch shell, inTerminal := t.argoShell(p); {
	case inTerminal:
		o.Where, o.Shell = providers.OwnerArgoTerminal, shell
	case t.startedByArgo(p):
		o.Where = providers.OwnerArgo
	case t.adopted(p):
		o.Where = providers.OwnerOrphan
	default:
		o.Where = providers.OwnerExternal
	}
	return o
}

// adopted reports a process whose parent is init or the user's systemd, the
// subreaper that adopts a process whose parent died.
func (t procTable) adopted(p procid.Info) bool {
	if p.PPID == 1 {
		return true
	}
	parent, ok := t.byPID[p.PPID]
	return ok && parent.Name == "systemd"
}

// argoShell is the shell of the Argo terminal p runs in: its ancestor that
// is a child of ptyd or an Argo-owned herdr-core holder.
func (t procTable) argoShell(p procid.Info) (int, bool) {
	cur := p
	for depth := 0; depth < 64; depth++ {
		parent, follow := t.terminalParent(cur)
		if isPtyd(parent) {
			return cur.PID, true
		}
		if isHerdrHolder(parent) {
			if env, ok := readProcTermEnv(p); ok && env.loomID != "" && !env.inMux {
				return cur.PID, true
			}
			return 0, false
		}
		if !follow {
			break
		}
		cur = parent
	}
	return 0, false
}
