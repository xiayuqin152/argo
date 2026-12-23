package server

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"loom/internal/index"
	"loom/internal/workspace"
)

func newNavigationEnv(t *testing.T) (*env, string, string) {
	t.Helper()
	e, root, ws := newExplorerEnv(t)
	idx, err := index.NewManager(index.Options{CacheDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { idx.Close() })
	e.s.index = idx // No watcher or daemon.
	e.s.timing.IndexSettle = 5 * time.Second
	return e, root, ws
}

func TestNavigationCanceledDuringWorkspaceLookup(t *testing.T) {
	e, root, ws := newNavigationEnv(t)
	q := "?ws=" + ws + "&path=" + url.QueryEscape(filepath.Join(root, "draft.go"))
	for _, tc := range []struct{ method, target, body string }{
		{"POST", "outline" + q, `{"text":"package p"}`},
		{"GET", "symbols?ws=" + ws + "&q=Find&roots=" + url.QueryEscape(root+"-old"), ""},
	} {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		e.s.WS.SetLinked(func(p workspace.Project) []workspace.Root { cancel(); return p.Roots })
		body := strings.NewReader(tc.body)
		r := httptest.NewRequestWithContext(ctx, tc.method, "/api/index/"+tc.target, body)
		r.Host = e.host
		bearer(r)
		w := &recorder{header: make(http.Header)}
		e.s.Handler().ServeHTTP(w, r)
		if ctx.Err() == nil || body.Len() != len(tc.body) || w.status != 0 || w.body.Len() != 0 {
			t.Errorf("%s: canceled=%v, read %d bytes, wrote %d %s", tc.target, ctx.Err(), len(tc.body)-body.Len(), w.status, w.body.String())
		}
	}
}

func TestNavigationAfterTextSave(t *testing.T) {
	e, parent, ws := newNavigationEnv(t)
	module := filepath.Join(parent, "src", "module")
	lib := filepath.Join(module, "入口 *[?].go")
	alias := filepath.Join(t.TempDir(), "选择 [目录]*?")
	const before = "package p\nfunc OldName() {}\n"
	const after = "package p\n\nfunc NewName() {}\n"
	const use = "package p\nfunc call() {\n/*😀*/NewName()\n}\n"
	write(t, lib, before)
	write(t, filepath.Join(module, "cmd", "use.go"), use)
	if err := os.Symlink(module, alias); err != nil {
		t.Fatal(err)
	}
	_, nested := createTestProject(t, e.s.WS, "中文项目", alias)
	_, both := createTestProject(t, e.s.WS, "both", parent, alias)
	// Prime the exact-name index of both roots before the edit. The same
	// physical location should appear once.
	var initial indexMatches
	caller := url.QueryEscape(filepath.Join(module, "cmd", "use.go"))
	e.api("POST", "/api/index/definition?ws="+both.ID+"&path="+caller+"&line=3&column=7",
		map[string]string{"text": strings.Replace(use, "NewName", "OldName", 1)}, &initial)
	if len(initial.Matches) != 1 || initial.Matches[0].Name != "OldName" {
		t.Fatalf("overlapping roots: %+v", initial)
	}
	target := "/api/files/text?ws=" + ws + "&path=" + url.QueryEscape(lib)
	var old textSnapshot
	e.api("GET", target, nil, &old)
	saved := e.do("PUT", target, map[string]string{"text": after}, bearer, func(r *http.Request) {
		r.Header.Set("If-Match", old.Revision)
	})
	if saved.Code != 200 {
		t.Fatalf("save: %d %s", saved.Code, saved.Body)
	}
	for _, view := range []struct{ id, root, dir string }{{nested.ID, alias, "."}, {ws, parent, "src/module"}} {
		query := "?ws=" + view.id
		var symbols indexMatches
		e.api("GET", "/api/index/symbols"+query+"&q=Name", nil, &symbols)
		want := filepath.Join(view.root, view.dir, filepath.Base(lib))
		if len(symbols.Matches) != 1 || symbols.Matches[0].Name != "NewName" || symbols.Matches[0].Path != want {
			t.Fatalf("symbols after save: %+v", symbols)
		}
		var refs explorerResult
		e.api("GET", "/api/files/search"+query+"&path="+view.dir+"/cmd&mode=references&q=NewName", nil, &refs)
		if len(refs.Items) != 1 || refs.Items[0].Text != "/*😀*/NewName()" || refs.Items[0].Column != 7 {
			t.Fatalf("references: %+v", refs)
		}
		hit := refs.Items[0]
		cursor := "&path=" + url.QueryEscape(hit.Path) + "&line=" + strconv.Itoa(hit.Line) + "&column=" + strconv.Itoa(hit.Column)
		var def indexMatches
		e.api("POST", "/api/index/definition"+query+cursor, map[string]string{"text": use}, &def)
		if len(def.Matches) != 1 || def.Matches[0].Path != want || def.Matches[0].Root != view.root || def.Matches[0].Line != 3 || def.Matches[0].Column != 6 {
			t.Errorf("definition after save: %+v", def)
		}
	}
	// The declaration under the cursor is still the only definition.
	var decl indexMatches
	e.api("POST", "/api/index/definition?ws="+both.ID+"&path="+url.QueryEscape(lib)+"&line=3&column=6", map[string]string{"text": after}, &decl)
	if len(decl.Matches) != 1 || decl.Matches[0].Root != alias || decl.Matches[0].Line != 3 {
		t.Fatalf("declaration under overlapping roots: %+v", decl)
	}
}

func TestNavigationShallowWorktree(t *testing.T) {
	e, base, _ := newNavigationEnv(t)
	seed := t.TempDir()
	const file = "源码/入口*[?].go"
	write(t, filepath.Join(seed, file), "package p\nfunc 查询() {}\n")
	git(t, seed, "init", "-q")
	git(t, seed, "add", ".")
	git(t, seed, "commit", "-qm", "base")
	git(t, seed, "commit", "-qm", "tip", "--allow-empty")
	repo, wt := filepath.Join(base, "项目"), filepath.Join(base, "工作树")
	git(t, base, "clone", "-q", "--depth=1", "file://"+seed, repo)
	git(t, repo, "worktree", "add", "-q", "--detach", wt)
	if git(t, wt, "rev-parse", "--is-shallow-repository") != "true" {
		t.Fatal("expected a shallow checkout")
	}
	var view struct{ Repos []browseRepo }
	e.api("GET", "/api/browse?repos=1&path="+url.QueryEscape(base), nil, &view)
	if len(view.Repos) != 1 || view.Repos[0].Path != repo {
		t.Fatalf("repository picker included a linked worktree: %+v", view.Repos)
	}
	_, ws := createTestProject(t, e.s.WS, "代码导航", repo, wt)
	for _, root := range []string{repo, wt} {
		q := url.Values{"ws": {ws.ID}, "roots": {root}, "q": {"查询"}}
		var out indexMatches
		e.api("GET", "/api/index/symbols?"+q.Encode(), nil, &out)
		if len(out.Matches) != 1 || out.Matches[0].Path != filepath.Join(root, file) || out.Matches[0].Root != root {
			t.Fatalf("shallow checkout %s: %+v", root, out)
		}
	}
}

func TestNavigationScopeAndDraft(t *testing.T) {
	e, root, ws := newNavigationEnv(t)
	other := t.TempDir()
	path := filepath.Join(root, "src", "lib.go")
	const text = "package p\nfunc Find() {}\n"
	write(t, path, text)
	write(t, filepath.Join(other, "src", "lib.go"), text)
	_, pair := createTestProject(t, e.s.WS, "pair", root, other)
	q := "?ws=" + pair.ID + "&path=" + url.QueryEscape(path)
	draft := map[string]string{"text": "package p\n\nfunc Find() {}\nfunc use() { Find() }\n"}
	var out indexMatches
	e.api("POST", "/api/index/outline"+q, draft, &out)
	if len(out.Matches) != 2 || out.Matches[0].Line != 3 || e.s.index.Stats().Roots != 0 {
		t.Fatalf("draft outline started indexing or used saved text: %+v", out)
	}
	def := "/api/index/definition" + q + "&line=4&column=14"
	e.api("POST", def+"&roots="+url.QueryEscape(root), draft, &out)
	if len(out.Matches) != 1 || out.Matches[0].Line != 3 || out.Matches[0].Path != path {
		t.Fatalf("scoped draft: %+v", out)
	}
	e.api("POST", def, draft, &out)
	if len(out.Matches) != 2 || out.Matches[1].Root != other {
		t.Fatalf("same name across roots: %+v", out)
	}
	// The stored copy is now an escaping link from the selected root.
	stale := filepath.Join(other, "src", "lib.go")
	if err := os.Remove(stale); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(path, stale); err != nil {
		t.Fatal(err)
	}
	var symbols indexMatches
	e.api("GET", "/api/index/symbols?ws="+pair.ID+"&q=Find&roots="+url.QueryEscape(other), nil, &symbols)
	if symbols.Matches == nil || len(symbols.Matches) != 0 {
		t.Errorf("stale matches: %+v", symbols)
	}
	for _, tc := range []struct {
		method, target string
		status         int
	}{
		{"GET", "/api/index/symbols?ws=" + ws + "&q=Find&roots=" + url.QueryEscape(other), 403},
		{"GET", "/api/index/symbols?ws=" + ws + "&q=Find&roots=%zz", 400},
		{"POST", def + "&roots=" + url.QueryEscape(other), 403},
		{"POST", "/api/index/outline?ws=" + pair.ID + "&path=" + url.QueryEscape(stale) + "&roots=" + url.QueryEscape(other), 403},
		{"POST", "/api/index/definition" + q + "&line=0&column=1", 400},
		{"POST", "/api/index/outline?ws=" + ws + "&path=relative.go", 400},
	} {
		if w := e.do(tc.method, tc.target, draft, bearer); w.Code != tc.status {
			t.Errorf("%s: HTTP %d %s", tc.target, w.Code, w.Body)
		}
	}
}

func TestNavigationLegacyAlias(t *testing.T) {
	e, root, _ := newNavigationEnv(t)
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(root, alias); err != nil {
		t.Fatal(err)
	}
	// Older workspaces can retain two spellings of one root.
	state := filepath.Join(t.TempDir(), "workspaces.json")
	saved := fmt.Sprintf(`{"version":3,"projects":[{"id":"p","path":%q,"roots":[{"path":%q},{"path":%q}]}],"workspaces":[{"id":"w","projectId":"p"}]}`, root, root, alias)
	write(t, state, saved)
	e.s.WS = workspace.OpenAt(state)
	path := filepath.Join(alias, "new.go")
	var out indexMatches
	e.api("POST", "/api/index/definition?ws=w&path="+url.QueryEscape(path)+"&line=3&column=12",
		map[string]string{"text": "package p\nfunc Find() {}\nfunc f() { Find() }\n"}, &out)
	if len(out.Matches) != 1 || out.Matches[0].Root != alias || out.Matches[0].Path != path {
		t.Errorf("lost selected alias: %+v", out)
	}
	write(t, filepath.Join(root, "use.go"), "package p\nfunc f() { Find() }\n")
	for _, endpoint := range []string{"/api/files/tree?", "/api/files/search?mode=references&q=Find&"} {
		var res explorerResult
		e.api("GET", endpoint+"ws=w&path="+url.QueryEscape(alias), nil, &res)
		if len(res.Items) != 1 || res.Items[0].Path != filepath.Join(alias, "use.go") {
			t.Errorf("%s lost selected alias: %+v", endpoint, res)
		}
	}
	if b, err := os.ReadFile(state); err != nil || string(b) != saved {
		t.Errorf("navigation changed legacy workspace: %v", err)
	}
}

func TestNavigationNestedAlias(t *testing.T) {
	e, root, _ := newNavigationEnv(t)
	alias := filepath.Join(root, "当前 仓库")
	entry := filepath.Join(alias, "entry.go")
	write(t, entry, "package p\nfunc EntryOld() {}\n")
	_, ws := createTestProject(t, e.s.WS, "nested", root, alias)
	checkSymbol := func(want string) {
		t.Helper()
		var out indexMatches
		e.api("GET", "/api/index/symbols?ws="+ws.ID+"&q=Entry", nil, &out)
		if len(out.Matches) != 1 || out.Matches[0].Name != want || out.Matches[0].Root != alias || out.Matches[0].Path != entry {
			t.Fatalf("want %s under nested root, got %+v", want, out)
		}
	}
	checkSymbol("EntryOld")
	// This path becomes stale under the parent but valid under the nested root.
	if err := os.Rename(alias, filepath.Join(t.TempDir(), "old")); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(root, "entry.go"), "package p\nfunc EntryNew() {}\n")
	if err := os.Symlink(".", alias); err != nil {
		t.Fatal(err)
	}
	checkSymbol("EntryNew")
	path := filepath.Join(alias, "新 文件.go")
	checkDraft := func(roots ...string) {
		t.Helper()
		q := url.Values{"ws": {ws.ID}, "path": {path}, "roots": roots, "line": {"2"}, "column": {"6"}}
		for _, endpoint := range []string{"outline", "definition"} {
			var out indexMatches
			e.api("POST", "/api/index/"+endpoint+"?"+q.Encode(), map[string]string{"text": "package p\nfunc Find() {}\n"}, &out)
			if len(out.Matches) != 1 || out.Matches[0].Root != alias || out.Matches[0].Path != path {
				t.Errorf("%s with roots %v: %+v", endpoint, roots, out)
			}
		}
	}
	checkDraft(alias, root)
	checkDraft(root, alias)
	// Moving the parent changes the target without changing the alias inode.
	moved := filepath.Join(t.TempDir(), "moved")
	if err := os.Rename(root, moved); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(moved, root); err != nil {
		t.Fatal(err)
	}
	checkDraft(alias)
}

