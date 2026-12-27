package server

// File completion for the Agent composer's @ (docs/api.md v1.22 #6):
// GET /api/complete?ws=&cwd=&q=&limit=20 → [{path, dir}], paths relative to
// cwd. cwd must be a directory inside the workspace; listing is
// `git ls-files` (tracked plus untracked, not ignored) under cwd, the main
// checkouts of a repos/<repo>/main workspace root, or a bounded walk outside
// git; a q with "/" lists that directory (listCompletions). A list the cap
// cut ends with {note}. Read-only.

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/gitx"
	"loom/internal/perfmode"
	"loom/internal/sessions"
	"loom/internal/workspace"
)

var completeMaxFiles = 50000 // a var for tests

const (
	completeListTimeout     = 3 * time.Second
	completeCacheTTL        = 30 * time.Second
	ecoCompleteCacheTTL     = 2 * time.Second
	completeCacheEntries    = 64
	ecoCompleteCacheEntries = 8
	completeRepoWorkers     = 4
)

func effectiveCompleteCacheTTL() time.Duration {
	return perfmode.Pick(completeCacheTTL, ecoCompleteCacheTTL)
}

func effectiveCompleteCacheEntries() int {
	return perfmode.Pick(completeCacheEntries, ecoCompleteCacheEntries)
}

type completeCacheKey struct {
	realCWD  string
	shallow  bool
	maxFiles int
}

type watchedPath struct {
	path  string
	stamp fileStamp
}

type completeCacheEntry struct {
	files   []string
	partial bool
	watched []watchedPath
	at      time.Time
}

type completeCall struct {
	done    chan struct{}
	cancel  context.CancelFunc
	waiters int
	files   []string
	partial bool
	err     error
}

// completeListCache caches bounded completion file lists for a short TTL with
// stamp validation and ref-counted singleflight coalescing. Zero-value safe.
// Cached []string slices are strictly read-only.
type completeListCache struct {
	mu       sync.Mutex
	entries  map[completeCacheKey]completeCacheEntry
	inflight map[completeCacheKey]*completeCall
}

