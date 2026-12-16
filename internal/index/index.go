package index

import (
	"context"
	"errors"
	"hash"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"loom/internal/gitx"
)

// State is the lifecycle state of one root's index.
type State string

const (
	StateIdle     State = "idle"     // known but not started
	StateIndexing State = "indexing" // a build or refresh is running; queries use the previous snapshot
	StateReady    State = "ready"
	StateError    State = "error" // the last build failed; queries use the previous snapshot
)

// Status reports one root's index; it is the element of GET /api/index/status.
type Status struct {
	Root      string    `json:"root"`
	State     State     `json:"state"`
	Files     int       `json:"files"`
	Symbols   int       `json:"symbols"`
	Done      int64     `json:"done"`
	Total     int64     `json:"total"`
	Updated   time.Time `json:"updated"`
	Ms        int64     `json:"ms"`
	Truncated bool      `json:"truncated,omitempty"`
	// Generated counts the indexed files that come from Include (WF-12);
	// GeneratedTruncated: more existed than MaxGenerated.
	Generated          int    `json:"generated,omitempty"`
	GeneratedTruncated bool   `json:"generatedTruncated,omitempty"`
	Error              string `json:"error,omitempty"`
}

// entry is a symbol as held in memory. The character mask is precomputed
// for the fuzzy matcher's prefilter.
type entry struct {
	name      string
	container string
	mask      uint64
	line      int32
	col       int32
	kind      Kind
}

const (
	readComplete = iota // includes binary files and files without symbols
	readTooLarge
	readFailed // keep the previous symbols, retry when this path is next examined
	readRecent // read in the same clock tick as the write, recheck even on a stat hit
)

// An editor can preserve size and mtime across either a rename or an
// in-place save. Check the file identity and the inode change time too.
type fileVersion struct {
	dev, ino    uint64
	mtime, size int64
	ctime       int64
}

func versionOf(info os.FileInfo) fileVersion {
	st := info.Sys().(*syscall.Stat_t)
	return fileVersion{
		dev: uint64(st.Dev), ino: uint64(st.Ino),
		mtime: info.ModTime().UnixNano(), size: info.Size(), ctime: fileCtime(st),
	}
}

// Snapshots share immutable file versions and symbols. Only readRecent
// can become readComplete in place, while a save may be encoding it.
type fileData struct {
	fileVersion
	path     string // root-relative, forward slashes
	lang     Lang
	read     atomic.Uint32
	staged   string // last observed index oid, even when the worktree differs
	blob     string // verified Git blob oid of the extracted content; empty for dirty/untracked files
	syms     []entry
	symBytes uint64 // precomputed symbol estimate for O(Roots) Manager.Stats
}

func (f *fileData) reusable(limit int64, staged string) bool {
	if f.size > limit {
		return f.read.Load() == readTooLarge
	}
	return f.read.Load() == readComplete && f.staged == staged
}

// nameRef is a pointer-free index entry (16 bytes, zero GC pointer scanning)
// mapping a symbol's 64-bit FNV-1a name hash back to snapshot.files[fileIdx].syms[symIdx].
type nameRef struct {
	hash    uint64
	fileIdx uint32
	symIdx  uint32
}

type blobKey struct {
	blob string
	lang Lang
}

type snapshot struct {
	dir      directoryID // physical directory this listing belongs to
	realRoot string      // physical path at publication, for matching overlapping roots
	files    []*fileData // sorted by path
	goMods   []*fileData // LangGoMod files, sorted by path
	symbols  int
	estBytes uint64

	nameOnce  sync.Once
	nameBuilt atomic.Bool
	nameRefs  []nameRef // lazily built on first Definition/Lookup, sorted by (hash, fileIdx, symIdx)

	// Incremental delta overlay over an earlier snapshot's built nameRefs so
	// single-file edits/saves do not discard and re-sort millions of symbols.
	nameBase     *snapshot
	nameExcluded map[*fileData]bool
	nameAdded    []*fileData // sorted by path

	blobOnce sync.Once
	byBlob   map[blobKey]*fileData // lazily built on first worktree symbol reuse
}