func TestNavigationAfterWorkspaceAliasSwitch(t *testing.T) {
	e, base, _ := newNavigationEnv(t)
	alias := filepath.Join(base, "当前 目录")
	const rel = "源码/入口 文件.go"
	// Both workspaces use the same saved path, file size and mtime. Only
	// the link target changes, without a HEAD change or watcher event.
	stamp := time.Unix(1700000000, 0)
	for _, name := range []string{"EntryOne", "EntryTwo"} {
		dir := filepath.Join(base, name)
		file := filepath.Join(dir, rel)
		write(t, file, "package p\nfunc "+name+"() {}\n")
		if err := os.Chtimes(file, stamp, stamp); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(dir, alias+".next"); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(alias+".next", alias); err != nil {
			t.Fatal(err)
		}
		_, ws := createTestProject(t, e.s.WS, name, alias)
		q := "?ws=" + ws.ID
		var refs explorerResult
		e.api("GET", "/api/files/search"+q+"&mode=references&q="+name, nil, &refs)
		if len(refs.Items) != 1 || refs.Items[0].Path != filepath.Join(alias, rel) {
			t.Fatalf("references for %s: %+v", name, refs)
		}
		var symbols, defs indexMatches
		e.api("GET", "/api/index/symbols"+q+"&q=Entry", nil, &symbols)
		e.api("POST", "/api/index/definition"+q+"&path="+url.QueryEscape(filepath.Join(alias, "use.go"))+"&line=2&column=14",
			map[string]string{"text": "package p\nfunc use() { " + name + "() }\n"}, &defs)
		for kind, out := range map[string]indexMatches{"symbols": symbols, "definition": defs} {
			if len(out.Matches) != 1 || out.Matches[0].Name != name || out.Matches[0].Path != refs.Items[0].Path {
				t.Errorf("%s for %s: %+v", kind, name, out)
			}
		}
	}
}

