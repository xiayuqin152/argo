// Package sessions indexes the native Claude Code and Codex session records
// (v1.22 history library). It only reads the user's own records and keeps its
// derived index in the private cache directory. Each record file is consumed
// incrementally from the last byte offset, so a poll reads only what the CLIs
// appended since the previous one.
package sessions

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/paths"
	"loom/internal/redact"
	"loom/internal/statefile"
)

const (
	// cacheVersion 10 keeps first prompts starting with <pasted_content> or
	// <image> and aligns first_reply with the first kept user prompt. The index
	// is cache state (D68): a cache older than minCacheVersion is dropped and
	// rebuilt by the next normal scan.
	cacheVersion = 10
	// v9 and older dropped prompts beginning with '<' (including <pasted_content>
	// and <image>), leaving first_prompt mismatched behind cached offsets.
	minCacheVersion = 10
	// maxRecord bounds one decoded JSONL record. Longer records are skipped
	// (their bytes still advance the offset); native attachments can be large.
	maxRecord = 8 << 20
	// headBytes identifies a file across replacements without hashing it all.
	headBytes = 4096
	// firstPromptLimit keeps a pasted message from being stored verbatim at
	// an unbounded size in the private cache and API response.
	firstPromptLimit = 500
	// firstReplyLimit keeps the first visible Agent reply to one bounded line.
	firstReplyLimit = 220
	// consumeBufSize is the pooled bufio.Reader buffer size used when scanning transcripts.
	consumeBufSize = 256 * 1024
)

var consumeReaderPool = sync.Pool{
	New: func() any { return bufio.NewReaderSize(nil, consumeBufSize) },
}

// Session is one native conversation.
type Session struct {
	Engine      string `json:"engine"` // claude | codex
	ID          string `json:"id"`     // native session id
	Title       string `json:"title"`
	NativeTitle string `json:"nativeTitle,omitempty"`
	// CustomTitle is a Claude /rename typed by the user, shown as typed.
	CustomTitle  string    `json:"customTitle,omitempty"`
	FirstPrompt  string    `json:"firstPrompt,omitempty"`
	RecentPrompt string    `json:"recentPrompt,omitempty"`
	FirstReply   string    `json:"firstReply,omitempty"`
	Empty        bool      `json:"empty,omitempty"`
	CWD          string    `json:"cwd,omitempty"`
	Created      time.Time `json:"created,omitzero"`
	Updated      time.Time `json:"updated"`
	Messages     int       `json:"messages"`
	// Origin is how the CLI was started, as its first record says: Claude's
	// entrypoint (cli, sdk-cli, claude-vscode, …), Codex's originator
	// (codex-tui, codex_exec, …). Kind is headless only when no record shows
	// a person typing (a worker resumed and used by hand is the user's).
	Origin string `json:"origin,omitempty"`
	Kind   string `json:"kind"`
	// Home and Transcript are for the daemon only: resume/fork launches need
	// the native config directory and record path, which must never come from
	// an HTTP client.
	Home          string `json:"-"`
	Transcript    string `json:"-"`
	recordSize    int64
	recordModTime time.Time
	recordHead    string
}

// Options overrides the detected native homes and cache location; all empty
// fields use the environment.
type Options struct {
	ClaudeHomes   []string
	CodexHomes    []string
	CacheDir      string
	FavoritesPath string // empty uses private durable state
	// TrashDir, Now and TrashTTL are deterministic test seams for the native
	// session recycle bin. Empty values use Argo's private state and seven days.
	TrashDir string
	Now      func() time.Time
	TrashTTL time.Duration
}

// Index is the incremental record index. It is safe for concurrent use.
type Index struct {
	vaultMu             sync.Mutex
	vaultSnapshot       []Session
	lastPublishedStates map[string]publishedStateStamp
	vaultGen            uint64 // bumped on every published snapshot; a vault body-search cache key
	vaultStatus         ScanStatus
	vaultScan           *scanCompletion // the current scan, including synchronous callers
	vaultRefresh        *scanCompletion // a queued refresh and all of its passes
	vaultRescan         bool            // forced invalidation arriving during a background scan
	opts                Options
	purged              uint64 // purges seen

	favoritesMu       sync.Mutex
	favoritesLoaded   bool
	favorites         map[string]bool
	favoritesRevision uint64

	mu          sync.Mutex
	trashMu     sync.Mutex // serializes trash moves, restores and TTL purges
	cachePath   string
	states      map[string]*fileState
	loaded      bool
	extraClaude []string // profile-native_home directories, from AddHome
	extraCodex  []string
	// unsaved marks states Touch advanced; the next scan persists them.
	unsaved    bool
	titleCache map[string]titleCache // session_index.jsonl by path; under mu

	// scanGate serializes scans without making a caller wait past its
	// context. A first scan can take minutes; list/lookup requests (and the
	// 3 s full-text search budget) must be able to give up while it runs.
	scanGateOnce sync.Once
	scanGate     chan struct{}

	// liveMu guards the persistent incremental Live process table and brief
	// TTL snapshot cache backing Index.LiveSessions().
	liveMu          sync.Mutex
	live            *Live
	liveCache       []LiveSession
	liveCacheAt     time.Time
	liveCacheClaude []string
	liveCacheCodex  []string
}

// scanSlot lazily creates the one-token scan gate. New initializes it too;
// this also keeps a zero Index usable in tests.
func (ix *Index) scanSlot() chan struct{} {
	ix.scanGateOnce.Do(func() {
		ix.scanGate = make(chan struct{}, 1)
		ix.scanGate <- struct{}{}
	})
	return ix.scanGate
}

