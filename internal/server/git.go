package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"loom/internal/apierr"
	"loom/internal/gitx"
)

type repoStatus struct {
	Root   string `json:"root"`
	Branch string `json:"branch"`
	Ahead  int    `json:"ahead"`
	Behind int    `json:"behind"`
	// Unpushed (WF-18) is ahead for a branch with an upstream, else the
	// commits of HEAD on no remote-tracking branch; 0 without remotes.
	Unpushed int               `json:"unpushed"`
	Files    []gitx.FileStatus `json:"files"`
	// Truncated: the work tree has more than gitx.StatusLimit changed paths
	// and files holds the first ones.
	Truncated bool `json:"truncated"`
	// Error is why the status could not be read (git failed, timed out, the
	// config is broken…); Files is then empty and meaningless. A directory
	// that is simply not a git work tree has no entry at all.
	// Error, ErrorDetail and Code are the error response fields (apierr):
	// the Chinese summary, git's own text and the stable code.
	Error       string `json:"error,omitempty"`
	ErrorDetail string `json:"detail,omitempty"`
	Code        string `json:"code,omitempty"`
	TimedOut    bool   `json:"timedOut,omitempty"`
	// Operation is a rebase/merge/cherry-pick/revert/am stopped half way
	// (FT30-01); Conflicts counts the unmerged ("U") files among files.
	Operation *gitx.Operation `json:"operation,omitempty"`
	Conflicts int             `json:"conflicts"`
	// Sparse is the directory set of a partial (sparse) worktree (2026-11);
	// absent for a full checkout. The page shows 「部分检出：…」 from it.
	Sparse []string `json:"sparse,omitempty"`
}

// gitStatusParallel bounds the git status processes of one request.
const gitStatusParallel = 8

// maxGitConfigCache bounds the number of parsed <common>/config entries kept
// across repositories in gitStatusCache.
const maxGitConfigCache = 128

// maxGitStatusCache bounds the number of root entries kept in
// gitStatusCache.roots across workspaces and ephemeral worktrees.
const maxGitStatusCache = 256

// fileStamp is one file's cheap identity: mtime, size, inode/device, ctime,
// permissions, ownership and presence. Including dev/ino/ctime/mode catches
// coarse-clock atomic renames, symlink retargets and chmod transitions; a
// missing file and an empty one compare differently (ok).
type fileStamp struct {
	mod       int64
	size      int64
	dev       uint64
	ino       uint64
	ctimeSec  int64
	ctimeNsec int64
	mode      os.FileMode
	uid       uint32
	gid       uint32
	ok        bool
}

// gitStamp covers every place git status' answer can change without a working
// tree file event: the index, HEAD, config (common and worktree-local),
// info/sparse-checkout, the current branch's ref, its upstream ref,
// packed-refs and FETCH_HEAD. All of it is stat-only. A push or fetch
// updates refs/remotes/<remote>/<branch> without touching index or HEAD, and
// a commit --allow-empty or reset --soft moves only the branch ref.
type gitStamp struct {
	index          fileStamp
	head           fileStamp
	config         fileStamp
	worktreeConfig fileStamp
	sparseCheckout fileStamp
	branchRef      fileStamp
	upstream       fileStamp
	packedRefs     fileStamp
	fetchHead      fileStamp
	// op: a rebase step or a `git rebase --quit` changes no index or HEAD.
	op    gitx.Operation
	known bool
}

func stampFromInfo(info os.FileInfo) fileStamp {
	if info == nil || info.IsDir() {
		return fileStamp{}
	}
	st := fileStamp{
		mod:  info.ModTime().UnixNano(),
		size: info.Size(),
		mode: info.Mode(),
		ok:   true,
	}
	fillSysStamp(&st, info)
	return st
}

func statStamp(path string) fileStamp {
	if path == "" {
		return fileStamp{}
	}
	info, err := os.Stat(path)
	if err != nil {
		return fileStamp{}
	}
	return stampFromInfo(info)
}

func stampAnyFromInfo(info os.FileInfo) fileStamp {
	if info == nil {
		return fileStamp{}
	}
	st := fileStamp{
		mod:  info.ModTime().UnixNano(),
		size: info.Size(),
		mode: info.Mode(),
		ok:   true,
	}
	fillSysStamp(&st, info)
	return st
}

// statAnyStamp is statStamp that also accepts directories (so directory mtime,
// ctime and inode changes can validate caches keyed on directory contents).
func statAnyStamp(path string) fileStamp {
	if path == "" {
		return fileStamp{}
	}
	info, err := os.Stat(path)
	if err != nil {
		return fileStamp{}
	}
	return stampAnyFromInfo(info)
}

// lstatAnyStamp is statAnyStamp using os.Lstat so leaf deletions, replacements
// and symlink repoints are detected without following symlinks.
func lstatAnyStamp(path string) fileStamp {
	if path == "" {
		return fileStamp{}
	}
	info, err := os.Lstat(path)
	if err != nil {
		return fileStamp{}
	}
	return stampAnyFromInfo(info)
}