func TestNavigationLimits(t *testing.T) {
	e, root, ws := newNavigationEnv(t)
	const suffix = "\nfunc Target() {}\n"
	draft := "package p\n//" + strings.Repeat("<", textMaxBytes-len("package p\n//")-len(suffix)) + suffix
	// Each '<' expands to six JSON bytes. A new buffer need not exist on disk.
	target := "/api/index/outline?ws=" + ws + "&path=" + url.QueryEscape(filepath.Join(root, "draft.go"))
	var out indexMatches
	e.api("POST", target, map[string]string{"text": draft}, &out)
	if len(out.Matches) != 1 || out.Matches[0].Line != 3 {
		t.Fatalf("1 MiB draft: %+v", out)
	}
	if w := e.do("POST", target, map[string]string{"text": draft + "x"}, bearer); w.Code != 400 {
		t.Errorf("oversized draft: %d", w.Code)
	}
	write(t, filepath.Join(root, "lib.go"), "package p\n"+strings.Repeat("func TargetExtra() {}\n", 100)+"func Target() {}\n")
	for q, over := range map[string]bool{"Target": true, "TargetExtra": false} {
		var result indexMatches
		e.api("GET", "/api/index/symbols?ws="+ws+"&q="+q, nil, &result)
		if result.Truncated != over || len(result.Matches) != 100 {
			t.Errorf("%s: %d hits, truncated=%t", q, len(result.Matches), result.Truncated)
		}
	}
}