// lockScan waits for any running scan and then takes the state lock. Both
// waits honor ctx. The returned function releases the state lock and then the
// scan gate, so the caller may read the published state atomically.
func (ix *Index) lockScan(ctx context.Context) (func(), error) {
	gate := ix.scanSlot()
	select {
	case <-gate:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	ix.mu.Lock()
	return func() {
		ix.mu.Unlock()
		gate <- struct{}{}
	}, nil
}

type fileState struct {
	Path         string `json:"path"`
	Engine       string `json:"engine"`
	Home         string `json:"home,omitempty"`
	Offset       int64  `json:"offset"`
	Head         string `json:"head,omitempty"`
	ID           string `json:"id,omitempty"`
	CWD          string `json:"cwd,omitempty"`
	CustomTitle  string `json:"custom_title,omitempty"`
	AITitle      string `json:"ai_title,omitempty"`
	Summary      string `json:"summary,omitempty"`
	FirstPrompt  string `json:"first_prompt,omitempty"`
	RecentPrompt string `json:"recent_prompt,omitempty"`
	// statefile:discard-safe sessions-index: 可由原生会话记录重建；旧版写回丢弃后，下一次普通索引扫描会重新生成。
	FirstReply string    `json:"first_reply,omitempty"`
	Messages   int       `json:"messages,omitempty"`
	Created    time.Time `json:"created,omitempty"`
	Updated    time.Time `json:"updated,omitempty"`
	Root       bool      `json:"root"`
	Origin     string    `json:"origin,omitempty"`
	// Interactive: some record was written by a person at the CLI (BG120-01).
	Interactive bool `json:"interactive,omitempty"`
	// Size and ModTime are the file's stat at the last scan: an unchanged
	// file is neither read nor hashed again (sessions_ux S11).
	Size    int64     `json:"size,omitempty"`
	ModTime time.Time `json:"mtime,omitzero"`

	seenPrompts *promptSet `json:"-"`
}

const maxSeenPrompts = 128

type promptSet struct {
	seen  map[string]bool
	order []string
}

func (p *promptSet) clone() *promptSet {
	if p == nil {
		return nil
	}
	return &promptSet{seen: maps.Clone(p.seen), order: append([]string(nil), p.order...)}
}

func (p *promptSet) add(k string) {
	if p.seen[k] {
		return
	}
	p.seen[k] = true
	p.order = append(p.order, k)
	for len(p.order) > maxSeenPrompts {
		old := p.order[0]
		p.order[0] = ""
		p.order = p.order[1:]
		delete(p.seen, old)
	}
}

type cacheFile struct {
	Version int                   `json:"version"`
	Files   map[string]*fileState `json:"files"`
}

// New returns an index. The cache is read on the first scan, after HOME and
// XDG_* are known to the process.
func New(opts Options) *Index { return &Index{opts: opts, purged: purges.Load()} }

// cacheKind is the history index in the D68 inventory: a cache rebuilt from
// the native records, which copies their titles and first prompts, so the
// purge of internal data drops it (BG123-01).
var cacheKind = statefile.Register(statefile.Kind{
	Name: "sessions-index", Label: "历史会话索引缓存", Current: cacheVersion, Cache: true,
	Text: statefile.UserText, Purge: purgeCache,
})

// purges counts purgeCache calls; an Index that saw fewer drops its cache.
var purges atomic.Uint64

// purgeCache removes the default index file and makes every Index of this
// process drop its in-memory copy and its own file before its next scan.
func purgeCache() error {
	purges.Add(1)
	base, err := os.UserCacheDir()
	if err != nil {
		return err
	}
	if err := os.Remove(filepath.Join(base, "loom", "sessions", "index.json")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// List scans the records (incrementally) and returns matching conversations,
// newest first. q is matched case-insensitively against the title and the
// first user prompt.
func (ix *Index) List(ctx context.Context, q string) ([]Session, error) {
	list, _, err := ix.ListWithStatus(ctx, q)
	return list, err
}

// ListWithStatus returns the rows and diagnostics from the same completed
// scan, before another scan can clear or replace those source failures.
func (ix *Index) ListWithStatus(ctx context.Context, q string) ([]Session, ScanStatus, error) {
	unlock, err := ix.lockScan(ctx)
	if err != nil {
		return nil, ScanStatus{}, err
	}
	defer unlock()
	if err := ix.scanGated(ctx); err != nil {
		return nil, ScanStatus{}, err
	}
	ix.vaultMu.Lock()
	snap := ix.vaultSnapshot
	status := ix.vaultStatus
	status.SourceErrors = append([]SourceReadError(nil), status.SourceErrors...)
	ix.vaultMu.Unlock()
	q = strings.ToLower(strings.TrimSpace(q))
	capHint := len(snap)
	if q != "" {
		capHint = 0
	}
	out := make([]Session, 0, capHint)
	for _, s := range snap {
		if s.Empty && s.NativeTitle == "" {
			continue
		}
		if q != "" && !strings.Contains(strings.ToLower(s.Title), q) && !strings.Contains(strings.ToLower(s.FirstPrompt), q) {
			continue
		}
		out = append(out, s)
	}
	return out, status, nil
}

// Lookup finds a uniquely selected indexed source. An empty engine matches
// either engine; multiple physical sources require a source or profile home.
func (ix *Index) Lookup(ctx context.Context, engine, id string, selections ...Selection) (Session, bool, error) {
	unlock, err := ix.lockScan(ctx)
	if err != nil {
		return Session{}, false, err
	}
	defer unlock()
	if err := ix.scanGated(ctx); err != nil {
		return Session{}, false, err
	}
	var selection Selection
	if len(selections) > 0 {
		selection = selections[0]
	}
	var matches []Session
	var seen map[sourceKey]int
	for _, st := range ix.states {
		if st.ID != id || (engine != "" && st.Engine != engine) {
			continue
		}
		s, ok := sessionOf(st)
		if !ok {
			continue
		}
		key := sessionSourceKey(s)
		if idx, exists := seen[key]; exists {
			matches[idx] = s
			continue
		}
		if seen == nil {
			seen = make(map[sourceKey]int, 2)
		}
		seen[key] = len(matches)
		matches = append(matches, s)
	}
	return Select(matches, engine, id, selection)
}

// AddHome adds a native home declared by an Agent profile (native_home). The
// history library searches the same directories the CLIs actually write, so a
// wrapper with its own CLAUDE_CONFIG_DIR/CODEX_HOME is not invisible here.
// Invalid or duplicate paths are ignored; a home reached through a symlink
// alias is stored as its canonical path (dedupe).
func (ix *Index) AddHome(engine, home string) {
	if home == "" {
		return
	}
	ix.mu.Lock()
	defer ix.mu.Unlock()
	switch engine {
	case "claude":
		ix.extraClaude = dedupe(append(ix.extraClaude, home))
	case "codex":
		ix.extraCodex = dedupe(append(ix.extraCodex, home))
	}
}

// Scan updates the index from the native record files. A missing home is not
// an error: a machine may only use one of the two CLIs. Source read failures
// are reported in Snapshot's ScanStatus while readable results remain usable.
func (ix *Index) Scan(ctx context.Context) error {
	unlock, err := ix.lockScan(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	return ix.scanGated(ctx)
}

// scanGated runs the scan while keeping scanGate held to serialize scans, but
// releases ix.mu across directory walks, transcript reads and cache writes so
// concurrent Live.External / Homes / AddHome callers are never stalled.
// The caller holds both scanGate and ix.mu on entry and on return.
func (ix *Index) scanGated(ctx context.Context) (scanErr error) {
	ix.beginVaultScan()
	claudeHomes, codexHomes := ix.homes()
	cache, err := ix.cacheLocation()
	if err != nil {
		ix.endVaultScan(err)
		return err
	}
	ix.loadLocked(cache)
	prevStates := maps.Clone(ix.states)
	prevUnsaved := ix.unsaved
	ix.publishVault(prevStates)

	ix.mu.Unlock()
	next, dirty, workErr := ix.scanWork(ctx, claudeHomes, codexHomes, prevStates, prevUnsaved)
	var unsaved bool
	if workErr == nil && dirty {
		unsaved = saveCache(cache, next) != nil
	}
	ix.mu.Lock()
	defer func() { ix.endVaultScan(scanErr) }()
	if workErr != nil {
		return workErr
	}
	ix.states = next
	ix.publishVault(next)
	if dirty {
		ix.unsaved = unsaved
	}
	return nil
}

// scanLocked is the synchronous scan helper used by white-box tests.
func (ix *Index) scanLocked(ctx context.Context) (scanErr error) {
	ix.beginVaultScan()
	defer func() { ix.endVaultScan(scanErr) }()
	claudeHomes, codexHomes := ix.homes()
	cache, err := ix.cacheLocation()
	if err != nil {
		return err
	}
	ix.loadLocked(cache)
	ix.publishVault(ix.states)
	next, dirty, err := ix.scanWork(ctx, claudeHomes, codexHomes, ix.states, ix.unsaved)
	if err != nil {
		return err
	}
	ix.states = next
	ix.publishVault(next)
	if dirty {
		// A cache failure must not hide the sessions; unsaved makes the next
		// scan retry even when no transcript changed (a rebuild is minutes).
		ix.unsaved = saveCache(cache, ix.states) != nil
	}
	return nil
}

func (ix *Index) scanWork(ctx context.Context, claudeHomes, codexHomes []string, prevStates map[string]*fileState, prevUnsaved bool) (map[string]*fileState, bool, error) {
	next := make(map[string]*fileState, len(prevStates))
	dirty := prevUnsaved
	for _, home := range claudeHomes {
		files, err := claudeFiles(ctx, home)
		if ctx.Err() != nil {
			return nil, false, ctx.Err()
		}
		if err != nil {
			ix.recordSourceReadErrorFrom("claude", home, err, prevStates, next)
		}
		ix.vaultTotal(len(files))
		if err := ix.scanHomeFiles(ctx, "claude", home, files, nil, prevStates, next, &dirty); err != nil {
			return nil, false, err
		}
	}
	for _, home := range codexHomes {
		files, err := codexFiles(ctx, home)
		if ctx.Err() != nil {
			return nil, false, ctx.Err()
		}
		if err != nil {
			ix.recordSourceReadErrorFrom("codex", home, err, prevStates, next)
		}
		ix.vaultTotal(len(files))
		titles := ix.threadTitles(home)
		if err := ix.scanHomeFiles(ctx, "codex", home, files, titles, prevStates, next, &dirty); err != nil {
			return nil, false, err
		}
	}
	if len(next) != len(prevStates) {
		dirty = true
	}
	if !dirty && len(next) == len(prevStates) {
		for path := range next {
			if prevStates[path] == nil {
				dirty = true
				break
			}
		}
	}
	return next, dirty, nil
}

type scanFileResult struct {
	idx     int
	st      *fileState
	changed bool
	err     error
}

func scanWorkerCount(fileCount int) int {
	if fileCount <= 1 || !isDefaultRecordReader() {
		return 1
	}
	w := min(runtime.GOMAXPROCS(0), 8)
	if w < 1 {
		return 1
	}
	return min(w, fileCount)
}

func (ix *Index) applyScannedFile(engine, home, path string, titles map[string]string, prevStates, next map[string]*fileState, dirty *bool, st *fileState, changed bool, readErr error) {
	if readErr != nil {
		ix.recordSourceReadErrorFrom(engine, home, readErr, prevStates, next)
	}
	if st != nil {
		if titles != nil && readErr == nil {
			if title := titles[st.ID]; st.CustomTitle != title {
				if st == prevStates[path] {
					cp := *st
					st = &cp
				}
				st.CustomTitle = title
				*dirty = true
			}
		}
		next[path] = st
	}
	*dirty = *dirty || changed
	ix.vaultScannedFrom(prevStates, next)
}

func (ix *Index) scanHomeFiles(ctx context.Context, engine, home string, files []string, titles map[string]string, prevStates, next map[string]*fileState, dirty *bool) error {
	workers := scanWorkerCount(len(files))
	if workers <= 1 {
		for _, path := range files {
			if err := ctx.Err(); err != nil {
				return err
			}
			st, changed, readErr := ix.update(ctx, engine, home, path, prevStates[path])
			if err := ctx.Err(); err != nil {
				return err
			}
			ix.applyScannedFile(engine, home, path, titles, prevStates, next, dirty, st, changed, readErr)
		}
		return nil
	}

	scanCtx, cancel := context.WithCancel(ctx)
	maxInFlight := workers * 2
	jobs := make(chan int, maxInFlight)
	results := make(chan scanFileResult, maxInFlight)
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for idx := range jobs {
				if scanCtx.Err() != nil {
					return
				}
				path := files[idx]
				st, changed, readErr := ix.update(scanCtx, engine, home, path, prevStates[path])
				select {
				case results <- scanFileResult{idx: idx, st: st, changed: changed, err: readErr}:
				case <-scanCtx.Done():
					return
				}
			}
		}()
	}

	finish := func() {
		cancel()
		close(jobs)
		wg.Wait()
	}

	nextSend := 0
	nextEmit := 0
	inFlight := 0
	pending := make(map[int]scanFileResult, maxInFlight)

	for nextEmit < len(files) {
		for nextSend < len(files) && inFlight < maxInFlight {
			if err := ctx.Err(); err != nil {
				finish()
				return err
			}
			jobs <- nextSend
			nextSend++
			inFlight++
		}
		var res scanFileResult
		select {
		case <-scanCtx.Done():
			err := ctx.Err()
			if err == nil {
				err = scanCtx.Err()
			}
			finish()
			return err
		case res = <-results:
			inFlight--
		}
		if err := ctx.Err(); err != nil {
			finish()
			return err
		}
		pending[res.idx] = res
		for {
			r, ok := pending[nextEmit]
			if !ok {
				break
			}
			delete(pending, nextEmit)
			ix.applyScannedFile(engine, home, files[nextEmit], titles, prevStates, next, dirty, r.st, r.changed, r.err)
			nextEmit++
			if err := ctx.Err(); err != nil {
				finish()
				return err
			}
		}
	}
	finish()
	return nil
}

// loadLocked reads the cache once per location. A different HOME/cache
// (tests, or a daemon restarted with XDG_CACHE_HOME changed) must not reuse
// another location's offsets.
func (ix *Index) loadLocked(cache string) {
	if n := purges.Load(); n != ix.purged {
		ix.purged, ix.loaded = n, false
		if err := os.Remove(cache); err != nil && !errors.Is(err, os.ErrNotExist) {
			log.Printf("sessions: drop the purged index %s: %v", cache, err)
		}
	}
	if ix.loaded && ix.cachePath == cache {
		return
	}
	// A kill -9 during saveCache leaves a .index-* temp next to the cache.
	// No other process writes this cache, so it is safe to remove now.
	cleanCacheTemps(cache)
	var needsPersist bool
	ix.states, needsPersist = loadCache(cache)
	// An older compatible cache is rewritten to the current version on the
	// first scan even when no transcript changed.
	ix.loaded, ix.cachePath, ix.unsaved = true, cache, needsPersist
}

// Touch brings one record file up to date without listing any directory, for
// a caller that already knows which transcript a live CLI writes. path must be
// a record file of home's own layout (Claude projects/*/*.jsonl, Codex
// sessions/**/*.jsonl). The update stays in memory; the next Scan persists it.
// ok is false for a file that is not (yet) a root conversation of its own.
func (ix *Index) Touch(ctx context.Context, engine, home, path string) (Session, bool, error) {
	if !recordOf(engine, home, path) {
		return Session{}, false, nil
	}
	unlock, err := ix.lockScan(ctx)
	if err != nil {
		return Session{}, false, err
	}
	defer unlock()
	cache, err := ix.cacheLocation()
	if err != nil {
		return Session{}, false, err
	}
	ix.loadLocked(cache)
	prev := ix.states[path]
	// Keep the scan gate so states stay serialized, but do not hold ix.mu
	// while a cold record read blocks. Other observers can still read homes
	// and published metadata; peek/recent remain non-blocking as before.
	ix.mu.Unlock()
	st, changed, readErr := ix.update(ctx, engine, home, path, prev)
	ix.mu.Lock()
	if readErr != nil {
		return Session{}, false, readErr
	}
	if st == nil {
		if prev != nil {
			delete(ix.states, path)
			ix.unsaved = true
		}
		return Session{}, false, nil
	}
	if engine == "codex" && st.ID != "" {
		// A native rename need not append to the rollout. Reuse the same
		// size/mtime-keyed title index as a full library scan.
		title := ix.threadTitles(home)[st.ID]
		changed = changed || st.CustomTitle != title
		st.CustomTitle = title
	}
	ix.states[path] = st
	ix.unsaved = ix.unsaved || changed || prev == nil
	s, ok := sessionOf(st)
	return s, ok, nil
}

// SyncNativeTitle refreshes an already-indexed session after Argo wrote a
// native title record (Claude custom-title or Codex session_index.jsonl),
// updating any published vault snapshot without blocking behind a full scan.
func (ix *Index) SyncNativeTitle(ctx context.Context, engine, home, sessionID, transcript string) {
	if ix == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	gate := ix.scanSlot()
	select {
	case <-gate:
	default:
		if ctx.Err() == nil {
			ix.Refresh(ctx, true)
		} else {
			ix.vaultMu.Lock()
			if ix.vaultRefresh != nil {
				ix.vaultRescan = true
			}
			ix.vaultMu.Unlock()
		}
		return
	}
	defer func() { gate <- struct{}{} }()

	ix.mu.Lock()
	defer ix.mu.Unlock()
	changed := false
	switch engine {
	case "codex":
		if ix.titleCache != nil && home != "" {
			delete(ix.titleCache, filepath.Join(home, "session_index.jsonl"))
			if canon := paths.Canonical(home); canon != "" && canon != home {
				delete(ix.titleCache, filepath.Join(canon, "session_index.jsonl"))
			}
		}
		if len(ix.states) > 0 && sessionID != "" {
			var titlesByHome map[string]map[string]string
			for path, st := range ix.states {
				if st == nil || st.Engine != "codex" || st.ID != sessionID {
					continue
				}
				if home != "" && !paths.SameDir(st.Home, home) {
					continue
				}
				if titlesByHome == nil {
					titlesByHome = map[string]map[string]string{}
				}
				titles, ok := titlesByHome[st.Home]
				if !ok {
					if ix.titleCache != nil {
						delete(ix.titleCache, filepath.Join(st.Home, "session_index.jsonl"))
					}
					titles = ix.threadTitles(st.Home)
					titlesByHome[st.Home] = titles
				}
				if title := titles[st.ID]; st.CustomTitle != title {
					cp := *st
					cp.CustomTitle = title
					ix.states[path] = &cp
					changed = true
				}
			}
		}
	case "claude":
		if len(ix.states) > 0 && transcript != "" {
			var key string
			var prev *fileState
			if st := ix.states[transcript]; st != nil {
				key, prev = transcript, st
			} else if canon := paths.Canonical(transcript); canon != "" {
				for k, st := range ix.states {
					if st != nil && st.Engine == "claude" && paths.Canonical(k) == canon {
						key, prev = k, st
						break
					}
				}
			}
			if prev != nil {
				homeDir, path := prev.Home, prev.Path
				ix.mu.Unlock()
				st, ch, err := ix.update(ctx, "claude", homeDir, path, prev)
				ix.mu.Lock()
				if err == nil && st != nil {
					ix.states[key] = st
					changed = ch
				}
			}
		}
	}
	if !changed {
		return
	}
	ix.unsaved = true
	ix.vaultMu.Lock()
	hasVault := ix.vaultSnapshot != nil
	ix.vaultMu.Unlock()
	if hasVault {
		ix.publishVault(ix.states)
	}
}

// peek returns path's library entry as the index last read it, without
// reading the file and without waiting for a running scan (busy). ok is false
// for a file the index does not hold, or holds nothing to show for yet.
func (ix *Index) peek(path string) (s Session, ok, busy bool) {
	gate := ix.scanSlot()
	select {
	case <-gate:
	default:
		return Session{}, false, true
	}
	defer func() { gate <- struct{}{} }()
	ix.mu.Lock()
	defer ix.mu.Unlock()
	if st := ix.states[path]; st != nil {
		s, ok = sessionOf(st)
	}
	return s, ok, false
}

// recent is sessionsSince without waiting for a running scan (busy).
func (ix *Index) recent(since time.Time) ([]Session, bool) {
	gate := ix.scanSlot()
	select {
	case <-gate:
	default:
		return nil, true
	}
	defer func() { gate <- struct{}{} }()
	ix.mu.Lock()
	defer ix.mu.Unlock()
	return ix.sessionsSince(since), false
}

// recordOf reports that path is a record file of home's layout, so a caller
// cannot point the index at an arbitrary file.
func recordOf(engine, home, path string) bool {
	if home == "" || !filepath.IsAbs(path) || !strings.HasSuffix(path, ".jsonl") || strings.HasPrefix(filepath.Base(path), ".") {
		return false
	}
	rel, err := filepath.Rel(filepath.Clean(home), filepath.Clean(path))
	if err != nil {
		return false
	}
	parts := strings.Split(rel, string(filepath.Separator))
	switch engine {
	case "claude":
		return len(parts) == 3 && parts[0] == "projects"
	case "codex":
		if len(parts) < 2 || parts[0] != "sessions" {
			return false
		}
		for _, part := range parts[:len(parts)-1] {
			if part == ".." || strings.HasPrefix(part, ".") {
				return false
			}
		}
		return true
	}
	return false
}

// Homes are the native homes the index reads: the default or environment
// homes plus every profile native_home added so far.
func (ix *Index) Homes() (claude, codex []string) {
	ix.mu.Lock()
	defer ix.mu.Unlock()
	return ix.homes()
}

func (ix *Index) homes() (claude, codex []string) {
	claude = append([]string(nil), ix.opts.ClaudeHomes...)
	codex = append([]string(nil), ix.opts.CodexHomes...)
	if len(claude) == 0 {
		if h, err := os.UserHomeDir(); err == nil {
			claude = append(claude, filepath.Join(h, ".claude"))
		}
		if h := os.Getenv("CLAUDE_CONFIG_DIR"); h != "" {
			claude = append(claude, h)
		}
	}
	if len(codex) == 0 {
		if h, err := os.UserHomeDir(); err == nil {
			codex = append(codex, filepath.Join(h, ".codex"))
		}
		if h := os.Getenv("CODEX_HOME"); h != "" {
			codex = append(codex, h)
		}
	}
	claude = append(claude, ix.extraClaude...)
	codex = append(codex, ix.extraCodex...)
	return dedupe(claude), dedupe(codex)
}

// dedupe returns each home once, as an absolute canonical path. A home is
// commonly reached through a symlink alias (/home -> /real/home, a macOS
// /tmp), and the same directory must not be indexed twice: the list would
// collapse the duplicate rows, but Delete would then find two records for one
// session and refuse. Canonical also resolves the nearest existing ancestor
// for a home that does not exist yet.
func dedupe(homes []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(homes))
	for _, home := range homes {
		home = paths.Canonical(home)
		if home == "" || seen[home] {
			continue
		}
		seen[home] = true
		out = append(out, home)
	}
	return out
}

const sessionDirBatch = 256

// readSessionDir visits one directory in bounded batches. os.ReadDir and
// filepath.WalkDir read and sort a whole directory before the caller can
// react, which would make a cancelled scan enumerate one large directory.
// O_DIRECTORY gives the batched file the same non-directory rejection as
// os.ReadDir: opening a FIFO cannot wait for its writer.
func readSessionDir(ctx context.Context, dir string, visit func(os.DirEntry) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	fd, err := syscall.Open(dir, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_CLOEXEC, 0)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return &os.PathError{Op: "open", Path: dir, Err: err}
	}
	f := os.NewFile(uintptr(fd), dir)
	defer f.Close()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		entries, readErr := f.ReadDir(sessionDirBatch)
		for _, entry := range entries {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := visit(entry); err != nil {
				return err
			}
		}
		if readErr != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			if errors.Is(readErr, io.EOF) {
				return nil
			}
			return readErr
		}
	}
}