// readFileStamped reads path and stats the open file descriptor afterwards so
// callers can verify the bytes read still correspond to the expected fileStamp.
func readFileStamped(path string) ([]byte, fileStamp, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fileStamp{}, err
	}
	defer f.Close()
	raw, err := io.ReadAll(f)
	if err != nil {
		return nil, fileStamp{}, err
	}
	info, err := f.Stat()
	if err != nil {
		return nil, fileStamp{}, err
	}
	st := stampFromInfo(info)
	if !st.ok {
		return nil, fileStamp{}, errors.New("not a regular file")
	}
	return raw, st, nil
}

// parseConfigUpstreams parses every [branch "<name>"] section in raw git config
// bytes and returns a map of branch name → upstream ref path. Split or repeated
// sections accumulate remote/merge across the entire file (including empty-value
// overrides and remote = .).
func parseConfigUpstreams(raw []byte) map[string]string {
	type branchTrack struct {
		remote string
		merge  string
	}
	var branches map[string]branchTrack
	var curBranch string
	inBranch := false

	for len(raw) > 0 {
		var line []byte
		if nl := bytes.IndexByte(raw, '\n'); nl >= 0 {
			line = raw[:nl]
			raw = raw[nl+1:]
		} else {
			line = raw
			raw = nil
		}
		t := bytes.TrimSpace(line)
		if len(t) == 0 || t[0] == '#' || t[0] == ';' {
			continue
		}
		if t[0] == '[' {
			section := t[1:]
			if len(section) > 0 && section[len(section)-1] == ']' {
				section = section[:len(section)-1]
			}
			name, sub, hasSub := bytes.Cut(section, []byte{' '})
			if hasSub && bytes.EqualFold(name, []byte("branch")) {
				curBranch = string(bytes.Trim(sub, `"`))
				inBranch = true
			} else {
				inBranch = false
			}
			continue
		}
		if !inBranch {
			continue
		}
		key, value, found := bytes.Cut(t, []byte{'='})
		if !found {
			continue
		}
		k := bytes.TrimSpace(key)
		var isRemote, isMerge bool
		if bytes.Equal(k, []byte("remote")) {
			isRemote = true
		} else if bytes.Equal(k, []byte("merge")) {
			isMerge = true
		} else {
			continue
		}
		if branches == nil {
			branches = make(map[string]branchTrack)
		}
		bt := branches[curBranch]
		val := string(bytes.TrimSpace(value))
		if isRemote {
			bt.remote = val
		} else if isMerge {
			bt.merge = val
		}
		branches[curBranch] = bt
	}

	if len(branches) == 0 {
		return nil
	}
	const heads = "refs/heads/"
	var out map[string]string
	for br, bt := range branches {
		if bt.remote == "" || bt.merge == "" {
			continue
		}
		var up string
		if bt.remote == "." {
			up = bt.merge // a local upstream branch
		} else if suffix, ok := strings.CutPrefix(bt.merge, heads); ok {
			up = "refs/remotes/" + bt.remote + "/" + suffix
		}
		if up != "" {
			if out == nil {
				out = make(map[string]string, len(branches))
			}
			out[br] = up
		}
	}
	return out
}

// upstreamRefPath parses branch.<name>.remote/merge from the repository
// config. It is the ref ahead/behind is measured against; the default fetch
// refspec puts it at refs/remotes/<remote>/<branch>.
func upstreamRefPath(commonDir, branchRef string) string {
	const heads = "refs/heads/"
	branch, ok := strings.CutPrefix(branchRef, heads)
	if !ok {
		return ""
	}
	raw, err := os.ReadFile(filepath.Join(commonDir, "config"))
	if err != nil {
		return ""
	}
	return parseConfigUpstreams(raw)[branch]
}

// stampOf reads the fingerprint of the work tree at root. A root that is not
// itself a work tree root (a sub-directory root) has no stamp and must not be
// cached.
func stampOf(root string) gitStamp {
	gitDir, common, ok := gitx.Dirs(root)
	if !ok {
		return gitStamp{}
	}
	var st gitStamp
	st.head = statStamp(filepath.Join(gitDir, "HEAD"))
	if !st.head.ok {
		return gitStamp{}
	}
	st.index = statStamp(filepath.Join(gitDir, "index"))
	st.config = statStamp(filepath.Join(common, "config"))
	st.worktreeConfig = statStamp(filepath.Join(gitDir, "config.worktree"))
	st.sparseCheckout = statStamp(filepath.Join(gitDir, "info", "sparse-checkout"))
	st.packedRefs = statStamp(filepath.Join(common, "packed-refs"))
	st.fetchHead = statStamp(filepath.Join(gitDir, "FETCH_HEAD"))
	if op := gitx.ReadOperation(gitDir); op != nil {
		st.op = *op
	}
	if raw, err := os.ReadFile(filepath.Join(gitDir, "HEAD")); err == nil {
		if ref, found := strings.CutPrefix(strings.TrimSpace(string(raw)), "ref: "); found {
			ref = strings.TrimSpace(ref)
			st.branchRef = statStamp(filepath.Join(common, filepath.FromSlash(ref)))
			if up := upstreamRefPath(common, ref); up != "" {
				st.upstream = statStamp(filepath.Join(common, filepath.FromSlash(up)))
			}
		}
	}
	st.known = true
	return st
}