func TestNavigationLongSymbolAfterRename(t *testing.T) {
	e, root, ws := newNavigationEnv(t)
	old, next := filepath.Join(root, "old.go"), filepath.Join(root, "新.go")
	name := "Target" + strings.Repeat("长", 1<<16)
	write(t, old, "package p\nfunc "+name+"() {}\n")
	// Prime the exact-name index, then send both paths as a watcher would.
	check := func(want string) {
		t.Helper()
		var defs indexMatches
		q := "/api/index/definition?ws=" + ws + "&path=" + url.QueryEscape(filepath.Join(root, "use.go"))
		draft := map[string]string{"text": "package p\nfunc f() { " + name + "() }\n"}
		e.api("POST", q+"&line=2&column=65538", draft, &defs)
		if len(defs.Matches) != 1 || defs.Matches[0].Name != name || defs.Matches[0].Path != want {
			t.Fatalf("long definition: %d matches, want one complete name in %s", len(defs.Matches), want)
		}
	}
	check(old)
	if err := os.Rename(old, next); err != nil {
		t.Fatal(err)
	}
	if err := e.s.index.Update(root, []string{old, next}); err != nil {
		t.Fatal(err)
	}
	check(next)
	var syms indexMatches
	q := "/api/index/symbols?ws=" + ws + "&q="
	e.api("GET", q+"Target", nil, &syms)
	if len(syms.Matches) != 1 || syms.Matches[0].Name != name || syms.Matches[0].Path != next {
		t.Fatalf("symbols after rename: %d matches", len(syms.Matches))
	}
	if w := e.do("GET", q+strings.Repeat("x", maxIndexQuery+1), nil, bearer); w.Code != 400 {
		t.Errorf("oversized query: HTTP %d", w.Code)
	}
}