// claudeFiles lists main session transcripts. Subagent records below a
// session's subagents/ directory are part of another conversation's team,
// not entries of the history library.
func claudeFiles(ctx context.Context, home string) ([]string, error) {
	projects := filepath.Join(home, "projects")
	var files []string
	var failures []error
	err := readSessionDir(ctx, projects, func(d os.DirEntry) error {
		if !d.IsDir() {
			return nil
		}
		dir := filepath.Join(projects, d.Name())
		err := readSessionDir(ctx, dir, func(e os.DirEntry) error {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".jsonl") || strings.HasPrefix(e.Name(), ".") {
				return nil
			}
			files = append(files, filepath.Join(dir, e.Name()))
			return nil
		})
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			if !errors.Is(err, os.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
				failures = append(failures, err)
			}
		}
		return nil
	})
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		if !errors.Is(err, os.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
			failures = append(failures, err)
		}
	}
	sort.Strings(files)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return files, errors.Join(failures...)
}

// codexFiles lists the root session rollouts below sessions/YYYY/MM/DD.
// Subagent threads are filtered after their session_meta is read.
func codexFiles(ctx context.Context, home string) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	root := filepath.Join(home, "sessions")
	info, err := os.Lstat(root)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	if !info.IsDir() {
		return nil, nil // Do not follow a symlinked or non-directory root.
	}
	var files []string
	var failures []error
	pending := []string{root}
	for len(pending) > 0 {
		dir := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		err := readSessionDir(ctx, dir, func(d os.DirEntry) error {
			path := filepath.Join(dir, d.Name())
			if d.IsDir() {
				if !strings.HasPrefix(d.Name(), ".") {
					pending = append(pending, path)
				}
				return nil
			}
			if strings.HasSuffix(d.Name(), ".jsonl") && !strings.HasPrefix(d.Name(), ".") {
				files = append(files, path)
			}
			return nil
		})
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, ctxErr
			}
			// WalkDir still visits partial entries after a ReadDir error, so
			// keep files and subdirectories collected before the error too.
			if !errors.Is(err, os.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
				failures = append(failures, err)
			}
		}
	}
	sort.Strings(files)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return files, errors.Join(failures...)
}