// gitRootMeta caches stat-validated metadata for one work tree root so repeat
// stampOf calls skip re-reading .git, commondir, HEAD, and config when their
// file stamps are unchanged.
type gitRootMeta struct {
	valid          bool
	dotGitDir      bool      // true when <root>/.git is a directory
	dotGitStamp    fileStamp // when !dotGitDir: stamp of <root>/.git file
	gitLookup      string    // original lookup path before resolving ".."
	gitDir         string
	commonDirStamp fileStamp // stamp of <gitDir>/commondir (ok=false when absent)
	commonLookup   string
	common         string

	headValid bool
	headStamp fileStamp
	headRef   string // symbolic ref from HEAD ("refs/heads/..."), "" if detached

	upValid      bool
	upCommon     string
	upConfig     fileStamp
	upRef        string
	upstreamPath string
}

type gitConfigEntry struct {
	stamp     fileStamp
	upstreams map[string]string // branch -> upstream ref path (immutable after publish)
}

type gitConfigFlight struct {
	done      chan struct{}
	stamp     fileStamp
	upstreams map[string]string
	ok        bool
}

// gitStatusResult is what one root's status read answers. found is false when
// the root is not in a git work tree (a cacheable negative answer).
type gitStatusResult struct {
	status *repoStatus
	found  bool
	err    error
}

type gitStatusEntry struct {
	// gen is bumped by every invalidation. A result read under an older gen is
	// still delivered to the callers already waiting for it, but is not cached.
	gen      uint64
	cached   *gitStatusCached
	flight   *gitFlight // non-nil while one compute runs for this root
	meta     gitRootMeta
	lastUsed uint64 // guarded by gitStatusCache.mu
}

// gitFlight is one in-progress read. Every caller that joined it receives its
// result (success or failure) instead of starting another git process.
type gitFlight struct {
	gen     uint64
	stamp   gitStamp // leader's start stamp (stamp.known indicates leader was cacheable)
	done    chan struct{}
	value   gitStatusResult
	ctx     context.Context
	cancel  context.CancelFunc
	callers int // guarded by gitStatusCache.mu; zero means the flight is orphaned
}

type gitStatusCached struct {
	gen   uint64
	stamp gitStamp
	value gitStatusResult
}

// gitStatusCache coalesces concurrent reads of the same root and, only where
// the answer can be proven current, serves the last answer until a watch
// event or a git file change invalidates it. Roots whose changes the watcher
// cannot see (a sub-directory root, a root outside the hub's watches, a repo
// with submodules) are coalesced but never cached: a stale answer is worse
// than a git process.
type gitStatusCache struct {
	mu            sync.Mutex
	roots         map[string]*gitStatusEntry
	configs       map[string]gitConfigEntry
	configFlights map[string]*gitConfigFlight
	configGen     uint64
	useSeq        uint64
	missInvGen    uint64
}

func newGitStatusCache() *gitStatusCache {
	return &gitStatusCache{
		roots:         map[string]*gitStatusEntry{},
		configs:       map[string]gitConfigEntry{},
		configFlights: map[string]*gitConfigFlight{},
	}
}

func (c *gitStatusCache) entry(root string) *gitStatusEntry {
	e := c.roots[root]
	if e == nil {
		e = &gitStatusEntry{}
		c.roots[root] = e
	}
	return e
}

func (c *gitStatusCache) touchLocked(e *gitStatusEntry) {
	c.useSeq++
	e.lastUsed = c.useSeq
}

func (c *gitStatusCache) evictLocked(keepRoot string) {
	for len(c.roots) > maxGitStatusCache {
		var victim string
		var victimEnt *gitStatusEntry
		for k, ent := range c.roots {
			if k == keepRoot || ent.flight != nil {
				continue
			}
			if victimEnt == nil || ent.lastUsed < victimEnt.lastUsed || (ent.lastUsed == victimEnt.lastUsed && k < victim) {
				victim = k
				victimEnt = ent
			}
		}
		if victimEnt == nil {
			return
		}
		victimEnt.cached = nil
		victimEnt.meta = gitRootMeta{}
		delete(c.roots, victim)
	}
}

// invalidate drops the cached answer for one root. It is called from the
// watcher (git HEAD/index events and working-tree file events). Unknown roots
// are not inserted into c.roots.
func (c *gitStatusCache) invalidate(root string) {
	c.mu.Lock()
	c.missInvGen++
	if e := c.roots[root]; e != nil {
		e.gen++
		e.cached = nil
		e.meta = gitRootMeta{}
	}
	c.mu.Unlock()
}