// pathStamp captures a path's cheap identity without rejecting directories
// (unlike stampFromInfo) so directory mtime/ctime/mode changes invalidate.
func pathStamp(path string) fileStamp {
	if path == "" {
		return fileStamp{}
	}
	info, err := os.Stat(path)
	if err != nil {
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

func appendGitWatchStamps(dst []watchedPath, root string) []watchedPath {
	dst = append(dst,
		watchedPath{path: filepath.Join(root, ".gitignore"), stamp: pathStamp(filepath.Join(root, ".gitignore"))},
		watchedPath{path: filepath.Join(root, ".git"), stamp: pathStamp(filepath.Join(root, ".git"))},
	)
	if gitDir, _, ok := gitx.Dirs(root); ok {
		for _, p := range []string{
			filepath.Join(gitDir, "index"),
			filepath.Join(gitDir, "HEAD"),
			filepath.Join(gitDir, "info", "sparse-checkout"),
		} {
			dst = append(dst, watchedPath{path: p, stamp: pathStamp(p)})
		}
	}
	return dst
}

func captureCompleteStamps(realCWD string, shallow bool) []watchedPath {
	watched := make([]watchedPath, 0, 8)
	watched = append(watched, watchedPath{path: realCWD, stamp: pathStamp(realCWD)})
	if wt := gitx.WorkTreeOf(realCWD); wt != "" {
		if wt != realCWD {
			ig := filepath.Join(realCWD, ".gitignore")
			watched = append(watched,
				watchedPath{path: ig, stamp: pathStamp(ig)},
				watchedPath{path: wt, stamp: pathStamp(wt)},
			)
		}
		watched = appendGitWatchStamps(watched, wt)
		return watched
	}
	if shallow {
		return watched
	}
	reposDir := filepath.Join(realCWD, "repos")
	watched = append(watched, watchedPath{path: reposDir, stamp: pathStamp(reposDir)})
	repos, _ := filepath.Glob(filepath.Join(realCWD, "repos", "*", "main"))
	for _, repo := range repos {
		watched = append(watched, watchedPath{path: repo, stamp: pathStamp(repo)})
		watched = appendGitWatchStamps(watched, repo)
	}
	return watched
}

func stampsMatch(watched []watchedPath) bool {
	for _, w := range watched {
		if pathStamp(w.path) != w.stamp {
			return false
		}
	}
	return true
}

func (c *completeListCache) list(ctx context.Context, cwd string, shallow bool) ([]string, bool, error) {
	return c.listWith(ctx, cwd, shallow, listCompletionsWithMax)
}

func (c *completeListCache) listWith(ctx context.Context, cwd string, shallow bool, fn func(context.Context, string, bool, int) ([]string, bool, error)) ([]string, bool, error) {
	maxFiles := completeMaxFiles
	if os.Getenv("GIT_DIR") != "" {
		return fn(ctx, cwd, shallow, maxFiles)
	}
	realCWD := gitx.RealPath(cwd)
	key := completeCacheKey{realCWD: realCWD, shallow: shallow, maxFiles: maxFiles}

	c.mu.Lock()
	entry, ok := c.entries[key]
	if ok && time.Since(entry.at) >= effectiveCompleteCacheTTL() {
		ok = false
	}
	c.mu.Unlock()
	if ok && stampsMatch(entry.watched) {
		return entry.files, entry.partial, nil
	}

	c.mu.Lock()
	call := c.inflight[key]
	if call != nil {
		call.waiters++
		c.mu.Unlock()
	} else {
		if c.inflight == nil {
			c.inflight = make(map[completeCacheKey]*completeCall)
		}
		workCtx, cancel := context.WithTimeout(context.Background(), completeListTimeout)
		call = &completeCall{done: make(chan struct{}), cancel: cancel, waiters: 1}
		c.inflight[key] = call
		c.mu.Unlock()

		go func() {
			defer cancel()
			watched := captureCompleteStamps(realCWD, shallow)
			files, partial, err := fn(workCtx, realCWD, shallow, maxFiles)
			call.files, call.partial, call.err = files, partial, err
			c.mu.Lock()
			if err == nil && workCtx.Err() == nil {
				if c.entries == nil {
					c.entries = make(map[completeCacheKey]completeCacheEntry)
				}
				if _, exists := c.entries[key]; !exists && len(c.entries) >= effectiveCompleteCacheEntries() {
					var oldestKey completeCacheKey
					var oldestAt time.Time
					first := true
					for k, e := range c.entries {
						if first || e.at.Before(oldestAt) {
							oldestKey, oldestAt, first = k, e.at, false
						}
					}
					delete(c.entries, oldestKey)
				}
				c.entries[key] = completeCacheEntry{
					files:   files,
					partial: partial,
					watched: watched,
					at:      time.Now(),
				}
			}
			if c.inflight[key] == call {
				delete(c.inflight, key)
			}
			close(call.done)
			c.mu.Unlock()
		}()
	}

	select {
	case <-call.done:
		return call.files, call.partial, call.err
	case <-ctx.Done():
		c.mu.Lock()
		call.waiters--
		if call.waiters == 0 {
			if c.inflight[key] == call {
				delete(c.inflight, key)
			}
			call.cancel()
		}
		c.mu.Unlock()
		return nil, false, ctx.Err()
	}
}

type completion struct {
	Path string `json:"path"`
	Dir  bool   `json:"dir"`
	// Note is a last entry without a path that says the list is cut.
	Note string `json:"note,omitempty"`
}

func (s *Server) complete(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	cwd, err := s.terminalCWD(q.Get("ws"), q.Get("cwd"))
	if err != nil {
		fail(w, err)
		return
	}
	limit := 20
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			fail(w, invalid("limit 不合法"))
			return
		}
		limit = min(n, 200)
	}
	ctx, cancel := context.WithTimeout(r.Context(), completeListTimeout)
	defer cancel()
	// FT121-01: a typed directory is listed on its own (its git files, or
	// one level outside git), not looked for in the whole list.
	query, prefix := strings.TrimPrefix(q.Get("q"), "@"), ""
	if strings.HasPrefix(query, "/") || strings.HasPrefix(query, "~/") {
		writeJSON(w, http.StatusOK, completeAbsolute(query, limit))
		return
	}
	if i := strings.LastIndex(query, "/"); i >= 0 {
		if dir, err := s.terminalCWD(q.Get("ws"), filepath.Join(cwd, query[:i])); err == nil && dir != cwd {
			cwd, prefix, query = dir, query[:i+1], query[i+1:]
		}
	}
	files, partial, err := s.completeCache.list(ctx, cwd, prefix != "")
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, fmt.Errorf("列文件失败：%w", err))
		return
	}
	res := rankCompletions(files, query, limit)
	for i := range res {
		res[i].Path = prefix + res[i].Path
	}
	if partial {
		res = append(res, completion{Note: completePartial})
	}
	writeJSON(w, http.StatusOK, res)
}

