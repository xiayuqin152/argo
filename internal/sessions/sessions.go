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
	"slices"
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
	// Rebuild Claude for launch cwd (v13), replayed prompts and rename
	// timestamps (v14). Codex offsets remain valid from v12.
	cacheVersion    = 14
	minCacheVersion = 12
	// maxRecord bounds one decoded JSONL record. Longer records are skipped
	// (their bytes still advance the offset); native attachments can be large.
	maxRecord = 8 << 20
	// headBytes bounds the prefix checked for in-place changes.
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
	Home       string `json:"-"`
	Transcript string `json:"-"`
	record     recordVersion
}

// Keep the index's file identity with the record through live and ended views.
type recordVersion struct {
	stamp      providers.TranscriptStamp
	head, tail string
	offset     int64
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
	vaultDirty          bool            // native changes since the last scan began
	opts                Options
	purged              atomic.Uint64 // purges seen; atomic so vaultMu readers never take mu

	favoritesMu       sync.Mutex
	favoritesLoaded   bool
	favorites         map[string]bool
	favoritesRevision uint64

	mu          sync.Mutex
	trashMu     sync.Mutex // serializes trash moves, restores and TTL purges
	cachePath   string
	states      map[string]*fileState
	loaded      bool
	extraClaude []string // additional homes from AddHome, independent of profile edits
	extraCodex  []string

	profileClaude  []string
	profileCodex   []string
	scannedClaude  []string // physical homes of the last completed scan
	scannedCodex   []string
	scanningClaude []string // physical homes of the currently running scan
	scanningCodex  []string
	homesGen       uint64 // bumped when profile or extra homes change
	// unsaved marks states Touch advanced; the next scan persists them.
	unsaved bool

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
	FirstReply string `json:"first_reply,omitempty"`
	// statefile:discard-safe sessions-index: 旧版丢弃末尾摘要后，记录增长时会从头扫描并重建摘要。
	Tail     string    `json:"tail,omitempty"`
	Messages int       `json:"messages,omitempty"`
	Created  time.Time `json:"created,omitempty"`
	Updated  time.Time `json:"updated,omitempty"`
	Root     bool      `json:"root"`
	Origin   string    `json:"origin,omitempty"`
	// Interactive: some record was written by a person at the CLI (BG120-01).
	Interactive bool `json:"interactive,omitempty"`
	providers.TranscriptStamp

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
func New(opts Options) *Index {
	ix := &Index{opts: opts}
	ix.purged.Store(purges.Load())
	return ix
}

// cacheKind is the history index in the D68 inventory: a cache rebuilt from
// the native records, which copies their titles and first prompts, so the
// purge of internal data drops it (BG123-01).
var cacheKind = statefile.Register(statefile.Kind{
	Name: "sessions-index", Label: "历史会话索引缓存", Current: cacheVersion, Cache: true,
	Text: statefile.UserText, Purge: purgeCache,
})

// purges counts purgeCache and statefile.TextRewritten notifications; an Index
// that saw fewer drops its in-memory copy and cache before reading or saving.
var purges atomic.Uint64

var _ = statefile.OnTextRewritten(func() {
	if err := purgeCache(); err != nil {
		log.Printf("sessions: purge index after text rewrite: %v", err)
	}
})

func (ix *Index) purgePending() bool {
	return purges.Load() != ix.purged.Load()
}

func dropCacheFile(cache string) {
	if cache == "" {
		return
	}
	if err := os.Remove(cache); err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Printf("sessions: drop the purged index %s: %v", cache, err)
	}
	cleanCacheTemps(cache)
}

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
	if ix.purgePending() {
		status := ix.vaultStatus
		status.Updated = time.Time{}
		status.SourceErrors = nil
		ix.vaultMu.Unlock()
		return []Session{}, status, nil
	}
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
	if ix.purgePending() {
		return Session{}, false, nil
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

// HomeSet is a single resolved snapshot of the index's physical native homes.
type HomeSet struct {
	Claude  []string
	Codex   []string
	Changed bool
}

// Has checks that a session's physical home belongs to this resolved set.
func (h HomeSet) Has(s Session) bool {
	return s.inHomes(h.Claude, h.Codex)
}

// Filter drops withdrawn sources from a snapshot copy without re-resolving
// symlinks on disk.
func (h HomeSet) Filter(list []Session) []Session {
	return slices.DeleteFunc(list, func(s Session) bool { return !h.Has(s) })
}

// Select chooses a snapshot row and verifies its physical home against h.
func (h HomeSet) Select(list []Session, engine, id string, selection Selection) (Session, bool, error) {
	s, ok, err := Select(list, engine, id, selection)
	if ok && !h.Has(s) {
		return Session{}, false, ErrSourceChanged
	}
	return s, ok, err
}

// SetProfileHomes replaces the current configuration and login directories,
// keeping independently registered launches. It returns the resolved physical
// homes and reports whether the snapshot needs a scan before searching. A
// symlink can move without a config edit.
func (ix *Index) SetProfileHomes(profiles []model.Profile, env []string) HomeSet {
	var claude, codex []string
	if len(env) != 0 {
		if c, _ := providers.NativeHomePath(model.Profile{Engine: "claude"}, env); filepath.IsAbs(c) {
			claude = append(claude, c)
		}
		if x, _ := providers.NativeHomePath(model.Profile{Engine: "codex"}, env); filepath.IsAbs(x) {
			codex = append(codex, x)
		}
	}
	for _, p := range profiles {
		if !filepath.IsAbs(p.NativeHome) {
			continue
		}
		switch p.Engine {
		case "claude":
			claude = append(claude, p.NativeHome)
		case "codex":
			codex = append(codex, p.NativeHome)
		}
	}
	ix.mu.Lock()
	if !slices.Equal(claude, ix.profileClaude) || !slices.Equal(codex, ix.profileCodex) {
		ix.profileClaude, ix.profileCodex = claude, codex
		ix.homesGen++
	}
	gen := ix.homesGen
	rawClaude, rawCodex := ix.rawHomesLocked()
	ix.mu.Unlock()

	resolvedClaude, resolvedCodex := dedupe(rawClaude), dedupe(rawCodex)

	ix.mu.Lock()
	changed := !slices.Equal(resolvedClaude, ix.scannedClaude) || !slices.Equal(resolvedCodex, ix.scannedCodex)
	if ix.homesGen == gen {
		// A reader joining an unchanged scan still sees the previous homes.
		// Only mark dirty when no scan is running and the published homes
		// differ, or when a running scan targets different physical homes.
		ix.vaultMu.Lock()
		if ix.vaultScan == nil {
			if changed {
				ix.vaultDirty = true
			}
		} else if !slices.Equal(resolvedClaude, ix.scanningClaude) || !slices.Equal(resolvedCodex, ix.scanningCodex) {
			ix.vaultDirty = true
		}
		ix.vaultMu.Unlock()
	}
	ix.mu.Unlock()
	return HomeSet{Claude: resolvedClaude, Codex: resolvedCodex, Changed: changed}
}

// AddHome registers an additional native home for the lifetime of the index.
// Keep distinct aliases even when they currently point at the same home.
// homes resolves and deduplicates physical directories on each scan.
func (ix *Index) AddHome(engine, home string) {
	if !filepath.IsAbs(home) {
		return
	}
	ix.mu.Lock()
	defer ix.mu.Unlock()
	switch engine {
	case "claude":
		if !slices.Contains(ix.extraClaude, home) {
			ix.extraClaude = append(ix.extraClaude, home)
			ix.homesGen++
		}
	case "codex":
		if !slices.Contains(ix.extraCodex, home) {
			ix.extraCodex = append(ix.extraCodex, home)
			ix.homesGen++
		}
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
	defer func() {
		ix.scanningClaude, ix.scanningCodex = nil, nil
		ix.endVaultScan(scanErr)
	}()
	for {
		claudeHomes, codexHomes := ix.homes()
		ix.scanningClaude, ix.scanningCodex = claudeHomes, codexHomes
		cache, err := ix.cacheLocation()
		if err != nil {
			return err
		}
		ix.loadCacheLocked(cache, false)
		startPurges := ix.purged.Load()
		prevStates := maps.Clone(ix.states)
		prevUnsaved := ix.unsaved
		ix.publishVault(prevStates)

		ix.mu.Unlock()
		next, dirty, workErr := ix.scanWork(ctx, claudeHomes, codexHomes, prevStates, prevUnsaved)
		var unsaved bool
		if workErr == nil && dirty && purges.Load() == startPurges {
			unsaved = saveCache(cache, next) != nil
		}
		ix.mu.Lock()
		if purges.Load() != startPurges {
			// A purge arrived while scanWork or saveCache ran outside ix.mu.
			// Drop any pre-purge cache file and snapshot before rebuilding.
			ix.loadCacheLocked(cache, false)
			if workErr != nil {
				return workErr
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			ix.resetVaultScanLocked()
			continue
		}
		if workErr != nil {
			return workErr
		}
		ix.states = next
		ix.scannedClaude, ix.scannedCodex = claudeHomes, codexHomes
		ix.publishVault(next)
		if dirty {
			ix.unsaved = unsaved
		}
		return nil
	}
}

// scanLocked is the synchronous scan helper used by white-box tests.
func (ix *Index) scanLocked(ctx context.Context) (scanErr error) {
	ix.beginVaultScan()
	defer func() {
		ix.scanningClaude, ix.scanningCodex = nil, nil
		ix.endVaultScan(scanErr)
	}()
	for {
		claudeHomes, codexHomes := ix.homes()
		ix.scanningClaude, ix.scanningCodex = claudeHomes, codexHomes
		cache, err := ix.cacheLocation()
		if err != nil {
			return err
		}
		ix.loadCacheLocked(cache, false)
		startPurges := ix.purged.Load()
		ix.publishVault(ix.states)
		next, dirty, err := ix.scanWork(ctx, claudeHomes, codexHomes, ix.states, ix.unsaved)
		if purges.Load() != startPurges {
			ix.loadCacheLocked(cache, false)
			if err != nil {
				return err
			}
			if cerr := ctx.Err(); cerr != nil {
				return cerr
			}
			ix.resetVaultScanLocked()
			continue
		}
		if err != nil {
			return err
		}
		var unsaved bool
		if dirty {
			// A cache failure must not hide the sessions; unsaved makes the next
			// scan retry even when no transcript changed (a rebuild is minutes).
			unsaved = saveCache(cache, next) != nil
			if purges.Load() != startPurges {
				ix.loadCacheLocked(cache, false)
				if cerr := ctx.Err(); cerr != nil {
					return cerr
				}
				ix.resetVaultScanLocked()
				continue
			}
		}
		ix.states = next
		ix.scannedClaude, ix.scannedCodex = claudeHomes, codexHomes
		ix.publishVault(next)
		if dirty {
			ix.unsaved = unsaved
		}
		return nil
	}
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
		titles := providers.CodexThreadTitles(home)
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
	ix.loadCacheLocked(cache, true)
}

func (ix *Index) loadCacheLocked(cache string, markVaultDirty bool) {
	if n := purges.Load(); n != ix.purged.Load() {
		if ix.cachePath != "" && ix.cachePath != cache {
			dropCacheFile(ix.cachePath)
		}
		dropCacheFile(cache)
		ix.states = map[string]*fileState{}
		ix.loaded, ix.cachePath, ix.unsaved = true, cache, false
		ix.clearVaultLocked(markVaultDirty)
		ix.purged.Store(n)
		return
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
	for {
		cache, err := ix.cacheLocation()
		if err != nil {
			return Session{}, false, err
		}
		ix.loadLocked(cache)
		startPurges := ix.purged.Load()
		prev := ix.states[path]
		// Keep the scan gate so states stay serialized, but do not hold ix.mu
		// while a cold record read blocks. Other observers can still read homes
		// and published metadata; peek/recent remain non-blocking as before.
		ix.mu.Unlock()
		st, changed, readErr := ix.updateDirect(ctx, engine, home, path, prev)
		ix.mu.Lock()
		if purges.Load() != startPurges {
			ix.loadLocked(cache)
			if readErr != nil {
				return Session{}, false, readErr
			}
			if err := ctx.Err(); err != nil {
				return Session{}, false, err
			}
			continue
		}
		if readErr != nil {
			return Session{}, false, readErr
		}
		if st == nil {
			if prev != nil {
				delete(ix.states, path)
				ix.unsaved = true
				if prev.Root {
					ix.InvalidateVault()
				}
			}
			return Session{}, false, nil
		}
		if engine == "codex" && st.ID != "" {
			// A native rename need not append to the rollout. Reuse the same
			// title index as a full library scan. A failed read keeps the last title.
			if titles := providers.CodexThreadTitles(home); titles != nil {
				title := titles[st.ID]
				changed = changed || st.CustomTitle != title
				st.CustomTitle = title
			}
		}
		ix.states[path] = st
		if changed || prev == nil {
			ix.unsaved = true
			if st.Root || (prev != nil && prev.Root) {
				ix.InvalidateVault()
			}
		}
		s, ok := sessionOf(st)
		return s, ok, nil
	}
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
	if ix.purgePending() {
		return
	}
	startPurges := ix.purged.Load()
	changed := false
	switch engine {
	case "codex":
		if len(ix.states) > 0 && sessionID != "" {
			var titlesByHome map[string]map[string]string
			for path, st := range ix.states {
				if st == nil || st.Engine != "codex" || st.ID != sessionID {
					continue
				}
				if home != "" && !providers.SameSessionDir(st.Home, home) {
					continue
				}
				if titlesByHome == nil {
					titlesByHome = map[string]map[string]string{}
				}
				titles, ok := titlesByHome[st.Home]
				if !ok {
					titles = providers.CodexThreadTitles(st.Home)
					titlesByHome[st.Home] = titles
				}
				if title := titles[st.ID]; titles != nil && st.CustomTitle != title {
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
			} else if canon := providers.SessionDir(transcript); canon != "" {
				for k, st := range ix.states {
					if st != nil && st.Engine == "claude" && st.ID == sessionID && providers.SessionDir(k) == canon {
						key, prev = k, st
						break
					}
				}
			}
			if prev != nil && prev.Engine == engine && prev.ID == sessionID && (home == "" || providers.SameSessionDir(prev.Home, home)) {
				homeDir, path := prev.Home, prev.Path
				ix.mu.Unlock()
				st, ch, err := ix.updateDirect(ctx, "claude", homeDir, path, prev)
				ix.mu.Lock()
				if purges.Load() != startPurges {
					return
				}
				if err == nil && st != nil {
					ix.states[key] = st
					changed = ch
				}
			}
		}
	}
	if !changed || purges.Load() != startPurges {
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
	if ix.purgePending() {
		return Session{}, false, false
	}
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
	if ix.purgePending() {
		return nil, false
	}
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

// Homes combines default, environment, launch and current profile homes.
func (ix *Index) Homes() (claude, codex []string) {
	ix.mu.Lock()
	rawClaude, rawCodex := ix.rawHomesLocked()
	ix.mu.Unlock()
	return dedupe(rawClaude), dedupe(rawCodex)
}

// HomeSet resolves the registered homes once for repeated membership checks.
func (ix *Index) HomeSet() HomeSet {
	claude, codex := ix.Homes()
	return HomeSet{Claude: claude, Codex: codex}
}

// HasHome checks that a snapshot's physical home is still registered.
func (ix *Index) HasHome(s Session) bool {
	return ix.HomeSet().Has(s)
}

// FilterHomes drops withdrawn sources from a snapshot copy while a new
// scan is pending. Resolve the directories once for the whole list.
func (ix *Index) FilterHomes(list []Session) []Session {
	return ix.HomeSet().Filter(list)
}

func (s Session) inHomes(claude, codex []string) bool {
	return s.Engine == "claude" && slices.Contains(claude, s.Home) ||
		s.Engine == "codex" && slices.Contains(codex, s.Home)
}

func (ix *Index) rawHomesLocked() (claude, codex []string) {
	claude = append([]string(nil), ix.opts.ClaudeHomes...)
	codex = append([]string(nil), ix.opts.CodexHomes...)
	// Leave link/.. intact until dedupe resolves the directory on disk.
	if len(claude) == 0 {
		if h, err := os.UserHomeDir(); err == nil {
			claude = append(claude, h+"/.claude")
		}
		if h := os.Getenv("CLAUDE_CONFIG_DIR"); h != "" {
			claude = append(claude, h)
		}
	}
	if len(codex) == 0 {
		if h, err := os.UserHomeDir(); err == nil {
			codex = append(codex, h+"/.codex")
		}
		if h := os.Getenv("CODEX_HOME"); h != "" {
			codex = append(codex, h)
		}
	}
	claude = append(claude, ix.extraClaude...)
	codex = append(codex, ix.extraCodex...)
	claude = append(claude, ix.profileClaude...)
	codex = append(codex, ix.profileCodex...)
	return claude, codex
}

func (ix *Index) homes() (claude, codex []string) {
	rawClaude, rawCodex := ix.rawHomesLocked()
	return dedupe(rawClaude), dedupe(rawCodex)
}

// dedupe returns each home once, as an absolute canonical path. A home is
// commonly reached through a symlink alias (/home -> /real/home, a macOS
// /tmp), and the same directory must not be indexed twice: the list would
// collapse the duplicate rows, but Delete would then find two records for one
// session and refuse. SessionDir also resolves the nearest existing ancestor
// for a home that does not exist yet.
func dedupe(homes []string) []string {
	seenRaw := make(map[string]bool, len(homes))
	seen := make(map[string]bool, len(homes))
	out := make([]string, 0, len(homes))
	for _, home := range homes {
		if home == "" || seenRaw[home] {
			continue
		}
		seenRaw[home] = true
		home = providers.SessionDir(home)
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

// Only native files are sources. A symlink would index its target twice.
func transcriptEntry(e os.DirEntry) bool {
	return e.Type().IsRegular() && strings.HasSuffix(e.Name(), ".jsonl") && !strings.HasPrefix(e.Name(), ".")
}

// claudeFiles lists main session transcripts. Subagent records below a
// session's subagents/ directory are part of another conversation's team,
// not entries of the history library.
//
// Old, unchanged project directories reuse their cached sorted manifest without
// opening the directory; recently modified directories are always enumerated
// normally. A cached root still re-checks each project directory's own Lstat
// stamp, because adding a transcript below a project changes only that
// project's stamp, not its parent's.
func claudeFiles(ctx context.Context, home string) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	root := filepath.Join(home, "projects")
	info, err := os.Lstat(root)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			return nil, nil
		}
		return nil, err
	}
	if !info.Mode().IsDir() {
		return nil, nil // Do not follow a symlinked or non-directory root.
	}
	now := time.Now()
	var files []string
	var failures []error
	var projectDirs []string
	if cached, ok := codexDirManifests.lookup(root, info, now); ok {
		projectDirs = cached.subdirs
	} else {
		walkErr := claudeReadDir(ctx, root, func(d os.DirEntry) error {
			if d.IsDir() && !strings.HasPrefix(d.Name(), ".") {
				projectDirs = append(projectDirs, filepath.Join(root, d.Name()))
			}
			return nil
		})
		if walkErr != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, ctxErr
			}
			if !errors.Is(walkErr, os.ErrNotExist) && !errors.Is(walkErr, syscall.ENOTDIR) {
				failures = append(failures, walkErr)
			}
		}
		sort.Strings(projectDirs)
		if walkErr == nil && now.Sub(info.ModTime()) > codexDirStableAge {
			// Cache only a stable directory whose stamp was unchanged across
			// the read, so a concurrent mutation is never recorded as stable.
			if after, aerr := os.Lstat(root); aerr == nil && after.Mode().IsDir() &&
				providers.StampTranscript(after) == providers.StampTranscript(info) {
				codexDirManifests.store(root, info, nil, projectDirs)
			}
		}
	}
	for _, dir := range projectDirs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		dirInfo, err := os.Lstat(dir)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, ctxErr
			}
			if !errors.Is(err, os.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
				failures = append(failures, err)
			}
			continue
		}
		if !dirInfo.Mode().IsDir() {
			continue // Never follow a symlinked or replaced project directory.
		}
		if cached, ok := codexDirManifests.lookup(dir, dirInfo, now); ok {
			files = append(files, cached.files...)
			continue
		}
		var dirFiles []string
		walkErr := claudeReadDir(ctx, dir, func(e os.DirEntry) error {
			if transcriptEntry(e) {
				dirFiles = append(dirFiles, filepath.Join(dir, e.Name()))
			}
			return nil
		})
		if walkErr != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, ctxErr
			}
			if !errors.Is(walkErr, os.ErrNotExist) && !errors.Is(walkErr, syscall.ENOTDIR) {
				failures = append(failures, walkErr)
			}
		}
		if !slices.IsSorted(dirFiles) {
			sort.Strings(dirFiles)
		}
		files = append(files, dirFiles...)
		if walkErr == nil && now.Sub(dirInfo.ModTime()) > codexDirStableAge {
			if after, aerr := os.Lstat(dir); aerr == nil && after.Mode().IsDir() &&
				providers.StampTranscript(after) == providers.StampTranscript(dirInfo) {
				codexDirManifests.store(dir, dirInfo, dirFiles, nil)
			}
		}
	}
	if !slices.IsSorted(files) {
		sort.Strings(files)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return files, errors.Join(failures...)
}