// invalidateRoots drops cached answers and metadata for the named roots only,
// keeping cached status, metadata and parsed git configs of unrelated watched
// repositories intact. Unknown roots are not inserted into c.roots.
func (c *gitStatusCache) invalidateRoots(roots []string) {
	if len(roots) == 0 {
		return
	}
	c.mu.Lock()
	c.missInvGen++
	for _, root := range roots {
		if e := c.roots[root]; e != nil {
			e.gen++
			e.cached = nil
			e.meta = gitRootMeta{}
		}
	}
	c.mu.Unlock()
}

// forget removes deleted or dropped worktree roots from the cache, releasing
// their cached status slices and metadata immediately. In-flight entries have
// their generation bumped so compute() prunes them when the flight finishes.
func (c *gitStatusCache) forget(roots ...string) {
	if c == nil || len(roots) == 0 {
		return
	}
	c.mu.Lock()
	bumped := false
	forgetKey := func(key string) {
		if e := c.roots[key]; e != nil {
			e.gen++
			e.cached = nil
			e.meta = gitRootMeta{}
			if e.flight == nil {
				delete(c.roots, key)
			}
		}
	}
	for _, root := range roots {
		if root == "" {
			continue
		}
		if !bumped {
			c.missInvGen++
			bumped = true
		}
		forgetKey(root)
		if clean := filepath.Clean(root); clean != root {
			forgetKey(clean)
		}
	}
	c.mu.Unlock()
}

// invalidateAll drops every cached answer. Opening a context subscription
// calls it: edits made while no page watched that root produced no event.
func (c *gitStatusCache) invalidateAll() {
	c.mu.Lock()
	for _, e := range c.roots {
		e.gen++
		e.cached = nil
		e.meta = gitRootMeta{}
	}
	clear(c.configs)
	c.configGen++
	c.missInvGen++
	c.mu.Unlock()
}

// upstreamRef returns the upstream ref path for branch under commonDir's config
// at configStamp, coalescing concurrent cold reads across sibling worktrees.
// ok is true only when the answer is backed by a verified read matching
// configStamp (never caching read errors or TOCTOU mismatches).
func (c *gitStatusCache) upstreamRef(common string, configStamp fileStamp, branch string) (string, bool) {
	if !configStamp.ok {
		return "", true
	}
	for {
		c.mu.Lock()
		if ent, ok := c.configs[common]; ok && ent.stamp == configStamp {
			up := ent.upstreams[branch]
			c.mu.Unlock()
			return up, true
		}
		if f := c.configFlights[common]; f != nil {
			c.mu.Unlock()
			<-f.done
			if f.ok && f.stamp == configStamp {
				return f.upstreams[branch], true
			}
			if f.stamp == configStamp {
				return f.upstreams[branch], false
			}
			continue
		}
		genBefore := c.configGen
		if c.configFlights == nil {
			c.configFlights = map[string]*gitConfigFlight{}
		}
		f := &gitConfigFlight{done: make(chan struct{}), stamp: configStamp}
		c.configFlights[common] = f
		c.mu.Unlock()

		var upstreams map[string]string
		var cacheOK bool
		func() {
			defer func() {
				c.mu.Lock()
				if c.configFlights[common] == f {
					delete(c.configFlights, common)
				}
				f.upstreams = upstreams
				f.ok = cacheOK
				if cacheOK && c.configGen == genBefore {
					if c.configs == nil {
						c.configs = map[string]gitConfigEntry{}
					}
					if _, exists := c.configs[common]; !exists && len(c.configs) >= maxGitConfigCache {
						clear(c.configs)
					}
					c.configs[common] = gitConfigEntry{
						stamp:     configStamp,
						upstreams: upstreams,
					}
				}
				close(f.done)
				c.mu.Unlock()
			}()
			raw, readStamp, err := readFileStamped(filepath.Join(common, "config"))
			if err != nil {
				return
			}
			upstreams = parseConfigUpstreams(raw)
			if readStamp == configStamp {
				cacheOK = true
			}
		}()
		return upstreams[branch], cacheOK
	}
}

// A relative pointer can move intact to a different physical parent.
// Ask the filesystem before reusing a path that was simplified on read.
func sameGitDir(lookup, resolved string) bool {
	if lookup == resolved {
		return true
	}
	a, err := os.Stat(lookup)
	if err != nil {
		return false
	}
	b, err := os.Stat(resolved)
	return err == nil && os.SameFile(a, b)
}