func (s *snapshot) ensureBlobIndex() map[blobKey]*fileData {
	s.blobOnce.Do(func() {
		m := make(map[blobKey]*fileData, len(s.files))
		for _, f := range s.files {
			if f.blob != "" {
				m[blobKey{blob: f.blob, lang: f.lang}] = f
			}
		}
		if len(m) > 0 {
			s.byBlob = m
		}
	})
	return s.byBlob
}

func hashSymbolName(s string) uint64 {
	const (
		offset64 = 14695981039346656037
		prime64  = 1099511628211
	)
	var h uint64 = offset64
	for i := 0; i < len(s); i++ {
		h ^= uint64(s[i])
		h *= prime64
	}
	return h
}

func (s *snapshot) ensureNameIndex() []nameRef {
	s.nameOnce.Do(func() {
		total := s.symbols
		if total <= 0 {
			for _, f := range s.files {
				total += len(f.syms)
			}
		}
		if total == 0 {
			return
		}
		refs := make([]nameRef, 0, total)
		for fi, f := range s.files {
			for si := range f.syms {
				refs = append(refs, nameRef{
					hash:    hashSymbolName(f.syms[si].name),
					fileIdx: uint32(fi),
					symIdx:  uint32(si),
				})
			}
		}
		slices.SortFunc(refs, func(a, b nameRef) int {
			if a.hash != b.hash {
				if a.hash < b.hash {
					return -1
				}
				return 1
			}
			if a.fileIdx != b.fileIdx {
				if a.fileIdx < b.fileIdx {
					return -1
				}
				return 1
			}
			if a.symIdx < b.symIdx {
				return -1
			}
			if a.symIdx > b.symIdx {
				return 1
			}
			return 0
		})
		s.nameRefs = refs
		s.nameBuilt.Store(true)
	})
	return s.nameRefs
}

// forEachExactName visits every symbol in s whose exact name equals target,
// in canonical (fileIdx, symIdx) order, stopping early if fn returns false.
func (s *snapshot) forEachExactName(target string, fn func(f *fileData, e *entry) bool) {
	if s.nameBase != nil && !s.nameBuilt.Load() {
		s.forEachExactNameOverlay(target, fn)
		return
	}
	refs := s.ensureNameIndex()
	if len(refs) == 0 {
		return
	}
	h := hashSymbolName(target)
	idx := sort.Search(len(refs), func(i int) bool { return refs[i].hash >= h })
	for i := idx; i < len(refs) && refs[i].hash == h; i++ {
		f := s.files[refs[i].fileIdx]
		e := &f.syms[refs[i].symIdx]
		if e.name == target {
			if !fn(f, e) {
				return
			}
		}
	}
}

func (s *snapshot) forEachExactNameOverlay(target string, fn func(f *fileData, e *entry) bool) {
	base := s.nameBase
	refs := base.ensureNameIndex()
	h := hashSymbolName(target)
	baseIdx := 0
	if len(refs) > 0 {
		baseIdx = sort.Search(len(refs), func(i int) bool { return refs[i].hash >= h })
	}
	nextBase := func() (*fileData, *entry) {
		for baseIdx < len(refs) && refs[baseIdx].hash == h {
			ref := refs[baseIdx]
			baseIdx++
			f := base.files[ref.fileIdx]
			if s.nameExcluded[f] {
				continue
			}
			e := &f.syms[ref.symIdx]
			if e.name == target {
				return f, e
			}
		}
		return nil, nil
	}
	bf, be := nextBase()
	addIdx := 0
	for bf != nil || addIdx < len(s.nameAdded) {
		if addIdx < len(s.nameAdded) && (bf == nil || s.nameAdded[addIdx].path < bf.path) {
			af := s.nameAdded[addIdx]
			addIdx++
			for si := range af.syms {
				if af.syms[si].name == target {
					if !fn(af, &af.syms[si]) {
						return
					}
				}
			}
			continue
		}
		if !fn(bf, be) {
			return
		}
		bf, be = nextBase()
	}
}

// config is shared by all indexes of a Manager.
type config struct {
	cacheDir    string
	maxFiles    int
	maxFileSize int64
	workers     int
	tokens      chan struct{} // global CPU budget across all roots
	reuse       func(root string) *snapshot
	include     []string // Options.Include
	maxGen      int
}