// codexFiles lists the root session rollouts below sessions/YYYY/MM/DD.
// Subagent threads are filtered after their session_meta is read.
//
// Old, unchanged date directories reuse their cached sorted manifest without
// opening the directory; recently modified directories are always enumerated
// normally. A cached intermediate directory still re-checks each child's own
// Lstat stamp, because adding a file below a date directory changes only that
// day's stamp, not its ancestors'.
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
	if !info.Mode().IsDir() {
		return nil, nil // Do not follow a symlinked or non-directory root.
	}
	now := time.Now()
	var files []string
	var failures []error
	pending := []string{root}
	for len(pending) > 0 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		dir := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		dirInfo, err := os.Lstat(dir)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, ctxErr
			}
			if !errors.Is(err, os.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
				failures = append(failures, err)
			}
			continue
		}
		if !dirInfo.Mode().IsDir() {
			continue // Never follow a symlinked or replaced entry.
		}
		if cached, ok := codexDirManifests.lookup(dir, dirInfo, now); ok {
			files = append(files, cached.files...)
			// Push in reverse so the stack pops sorted directory names.
			for i := len(cached.subdirs) - 1; i >= 0; i-- {
				pending = append(pending, cached.subdirs[i])
			}
			continue
		}
		var dirFiles []string
		var dirSubdirs []string
		walkErr := codexReadDir(ctx, dir, func(d os.DirEntry) error {
			path := filepath.Join(dir, d.Name())
			if d.IsDir() {
				if !strings.HasPrefix(d.Name(), ".") {
					dirSubdirs = append(dirSubdirs, path)
				}
				return nil
			}
			if transcriptEntry(d) {
				dirFiles = append(dirFiles, path)
			}
			return nil
		})
		if walkErr != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, ctxErr
			}
			// WalkDir still visits partial entries after a ReadDir error, so
			// keep files and subdirectories collected before the error too.
			if !errors.Is(walkErr, os.ErrNotExist) && !errors.Is(walkErr, syscall.ENOTDIR) {
				failures = append(failures, walkErr)
			}
		}
		sort.Strings(dirFiles)
		sort.Strings(dirSubdirs)
		files = append(files, dirFiles...)
		if walkErr == nil && now.Sub(dirInfo.ModTime()) > codexDirStableAge {
			// Cache only a stable directory whose stamp was unchanged across
			// the read, so a concurrent mutation is never recorded as a stable
			// manifest.
			if after, aerr := os.Lstat(dir); aerr == nil && after.Mode().IsDir() &&
				providers.StampTranscript(after) == providers.StampTranscript(dirInfo) {
				codexDirManifests.store(dir, dirInfo, dirFiles, dirSubdirs)
			}
		}
		// Push in reverse so the stack pops sorted directory names.
		for i := len(dirSubdirs) - 1; i >= 0; i-- {
			pending = append(pending, dirSubdirs[i])
		}
	}
	if !slices.IsSorted(files) {
		sort.Strings(files)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return files, errors.Join(failures...)
}