// stampOf reads the fingerprint of the work tree at root using stat-validated
// per-root metadata and a shared, bounded <common>/config cache. All filesystem
// I/O runs outside c.mu, and non-git roots never insert entries into c.roots.
func (c *gitStatusCache) stampOf(root string) gitStamp {
	var meta gitRootMeta
	var genBefore uint64
	c.mu.Lock()
	allGen := c.configGen
	missBefore := c.missInvGen
	e0 := c.roots[root]
	hadEntry := e0 != nil
	if e0 != nil {
		meta = e0.meta
		genBefore = e0.gen
		c.touchLocked(e0)
	}
	c.mu.Unlock()

	dotGitPath := filepath.Join(root, ".git")
	dotGitInfo, err := os.Stat(dotGitPath)
	if err != nil {
		return gitStamp{}
	}

	var gitDir, gitLookup, commonLookup string
	var dotGitDir bool
	var dotGitStamp fileStamp
	var dirsCacheable bool

	if dotGitInfo.IsDir() {
		dotGitDir = true
		gitDir = dotGitPath
		dirsCacheable = true
	} else {
		dotGitStamp = stampFromInfo(dotGitInfo)
		if !dotGitStamp.mode.IsRegular() {
			return gitStamp{}
		}
		if meta.valid && !meta.dotGitDir && meta.dotGitStamp == dotGitStamp && sameGitDir(meta.gitLookup, meta.gitDir) {
			gitDir, gitLookup = meta.gitDir, meta.gitLookup
			dirsCacheable = true
		} else {
			raw, readStamp, err := readFileStamped(dotGitPath)
			if err != nil {
				return gitStamp{}
			}
			var ok bool
			gitDir, gitLookup, ok = gitx.ParseGitPath(root, raw, "gitdir: ")
			if !ok {
				return gitStamp{}
			}
			dirsCacheable = readStamp == dotGitStamp
		}
	}

	commonDirPath := filepath.Join(gitDir, "commondir")
	commonDirStamp := statStamp(commonDirPath)
	common := gitDir
	commonCacheable := dirsCacheable
	if commonDirStamp.ok {
		if !commonDirStamp.mode.IsRegular() {
			return gitStamp{}
		}
		if meta.valid && meta.dotGitDir == dotGitDir && (dotGitDir || meta.dotGitStamp == dotGitStamp) &&
			meta.gitDir == gitDir && meta.commonDirStamp == commonDirStamp && sameGitDir(meta.commonLookup, meta.common) {
			common, commonLookup = meta.common, meta.commonLookup
		} else {
			raw, readStamp, err := readFileStamped(commonDirPath)
			if err != nil {
				commonCacheable = false
			} else {
				var ok bool
				common, commonLookup, ok = gitx.ParseGitPath(gitDir, raw, "")
				if !ok {
					return gitStamp{}
				}
				if readStamp != commonDirStamp {
					commonCacheable = false
				}
			}
		}
	}

	var st gitStamp
	headPath := filepath.Join(gitDir, "HEAD")
	st.head = statStamp(headPath)
	if !st.head.ok {
		return gitStamp{}
	}
	st.index = statStamp(filepath.Join(gitDir, "index"))
	st.config = statStamp(filepath.Join(common, "config"))
	st.worktreeConfig = statStamp(filepath.Join(gitDir, "config.worktree"))
	st.sparseCheckout = statStamp(filepath.Join(gitDir, "info", "sparse-checkout"))
	st.packedRefs = statStamp(filepath.Join(common, "packed-refs"))
	st.fetchHead = statStamp(filepath.Join(gitDir, "FETCH_HEAD"))
	if op := gitx.ReadOperation(gitDir); op != nil {
		st.op = *op
	}

	var headRef string
	var headCacheable bool
	if meta.headValid && meta.gitDir == gitDir && meta.headStamp == st.head {
		headRef = meta.headRef
		headCacheable = true
	} else {
		if raw, readStamp, err := readFileStamped(headPath); err == nil {
			if ref, found := strings.CutPrefix(strings.TrimSpace(string(raw)), "ref: "); found {
				headRef = strings.TrimSpace(ref)
			}
			if readStamp == st.head {
				headCacheable = true
			}
		}
	}

	var upstreamPath string
	var upCacheable bool
	if headRef != "" {
		st.branchRef = statStamp(filepath.Join(common, filepath.FromSlash(headRef)))
		if branch, ok := strings.CutPrefix(headRef, "refs/heads/"); ok {
			if meta.upValid && meta.upCommon == common && meta.upConfig == st.config && meta.upRef == headRef {
				upstreamPath = meta.upstreamPath
				upCacheable = true
			} else {
				upstreamPath, upCacheable = c.upstreamRef(common, st.config, branch)
			}
			if upstreamPath != "" {
				st.upstream = statStamp(filepath.Join(common, filepath.FromSlash(upstreamPath)))
			}
		} else {
			upCacheable = true
		}
	}
	st.known = true

	var nextMeta gitRootMeta
	if commonCacheable {
		nextMeta.valid = true
		nextMeta.dotGitDir = dotGitDir
		nextMeta.dotGitStamp = dotGitStamp
		nextMeta.gitLookup = gitLookup
		nextMeta.gitDir = gitDir
		nextMeta.commonDirStamp = commonDirStamp
		nextMeta.commonLookup = commonLookup
		nextMeta.common = common
		if headCacheable {
			nextMeta.headValid = true
			nextMeta.headStamp = st.head
			nextMeta.headRef = headRef
		}
	}
	if upCacheable && headRef != "" {
		nextMeta.upValid = true
		nextMeta.upCommon = common
		nextMeta.upConfig = st.config
		nextMeta.upRef = headRef
		nextMeta.upstreamPath = upstreamPath
	}

	if nextMeta != meta {
		c.mu.Lock()
		if c.configGen == allGen {
			e := c.roots[root]
			if e == nil && !hadEntry && c.missInvGen == missBefore {
				e = &gitStatusEntry{}
				c.roots[root] = e
			}
			if e != nil && e.gen == genBefore {
				e.meta = nextMeta
				c.touchLocked(e)
				c.evictLocked(root)
			}
		}
		c.mu.Unlock()
	}

	return st
}