// completeAbsolute lists the one directory an absolute or "~/" query names
// (FT121-02: a report under /tmp, a memory file under ~/.claude): names
// only, not recursive, as absolute paths; dot files only when the typed
// name starts with a dot. A directory that cannot be read is a note saying
// why. It reads what the loomd user can read, as the Agents' own shells do.
func completeAbsolute(query string, limit int) []completion {
	i := strings.LastIndex(query, "/")
	dir, name := query[:i+1], query[i+1:]
	abs := dir
	if strings.HasPrefix(dir, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return []completion{{Note: "找不到主目录：" + err.Error()}}
		}
		abs = filepath.Join(home, dir[2:]) + "/"
		if dir == "~/" {
			abs = home + "/"
		}
	}
	entries, err := os.ReadDir(abs)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return []completion{{Note: "目录不存在：" + abs}}
	case errors.Is(err, fs.ErrPermission):
		return []completion{{Note: "没有权限读取：" + abs}}
	case err != nil:
		return []completion{{Note: "读不了 " + abs + "：" + err.Error()}}
	}
	var files []string
	partial := false
	for _, e := range entries {
		n := e.Name()
		if strings.HasPrefix(n, ".") && !strings.HasPrefix(name, ".") {
			continue
		}
		if len(files) >= completeMaxFiles {
			partial = true
			break
		}
		if e.IsDir() || e.Type()&fs.ModeSymlink != 0 && isDir(filepath.Join(abs, n)) {
			n += "/"
		}
		files = append(files, n)
	}
	res := rankCompletions(files, name, limit)
	for i := range res {
		res[i].Path = abs + res[i].Path
	}
	if partial {
		res = append(res, completion{Note: completePartial})
	}
	return res
}

// completePartial ends a list cut at completeMaxFiles: never cut silently.
const completePartial = "只列出了部分文件，输入更完整的路径"

// listCompletions lists files (and their directories) under cwd, relative:
// `git ls-files` inside a work tree; outside one, a workspace root with the
// repos/<repo>/main layout lists its own files and each main checkout's git
// files, the cap split evenly (FT121-01: worktrees are not listed, they
// repeat the main checkout); anything else is a bounded walk, or one level
// with shallow. partial says the cap cut the list. A failing git or a walk
// cut short by the deadline is an error, not "no files".
func listCompletions(ctx context.Context, cwd string, shallow bool) (files []string, partial bool, err error) {
	return listCompletionsWithMax(ctx, cwd, shallow, completeMaxFiles)
}

