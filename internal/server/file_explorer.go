package server

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

	"loom/internal/gitx"
	"loom/internal/index"
	"loom/internal/perfmode"
	"loom/internal/workspace"
)

type explorerEntry struct {
	Name      string `json:"name"`
	Path      string `json:"path"`
	Dir       bool   `json:"dir,omitempty"`
	Size      int64  `json:"size,omitempty"`
	Line      int    `json:"line,omitempty"`
	Column    int    `json:"column,omitempty"`    // 1-based UTF-16 column in the source line
	MatchFrom int    `json:"matchFrom,omitempty"` // 0-based UTF-16 offset in the bounded snippet
	Text      string `json:"text,omitempty"`
}

type explorerResult struct {
	Items     []explorerEntry `json:"items"`
	Truncated bool            `json:"truncated"`
}

// The explorer reads only the requested workspace, including hidden project
// files. Opening an entry still goes through the shared download authorization.
func (s *Server) fileTree(w http.ResponseWriter, r *http.Request) {
	ws, err := s.sessionWorkspaceReadOnly(r.URL.Query().Get("ws"))
	if err != nil {
		fail(w, err)
		return
	}
	res, err := explorerPath(ws, r.URL.Query().Get("path"))
	if err != nil {
		fail(w, err)
		return
	}
	f, err := openCanonicalPath(res.Real)
	if err != nil {
		fail(w, err)
		return
	}
	defer f.Close()
	entries, err := f.ReadDir(2001)
	if err != nil && !errors.Is(err, io.EOF) {
		fail(w, err)
		return
	}
	count := min(len(entries), 2000)
	out := explorerResult{Items: make([]explorerEntry, 0, count), Truncated: len(entries) > count}
	for _, e := range entries[:count] {
		p := filepath.Join(res.Path, e.Name())
		info, err := e.Info()
		if err != nil {
			continue
		}
		if info.Mode()&os.ModeSymlink != 0 {
			if _, err := ws.Resolve(p); err != nil {
				continue
			}
			info, err = os.Stat(p)
			if err != nil {
				continue
			}
		}
		if !info.IsDir() && !info.Mode().IsRegular() {
			continue
		}
		out.Items = append(out.Items, explorerEntry{Name: e.Name(), Path: p, Dir: info.IsDir(), Size: info.Size()})
	}
	sort.Slice(out.Items, func(i, j int) bool {
		a, b := out.Items[i], out.Items[j]
		if a.Dir != b.Dir {
			return a.Dir
		}
		return lessFoldStrings(a.Name, b.Name)
	})
	writeJSON(w, http.StatusOK, out)
}

func lessFoldStrings(a, b string) bool {
	n := min(len(a), len(b))
	for i := 0; i < n; i++ {
		ca, cb := a[i], b[i]
		if ca >= utf8.RuneSelf || cb >= utf8.RuneSelf {
			return lessFoldRunes(a[i:], b[i:])
		}
		if ca >= 'A' && ca <= 'Z' {
			ca |= 0x20
		}
		if cb >= 'A' && cb <= 'Z' {
			cb |= 0x20
		}
		if ca != cb {
			return ca < cb
		}
	}
	return len(a) < len(b)
}

// Compare lowercase runes without allocating two suffixes per comparison.
// Equal lowercase runes can have different original widths (e.g. K and K).
func lessFoldRunes(a, b string) bool {
	for len(a) > 0 && len(b) > 0 {
		ra, na := utf8.DecodeRuneInString(a)
		rb, nb := utf8.DecodeRuneInString(b)
		if x, y := unicode.ToLower(ra), unicode.ToLower(rb); x != y {
			return x < y
		}
		a, b = a[na:], b[nb:]
	}
	return len(a) < len(b)
}

