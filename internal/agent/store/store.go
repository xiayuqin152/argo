package store

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"loom/internal/agent/model"
	"loom/internal/statefile"
)

var validID = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,80}$`)

func Root() (string, error) {
	base := os.Getenv("XDG_STATE_HOME")
	if base == "" {
		h, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		base = filepath.Join(h, ".local", "state")
	}
	if !filepath.IsAbs(base) {
		return "", errors.New("XDG_STATE_HOME must be an absolute path")
	}
	return filepath.Join(base, "loom", "sessions"), nil
}

func Dir(id string) (string, error) {
	if !validID.MatchString(id) {
		return "", fmt.Errorf("invalid run id %q", model.OneLine(id))
	}
	root, err := Root()
	if err != nil {
		return "", err
	}
	return filepath.Join(root, id), nil
}

func NewID() string {
	b := make([]byte, 4)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return time.Now().Format("20060102-150405") + "-" + hex.EncodeToString(b)
}

func UUID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
}

func Create(m model.Manifest) error {
	dir, err := Dir(m.ID)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0700); err != nil {
		return err
	}
	if err := os.Mkdir(dir, 0700); err != nil {
		return err
	}
	return Write(m.ID, "manifest.json", m)
}

// CreatePending makes the directory of a run that does not exist yet: a
// launch waiting for its worktree's initialisation keeps its record there
// (FT72-02). List skips it until Promote writes the manifest.
func CreatePending(id string) error {
	dir, err := Dir(id)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0700); err != nil {
		return err
	}
	return os.Mkdir(dir, 0700)
}

// Promote writes the manifest of a run whose directory CreatePending made.
// A later launch attempt of the same pending record (after a failure)
// replaces the manifest of the attempt that never started.
func Promote(m model.Manifest) error {
	return Write(m.ID, "manifest.json", m)
}

func Write(id, name string, value any) error {
	return write(id, name, value, true)
}

// WriteCache is Write for a file that is rewritten constantly and can be
// rebuilt from its source (the status line snapshot): the replace is still
// atomic, so a reader never sees half a file, but it is not forced to disk, so
// the writer — a process Claude Code starts on every refresh — does not wait
// for the disk. After a power loss the file may hold the previous snapshot.
func WriteCache(id, name string, value any) error {
	return write(id, name, value, false)
}

func write(id, name string, value any, durable bool) error {
	b, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	return writeFile(id, name, append(b, '\n'), durable)
}

// syncs counts the files forced to disk, so a test can tell a durable write
// from a cache write; the disk itself cannot be observed from a test.
var syncs atomic.Int64

// writeGen advances on every state file write or text rewrite so short-lived
// in-process run caches never serve stale metadata after an in-place update.
var writeGen atomic.Uint64

// Syncs is the number of fsyncs the state writes in this process made.
func Syncs() int64 { return syncs.Load() }

// WriteGeneration returns the monotonic in-process state write generation.
func WriteGeneration() uint64 { return writeGen.Load() }

// WriteFile atomically replaces a private state file and syncs it to disk.
func WriteFile(id, name string, b []byte) error { return writeFile(id, name, b, true) }

func writeFile(id, name string, b []byte, durable bool) error {
	dir, err := Dir(id)
	if err != nil {
		return err
	}
	if filepath.Base(name) != name {
		return errors.New("state filename must be a basename")
	}
	if name == "manifest.json" {
		// Both typed and raw writers protect LD snapshots from old writers.
		// Existing construction sites may still supply v0/v1; never label new
		// fields with that older schema, or relabel a future schema as ours.
		var doc map[string]json.RawMessage
		if err := json.Unmarshal(b, &doc); err != nil {
			return err
		}
		if doc == nil {
			return errors.New("manifest must be a JSON object")
		}
		var version int
		if raw, ok := doc["version"]; ok {
			if err := json.Unmarshal(raw, &version); err != nil {
				return err
			}
		}
		if version > manifestKind.Current {
			return &statefile.ReadOnlyError{Kind: manifestKind, Path: filepath.Join(dir, name), Version: version}
		}
		if version < manifestKind.Current {
			doc["version"] = json.RawMessage(strconv.Itoa(manifestKind.Current))
			b, err = json.MarshalIndent(doc, "", "  ")
			if err != nil {
				return err
			}
			b = append(b, '\n')
		}
		// Never replace a manifest a newer build wrote.
		if err := manifestKind.Writable(filepath.Join(dir, name)); err != nil {
			return err
		}
	}
	f, err := os.CreateTemp(dir, ".write-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err := f.Chmod(0600); err != nil {
		f.Close()
		return err
	}
	if _, err = f.Write(b); err != nil {
		f.Close()
		return err
	}
	if durable {
		syncs.Add(1)
		if err = f.Sync(); err != nil {
			f.Close()
			return err
		}
	}
	if err = f.Close(); err != nil {
		return err
	}
	if err = os.Rename(f.Name(), filepath.Join(dir, name)); err != nil {
		return err
	}
	writeGen.Add(1)
	return nil
}

// manifestKind is sessions/<run>/manifest.json (D68). v2 protects the LD prompt
// snapshot on downgrade. Lazy migration leaves historical records untouched
// until an actual write, which backs them up without fabricating a snapshot.
// A broken manifest stays in place: other runs continue to load.
var manifestKind = statefile.Register(statefile.Kind{
	Text: statefile.UserText,
	Name: "run-manifest", Class: "runs", Label: "Agent 运行记录",
	Root: statefile.StateRoot, Glob: "sessions/*/manifest.json", Current: 2, Legacy: 1,
	Steps: []statefile.Step{{From: 0, Up: statefile.SameShape}, {From: 1, Up: statefile.SameShape}}, InPlace: true, Lazy: true,
})

// endNoteKind is sessions/<run>/end_note.json (UD-02): serve's note on why a
// launch ended. It keeps its first format (version 0) and is backed up and
// restored with the runs.
var _ = statefile.Register(statefile.Kind{
	Text: statefile.NoText,
	Name: "run-end-note", Class: "runs", Label: "Agent 结束原因",
	Root: statefile.StateRoot, Glob: "sessions/*/end_note.json", Current: 0, Legacy: 0, InPlace: true,
})

// CorruptError is a run record that exists but cannot be read. Error is
// user-facing: it names the file and says it is kept as it is (D68: never
// tell the user to delete data). Err keeps the internal cause for logs.
type CorruptError struct {
	Path string
	Run  string // set by ListChecked
	Err  error
	// ReadOnly keeps diagnostic rendering from pinning recovery backups.
	ReadOnly bool
}

func (e *CorruptError) Error() string {
	hintFor := statefile.HintFor
	if e.ReadOnly {
		hintFor = statefile.HintForReadOnly
	}
	return fmt.Sprintf("Agent 记录读取失败：%s；文件原样保留，修好或从备份放回后自动恢复（%s）", e.Path, hintFor(e.Path))
}

func (e *CorruptError) Unwrap() error { return e.Err }

func corruptError(dir, name string, err error) error {
	return &CorruptError{Path: filepath.Join(dir, name), Err: err}
}

func Read(id, name string, value any) error {
	dir, err := Dir(id)
	if err != nil {
		return err
	}
	if filepath.Base(name) != name {
		return errors.New("state filename must be a basename")
	}
	b, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return err
		}
		return corruptError(dir, name, err)
	}
	if err := json.Unmarshal(b, value); err != nil {
		return corruptError(dir, name, err)
	}
	return nil
}

// manifestReads counts manifest parses, so a test can tell a cached listing
// from one that read every file.
var manifestReads atomic.Int64

func Manifest(id string) (model.Manifest, error) {
	dir, err := Dir(id)
	if err != nil {
		return model.Manifest{}, err
	}
	return cachedManifestFrom(&listed, filepath.Join(dir, "manifest.json"), id, nil, false)
}

// ManifestReadOnly shares the identity decoder without migration, ordinary
// cache or global health writes during scoped identity and receipt queries.
func ManifestReadOnly(id string) (model.Manifest, error) {
	dir, err := Dir(id)
	if err != nil {
		return model.Manifest{}, err
	}
	return cachedManifestFrom(&readOnlyListed, filepath.Join(dir, "manifest.json"), id, nil, true)
}

func readManifest(id string, readOnly bool) (model.Manifest, error) {
	manifestReads.Add(1)
	dir, err := Dir(id)
	if err != nil {
		return model.Manifest{}, err
	}
	load := manifestKind.Load
	if readOnly {
		load = manifestKind.LoadReadOnlyRegular
	}
	doc, err := load(filepath.Join(dir, "manifest.json"))
	return decodeManifest(id, dir, doc, err, readOnly)
}

func decodeManifest(id, dir string, doc statefile.Doc, err error, readOnly bool) (model.Manifest, error) {
	var m model.Manifest
	var unreadable *statefile.UnreadableError
	if errors.As(err, &unreadable) {
		err = unreadable.Err
	}
	if err == nil && doc.Data == nil {
		return m, os.ErrNotExist
	}
	if err == nil {
		err = json.Unmarshal(doc.Data, &m)
	}
	if err == nil && m.ID != id {
		err = errors.New("manifest run id does not match directory")
	}
	if err != nil {
		return m, &CorruptError{Path: filepath.Join(dir, "manifest.json"), Err: err, ReadOnly: readOnly}
	}
	return m, nil
}

// ReadWrapperProcess reads the recorded wrapper identity for a run, regardless
// of launch. Liveness and session ownership must verify PID/ProcessStart and
// Exited: a wrapper from any launch can still own the native session.
func ReadWrapperProcess(run string) (model.Runtime, error) {
	return readCachedFile(&runtimeCache, &runtimeReads, run, "runtime.json", copyRuntime)
}

// ReadLaunchRuntime reads only this launch's state/exit record. Restore changes
// the manifest before the new wrapper starts; a previous wrapper's late exit
// must not settle the new turn or produce a new error notification.
func ReadLaunchRuntime(m model.Manifest) (model.Runtime, error) {
	rt, err := ReadWrapperProcess(m.ID)
	if err != nil {
		return model.Runtime{}, err
	}
	if rt.LaunchID != m.LaunchID {
		return model.Runtime{}, os.ErrNotExist
	}
	return rt, nil
}

// ReadLaunchRuntimes is ReadLaunchRuntime of every run, read a few at a time
// side by side (listings read one small record per run). A run without a
// record of its current launch gets the zero Runtime.
func ReadLaunchRuntimes(runs []model.Manifest) []model.Runtime {
	out := make([]model.Runtime, len(runs))
	var next atomic.Int64
	var wg sync.WaitGroup
	for range min(len(runs), 8) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := int(next.Add(1) - 1); i < len(runs); i = int(next.Add(1) - 1) {
				out[i], _ = ReadLaunchRuntime(runs[i])
			}
		}()
	}
	wg.Wait()
	return out
}

// endNoteMu serializes serve's read-modify-write of end_note.json; serve is
// the file's only writer.
var endNoteMu sync.Mutex

// ReadEndNote is serve's note on the run's current launch (the zero note when
// it has none, or the note is about another launch).
func ReadEndNote(m model.Manifest) (model.EndNote, error) {
	n, err := readCachedFile(&endNoteCache, &endNoteReads, m.ID, "end_note.json", copyEndNote)
	if errors.Is(err, os.ErrNotExist) || err == nil && n.LaunchID != m.LaunchID {
		return model.EndNote{}, nil
	}
	return n, err
}

// UpdateEndNote changes serve's note on one launch; a note about an earlier
// launch is replaced.
func UpdateEndNote(run, launch string, fn func(*model.EndNote)) error {
	endNoteMu.Lock()
	defer endNoteMu.Unlock()
	var n model.EndNote
	if err := Read(run, "end_note.json", &n); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if n.LaunchID != launch {
		n = model.EndNote{LaunchID: launch}
	}
	fn(&n)
	return Write(run, "end_note.json", n)
}

// CurrentSession is the native session a run is on now: the session of its
// binding.json, which follows a Claude /clear or /resume and a Codex /new,
// else the session the run was launched with.
type bindingRecord struct {
	SessionID string `json:"session_id"`
}

func CurrentSession(m model.Manifest) string {
	if b, err := readCachedFile(&bindingCache, &bindingReads, m.ID, "binding.json", func(v bindingRecord) bindingRecord { return v }); err == nil && b.SessionID != "" {
		return b.SessionID
	}
	return m.RootSessionID
}

// List returns every readable run, newest first. A run whose manifest cannot
// be read is skipped so it cannot hide the others (D68); Unreadable reports it
// in the health warnings. Use ListChecked where a skipped run could change a
// decision.
func List() ([]model.Manifest, error) {
	runs, _, err := ListChecked()
	return runs, err
}

// ListChecked is List plus the runs whose manifest cannot be read. Only the
// sessions directory itself failing is an error.
func ListChecked() ([]model.Manifest, []*CorruptError, error) {
	return listChecked(false)
}

// ListReadOnly observes current manifest files without migration, cache updates
// or global health diagnostics. Unreadable records remain explicit to callers.
func ListReadOnly() ([]model.Manifest, []*CorruptError, error) {
	return listChecked(true)
}

func listChecked(readOnly bool) ([]model.Manifest, []*CorruptError, error) {
	root, err := Root()
	if err != nil {
		return nil, nil, err
	}
	entries, err := os.ReadDir(root)
	if os.IsNotExist(err) {
		if readOnly {
			readOnlyListed.forget(nil)
		} else {
			listed.forget(nil)
			runtimeCache.clear()
			endNoteCache.clear()
			kitCache.clear()
			bindingCache.clear()
			noteUnreadable(nil)
		}
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	var runs []model.Manifest
	var broken []*CorruptError
	seen := map[string]bool{}
	cache := &listed
	if readOnly {
		cache = &readOnlyListed
	}
	for _, e := range entries {
		if !e.IsDir() || !validID.MatchString(e.Name()) {
			continue
		}
		m, err := cachedManifestFrom(cache, filepath.Join(root, e.Name(), "manifest.json"), e.Name(), seen, readOnly)
		if errors.Is(err, os.ErrNotExist) {
			// Create makes the directory first and writes the manifest after:
			// a run exists once its manifest does. Failing here would make
			// every concurrent List (history, resume, session ownership)
			// error out while any other request is launching a run.
			continue
		}
		var corrupt *CorruptError
		if errors.As(err, &corrupt) {
			corrupt.Run = e.Name()
			broken = append(broken, corrupt)
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		runs = append(runs, m)
	}
	cache.forget(seen)
	if !readOnly {
		keep := func(path string) bool {
			return seen[filepath.Join(filepath.Dir(path), "manifest.json")]
		}
		runtimeCache.forget(keep)
		endNoteCache.forget(keep)
		kitCache.forget(keep)
		bindingCache.forget(keep)
	}
	sort.Slice(runs, func(i, j int) bool { return runs[i].Created.After(runs[j].Created) })
	if !readOnly {
		noteUnreadable(broken)
	}
	return runs, broken, nil
}

// listed keeps the manifests the last listing read, each with the identity
// of the file it came from, so a listing parses only what changed (FT15-04:
// run records are kept forever and listed on every resume, history read and
// review). Every write replaces the file by rename (a new file); an edit in
// place changes its modification time or size.
var listed = manifestCache{runs: map[string]listedRun{}}

// readOnlyListed is the dedicated stat-validated cache for read-only manifest
// observations (ManifestReadOnly / ListReadOnly), strictly isolated from
// listed, unreadable, and statefile.Warnings().
var readOnlyListed = manifestCache{runs: map[string]listedRun{}}

// runtimeCache and endNoteCache keep stat-validated runtime.json and
// end_note.json records so history and vault listings do not re-open and
// re-parse unchanged per-run files on every request.
var (
	runtimeCache = fileCache[model.Runtime]{entries: map[string]cachedFile[model.Runtime]{}}
	endNoteCache = fileCache[model.EndNote]{entries: map[string]cachedFile[model.EndNote]{}}
	kitCache     = fileCache[model.Kit]{entries: map[string]cachedFile[model.Kit]{}}
	bindingCache = fileCache[bindingRecord]{entries: map[string]cachedFile[bindingRecord]{}}
	runtimeReads atomic.Int64
	endNoteReads atomic.Int64
	kitReads     atomic.Int64
	bindingReads atomic.Int64
)

var _ = statefile.OnTextRewritten(func() {
	writeGen.Add(1)
	listed.clear()
	readOnlyListed.clear()
	runtimeCache.clear()
	endNoteCache.clear()
	kitCache.clear()
	bindingCache.clear()
})

type fileCache[T any] struct {
	sync.RWMutex
	entries map[string]cachedFile[T]
}

type cachedFile[T any] struct {
	file os.FileInfo
	val  T
}

func (c *fileCache[T]) clear() {
	c.Lock()
	defer c.Unlock()
	clear(c.entries)
}

func (c *fileCache[T]) forget(keep func(path string) bool) {
	c.Lock()
	defer c.Unlock()
	for path := range c.entries {
		if !keep(path) {
			delete(c.entries, path)
		}
	}
}

func readCachedFile[T any](cache *fileCache[T], reads *atomic.Int64, run, name string, clone func(T) T) (T, error) {
	var zero T
	dir, err := Dir(run)
	if err != nil {
		return zero, err
	}
	path := filepath.Join(dir, name)
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		cache.RLock()
		_, had := cache.entries[path]
		cache.RUnlock()
		if had {
			cache.Lock()
			delete(cache.entries, path)
			cache.Unlock()
		}
		if errors.Is(err, os.ErrNotExist) {
			return zero, err
		}
		reads.Add(1)
		var v T
		if rerr := Read(run, name, &v); rerr != nil {
			return zero, rerr
		}
		return v, nil
	}
	cache.RLock()
	entry, ok := cache.entries[path]
	cache.RUnlock()
	if ok && sameManifestFile(entry.file, info) {
		return clone(entry.val), nil
	}
	reads.Add(1)
	var v T
	err = Read(run, name, &v)
	cache.Lock()
	if err == nil {
		// Stat came first: a file replaced since is read again next time.
		cache.entries[path] = cachedFile[T]{file: info, val: clone(v)}
	} else {
		delete(cache.entries, path)
	}
	cache.Unlock()
	if err != nil {
		return zero, err
	}
	return v, nil
}

func copyRuntime(rt model.Runtime) model.Runtime {
	if rt.Exited != nil {
		t := *rt.Exited
		rt.Exited = &t
	}
	if rt.ExitCode != nil {
		c := *rt.ExitCode
		rt.ExitCode = &c
	}
	if rt.EndMemory != nil {
		em := *rt.EndMemory
		if em.FullAvg60 != nil {
			v := *em.FullAvg60
			em.FullAvg60 = &v
		}
		if em.AvailablePercent != nil {
			v := *em.AvailablePercent
			em.AvailablePercent = &v
		}
		rt.EndMemory = &em
	}
	if rt.EndedAt != nil {
		t := *rt.EndedAt
		rt.EndedAt = &t
	}
	return rt
}

func copyEndNote(n model.EndNote) model.EndNote {
	if n.LostAt != nil {
		t := *n.LostAt
		n.LostAt = &t
	}
	return n
}

type manifestCache struct {
	sync.RWMutex
	runs map[string]listedRun // by manifest path
}

type listedRun struct {
	file os.FileInfo
	m    model.Manifest
}

func (l *manifestCache) clear() {
	l.Lock()
	defer l.Unlock()
	clear(l.runs)
}

// forget drops the runs a listing no longer found.
func (l *manifestCache) forget(seen map[string]bool) {
	l.Lock()
	defer l.Unlock()
	for path := range l.runs {
		if !seen[path] {
			delete(l.runs, path)
		}
	}
}

func sameManifestFile(a, b os.FileInfo) bool {
	return a.Mode().IsRegular() &&
		a.Mode() == b.Mode() &&
		os.SameFile(a, b) &&
		a.ModTime().Equal(b.ModTime()) &&
		a.Size() == b.Size() &&
		sameFileCtime(a, b)
}

// cachedManifestFrom reads id's manifest from cache when its file is unchanged.
// An unreadable, missing or non-regular manifest is never kept: stale entries
// are deleted so repairs and corruptions reflect immediately.
func cachedManifestFrom(cache *manifestCache, path, id string, seen map[string]bool, readOnly bool) (model.Manifest, error) {
	if seen != nil {
		seen[path] = true
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		cache.RLock()
		_, had := cache.runs[path]
		cache.RUnlock()
		if had {
			cache.Lock()
			delete(cache.runs, path)
			cache.Unlock()
		}
		return readManifest(id, readOnly) // missing or not a file: readManifest says which
	}
	cache.RLock()
	c, ok := cache.runs[path]
	cache.RUnlock()
	if ok && sameManifestFile(c.file, info) {
		return copyManifest(c.m), nil
	}
	m, err := readManifest(id, readOnly)
	cache.Lock()
	if err == nil {
		// Stat came first: a file replaced since is read again next time.
		cache.runs[path] = listedRun{info, copyManifest(m)}
	} else {
		delete(cache.runs, path)
	}
	cache.Unlock()
	return m, err
}

// copyManifest keeps the cached value out of the callers' reach.
func copyManifest(m model.Manifest) model.Manifest {
	m.Profile.Args = slices.Clone(m.Profile.Args)
	m.Profile.Models = slices.Clone(m.Profile.Models)
	m.Profile.FallbackModels = slices.Clone(m.Profile.FallbackModels)
	if m.LeadPrompt != nil {
		lp := *m.LeadPrompt
		m.LeadPrompt = &lp
	}
	if m.HandedTo != nil {
		h := *m.HandedTo
		m.HandedTo = &h
	}
	if m.Budget != nil {
		b := *m.Budget
		b.Notified = maps.Clone(b.Notified)
		if b.Notice != nil {
			n := *b.Notice
			b.Notice = &n
		}
		m.Budget = &b
	}
	if m.CodexContext != nil {
		cc := *m.CodexContext
		if cc.WindowTokens != nil {
			v := *cc.WindowTokens
			cc.WindowTokens = &v
		}
		if cc.AutoCompactTokens != nil {
			v := *cc.AutoCompactTokens
			cc.AutoCompactTokens = &v
		}
		m.CodexContext = &cc
	}
	return m
}

// unreadable is what the last full listing found unreadable; nil until the
// first listing.
var unreadable struct {
	sync.Mutex
	scanned bool
	runs    []*CorruptError
}

func noteUnreadable(broken []*CorruptError) {
	unreadable.Lock()
	defer unreadable.Unlock()
	known := map[string]bool{}
	for _, c := range unreadable.runs {
		known[c.Path] = true
	}
	for _, c := range broken {
		if !known[c.Path] {
			log.Printf("agent store: skipping unreadable run %s: %v", c.Run, c.Err)
		}
	}
	unreadable.scanned, unreadable.runs = true, broken
}

// Unreadable is the runs whose manifest cannot be read, for the health
// warnings. The first call lists the store; later ones re-read only the runs
// found broken, so a repaired or removed one drops out at once without
// rereading every manifest. A run broken later shows after the next listing
// (history, resume, the digest, the ownership checks).
func Unreadable() []*CorruptError {
	unreadable.Lock()
	scanned, runs := unreadable.scanned, unreadable.runs
	unreadable.Unlock()
	if !scanned {
		_, broken, _ := ListChecked()
		return broken
	}
	var still []*CorruptError
	for _, c := range runs {
		var corrupt *CorruptError
		if _, err := Manifest(c.Run); errors.As(err, &corrupt) {
			corrupt.Run = c.Run
			still = append(still, corrupt)
		}
	}
	unreadable.Lock()
	if slices.Equal(unreadable.runs, runs) { // no listing replaced it meanwhile
		unreadable.runs = still
	}
	unreadable.Unlock()
	return still
}

// WriteKit records what a launch carries (FT68-02) before its CLI starts,
// replacing the record of an earlier launch.
func WriteKit(run string, k model.Kit) error {
	return WithRunLock(run, func() error { return Write(run, "kit.json", k) })
}

func copyKit(k model.Kit) model.Kit {
	k.Tools = slices.Clone(k.Tools)
	k.Connected = maps.Clone(k.Connected)
	if k.Lead != nil {
		lead := *k.Lead
		k.Lead = &lead
	}
	return k
}

// ReadKit is the current launch's kit record; ok is false when the launch
// wrote none (a loomd before FT68-02 started it).
func ReadKit(m model.Manifest) (k model.Kit, ok bool, err error) {
	k, err = readCachedFile(&kitCache, &kitReads, m.ID, "kit.json", copyKit)
	if errors.Is(err, os.ErrNotExist) || err == nil && k.LaunchID != m.LaunchID {
		return model.Kit{}, false, nil
	}
	return k, err == nil, err
}

// NoteToolConnected records the first MCP initialize of tool server name in
// the run's current launch. launch is the server's LOOM_LAUNCH_ID, empty when
// the CLI did not pass it on (Codex forwards only the listed variables); a
// server of another launch, or of a launch with no kit record, writes nothing.
func NoteToolConnected(run, launch, name string, at time.Time) error {
	return WithRunLock(run, func() error {
		m, err := Manifest(run)
		if err != nil {
			return err
		}
		if launch != "" && launch != m.LaunchID {
			return nil
		}
		k, ok, err := ReadKit(m)
		if err != nil || !ok {
			return err
		}
		if _, seen := k.Connected[name]; seen {
			return nil
		}
		if k.Connected == nil {
			k.Connected = map[string]time.Time{}
		}
		k.Connected[name] = at.UTC()
		return Write(run, "kit.json", k)
	})
}