// leave stops the shared read only when its last caller leaves. In particular,
// cancelling its leader must not cancel a read that a waiter still needs.
func (c *gitStatusCache) leave(f *gitFlight) {
	c.mu.Lock()
	defer c.mu.Unlock()
	f.callers--
	if f.callers == 0 {
		f.cancel()
	}
}

// compute runs one read and always releases its flight, including on panic,
// so a failed read can never leave later callers waiting forever.
func (c *gitStatusCache) compute(root string, cacheable bool, stamp gitStamp, gen uint64, f *gitFlight, fn func(context.Context) gitStatusResult) {
	defer f.cancel()
	defer func() {
		if r := recover(); r != nil {
			f.value = gitStatusResult{err: fmt.Errorf("git status panic: %v", r)}
		}
		c.mu.Lock()
		if e := c.roots[root]; e != nil {
			if e.flight == f {
				e.flight = nil
			}
			if cacheable && e.gen == gen && f.value.err == nil && f.ctx.Err() == nil {
				e.cached = &gitStatusCached{gen: gen, stamp: stamp, value: f.value}
				c.touchLocked(e)
				c.evictLocked(root)
			}
			if e.flight == nil && e.cached == nil && !e.meta.valid && !e.meta.headValid && !e.meta.upValid {
				delete(c.roots, root)
			}
		}
		close(f.done)
		c.mu.Unlock()
	}()
	f.value = fn(f.ctx)
}

// get returns the cached answer for root or computes it once. Concurrent
// callers share one compute; an invalidation during a compute makes waiters
// retry, so they never receive an answer older than the event that woke them.
// A waiter returns as soon as its own request is cancelled. The shared compute
// is cancelled when all its callers have left.
func (c *gitStatusCache) get(ctx context.Context, root string, cacheable bool, compute func(context.Context) gitStatusResult) gitStatusResult {
	for {
		if err := ctx.Err(); err != nil {
			return gitStatusResult{err: err}
		}
		canCache := cacheable
		var stamp gitStamp
		if canCache {
			stamp = c.stampOf(root)
			// A root that is not itself a work tree root has no stamp; never
			// cache an answer we cannot prove current.
			canCache = stamp.known
		}
		c.mu.Lock()
		e := c.entry(root)
		if canCache && e.cached != nil && e.cached.gen == e.gen && e.cached.stamp == stamp {
			c.touchLocked(e)
			value := e.cached.value
			c.mu.Unlock()
			return value
		}
		if e.flight != nil {
			f := e.flight
			if f.callers == 0 || f.gen != e.gen || (canCache && (!f.stamp.known || f.stamp != stamp)) {
				// The in-flight read is orphaned, superseded, unstamped, or
				// predates a ref-only stamp change. Wait for it to finish
				// without joining it, then retry with a fresh read.
				c.mu.Unlock()
				select {
				case <-f.done:
					continue
				case <-ctx.Done():
					return gitStatusResult{err: ctx.Err()}
				}
			}
			f.callers++
			c.mu.Unlock()
			select {
			case <-f.done:
			case <-ctx.Done():
				c.leave(f)
				return gitStatusResult{err: ctx.Err()}
			}
			c.leave(f)
			// An invalidation during the compute makes this answer older than
			// the event; the caller retries under the new generation. A ref-only
			// change has no event (it is caught by the stamp), so a cacheable
			// waiter must also re-check the current stamp against the leader's
			// start stamp: otherwise a push landing before or during the flight
			// would hand it the pre-push ahead/behind.
			if canCache && (!f.stamp.known || c.stampOf(root) != f.stamp) {
				continue
			}
			c.mu.Lock()
			if f.gen == e.gen {
				value := f.value
				c.mu.Unlock()
				return value
			}
			c.mu.Unlock()
			continue
		}
		gen := e.gen
		flightCtx, cancel := context.WithCancel(context.Background())
		f := &gitFlight{gen: gen, stamp: stamp, done: make(chan struct{}), ctx: flightCtx, cancel: cancel, callers: 1}
		e.flight = f
		c.touchLocked(e)
		c.evictLocked(root)
		c.mu.Unlock()
		go func() {
			select {
			case <-ctx.Done():
			case <-f.done:
			}
			c.leave(f)
		}()
		c.compute(root, canCache, stamp, gen, f, compute)
		return f.value
	}
}