// Bounded literal search works without a code index. It never
// follows directory symlinks and opens text through download's no-follow path.
// References return one location per whole, case-sensitive identifier,
// including declarations and comments. They do not resolve declarations.
// mode=quick returns paths for the page to rank, using each checkout's Git
// listing when available. It needs no query and reads no file contents.
func (s *Server) fileSearch(w http.ResponseWriter, r *http.Request) {
	// A malformed path must not silently default to the first root.
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		fail(w, invalid("查询参数无效"))
		return
	}
	query := strings.TrimSpace(q.Get("q"))
	mode := q.Get("mode")
	if mode != "name" && mode != "content" && mode != "references" && mode != "quick" {
		fail(w, invalid("mode 必须是 name、content、references 或 quick"))
		return
	}
	if mode != "quick" && (query == "" || utf8.RuneCountInString(query) > 256) {
		fail(w, invalid("搜索词需要 1–256 个字符"))
		return
	}
	if mode == "content" && utf8.RuneCountInString(query) < 2 {
		fail(w, invalid("内容搜索至少需要 2 个字符"))
		return
	}
	if mode == "references" {
		first, size := utf8.DecodeRuneInString(query)
		if !index.IsIdentifierStart(first) || strings.TrimLeftFunc(query[size:], index.IsIdentifierPart) != "" {
			fail(w, invalid("引用搜索需要一个完整标识符"))
			return
		}
	}
	ws, err := s.sessionWorkspaceReadOnly(q.Get("ws"))
	if err != nil {
		fail(w, err)
		return
	}
	root, err := explorerPath(ws, q.Get("path"))
	if err != nil {
		fail(w, err)
		return
	}
	st, err := os.Stat(root.Real)
	if err != nil {
		fail(w, err)
		return
	}
	if !st.IsDir() {
		fail(w, invalid("搜索范围必须是文件夹"))
		return
	}
	timeout := 4 * time.Second
	if mode == "quick" {
		timeout = 8 * time.Second
	}
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()
	if mode == "quick" {
		list, err := s.quickFileList(ctx, ws, root, st, q.Get("refresh") == "1")
		if r.Context().Err() != nil {
			return
		}
		if err != nil {
			fail(w, err)
			return
		}
		writeConditionalJSONBytes(w, r, list.body, list.etag)
		return
	}
	out, err := searchWorkspaceFiles(ctx, ws, root, query, mode)
	if r.Context().Err() != nil {
		return
	}
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// Relative explorer paths are rooted in the workspace's first root, independent
// of the daemon's cwd. Resolve still checks symlinks and workspace boundaries.
func explorerPath(ws workspace.Workspace, path string) (workspace.Resolved, error) {
	if !filepath.IsAbs(path) {
		if len(ws.Roots) == 0 {
			return workspace.Resolved{}, invalid("工作区没有根目录")
		}
		// Join would collapse a symlink followed by ".." before Resolve.
		path = ws.Roots[0].Path + string(filepath.Separator) + path
	}
	return ws.Resolve(path)
}

const (
	searchMaxBytes    = 64 << 20
	searchMaxFileSize = 2 << 20
	searchMaxEntries  = 50000
	searchMaxHits     = 200
	searchMaxFileHits = 5
	searchDirBatch    = 256
	searchBeforeRunes = 120
	searchWindowRunes = 300

	// Quick Open lists at most this many files. The page ranks them locally,
	// so the walk only has to be fast and bounded; a bigger tree is reported
	// truncated and the user narrows the query.
	quickMaxFiles   = 20000
	quickMaxVisited = 100000
	// A listed root is reused for this long: repeated ⌘P and every keystroke
	// cost no walk. refresh=1 bypasses it.
	quickCacheTTL      = 5 * time.Minute
	ecoQuickCacheTTL   = 30 * time.Second
	quickCacheRoots    = 64
	ecoQuickCacheRoots = 8
)

func effectiveQuickCacheTTL() time.Duration {
	return perfmode.Pick(quickCacheTTL, ecoQuickCacheTTL)
}

func effectiveQuickCacheRoots() int {
	return perfmode.Pick(quickCacheRoots, ecoQuickCacheRoots)
}

// quickListCache keeps the last bounded file list per workspace root. A miss
// walks the tree; a hit is served as-is, so a file created by an Agent shows
// up at the next refresh or after the TTL, not on every keystroke.
type quickListCache struct {
	mu      sync.Mutex
	entries map[string]quickListEntry
}

type quickListEntry struct {
	root    os.FileInfo
	body    []byte // retain only the encoded list, not the entry graph
	etag    string
	started time.Time
	at      time.Time // TTL starts when the list is ready
}

