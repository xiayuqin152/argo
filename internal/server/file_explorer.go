package server

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"loom/internal/perfmode"
	"loom/internal/workspace"
)

type explorerEntry struct {
	Name string `json:"name"`
	Path string `json:"path"`
	Dir  bool   `json:"dir,omitempty"`
	Size int64  `json:"size,omitempty"`
	Line int    `json:"line,omitempty"`
	Text string `json:"text,omitempty"`
}

type explorerResult struct {
	Items     []explorerEntry `json:"items"`
	Truncated bool            `json:"truncated"`
}

// The explorer reads only the requested workspace, including hidden project
// files. Opening an entry still goes through the shared download authorization.
func (s *Server) fileTree(w http.ResponseWriter, r *http.Request) {
	ws, err := s.workspaceOf(r.URL.Query().Get("ws"))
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
	out := explorerResult{Items: []explorerEntry{}, Truncated: len(entries) > 2000}
	for _, e := range entries[:min(len(entries), 2000)] {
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
	if isASCIIString(a) && isASCIIString(b) {
		n := min(len(a), len(b))
		for i := 0; i < n; i++ {
			ca, cb := a[i], b[i]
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
	return strings.ToLower(a) < strings.ToLower(b)
}

// Bounded literal search works without a code index or VS Code. It never
// follows directory symlinks and opens text through download's no-follow path.
// mode=quick returns the bounded file list Quick Open ranks in the page: same
// walk and ignore rules, no query and no file contents.
func (s *Server) fileSearch(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	query := strings.TrimSpace(q.Get("q"))
	mode := q.Get("mode")
	if mode != "name" && mode != "content" && mode != "quick" {
		fail(w, invalid("mode 必须是 name、content 或 quick"))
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
	ws, err := s.workspaceOf(q.Get("ws"))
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
	var out explorerResult
	if mode == "quick" {
		out, err = s.quickFileList(ctx, ws, root, q.Get("refresh") == "1")
	} else {
		out, err = searchWorkspaceFiles(ctx, ws, root, query, mode)
	}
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
		path = filepath.Join(ws.Roots[0].Path, path)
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
	items     []explorerEntry
	truncated bool
	at        time.Time
}

func (s *Server) quickFileList(ctx context.Context, ws workspace.Workspace, root workspace.Resolved, refresh bool) (explorerResult, error) {
	key := ws.ID + "\x00" + root.Path + "\x00" + root.Real
	if !refresh {
		s.quickFiles.mu.Lock()
		if e, ok := s.quickFiles.entries[key]; ok && time.Since(e.at) < effectiveQuickCacheTTL() {
			// Cached items are immutable; callers only JSON-serialize them.
			out := explorerResult{Items: e.items, Truncated: e.truncated}
			s.quickFiles.mu.Unlock()
			return out, nil
		}
		s.quickFiles.mu.Unlock()
	}
	out, err := searchWorkspaceFilesMode(ctx, ws, root, "", "quick")
	if err != nil {
		return explorerResult{Items: []explorerEntry{}}, err
	}
	// A walk cut by its own deadline is not a list to reuse for quickCacheTTL: the next
	// open tries again.
	if ctx.Err() != nil {
		return out, nil
	}
	s.quickFiles.mu.Lock()
	if s.quickFiles.entries == nil {
		s.quickFiles.entries = map[string]quickListEntry{}
	}
	if _, exists := s.quickFiles.entries[key]; !exists && len(s.quickFiles.entries) >= effectiveQuickCacheRoots() {
		var oldestKey string
		var oldest time.Time
		for k, e := range s.quickFiles.entries {
			if oldestKey == "" || e.at.Before(oldest) {
				oldestKey, oldest = k, e.at
			}
		}
		delete(s.quickFiles.entries, oldestKey)
	}
	s.quickFiles.entries[key] = quickListEntry{items: out.Items, truncated: out.Truncated, at: time.Now()}
	s.quickFiles.mu.Unlock()
	return out, nil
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
	mode         string
	maxItems     int
	maxVisited   int
	out          explorerResult
	visited      int
	bytesRead    int64
	reader       *bufio.Reader
	scanBuf      []byte
	lowerScratch []byte
	resolvedDirs map[string]string // dir under root.Real -> resolved real dir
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

// extractSearchSnippet slices up to 300 runes of text starting up to 120 runes
// before the byte offset `at` inside `folded` (`strings.ToLower(text)`), without
// converting a multi-megabyte line to `[]rune` or panicking when case-folding
// changes UTF-8 byte or rune lengths (e.g. U+0130 `İ` -> `i̇`).
func extractSearchSnippet(text string, at int) string {
	const (
		beforeRunes = 120
		windowRunes = 300
	)
	var ring [beforeRunes]int // byte start offsets in text of recent runes
	seen := 0
	foldedOff := 0
	matchByte := len(text)
	for bytePos, r := range text {
		if foldedOff >= at {
			matchByte = bytePos
			break
		}
		ring[seen%beforeRunes] = bytePos
		seen++
		if r < 0x80 {
			foldedOff++
		} else if r == 'İ' {
			// Latin capital I with dot above expands to two runes under strings.ToLower.
			foldedOff += len(strings.ToLower(string(r)))
		} else {
			lr := unicode.ToLower(r)
			if w := utf8.RuneLen(lr); w > 0 {
				foldedOff += w
			} else {
				foldedOff += len(strings.ToLower(string(r)))
			}
		}
	}
	startByte := matchByte
	if seen > 0 {
		if seen <= beforeRunes {
			startByte = ring[0]
		} else {
			startByte = ring[seen%beforeRunes]
		}
	}
	endByte := startByte
	for count := 0; count < windowRunes && endByte < len(text); count++ {
		_, width := utf8.DecodeRuneInString(text[endByte:])
		if width <= 0 {
			break
		}
		endByte += width
	}
	return text[startByte:endByte]
}

// stop reports whether the search must end at the next checkpoint.
func (st *searchState) stop() bool {
	return st.ctx.Err() != nil || st.visited >= st.maxVisited ||
		st.bytesRead >= searchMaxBytes || len(st.out.Items) >= st.maxItems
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
	if mode == "quick" {
		if out, ok := quickGitFiles(ctx, root, maxItems); ok {
			sort.Slice(out.Items, func(i, j int) bool {
				return out.Items[i].Path < out.Items[j].Path
			})
			return out, nil
		}
	}
	foldedQuery := strings.ToLower(query)
	st := searchState{
		ctx:         ctx,
		ws:          ws,
		root:        root,
		needle:      foldedQuery,
		needleBytes: []byte(foldedQuery),
		asciiNeedle: isASCIIString(foldedQuery),
		mode:        mode,
		maxItems:    maxItems,
		maxVisited:  maxVisited,
		out:         explorerResult{Items: []explorerEntry{}},
	}
	err := st.walk(root.Real)
	if err != nil {
		return st.out, err
	}
	// Directory enumeration is batched and follows readdir order, so the hits
	// arrive unordered. Sort by path (then line within a file) to keep the
	// panel stable; the cap itself is applied during the walk.
	sort.Slice(st.out.Items, func(i, j int) bool {
		a, b := st.out.Items[i], st.out.Items[j]
		if a.Path != b.Path {
			return a.Path < b.Path
		}
		return a.Line < b.Line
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
// never walks gitignored build/venv/target trees. Returns ok=false outside a
// git work tree or if git fails, letting the caller fall back to walkDir.
func quickGitFiles(ctx context.Context, root workspace.Resolved, maxItems int) (explorerResult, bool) {
	if !maybeInGitWorkTree(root.Real) {
		return explorerResult{}, false
	}
	gitEnv := cleanGitChildEnv()
	topCmd := exec.CommandContext(ctx, "git", "rev-parse", "--show-toplevel")
	topCmd.Dir = root.Real
	topCmd.Env = gitEnv
	topOut, err := topCmd.Output()
	if err != nil {
		return explorerResult{}, false
	}
	rawTop := strings.TrimSpace(string(topOut))
	if rawTop == "" {
		return explorerResult{}, false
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
		return explorerResult{}, false
	}
	if relRoot != "." {
		// If an enclosing repo (such as $HOME/.git) ignores this workspace root,
		// git ls-files would succeed with 0 files; fall back to walkDir instead.
		ignCmd := exec.CommandContext(ctx, "git", "check-ignore", "-q", ".")
		ignCmd.Dir = root.Real
		ignCmd.Env = gitEnv
		if ignCmd.Run() == nil {
			return explorerResult{}, false
		}
	}

	checkedDirs := map[string]bool{".": true}
	var validAncestorDir func(dir string) bool
	validAncestorDir = func(dir string) bool {
		if dir == "" || dir == "." {
			return true
		}
		if ok, seen := checkedDirs[dir]; seen {
			return ok
		}
		if !validAncestorDir(path.Dir(dir)) {
			checkedDirs[dir] = false
			return false
		}
		info, err := os.Lstat(filepath.Join(root.Real, filepath.FromSlash(dir)))
		ok := err == nil && info.IsDir() && info.Mode()&os.ModeSymlink == 0
		checkedDirs[dir] = ok
		return ok
	}

	cmdCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(cmdCtx, "git", "-c", "core.quotepath=off", "ls-files", "-s", "-t", "-z", "--cached", "--others", "--exclude-standard")
	cmd.Dir = root.Real
	cmd.Env = gitEnv
	cmd.WaitDelay = 500 * time.Millisecond
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return explorerResult{}, false
	}
	if err := cmd.Start(); err != nil {
		return explorerResult{}, false
	}
	br := bufio.NewReaderSize(stdout, 32*1024)
	out := explorerResult{Items: []explorerEntry{}}
	seen := map[string]struct{}{}
	var scratch []byte
	var readErr error
	for {
		rec, rerr := readNulRecord(br, &scratch)
		if rerr != nil {
			if !errors.Is(rerr, io.EOF) {
				readErr = rerr
			}
			break
		}
		if len(rec) <= 2 || rec[1] != ' ' {
			continue
		}
		tag := rec[0]
		if tag == 'S' {
			continue // skip-worktree: not on disk
		}
		var rel string
		if tag == '?' {
			rel = string(rec[2:])
		} else {
			header, p, ok := strings.Cut(string(rec[2:]), "\t")
			if !ok || p == "" {
				continue
			}
			mode, _, _ := strings.Cut(header, " ")
			if mode == "120000" || mode == "160000" || (mode != "100644" && mode != "100755") {
				continue
			}
			rel = p
		}
		if rel == "" || rel == "." || !fs.ValidPath(rel) || (os.PathSeparator != '/' && strings.ContainsRune(rel, os.PathSeparator)) {
			continue
		}
		if _, dup := seen[rel]; dup {
			continue
		}
		if !validAncestorDir(path.Dir(rel)) {
			continue
		}
		info, err := os.Lstat(filepath.Join(root.Real, filepath.FromSlash(rel)))
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		fullPath := filepath.Join(root.Path, filepath.FromSlash(rel))
		if !workspace.Within(fullPath, root.Path) || fullPath == filepath.Clean(root.Path) {
			continue
		}
		seen[rel] = struct{}{}
		if len(out.Items) >= maxItems {
			out.Truncated = true
			cancel()
			break
		}
		out.Items = append(out.Items, explorerEntry{Name: filepath.Base(fullPath), Path: fullPath})
	}
	if out.Truncated {
		_ = stdout.Close()
	}
	waitErr := cmd.Wait()
	if ctx.Err() != nil {
		out.Truncated = true
		return out, true
	}
	if out.Truncated {
		return out, true
	}
	if readErr != nil || waitErr != nil {
		return explorerResult{}, false
	}
	return out, true
}

// walk enumerates directories depth-first in bounded batches. filepath.WalkDir
// reads and sorts a whole directory before its first callback, so a huge or
// slow directory could overrun the entry, byte and context limits; here every
// batch boundary and every entry is a checkpoint.
func (st *searchState) walk(root string) error {
	pending := []string{root}
	for len(pending) > 0 {
		if st.stop() {
			st.out.Truncated = true
			return nil
		}
		dir := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		if err := st.walkDir(root, dir, &pending); err != nil {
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
func (st *searchState) walkDir(root, dir string, pending *[]string) error {
	f, err := os.Open(dir)
	if err != nil {
		if dir == root {
			return err
		}
		st.out.Truncated = true
		return nil
	}
	defer f.Close()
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
			p := filepath.Join(dir, d.Name())
			if d.IsDir() {
				switch d.Name() {
				case ".git", "node_modules", ".build", ".cache",
					"target", "dist", "build", "vendor", ".venv", "venv", "__pycache__":
					continue
				}
				*pending = append(*pending, p)
				continue
			}
			if !d.Type().IsRegular() {
				continue
			}
			if err := st.searchFile(root, p, d); err != nil {
				return err
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				return nil
			}
			if dir == root {
				return readErr
			}
			st.out.Truncated = true
			return nil
		}
	}
}

func (st *searchState) searchFile(root, p string, d fs.DirEntry) error {
	rel, err := filepath.Rel(root, p)
	if err != nil {
		return err
	}
	if st.mode == "name" || st.mode == "quick" {
		matched := st.mode == "quick"
		if !matched {
			if isASCIIString(rel) {
				matched = st.asciiNeedle && containsFoldASCIIString(rel, st.needle)
			} else {
				matched = strings.Contains(strings.ToLower(rel), st.needle)
			}
		}
		if matched {
			st.out.Items = append(st.out.Items, explorerEntry{Name: d.Name(), Path: filepath.Join(st.root.Path, rel)})
		}
		return nil
	}
	info, err := d.Info()
	if err != nil {
		st.out.Truncated = true
		return nil
	}
	if info.Size() > searchMaxFileSize {
		return nil
	}
	dir := filepath.Dir(p)
	if st.resolvedDirs == nil {
		st.resolvedDirs = map[string]string{root: st.root.Real}
	}
	realDir, cachedDir := st.resolvedDirs[dir]
	if !cachedDir {
		relDir, rerr := filepath.Rel(root, dir)
		if rerr != nil {
			st.out.Truncated = true
			return nil
		}
		resolvedDir, rerr := st.ws.Resolve(filepath.Join(st.root.Path, relDir))
		if rerr == nil {
			realDir = resolvedDir.Real
		}
		st.resolvedDirs[dir] = realDir
	}
	if realDir == "" {
		st.out.Truncated = true
		return nil
	}
	path := filepath.Join(st.root.Path, rel)
	f, err := openDownload(filepath.Join(realDir, d.Name()), true)
	if err != nil {
		st.out.Truncated = true
		return nil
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
		return nil
	}
	scan := bufio.NewScanner(reader)
	// One byte beyond the per-file limit leaves the scanner room to observe
	// EOF for a final line that fills the file exactly; at 2 MiB it otherwise
	// reports "token too long" and drops the match.
	if st.scanBuf == nil {
		st.scanBuf = make([]byte, 64<<10)
	}
	scan.Buffer(st.scanBuf, searchMaxFileSize+1)
	line := 0
	hits := 0
	for scan.Scan() {
		if st.ctx.Err() != nil {
			st.out.Truncated = true
			return nil
		}
		line++
		raw := scan.Bytes()
		if isASCIIBytes(raw) {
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
			at := bytes.Index(st.lowerScratch, st.needleBytes)
			if at < 0 {
				continue
			}
			start := max(0, at-120)
			end := min(len(raw), start+300)
			st.out.Items = append(st.out.Items, explorerEntry{Name: d.Name(), Path: path, Line: line, Text: string(raw[start:end])})
		} else {
			text := string(raw)
			folded := strings.ToLower(text)
			at := strings.Index(folded, st.needle)
			if at < 0 {
				continue
			}
			st.out.Items = append(st.out.Items, explorerEntry{Name: d.Name(), Path: path, Line: line, Text: extractSearchSnippet(text, at)})
		}
		hits++
		if len(st.out.Items) >= searchMaxHits || hits >= searchMaxFileHits {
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
	return nil
}