func (st *fileState) version() recordVersion {
	return recordVersion{stamp: st.TranscriptStamp, head: st.Head, tail: st.Tail, offset: st.Offset}
}

// Truncation and regrowth can preserve the header. Also sample the bytes
// before the last complete record boundary when the head doesn't cover it.
func tailHash(f *os.File, end int64) (string, error) {
	if end <= headBytes {
		return "", nil
	}
	return offsetHash(f, end)
}

func offsetHash(f *os.File, end int64) (string, error) {
	var b [headBytes]byte
	sample := b[:min(end, headBytes)]
	if _, err := f.ReadAt(sample, end-int64(len(sample))); err != nil {
		if errors.Is(err, io.EOF) {
			return "", ErrSourceChanged
		}
		return "", err
	}
	return hashBytes(sample), nil
}

func (st *fileState) appendHead(f *os.File, stamp providers.TranscriptStamp) (string, error) {
	if st == nil || stamp.Size < st.Offset || st.Offset < min(st.Size, headBytes) {
		return "", nil
	}
	return st.version().appendedHead(f, stamp)
}

// Only resume on growth of the same file with both old samples intact.
func (v recordVersion) appendedHead(f *os.File, stamp providers.TranscriptStamp) (string, error) {
	old := min(v.stamp.Size, headBytes)
	if old == 0 || v.stamp.Identity != stamp.Identity || stamp.Size <= v.stamp.Size {
		return "", nil
	}
	var b [headBytes]byte
	n, err := f.ReadAt(b[:min(stamp.Size, headBytes)], 0)
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	if int64(n) < old || hashBytes(b[:old]) != v.head {
		return "", nil
	}
	if tail, err := tailHash(f, v.offset); err != nil || tail != v.tail {
		return "", err
	}
	if int64(n) == old {
		return v.head, nil
	}
	return hashBytes(b[:n]), nil
}