// update returns path's state after reading what was appended since prev.
// It parses into a copy: prev is the published state (ix.states), and a read
// that fails midway (a cancelled scan, an I/O error) must not leave records
// counted under an offset that did not advance (BG488-01). On such a failure
// prev is kept unchanged, and its old size makes the next scan retry.
func (ix *Index) update(ctx context.Context, engine, home, path string, prev *fileState) (*fileState, bool, error) {
	info, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, prev != nil, nil
		}
		return prev, false, err
	}
	if info.IsDir() {
		return nil, prev != nil, nil
	}
	if prev != nil && !prev.ModTime.IsZero() && info.Size() == prev.Size && info.ModTime().Equal(prev.ModTime) {
		// Unchanged since the last scan. A rewrite to the same length that
		// also restores the exact mtime is not noticed; the CLIs only append.
		return prev, false, nil
	}
	var f *os.File
	defer func() {
		if f != nil {
			_ = f.Close()
		}
	}()
	var computedHead string
	good := prev
	if prev != nil {
		reset := info.Size() < prev.Offset
		if !reset && prev.Offset < headBytes && info.Size() != prev.Offset {
			if prev.Offset > 0 && prev.Size == prev.Offset && info.Size() > prev.Offset && prev.Head != "" {
				f, err = os.Open(path)
				if err != nil {
					return good, false, readFailure(path, err)
				}
				var b [headBytes]byte
				n, rerr := f.ReadAt(b[:], 0)
				if rerr != nil && !errors.Is(rerr, io.EOF) {
					return good, false, readFailure(path, rerr)
				}
				if int64(n) < prev.Size {
					reset = true
				} else {
					sumOld := sha256.Sum256(b[:prev.Size])
					var hexOld [sha256.Size * 2]byte
					hex.Encode(hexOld[:], sumOld[:])
					if string(hexOld[:]) != prev.Head {
						reset = true
					} else {
						sumNew := sha256.Sum256(b[:n])
						var hexNew [sha256.Size * 2]byte
						hex.Encode(hexNew[:], sumNew[:])
						computedHead = string(hexNew[:])
					}
				}
			} else {
				reset = true
			}
		} else if !reset && prev.Head != "" && (info.Size() == prev.Offset || prev.Offset >= headBytes) {
			// A replaced file can keep its length; the head hash tells it
			// apart from an unchanged one. An append leaves the head alone.
			f, err = os.Open(path)
			if err != nil {
				return good, false, readFailure(path, err)
			}
			computedHead, err = headHashFile(f)
			if err != nil {
				return good, false, readFailure(path, err)
			}
			if computedHead != prev.Head {
				reset = true
			}
		}
		if reset {
			prev = nil
			computedHead = ""
		}
	}
	if prev == nil {
		prev = &fileState{Path: path, Engine: engine, Home: home, Root: engine == "claude"}
	} else {
		cp := *prev
		cp.seenPrompts = prev.seenPrompts.clone()
		prev = &cp
	}
	hadUpdated := !prev.Updated.IsZero()
	startOffset := prev.Offset
	sawTitle := false
	sawNonTitle := false
	lastType := ""
	changed := false
	if info.Size() > prev.Offset {
		if f == nil {
			f, err = os.Open(path)
			if err != nil {
				return good, false, readFailure(path, err)
			}
		}
		if computedHead != "" {
			prev.Head = computedHead
		}
		var hr *headHashReader
		if prev.Head == "" {
			if prev.Offset == 0 {
				hr = &headHashReader{}
			} else {
				prev.Head, err = headHashFile(f)
				if err != nil {
					return good, false, readFailure(path, err)
				}
			}
		}
		offset, err := consumeFileHead(ctx, f, prev.Offset, hr, func(line []byte) {
			recType := parseLine(engine, prev, line)
			lastType = recType
			if engine == "claude" && isClaudeTitleType(recType) {
				sawTitle = true
			} else {
				sawNonTitle = true
			}
		}, func() {
			sawNonTitle = true
			lastType = ""
		})
		if err != nil {
			return good, false, readFailure(path, err)
		}
		if hr != nil {
			prev.Head = hr.hash()
		}
		if offset != prev.Offset {
			prev.Offset = offset
			changed = true
		}
	}
	if prev.ID == "" {
		if engine == "claude" {
			prev.ID = strings.TrimSuffix(filepath.Base(path), ".jsonl")
		} else if id := codexMetaID(path); id != "" {
			prev.ID = id
		}
	}
	titleOnlyAppend := hadUpdated && prev.Offset > startOffset && sawTitle && !sawNonTitle
	coldTrailingCustomTitle := !hadUpdated && engine == "claude" && !prev.Updated.IsZero() && lastType == "custom-title"
	if !titleOnlyAppend && !coldTrailingCustomTitle && (prev.Updated.IsZero() || info.ModTime().After(prev.Updated)) {
		prev.Updated = info.ModTime()
	}
	if prev.Size != info.Size() || !prev.ModTime.Equal(info.ModTime()) {
		prev.Size, prev.ModTime = info.Size(), info.ModTime()
		changed = true
	}
	return prev, changed, nil
}

func defaultRecordReader(f *os.File) io.Reader { return f }

// recordReader is how consume reads a record file; tests inject read faults.
var recordReader = defaultRecordReader

func isDefaultRecordReader() bool {
	return reflect.ValueOf(recordReader).Pointer() == reflect.ValueOf(defaultRecordReader).Pointer()
}

type headHashReader struct {
	r   io.Reader
	buf [headBytes]byte
	n   int
}

func (h *headHashReader) Read(p []byte) (int, error) {
	n, err := h.r.Read(p)
	if n > 0 && h.n < len(h.buf) {
		h.n += copy(h.buf[h.n:], p[:n])
	}
	return n, err
}

func (h *headHashReader) hash() string {
	sum := sha256.Sum256(h.buf[:h.n])
	var hexBuf [sha256.Size * 2]byte
	hex.Encode(hexBuf[:], sum[:])
	return string(hexBuf[:])
}

// consume visits complete newline-terminated records from offset and returns
// the offset after the last complete one. A partially written tail is left
// for the next scan.
func consume(ctx context.Context, path string, offset int64, visit func([]byte)) (int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return offset, err
	}
	defer f.Close()
	return consumeFileHead(ctx, f, offset, nil, visit, nil)
}

func consumeFile(ctx context.Context, f *os.File, offset int64, visit func([]byte)) (int64, error) {
	return consumeFileHead(ctx, f, offset, nil, visit, nil)
}