// gitStatusCacheable reports whether a cached answer for this root can be
// proven current between watch events. The hub needs both Git metadata and
// full working-tree coverage. Repositories with submodules can change inside
// nested checkouts the hub does not watch.
func (s *Server) gitStatusCacheable(root string) bool {
	if _, err := os.Stat(filepath.Join(root, ".gitmodules")); err == nil {
		return false
	}
	return s.watches.CoversGitStatus(root)
}

// gitStatus reports the selected repeated roots values (omitted means all) in a
// git work tree, in workspace order.
func (s *Server) gitStatus(w http.ResponseWriter, r *http.Request) {
	ws, err := s.workspaceOf(r.URL.Query().Get("ws"))
	if err != nil {
		fail(w, err)
		return
	}
	roots, err := scope(ws, r.URL.Query()["roots"])
	if err != nil {
		fail(w, err)
		return
	}
	out := make([]*repoStatus, len(roots))
	var wg sync.WaitGroup
	sem := make(chan struct{}, gitStatusParallel)
	for i, root := range roots {
		wg.Add(1)
		go func(i int, root string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			if r.Context().Err() != nil {
				return
			}
			res := s.gitCache.get(r.Context(), root, s.gitStatusCacheable(root), func(ctx context.Context) gitStatusResult {
				st, truncated, err := gitx.ReadStatusLimit(ctx, root, gitx.StatusLimit)
				if errors.Is(err, gitx.ErrNotWorkTree) {
					return gitStatusResult{}
				}
				if err != nil {
					return gitStatusResult{err: err}
				}
				// Status paths are resolved; present them under the root as the
				// workspace names it, dropping changes outside a sub-folder root.
				realRoot, err := filepath.EvalSymlinks(root)
				if err != nil {
					return gitStatusResult{err: err}
				}
				files := make([]gitx.FileStatus, 0, len(st.Files))
				conflicts := 0
				for _, f := range st.Files {
					rel, err := filepath.Rel(realRoot, f.Path)
					if err != nil || hasDotDot(rel) {
						continue
					}
					f.Path = filepath.Join(root, rel)
					files = append(files, f)
					if f.Status == "U" {
						conflicts++
					}
				}
				unpushed := st.Ahead
				if st.Upstream == "" && st.Branch != "" {
					// A branch that was never pushed has no ahead count.
					unpushed, _ = gitx.Unpushed(ctx, root)
				}
				// A partial checkout's directory set, for the sidebar's
				// 「部分检出」 line. A checkout without a sparse file answers
				// from one stat; a read failure only leaves the line off.
				sparse, _ := gitx.SparseDirs(ctx, root)
				return gitStatusResult{found: true, status: &repoStatus{Root: root, Branch: st.Branch, Ahead: st.Ahead, Behind: st.Behind, Unpushed: unpushed, Files: files, Truncated: truncated,
					Operation: operationOf(ctx, root), Conflicts: conflicts, Sparse: sparse}}
			})
			if res.err != nil {
				if r.Context().Err() != nil {
					return // the client left
				}
				body := apierr.BodyOf(res.err)
				out[i] = &repoStatus{Root: root, Files: []gitx.FileStatus{}, Error: body.Error, ErrorDetail: body.Detail, Code: body.Code, TimedOut: errors.Is(res.err, context.DeadlineExceeded)}
				return
			}
			if res.found {
				out[i] = res.status
			}
		}(i, root)
	}
	wg.Wait()
	list := []repoStatus{}
	for _, st := range out {
		if st != nil {
			list = append(list, *st)
		}
	}
	writeJSON(w, http.StatusOK, list)
}

// operationOf reads the operation in progress in root's work tree: stat-only
// for a work tree root, one rev-parse for a sub-directory root.
func operationOf(ctx context.Context, root string) *gitx.Operation {
	gitDir, _, ok := gitx.Dirs(root)
	if !ok {
		var err error
		gitDir, err = gitx.GitDirContext(ctx, root)
		if err != nil {
			return nil
		}
	}
	return gitx.ReadOperation(gitDir)
}

// abortTarget resolves one workspace root for the abort endpoints: its work
// tree top, git directory and current operation.
type abortTarget struct {
	top, gitDir string
	op          *gitx.Operation
}

func (s *Server) abortTargetOf(ctx context.Context, wsID, root string) (abortTarget, error) {
	ws, err := s.workspaceOf(wsID)
	if err != nil {
		return abortTarget{}, err
	}
	roots, err := scope(ws, []string{root})
	if err != nil {
		return abortTarget{}, err
	}
	top, err := gitx.TopLevel(ctx, roots[0])
	if err != nil {
		return abortTarget{}, err
	}
	gitDir, err := gitx.GitDirContext(ctx, top)
	if err != nil {
		return abortTarget{}, err
	}
	return abortTarget{top: top, gitDir: gitDir, op: gitx.ReadOperation(gitDir)}, nil
}