// rootIndex is the index of one root directory. Writers (sync, load, save)
// are serialised by opMu; readers only load the snapshot pointer.
type rootIndex struct {
	root string
	cfg  *config

	saveMu   sync.Mutex
	opMu     sync.Mutex
	dir      directoryID          // physical root of the current snapshot, guarded by opMu
	files    map[string]*fileData // guarded by opMu
	genFiles map[string]bool      // subset admitted by Include, guarded by opMu
	dirty    bool                 // guarded by opMu: changes not yet saved
	promoted bool                 // readRecent promoted in place, save by release
	dirtyGen uint64               // guarded by opMu: bumped on every dirty mutation

	snap atomic.Pointer[snapshot]

	done, total atomic.Int64

	mu        sync.Mutex // guards the fields below
	state     State
	err       error
	updated   time.Time
	ms        int64
	generated int
	listingLimits
}

// Remember the first omitted path from each listing to recognize its removal.
type listingLimits struct {
	overflow    string
	genOverflow string
}

func newRootIndex(root string, cfg *config) *rootIndex {
	x := &rootIndex{root: root, cfg: cfg, files: map[string]*fileData{}, state: StateIdle}
	if len(cfg.include) > 0 {
		x.genFiles = make(map[string]bool)
	}
	x.snap.Store(&snapshot{})
	return x
}

func (x *rootIndex) status() Status {
	x.mu.Lock()
	defer x.mu.Unlock()
	s := x.snap.Load()
	st := Status{
		Root:               x.root,
		State:              x.state,
		Files:              len(s.files),
		Symbols:            s.symbols,
		Done:               x.done.Load(),
		Total:              x.total.Load(),
		Updated:            x.updated,
		Ms:                 x.ms,
		Truncated:          x.overflow != "",
		Generated:          x.generated,
		GeneratedTruncated: x.genOverflow != "",
	}
	if x.err != nil {
		st.Error = x.err.Error()
	}
	return st
}

func (x *rootIndex) setState(s State, err error) {
	x.mu.Lock()
	x.state, x.err = s, err
	x.mu.Unlock()
}

func (s *snapshot) matchesRoot(root string) bool {
	dir, err := directoryOf(root)
	return err == nil && dir == s.dir
}