func listCompletionsWithMax(ctx context.Context, cwd string, shallow bool, maxFiles int) (files []string, partial bool, err error) {
	files, partial, inGit, err := gitFiles(ctx, cwd, maxFiles)
	switch {
	case err != nil:
		return nil, false, err
	case inGit:
	case shallow:
		return levelFiles(cwd, maxFiles) // directories marked already
	default:
		repos, _ := filepath.Glob(filepath.Join(cwd, "repos", "*", "main"))
		share := maxFiles / (len(repos) + 1)
		var skip string
		if len(repos) > 0 {
			skip = "repos"
		}
		if len(repos) == 0 {
			files, partial, err = walkFiles(ctx, cwd, share, skip)
		} else {
			type repoResult struct {
				rel     string
				files   []string
				partial bool
				inGit   bool
				err     error
			}
			results := make([]repoResult, len(repos))
			workers := min(len(repos), completeRepoWorkers)
			repoCtx, cancelRepos := context.WithCancel(ctx)
			defer cancelRepos()
			var nextIdx atomic.Int64
			var wg sync.WaitGroup
			wg.Add(workers)
			for range workers {
				go func() {
					defer wg.Done()
					for {
						i := int(nextIdx.Add(1) - 1)
						if i >= len(repos) {
							return
						}
						repo := repos[i]
						got, cut, repoInGit, gerr := gitFiles(repoCtx, repo, share)
						rel, _ := filepath.Rel(cwd, repo)
						results[i] = repoResult{
							rel:     filepath.ToSlash(rel),
							files:   got,
							partial: cut,
							inGit:   repoInGit,
							err:     gerr,
						}
					}
				}()
			}
			files, partial, err = walkFiles(ctx, cwd, share, skip)
			if err != nil {
				cancelRepos()
			}
			wg.Wait()
			if err == nil {
				extra := 0
				for _, r := range results {
					if r.err == nil && r.inGit {
						extra += len(r.files)
					}
				}
				files = slices.Grow(files, extra)
				for _, r := range results {
					if r.err != nil || !r.inGit {
						// One broken checkout leaves the others listed, and says so.
						partial = true
						continue
					}
					prefix := r.rel + "/"
					for _, f := range r.files {
						files = append(files, prefix+filepath.ToSlash(f))
					}
					partial = partial || r.partial
				}
			}
		}
	}
	if err != nil {
		return nil, false, err
	}
	dirs := make(map[string]struct{})
	for _, f := range files {
		for d := f; ; {
			i := strings.LastIndexByte(d, '/')
			if i <= 0 {
				break
			}
			d = d[:i]
			if _, ok := dirs[d]; ok {
				break
			}
			dirs[d] = struct{}{}
		}
	}
	files = slices.Grow(files, len(dirs))
	for d := range dirs {
		files = append(files, d+"/")
	}
	return files, partial, nil
}

// maybeInGitWorkTree avoids fork+exec of `git` for directories outside any git
// work tree. Stray empty .git directories (e.g. /tmp/.git) are skipped using
// gitx.Dirs + gitx.IsGitDir; non-dir .git files, EACCES, and GIT_DIR return
// true so git itself handles worktree files, corrupt .git files, and overrides.
func maybeInGitWorkTree(dir string) bool {
	if os.Getenv("GIT_DIR") != "" {
		return true
	}
	realDir := gitx.RealPath(dir)
	for d := realDir; ; {
		dotGit := filepath.Join(d, ".git")
		info, err := os.Stat(dotGit)
		if err == nil {
			if !info.IsDir() {
				return true
			}
			if gitDir, common, ok := gitx.Dirs(d); ok && gitx.IsGitDir(gitDir, common) {
				return true
			}
			if _, headErr := os.Stat(filepath.Join(dotGit, "HEAD")); errors.Is(headErr, fs.ErrPermission) || errors.Is(headErr, syscall.EACCES) {
				return true
			}
		} else if errors.Is(err, fs.ErrPermission) || errors.Is(err, syscall.EACCES) {
			return true
		}
		parent := filepath.Dir(d)
		if parent == d {
			return false
		}
		d = parent
	}
}

func readNulRecord(r *bufio.Reader, scratch *[]byte) ([]byte, error) {
	line, err := r.ReadSlice(0)
	if err == nil {
		return line[:len(line)-1], nil
	}
	if !errors.Is(err, bufio.ErrBufferFull) {
		if len(line) > 0 && errors.Is(err, io.EOF) {
			return line, nil
		}
		return nil, err
	}
	*scratch = append((*scratch)[:0], line...)
	for errors.Is(err, bufio.ErrBufferFull) {
		line, err = r.ReadSlice(0)
		*scratch = append(*scratch, line...)
	}
	if err == nil {
		return (*scratch)[:len(*scratch)-1], nil
	}
	if errors.Is(err, io.EOF) {
		return *scratch, nil
	}
	return nil, err
}