// Direct lookups bypass the directory scan's filtering of aliases. In
// particular a predicted registry path can point into a different home.
func (ix *Index) updateDirect(ctx context.Context, engine, home, path string, prev *fileState) (*fileState, bool, error) {
	if _, _, err := localRecordPath(home, path); err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, ErrUnownedRecord) {
			return nil, prev != nil, nil
		}
		return prev, false, err
	}
	return ix.update(ctx, engine, home, path, prev)
}

// update returns path's state after reading what was appended since prev.
// It parses into a copy: prev is the published state (ix.states), and a read
// that fails midway (a cancelled scan, an I/O error) must not leave records
// counted under an offset that did not advance (BG488-01). On such a failure
// prev is kept unchanged, and its old stamp makes the next scan retry.
func (ix *Index) update(ctx context.Context, engine, home, path string, prev *fileState) (*fileState, bool, error) {
	var cached providers.TranscriptStamp
	if prev != nil {
		cached = prev.TranscriptStamp
	}
	f, info, err := providers.OpenChangedTranscript(path, cached)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, prev != nil, nil
		}
		return prev, false, err
	}
	if f == nil {
		return prev, false, nil
	}
	defer f.Close()
	if info.IsDir() {
		return nil, prev != nil, nil
	}
	stamp := providers.StampTranscript(info)
	if stamp.Size > 0 {
		if err := stamp.WaitStable(ctx); err != nil {
			return prev, false, readFailure(path, err)
		}
	}
	head, err := prev.appendHead(f, stamp)
	if err != nil {
		return prev, false, readFailure(path, err)
	}
	var st *fileState
	if head == "" {
		st = &fileState{Path: path, Engine: engine, Home: home, Root: engine == "claude"}
	} else {
		cp := *prev
		cp.seenPrompts = prev.seenPrompts.clone()
		cp.Head = head
		st = &cp
	}
	hadUpdated := !st.Updated.IsZero()
	// Check the physical end for concurrent changes, then keep the
	// complete-record boundary for the next incremental scan.
	tail, err := tailHash(f, stamp.Size)
	if err != nil {
		return prev, false, readFailure(path, err)
	}
	startOffset := st.Offset
	sawNonTitle := false
	lastType := ""
	if stamp.Size > st.Offset {
		// A concurrent append belongs to the next scan, even if it
		// completes a line that began in this snapshot.
		if _, err := f.Seek(st.Offset, io.SeekStart); err != nil {
			return prev, false, readFailure(path, err)
		}
		window := &io.LimitedReader{R: recordReader(f), N: stamp.Size - st.Offset}
		var src io.Reader = window
		var hr *headHashReader
		if st.Offset == 0 {
			hr = &headHashReader{r: window}
			src = hr
		}
		// Prompt IDs are absent after a restart or a scan too large to
		// cache. Rebuild them only when another prompt can change the count.
		needIDs := st.Messages > 0 && st.seenPrompts == nil
		var replayErr error
		offset, err := consumeRecords(ctx, src, st.Offset, func(line []byte) {
			if needIDs && navRecordWanted(engine, "user", line) {
				st.seenPrompts, replayErr = priorPrompts(ctx, engine, f, startOffset)
				needIDs = false
			}
			created, updated := st.Created, st.Updated
			recType := parseLine(engine, st, line)
			lastType = recType
			if engine == "claude" && isClaudeTitleType(recType) {
				// A timestamped rename preserves conversation activity times.
				if !updated.IsZero() {
					st.Created, st.Updated = created, updated
				}
			} else {
				sawNonTitle = true
			}
		}, func() {
			sawNonTitle = true
			lastType = ""
		})
		if err != nil {
			return prev, false, readFailure(path, err)
		}
		if replayErr != nil {
			return prev, false, readFailure(path, replayErr)
		}
		if window.N != 0 {
			return prev, false, readFailure(path, ErrSourceChanged)
		}
		if engine == "codex" && st.seenPrompts != nil && len(st.seenPrompts.seen) > maxSeenPrompts {
			st.seenPrompts = nil
		}
		if hr != nil {
			st.Head = hashBytes(hr.buf[:hr.n])
		}
		st.Offset = offset
	}
	if st.ID == "" {
		if engine == "claude" {
			st.ID = strings.TrimSuffix(filepath.Base(path), ".jsonl")
		} else {
			st.ID = codexMetaIDFile(io.NewSectionReader(f, 0, stamp.Size))
		}
	}
	st.TranscriptStamp, st.Tail = stamp, tail
	snapshot := Session{Transcript: path, record: st.version()}
	snapshot.record.offset = stamp.Size
	if st.Offset != stamp.Size {
		st.Tail, err = tailHash(f, st.Offset)
		if err != nil {
			return prev, false, readFailure(path, err)
		}
	}
	if err := snapshot.checkSource(f); err != nil {
		return prev, false, readFailure(path, err)
	}
	// Until a non-title record is complete, the new mtime may belong
	// entirely to a rename, including the first half of a split write.
	noNewActivity := engine == "claude" && hadUpdated && stamp.Size > startOffset && !sawNonTitle
	coldTrailingCustomTitle := !hadUpdated && engine == "claude" && !st.Updated.IsZero() && lastType == "custom-title"
	if !noNewActivity && !coldTrailingCustomTitle && (st.Updated.IsZero() || info.ModTime().After(st.Updated)) {
		st.Updated = info.ModTime()
	}
	// Codex titles come from a different file. Keep the last good title
	// for this thread if that index fails to load during a rebuild.
	if engine == "codex" && prev != nil && st.ID == prev.ID {
		st.CustomTitle = prev.CustomTitle
	}
	return st, true, nil
}