func consumeFileHead(ctx context.Context, f *os.File, offset int64, hr *headHashReader, visit func([]byte), onSkipped func()) (int64, error) {
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return offset, err
	}
	src := recordReader(f)
	if hr != nil {
		hr.r = src
		src = hr
	}
	r := consumeReaderPool.Get().(*bufio.Reader)
	r.Reset(src)
	defer func() {
		r.Reset(nil)
		consumeReaderPool.Put(r)
	}()
	var long bytes.Buffer
	skipped := false
	lines := 0
	for {
		if lines%256 == 0 {
			if err := ctx.Err(); err != nil {
				return offset, err
			}
		}
		lines++
		line, err := r.ReadSlice('\n')
		size := int64(len(line))
		if errors.Is(err, bufio.ErrBufferFull) {
			long.Reset()
			skipped = false
			appendPart := func(b []byte) {
				if skipped {
					return
				}
				if long.Len()+len(b) > maxRecord {
					skipped = true
					long.Reset()
					return
				}
				long.Write(b)
			}
			appendPart(line)
			for errors.Is(err, bufio.ErrBufferFull) {
				if ctxErr := ctx.Err(); ctxErr != nil {
					return offset, ctxErr
				}
				line, err = r.ReadSlice('\n')
				size += int64(len(line))
				appendPart(line)
			}
			if ctxErr := ctx.Err(); ctxErr != nil {
				return offset, ctxErr
			}
			if errors.Is(err, io.EOF) {
				return offset, nil
			}
			if err != nil {
				return offset, err
			}
			offset += size
			if skipped {
				if onSkipped != nil {
					onSkipped()
				}
			} else if len(bytes.TrimSpace(long.Bytes())) > 0 {
				visit(long.Bytes())
			}
			continue
		}
		if errors.Is(err, io.EOF) {
			return offset, nil
		}
		if err != nil {
			return offset, err
		}
		offset += size
		if len(bytes.TrimSpace(line)) > 0 {
			visit(line)
		}
	}
}

func headHash(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	return headHashFile(f)
}

func headHashFile(f *os.File) (string, error) {
	var b [headBytes]byte
	n, err := f.ReadAt(b[:], 0)
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	sum := sha256.Sum256(b[:n])
	var hexBuf [sha256.Size * 2]byte
	hex.Encode(hexBuf[:], sum[:])
	return string(hexBuf[:]), nil
}

type sourceKey struct {
	engine, id, home, transcript string
}

func sessionSourceKey(s Session) sourceKey {
	return sourceKey{
		engine:     s.Engine,
		id:         s.ID,
		home:       filepath.Clean(s.Home),
		transcript: filepath.Clean(s.Transcript),
	}
}

func (ix *Index) sessions() []Session { return ix.sessionsSince(time.Time{}) }

// sessionsSince is sessions() limited to records updated at or after since;
// the filter runs before the projection, so a poll over thousands of old
// records projects only the recent few.
func (ix *Index) sessionsSince(since time.Time) []Session {
	capHint := 0
	if since.IsZero() {
		capHint = len(ix.states)
	}
	out := make([]Session, 0, capHint)
	var seen map[sourceKey]int
	if capHint > 0 {
		seen = make(map[sourceKey]int, capHint)
	}
	for _, st := range ix.states {
		if st.Updated.Before(since) {
			continue
		}
		s, ok := sessionOf(st)
		if !ok {
			continue
		}
		key := sessionSourceKey(s)
		if idx, exists := seen[key]; exists {
			out[idx] = s
			continue
		}
		if seen == nil {
			seen = make(map[sourceKey]int)
		}
		seen[key] = len(out)
		out = append(out, s)
	}
	return out
}

// sessionOf projects one record file into a library entry; ok is false for a
// subagent record, an unsafe id or a file with nothing to show yet.
func sessionOf(st *fileState) (Session, bool) {
	if !safeID(st.ID) || !st.Root {
		return Session{}, false
	}
	native := nativeTitle(st)
	if st.Messages == 0 && native == "" && st.FirstPrompt == "" {
		return Session{}, false
	}
	return projectSession(st, native), true
}

func projectSession(st *fileState, native string) Session {
	s := Session{
		Engine: st.Engine, ID: st.ID, NativeTitle: native, FirstPrompt: st.FirstPrompt, RecentPrompt: st.RecentPrompt, FirstReply: st.FirstReply, Empty: st.Messages == 0 && st.FirstPrompt == "",
		CWD: st.CWD, Created: st.Created, Updated: st.Updated, Messages: st.Messages,
		Origin: st.Origin, Kind: KindOf(st.Engine, st.Origin), Home: st.Home, Transcript: st.Path,
		recordSize: st.Size, recordModTime: st.ModTime, recordHead: st.Head,
	}
	if st.Interactive {
		s.Kind = KindInteractive
	}
	s.Title = sessionTitle(st, native)
	if st.Engine == "claude" {
		s.CustomTitle = model.TitleLine(st.CustomTitle)
	}
	return s
}

// safeID accepts the native id forms (UUIDs) only. The id becomes a CLI
// argument of resume/fork, so a record must not be able to smuggle an option
// such as "--dangerously-bypass-approvals-and-sandbox" into it.
func safeID(id string) bool {
	if id == "" || len(id) > 128 || id[0] == '-' {
		return false
	}
	for _, r := range id {
		if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r == '-' || r == '_') {
			return false
		}
	}
	return true
}

func nativeTitle(st *fileState) string {
	for _, title := range []string{st.CustomTitle, st.AITitle, st.Summary} {
		if title != "" {
			return model.TitleLine(title)
		}
	}
	return ""
}

func sessionTitle(st *fileState, native string) string {
	if native != "" {
		return native
	}
	if st.FirstPrompt != "" {
		return model.Clip(PromptTheme(st.FirstPrompt), 40)
	}
	// No native title and no prompt: the server's title formatter shows
	// 新会话 rather than falling back to the directory or project name.
	return ""
}

type sessionRawJSON []byte

func (r *sessionRawJSON) UnmarshalJSON(b []byte) error {
	*r = b
	return nil
}

type indexTextBlock struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type claudeIndexWire struct {
	Type              string         `json:"type"`
	Timestamp         string         `json:"timestamp"`
	UUID              string         `json:"uuid"`
	SessionID         string         `json:"sessionId"`
	CWD               string         `json:"cwd"`
	Entrypoint        string         `json:"entrypoint"`
	CustomTitle       *string        `json:"customTitle"`
	AITitle           string         `json:"aiTitle"`
	Summary           string         `json:"summary"`
	IsSidechain       bool           `json:"isSidechain"`
	IsCompactSummary  bool           `json:"isCompactSummary"`
	IsMeta            bool           `json:"isMeta"`
	IsAPIErrorMessage bool           `json:"isApiErrorMessage"`
	PromptSource      string         `json:"promptSource"`
	TurnOrigin        string         `json:"turnOrigin"`
	Origin            sessionRawJSON `json:"origin"`
	Message           sessionRawJSON `json:"message"`
}

type codexIndexWire struct {
	Type      string         `json:"type"`
	Timestamp string         `json:"timestamp"`
	Payload   sessionRawJSON `json:"payload"`
	Metadata  struct {
		CompactionOutput bool `json:"compaction_output"`
	} `json:"metadata"`
}

func decodeIndexContent(raw sessionRawJSON) (isStr bool, strVal string, blocks []indexTextBlock, fallback bool) {
	b := bytes.TrimSpace(raw)
	if len(b) == 0 || bytes.Equal(b, []byte("null")) {
		return false, "", nil, false
	}
	switch b[0] {
	case '"':
		if err := json.Unmarshal(b, &strVal); err != nil {
			var te *json.UnmarshalTypeError
			return false, "", nil, errors.As(err, &te)
		}
		return true, strVal, nil, false
	case '[':
		if err := json.Unmarshal(b, &blocks); err != nil {
			var te *json.UnmarshalTypeError
			return false, "", nil, errors.As(err, &te)
		}
		return false, "", blocks, false
	}
	return false, "", nil, false
}

func replyPreviewWire(isStr bool, strVal string, blocks []indexTextBlock) string {
	oneLine := func(raw string) string {
		return model.OneLineBounded(redact.Text(raw), firstReplyLimit)
	}
	if isStr {
		return oneLine(strVal)
	}
	for i := range blocks {
		switch blocks[i].Type {
		case "text", "output_text", "Text":
			if text := oneLine(blocks[i].Text); text != "" {
				return text
			}
		}
	}
	return ""
}

func codexUserContentTextWire(isStr bool, strVal string, blocks []indexTextBlock) string {
	if isStr {
		return strVal
	}
	var parts []string
	blockType := func(k int) string { return blocks[k].Type }
	blockText := func(k int) string { return blocks[k].Text }
	for i := range blocks {
		switch blocks[i].Type {
		case "text", "input_text", "output_text":
			if providers.IsCodexImageFramingBlock(i, len(blocks), blockType, blockText) {
				continue
			}
			if blocks[i].Text != "" {
				parts = append(parts, blocks[i].Text)
			}
		}
	}
	return strings.Join(parts, "\n")
}

func claudeUserPromptTextWire(isStr bool, strVal string, blocks []indexTextBlock) string {
	if isStr {
		if strVal == "" || providers.IsHarnessInjectedUserText(strVal) {
			return ""
		}
		return strVal
	}
	var first string
	var parts []string
	for i := range blocks {
		if blocks[i].Type != "text" {
			continue
		}
		t := blocks[i].Text
		if strings.TrimSpace(t) == "" || providers.IsHarnessInjectedUserText(t) {
			continue
		}
		if first == "" && parts == nil {
			first = t
		} else {
			if parts == nil {
				parts = []string{first}
			}
			parts = append(parts, t)
		}
	}
	if parts != nil {
		return strings.Join(parts, "\n")
	}
	return first
}

func noteClaudeSessionPromptKeys(st *fileState, uuid, originMsgID string) bool {
	if uuid == "" && originMsgID == "" {
		return true
	}
	var peerKey string
	if originMsgID != "" {
		peerKey = "peer_msg:" + originMsgID
	}
	if st.seenPrompts != nil {
		if uuid != "" && st.seenPrompts.seen[uuid] {
			return false
		}
		if peerKey != "" && st.seenPrompts.seen[peerKey] {
			return false
		}
	} else {
		st.seenPrompts = &promptSet{seen: map[string]bool{}}
	}
	if uuid != "" {
		st.seenPrompts.add(uuid)
	}
	if peerKey != "" {
		st.seenPrompts.add(peerKey)
	}
	return true
}

