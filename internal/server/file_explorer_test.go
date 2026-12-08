package server

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"loom/internal/workspace"
)

func TestWorkspaceExplorerTreeAndSearch(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	root := sessionRoot(t, e, "files")
	ws := e.workspace(root)
	write(t, filepath.Join(root, ".claude", "config.json"), "{\"name\":\"hidden project config\"}\n")
	write(t, filepath.Join(root, "docs", "中文说明.md"), "# 中文说明\nneedle-资源 located here\n")
	write(t, filepath.Join(root, "code.go"), "package demo\n// needle-资源 in source\n")
	write(t, filepath.Join(root, "binary.dat"), "\x00needle-资源")
	write(t, filepath.Join(root, "node_modules", "noise.txt"), "needle-资源")
	outside := filepath.Join(t.TempDir(), "outside.txt")
	write(t, outside, "needle-资源 SECRET-OUTSIDE")
	if err := os.Symlink(filepath.Dir(outside), filepath.Join(root, "escaped")); err != nil {
		t.Fatal(err)
	}
	query := func(route, path string) string { return route + "?ws=" + ws + "&path=" + url.QueryEscape(path) }
	var tree explorerResult
	e.api(http.MethodGet, query("/api/files/tree", root), nil, &tree)
	names := []string{}
	for _, v := range tree.Items {
		names = append(names, v.Name)
	}
	if !strings.Contains(strings.Join(names, "|"), ".claude") || strings.Contains(strings.Join(names, "|"), "escaped") {
		t.Fatalf("tree: %+v", tree)
	}
	// The tree keeps its own ordering: directories first, then files, each
	// group sorted case-insensitively by name.
	wantOrder := []string{".claude", "docs", "node_modules", "binary.dat", "code.go"}
	if strings.Join(names, "|") != strings.Join(wantOrder, "|") {
		t.Fatalf("tree order: got %v, want %v", names, wantOrder)
	}
	var result explorerResult
	e.api(http.MethodGet, query("/api/files/search", root)+"&mode=name&q="+url.QueryEscape("中文说明"), nil, &result)
	if len(result.Items) != 1 || result.Items[0].Name != "中文说明.md" {
		t.Fatalf("name search: %+v", result)
	}
	e.api(http.MethodGet, query("/api/files/search", root)+"&mode=content&q="+url.QueryEscape("needle-资源"), nil, &result)
	if len(result.Items) != 2 {
		t.Fatalf("content search: %+v", result)
	}
	for _, v := range result.Items {
		if v.Line != 2 || strings.Contains(v.Text, "SECRET-OUTSIDE") {
			t.Fatalf("content hit: %+v", v)
		}
	}
	// Quick Open lists every file (no query), directories excluded.
	var quick explorerResult
	e.api(http.MethodGet, query("/api/files/search", root)+"&mode=quick", nil, &quick)
	quickPaths := []string{}
	for _, v := range quick.Items {
		if v.Dir || v.Name == "" || !strings.HasPrefix(v.Path, root) {
			t.Fatalf("quick entry: %+v", v)
		}
		quickPaths = append(quickPaths, v.Path)
	}
	wantQuick := []string{filepath.Join(root, ".claude", "config.json"), filepath.Join(root, "binary.dat"),
		filepath.Join(root, "code.go"), filepath.Join(root, "docs", "中文说明.md")}
	if strings.Join(quickPaths, "|") != strings.Join(wantQuick, "|") {
		t.Fatalf("quick list: got %v, want %v", quickPaths, wantQuick)
	}
	for _, p := range []string{outside, filepath.Join(root, "escaped")} {
		if w := e.do(http.MethodGet, query("/api/files/tree", p), nil, bearer); w.Code != http.StatusForbidden {
			t.Fatalf("tree outside: %d %s", w.Code, w.Body)
		}
		if w := e.do(http.MethodGet, query("/api/files/search", p)+"&mode=content&q=needle", nil, bearer); w.Code != http.StatusForbidden {
			t.Fatalf("search outside: %d %s", w.Code, w.Body)
		}
		if w := e.do(http.MethodGet, query("/api/files/search", p)+"&mode=quick", nil, bearer); w.Code != http.StatusForbidden {
			t.Fatalf("quick list outside: %d %s", w.Code, w.Body)
		}
	}
	if w := e.do(http.MethodGet, query("/api/files/search", root)+"&mode=content&q=x", nil, bearer); w.Code != http.StatusBadRequest {
		t.Fatalf("short search: %d", w.Code)
	}
	if w := e.do(http.MethodGet, query("/api/files/search", root)+"&mode=other&q=x", nil, bearer); w.Code != http.StatusBadRequest {
		t.Fatalf("unknown mode: %d", w.Code)
	}
}