func TestNavigationGoImportSkipsSavedDraft(t *testing.T) {
	e, root, ws := newNavigationEnv(t)
	path := filepath.Join(root, "store/use_test.go")
	write(t, filepath.Join(root, "go.mod"), "module example.org/app\n")
	write(t, filepath.Join(root, "store/lib.go"), "package store\nfunc Present() {}\n")
	write(t, path, "package store_test\nfunc Dropped() {}\n")
	draft := map[string]string{"text": "package store_test\nimport api \"example.org/app/store\"\nfunc use() { api.Dropped() }\n"}
	var out indexMatches
	e.api("POST", "/api/index/definition?ws="+ws+"&path="+url.QueryEscape(path)+"&line=3&column=18", draft, &out)
	if out.Building != nil || len(out.Errors) != 0 || len(out.Matches) != 0 {
		t.Errorf("import fallback restored a deleted declaration: %+v", out)
	}
}

func TestNavigationReferencesUseWholeIndexedName(t *testing.T) {
	for _, tc := range []struct {
		file, name, partial, space, decl string
		column                           int
	}{
		{"a.js", "$读\u200d取", "$读", "\u00a0", "function $读\u200d取() {}", 11},
		{"b.ts", "𐐀中文e\u0301", "𐐀中文e", "\u3000", "/*中😀*/export function 𐐀中文e\u0301() {}", 25},
		{"c.py", "l·l", "l", " ", "def l·l(): pass", 6},
	} {
		t.Run(tc.file, func(t *testing.T) {
			e, root, ws := newNavigationEnv(t)
			// BOM counts once on line 1. The emoji takes two units on line 2.
			src := "\ufeff" + tc.decl + "\r\n'中文😀';" + tc.space + tc.name + "()\r\n"
			write(t, filepath.Join(root, tc.file), src)
			var syms indexMatches
			e.api("GET", "/api/index/symbols?ws="+ws+"&q="+url.QueryEscape(tc.name), nil, &syms)
			if len(syms.Matches) != 1 || syms.Matches[0].Name != tc.name || syms.Matches[0].Column != tc.column {
				t.Fatalf("indexed name: %+v", syms)
			}
			search := func(q string) []explorerEntry {
				var res explorerResult
				e.api("GET", "/api/files/search?ws="+ws+"&mode=references&q="+url.QueryEscape(q), nil, &res)
				return res.Items
			}
			if hits := search(tc.partial); len(hits) != 0 {
				t.Errorf("partial name %q matched %+v", tc.partial, hits)
			}
			hits := search(tc.name)
			if len(hits) != 2 || hits[0].Line != 1 || hits[0].Column != tc.column || hits[1].Line != 2 || hits[1].Column != 9 {
				t.Fatalf("references for %q: %+v", tc.name, hits)
			}
			var defs indexMatches
			e.api("POST", "/api/index/definition?ws="+ws+"&path="+url.QueryEscape(hits[1].Path)+"&line=2&column=9", map[string]string{"text": src}, &defs)
			if len(defs.Matches) != 1 || defs.Matches[0].Name != tc.name || defs.Matches[0].Line != 1 || defs.Matches[0].Column != tc.column {
				t.Errorf("draft definition: %+v", defs)
			}
		})
	}
}