func isClaudeTitleType(t string) bool {
	return t == "custom-title" || t == "ai-title" || t == "summary"
}

func parseLine(engine string, st *fileState, line []byte) string {
	if !relevant(engine, st, line) {
		return "" // tool traffic and attachments are never decoded
	}
	switch engine {
	case "claude":
		if recType, ok := parseClaudeWire(st, line); ok {
			return recType
		}
	case "codex":
		if parseCodexWire(st, line) {
			return ""
		}
	}
	return parseLineObject(engine, st, line)
}

func parseLineObject(engine string, st *fileState, line []byte) string {
	var o map[string]any
	if json.Unmarshal(line, &o) != nil {
		return ""
	}
	stamp := stampOf(o["timestamp"])
	if stamp.IsZero() {
		stamp = stampOf(nested(o["attachment"], "timestamp"))
	}
	if stamp.After(st.Updated) {
		st.Updated = stamp
	}
	if !stamp.IsZero() && (st.Created.IsZero() || stamp.Before(st.Created)) {
		st.Created = stamp
	}
	switch engine {
	case "claude":
		parseClaude(st, o)
		t, _ := o["type"].(string)
		return t
	case "codex":
		parseCodex(st, o)
	}
	return ""
}

func parseClaudeWire(st *fileState, line []byte) (string, bool) {
	var w claudeIndexWire
	if err := json.Unmarshal(line, &w); err != nil {
		var te *json.UnmarshalTypeError
		return "", !errors.As(err, &te) // non-type syntax errors don't need untyped fallback
	}
	if w.Type == "attachment" {
		return "", false
	}
	var origin struct {
		Kind  string `json:"kind"`
		MsgID string `json:"msg_id"`
	}
	if ob := bytes.TrimSpace(w.Origin); len(ob) > 0 && ob[0] == '{' {
		if err := json.Unmarshal(ob, &origin); err != nil {
			var te *json.UnmarshalTypeError
			if errors.As(err, &te) {
				return "", false
			}
		}
	}
	if w.Type == "user" && origin.Kind == "peer" {
		return "", false
	}
	var isStr bool
	var strVal string
	var blocks []indexTextBlock
	needContent := (w.Type == "user" && !w.IsSidechain && !w.IsCompactSummary && !w.IsMeta && !(origin.Kind == "task-notification" && w.PromptSource == "system" && w.TurnOrigin == "task_notification")) ||
		(w.Type == "assistant" && st.FirstReply == "" && st.FirstPrompt != "" && !w.IsSidechain && !w.IsAPIErrorMessage)
	if needContent {
		if mb := bytes.TrimSpace(w.Message); len(mb) > 0 && mb[0] == '{' {
			var msg struct {
				Content sessionRawJSON `json:"content"`
			}
			if err := json.Unmarshal(mb, &msg); err != nil {
				var te *json.UnmarshalTypeError
				if errors.As(err, &te) {
					return "", false
				}
			} else {
				var fb bool
				isStr, strVal, blocks, fb = decodeIndexContent(msg.Content)
				if fb {
					return "", false
				}
			}
		}
	}

	stamp := parseTimestamp(w.Timestamp)
	if stamp.After(st.Updated) {
		st.Updated = stamp
	}
	if !stamp.IsZero() && (st.Created.IsZero() || stamp.Before(st.Created)) {
		st.Created = stamp
	}
	if w.SessionID != "" {
		st.ID = w.SessionID
	}
	if w.CWD != "" {
		st.CWD = w.CWD
	}
	noteOrigin(st, "claude", w.Entrypoint)
	switch w.Type {
	case "custom-title":
		if w.CustomTitle != nil {
			st.CustomTitle = model.TitleLine(*w.CustomTitle)
		}
	case "ai-title":
		if v := model.TitleLine(w.AITitle); v != "" {
			st.AITitle = v
		}
	case "summary":
		if v := model.TitleLine(w.Summary); v != "" {
			st.Summary = v
		}
	case "assistant":
		if needContent {
			st.FirstReply = replyPreviewWire(isStr, strVal, blocks)
		}
	case "user":
		if !needContent {
			return w.Type, true
		}
		raw := claudeUserPromptTextWire(isStr, strVal, blocks)
		if strings.TrimSpace(raw) == "" {
			return w.Type, true
		}
		text, ok := promptText(raw)
		if !ok {
			return w.Type, true
		}
		if !noteClaudeSessionPromptKeys(st, w.UUID, origin.MsgID) {
			return w.Type, true
		}
		st.Messages++
		st.RecentPrompt = text
		if st.FirstPrompt == "" {
			st.FirstPrompt = text
		}
	}
	return w.Type, true
}

func parseCodexWire(st *fileState, line []byte) bool {
	var w codexIndexWire
	if err := json.Unmarshal(line, &w); err != nil {
		var te *json.UnmarshalTypeError
		return !errors.As(err, &te)
	}
	pb := bytes.TrimSpace(w.Payload)
	isObj := len(pb) > 0 && pb[0] == '{'

	switch w.Type {
	case "session_meta":
		var p struct {
			ID             string         `json:"id"`
			CWD            string         `json:"cwd"`
			Originator     string         `json:"originator"`
			Source         sessionRawJSON `json:"source"`
			ParentThreadID string         `json:"parent_thread_id"`
		}
		if isObj {
			if err := json.Unmarshal(pb, &p); err != nil {
				var te *json.UnmarshalTypeError
				if errors.As(err, &te) {
					return false
				}
			}
		}
		origin := p.Originator
		parent := p.ParentThreadID
		if sb := bytes.TrimSpace(p.Source); len(sb) > 0 {
			switch sb[0] {
			case '"':
				if origin == "" {
					_ = json.Unmarshal(sb, &origin)
				}
			case '{':
				if parent == "" {
					var src struct {
						Subagent struct {
							ThreadSpawn struct {
								ParentThreadID string `json:"parent_thread_id"`
							} `json:"thread_spawn"`
						} `json:"subagent"`
					}
					if err := json.Unmarshal(sb, &src); err != nil {
						var te *json.UnmarshalTypeError
						if errors.As(err, &te) {
							return false
						}
					}
					parent = src.Subagent.ThreadSpawn.ParentThreadID
				}
			}
		}
		stamp := parseTimestamp(w.Timestamp)
		if stamp.After(st.Updated) {
			st.Updated = stamp
		}
		if !stamp.IsZero() && (st.Created.IsZero() || stamp.Before(st.Created)) {
			st.Created = stamp
		}
		if p.ID != "" {
			st.ID = p.ID
		}
		if p.CWD != "" {
			st.CWD = p.CWD
		}
		noteOrigin(st, "codex", origin)
		st.Root = parent == ""
		return true

	case "response_item":
		if w.Metadata.CompactionOutput {
			stamp := parseTimestamp(w.Timestamp)
			if stamp.After(st.Updated) {
				st.Updated = stamp
			}
			if !stamp.IsZero() && (st.Created.IsZero() || stamp.Before(st.Created)) {
				st.Created = stamp
			}
			return true
		}
		var p struct {
			Type    string         `json:"type"`
			Role    string         `json:"role"`
			Content sessionRawJSON `json:"content"`
		}
		if isObj {
			if err := json.Unmarshal(pb, &p); err != nil {
				var te *json.UnmarshalTypeError
				if errors.As(err, &te) {
					return false
				}
			}
		}
		var isStr bool
		var strVal string
		var blocks []indexTextBlock
		if p.Type == "message" && (p.Role == "user" || (p.Role == "assistant" && st.FirstReply == "" && st.FirstPrompt != "")) {
			var fb bool
			isStr, strVal, blocks, fb = decodeIndexContent(p.Content)
			if fb {
				return false
			}
		}
		stamp := parseTimestamp(w.Timestamp)
		if stamp.After(st.Updated) {
			st.Updated = stamp
		}
		if !stamp.IsZero() && (st.Created.IsZero() || stamp.Before(st.Created)) {
			st.Created = stamp
		}
		if p.Type != "message" {
			return true
		}
		if p.Role == "assistant" {
			if st.FirstReply == "" && st.FirstPrompt != "" {
				st.FirstReply = replyPreviewWire(isStr, strVal, blocks)
			}
			return true
		}
		if p.Role != "user" {
			return true
		}
		text, ok := promptText(codexUserContentTextWire(isStr, strVal, blocks))
		if !ok {
			return true
		}
		st.Messages++
		st.RecentPrompt = text
		if st.FirstPrompt == "" {
			st.FirstPrompt = text
		}
		return true

	case "event_msg":
		var p struct {
			Type            string         `json:"type"`
			Message         string         `json:"message"`
			TurnAttribution sessionRawJSON `json:"turn_attribution"`
			Item            sessionRawJSON `json:"item"`
		}
		if isObj {
			if err := json.Unmarshal(pb, &p); err != nil {
				var te *json.UnmarshalTypeError
				if errors.As(err, &te) {
					return false
				}
			}
		}
		var turnTrigger string
		var itemType string
		var isStr bool
		var strVal string
		var blocks []indexTextBlock
		switch p.Type {
		case "task_started":
			if tb := bytes.TrimSpace(p.TurnAttribution); len(tb) > 0 && tb[0] == '{' {
				var ta struct {
					TurnTrigger string `json:"turn_trigger"`
				}
				if err := json.Unmarshal(tb, &ta); err != nil {
					var te *json.UnmarshalTypeError
					if errors.As(err, &te) {
						return false
					}
				}
				turnTrigger = ta.TurnTrigger
			}
		case "item_completed":
			if st.FirstReply == "" && st.FirstPrompt != "" {
				if ib := bytes.TrimSpace(p.Item); len(ib) > 0 && ib[0] == '{' {
					var item struct {
						Type    string         `json:"type"`
						Content sessionRawJSON `json:"content"`
					}
					if err := json.Unmarshal(ib, &item); err != nil {
						var te *json.UnmarshalTypeError
						if errors.As(err, &te) {
							return false
						}
					}
					itemType = item.Type
					if itemType == "AgentMessage" {
						var fb bool
						isStr, strVal, blocks, fb = decodeIndexContent(item.Content)
						if fb {
							return false
						}
					}
				}
			}
		}
		stamp := parseTimestamp(w.Timestamp)
		if stamp.After(st.Updated) {
			st.Updated = stamp
		}
		if !stamp.IsZero() && (st.Created.IsZero() || stamp.Before(st.Created)) {
			st.Created = stamp
		}
		switch p.Type {
		case "task_started":
			if turnTrigger == "user" {
				st.Interactive = true
			}
		case "agent_message":
			if st.FirstReply == "" && st.FirstPrompt != "" {
				st.FirstReply = replyPreviewWire(true, p.Message, nil)
			}
		case "item_completed":
			if st.FirstReply == "" && st.FirstPrompt != "" && itemType == "AgentMessage" {
				st.FirstReply = replyPreviewWire(isStr, strVal, blocks)
			}
		case "user_message":
			if text, ok := promptText(p.Message); ok {
				st.RecentPrompt = text
				if st.FirstPrompt == "" {
					st.FirstPrompt = text
				}
			}
		}
		return true

	default:
		stamp := parseTimestamp(w.Timestamp)
		if stamp.After(st.Updated) {
			st.Updated = stamp
		}
		if !stamp.IsZero() && (st.Created.IsZero() || stamp.Before(st.Created)) {
			st.Created = stamp
		}
		return true
	}
}