// gitFiles is `git ls-files` (tracked plus untracked, not ignored) under
// dir, at most max; inGit is false outside a work tree. Entries outside a
// partial (sparse) checkout's directory set are skipped: they are in the
// index but not on disk, so they cannot be attached to a prompt.
func gitFiles(ctx context.Context, dir string, max int) (files []string, partial, inGit bool, err error) {
	if !maybeInGitWorkTree(dir) {
		return nil, false, false, nil
	}
	cmdCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(cmdCtx, "git", "-c", "core.quotepath=off", "ls-files", "-t", "-z", "--cached", "--others", "--exclude-standard")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "LC_ALL=C") // the "not a git repository" check reads stderr
	cmd.WaitDelay = 500 * time.Millisecond
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, false, false, err
	}
	if err := cmd.Start(); err != nil {
		return nil, false, false, err
	}
	br := bufio.NewReaderSize(stdout, 32*1024)
	if max > 0 {
		files = make([]string, 0, min(max, 256))
	}
	var scratch []byte
	var readErr error
	for {
		f, rerr := readNulRecord(br, &scratch)
		if rerr != nil {
			if !errors.Is(rerr, io.EOF) {
				readErr = rerr
			}
			break
		}
		if len(f) == 0 {
			continue
		}
		// -t prefixes every record with its tag and a space: H/S/M/… for
		// cached entries, "?" for untracked.
		if len(f) > 2 && f[1] == ' ' {
			if f[0] == 'S' {
				continue // skip-worktree: in the repository, not on disk
			}
			f = f[2:]
		}
		if len(files) >= max {
			partial = true
			cancel()
			break
		}
		files = append(files, string(f))
	}
	if partial {
		_ = stdout.Close()
	}
	waitErr := cmd.Wait()
	if ctx.Err() != nil {
		return nil, false, false, ctx.Err()
	}
	if partial {
		return files, true, true, nil
	}
	if readErr != nil {
		return nil, false, false, fmt.Errorf("git ls-files: %w", readErr)
	}
	switch {
	case waitErr == nil:
		return files, false, true, nil
	case strings.Contains(stderr.String(), "not a git repository"):
		return nil, false, false, nil
	default:
		return nil, false, false, fmt.Errorf("git ls-files: %v %s", waitErr, strings.TrimSpace(stderr.String()))
	}
}

// walkFiles walks dir for at most max files, hidden directories,
// node_modules and the top-level directory skip left out.
func walkFiles(ctx context.Context, dir string, max int, skip string) (files []string, partial bool, err error) {
	err = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			if p == dir {
				return err
			}
			return nil // an unreadable entry below dir: skip it
		}
		name := d.Name()
		if p != dir && d.IsDir() && (strings.HasPrefix(name, ".") || name == "node_modules" || (skip != "" && p == filepath.Join(dir, skip))) {
			return filepath.SkipDir
		}
		if !d.IsDir() {
			if len(files) >= max {
				partial = true
				return fs.SkipAll
			}
			if rel, err := filepath.Rel(dir, p); err == nil {
				files = append(files, rel)
			}
		}
		return nil
	})
	return files, partial, err
}

// levelFiles lists dir's own entries (directories with a trailing "/"),
// hidden ones included: the user typed the directory.
func levelFiles(dir string, max int) ([]string, bool, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, false, err
	}
	var files []string
	for _, e := range entries {
		if len(files) >= max {
			return files, true, nil
		}
		name := e.Name()
		if e.IsDir() {
			name += "/"
		}
		files = append(files, name)
	}
	return files, false, nil
}

type scoredCompletion struct {
	path  string
	score int
}

