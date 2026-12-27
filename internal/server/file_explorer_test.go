package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"loom/internal/events"
	"loom/internal/workspace"
)

func BenchmarkExplorerRefresh(b *testing.B) {
	if _, err := exec.LookPath("git"); err != nil {
		b.Skip("git not installed")
	}
	b.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	b.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	b.Setenv("XDG_CONFIG_HOME", b.TempDir())
	root := b.TempDir()
	const total, atRoot = 18000, 1600
	for i := 0; i < total; i++ {
		dir := root
		if i >= atRoot {
			dir = filepath.Join(root, fmt.Sprintf("pkg-%02d", i%64), "internal", "source")
			if err := os.MkdirAll(dir, 0700); err != nil {
				b.Fatal(err)
			}
		}
		name := fmt.Sprintf("Generated-Implementation-%05d.go", (i*7919)%total)
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0600); err != nil {
			b.Fatal(err)
		}
	}
	store := workspace.OpenAt(filepath.Join(b.TempDir(), "workspaces.json"))
	_, ws := createTestProject(b, store, "benchmark", root)
	s := &Server{WS: store}
	params := "?" + url.Values{"ws": {ws.ID}, "path": {root}}.Encode()
	run := func(name, target string, handler http.HandlerFunc, want int) {
		b.Run(name, func(b *testing.B) {
			req := httptest.NewRequest(http.MethodGet, target, nil)
			first := httptest.NewRecorder()
			handler(first, req)
			var result explorerResult
			if first.Code != http.StatusOK {
				b.Fatalf("status %d: %s", first.Code, first.Body)
			}
			if err := json.Unmarshal(first.Body.Bytes(), &result); err != nil {
				b.Fatal(err)
			}
			if len(result.Items) != want || result.Truncated {
				b.Fatalf("items=%d truncated=%v, want %d items", len(result.Items), result.Truncated, want)
			}
			b.ReportAllocs()
			for b.Loop() {
				rec := httptest.NewRecorder()
				rec.Body = nil
				handler(rec, req)
				if rec.Code != http.StatusOK {
					b.Fatalf("status %d", rec.Code)
				}
			}
		})
	}
	quick := "/api/files/search" + params + "&mode=quick"
	run("Tree", "/api/files/tree"+params, s.fileTree, atRoot+64)
	run("QuickWalk", quick+"&refresh=1", s.fileSearch, total)
	run("NameMiss", "/api/files/search"+params+"&mode=name&q=absent", s.fileSearch, 0)
	git(b, root, "init", "-q", "--template=")
	git(b, root, "add", "--", "pkg-*")
	// This extra file distinguishes Git's listing from a filesystem fallback.
	if err := os.MkdirAll(filepath.Join(root, ".git", "info"), 0700); err != nil {
		b.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".git", "info", "exclude"), []byte("git-only-ignored.txt\n"), 0600); err != nil {
		b.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "git-only-ignored.txt"), nil, 0600); err != nil {
		b.Fatal(err)
	}
	run("QuickGit", quick+"&refresh=1", s.fileSearch, total)
	run("QuickCached", quick, s.fileSearch, total)
}

// File explorer requests need a workspace store and the API routes. The
// in-process HTTP fixture can exercise both without a terminal daemon.
func newExplorerEnv(t *testing.T) (*env, string, string) {
	t.Helper()
	root := t.TempDir()
	store := workspace.OpenAt(filepath.Join(t.TempDir(), "workspaces.json"))
	_, ws := createTestProject(t, store, "files", root)
	s := &Server{Token: testToken, WS: store, static: &staticFiles{}, events: events.New()}
	return &env{t: t, s: s, host: "127.0.0.1"}, root, ws.ID
}

func TestWorkspaceExplorerFoldOrderMatchesLowercase(t *testing.T) {
	names := []string{
		"", "A", "a", "A.", "Z", "aZb", "aK", "Ak", "aKb", "AkC",
		"a中文", "aß", "Å", "å", "İ", "i", "İz", "iY", "😀",
	}
	for _, a := range names {
		for _, b := range names {
			if lessFoldStrings(a, b) != (strings.ToLower(a) < strings.ToLower(b)) {
				t.Errorf("folded comparison of %q and %q disagrees with lowercase order", a, b)
			}
		}
	}
}