// relevant recognizes only records the library needs: a user prompt, the
// CLI's own title records, and assistant records until the first visible reply
// is known. Native attachments and tool output are usually the bulk of a
// transcript and are skipped without a JSON decode.
//
// A record's type is not always a leading field: Claude writes an assistant
// record's top-level type after message.content, so a long answer sits past
// the head window. providers.SearchRecordRole reads only the leading fields
// and answers "?" when they do not decide; such a record is decoded until the
// first reply is known instead of being mistaken for tool traffic. The decoded
// type then decides what it is, so text that merely contains a type spelling
// can never classify a record.
var (
	typeTagSystem       = []byte(`"type":"system"`)
	typeTagCustomTitle  = []byte(`"type":"custom-title"`)
	typeTagAITitle      = []byte(`"type":"ai-title"`)
	typeTagSummary      = []byte(`"type":"summary"`)
	typeTagSessionMeta  = []byte(`"type":"session_meta"`)
	typeTagMessage      = []byte(`"type":"message"`)
	typeTagEventMsg     = []byte(`"type":"event_msg"`)
	typeTagUserMessage  = []byte(`"type":"user_message"`)
	typeTagTaskStarted  = []byte(`"type":"task_started"`)
	typeTagAgentMessage = []byte(`"type":"agent_message"`)
	typeTagAgentMsgCap  = []byte(`"type":"AgentMessage"`)
)

func relevant(engine string, st *fileState, line []byte) bool {
	head := line
	if len(head) > 2048 {
		head = head[:2048]
	}
	switch engine {
	case "claude":
		switch providers.SearchRecordRole("claude", head) {
		case "user":
			return true
		case "assistant":
			return st.FirstReply == ""
		case "?":
			// "?" is an assistant record whose type follows its content (the
			// CLI's own order), or an attachment whose nested object precedes
			// its top-level type. Decode assistant lines until the first reply
			// is known, and always keep queued_command attachments.
			return st.FirstReply == "" || providers.ClaudeQueuedAttachmentPrefix(head)
		}
		// A title or system record: those write their type as a leading field.
		return bytes.Contains(head, typeTagSystem) || bytes.Contains(head, typeTagCustomTitle) ||
			bytes.Contains(head, typeTagAITitle) || bytes.Contains(head, typeTagSummary)
	case "codex":
		if bytes.Contains(head, typeTagSessionMeta) {
			return true
		}
		switch providers.SearchRecordRole("codex", head) {
		case "user":
			return true
		case "assistant":
			return st.FirstReply == ""
		case "?":
			// A message-shaped record whose role is missing; tool traffic and
			// inter-agent messages stay out of the decode path.
			return bytes.Contains(head, typeTagMessage)
		}
		if bytes.Contains(head, typeTagEventMsg) {
			return bytes.Contains(head, typeTagUserMessage) || bytes.Contains(head, typeTagTaskStarted) ||
				st.FirstReply == "" && (bytes.Contains(head, typeTagAgentMessage) || bytes.Contains(head, typeTagAgentMsgCap))
		}
	}
	return false
}

func parseClaude(st *fileState, o map[string]any) {
	if id := str(o["sessionId"]); id != "" {
		st.ID = id
	}
	if cwd := str(o["cwd"]); cwd != "" {
		st.CWD = cwd
	}
	noteOrigin(st, "claude", str(o["entrypoint"]))
	switch str(o["type"]) {
	case "custom-title":
		if raw, ok := o["customTitle"].(string); ok {
			st.CustomTitle = model.TitleLine(raw)
		}
	case "ai-title":
		if v := model.TitleLine(str(o["aiTitle"])); v != "" {
			st.AITitle = v
		}
	case "summary":
		if v := model.TitleLine(str(o["summary"])); v != "" {
			st.Summary = v
		}
	case "assistant":
		if st.FirstReply != "" || st.FirstPrompt == "" {
			return
		}
		// Reuse the record rules the full-text search already applies: a
		// sidechain, meta or API-error record is not a reply, and a record
		// without visible text (thinking/tool_use only) yields none.
		if msg, ok := providers.SearchMessageOf("claude", o); !ok || msg.Role != "assistant" {
			return
		}
		st.FirstReply = replyPreview(obj(o["message"])["content"])
	case "user", "attachment":
		raw, persona, ok := providers.ClaudeSessionPrompt(o)
		if !ok {
			return
		}
		var text string
		if persona {
			text = model.OneLineBounded(raw, firstPromptLimit)
			if text == "" {
				return
			}
		} else {
			text, ok = promptText(raw)
			if !ok {
				return
			}
		}
		if !noteClaudeSessionPrompt(st, o) {
			return
		}
		st.Messages++
		st.RecentPrompt = text
		if st.FirstPrompt == "" {
			st.FirstPrompt = text
		}
	}
}

func noteClaudeSessionPrompt(st *fileState, o map[string]any) bool {
	keys := providers.ClaudeCommandKeys(o)
	if len(keys) == 0 {
		return true
	}
	if st.seenPrompts != nil {
		for _, k := range keys {
			if st.seenPrompts.seen[k] {
				return false
			}
		}
	} else {
		st.seenPrompts = &promptSet{seen: map[string]bool{}}
	}
	for _, k := range keys {
		st.seenPrompts.add(k)
	}
	return true
}

func parseCodex(st *fileState, o map[string]any) {
	p := obj(o["payload"])
	switch str(o["type"]) {
	case "session_meta":
		if id := str(p["id"]); id != "" {
			st.ID = id
		}
		if cwd := str(p["cwd"]); cwd != "" {
			st.CWD = cwd
		}
		noteOrigin(st, "codex", codexOrigin(p))
		parent := str(p["parent_thread_id"])
		if parent == "" {
			parent = str(nested(p["source"], "subagent", "thread_spawn", "parent_thread_id"))
		}
		st.Root = parent == ""
	case "response_item":
		if obj(o["metadata"])["compaction_output"] == true {
			return
		}
		if str(p["type"]) != "message" {
			return
		}
		if str(p["role"]) == "assistant" {
			if st.FirstReply == "" && st.FirstPrompt != "" {
				st.FirstReply = replyPreview(p["content"])
			}
			return
		}
		// Only user messages pass relevant() after the first reply is known.
		// Injected context (AGENTS.md, <environment_context>) is not a prompt.
		// Some CLI versions also write a user_message event per prompt; that one
		// is not counted again.
		if str(p["role"]) != "user" {
			return
		}
		text, ok := promptText(codexUserContentText(p["content"]))
		if !ok {
			return
		}
		st.Messages++
		st.RecentPrompt = text
		if st.FirstPrompt == "" {
			st.FirstPrompt = text
		}
	case "event_msg":
		if str(p["type"]) == "task_started" {
			// A TUI turn: codex resume writes no new session_meta, only
			// turn_trigger "user" (codex exec turns are "exec").
			if str(nested(p["turn_attribution"], "turn_trigger")) == "user" {
				st.Interactive = true
			}
			return
		}
		if str(p["type"]) == "agent_message" {
			if st.FirstReply == "" && st.FirstPrompt != "" {
				st.FirstReply = replyPreview(str(p["message"]))
			}
			return
		}
		if str(p["type"]) == "item_completed" {
			if st.FirstReply != "" || st.FirstPrompt == "" {
				return
			}
			// Codex 0.163 writes the visible assistant item as AgentMessage
			// with Text blocks; the search extractor already knows that shape.
			if msg, ok := providers.SearchMessageOf("codex", o); ok && msg.Role == "assistant" {
				st.FirstReply = replyPreview(obj(p["item"])["content"])
			}
			return
		}
		if str(p["type"]) != "user_message" {
			return
		}
		if text, ok := promptText(str(p["message"])); ok {
			st.RecentPrompt = text
			if st.FirstPrompt == "" {
				st.FirstPrompt = text
			}
		}
	}
}