// A saved root can be replaced or its symlink retargeted without a watch
// event or a HEAD change. Hide the old directory immediately and request
// a full refresh only on the first query that notices the replacement.
func (x *rootIndex) currentSnapshot() (snap *snapshot, refresh bool) {
	snap = x.snap.Load()
	if snap.realRoot == "" { // no listing published yet
		return snap, false
	}
	if snap.matchesRoot(x.root) {
		return snap, false
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	refresh = x.snap.Load() == snap && !x.updated.IsZero()
	if refresh {
		x.state, x.err, x.updated = StateIndexing, nil, time.Time{}
	}
	return &snapshot{}, refresh
}

func fileEstBytes(f *fileData) uint64 {
	return uint64(len(f.path)) + fileEstimateBytes + f.symBytes
}

// publish builds a new snapshot from the file map. Caller holds opMu.
func (x *rootIndex) publish() {
	files := make([]*fileData, 0, len(x.files))
	var goMods []*fileData
	n := 0
	var est uint64
	for _, f := range x.files {
		files = append(files, f)
		if f.lang == LangGoMod {
			goMods = append(goMods, f)
		}
		n += len(f.syms)
		est += fileEstBytes(f)
	}
	sort.Slice(files, func(i, j int) bool { return files[i].path < files[j].path })
	if len(goMods) > 1 {
		sort.Slice(goMods, func(i, j int) bool { return goMods[i].path < goMods[j].path })
	}
	x.snap.Store(&snapshot{dir: x.dir, realRoot: gitx.RealPath(x.root), files: files, goMods: goMods, symbols: n, estBytes: est})
}

const maxIncrementalDelta = 64

// publishDelta applies a small batch of changed/deleted paths onto the
// already-sorted previous snapshot via binary search instead of iterating
// x.files and O(N log N) re-sorting all N files. Caller holds opMu.
func (x *rootIndex) publishDelta(changed []string) {
	prev := x.snap.Load()
	if prev == nil || len(changed) > maxIncrementalDelta {
		x.publish()
		return
	}
	if len(changed) == 0 {
		return
	}
	slices.Sort(changed)
	changed = slices.Compact(changed)

	files := slices.Clone(prev.files)
	goMods := slices.Clone(prev.goMods)
	symbols := prev.symbols
	est := prev.estBytes
	cmpPath := func(f *fileData, target string) int { return strings.Compare(f.path, target) }

	var base *snapshot
	var excluded map[*fileData]bool
	var added []*fileData
	if prev.nameBuilt.Load() {
		base = prev
		excluded = map[*fileData]bool{}
	} else if prev.nameBase != nil && prev.nameBase.nameBuilt.Load() {
		base = prev.nameBase
		excluded = maps.Clone(prev.nameExcluded)
		if excluded == nil {
			excluded = map[*fileData]bool{}
		}
		added = slices.Clone(prev.nameAdded)
	}

	for _, p := range changed {
		newFD := x.files[p]
		idx, found := slices.BinarySearchFunc(files, p, cmpPath)
		var oldFD *fileData
		if found {
			oldFD = files[idx]
		}
		if oldFD == newFD {
			continue
		}
		if base != nil {
			if oldFD != nil {
				if ai, inAdded := slices.BinarySearchFunc(added, oldFD.path, cmpPath); inAdded && added[ai] == oldFD {
					added = slices.Delete(added, ai, ai+1)
				} else {
					excluded[oldFD] = true
				}
			}
			if newFD != nil {
				ai, _ := slices.BinarySearchFunc(added, newFD.path, cmpPath)
				added = slices.Insert(added, ai, newFD)
			}
		}
		if oldFD != nil {
			symbols -= len(oldFD.syms)
			est -= fileEstBytes(oldFD)
		}
		if newFD != nil {
			symbols += len(newFD.syms)
			est += fileEstBytes(newFD)
		}
		switch {
		case found && newFD != nil:
			files[idx] = newFD
		case found && newFD == nil:
			files = slices.Delete(files, idx, idx+1)
		case !found && newFD != nil:
			files = slices.Insert(files, idx, newFD)
		}
		if (oldFD != nil && oldFD.lang == LangGoMod) || (newFD != nil && newFD.lang == LangGoMod) {
			gi, gFound := slices.BinarySearchFunc(goMods, p, cmpPath)
			switch {
			case newFD != nil && newFD.lang == LangGoMod && gFound:
				goMods[gi] = newFD
			case newFD != nil && newFD.lang == LangGoMod && !gFound:
				goMods = slices.Insert(goMods, gi, newFD)
			case gFound:
				goMods = slices.Delete(goMods, gi, gi+1)
			}
		}
	}
	if len(goMods) == 0 {
		goMods = nil
	}
	nextSnap := &snapshot{dir: x.dir, realRoot: gitx.RealPath(x.root), files: files, goMods: goMods, symbols: symbols, estBytes: est}
	if base != nil && len(excluded)+len(added) <= maxIncrementalDelta {
		nextSnap.nameBase = base
		nextSnap.nameExcluded = excluded
		nextSnap.nameAdded = added
	}
	x.snap.Store(nextSnap)
}

type syncJob struct {
	path string
	old  *fileData
	blob string
}

type syncResult struct {
	path     string
	fd       *fileData // nil: file is gone or no longer indexable
	changed  bool
	promoted bool // only the cached read state changed
}

// sync brings the index up to date. With paths == nil it re-lists the whole
// root (first build, branch switch); otherwise only the given absolute or
// root-relative paths (files or directories) are re-examined. Stable file
// versions need no reread. Cancellation keeps every file processed so far
// and returns ctx.Err().
func (x *rootIndex) sync(ctx context.Context, paths []string) error {
	x.opMu.Lock()
	defer x.opMu.Unlock()
	start := time.Now()
	x.setState(StateIndexing, nil)
	x.done.Store(0)
	x.total.Store(0)

	jobs, removed, limits, err := x.plan(ctx, paths)
	if err != nil {
		x.finish(ctx, start, limits, err)
		return err
	}
	x.total.Store(int64(len(jobs)))
	// Wait for the first verified blob that needs symbols before
	// loading a potentially large main cache. File saves skip it.
	var mainBlobs func() map[blobKey]*fileData
	if paths == nil && len(jobs) > 0 && x.cfg.reuse != nil {
		mainBlobs = sync.OnceValue(func() map[blobKey]*fileData {
			if main := x.cfg.reuse(x.root); main != nil {
				return main.ensureBlobIndex()
			}
			return nil
		})
	}
	changed, err := x.run(ctx, jobs, mainBlobs)
	if len(removed) > 0 {
		changed = append(changed, removed...)
	}
	if prev := x.snap.Load(); len(changed) > 0 || prev.realRoot == "" || prev.dir != x.dir {
		if len(changed) > 0 && len(changed) <= maxIncrementalDelta {
			x.publishDelta(changed)
		} else {
			x.publish()
		}
	}
	x.finish(ctx, start, limits, err)
	return err
}

func (x *rootIndex) finish(ctx context.Context, start time.Time, limits listingLimits, err error) {
	x.mu.Lock()
	defer x.mu.Unlock()
	switch {
	case err == nil:
		x.listingLimits, x.generated = limits, len(x.genFiles)
		x.state, x.err = StateReady, nil
		x.updated = time.Now()
		x.ms = time.Since(start).Milliseconds()
	case ctx.Err() != nil:
		// Interrupted (Close or Release): keep whatever state reads best.
		if x.updated.IsZero() {
			x.state = StateIdle
		} else {
			x.state = StateReady
		}
		x.err = nil
	default:
		x.state, x.err = StateError, err
	}
}

// plan computes the files to examine. Caller holds opMu.
func (x *rootIndex) plan(ctx context.Context, paths []string) ([]syncJob, []string, listingLimits, error) {
	limits := x.listingLimits
	if err := ctx.Err(); err != nil {
		return nil, nil, limits, err
	}
	dir, err := directoryOf(x.root)
	if err != nil {
		return nil, nil, limits, err
	}
	var maxGenerated int
	if len(x.cfg.include) > 0 {
		maxGenerated = x.cfg.maxGen
	}
	// Replacing a directory (or retargeting its alias) can preserve every
	// relative path, size and mtime. Only reuse files from the same root.
	if paths == nil || dir != x.dir {
		l, err := listFiles(ctx, x.root, x.cfg.maxFiles, maxGenerated, nil)
		if err != nil {
			return nil, nil, limits, err
		}
		var g listing
		if len(x.cfg.include) > 0 && l.gitDir != "" && l.overflow == "" {
			g, err = listGenerated(ctx, x.root, l.gitDir, x.cfg.include, min(x.cfg.maxGen, x.cfg.maxFiles-len(l.paths)), nil)
			if err != nil {
				return nil, nil, limits, err
			}
			l.paths = append(l.paths, g.paths...)
		}
		clear(x.genFiles)
		for _, p := range g.paths {
			x.genFiles[p] = true
		}
		listed := make(map[string]bool, len(l.paths))
		for _, p := range l.paths {
			listed[p] = true
		}
		var removed []string
		for p := range x.files {
			if dir != x.dir || !listed[p] {
				delete(x.files, p)
				x.dirty = true
				x.dirtyGen++
				removed = append(removed, p)
			}
		}
		x.dir = dir
		jobs := make([]syncJob, 0, len(l.paths))
		for _, p := range l.paths {
			jobs = append(jobs, syncJob{path: p, old: x.files[p], blob: l.blobs[p]})
		}
		return jobs, removed, listingLimits{overflow: l.overflow, genOverflow: g.overflow}, nil
	}
	rels := make(map[string]bool, len(paths))
	validDir := gitx.NewWorktreeDirCheck(x.root)
	checkouts := checkoutDirs{}
	for _, p := range paths {
		if err := ctx.Err(); err != nil {
			return nil, nil, limits, err
		}
		r, ok := x.rel(p)
		if !ok {
			continue
		}
		// A file event can precede the checkout's directory event. Drop
		// the whole subtree, including siblings with no notification.
		dir := path.Dir(r)
		for dir != "." && !validDir(dir) {
			dir = path.Dir(dir) // a delayed delete may outlive its directory
		}
		if sub := checkouts.nested(x.root, dir); sub != "" {
			r = sub
		}
		// An ignore rule can change eligibility even for files with no event.
		if r == "" || path.Base(r) == ".gitignore" && isGitRoot(x.root) {
			return x.plan(ctx, nil)
		}
		rels[r] = true
	}
	// Reconcile just the affected subtrees. Drop missing files only after
	// listing succeeds, and reuse their slots for additions in this batch.
	want, stale := map[string]bool{}, map[string]bool{}
	var toList, dirs []string
	files := x.snap.Load().files
nextPath:
	for r := range rels {
		if err := ctx.Err(); err != nil {
			return nil, nil, limits, err
		}
		if underPath(rels, path.Dir(r)) {
			continue // the parent event covers this subtree
		}
		var info os.FileInfo
		if validDir(path.Dir(r)) {
			info, _ = os.Lstat(filepath.Join(x.root, filepath.FromSlash(r)))
			if info != nil && info.IsDir() && checkouts.nested(x.root, r) != "" {
				info = nil // treat the checkout as a removed directory
			}
		}
		// An edit to an omitted file doesn't free a slot. Losing that
		// file (or its parent) can clear the corresponding truncation.
		for _, omitted := range [...]string{x.overflow, x.genOverflow} {
			if r == omitted && info != nil && info.Mode().IsRegular() {
				continue nextPath
			}
			if omitted != "" && (r == omitted || strings.HasPrefix(omitted, r+"/")) {
				return x.plan(ctx, nil)
			}
		}
		if x.files[r] != nil {
			if info != nil && info.Mode().IsRegular() {
				want[r] = true // known edits need no listing
				continue
			}
			stale[r] = true
		} else {
			// A deleted or replaced directory may have no child events.
			prefix := r + "/"
			i := sort.Search(len(files), func(i int) bool { return files[i].path >= prefix })
			for ; i < len(files) && strings.HasPrefix(files[i].path, prefix); i++ {
				stale[files[i].path] = true
			}
		}
		if info != nil && (info.IsDir() || info.Mode().IsRegular() && LangOf(r) != "") {
			if info.IsDir() && len(x.cfg.include) > 0 {
				dirs = append(dirs, r)
			}
			toList = append(toList, r)
		}
	}
	var l listing
	room := x.cfg.maxFiles - len(x.files) + len(stale)
	if len(toList) > 0 && (room > 0 || x.overflow == "") {
		var err error
		l, err = listFiles(ctx, x.root, room, maxGenerated, toList)
		if errors.Is(err, syscall.E2BIG) {
			// Long pathspecs or a large environment can still exceed ARG_MAX.
			return x.plan(ctx, nil)
		}
		if err != nil {
			return nil, nil, limits, err
		}
		if l.overflow != "" {
			if len(x.genFiles) > 0 {
				return x.plan(ctx, nil) // ordinary files take priority over generated files
			}
			limits = listingLimits{overflow: l.overflow}
		}
		for _, p := range l.paths {
			want[p] = true
			delete(stale, p)
		}
	}
	if len(stale) > 0 && x.overflow != "" {
		return x.plan(ctx, nil) // fill vacated slots from the truncated listing
	}
	// A generated slot can be reused within this batch. Reconcile against
	// all candidates only when a limit affects which files should win.
	generatedRoom := x.cfg.maxGen - len(x.genFiles)
	if len(x.genFiles) > 0 {
		for p := range stale {
			if x.genFiles[p] {
				generatedRoom++
			}
		}
	}
	generatedRoom = min(generatedRoom, room-len(l.paths))
	if x.genOverflow != "" && generatedRoom > 0 {
		return x.plan(ctx, nil)
	}
	// A deletion can bypass both listing and workers. Check before committing it.
	if err := ctx.Err(); err != nil {
		return nil, nil, limits, err
	}
	if len(x.cfg.include) > 0 && l.gitDir != "" && limits.overflow == "" {
		scope, err := generatedScope(ctx, x.root, x.cfg.include, toList, dirs, want)
		if err != nil {
			return nil, nil, limits, err
		}
		if generatedRoom == 0 && x.genOverflow != "" {
			// No slot opened. Only earlier candidates could displace a
			// generated file, and ordinary files have already been listed.
			for p := range scope {
				if len(x.genFiles) == 0 || afterGeneratedLimit(p, x.genOverflow) {
					delete(scope, p)
				}
			}
		}
		g, err := listGenerated(ctx, x.root, l.gitDir, x.cfg.include, generatedRoom, scope)
		if errors.Is(err, syscall.E2BIG) || g.overflow != "" {
			return x.plan(ctx, nil)
		}
		if err != nil {
			return nil, nil, limits, err
		}
		for _, p := range l.paths {
			delete(x.genFiles, p)
		}
		for _, p := range g.paths {
			x.genFiles[p] = true
			want[p] = true
			delete(stale, p)
		}
	}
	var removed []string
	for p := range stale {
		delete(x.genFiles, p)
		delete(x.files, p)
		x.dirty = true
		x.dirtyGen++
		removed = append(removed, p)
	}
	jobs := make([]syncJob, 0, len(want))
	for p := range want {
		old, blob := x.files[p], l.blobs[p]
		if old != nil && rels[p] && blob == "" {
			// Known edits skip Git listing. Recheck the last candidate
			// against the worktree bytes before sharing any symbols.
			blob = old.staged
		}
		jobs = append(jobs, syncJob{path: p, old: old, blob: blob})
	}
	sort.Slice(jobs, func(i, j int) bool { return jobs[i].path < jobs[j].path })
	return jobs, removed, limits, nil
}

// rel converts an absolute or root-relative path to the root-relative slash
// form. Paths outside the root are rejected.
func (x *rootIndex) rel(p string) (string, bool) {
	if !filepath.IsAbs(p) {
		p = filepath.Join(x.root, p)
	}
	r, err := filepath.Rel(x.root, filepath.Clean(p))
	if err != nil || r == ".." || strings.HasPrefix(r, ".."+string(filepath.Separator)) {
		return "", false
	}
	if r == "." {
		return "", true
	}
	return filepath.ToSlash(r), true
}

// run executes jobs on the shared worker budget and applies the results,
// returning the paths whose x.files entries changed or were deleted.
// Caller holds opMu; only this goroutine writes x.files.
func (x *rootIndex) run(ctx context.Context, jobs []syncJob, mainBlobs func() map[blobKey]*fileData) ([]string, error) {
	if len(jobs) == 0 {
		return nil, ctx.Err()
	}
	jobCh := make(chan syncJob)
	resCh := make(chan syncResult, 64)
	var wg sync.WaitGroup
	workers := min(x.cfg.workers, len(jobs))
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sc := indexWorkerScratch{mainBlobs: mainBlobs}
			for j := range jobCh {
				select {
				case x.cfg.tokens <- struct{}{}:
				case <-ctx.Done():
					continue
				}
				r := x.examineWithScratch(j, &sc)
				<-x.cfg.tokens
				resCh <- r
			}
		}()
	}
	go func() {
		defer close(jobCh)
		for _, j := range jobs {
			select {
			case jobCh <- j:
			case <-ctx.Done():
				return
			}
		}
	}()
	go func() {
		wg.Wait()
		close(resCh)
	}()
	var changed []string
	for r := range resCh {
		x.done.Add(1)
		if r.fd == nil {
			// A newly listed file can disappear before its first read.
			delete(x.genFiles, r.path)
		}
		if r.promoted {
			x.promoted = true
			x.dirtyGen++
		}
		if !r.changed {
			continue
		}
		x.dirty = true
		x.dirtyGen++
		changed = append(changed, r.path)
		if r.fd == nil {
			delete(x.files, r.path)
		} else {
			x.files[r.path] = r.fd
		}
	}
	return changed, ctx.Err()
}

