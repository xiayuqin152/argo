package index

import (
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"errors"
	"hash"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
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

// fileData is the immutable per-file record. A snapshot shares fileData
// values with the next snapshot; updates replace whole records.
type fileData struct {
	path     string // root-relative, forward slashes
	lang     Lang
	mtime    int64 // UnixNano
	size     int64
	blob     string // verified Git blob oid of the extracted content; empty for dirty/untracked files
	syms     []entry
	symBytes uint64 // precomputed symbol estimate for O(Roots) Manager.Stats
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
	files    map[string]*fileData // guarded by opMu
	dirty    bool                 // guarded by opMu: changes not yet saved
	dirtyGen uint64               // guarded by opMu: bumped on every dirty mutation

	snap atomic.Pointer[snapshot]

	done, total atomic.Int64

	mu        sync.Mutex // guards the fields below
	state     State
	err       error
	updated   time.Time
	ms        int64
	truncated bool
	generated int  // files listed from cfg.include at the last full sync
	genTrunc  bool // more generated files existed
}

func newRootIndex(root string, cfg *config) *rootIndex {
	x := &rootIndex{root: root, cfg: cfg, files: map[string]*fileData{}, state: StateIdle}
	x.snap.Store(&snapshot{})
	return x
}

func (x *rootIndex) status() Status {
	s := x.snap.Load()
	x.mu.Lock()
	defer x.mu.Unlock()
	st := Status{
		Root:               x.root,
		State:              x.state,
		Files:              len(s.files),
		Symbols:            s.symbols,
		Done:               x.done.Load(),
		Total:              x.total.Load(),
		Updated:            x.updated,
		Ms:                 x.ms,
		Truncated:          x.truncated,
		Generated:          x.generated,
		GeneratedTruncated: x.genTrunc,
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
	x.snap.Store(&snapshot{files: files, goMods: goMods, symbols: n, estBytes: est})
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
	nextSnap := &snapshot{files: files, goMods: goMods, symbols: symbols, estBytes: est}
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
	base *fileData
}

type syncResult struct {
	path    string
	fd      *fileData // nil: file is gone or no longer indexable
	changed bool
}

// sync brings the index up to date. With paths == nil it re-lists the whole
// root (first build, branch switch); otherwise only the given absolute or
// root-relative paths (files or directories) are re-examined. Unchanged
// files (same mtime and size) are not read again. Cancellation keeps every
// file processed so far and returns ctx.Err().
func (x *rootIndex) sync(ctx context.Context, paths []string) error {
	x.opMu.Lock()
	defer x.opMu.Unlock()
	start := time.Now()
	x.setState(StateIndexing, nil)
	x.done.Store(0)
	x.total.Store(0)

	jobs, removed, truncated, gen, err := x.plan(ctx, paths)
	if err != nil {
		x.finish(start, err)
		return err
	}
	x.total.Store(int64(len(jobs)))
	if x.cfg.reuse != nil && paths == nil && needsSymbolReuse(jobs) {
		shareSymbols(jobs, x.cfg.reuse(x.root))
	}
	changed, err := x.run(ctx, jobs)
	if gen.full {
		x.mu.Lock()
		x.truncated = truncated
		x.generated, x.genTrunc = gen.files, gen.truncated
		x.mu.Unlock()
	}
	if len(removed) > 0 {
		changed = append(changed, removed...)
	}
	if len(changed) > 0 || x.snap.Load() == nil {
		if len(changed) > 0 && len(changed) <= maxIncrementalDelta {
			x.publishDelta(changed)
		} else {
			x.publish()
		}
	}
	x.finish(start, err)
	return err
}

func (x *rootIndex) finish(start time.Time, err error) {
	x.mu.Lock()
	defer x.mu.Unlock()
	switch {
	case err == nil:
		x.state, x.err = StateReady, nil
		x.updated = time.Now()
		x.ms = time.Since(start).Milliseconds()
	case errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded):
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

// generatedCount is what a full listing found under cfg.include.
type generatedCount struct {
	full      bool // the plan re-listed the whole root
	files     int
	truncated bool
}

// plan computes the files to examine. Caller holds opMu.
func (x *rootIndex) plan(ctx context.Context, paths []string) ([]syncJob, []string, bool, generatedCount, error) {
	var gen generatedCount
	if paths == nil {
		gen.full = true
		l, err := listFiles(ctx, x.root, x.cfg.maxFiles, nil)
		if err != nil {
			return nil, nil, false, gen, err
		}
		if len(x.cfg.include) > 0 && isGitRoot(x.root) {
			g, err := listGenerated(ctx, x.root, x.cfg.include, min(x.cfg.maxGen, x.cfg.maxFiles-len(l.paths)))
			if err != nil {
				return nil, nil, false, gen, err
			}
			l.paths = append(l.paths, g.paths...)
			gen.files, gen.truncated = len(g.paths), g.truncated
		}
		listed := make(map[string]bool, len(l.paths))
		jobs := make([]syncJob, 0, len(l.paths))
		for _, p := range l.paths {
			listed[p] = true
			jobs = append(jobs, syncJob{path: p, old: x.files[p], blob: l.blobs[p]})
		}
		var removed []string
		for p := range x.files {
			if !listed[p] {
				delete(x.files, p)
				x.dirty = true
				x.dirtyGen++
				removed = append(removed, p)
			}
		}
		return jobs, removed, l.truncated, gen, nil
	}
	rels := make([]string, 0, len(paths))
	for _, p := range paths {
		if r, ok := x.rel(p); ok {
			rels = append(rels, r)
		}
	}
	if len(rels) == 0 {
		return nil, nil, false, gen, nil
	}
	want := map[string]bool{}
	blobs := map[string]string{}
	whole := false
	for _, r := range rels {
		if r == "" {
			whole = true
		}
	}
	if whole {
		return x.plan(ctx, nil)
	}
	// Known files at or below each path: catches deletions, renames, and
	// dir-replaced-by-file. Exact hits resolve in O(1); directory prefixes use
	// binary search on the already-sorted snapshot.files in O(log N + K).
	var prefixes []string
	for _, r := range rels {
		if _, ok := x.files[r]; ok {
			want[r] = true
			continue
		}
		prefixes = append(prefixes, r+"/")
	}
	if len(prefixes) > 0 {
		prevSnap := x.snap.Load()
		if prevSnap != nil && len(prevSnap.files) == len(x.files) {
			snapFiles := prevSnap.files
			cmpPath := func(f *fileData, target string) int { return strings.Compare(f.path, target) }
			for _, pref := range prefixes {
				start, _ := slices.BinarySearchFunc(snapFiles, pref, cmpPath)
				for i := start; i < len(snapFiles) && strings.HasPrefix(snapFiles[i].path, pref); i++ {
					want[snapFiles[i].path] = true
				}
			}
		} else {
			for p := range x.files {
				for _, pref := range prefixes {
					if strings.HasPrefix(p, pref) {
						want[p] = true
						break
					}
				}
			}
		}
	}
	// New files the listing accepts (git ignore rules, skip rules). When every
	// updated path is already a known regular file in x.files (e.g. saving an
	// open file in VS Code), skip spawning `git ls-files`.
	needListing := len(prefixes) > 0
	if !needListing {
		for _, r := range rels {
			base := filepath.Base(r)
			if base == ".gitignore" || base == ".ignore" {
				needListing = true
				break
			}
			if info, statErr := os.Lstat(filepath.Join(x.root, filepath.FromSlash(r))); statErr == nil && info.IsDir() {
				needListing = true
				break
			}
		}
	}
	room := x.cfg.maxFiles - len(x.files)
	if needListing && room > 0 {
		l, err := listFiles(ctx, x.root, len(rels)+room, rels)
		if err != nil {
			return nil, nil, false, gen, err
		}
		for _, p := range l.paths {
			want[p] = true
			blobs[p] = l.blobs[p]
		}
	}
	jobs := make([]syncJob, 0, len(want))
	for p := range want {
		jobs = append(jobs, syncJob{path: p, old: x.files[p], blob: blobs[p]})
	}
	sort.Slice(jobs, func(i, j int) bool { return jobs[i].path < jobs[j].path })
	return jobs, nil, false, gen, nil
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
func (x *rootIndex) run(ctx context.Context, jobs []syncJob) ([]string, error) {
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
			var sc indexWorkerScratch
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
	readBuf []byte
	h1      hash.Hash
	h256    hash.Hash
}

// examine stats one file and re-extracts it when mtime or size changed.
func (x *rootIndex) examine(j syncJob) syncResult {
	return x.examineWithScratch(j, nil)
}

func (x *rootIndex) examineWithScratch(j syncJob, sc *indexWorkerScratch) syncResult {
	abs := filepath.Join(x.root, filepath.FromSlash(j.path))
	lang := LangOf(j.path)
	info, err := os.Lstat(abs)
	if err != nil || lang == "" || !info.Mode().IsRegular() {
		return syncResult{path: j.path, changed: j.old != nil}
	}
	mtime, size := info.ModTime().UnixNano(), info.Size()
	if j.old != nil && j.old.mtime == mtime && j.old.size == size && (j.blob == "" || j.old.blob == j.blob) {
		return syncResult{path: j.path}
	}
	fd := &fileData{path: j.path, lang: lang, mtime: mtime, size: size}
	if size > x.cfg.maxFileSize {
		return syncResult{path: j.path, fd: fd, changed: true}
	}
	var bufPtr *[]byte
	if sc != nil {
		bufPtr = &sc.readBuf
	}
	content, info2, ok, err := readSourceInto(abs, x.cfg.maxFileSize, bufPtr)
	if err != nil && errors.Is(err, fs.ErrNotExist) {
		return syncResult{path: j.path, changed: j.old != nil}
	}
	if info2 != nil {
		fd.mtime, fd.size = info2.ModTime().UnixNano(), info2.Size()
	}
	if ok {
		var h1, h256 hash.Hash
		if sc != nil {
			if len(j.blob) == 40 {
				if sc.h1 == nil {
					sc.h1 = sha1.New()
				}
				h1 = sc.h1
			} else if len(j.blob) == 64 {
				if sc.h256 == nil {
					sc.h256 = sha256.New()
				}
				h256 = sc.h256
			}
		}
		if matchesBlobWith(content, j.blob, h1, h256) {
			fd.blob = j.blob
		}
		if fd.blob != "" && j.base != nil {
			fd.syms = j.base.syms
			fd.symBytes = j.base.symBytes
		} else {
			fd.syms = toEntries(extractLang(lang, content))
			fd.symBytes = sumSymbolBytes(fd.syms)
		}
	}
	// Skipped files (too large, binary, unreadable) are kept with no symbols
	// so they are not read again until they change.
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