func TestNavigationReferenceAfterUnicodeSpace(t *testing.T) {
	e, root, ws := newNavigationEnv(t)
	lib := filepath.Join(root, "lib.ts")
	write(t, lib, "export function Target() {}\n")
	const src = "const a= Target()\nconst b=\u00a0Target()\nconst c=\u3000Target()\n"
	write(t, filepath.Join(root, "caller/use.ts"), src)
	var refs explorerResult
	e.api("GET", "/api/files/search?ws="+ws+"&path=caller&mode=references&q=Target", nil, &refs)
	if len(refs.Items) != 3 {
		t.Fatalf("references: %+v", refs)
	}
	for _, hit := range refs.Items {
		var out indexMatches
		cursor := fmt.Sprintf("&path=%s&line=%d&column=%d", url.QueryEscape(hit.Path), hit.Line, hit.Column)
		e.api("POST", "/api/index/definition?ws="+ws+cursor, map[string]string{"text": src}, &out)
		if hit.Column != 10 || len(out.Matches) != 1 || out.Matches[0].Path != lib {
			t.Errorf("cannot jump from %q at column %d: %+v", hit.Text, hit.Column, out)
		}
	}
}

func TestNavigationLimitsCountUniqueLocations(t *testing.T) {
	e, _, _ := newNavigationEnv(t)
	base := t.TempDir()
	parent, alias, peer := filepath.Join(base, "a"), filepath.Join(base, "b"), filepath.Join(base, "c")
	child := filepath.Join(parent, "child")
	// Both copies sort ahead of the independent definition. Exactly 50
	// definitions and 100 fuzzy hits remain after deduplication.
	const hit = "func Hit() {}\n"
	for i := range 25 {
		write(t, filepath.Join(child, fmt.Sprint(i), "api.go"), "package p\n"+hit)
	}
	write(t, filepath.Join(child, "a.go"), "package p\n"+strings.Repeat(hit, 24)+strings.Repeat("func HitMore() {}\n", 50))
	write(t, filepath.Join(peer, "z.go"), "package p\n"+hit)
	if err := os.Symlink(child, alias); err != nil {
		t.Fatal(err)
	}
	_, ws := createTestProject(t, e.s.WS, "overlap", parent, alias, peer)
	var syms, defs indexMatches
	e.api("GET", "/api/index/symbols?ws="+ws.ID+"&q=Hit", nil, &syms)
	if len(syms.Matches) != 100 || syms.Truncated {
		t.Errorf("symbols: %d, truncated=%v, want 100 without truncation", len(syms.Matches), syms.Truncated)
	} else if syms.Matches[0].Root != alias {
		t.Errorf("expected the shorter path to rank first, got %+v", syms.Matches[0])
	}
	draft := map[string]string{"text": "package p\nfunc use() { Hit() }\n"}
	e.api("POST", "/api/index/definition?ws="+ws.ID+"&path="+url.QueryEscape(filepath.Join(parent, "use.go"))+"&line=2&column=14", draft, &defs)
	if len(defs.Matches) != 50 || defs.Truncated {
		t.Errorf("definitions: %d, truncated=%v, want 50 without truncation", len(defs.Matches), defs.Truncated)
	} else if defs.Matches[0].Root != parent || defs.Matches[49].Root != peer {
		t.Errorf("want parent first and peer last, got %s and %s", defs.Matches[0].Root, defs.Matches[49].Root)
	}
}