func operationChanged(w http.ResponseWriter, op *gitx.Operation) {
	writeJSON(w, http.StatusConflict, map[string]any{"error": "仓库已不在这个操作中", "code": "operation_changed", "operation": op})
}

// gitAbortPlan answers what aborting kind in root discards besides the
// operation's own work (BG35-01): the confirm dialog lists it.
func (s *Server) gitAbortPlan(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	kind := q.Get("kind")
	if !slices.Contains(gitx.OperationKinds, kind) {
		fail(w, invalid("不支持的 git 操作 %q", kind))
		return
	}
	t, err := s.abortTargetOf(r.Context(), q.Get("ws"), q.Get("root"))
	if err != nil {
		fail(w, err)
		return
	}
	if t.op == nil || t.op.Kind != kind {
		operationChanged(w, t.op)
		return
	}
	plan, err := gitx.PlanAbort(r.Context(), t.top, t.gitDir, *t.op)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, plan)
}

// gitAbort runs `git <kind> --abort` in one root of the workspace after the
// user confirmed it (FT30-01). kind and backup are what the confirm showed:
// when the work tree is no longer in that operation nothing runs (409
// operation_changed); when the changes to back up differ from backup nothing
// runs either (409 plan_changed with the new plan). The changes are backed up
// before the abort, which does not run when the backup fails (BG35-01).
func (s *Server) gitAbort(w http.ResponseWriter, r *http.Request) {
	var body struct {
		WS     string    `json:"ws"`
		Root   string    `json:"root"`
		Kind   string    `json:"kind"`
		Backup *[]string `json:"backup"`
	}
	if err := decodeStrict(r, 64<<10, &body); err != nil {
		fail(w, err)
		return
	}
	if !slices.Contains(gitx.OperationKinds, body.Kind) {
		fail(w, invalid("不支持的 git 操作 %q", body.Kind))
		return
	}
	if body.Backup == nil {
		fail(w, invalid("缺少 backup：先读取中止计划（GET /api/git/abort）"))
		return
	}
	t, err := s.abortTargetOf(r.Context(), body.WS, body.Root)
	if err != nil {
		fail(w, err)
		return
	}
	if t.op == nil || t.op.Kind != body.Kind {
		operationChanged(w, t.op)
		return
	}
	plan, err := gitx.PlanAbort(r.Context(), t.top, t.gitDir, *t.op)
	if err != nil {
		fail(w, err)
		return
	}
	if !slices.Equal(slices.Sorted(slices.Values(plan.Backup)), slices.Sorted(slices.Values(*body.Backup))) {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "要备份的改动已变化，请重新确认", "code": "plan_changed", "plan": plan})
		return
	}
	res := map[string]any{}
	if len(plan.Backup) > 0 {
		ref, err := gitx.Backup(r.Context(), t.top, plan.Backup, fmt.Sprintf("Argo：中止 %s 前备份的改动（%d 个文件）", body.Kind, len(plan.Backup)))
		if err != nil {
			writeError(w, http.StatusConflict, fmt.Errorf("备份失败，没有中止：%w", err))
			return
		}
		res["backup"] = map[string]any{"ref": ref, "paths": plan.Backup, "top": t.top}
	}
	_, err = gitx.Run(r.Context(), t.top, nil, body.Kind, "--abort")
	s.gitCache.invalidate(body.Root)
	if err != nil {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "中止失败：" + err.Error(), "backup": res["backup"]})
		return
	}
	res["operation"] = gitx.ReadOperation(t.gitDir)
	writeJSON(w, http.StatusOK, res)
}

// gitAbortRestore writes a backup made by gitAbort back into the work tree,
// unstaged; 409 restore_conflict, writing nothing, when one of its files has
// changed since.
func (s *Server) gitAbortRestore(w http.ResponseWriter, r *http.Request) {
	var body struct {
		WS   string `json:"ws"`
		Root string `json:"root"`
		Ref  string `json:"ref"`
	}
	if err := decodeStrict(r, 4<<10, &body); err != nil {
		fail(w, err)
		return
	}
	t, err := s.abortTargetOf(r.Context(), body.WS, body.Root)
	if err != nil {
		fail(w, err)
		return
	}
	paths, err := gitx.RestoreBackup(r.Context(), t.top, body.Ref)
	s.gitCache.invalidate(body.Root)
	var conflict *gitx.BackupConflictError
	switch {
	case errors.As(err, &conflict):
		writeJSON(w, http.StatusConflict, map[string]any{"error": err.Error(), "code": "restore_conflict", "paths": conflict.Paths})
	case errors.Is(err, gitx.ErrNotBackup):
		fail(w, invalid("%v", err))
	case err != nil:
		fail(w, err)
	default:
		writeJSON(w, http.StatusOK, map[string]any{"restored": paths})
	}
}

func hasDotDot(rel string) bool {
	return rel == ".." || len(rel) > 3 && rel[:3] == "../"
}