func TestWorkspaceExplorerTreeAndSearch(t *testing.T) {
	e, root, ws := newExplorerEnv(t)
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
	checkTree := func(want ...string) []explorerEntry {
		t.Helper()
		var tree explorerResult
		e.api(http.MethodGet, query("/api/files/tree", root), nil, &tree)
		if len(tree.Items) != len(want) {
			t.Fatalf("tree: %+v, want %v", tree.Items, want)
		}
		for i, item := range tree.Items {
			if item.Name != want[i] {
				t.Fatalf("tree order: %+v, want %v", tree.Items, want)
			}
		}
		return tree.Items
	}
	// The tree keeps its own ordering: directories first, then files, each
	// group sorted case-insensitively by name.
	checkTree(".claude", "docs", "node_modules", "binary.dat", "code.go")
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
	checkQuick := func(params string, want ...string) {
		t.Helper()
		var quick explorerResult
		e.api(http.MethodGet, query("/api/files/search", root)+"&mode=quick"+params, nil, &quick)
		if quick.Truncated || len(quick.Items) != len(want) {
			t.Fatalf("quick list: %+v, want %v", quick, want)
		}
		for i, item := range quick.Items {
			path := filepath.Join(root, filepath.FromSlash(want[i]))
			if item.Dir || item.Name == "" || item.Path != path {
				t.Fatalf("quick entry %d: %+v, want file at %s", i, item, path)
			}
		}
	}
	checkQuick("", ".claude/config.json", "binary.dat", "code.go", "docs/中文说明.md")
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

	if err := os.Remove(filepath.Join(root, "code.go")); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(root, "A-notes.txt"), "new\n")
	write(t, filepath.Join(root, "Keys.txt"), "unicode case fold\n")
	write(t, filepath.Join(root, "Nord.txt"), "new\n")
	const resized = "overwritten with a different size\n"
	write(t, filepath.Join(root, "binary.dat"), resized)
	for _, item := range checkTree(".claude", "docs", "node_modules", "A-notes.txt", "binary.dat", "Keys.txt", "Nord.txt") {
		if item.Name == "binary.dat" && item.Size != int64(len(resized)) {
			t.Errorf("refreshed size = %d, want %d", item.Size, len(resized))
		}
	}
	checkQuick("&refresh=1", ".claude/config.json", "A-notes.txt", "Nord.txt", "binary.dat", "docs/中文说明.md", "Keys.txt")
}

func searchTestScope(t testing.TB) (workspace.Workspace, workspace.Resolved) {
	t.Helper()
	dir := t.TempDir()
	ws := workspace.Workspace{Roots: []workspace.Root{{Path: dir}}}
	root, err := ws.Resolve(dir)
	if err != nil {
		t.Fatal(err)
	}
	return ws, root
}

func BenchmarkSearchChineseContent(b *testing.B) {
	ws, root := searchTestScope(b)
	src := strings.Repeat("// 中文内容 Abcd 业务说明 例子\n", 32000) + "/*中文😀*/读取资料()\n"
	if err := os.WriteFile(filepath.Join(root.Real, "入口.go"), []byte(src), 0600); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		out, err := searchWorkspaceFiles(b.Context(), ws, root, "读取资料", "content")
		if err != nil || out.Truncated || len(out.Items) != 1 || out.Items[0].Line != 32001 || out.Items[0].Column != 9 {
			b.Fatalf("content: %+v, %v", out, err)
		}
	}
}