func searchTestScope(t *testing.T) (workspace.Workspace, workspace.Resolved) {
	t.Helper()
	dir := t.TempDir()
	ws := workspace.Workspace{Roots: []workspace.Root{{Path: dir}}}
	root, err := ws.Resolve(dir)
	if err != nil {
		t.Fatal(err)
	}
	return ws, root
}

// The header peek of a binary file reads real bytes; those reads must draw on
// the shared budget, otherwise a directory of small binaries bypasses it.
func TestFileSearchBinaryReadsConsumeBudget(t *testing.T) {
	ws, root := searchTestScope(t)
	const files = 17000
	data := make([]byte, 4096) // NUL bytes: every file is skipped after the peek
	for i := 0; i < files; i++ {
		if err := os.WriteFile(filepath.Join(root.Path, fmt.Sprintf("binary-%05d.bin", i)), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	start := time.Now()
	out, err := searchWorkspaceFiles(context.Background(), ws, root, "needle", "content")
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Items) != 0 {
		t.Fatalf("binary files produced %d hits", len(out.Items))
	}
	if !out.Truncated {
		t.Fatalf("read %d binary files (%d bytes, more than the 64 MiB budget) without reporting truncated", files, files*len(data))
	}
	t.Logf("stopped at the 64 MiB budget after %s", time.Since(start))
}

// A file at the 2 MiB limit can be a single line without a trailing newline.
// The scanner needs one byte of headroom past the line to observe EOF instead
// of failing with token too long.
func TestFileSearchFindsLineAtSizeLimit(t *testing.T) {
	ws, root := searchTestScope(t)
	const needle = "needle"
	text := strings.Repeat("x", (2<<20)-len(needle)) + needle
	if err := os.WriteFile(filepath.Join(root.Path, "minified.js"), []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
	out, err := searchWorkspaceFiles(context.Background(), ws, root, needle, "content")
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Items) != 1 {
		t.Fatalf("2 MiB single-line match: hits=%d truncated=%v, want 1 hit", len(out.Items), out.Truncated)
	}
	hit := out.Items[0]
	if hit.Line != 1 || !strings.Contains(hit.Text, needle) || len([]rune(hit.Text)) > 300 {
		t.Fatalf("snippet: %+v", hit)
	}
}

// filepath.WalkDir reads and sorts a whole directory before its first
// callback, so a cancelled search could still block on a huge single
// directory. The batched walk must stop between batches once ctx is done.
func TestFileSearchHugeDirectoryStopsOnCancel(t *testing.T) {
	ws, root := searchTestScope(t)
	const files = 60000
	for i := 0; i < files; i++ {
		f, err := os.OpenFile(filepath.Join(root.Path, fmt.Sprintf("entry-%05d", i)), os.O_CREATE|os.O_WRONLY, 0600)
		if err != nil {
			t.Fatal(err)
		}
		f.Close()
	}
	// Baseline on the same machine: reading every directory entry once is the
	// work a cancelled search must not be forced to finish. Read entries
	// directly so the sort done by os.ReadDir/WalkDir does not inflate it.
	fullStart := time.Now()
	dirf, err := os.Open(root.Path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := dirf.ReadDir(-1); err != nil {
		t.Fatal(err)
	}
	dirf.Close()
	full := time.Since(fullStart)

	ctx, cancel := context.WithCancel(context.Background())
	timer := time.AfterFunc(time.Millisecond, cancel)
	defer timer.Stop()
	defer cancel()
	start := time.Now()
	out, err := searchWorkspaceFiles(ctx, ws, root, "no-such-file", "name")
	elapsed := time.Since(start)
	if err != nil {
		t.Fatal(err)
	}
	if !out.Truncated {
		t.Fatalf("cancelled search over %d entries did not report truncated", files)
	}
	if elapsed >= full/2 {
		t.Fatalf("cancelled search over one %d-entry directory took %s; enumerating the whole directory alone takes %s", files, elapsed, full)
	}
	t.Logf("cancelled search returned in %s; full enumeration takes %s", elapsed, full)
}

// Hits arrive in readdir/batch order; the response must be sorted by path so
// an identical search does not reshuffle the panel between runs.
func TestFileSearchResultsAreSortedByPath(t *testing.T) {
	ws, root := searchTestScope(t)
	// Created in deliberately scrambled order, with hashed-looking names so the
	// filesystem's readdir order is very unlikely to already be lexical.
	names := []string{
		"q7f.txt", "a2c.txt", "z9m.txt", "b4d.txt", "m8k.txt",
		"c1e.txt", "n6h.txt", "d3f.txt", "y5j.txt", "e0g.txt",
		filepath.Join("sub", "k2.txt"), filepath.Join("sub", "a9.txt"),
	}
	for _, name := range names {
		p := filepath.Join(root.Path, name)
		if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("needle first\nfiller\nneedle second\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	check := func(mode, query string, want int) {
		t.Helper()
		out, err := searchWorkspaceFiles(context.Background(), ws, root, query, mode)
		if err != nil {
			t.Fatal(err)
		}
		if len(out.Items) != want {
			t.Fatalf("%s search: hits=%d, want %d", mode, len(out.Items), want)
		}
		if !sort.SliceIsSorted(out.Items, func(i, j int) bool {
			a, b := out.Items[i], out.Items[j]
			if a.Path != b.Path {
				return a.Path < b.Path
			}
			return a.Line < b.Line
		}) {
			got := make([]string, len(out.Items))
			for i, it := range out.Items {
				got[i] = fmt.Sprintf("%s:%d", it.Path, it.Line)
			}
			t.Fatalf("%s search results are not sorted: %v", mode, got)
		}
	}
	check("name", "txt", len(names))
	check("content", "needle", 2*len(names))
}

func TestWorkspaceExplorerRelativePaths(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	root := sessionRoot(t, e, "relative-files")
	ws := e.workspace(root)
	write(t, filepath.Join(root, "src", "needle.txt"), "needle content\n")
	outside := t.TempDir()
	write(t, filepath.Join(outside, "needle.txt"), "secret\n")
	if err := os.Symlink(outside, filepath.Join(root, "escape")); err != nil {
		t.Fatal(err)
	}
	for _, route := range []string{"tree", "search"} {
		for _, path := range []string{"", ".", "src", filepath.Join(root, "src")} {
			t.Run(route+"/"+path, func(t *testing.T) {
				q := url.Values{"ws": {ws}, "mode": {"name"}, "q": {"needle"}}
				if path != "" {
					q.Set("path", path)
				}
				w := e.do("GET", "/api/files/"+route+"?"+q.Encode(), nil, bearer)
				if w.Code != http.StatusOK {
					t.Fatalf("%d %s", w.Code, w.Body)
				}
				if !strings.Contains(w.Body.String(), "needle.txt") && !(route == "tree" && (path == "" || path == ".")) {
					t.Fatalf("missing entry: %s", w.Body)
				}
			})
		}
		for _, path := range []string{"..", "../outside", "escape", outside} {
			q := url.Values{"ws": {ws}, "path": {path}, "mode": {"name"}, "q": {"needle"}}
			if w := e.do("GET", "/api/files/"+route+"?"+q.Encode(), nil, bearer); w.Code != http.StatusForbidden {
				t.Errorf("%s outside %q: %d %s", route, path, w.Code, w.Body)
			}
		}
	}
}

// Quick Open has its own, much larger item cap than a name search: the page
// ranks the whole bounded list locally. The walk stops exactly at the cap and
// reports truncated, and the response is a stable path order.
func TestFileSearchQuickListCap(t *testing.T) {
	ws, root := searchTestScope(t)
	const files = 40
	for i := 0; i < files; i++ {
		if err := os.WriteFile(filepath.Join(root.Path, fmt.Sprintf("f-%03d.txt", i)), []byte("x"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	st, err := searchWorkspaceFilesCapped(context.Background(), ws, root, "", "quick", 10, quickMaxVisited)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Items) != 10 || !st.Truncated {
		t.Fatalf("quick cap: items=%d truncated=%v, want 10 and truncated", len(st.Items), st.Truncated)
	}
	if !sort.SliceIsSorted(st.Items, func(i, j int) bool { return st.Items[i].Path < st.Items[j].Path }) {
		t.Fatalf("quick list is not sorted by path")
	}
}

// The bounded list is cached per workspace root: an Agent's new file appears
// on an explicit refresh, not between every keystroke of one Quick Open.
func TestQuickFileListCacheAndRefresh(t *testing.T) {
	ws, root := searchTestScope(t)
	first := filepath.Join(root.Path, "a.txt")
	if err := os.WriteFile(first, []byte("a"), 0600); err != nil {
		t.Fatal(err)
	}
	s := &Server{}
	out, err := s.quickFileList(context.Background(), ws, root, false)
	if err != nil || len(out.Items) != 1 {
		t.Fatalf("first list: %+v %v", out, err)
	}
	second := filepath.Join(root.Path, "b.txt")
	if err := os.WriteFile(second, []byte("b"), 0600); err != nil {
		t.Fatal(err)
	}
	out, err = s.quickFileList(context.Background(), ws, root, false)
	if err != nil || len(out.Items) != 1 {
		t.Fatalf("cached list: %+v %v, want the cached single file", out, err)
	}
	// Still cached after 1m under 5m quickCacheTTL; explicit refresh=true bypasses it.
	s.quickFiles.mu.Lock()
	for k, ent := range s.quickFiles.entries {
		ent.at = time.Now().Add(-time.Minute)
		s.quickFiles.entries[k] = ent
	}
	s.quickFiles.mu.Unlock()
	out, err = s.quickFileList(context.Background(), ws, root, false)
	if err != nil || len(out.Items) != 1 {
		t.Fatalf("cached list at 1m: %+v %v, want the cached single file under 5m TTL", out, err)
	}
	out, err = s.quickFileList(context.Background(), ws, root, true)
	if err != nil || len(out.Items) != 2 {
		t.Fatalf("refreshed list: %+v %v, want both files", out, err)
	}
	// Past 5m quickCacheTTL, non-refresh call reloads without evicting unrelated entries at capacity.
	third := filepath.Join(root.Path, "c.txt")
	if err := os.WriteFile(third, []byte("c"), 0600); err != nil {
		t.Fatal(err)
	}
	s.quickFiles.mu.Lock()
	for k, ent := range s.quickFiles.entries {
		ent.at = time.Now().Add(-quickCacheTTL - time.Second)
		s.quickFiles.entries[k] = ent
	}
	for i := len(s.quickFiles.entries); i < quickCacheRoots; i++ {
		s.quickFiles.entries[fmt.Sprintf("other-%d", i)] = quickListEntry{at: time.Now().Add(-time.Hour)}
	}
	s.quickFiles.mu.Unlock()
	out, err = s.quickFileList(context.Background(), ws, root, false)
	if err != nil || len(out.Items) != 3 {
		t.Fatalf("expired list: %+v %v, want all 3 files", out, err)
	}
	s.quickFiles.mu.Lock()
	gotEntries := len(s.quickFiles.entries)
	s.quickFiles.mu.Unlock()
	if gotEntries != quickCacheRoots {
		t.Fatalf("refreshing existing root at cap evicted unrelated entry: len=%d want %d", gotEntries, quickCacheRoots)
	}
}

func TestSearchSkipsBinaryWithLateNUL(t *testing.T) {
	ws, root := searchTestScope(t)
	// Place a NUL byte between offsets 4096 and 8191 (past bufio's default 4 KiB
	// buffer) alongside a matching keyword so binary detection must inspect 8 KiB.
	buf := append([]byte("needle-hit\n"), make([]byte, 5000)...)
	for i := 11; i < len(buf); i++ {
		buf[i] = 'a'
	}
	buf[5000] = 0
	if err := os.WriteFile(filepath.Join(root.Path, "late-nul.bin"), buf, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root.Path, "plain.txt"), []byte("needle-hit\n"), 0600); err != nil {
		t.Fatal(err)
	}
	out, err := searchWorkspaceFiles(context.Background(), ws, root, "needle-hit", "content")
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Items) != 1 || filepath.Base(out.Items[0].Path) != "plain.txt" {
		t.Fatalf("expected only plain.txt (skipping late-nul.bin), got %+v", out.Items)
	}
}

func TestQuickFileListGitRespectsGitignoreAndFiltersNonRegular(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	ws, root := searchTestScope(t)
	runGit := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = root.Real
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com", "GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com")
		b, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, b)
		}
		return strings.TrimSpace(string(b))
	}
	runGit("init", "-q")
	write := func(rel, content string) {
		t.Helper()
		p := filepath.Join(root.Real, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(".gitignore", "target/\n.venv/\ncustom-ignored/\n")
	write("README.md", "hello\n")
	write("src/main.go", "package main\n")
	write("skipped.go", "package skip\n")
	write("notes.txt", "untracked regular\n")
	for i := 0; i < 60; i++ {
		write(fmt.Sprintf("target/obj-%03d.o", i), "bin")
		write(fmt.Sprintf(".venv/lib/pkg-%03d.py", i), "py")
		write(fmt.Sprintf("custom-ignored/f-%03d.txt", i), "ign")
	}
	if err := os.Symlink("README.md", filepath.Join(root.Real, "tracked_link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("README.md", filepath.Join(root.Real, "untracked_link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("src", filepath.Join(root.Real, "dir_link")); err != nil {
		t.Fatal(err)
	}
	runGit("add", ".gitignore", "README.md", "src/main.go", "skipped.go", "tracked_link")
	runGit("commit", "-qm", "init")
	head := runGit("rev-parse", "HEAD")
	// Add a gitlink (160000) and mark skipped.go as skip-worktree (S).
	runGit("update-index", "--add", "--cacheinfo", "160000,"+head+",submod")
	runGit("update-index", "--skip-worktree", "skipped.go")
	if err := os.Remove(filepath.Join(root.Real, "skipped.go")); err != nil {
		t.Fatal(err)
	}

	out, err := searchWorkspaceFilesMode(context.Background(), ws, root, "", "quick")
	if err != nil {
		t.Fatal(err)
	}
	if out.Truncated {
		t.Fatalf("unexpected truncation: %+v", out)
	}
	got := make([]string, len(out.Items))
	for i, it := range out.Items {
		rel, err := filepath.Rel(root.Path, it.Path)
		if err != nil {
			t.Fatal(err)
		}
		got[i] = filepath.ToSlash(rel)
	}
	want := []string{".gitignore", "README.md", "notes.txt", "src/main.go"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("git quick list: got %v, want %v", got, want)
	}

	capped, err := searchWorkspaceFilesCapped(context.Background(), ws, root, "", "quick", 2, quickMaxVisited)
	if err != nil {
		t.Fatal(err)
	}
	if len(capped.Items) != 2 || !capped.Truncated {
		t.Fatalf("git quick cap: items=%d truncated=%v, want 2 and truncated", len(capped.Items), capped.Truncated)
	}
	if !sort.SliceIsSorted(capped.Items, func(i, j int) bool { return capped.Items[i].Path < capped.Items[j].Path }) {
		t.Fatalf("git quick capped list not sorted: %+v", capped.Items)
	}
}

func TestQuickFileListNonGitSkipsExpandedBuildDirs(t *testing.T) {
	ws, root := searchTestScope(t)
	write := func(rel string) {
		t.Helper()
		p := filepath.Join(root.Real, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("src/app.go")
	for _, dir := range []string{"target", "dist", "build", "vendor", ".venv", "venv", "__pycache__"} {
		write(dir + "/ignored.txt")
	}
	out, err := searchWorkspaceFilesMode(context.Background(), ws, root, "", "quick")
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Items) != 1 || filepath.Base(out.Items[0].Path) != "app.go" {
		t.Fatalf("non-git quick list should skip expanded build dirs, got %+v", out.Items)
	}
}

func TestSearchContentExpandingUnicodeAndLongASCIISnippets(t *testing.T) {
	ws, root := searchTestScope(t)
	// 180 Turkish dotted I ('İ', U+0130) runes expand under strings.ToLower
	// ("i̇", 2 runes each) and used to slice past len(runes), panicking.
	expanding := strings.Repeat("İ", 180) + "TARGET_MARKER" + strings.Repeat("尾", 220) + "\n"
	longASCII := strings.Repeat("a", 500) + "Target_Marker" + strings.Repeat("b", 500) + "\n"
	if err := os.WriteFile(filepath.Join(root.Real, "unicode.txt"), []byte(expanding), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root.Real, "ascii.txt"), []byte(longASCII), 0600); err != nil {
		t.Fatal(err)
	}
	out, err := searchWorkspaceFilesMode(context.Background(), ws, root, "target_marker", "content")
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Items) != 2 {
		t.Fatalf("expected 2 content hits, got %+v", out.Items)
	}
	for _, it := range out.Items {
		if !strings.Contains(strings.ToLower(it.Text), "target_marker") {
			t.Fatalf("snippet missing target_marker: %+v", it)
		}
		if n := len([]rune(it.Text)); n > 300 {
			t.Fatalf("snippet exceeded 300 runes (%d): %q", n, it.Text)
		}
	}
}