// betterCompletion reports whether a ranks strictly ahead of b:
// score DESC, len(path) ASC, path ASC.
func betterCompletion(a, b scoredCompletion) bool {
	if a.score != b.score {
		return a.score > b.score
	}
	if len(a.path) != len(b.path) {
		return len(a.path) < len(b.path)
	}
	return a.path < b.path
}

func compareScoredCompletion(a, b scoredCompletion) int {
	if a.score != b.score {
		if a.score > b.score {
			return -1
		}
		return 1
	}
	if len(a.path) != len(b.path) {
		if len(a.path) < len(b.path) {
			return -1
		}
		return 1
	}
	return strings.Compare(a.path, b.path)
}

func completionHeapPush(h []scoredCompletion, limit int, cand scoredCompletion) []scoredCompletion {
	if len(h) < limit {
		h = append(h, cand)
		// Sift up: worst element stays at root (h[0]).
		for i := len(h) - 1; i > 0; {
			p := (i - 1) / 2
			if !betterCompletion(h[p], h[i]) {
				break
			}
			h[p], h[i] = h[i], h[p]
			i = p
		}
		return h
	}
	if !betterCompletion(cand, h[0]) {
		return h
	}
	h[0] = cand
	// Sift down: move better elements down so worst remains at root.
	for i := 0; ; {
		left := 2*i + 1
		if left >= len(h) {
			break
		}
		worst := left
		if right := left + 1; right < len(h) && betterCompletion(h[worst], h[right]) {
			worst = right
		}
		if !betterCompletion(h[i], h[worst]) {
			break
		}
		h[i], h[worst] = h[worst], h[i]
		i = worst
	}
	return h
}