func (s *Server) quickFileList(ctx context.Context, ws workspace.Workspace, root workspace.Resolved, info os.FileInfo, refresh bool) (quickListEntry, error) {
	key := ws.ID + "\x00" + root.Path + "\x00" + root.Real
	if !refresh {
		s.quickFiles.mu.Lock()
		// A different checkout can replace a directory at the same resolved path.
		if e, ok := s.quickFiles.entries[key]; ok && os.SameFile(e.root, info) && time.Since(e.at) < effectiveQuickCacheTTL() {
			s.quickFiles.mu.Unlock()
			return e, nil
		}
		s.quickFiles.mu.Unlock()
	}
	started := time.Now()
	out, err := searchWorkspaceFilesMode(ctx, ws, root, "", "quick")
	if err != nil {
		return quickListEntry{}, err
	}
	if ctx.Err() == context.Canceled {
		return quickListEntry{}, ctx.Err()
	}
	body, err := json.Marshal(out)
	if err != nil {
		return quickListEntry{}, err
	}
	list := quickListEntry{root: info, started: started, body: body, etag: formatStrongETag(sha256.Sum256(body))}
	// A walk cut by its own deadline should be retried on the next open.
	if ctx.Err() != nil {
		return list, nil
	}
	return s.quickFiles.store(key, list), nil
}

func (c *quickListCache) store(key string, next quickListEntry) quickListEntry {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = map[string]quickListEntry{}
	}
	if e, exists := c.entries[key]; exists {
		// A slow walk can finish after a later refresh of the same root.
		if e.started.After(next.started) {
			return e
		}
	} else if len(c.entries) >= effectiveQuickCacheRoots() {
		// Keep the most recently started walks, including this candidate.
		// An older walk must not reinsert a key whose refresh was evicted.
		oldestKey, oldest := key, next.started
		for k, e := range c.entries {
			if e.started.Before(oldest) {
				oldestKey, oldest = k, e.started
			}
		}
		if oldestKey == key {
			return next
		}
		delete(c.entries, oldestKey)
	}
	next.at = time.Now()
	c.entries[key] = next
	return next
}

// budgetReader charges every byte actually read from a file to the shared
// search budget, so header peeks, binary skips and scanner reads all draw on
// the same 64 MiB instead of only the text lines that reach the scanner.
type budgetReader struct {
	r    io.Reader
	used *int64
}

func (b budgetReader) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	*b.used += int64(n)
	return n, err
}

type searchState struct {
	ctx          context.Context
	ws           workspace.Workspace
	root         workspace.Resolved
	needle       string
	needleBytes  []byte
	asciiNeedle  bool
	uncased      bool
	mode         string
	maxItems     int
	maxVisited   int
	out          explorerResult
	visited      int
	bytesRead    int64
	reader       *bufio.Reader
	scanBuf      []byte
	lowerScratch []byte
	resolvedDirs map[string]string // workspace path -> resolved directory
}