// Session kinds (FT90-01).
const (
	KindInteractive = "interactive" // a person at the CLI, its IDE or desktop app
	KindHeadless    = "headless"    // a program: claude -p, an SDK, codex exec
)

// KindOf classifies a recorded origin. Only origins the CLIs write for a
// program are headless; an unknown or missing one (a record from before
// the CLI wrote it) is interactive, so a person's session is never hidden.
func KindOf(engine, origin string) string {
	switch engine {
	case "claude":
		// sdk-cli is claude -p, sdk-ts/sdk-py the Agent SDKs; cli, claude-vscode
		// and claude-desktop are a person's.
		if strings.HasPrefix(origin, "sdk-") || origin == "claude-code-github-action" {
			return KindHeadless
		}
	case "codex":
		// codex exec writes originator codex_exec (older ones only source
		// "exec"); the SDK runs codex exec under codex_sdk_ts.
		if origin == "codex_exec" || origin == "exec" || strings.HasPrefix(origin, "codex_sdk") {
			return KindHeadless
		}
	}
	return KindInteractive
}

// codexOrigin is session_meta's originator, or its source string for a CLI
// that wrote no originator.
func codexOrigin(meta map[string]any) string {
	if v := str(meta["originator"]); v != "" {
		return v
	}
	return str(meta["source"])
}

// noteOrigin records the first origin and whether any record's is a
// person's.
func noteOrigin(st *fileState, engine, origin string) {
	if origin == "" {
		return
	}
	if st.Origin == "" {
		st.Origin = origin
	}
	if KindOf(engine, origin) == KindInteractive {
		st.Interactive = true
	}
}

// stripLeadingPastedTags slices off leading <pasted_content...> and
// </pasted_content...> wrappers (plus intervening ASCII whitespace) in O(tag)
// without matching tags like <pasted_content_extra>. Used as a fallback when a
// truncated prefix cuts off before the closing tag.
func stripLeadingPastedTags(s string) string {
	for {
		s = strings.TrimLeft(s, " \t\r\n\f\v")
		if len(s) == 0 || s[0] != '<' {
			return s
		}
		rest := s[1:]
		if strings.HasPrefix(rest, "/") {
			rest = rest[1:]
		}
		const name = "pasted_content"
		if !strings.HasPrefix(rest, name) {
			return s
		}
		after := rest[len(name):]
		if len(after) == 0 {
			return s
		}
		switch after[0] {
		case '>':
			s = after[1:]
		case ' ', '\t', '\r', '\n', '\f', '\v':
			closeIdx := strings.IndexByte(after, '>')
			if closeIdx < 0 || strings.IndexByte(after[:closeIdx], '<') >= 0 {
				return s
			}
			s = after[closeIdx+1:]
		default:
			return s
		}
	}
}

// promptText normalizes one native user message into the bounded one-line form
// the index stores, and reports whether it is a prompt worth keeping. Harness
// rejection runs before stripping <pasted_content> so user-pasted logs stay
// indexed while top-level harness injections remain excluded.
func promptText(raw string) (string, bool) {
	trimmed := strings.TrimLeft(raw, " \t\r\n\f\v")
	if trimmed == "" || !providers.ChatUserTextWanted(trimmed) || strings.HasPrefix(trimmed, "Caveat:") || strings.HasPrefix(trimmed, "<permissions instructions>") {
		return "", false
	}
	s := stripLeadingPastedTags(providers.UnwrapPastedContent(trimmed))
	text := model.OneLineBounded(s, firstPromptLimit)
	if text == "" {
		return "", false
	}
	return text, true
}

// replyPreview takes the first readable text block, never thinking or tool
// blocks. Mask the complete block before shortening it: a credential cut in
// half would no longer have the shape redact.Text recognizes (BG450-01).
func replyPreview(v any) string {
	oneLine := func(raw string) string {
		return model.OneLineBounded(redact.Text(raw), firstReplyLimit)
	}
	switch value := v.(type) {
	case string:
		return oneLine(value)
	case []any:
		for _, chunk := range value {
			c := obj(chunk)
			switch str(c["type"]) {
			case "text", "output_text", "Text":
				if text := oneLine(str(c["text"])); text != "" {
					return text
				}
			}
		}
	}
	return ""
}

func codexUserContentText(v any) string {
	switch value := v.(type) {
	case string:
		return value
	case []any:
		var parts []string
		blockType := func(k int) string { return str(obj(value[k])["type"]) }
		blockText := func(k int) string { return str(obj(value[k])["text"]) }
		for i, chunk := range value {
			c := obj(chunk)
			switch str(c["type"]) {
			case "text", "input_text", "output_text":
				if providers.IsCodexImageFramingBlock(i, len(value), blockType, blockText) {
					continue
				}
				if t := str(c["text"]); t != "" {
					parts = append(parts, t)
				}
			}
		}
		return strings.Join(parts, "\n")
	}
	return ""
}

func codexMetaID(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	r := bufio.NewReaderSize(io.LimitReader(f, maxRecord+1), 64*1024)
	line, err := r.ReadString('\n')
	if len(line) > maxRecord || err != nil && line == "" {
		return ""
	}
	var meta struct {
		Type    string `json:"type"`
		Payload struct {
			ID string `json:"id"`
		} `json:"payload"`
	}
	if err := json.Unmarshal([]byte(line), &meta); err != nil {
		var te *json.UnmarshalTypeError
		if errors.As(err, &te) {
			var o map[string]any
			if json.Unmarshal([]byte(line), &o) == nil && str(o["type"]) == "session_meta" {
				return str(obj(o["payload"])["id"])
			}
		}
		return ""
	}
	if meta.Type != "session_meta" {
		return ""
	}
	return meta.Payload.ID
}

// threadTitles is codexThreadTitles, read again only when session_index.jsonl
// changed size or mtime (S11: it was read on every scan).
func (ix *Index) threadTitles(home string) map[string]string {
	path := filepath.Join(home, "session_index.jsonl")
	info, err := os.Stat(path)
	if err != nil {
		// An observed removal must also invalidate a later same-size/mtime
		// recreation. A missing index means no native titles; other failures
		// retain the last good ones until the next successful read.
		delete(ix.titleCache, path)
		if errors.Is(err, os.ErrNotExist) {
			return map[string]string{}
		}
		return nil
	}
	if c, ok := ix.titleCache[path]; ok && c.size == info.Size() && c.mtime.Equal(info.ModTime()) {
		return c.titles
	}
	titles := codexThreadTitles(home)
	if ix.titleCache == nil {
		ix.titleCache = map[string]titleCache{}
	}
	ix.titleCache[path] = titleCache{size: info.Size(), mtime: info.ModTime(), titles: titles}
	return titles
}

type titleCache struct {
	size   int64
	mtime  time.Time
	titles map[string]string
}

// codexThreadTitles reads the CLI's own session index, where a Codex thread
// may have a native name. Failure is silent: titles then fall back to the
// first prompt.
func codexThreadTitles(home string) map[string]string {
	path := filepath.Join(home, "session_index.jsonl")
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	out := map[string]string{}
	type indexRow struct {
		ID         string `json:"id"`
		ThreadName string `json:"thread_name"`
	}
	for len(b) > 0 {
		var line []byte
		if i := bytes.IndexByte(b, '\n'); i >= 0 {
			line = b[:i]
			b = b[i+1:]
		} else {
			line = b
			b = nil
		}
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		var row indexRow
		if err := json.Unmarshal(line, &row); err != nil {
			var te *json.UnmarshalTypeError
			if errors.As(err, &te) {
				var o map[string]any
				if json.Unmarshal(line, &o) == nil {
					if id := str(o["id"]); id != "" {
						out[id] = model.TitleLine(str(o["thread_name"]))
					}
				}
			}
			continue
		}
		if row.ID != "" {
			out[row.ID] = model.TitleLine(row.ThreadName)
		}
	}
	return out
}

func str(v any) string { s, _ := v.(string); return s }

func obj(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

func nested(v any, keys ...string) any {
	for _, k := range keys {
		v = obj(v)[k]
	}
	return v
}

func parseTimestamp(s string) time.Time {
	if s == "" {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}
	}
	return t
}

func stampOf(v any) time.Time {
	return parseTimestamp(str(v))
}

func (ix *Index) cacheLocation() (string, error) {
	if ix.opts.CacheDir != "" {
		return filepath.Join(ix.opts.CacheDir, "index.json"), nil
	}
	base, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "loom", "sessions", "index.json"), nil
}

// loadCache reads a reusable index. needsPersist is true for a cache written
// by an older compatible version: its states are valid as-is but must be
// rewritten to the current version on the next scan save. A cache below
// minCacheVersion, or an unreadable one, yields an empty index.
func loadCache(path string) (files map[string]*fileState, needsPersist bool) {
	var c cacheFile
	b, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(b, &c) != nil || c.Files == nil || c.Version < minCacheVersion || c.Version > cacheVersion {
		return map[string]*fileState{}, false
	}
	return c.Files, c.Version != cacheVersion
}

// cleanCacheTemps removes temporary cache files left by a killed write.
func cleanCacheTemps(path string) {
	dir := filepath.Dir(path)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".index-") {
			_ = os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}

func saveCache(path string, states map[string]*fileState) error {
	dir := filepath.Dir(path)
	if err := paths.PrivateDir(dir); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".index-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err := f.Chmod(0600); err != nil {
		f.Close()
		return err
	}
	bw := bufio.NewWriterSize(f, 64<<10)
	enc := json.NewEncoder(bw)
	enc.SetEscapeHTML(true)
	if err := enc.Encode(cacheFile{Version: cacheVersion, Files: states}); err != nil {
		f.Close()
		return err
	}
	if err := bw.Flush(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}