// completionBase matches Unix filepath.Base(strings.TrimSuffix(f, "/"))
// without allocating.
func completionBase(f string) string {
	s := strings.TrimSuffix(f, "/")
	if s == "" {
		return "."
	}
	for len(s) > 0 && s[len(s)-1] == '/' {
		s = s[:len(s)-1]
	}
	if s == "" {
		return "/"
	}
	if i := strings.LastIndexByte(s, '/'); i >= 0 {
		return s[i+1:]
	}
	return s
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

func lowerASCIIByte(b byte) byte {
	if b >= 'A' && b <= 'Z' {
		return b + ('a' - 'A')
	}
	return b
}

func hasPrefixFoldASCII(s, q string) bool {
	if len(s) < len(q) {
		return false
	}
	for i := 0; i < len(q); i++ {
		if lowerASCIIByte(s[i]) != q[i] {
			return false
		}
	}
	return true
}

func containsFoldASCII(s, q string) bool {
	if len(q) == 0 {
		return true
	}
	if len(s) < len(q) {
		return false
	}
	first := q[0]
	last := len(s) - len(q)
	for i := 0; i <= last; i++ {
		if lowerASCIIByte(s[i]) != first {
			continue
		}
		match := true
		for j := 1; j < len(q); j++ {
			if lowerASCIIByte(s[i+j]) != q[j] {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}

func subsequenceFoldASCII(s, q string) bool {
	qi := 0
	for i := 0; i < len(s) && qi < len(q); i++ {
		if lowerASCIIByte(s[i]) == q[qi] {
			qi++
		}
	}
	return qi == len(q)
}

// rankCompletions keeps the entries matching q (case-insensitive, all
// characters in order) and sorts them: base name prefix, then base name
// substring, then path substring, then the rest; shorter paths first.
func rankCompletions(files []string, q string, limit int) []completion {
	if limit <= 0 || len(files) == 0 {
		return []completion{}
	}
	q = strings.TrimPrefix(q, "@")
	capK := min(limit, len(files))
	h := make([]scoredCompletion, 0, capK)

	if q == "" {
		for _, f := range files {
			if len(h) == limit {
				root := h[0]
				if len(f) > len(root.path) || (len(f) == len(root.path) && f >= root.path) {
					continue
				}
			}
			h = completionHeapPush(h, limit, scoredCompletion{path: f, score: 1})
		}
	} else {
		q = strings.ToLower(q)
		qASCII := isASCII(q)
		for _, f := range files {
			needScore := 1
			if len(h) == limit {
				root := h[0]
				if len(f) < len(root.path) || (len(f) == len(root.path) && f < root.path) {
					needScore = root.score
				} else {
					needScore = root.score + 1
				}
				if needScore > 4 {
					continue
				}
			}
			base := completionBase(f)
			score := 0
			if qASCII && isASCII(base) {
				switch {
				case hasPrefixFoldASCII(base, q):
					score = 4
				case needScore <= 3 && containsFoldASCII(base, q):
					score = 3
				}
			} else {
				lowerBase := strings.ToLower(base)
				switch {
				case strings.HasPrefix(lowerBase, q):
					score = 4
				case needScore <= 3 && strings.Contains(lowerBase, q):
					score = 3
				}
			}
			if score == 0 && needScore <= 2 {
				if qASCII && isASCII(f) {
					switch {
					case containsFoldASCII(f, q):
						score = 2
					case needScore <= 1 && subsequenceFoldASCII(f, q):
						score = 1
					}
				} else {
					lower := strings.ToLower(f)
					switch {
					case strings.Contains(lower, q):
						score = 2
					case needScore <= 1 && subsequence(lower, q):
						score = 1
					}
				}
			}
			if score >= needScore {
				h = completionHeapPush(h, limit, scoredCompletion{path: f, score: score})
			}
		}
	}

	slices.SortFunc(h, compareScoredCompletion)
	res := make([]completion, len(h))
	for i, x := range h {
		res[i] = completion{Path: strings.TrimSuffix(x.path, "/"), Dir: strings.HasSuffix(x.path, "/")}
	}
	return res
}

func subsequence(s, q string) bool {
	for _, r := range q {
		i := strings.IndexRune(s, r)
		if i < 0 {
			return false
		}
		s = s[i+utf8.RuneLen(r):]
	}
	return true
}

// slashCommands is GET /api/slash-commands: the built-in commands of each
// CLI the composer completes after "/" (FT118-01), loomd's own table.
func (s *Server) slashCommands(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string][]providers.SlashCommand{
		"claude": providers.SlashCommands("claude"),
		"codex":  providers.SlashCommands("codex"),
	})
}

// FT177-01: the composer's @ also offers the workspace's recent Agent
// sessions, from the history library's rows (sessionViews: its titles,
// scope and FT90 worker marks). Picking one inserts a read-only reference
// block naming the session and its record; the Agent reads the record
// itself when it needs to, nothing of the conversation is pasted.
const (
	completeSessions = 20 // per group: the user's own, and workers
	sessionRefFiles  = 20
)

type sessionCompletion struct {
	Source  string    `json:"source"`
	Engine  string    `json:"engine"`
	ID      string    `json:"id"`
	Title   string    `json:"title"`
	CLI     string    `json:"cli"`
	Updated time.Time `json:"updated"`
	// Worker: a session an Argo background task ran (FT90-01) or one no
	// person typed into; the page folds them.
	Worker bool `json:"worker,omitempty"`
}

// completeSessionList is GET /api/complete/sessions?ws=&q=&run=: the newest
// completeSessions sessions of each group in the workspace, newest first,
// without the asking run's own session.
func (s *Server) completeSessionList(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	ws, err := s.workspaceOf(q.Get("ws"))
	if err != nil {
		fail(w, err)
		return
	}
	own := ""
	if run := q.Get("run"); run != "" {
		if m, err := store.Manifest(run); err == nil {
			own = sessionHomeKey(m.Profile.Engine, providers.BindExplicit(m).SessionID, providers.RunSessionHome(m))
		}
	}
	rows, _, err := s.sessionViewRows(r.Context(), ws, []workspace.Workspace{ws}, false, q.Get("q"), false)
	if err != nil {
		fail(w, err)
		return
	}
	out := []sessionCompletion{}
	var homes canonicalHomes
	mine, workers := 0, 0
	for v := range rows { // newest first
		if own != "" && homes.key(v.Engine, v.ID, v.Home) == own {
			continue
		}
		c := sessionCompletion{Source: v.Source, Engine: v.Engine, ID: v.ID, Title: v.Title, CLI: sessionCLI(v), Updated: v.Updated, Worker: v.Worker != "" || v.Kind == sessions.KindHeadless}
		n := &mine
		if c.Worker {
			n = &workers
		}
		if *n < completeSessions {
			*n++
			out = append(out, c)
			if mine >= completeSessions && workers >= completeSessions {
				break
			}
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// sessionCLI names a row's CLI: its profile, else the engine.
func sessionCLI(v sessionView) string {
	if v.Profile != "" {
		return v.Profile
	}
	return agentLabel(v.Engine)
}

// completeSessionRef is GET /api/complete/session-ref?ws=&engine=&id=&source=:
// {title, text}, the reference block of one session of the workspace.
func (s *Server) completeSessionRef(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	ws, err := s.workspaceOf(q.Get("ws"))
	if err != nil {
		fail(w, err)
		return
	}
	engine, id := q.Get("engine"), q.Get("id")
	if engine != "claude" && engine != "codex" {
		fail(w, invalid("engine 只能是 claude 或 codex"))
		return
	}
	rows, indexed, err := s.sessionViewRows(r.Context(), ws, []workspace.Workspace{ws}, false, "", false)
	if err != nil {
		fail(w, err)
		return
	}
	var matched []sessionView
	var candidates []sessions.Session
	for v := range rows {
		if v.Engine == engine && v.ID == id {
			matched = append(matched, v)
			candidates = append(candidates, v.Session)
		}
	}
	source := q.Get("source")
	sess, ok, err := sessions.Select(candidates, engine, id, sessions.Selection{Source: source})
	if err != nil {
		// Preserve 404 for an exact source outside the workspace and 409
		// for a stale source when the workspace still contains this ID.
		if errors.Is(err, sessions.ErrSourceChanged) && slices.ContainsFunc(indexed, func(v sessions.Session) bool {
			return v.Engine == engine && v.ID == id && sessions.SessionSource(v) == source
		}) {
			writeError(w, http.StatusNotFound, errors.New("当前工作区没有这个会话"))
			return
		}
		fail(w, err)
		return
	}
	if !ok {
		writeError(w, http.StatusNotFound, errors.New("没有这个会话"))
		return
	}
	if !s.sessions.HasHome(sess) {
		fail(w, sessions.ErrSourceChanged)
		return
	}
	selected := sessions.SessionSource(sess)
	i := slices.IndexFunc(matched, func(v sessionView) bool { return v.Source == selected })
	v := matched[i]
	changes, err := providers.SessionChanges(engine, id, sess.Transcript)
	var files []string
	for _, c := range changes {
		files = append(files, c.Path)
	}
	writeJSON(w, http.StatusOK, map[string]string{"title": v.Title, "text": sessionReference(v.Title, sessionCLI(v), v.Updated, sess.Transcript, files, err)})
}

// sessionReference is the block a picked session puts in the message: one
// line naming it and its record, then up to sessionRefFiles changed files
// (latest first). readErr says the record could not be read for them.
func sessionReference(title, cli string, updated time.Time, record string, files []string, readErr error) string {
	var b strings.Builder
	fmt.Fprintf(&b, "参考会话：%s（%s · %s）· 记录 %s · 只读，以工作区现状为准", model.OneLine(title), model.OneLine(cli), updated.Local().Format("2006-01-02 15:04"), model.OneLine(record))
	switch {
	case readErr != nil:
		b.WriteString("\n改过的文件：记录读不出（" + model.OneLine(readErr.Error()) + "）")
	case len(files) == 0:
		b.WriteString("\n改过的文件：无")
	default:
		b.WriteString("\n改过的文件：")
		for i, f := range files {
			if i == sessionRefFiles {
				fmt.Fprintf(&b, "\n- …另有 %d 个", len(files)-sessionRefFiles)
				break
			}
			b.WriteString("\n- " + model.OneLine(f))
		}
	}
	return b.String()
}