func containsFoldASCIIString(haystack, lowerNeedle string) bool {
	n := len(lowerNeedle)
	if n == 0 {
		return true
	}
	if len(haystack) < n {
		return false
	}
	first := lowerNeedle[0]
	limit := len(haystack) - n
	for i := 0; i <= limit; i++ {
		c := haystack[i]
		if c >= 'A' && c <= 'Z' {
			c |= 0x20
		}
		if c != first {
			continue
		}
		match := true
		for j := 1; j < n; j++ {
			hc := haystack[i+j]
			if hc >= 'A' && hc <= 'Z' {
				hc |= 0x20
			}
			if hc != lowerNeedle[j] {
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

func isASCIIString(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

func isASCIIBytes(b []byte) bool {
	for _, c := range b {
		if c >= 0x80 {
			return false
		}
	}
	return true
}

// appendReferences reports whether another match was omitted at the limit.
func (st *searchState) appendReferences(line []byte, hit explorerEntry, limit int) bool {
	needle := st.needleBytes
	prev := 0
	hit.Column = 1
	for off := 0; off < len(line); {
		i := bytes.Index(line[off:], needle)
		if i < 0 {
			break
		}
		at := off + i
		end := at + len(needle)
		// Skip the rest of a partial match's identifier before searching again.
		off = len(line) - len(bytes.TrimLeftFunc(line[end:], index.IsIdentifierPart))
		left, _ := utf8.DecodeLastRune(line[:at])
		if off != end || index.IsIdentifierPart(left) {
			continue
		}
		if len(st.out.Items) >= limit {
			return true
		}
		hit.Column += utf16Index(string(line[prev:at]), at-prev)
		prev = at
		hit.Text, hit.MatchFrom = searchSnippet(line, at, needle)
		st.out.Items = append(st.out.Items, hit)
	}
	return false
}

// Map a byte offset in strings.ToLower(text) to the source byte offset and
// 1-based UTF-16 column in one pass over the original prefix.
func unfoldedSearchPosition(text string, at int) (int, int) {
	column := 1
	for pos, r := range text {
		if at <= 0 {
			return pos, column
		}
		at -= utf8.RuneLen(unicode.ToLower(r))
		column += utf16.RuneLen(r)
	}
	return len(text), column
}

// Keep the whole match in the preview and return its UTF-16 offset within it.
func searchSnippet(line []byte, at int, needle []byte) (string, int) {
	before := min(searchBeforeRunes, searchWindowRunes-utf8.RuneCount(needle))
	start := at
	for i := 0; i < before && start > 0; i++ {
		_, size := utf8.DecodeLastRune(line[:start])
		start -= size
	}
	end := start
	for i := 0; i < searchWindowRunes && end < len(line); i++ {
		_, size := utf8.DecodeRune(line[end:])
		end += size
	}
	text := string(line[start:end])
	return text, utf16Index(text, at-start)
}

// stop reports whether the search must end at the next checkpoint.
func (st *searchState) stop() bool {
	// At exactly the reference cap, look for one more match unless the
	// result is already known to be incomplete.
	return st.ctx.Err() != nil || st.visited >= st.maxVisited ||
		st.bytesRead >= searchMaxBytes ||
		len(st.out.Items) >= st.maxItems && (st.mode != "references" || st.out.Truncated)
}

func searchWorkspaceFiles(ctx context.Context, ws workspace.Workspace, root workspace.Resolved, query, mode string) (explorerResult, error) {
	return searchWorkspaceFilesMode(ctx, ws, root, query, mode)
}

// searchWorkspaceFilesMode walks within the mode's own item and visit caps.
// Name/content searches stop at 200 hits and 50000 entries; Quick Open keeps
// up to quickMaxFiles paths, which is a much larger response by design.
func searchWorkspaceFilesMode(ctx context.Context, ws workspace.Workspace, root workspace.Resolved, query, mode string) (explorerResult, error) {
	maxItems, maxVisited := searchMaxHits, searchMaxEntries
	if mode == "quick" {
		maxItems, maxVisited = quickMaxFiles, quickMaxVisited
	}
	return searchWorkspaceFilesCapped(ctx, ws, root, query, mode, maxItems, maxVisited)
}

func searchWorkspaceFilesCapped(ctx context.Context, ws workspace.Workspace, root workspace.Resolved, query, mode string, maxItems, maxVisited int) (explorerResult, error) {
	if mode != "references" {
		query = strings.ToLower(query)
	}
	// Uncased queries (e.g. Chinese) can search the original bytes.
	// Lowercasing malformed UTF-8 can introduce a replacement character.
	uncased := mode == "content" && !strings.ContainsFunc(query, func(r rune) bool {
		return r == utf8.RuneError || unicode.SimpleFold(r) != r
	})
	st := searchState{
		ctx:         ctx,
		ws:          ws,
		root:        root,
		needle:      query,
		needleBytes: []byte(query),
		asciiNeedle: isASCIIString(query),
		uncased:     uncased,
		mode:        mode,
		maxItems:    maxItems,
		maxVisited:  maxVisited,
		out:         explorerResult{Items: []explorerEntry{}},
	}
	err := st.walk()
	if err != nil {
		return st.out, err
	}
	// Directory enumeration is batched and follows readdir order, so the hits
	// arrive unordered. Sort by path and source position to keep the
	// panel stable; the cap itself is applied during the walk.
	sort.Slice(st.out.Items, func(i, j int) bool {
		a, b := st.out.Items[i], st.out.Items[j]
		if a.Path != b.Path {
			return a.Path < b.Path
		}
		if a.Line != b.Line {
			return a.Line < b.Line
		}
		return a.Column < b.Column
	})
	return st.out, nil
}

func cleanGitChildEnv() []string {
	base := os.Environ()
	env := make([]string, 0, len(base)+3)
	for _, kv := range base {
		if strings.HasPrefix(kv, "GIT_DIR=") ||
			strings.HasPrefix(kv, "GIT_WORK_TREE=") ||
			strings.HasPrefix(kv, "GIT_COMMON_DIR=") ||
			strings.HasPrefix(kv, "GIT_INDEX_FILE=") {
			continue
		}
		env = append(env, kv)
	}
	return append(env, "GIT_OPTIONAL_LOCKS=0", "GIT_TERMINAL_PROMPT=0", "LC_ALL=C")
}

// quickGitFiles enumerates non-ignored regular files in a git work tree via
// `git ls-files -s -t -z --cached --others --exclude-standard` so Quick Open
// never walks gitignored build/venv/target trees. Returns false outside a
// git work tree or if git fails, letting the caller fall back to walkDir.
func (st *searchState) quickGitFiles(relDir string, pending *[]string) bool {
	ctx, root := st.ctx, st.root
	if relDir == "" {
		if !maybeInGitWorkTree(root.Real) {
			return false
		}
	} else {
		// Only the requested root can start inside an enclosing repository.
		// Probe descendants at their own .git markers.
		root.Real = filepath.Join(root.Real, relDir)
		marker, err := os.Lstat(filepath.Join(root.Real, ".git"))
		if err != nil || !marker.IsDir() && !marker.Mode().IsRegular() {
			return false
		}
		root.Path = filepath.Join(root.Path, relDir)
	}
	gitEnv := cleanGitChildEnv()
	topCmd := exec.CommandContext(ctx, "git", "rev-parse", "--show-toplevel")
	topCmd.Dir = root.Real
	topCmd.Env = gitEnv
	topOut, err := topCmd.Output()
	if err != nil {
		return false
	}
	// Only the record terminator belongs to Git. Spaces belong to the path.
	rawTop := strings.TrimSuffix(string(topOut), "\n")
	if rawTop == "" {
		return false
	}
	realTop, err := filepath.EvalSymlinks(rawTop)
	if err != nil {
		realTop = filepath.Clean(rawTop)
	}
	realRoot, err := filepath.EvalSymlinks(root.Real)
	if err != nil {
		realRoot = filepath.Clean(root.Real)
	}
	relRoot, err := filepath.Rel(realTop, realRoot)
	if err != nil || filepath.IsAbs(relRoot) || relRoot == ".." || strings.HasPrefix(relRoot, ".."+string(filepath.Separator)) {
		return false
	}
	if relRoot != "." {
		// If an enclosing repo (such as $HOME/.git) ignores this workspace root,
		// git ls-files would succeed with 0 files; fall back to walkDir instead.
		ignCmd := exec.CommandContext(ctx, "git", "check-ignore", "-q", ".")
		ignCmd.Dir = root.Real
		ignCmd.Env = gitEnv
		if ignCmd.Run() == nil {
			return false
		}
	}

	validAncestorDir := gitx.NewWorktreeDirCheck(root.Real)

	cmdCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(cmdCtx, "git", "-c", "core.quotepath=off", "ls-files", "-s", "-t", "-z", "--cached", "--others", "--exclude-standard")
	cmd.Dir = root.Real
	cmd.Env = gitEnv
	cmd.WaitDelay = 500 * time.Millisecond
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return false
	}
	if err := cmd.Start(); err != nil {
		return false
	}
	br := bufio.NewReaderSize(stdout, 32*1024)
	// Publish the appended slices only on success, so a failed Git command
	// can fall back to the walk without duplicating partial results.
	items, dirs := st.out.Items, *pending
	truncated := false
	seen := map[string]struct{}{}
	var scratch []byte
	var readErr error
	for {
		if st.visited >= st.maxVisited || ctx.Err() != nil {
			truncated = true
			break
		}
		rec, rerr := readNulRecord(br, &scratch)
		if rerr != nil {
			if !errors.Is(rerr, io.EOF) {
				readErr = rerr
			}
			break
		}
		st.visited++
		if len(rec) <= 2 || rec[1] != ' ' {
			continue
		}
		tag := rec[0]
		if tag == 'S' {
			continue // skip-worktree: not on disk
		}
		file := rec[2:]
		if tag != '?' {
			header, p, ok := bytes.Cut(file, []byte{'\t'})
			if !ok {
				continue
			}
			mode, _, _ := bytes.Cut(header, []byte{' '})
			if string(mode) != "100644" && string(mode) != "100755" {
				continue
			}
			file = p
		}
		rel, directory := strings.CutSuffix(string(file), "/")
		// Localize validates the slash path and guarantees a local Join operand.
		local, err := filepath.Localize(rel)
		if err != nil || local == "." {
			continue
		}
		// Git lists an untracked nested checkout as "? dir/" without its
		// files. Visit it under its own ignore rules. Gitlinks stay excluded.
		if directory {
			if tag == '?' && validAncestorDir(rel) {
				dirs = append(dirs, filepath.Join(relDir, local))
			}
			continue
		}
		if _, dup := seen[rel]; dup {
			continue
		}
		if !validAncestorDir(path.Dir(rel)) {
			continue
		}
		fullPath := filepath.Join(root.Real, local)
		info, err := os.Lstat(fullPath)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		if root.Path != root.Real {
			fullPath = filepath.Join(root.Path, local)
		}
		seen[rel] = struct{}{}
		if len(items) >= st.maxItems {
			truncated = true
			break
		}
		items = append(items, explorerEntry{Name: filepath.Base(fullPath), Path: fullPath})
	}
	if truncated {
		cancel()
		_ = stdout.Close()
	}
	waitErr := cmd.Wait()
	if truncated || ctx.Err() != nil {
		st.out.Truncated = true
	} else if readErr != nil || waitErr != nil {
		return false
	}
	st.out.Items, *pending = items, dirs
	return true
}

// walk enumerates directories depth-first in bounded batches. filepath.WalkDir
// reads and sorts a whole directory before its first callback, so a huge or
// slow directory could overrun the entry, byte and context limits; here every
// batch boundary and every entry is a checkpoint.
func (st *searchState) walk() error {
	pending := []string{""}
	for len(pending) > 0 {
		if st.stop() {
			st.out.Truncated = true
			return nil
		}
		relDir := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		if st.mode == "quick" && st.quickGitFiles(relDir, &pending) {
			continue
		}
		if err := st.walkDir(relDir, &pending); err != nil {
			return err
		}
	}
	return nil
}

// walkDir visits one directory a batch at a time. Subdirectories are appended
// to pending rather than followed here, so the caller keeps the depth-first
// order and the stop checks. Directory symlinks are not entries with IsDir
// set, so they are never followed, matching the previous filepath.WalkDir
// behaviour; file contents are still opened through the no-follow path.
func (st *searchState) walkDir(relDir string, pending *[]string) error {
	f, err := os.Open(filepath.Join(st.root.Real, relDir))
	if err != nil {
		if relDir == "" {
			return err
		}
		st.out.Truncated = true
		return nil
	}
	defer f.Close()
	dir := filepath.Join(st.root.Path, relDir)
	for {
		if st.stop() {
			st.out.Truncated = true
			return nil
		}
		entries, readErr := f.ReadDir(searchDirBatch)
		for _, d := range entries {
			if st.stop() {
				st.out.Truncated = true
				return nil
			}
			st.visited++
			if d.Name() == ".git" { // directory or worktree pointer file
				continue
			}
			if d.IsDir() {
				switch d.Name() {
				case "node_modules", ".build", ".cache",
					"target", "dist", "build", "vendor", ".venv", "venv", "__pycache__":
					continue
				}
				*pending = append(*pending, filepath.Join(relDir, d.Name()))
				continue
			}
			if !d.Type().IsRegular() {
				continue
			}
			st.searchFile(relDir, dir, d)
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				return nil
			}
			if relDir == "" {
				return readErr
			}
			st.out.Truncated = true
			return nil
		}
	}
}

func (st *searchState) searchFile(relDir, dir string, d fs.DirEntry) {
	if st.mode == "name" || st.mode == "quick" {
		matched := st.mode == "quick"
		if !matched {
			rel := filepath.Join(relDir, d.Name())
			if isASCIIString(rel) {
				matched = st.asciiNeedle && containsFoldASCIIString(rel, st.needle)
			} else {
				matched = strings.Contains(strings.ToLower(rel), st.needle)
			}
		}
		if matched {
			st.out.Items = append(st.out.Items, explorerEntry{Name: d.Name(), Path: filepath.Join(dir, d.Name())})
		}
		return
	}
	info, err := d.Info()
	if err != nil {
		st.out.Truncated = true
		return
	}
	if info.Size() > searchMaxFileSize {
		return
	}
	if st.resolvedDirs == nil {
		st.resolvedDirs = map[string]string{st.root.Path: st.root.Real}
	}
	realDir, cachedDir := st.resolvedDirs[dir]
	if !cachedDir {
		resolvedDir, rerr := st.ws.Resolve(dir)
		if rerr == nil {
			realDir = resolvedDir.Real
		}
		st.resolvedDirs[dir] = realDir
	}
	if realDir == "" {
		st.out.Truncated = true
		return
	}
	path := filepath.Join(dir, d.Name())
	f, err := openDownload(filepath.Join(realDir, d.Name()), true)
	if err != nil {
		st.out.Truncated = true
		return
	}
	defer f.Close()
	limit := int64(searchMaxFileSize) + 1
	if remaining := int64(searchMaxBytes) - st.bytesRead; remaining < limit {
		limit = remaining
	}
	const binaryProbeBytes = 8192
	limited := budgetReader{r: io.LimitReader(f, limit), used: &st.bytesRead}
	if st.reader == nil {
		st.reader = bufio.NewReaderSize(limited, binaryProbeBytes)
	} else {
		st.reader.Reset(limited)
	}
	reader := st.reader
	// NUL marks binary input before any content is returned.
	head, _ := reader.Peek(binaryProbeBytes)
	if bytes.IndexByte(head, 0) >= 0 {
		if st.bytesRead >= searchMaxBytes {
			st.out.Truncated = true
		}
		return
	}
	scan := bufio.NewScanner(reader)
	if st.mode == "references" && info.Size() > limit {
		// A budget cutoff is not a token boundary. Keep complete lines only.
		scan.Split(func(data []byte, _ bool) (int, []byte, error) {
			return bufio.ScanLines(data, false)
		})
	}
	// One byte beyond the per-file limit leaves the scanner room to observe
	// EOF for a final line that fills the file exactly; at 2 MiB it otherwise
	// reports "token too long" and drops the match.
	if st.scanBuf == nil {
		st.scanBuf = make([]byte, 64<<10)
	}
	scan.Buffer(st.scanBuf, searchMaxFileSize+1)
	hit := explorerEntry{Name: d.Name(), Path: path}
	hitLimit := min(st.maxItems, len(st.out.Items)+searchMaxFileHits)
	for scan.Scan() {
		if st.ctx.Err() != nil {
			st.out.Truncated = true
			return
		}
		hit.Line++
		raw := scan.Bytes()
		if st.mode == "references" {
			if st.appendReferences(raw, hit, hitLimit) {
				st.out.Truncated = true
				return
			}
			continue
		}
		var at int
		if st.uncased {
			at = bytes.Index(raw, st.needleBytes)
			if at < 0 {
				continue
			}
			hit.Column = utf16Index(string(raw[:at]), at) + 1
		} else if isASCIIBytes(raw) {
			if !st.asciiNeedle {
				continue
			}
			if cap(st.lowerScratch) < len(raw) {
				st.lowerScratch = make([]byte, len(raw))
			} else {
				st.lowerScratch = st.lowerScratch[:len(raw)]
			}
			for i, c := range raw {
				if c >= 'A' && c <= 'Z' {
					st.lowerScratch[i] = c | 0x20
				} else {
					st.lowerScratch[i] = c
				}
			}
			at = bytes.Index(st.lowerScratch, st.needleBytes)
			if at < 0 {
				continue
			}
			hit.Column = at + 1
		} else {
			text := string(raw)
			folded := strings.ToLower(text)
			at = strings.Index(folded, st.needle)
			if at < 0 {
				continue
			}
			at, hit.Column = unfoldedSearchPosition(text, at)
		}
		hit.Text, hit.MatchFrom = searchSnippet(raw, at, st.needleBytes)
		st.out.Items = append(st.out.Items, hit)
		if len(st.out.Items) >= hitLimit {
			st.out.Truncated = true
			break
		}
	}
	if scan.Err() != nil {
		st.out.Truncated = true
	}
	if st.ctx.Err() != nil || st.bytesRead >= searchMaxBytes {
		st.out.Truncated = true
	}
}