func TestNavigationDropsStaleAlternativesBeforeCurrentDeclaration(t *testing.T) {
	e, root, ws := newNavigationEnv(t)
	alt, current := filepath.Join(root, "src", "a.go"), filepath.Join(root, "z.go")
	const count = 101
	const decl = "func Find() {}\n"
	const nextDecl = "func Next() {}\n"
	original := "package p\n" + strings.Repeat(decl, count)
	replaceAtFixedTime(t, alt, original)
	write(t, current, "package p\n"+decl+nextDecl)
	target := "/api/index/definition?ws=" + ws + "&path=" + url.QueryEscape(current) + "&line=2&column=6"
	draft := map[string]string{"text": "package p\n" + decl}
	checkAlternatives := func(line int) {
		t.Helper()
		var out indexMatches
		e.api("POST", target, draft, &out)
		if len(out.Matches) != index.MaxDefinitions || !out.Truncated || out.Matches[0].Path != alt || out.Matches[0].Line != line {
			t.Fatalf("expected truncated alternatives from line %d, got %d, truncated=%v", line, len(out.Matches), out.Truncated)
		}
	}
	check := func() {
		t.Helper()
		var defs, syms indexMatches
		e.api("POST", target, draft, &defs)
		e.api("GET", "/api/index/symbols?ws="+ws+"&q=Find", nil, &syms)
		for name, out := range map[string]indexMatches{"definitions": defs, "symbols": syms} {
			if len(out.Matches) != 1 || out.Matches[0].Path != current || out.Truncated {
				t.Errorf("%s: want only the current declaration, got %d, truncated=%v", name, len(out.Matches), out.Truncated)
			}
		}
	}
	// Without a watcher, both queries must discard stale locations and
	// queue a refresh. The first replacement preserves size and mtime.
	checkAlternatives(2)
	replaceAtFixedTime(t, alt, strings.ReplaceAll(original, "Find", "Next"))
	check()
	next := "/api/index/symbols?ws=" + ws + "&q=Next"
	var updated, stale indexMatches
	e.api("GET", next, nil, &updated)
	if len(updated.Matches) != 100 || !updated.Truncated || updated.Matches[0].Path != alt {
		t.Errorf("replacement: got %d new symbols, truncated=%v", len(updated.Matches), updated.Truncated)
	}
	// Grow the same inode in place, retaining Next at a new location.
	// The unchanged namesake ranks below a full page of stale hits.
	write(t, alt, "\n"+original+nextDecl)
	e.api("GET", next, nil, &stale)
	if len(stale.Matches) != 1 || stale.Matches[0].Path != current || stale.Truncated {
		t.Errorf("expected only the unchanged peer, got %d symbols, truncated=%v", len(stale.Matches), stale.Truncated)
	}
	checkAlternatives(3)
	var moved indexMatches
	e.api("GET", next, nil, &moved)
	if len(moved.Matches) != 2 || moved.Matches[0].Path != alt || moved.Matches[0].Line != count+3 || moved.Matches[1].Path != current {
		t.Errorf("same name after refresh: %+v", moved)
	}
	if err := os.Remove(alt); err != nil {
		t.Fatal(err)
	}
	check()
	if err := os.Mkdir(alt, 0700); err != nil {
		t.Fatal(err)
	}
	check()
	// An in-root link can replace a whole directory and keep a.go regular.
	peer := filepath.Join(root, "other", "pkg")
	write(t, filepath.Join(peer, "a.go"), "package p\nfunc Other() {}\n")
	if err := os.Rename(filepath.Dir(alt), filepath.Join(root, "old")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(peer, filepath.Dir(alt)); err != nil {
		t.Fatal(err)
	}
	check()
}

func TestIndexStatusEndpoint(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	a, b := e.repos()
	write(t, filepath.Join(b, "lib", "more.go"), "package lib\n\nfunc Long() {}\n")
	id := e.workspace(a, b)
	for _, root := range []string{a, b} {
		e.s.Index().Ensure(root)
	}
	if err := e.s.Index().Wait(context.Background(), a, b); err != nil {
		t.Fatal(err)
	}
	var status []struct {
		Root    string `json:"root"`
		State   string `json:"state"`
		Files   int    `json:"files"`
		Symbols int    `json:"symbols"`
	}
	e.api(http.MethodGet, "/api/index/status?ws="+id, nil, &status)
	if len(status) != 2 || status[0].Root != a || status[0].State != "ready" || status[1].Files != 2 || status[1].Symbols == 0 {
		t.Fatalf("status: %+v", status)
	}
}