func priorPrompts(ctx context.Context, engine string, f *os.File, end int64) (*promptSet, error) {
	var prior fileState
	want := func(line []byte) bool { return navRecordWanted(engine, "user", line) }
	err := walkReplay(ctx, f, max(0, end-maxRecord), end, maxRecord, want, func(_, _ int64, line []byte) (bool, error) {
		parseLine(engine, &prior, line)
		return true, nil
	})
	return prior.seenPrompts, err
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

func hashBytes(b []byte) string {
	sum := sha256.Sum256(b)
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
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return offset, err
	}
	return consumeRecords(ctx, recordReader(f), offset, visit, nil)
}

func consumeRecords(ctx context.Context, src io.Reader, offset int64, visit func([]byte), onSkipped func()) (int64, error) {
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
	return hashBytes(b[:n]), nil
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
		record: st.version(),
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

func decodeIndexContent(raw sessionRawJSON) (isStr bool, strVal string, blocks []providers.TextBlock, fallback bool) {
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

func replyPreviewWire(isStr bool, strVal string, blocks []providers.TextBlock) string {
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

func codexUserMessageWire(isStr bool, strVal string, blocks []providers.TextBlock) providers.CodexUserMessage {
	if isStr {
		blocks = []providers.TextBlock{{Type: "text", Text: strVal}}
	}
	return providers.CodexUserChunks(blocks)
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
	var blocks []providers.TextBlock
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
	// A virtual cd changes later records, not the session's launch directory.
	if st.CWD == "" && w.CWD != "" {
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
		raw := providers.ClaudeUserText(strVal, blocks)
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

	if w.Metadata.CompactionOutput && (w.Type == "response_item" || w.Type == "event_msg") {
		stamp := parseTimestamp(w.Timestamp)
		if stamp.After(st.Updated) {
			st.Updated = stamp
		}
		if !stamp.IsZero() && (st.Created.IsZero() || stamp.Before(st.Created)) {
			st.Created = stamp
		}
		return true
	}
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
		hasSpawn := false
		if sb := bytes.TrimSpace(p.Source); len(sb) > 0 {
			switch sb[0] {
			case '"':
				if origin == "" {
					_ = json.Unmarshal(sb, &origin)
				}
			case '{':
				if parent == "" {
					var src struct {
						Subagent sessionRawJSON `json:"subagent"`
					}
					if err := json.Unmarshal(sb, &src); err != nil {
						var te *json.UnmarshalTypeError
						if errors.As(err, &te) {
							return false
						}
					}
					if sub := bytes.TrimSpace(src.Subagent); len(sub) > 0 && sub[0] == '{' {
						var sa struct {
							ThreadSpawn sessionRawJSON `json:"thread_spawn"`
						}
						if err := json.Unmarshal(sub, &sa); err != nil {
							var te *json.UnmarshalTypeError
							if errors.As(err, &te) {
								return false
							}
						}
						if ts := bytes.TrimSpace(sa.ThreadSpawn); len(ts) > 0 && ts[0] == '{' {
							hasSpawn = true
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
		if p.ID != "" {
			st.ID = p.ID
		}
		if p.CWD != "" {
			st.CWD = p.CWD
		}
		noteOrigin(st, "codex", origin)
		st.Root = parent == "" && !hasSpawn
		return true

	case "response_item":
		var p struct {
			Type    string         `json:"type"`
			ID      string         `json:"id"`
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
		var blocks []providers.TextBlock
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
		noteCodexPrompt(st, p.ID, codexUserMessageWire(isStr, strVal, blocks))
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
		var reply string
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
						Type     string         `json:"type"`
						Delivery string         `json:"delivery"`
						Content  sessionRawJSON `json:"content"`
					}
					if err := json.Unmarshal(ib, &item); err != nil {
						var te *json.UnmarshalTypeError
						if errors.As(err, &te) {
							return false
						}
					}
					if item.Type == "AgentMessage" && item.Delivery != "async" {
						isStr, strVal, blocks, fb := decodeIndexContent(item.Content)
						if fb {
							return false
						}
						reply = replyPreviewWire(isStr, strVal, blocks)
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
			if reply != "" {
				st.FirstReply = reply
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
// and answers "?" when they do not decide. After the first reply, the same
// user-record filter as chat navigation can skip known assistant lines. The decoded
// type then decides what it is, so text that merely contains a type spelling
// can never classify a record.
var (
	typeTagSystem       = []byte(`"type":"system"`)
	typeTagCustomTitle  = []byte(`"type":"custom-title"`)
	typeTagAITitle      = []byte(`"type":"ai-title"`)
	typeTagSummary      = []byte(`"type":"summary"`)
	typeTagSessionMeta  = []byte(`"type":"session_meta"`)
	typeTagEventMsg     = []byte(`"type":"event_msg"`)
	typeTagUserMessage  = []byte(`"type":"user_message"`)
	typeTagTaskStarted  = []byte(`"type":"task_started"`)
	typeTagAgentMessage = []byte(`"type":"agent_message"`)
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
			return st.FirstReply == "" || navRecordWanted("claude", "user", head)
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
			// Content can precede both type and role. A payload with an
			// undecided prefix can still hold a new prompt after the first reply.
			return bytes.Contains(line, []byte(`"payload"`))
		}
		if bytes.Contains(head, typeTagEventMsg) {
			return bytes.Contains(head, typeTagUserMessage) || bytes.Contains(head, typeTagTaskStarted) ||
				st.FirstReply == "" && bytes.Contains(head, typeTagAgentMessage)
		}
	}
	return false
}

func parseClaude(st *fileState, o map[string]any) {
	if id := str(o["sessionId"]); id != "" {
		st.ID = id
	}
	if cwd := str(o["cwd"]); st.CWD == "" && cwd != "" {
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

func noteCodexPrompt(st *fileState, id string, m providers.CodexUserMessage) {
	// Native blocks were classified before joining. Reapplying the generic
	// harness filter would hide quoted or incomplete question envelopes.
	if strings.HasPrefix(strings.TrimSpace(m.Raw), "Caveat:") {
		return
	}
	text := model.OneLineBounded(stripLeadingPastedTags(m.Text), firstPromptLimit)
	if text == "" {
		return
	}
	// Keep all IDs during this scan. The published index retains at most
	// maxSeenPrompts, and never stores these IDs on disk.
	if id != "" {
		if st.seenPrompts == nil {
			st.seenPrompts = &promptSet{seen: map[string]bool{}}
		}
		if st.seenPrompts.seen[id] {
			return
		}
		st.seenPrompts.seen[id] = true
	}
	st.Messages++
	st.RecentPrompt = text
	if st.FirstPrompt == "" {
		st.FirstPrompt = text
	}
}

func parseCodex(st *fileState, o map[string]any) {
	p := obj(o["payload"])
	kind := str(o["type"])
	if (kind == "response_item" || kind == "event_msg") && obj(o["metadata"])["compaction_output"] == true {
		return
	}
	switch kind {
	case "session_meta":
		if id := str(p["id"]); id != "" {
			st.ID = id
		}
		if cwd := str(p["cwd"]); cwd != "" {
			st.CWD = cwd
		}
		noteOrigin(st, "codex", codexOrigin(p))
		parent := str(p["parent_thread_id"])
		spawn := obj(nested(p["source"], "subagent", "thread_spawn"))
		st.Root = parent == "" && spawn == nil
	case "response_item":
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
		noteCodexPrompt(st, str(p["id"]), providers.CodexUserContent(p["content"]))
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

func codexMetaID(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	return codexMetaIDFile(f)
}

func codexMetaIDFile(f io.ReaderAt) string {
	r := bufio.NewReaderSize(io.NewSectionReader(f, 0, maxRecord+1), 64*1024)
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
// by an older compatible version. The next scan saves retained states at
// the new version. Unreadable and incompatible caches yield an empty index.
func loadCache(path string) (files map[string]*fileState, needsPersist bool) {
	var c cacheFile
	b, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(b, &c) != nil || c.Files == nil || c.Version < minCacheVersion || c.Version > cacheVersion {
		return map[string]*fileState{}, false
	}
	if c.Version < 14 {
		for path, st := range c.Files {
			if st == nil || st.Engine == "claude" {
				delete(c.Files, path)
			}
		}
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