type indexWorkerScratch struct {
	readBuf   []byte
	h1        hash.Hash
	h256      hash.Hash
	mainBlobs func() map[blobKey]*fileData
}

// A delayed save usually runs after the write's clock tick. Recheck
// recent entries then so a later open needn't rewrite a large cache.
// Only an exact match promotes the old entry in place. Other changes
// belong to the next sync, as do rechecks when all workers are busy.
func (x *rootIndex) recheckRecent(s *snapshot) {
	if !s.matchesRoot(x.root) {
		return
	}
	now := fileClock()
	validDir := gitx.NewWorktreeDirCheck(x.root)
	var sc indexWorkerScratch
	for _, f := range s.files {
		if f.read.Load() != readRecent || f.ctime >= now || !validDir(path.Dir(f.path)) {
			continue
		}
		select {
		case x.cfg.tokens <- struct{}{}:
			x.examineWithScratch(syncJob{path: f.path, old: f, blob: f.staged}, &sc)
			<-x.cfg.tokens
		default:
			return
		}
	}
}

// examine stats one file and re-extracts it when its version changed.
func (x *rootIndex) examine(j syncJob) syncResult {
	return x.examineWithScratch(j, &indexWorkerScratch{})
}

func (x *rootIndex) examineWithScratch(j syncJob, sc *indexWorkerScratch) syncResult {
	abs := filepath.Join(x.root, filepath.FromSlash(j.path))
	lang := LangOf(j.path)
	info, err := os.Lstat(abs)
	if err != nil || lang == "" || !info.Mode().IsRegular() {
		return syncResult{path: j.path, changed: j.old != nil}
	}
	version := versionOf(info)
	if j.old != nil && j.old.fileVersion == version && j.old.reusable(x.cfg.maxFileSize, j.blob) {
		return syncResult{path: j.path, fd: j.old}
	}
	fd := &fileData{path: j.path, lang: lang, fileVersion: version, staged: j.blob}
	if fd.size > x.cfg.maxFileSize {
		fd.read.Store(readTooLarge)
		return syncResult{path: j.path, fd: fd, changed: true}
	}
	beforeRead := fileClock()
	content, info2, ok, err := readSourceInto(abs, x.cfg.maxFileSize, &sc.readBuf)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return syncResult{path: j.path, changed: j.old != nil}
		}
		if j.old == nil || j.old.read.Load() == readFailed {
			return syncResult{path: j.path, fd: j.old}
		}
		// Preserve the last successful read and retry even on a stat hit.
		fd.fileVersion, fd.blob = j.old.fileVersion, j.old.blob
		fd.syms, fd.symBytes = j.old.syms, j.old.symBytes
		fd.read.Store(readFailed)
		return syncResult{path: j.path, fd: fd, changed: true}
	}
	if info2 != nil {
		// A rename between Lstat and Open can change which file we read.
		fd.fileVersion = versionOf(info2)
		if fd.size > x.cfg.maxFileSize {
			fd.read.Store(readTooLarge)
		} else if fd.ctime >= beforeRead {
			fd.read.Store(readRecent)
		}
	}
	if ok {
		var base *fileData
		if sc.matchesBlob(content, j.blob) {
			fd.blob = j.blob
			if j.old != nil && j.old.blob == fd.blob {
				base = j.old
			} else if sc.mainBlobs != nil {
				base = sc.mainBlobs()[blobKey{blob: fd.blob, lang: lang}]
			}
		}
		if base != nil {
			fd.syms = base.syms
			fd.symBytes = base.symBytes
		} else {
			fd.syms = toEntries(extractLang(lang, content))
			fd.symBytes = sumSymbolBytes(fd.syms)
		}
	}
	// Duplicate notifications must not discard the snapshot's name index.
	if old := j.old; old != nil && old.read.Load() == readRecent && old.fileVersion == fd.fileVersion &&
		old.staged == fd.staged && old.blob == fd.blob && slices.Equal(old.syms, fd.syms) {
		complete := fd.read.Load() == readComplete
		if complete {
			old.read.Store(readComplete)
		}
		return syncResult{path: j.path, fd: old, promoted: complete}
	}
	// Deliberate skips (too large or binary) are cacheable.
	return syncResult{path: j.path, fd: fd, changed: true}
}

func sumSymbolBytes(syms []entry) uint64 {
	var sum uint64
	for _, e := range syms {
		sum += uint64(len(e.name)+len(e.container)) + symbolEstimateBytes
	}
	return sum
}

// toEntries converts extracted symbols; all names of the file share one
// backing string to keep per-symbol allocations down.
func toEntries(syms []Symbol) []entry {
	if len(syms) == 0 {
		return nil
	}
	n := 0
	for _, s := range syms {
		n += len(s.Name)
	}
	var b strings.Builder
	b.Grow(n)
	for _, s := range syms {
		b.WriteString(s.Name)
	}
	blob := b.String()
	out := make([]entry, len(syms))
	off := 0
	for i, s := range syms {
		name := blob[off : off+len(s.Name)]
		off += len(s.Name)
		out[i] = newEntry(name, s.Container, s.Kind, s.Line, s.Column)
	}
	return out
}

func newEntry(name, container string, kind Kind, line, col int) entry {
	return entry{
		name:      name,
		container: container,
		mask:      charMask(name),
		line:      int32(line),
		col:       int32(col),
		kind:      kind,
	}
}