func TestFileSearchChineseColumns(t *testing.T) {
	ws, root := searchTestScope(t)
	write(t, filepath.Join(root.Path, "报告.txt"), "K😀中文K\r\n\xff资料\n")
	for _, tc := range []struct {
		query        string
		line, column int
	}{
		{"中文", 1, 4},
		{"中文k", 1, 4},
		{"资料", 2, 2},
		{"�资料", 2, 1},
	} {
		out, err := searchWorkspaceFiles(t.Context(), ws, root, tc.query, "content")
		if err != nil || len(out.Items) != 1 || out.Items[0].Line != tc.line || out.Items[0].Column != tc.column || out.Items[0].MatchFrom != tc.column-1 {
			t.Errorf("%q: %+v, %v", tc.query, out, err)
		}
	}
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
	needle := strings.Repeat("n", 256)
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
	before := searchWindowRunes - len(needle)
	if hit.Line != 1 || hit.Column != len(text)-len(needle)+1 || hit.MatchFrom != before || hit.Text != strings.Repeat("x", before)+needle {
		t.Fatalf("snippet: %+v", hit)
	}
}

func TestFileSearchContentPositions(t *testing.T) {
	e, root, ws := newNavigationEnv(t)
	decl := filepath.Join(root, "a", "same.ts")
	caller := filepath.Join(root, "b", "same.ts")
	write(t, decl, "// header\r\n\r\nfunction Needle() {}\r\nNeedle(); Needle()")
	// Split the emoji across the scanner's initial 64 KiB buffer. Lowercasing
	// K changes its byte width, so the folded offset cannot index the source.
	prefix := "/*" + strings.Repeat("x", (64<<10)-4)
	src := prefix + "😀K*/Needle()\r\n"
	write(t, caller, src)

	var out explorerResult
	e.api("GET", "/api/files/search?ws="+ws+"&mode=content&q=needle", nil, &out)
	want := []explorerEntry{
		{Name: "same.ts", Path: decl, Line: 3, Column: 10, MatchFrom: 9, Text: "function Needle() {}"},
		{Name: "same.ts", Path: decl, Line: 4, Column: 1, Text: "Needle(); Needle()"},
		{Name: "same.ts", Path: caller, Line: 1, Column: len(prefix) + 6, MatchFrom: 121, Text: strings.Repeat("x", 116) + "😀K*/Needle()"},
	}
	if out.Truncated || !slices.Equal(out.Items, want) {
		t.Fatalf("content positions: got %+v, want %+v", out, want)
	}
	hit := out.Items[2]
	cursor := fmt.Sprintf("&path=%s&line=%d&column=%d", url.QueryEscape(hit.Path), hit.Line, hit.Column)
	var defs indexMatches
	e.api("POST", "/api/index/definition?ws="+ws+cursor, map[string]string{"text": src}, &defs)
	if len(defs.Matches) != 1 || defs.Matches[0].Path != decl || defs.Matches[0].Line != 3 || defs.Matches[0].Column != 10 {
		t.Fatalf("definition from content hit: %+v", defs)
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
	e, root, ws := newExplorerEnv(t)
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

func TestExplorerReferencesThroughParent(t *testing.T) {
	e, root, _ := newExplorerEnv(t)
	peer := t.TempDir()
	write(t, filepath.Join(root, "pkg", "wrong.go"), "Name")
	write(t, filepath.Join(peer, "pkg", "sub", "use.go"), "name Name2 _Name $Name 文Name Name\u0301\n😀 Name()\n")
	if err := os.Symlink(filepath.Join(peer, "pkg"), filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	_, ws := createTestProject(t, e.s.WS, "pair", root, peer)
	query := "?ws=" + ws.ID + "&path=link/../pkg"
	var tree explorerResult
	e.api("GET", "/api/files/tree"+query, nil, &tree)
	if len(tree.Items) != 1 || tree.Items[0].Name != "sub" {
		t.Fatalf("tree followed lexical parent: %+v", tree)
	}
	var browse struct{ Entries []browseEntry }
	e.api("GET", "/api/browse?path="+url.QueryEscape(root+"/link/../pkg"), nil, &browse)
	if len(browse.Entries) != 1 || browse.Entries[0].Path != tree.Items[0].Path {
		t.Errorf("browse and tree disagree: %+v, %+v", browse, tree)
	}
	var hits explorerResult
	e.api("GET", "/api/files/search"+query+"&mode=references&q=Name", nil, &hits)
	if len(hits.Items) != 1 || hits.Items[0].Name != "use.go" || hits.Items[0].Line != 2 || hits.Items[0].Column != 4 || hits.Items[0].Text != "😀 Name()" {
		t.Errorf("whole identifier: %+v", hits)
	}
	if w := e.do("GET", "/api/files/search?ws="+ws.ID+"&path=%zz&mode=references&q=Name", nil, bearer); w.Code != 400 {
		t.Errorf("malformed search path fell back to the first root: %d %s", w.Code, w.Body)
	}
	for _, q := range []string{"1x", "x.y", "x y", "\u200d取", "·l"} {
		if w := e.do("GET", "/api/files/search"+query+"&mode=references&q="+url.QueryEscape(q), nil, bearer); w.Code != 400 {
			t.Errorf("invalid identifier %q: %d", q, w.Code)
		}
	}
}

func TestReferenceSearchSameLine(t *testing.T) {
	e, root, _ := newExplorerEnv(t)
	peer := t.TempDir()
	alias := filepath.Join(t.TempDir(), "仓库 别名")
	if err := os.Symlink(peer, alias); err != nil {
		t.Fatal(err)
	}
	_, ws := createTestProject(t, e.s.WS, "pair", root, alias)
	const file = "源码/同 名.ts"
	const line = "// 😀 $读_𐐀 + $读_𐐀"
	write(t, filepath.Join(root, file), "function $读_𐐀() {}")
	write(t, filepath.Join(peer, file), "// _$读_𐐀 $$读_𐐀 $读_𐐀后 $读_𐐀\u0301\n"+line)
	q := url.Values{"ws": {ws.ID}, "path": {alias}, "mode": {"references"}, "q": {"$读_𐐀"}}
	var out explorerResult
	e.api("GET", "/api/files/search?"+q.Encode(), nil, &out)
	if out.Truncated || len(out.Items) != 2 {
		t.Fatalf("same-line references: %+v", out)
	}
	for i, column := range []int{7, 15} {
		hit := out.Items[i]
		if hit.Path != filepath.Join(alias, file) || hit.Line != 2 || hit.Column != column || hit.MatchFrom != column-1 || hit.Text != line {
			t.Errorf("reference %d: %+v, want column %d", i, hit, column)
		}
	}
}

func TestReferenceSnippetColumn(t *testing.T) {
	e, root, ws := newExplorerEnv(t)
	prefix := strings.Repeat("😀", searchBeforeRunes+25)
	write(t, filepath.Join(root, "long.ts"), prefix+" Name();")
	var out explorerResult
	e.api("GET", "/api/files/search?ws="+ws+"&mode=references&q=Name", nil, &out)
	if len(out.Items) != 1 {
		t.Fatalf("matches: %+v", out.Items)
	}
	hit := out.Items[0]
	if hit.Column != 2*(searchBeforeRunes+25)+2 || hit.MatchFrom != 2*(searchBeforeRunes-1)+1 {
		t.Fatalf("incorrect file column or snippet offset: %+v", hit)
	}
}

func TestReferenceSearchHitLimits(t *testing.T) {
	e, root, ws := newExplorerEnv(t)
	check := func(want int, truncated bool) {
		t.Helper()
		var out explorerResult
		e.api("GET", "/api/files/search?ws="+ws+"&mode=references&q=Hit", nil, &out)
		if len(out.Items) != want || out.Truncated != truncated {
			t.Errorf("got %d references, truncated=%t, want %d, %t", len(out.Items), out.Truncated, want, truncated)
		}
	}
	file := filepath.Join(root, "use.ts")
	write(t, file, strings.Repeat("Hit\n", searchMaxFileHits))
	check(searchMaxFileHits, false)
	write(t, file, strings.Repeat("Hit ", searchMaxFileHits+1))
	write(t, filepath.Join(root, "other.ts"), "Hit")
	check(searchMaxFileHits+1, true)

	write(t, file, "Hit")
	for i := 2; i < searchMaxHits; i++ {
		write(t, filepath.Join(root, fmt.Sprintf("%d.ts", i)), "Hit")
	}
	check(searchMaxHits, false)
	write(t, filepath.Join(root, "extra.ts"), "Hit")
	check(searchMaxHits, true)
}

func TestReferenceSearchByteLimit(t *testing.T) {
	ws, root := searchTestScope(t)
	write(t, filepath.Join(root.Path, "use.txt"), "x\nxSuffix\n")
	// The budget cuts off after the x in xSuffix. Only the first x is a hit.
	st := searchState{
		ctx: t.Context(), ws: ws, root: root, mode: "references", needleBytes: []byte("x"),
		maxItems: searchMaxHits, maxVisited: searchMaxEntries, bytesRead: searchMaxBytes - 3,
	}
	if err := st.walk(); err != nil || !st.out.Truncated || len(st.out.Items) != 1 || st.out.Items[0].Line != 1 {
		t.Fatalf("partial token at byte limit: %+v, %v", st.out, err)
	}
}

func TestReferenceSearchLongIdentifier(t *testing.T) {
	e, root, ws := newExplorerEnv(t)
	name := strings.Repeat("长", 256)
	write(t, filepath.Join(root, "use.ts"), strings.Repeat("😀", 150)+name+"()")
	target := "/api/files/search?ws=" + ws + "&mode=references&q=" + url.QueryEscape(name)
	var out explorerResult
	e.api("GET", target, nil, &out)
	// The preview stays within 300 runes and retains the complete name.
	if len(out.Items) != 1 || out.Items[0].Column != 301 || out.Items[0].Text != strings.Repeat("😀", 44)+name {
		t.Fatalf("long reference: %+v", out)
	}
	if w := e.do("GET", target+"x", nil, bearer); w.Code != 400 {
		t.Errorf("oversized reference: HTTP %d", w.Code)
	}
}

func TestFileSearchKeepsWorkspacePathUnderSymlink(t *testing.T) {
	ws, root := searchTestScope(t)
	rel := filepath.Join("Sources", "nested", "entry.txt")
	write(t, filepath.Join(root.Real, rel), "needle\n")
	link := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(root.Real, link); err != nil {
		t.Fatal(err)
	}
	alias, err := ws.Resolve(link)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ mode, query string }{
		{"name", filepath.Join("sources", "nested")}, {"content", "needle"}, {"references", "needle"}, {"quick", ""},
	} {
		out, err := searchWorkspaceFiles(context.Background(), ws, alias, tc.query, tc.mode)
		wantPath := filepath.Join(link, rel)
		if err != nil || out.Truncated || len(out.Items) != 1 || out.Items[0].Path != wantPath {
			t.Errorf("%s: %+v, %v, want %s", tc.mode, out, err, wantPath)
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
	s := &Server{}
	check := func(refresh bool, want int) {
		t.Helper()
		info, err := os.Stat(root.Real)
		if err != nil {
			t.Fatal(err)
		}
		list, err := s.quickFileList(t.Context(), ws, root, info, refresh)
		var out explorerResult
		if err == nil {
			err = json.Unmarshal(list.body, &out)
		}
		if err != nil || out.Truncated || len(out.Items) != want {
			t.Fatalf("quick list (refresh=%t): %+v %v, want %d files", refresh, out, err, want)
		}
	}
	write(t, filepath.Join(root.Path, "a.txt"), "a")
	check(false, 1)
	write(t, filepath.Join(root.Path, "b.txt"), "b")
	check(false, 1)

	// Within the TTL, only an explicit refresh sees the addition.
	ttl, capacity := effectiveQuickCacheTTL(), effectiveQuickCacheRoots()
	s.quickFiles.mu.Lock()
	for k, ent := range s.quickFiles.entries {
		ent.at = time.Now().Add(-ttl / 2)
		s.quickFiles.entries[k] = ent
	}
	s.quickFiles.mu.Unlock()
	check(false, 1)
	check(true, 2)

	// Replacing an expired entry at capacity must not evict another root.
	write(t, filepath.Join(root.Path, "c.txt"), "c")
	s.quickFiles.mu.Lock()
	for k, ent := range s.quickFiles.entries {
		ent.at = time.Now().Add(-ttl - time.Second)
		s.quickFiles.entries[k] = ent
	}
	for i := len(s.quickFiles.entries); i < capacity; i++ {
		s.quickFiles.entries[fmt.Sprintf("other-%d", i)] = quickListEntry{at: time.Now().Add(-time.Hour)}
	}
	s.quickFiles.mu.Unlock()
	check(false, 3)
	s.quickFiles.mu.Lock()
	gotEntries := len(s.quickFiles.entries)
	s.quickFiles.mu.Unlock()
	if gotEntries != capacity {
		t.Fatalf("refreshing existing root at cap evicted unrelated entry: len=%d want %d", gotEntries, capacity)
	}
}

func TestQuickFileListLateWalkKeepsRefresh(t *testing.T) {
	var cache quickListCache
	now := time.Now()
	late := quickListEntry{started: now.Add(-2 * time.Second)}
	fresh := []byte("new.go")
	cache.store("root", quickListEntry{started: now.Add(-time.Second), body: fresh})
	// The earlier walk saw an empty directory and finished last.
	got := cache.store("root", late)
	cached := cache.entries["root"]
	if string(got.body) != "new.go" || string(cached.body) != "new.go" {
		t.Fatalf("late walk lost the new file: returned %+v, cached %+v", got, cached)
	}
	// Switching roots can evict the refresh while another old walk is still running.
	for i := range effectiveQuickCacheRoots() {
		cache.store(fmt.Sprint(i), quickListEntry{started: now})
	}
	cache.store("root", late)
	if _, ok := cache.entries["root"]; ok {
		t.Fatal("late walk repopulated the cache after the refresh was evicted")
	}
}

func TestQuickFileListConditionalRefresh(t *testing.T) {
	e, root, ws := newExplorerEnv(t)
	path := "/api/files/search?mode=quick&ws=" + ws
	write(t, filepath.Join(root, "first.txt"), "one")
	first := e.do("GET", path, nil, bearer)
	tag := first.Header().Get("ETag")
	if first.Code != 200 || tag == "" || !strings.Contains(first.Body.String(), "first.txt") {
		t.Fatalf("first list: %d %q %s", first.Code, tag, first.Body)
	}
	check := func(r *http.Request) { r.Header.Set("If-None-Match", tag) }
	for _, suffix := range []string{"", "&refresh=1"} {
		r := e.do("GET", path+suffix, nil, bearer, check)
		if r.Code != 304 || r.Body.Len() != 0 || r.Header().Get("ETag") != tag {
			t.Fatalf("unchanged %q: %d %v", suffix, r.Code, r.Header())
		}
	}
	write(t, filepath.Join(root, "second.txt"), "two")
	next := e.do("GET", path+"&refresh=1", nil, bearer, check)
	if next.Code != 200 || next.Header().Get("ETag") == tag || !strings.Contains(next.Body.String(), "second.txt") {
		t.Fatalf("refresh: %d %v %s", next.Code, next.Header(), next.Body)
	}
}

func TestQuickFileListReplacedRoot(t *testing.T) {
	e, root, ws := newExplorerEnv(t)
	check := func(want string) {
		t.Helper()
		var out explorerResult
		e.api("GET", "/api/files/search?mode=quick&ws="+ws, nil, &out)
		if out.Truncated || len(out.Items) != 1 || out.Items[0].Path != filepath.Join(root, want) {
			t.Fatalf("quick list = %+v, want only %s", out, want)
		}
	}
	git(t, root, "init", "-q", "--template=")
	write(t, filepath.Join(root, "old.go"), "")
	check("old.go")
	if err := os.Rename(root, filepath.Join(t.TempDir(), "old")); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(root, "new.go"), "")
	git(t, root, "init", "-q", "--template=")
	check("new.go")
	write(t, filepath.Join(root, "later.go"), "")
	check("new.go") // Same directory: normal additions still wait for refresh.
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

func TestQuickFileListGitRootWithTrailingSpace(t *testing.T) {
	ws, base := searchTestScope(t)
	dir := filepath.Join(base.Path, "checkout ")
	write(t, filepath.Join(dir, ".gitignore"), "ignored/\n")
	write(t, filepath.Join(dir, "ignored", "skip.go"), "package skip\n")
	git(t, dir, "init", "-q")
	root, err := ws.Resolve(dir)
	if err != nil {
		t.Fatal(err)
	}
	out, err := searchWorkspaceFiles(t.Context(), ws, root, "", "quick")
	if err != nil || out.Truncated || len(out.Items) != 1 || out.Items[0].Name != ".gitignore" {
		t.Fatalf("Git root with trailing space lost its ignore rules: %+v, %v", out, err)
	}
}

func TestQuickFileListGitRespectsGitignoreAndFiltersNonRegular(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	ws, root := searchTestScope(t)
	git(t, root.Real, "init", "-q")
	writeRel := func(rel, content string) {
		t.Helper()
		write(t, filepath.Join(root.Real, filepath.FromSlash(rel)), content)
	}
	writeRel(".gitignore", "target/\n.venv/\ncustom-ignored/\n")
	writeRel("README.md", "hello\n")
	writeRel("src/main.go", "package main\n")
	writeRel("src/tab\tname.go", "package main\n")
	writeRel("skipped.go", "package skip\n")
	writeRel("notes.txt", "untracked regular\n")
	for i := 0; i < 60; i++ {
		writeRel(fmt.Sprintf("target/obj-%03d.o", i), "bin")
		writeRel(fmt.Sprintf(".venv/lib/pkg-%03d.py", i), "py")
		writeRel(fmt.Sprintf("custom-ignored/f-%03d.txt", i), "ign")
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
	git(t, root.Real, "add", ".gitignore", "README.md", "src", "skipped.go", "tracked_link")
	// A gitlink points into another repository, so the object can be absent.
	oid := strings.Repeat("1", len(git(t, root.Real, "hash-object", ".gitignore")))
	git(t, root.Real, "update-index", "--add", "--cacheinfo", "160000,"+oid+",submod")
	git(t, root.Real, "update-index", "--skip-worktree", "skipped.go")
	if err := os.Remove(filepath.Join(root.Real, "skipped.go")); err != nil {
		t.Fatal(err)
	}

	link := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(root.Real, link); err != nil {
		t.Fatal(err)
	}
	alias, err := ws.Resolve(link)
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{}
	checkList := func(scope workspace.Resolved, refresh bool, want ...string) {
		t.Helper()
		info, err := os.Stat(scope.Real)
		if err != nil {
			t.Fatal(err)
		}
		list, err := s.quickFileList(t.Context(), ws, scope, info, refresh)
		var out explorerResult
		if err == nil {
			err = json.Unmarshal(list.body, &out)
		}
		if err != nil || out.Truncated || len(out.Items) != len(want) {
			t.Fatalf("quick list: %+v, %v, want %v", out, err, want)
		}
		for i, rel := range want {
			path := filepath.Join(scope.Path, filepath.FromSlash(rel))
			if item := out.Items[i]; item.Path != path || item.Name != filepath.Base(path) {
				t.Errorf("quick item %d: %+v, want %s", i, item, path)
			}
		}
	}
	for _, scope := range []workspace.Resolved{root, alias} {
		checkList(scope, false, ".gitignore", "README.md", "notes.txt", "src/main.go", "src/tab\tname.go")
	}

	capped, err := searchWorkspaceFilesCapped(context.Background(), ws, alias, "", "quick", 2, quickMaxVisited)
	if err != nil {
		t.Fatal(err)
	}
	if len(capped.Items) != 2 || !capped.Truncated {
		t.Fatalf("git quick cap: items=%d truncated=%v, want 2 and truncated", len(capped.Items), capped.Truncated)
	}
	if !sort.SliceIsSorted(capped.Items, func(i, j int) bool { return capped.Items[i].Path < capped.Items[j].Path }) {
		t.Fatalf("git quick capped list not sorted: %+v", capped.Items)
	}

	if err := os.Rename(filepath.Join(root.Real, "notes.txt"), filepath.Join(root.Real, "notes renamed.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(root.Real, "README.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("src/main.go", filepath.Join(root.Real, "README.md")); err != nil {
		t.Fatal(err)
	}
	checkList(alias, true, ".gitignore", "notes renamed.txt", "src/main.go", "src/tab\tname.go")
	outside := t.TempDir()
	writeOutside := filepath.Join(outside, "main.go")
	if err := os.WriteFile(writeOutside, []byte("package outside\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(root.Real, "src")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root.Real, "src")); err != nil {
		t.Fatal(err)
	}
	checkList(alias, true, ".gitignore", "notes renamed.txt")
}

func TestQuickFileListNestedGit(t *testing.T) {
	ws, root := searchTestScope(t)
	write(t, filepath.Join(root.Path, "notes.md"), "")
	for _, repo := range []string{"alpha", "项目"} {
		dir := filepath.Join(root.Path, "repos", repo)
		write(t, filepath.Join(dir, ".gitignore"), "generated/\n")
		write(t, filepath.Join(dir, "generated", "noise.go"), "")
		write(t, filepath.Join(dir, "src", "入口.go"), "")
		git(t, dir, "init", "-q")
		git(t, dir, "add", "src")
	}
	link := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(root.Path, link); err != nil {
		t.Fatal(err)
	}
	alias, err := ws.Resolve(link)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"notes.md", "repos/alpha/.gitignore", "repos/alpha/src/入口.go",
		"repos/项目/.gitignore", "repos/项目/src/入口.go",
	}
	check := func() {
		t.Helper()
		out, err := searchWorkspaceFiles(t.Context(), ws, alias, "", "quick")
		if err != nil || out.Truncated || len(out.Items) != len(want) {
			t.Fatalf("nested Git listing: %+v, %v, want %v", out, err, want)
		}
		for i, rel := range want {
			if got := out.Items[i].Path; got != filepath.Join(link, rel) {
				t.Errorf("item %d: got %q, want %q under alias", i, got, rel)
			}
		}
	}
	check()
	// A Git parent reports the untracked checkouts as directories.
	git(t, root.Path, "init", "-q")
	check()
	// The loose file and both repositories share the same result budget.
	capped, err := searchWorkspaceFilesCapped(t.Context(), ws, alias, "", "quick", 4, quickMaxVisited)
	if err != nil || !capped.Truncated || len(capped.Items) != 4 {
		t.Fatalf("nested Git item cap: %+v, %v", capped, err)
	}
}

func TestQuickFileListGitVisitLimit(t *testing.T) {
	ws, root := searchTestScope(t)
	git(t, root.Path, "init", "-q")
	write(t, filepath.Join(root.Path, "a.go"), "")
	write(t, filepath.Join(root.Path, "b.go"), "")
	git(t, root.Path, "add", "a.go", "b.go")
	if err := os.Remove(filepath.Join(root.Path, "a.go")); err != nil {
		t.Fatal(err)
	}
	// The deleted index entry is still a visit, even though it yields no file.
	out, err := searchWorkspaceFilesCapped(t.Context(), ws, root, "", "quick", quickMaxFiles, 1)
	if err != nil || !out.Truncated || len(out.Items) != 0 {
		t.Fatalf("Git visit limit: %+v, %v", out, err)
	}
}

func TestFileSearchSkipsGitPointerFile(t *testing.T) {
	ws, root := searchTestScope(t)
	write(t, filepath.Join(root.Path, ".git"), "gitdir: ../metadata\n")
	write(t, filepath.Join(root.Path, ".gitignore"), "")
	t.Setenv("PATH", t.TempDir()) // exercise the directory walk without Git
	for _, mode := range []string{"name", "quick"} {
		out, err := searchWorkspaceFiles(t.Context(), ws, root, ".git", mode)
		if err != nil || out.Truncated || len(out.Items) != 1 || out.Items[0].Name != ".gitignore" {
			t.Fatalf("%s search: %+v, %v", mode, out, err)
		}
	}
}

func TestQuickFileListNonGitSkipsExpandedBuildDirs(t *testing.T) {
	ws, root := searchTestScope(t)
	write(t, filepath.Join(root.Real, "src", "app.go"), "x")
	for _, dir := range []string{"target", "dist", "build", "vendor", ".venv", "venv", "__pycache__"} {
		write(t, filepath.Join(root.Real, dir, "ignored.txt"), "x")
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
