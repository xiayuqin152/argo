package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"loom/internal/watch"
	"loom/internal/workspace"
)

// W-01: every browse entry says whether it is a git checkout, from its own
// .git only (a main checkout's directory or a linked worktree's file). A plain
// directory holding a checkout further down is not one, and nothing below an
// entry is read.
func TestBrowseMarksOwnGitCheckoutsOnly(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	a, _ := e.repos()
	parent := filepath.Join(e.home, "pick")
	for _, d := range []string{"plain", "container/inner"} {
		os.MkdirAll(filepath.Join(parent, d), 0700)
	}
	git(t, a, "worktree", "add", "-q", "-b", "linked", filepath.Join(parent, "linked"))
	git(t, filepath.Join(parent, "container", "inner"), "init", "-q")
	if err := os.Symlink(a, filepath.Join(parent, "alias")); err != nil {
		t.Fatal(err)
	}
	var view struct {
		Path    string        `json:"path"`
		Git     bool          `json:"git"`
		Entries []browseEntry `json:"entries"`
	}
	e.api(http.MethodGet, "/api/browse?path="+url.QueryEscape(parent), nil, &view)
	got := map[string]bool{}
	for _, entry := range view.Entries {
		got[entry.Name] = entry.Git
	}
	want := map[string]bool{"alias": true, "container": false, "linked": true, "plain": false}
	if !reflect.DeepEqual(got, want) || view.Git {
		t.Fatalf("git flags %v (dir itself %v), want %v and false", got, view.Git, want)
	}
	for _, entry := range view.Entries {
		if entry.Worktree != (entry.Name == "linked") {
			t.Fatalf("only the linked worktree is marked worktree: %+v", entry)
		}
	}
	e.api(http.MethodGet, "/api/browse?path="+url.QueryEscape(a), nil, &view)
	if !view.Git {
		t.Fatal("a browsed checkout itself is reported as git")
	}
}

// D65: in a container the multi-select picker is offered the repositories
// (main checkouts) one or two levels down — repos/<name>/main — and never
// linked worktrees, hidden directories or anything deeper.
func TestBrowseOffersRepositoriesNotWorktrees(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	c := filepath.Join(e.home, "repos")
	for _, name := range []string{"alpha", "beta"} {
		main := filepath.Join(c, name, "main")
		os.MkdirAll(main, 0700)
		git(t, main, "init", "-q")
		write(t, filepath.Join(main, "a.txt"), "a\n")
		git(t, main, "add", "-A")
		git(t, main, "commit", "-qm", "a")
		git(t, main, "worktree", "add", "-q", "-b", "wt-"+name, filepath.Join(c, name, "worktrees", "wt-"+name))
	}
	flat := filepath.Join(c, "flat")
	os.MkdirAll(flat, 0700)
	git(t, flat, "init", "-q")
	os.MkdirAll(filepath.Join(c, "deep", "x", "y"), 0700)
	git(t, filepath.Join(c, "deep", "x", "y"), "init", "-q")
	os.MkdirAll(filepath.Join(c, ".hidden", "repo"), 0700)
	git(t, filepath.Join(c, ".hidden", "repo"), "init", "-q")
	var view struct {
		Repos []browseRepo `json:"repos"`
	}
	e.api(http.MethodGet, "/api/browse?repos=1&path="+url.QueryEscape(c), nil, &view)
	var names []string
	for _, r := range view.Repos {
		names = append(names, r.Name)
		if r.Path != filepath.Join(c, r.Name) {
			t.Fatalf("repo %+v", r)
		}
	}
	if !reflect.DeepEqual(names, []string{"alpha/main", "beta/main", "flat"}) {
		t.Fatalf("repos %v", names)
	}
	e.api(http.MethodGet, "/api/browse?repos=1&path="+url.QueryEscape(filepath.Join(c, "alpha")), nil, &view)
	if len(view.Repos) != 1 || view.Repos[0].Name != "main" {
		t.Fatalf("inside one repository only its main checkout: %+v", view.Repos)
	}
	var plain map[string]any
	e.api(http.MethodGet, "/api/browse?path="+url.QueryEscape(c), nil, &plain)
	if _, ok := plain["repos"]; ok {
		t.Fatal("the single picker does not pay for the repository list")
	}
}

// W-01: POST /api/projects/{id}/roots takes paths[] in one write; one bad
// path leaves the file untouched, aliases and repeats reuse the saved root.
func TestAddProjectRootsBatchIsOneAtomicWrite(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	a, b := e.repos()
	c := filepath.Join(e.home, "c")
	os.MkdirAll(c, 0700)
	var v wsView
	e.createProject("批量", []string{a}, &v)
	file := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom/workspaces.json")
	before, _ := os.ReadFile(file)
	res := e.do(http.MethodPost, "/api/projects/"+v.ProjectID+"/roots", map[string]any{"paths": []string{b, filepath.Join(e.home, "missing"), c}}, bearer)
	if res.Code != http.StatusBadRequest {
		t.Fatalf("batch with a missing directory: %d %s", res.Code, res.Body)
	}
	if after, _ := os.ReadFile(file); !bytes.Equal(before, after) {
		t.Fatal("a refused batch changed workspaces.json")
	}
	alias := filepath.Join(e.home, "b-alias")
	os.Symlink(b, alias)
	var out struct {
		workspace.Project
		SelectedRoot  string   `json:"selectedRoot"`
		SelectedRoots []string `json:"selectedRoots"`
	}
	e.api(http.MethodPost, "/api/projects/"+v.ProjectID+"/roots", map[string]any{"paths": []string{b, c, alias, a, b}}, &out)
	if want := []string{b, c, b, a, b}; !reflect.DeepEqual(out.SelectedRoots, want) || out.SelectedRoot != b {
		t.Fatalf("selected %v / %q, want %v", out.SelectedRoots, out.SelectedRoot, want)
	}
	var paths []string
	for _, r := range out.Roots {
		paths = append(paths, r.Path)
	}
	if !reflect.DeepEqual(paths, []string{a, b, c}) {
		t.Fatalf("roots %v", paths)
	}
	if res := e.do(http.MethodPost, "/api/projects/"+v.ProjectID+"/roots", map[string]any{"path": a, "paths": []string{b}}, bearer); res.Code != http.StatusBadRequest {
		t.Fatalf("path and paths together: %d", res.Code)
	}
}

type rootJSON struct {
	Path     string `json:"path"`
	Kind     string `json:"kind"`
	Worktree string `json:"worktree"`
	Linked   string `json:"linked"`
	Idle     string `json:"idle"`
	Activity int64  `json:"activity"`
	Missing  bool   `json:"missing"`
}

type wsJSON struct {
	ID    string     `json:"id"`
	Roots []rootJSON `json:"roots"`
	Tasks []struct {
		Name  string   `json:"name"`
		Roots []string `json:"roots"`
	} `json:"tasks"`
}

func (e *env) wsRoots(id string) wsJSON {
	var list []wsJSON
	e.api(http.MethodGet, "/api/workspaces", nil, &list)
	for _, w := range list {
		if w.ID == id {
			return w
		}
	}
	e.t.Fatalf("workspace %s missing", id)
	return wsJSON{}
}

func rootAt(w wsJSON, path string) *rootJSON {
	for i := range w.Roots {
		if w.Roots[i].Path == path {
			return &w.Roots[i]
		}
	}
	return nil
}

func age(t *testing.T, worktree string, d time.Duration) {
	t.Helper()
	admin := git(t, worktree, "rev-parse", "--absolute-git-dir")
	when := time.Now().Add(-d)
	for _, f := range []string{"logs/HEAD", "HEAD"} {
		os.Chtimes(filepath.Join(admin, f), when, when)
	}
}

// readType waits for the next frame of the given type on a watch socket.
func readType(t *testing.T, conn feedReader, typ string, within time.Duration) map[string]any {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), within)
	defer cancel()
	for {
		_, b, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("no %s frame: %v", typ, err)
		}
		var ev map[string]any
		json.Unmarshal(b, &ev)
		if ev["type"] == typ {
			return ev
		}
	}
}

// D65: a repository's linked worktrees come with it. Every workspace view of
// the Project lists them (linked = the saved root), groups them into tasks by
// name, authorizes them like the repository, and never saves them; a new one
// appears with one {type:"worktrees"} frame, a removed one disappears;
// 14 days without activity is "inactive", merged and a day old is "merged".
func TestLinkedWorktreesComeWithTheirRepository(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	a, b := e.repos()
	wts := filepath.Join(e.home, "repos", "a", "worktrees")
	old := filepath.Join(wts, "old")
	git(t, a, "worktree", "add", "-q", "-b", "old", old)
	write(t, filepath.Join(old, "x.txt"), "x\n")
	git(t, old, "add", "-A")
	git(t, old, "commit", "-qm", "x")
	age(t, old, 30*24*time.Hour)
	done := filepath.Join(wts, "done")
	git(t, a, "worktree", "add", "-q", "-b", "done", done)
	write(t, filepath.Join(done, "d.txt"), "d\n")
	git(t, done, "add", "-A")
	git(t, done, "commit", "-qm", "d")
	git(t, a, "merge", "-q", "--ff-only", "done")
	write(t, filepath.Join(a, "later.txt"), "l\n") // the base moves on past the merged branch
	git(t, a, "add", "-A")
	git(t, a, "commit", "-qm", "later")
	age(t, done, 2*24*time.Hour)
	fresh := filepath.Join(wts, "fresh")
	git(t, a, "worktree", "add", "-q", "-b", "fresh", fresh) // at the base: not "merged", even untouched for days
	age(t, fresh, 2*24*time.Hour)

	var v, other wsView
	e.createProject("仓库", []string{a}, &v)
	e.createProject("别的项目", []string{b}, &other)
	file := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom/workspaces.json")
	saved, _ := os.ReadFile(file)
	e.s.StartLinkedWorktrees()
	common := filepath.Join(a, ".git")
	eventually(t, "linked worktrees listed", func() bool { return rootAt(e.wsRoots(v.ID), old) != nil })

	w := e.wsRoots(v.ID)
	for _, p := range []string{old, done, fresh} {
		r := rootAt(w, p)
		if r == nil || r.Kind != "worktree" || r.Linked != a || r.Worktree != filepath.Base(p) {
			t.Fatalf("%s: %+v", p, r)
		}
	}
	if r := rootAt(w, a); r == nil || r.Linked != "" || r.Missing {
		t.Fatalf("the saved repository itself: %+v", r)
	}
	seen := map[string]bool{}
	for _, r := range w.Roots {
		if seen[r.Path] {
			t.Fatalf("%s listed twice", r.Path)
		}
		seen[r.Path] = true
	}
	if got := map[string]string{"old": rootAt(w, old).Idle, "done": rootAt(w, done).Idle, "fresh": rootAt(w, fresh).Idle}; !reflect.DeepEqual(got, map[string]string{"old": "inactive", "done": "merged", "fresh": ""}) {
		t.Fatalf("idle %v", got)
	}
	if o, f := rootAt(w, old).Activity, rootAt(w, done).Activity; o == 0 || f == 0 || o >= f {
		t.Fatalf("W-04 activity: old %d should be before done %d", o, f)
	}
	names := map[string]bool{}
	for _, task := range w.Tasks {
		names[task.Name] = true
	}
	if !names["old"] || !names["done"] || !names["fresh"] {
		t.Fatalf("tasks %+v", w.Tasks)
	}
	if after, _ := os.ReadFile(file); !bytes.Equal(saved, after) {
		t.Fatal("linked worktrees were written to workspaces.json")
	}
	if res := e.do(http.MethodGet, "/api/stat?ws="+v.ID+"&path="+url.QueryEscape(filepath.Join(old, "x.txt")), nil, bearer); res.Code != http.StatusOK {
		t.Fatalf("a linked worktree is part of its repository: %d %s", res.Code, res.Body)
	}
	if rootAt(e.wsRoots(other.ID), old) != nil {
		t.Fatal("another Project shows the worktree")
	}
	if res := e.do(http.MethodGet, "/api/stat?ws="+other.ID+"&path="+url.QueryEscape(filepath.Join(old, "x.txt")), nil, bearer); res.Code != http.StatusForbidden {
		t.Fatalf("another Project is not authorized: %d", res.Code)
	}

	dial := func(ws wsView, root string) *feedConn {
		conn := e.feed(t, "watch", ws.ID, map[string]any{"roots": []string{root}})
		readType(t, conn, "git", 5*time.Second)
		eventually(t, "git watch in place", func() bool { return e.s.watches.Watching(root) })
		return conn
	}
	conn := dial(v, a)
	otherConn := dial(other, b)
	added := filepath.Join(wts, "added")
	start := time.Now()
	git(t, a, "worktree", "add", "-q", "-b", "added", added)
	ev := readType(t, conn, "worktrees", 5*time.Second)
	t.Logf("frame %v after git worktree add returned", time.Since(start))
	if ev["root"] != common || rootAt(e.wsRoots(v.ID), added) == nil {
		t.Fatalf("frame %v; new worktree in the view: %v", ev, rootAt(e.wsRoots(v.ID), added))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 600*time.Millisecond)
	defer cancel()
	for {
		_, msg, err := otherConn.Read(ctx)
		if err != nil {
			break
		}
		if bytes.Contains(msg, []byte(`"worktrees"`)) {
			t.Fatalf("another Project's workspace got %s", msg)
		}
	}
	git(t, a, "worktree", "remove", added)
	// git writes a worktree's metadata in several steps, so one change can
	// reach the page as more than one frame: a frame still queued from the
	// add is not the one that tells it about the removal. Read frames until
	// one comes with the worktree gone.
	for {
		readType(t, conn, "worktrees", 5*time.Second)
		if rootAt(e.wsRoots(v.ID), added) == nil {
			break
		}
	}

	// A commit in an idle worktree that a page watches brings it back: the
	// root's git event re-reads its repository and the page is told.
	oldConn := dial(v, old)
	write(t, filepath.Join(old, "y.txt"), "y\n")
	git(t, old, "add", "-A")
	git(t, old, "commit", "-qm", "y")
	readType(t, oldConn, "worktrees", 10*time.Second)
	if r := rootAt(e.wsRoots(v.ID), old); r == nil || r.Idle != "" {
		t.Fatalf("after a commit: %+v", r)
	}

	// A task created from the page while its worktree already shows as linked
	// is not a conflict, and it becomes a saved directory as before.
	var task struct {
		Name string `json:"name"`
	}
	e.api(http.MethodPost, "/api/workspaces/"+v.ID+"/tasks", map[string]any{"name": "page-task", "repos": []string{a}}, &task)
	p, _ := e.s.WS.GetProject(v.ProjectID)
	found := false
	for _, r := range p.Roots {
		found = found || r.Worktree == "page-task"
	}
	if !found {
		t.Fatalf("task %+v not saved: %+v", task, p.Roots)
	}
}

// Regression test: git for-each-ref --format=%(refname:short) emits
// "heads/<branch>" when a same-named tag or remote ref exists, causing
// linkedWorktrees.list to miss merged branches. Verify lightweight tags,
// annotated tags, slash branches, heads/-prefixed branches, and fresh-at-base
// worktrees shadowed by same-named tags.
func TestLinkedWorktreesMergedBranchIgnoresSameNamedTag(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	a, _ := e.repos()
	wts := filepath.Join(e.home, "repos", "a", "worktrees")

	addMerged := func(dirName, branch, file string) string {
		wt := filepath.Join(wts, dirName)
		git(t, a, "worktree", "add", "-q", "-b", branch, wt)
		write(t, filepath.Join(wt, file), file+"\n")
		git(t, wt, "add", "-A")
		git(t, wt, "commit", "-qm", file)
		git(t, a, "merge", "-q", "--no-ff", branch, "-m", "merge "+branch)
		age(t, wt, 2*24*time.Hour)
		return wt
	}

	feat := addMerged("feat", "feat", "feat.txt")
	ann := addMerged("ann", "ann", "ann.txt")
	slash := addMerged("slash", "topic/sub", "slash.txt")
	heads := addMerged("heads", "heads/weird", "heads.txt")

	// Advance base past all merged branches so raw.Head != baseCommit.
	write(t, filepath.Join(a, "after.txt"), "after\n")
	git(t, a, "add", "-A")
	git(t, a, "commit", "-qm", "after")

	// Fresh worktree still at baseCommit: must remain Idle == "" even with a same-named tag.
	fresh := filepath.Join(wts, "fresh")
	git(t, a, "worktree", "add", "-q", "-b", "fresh", fresh)
	age(t, fresh, 2*24*time.Hour)

	// Create same-named tags that trigger %(refname:short) disambiguation.
	git(t, a, "tag", "feat")
	git(t, a, "tag", "-a", "ann", "-m", "annotated tag")
	git(t, a, "tag", "topic/sub")
	git(t, a, "tag", "heads/weird")
	git(t, a, "tag", "fresh")

	var v wsView
	e.createProject("标签同名", []string{a}, &v)
	e.s.StartLinkedWorktrees()
	eventually(t, "linked worktrees listed", func() bool { return rootAt(e.wsRoots(v.ID), feat) != nil })

	w := e.wsRoots(v.ID)
	got := map[string]string{
		"feat":  rootAt(w, feat).Idle,
		"ann":   rootAt(w, ann).Idle,
		"slash": rootAt(w, slash).Idle,
		"heads": rootAt(w, heads).Idle,
		"fresh": rootAt(w, fresh).Idle,
	}
	want := map[string]string{
		"feat":  "merged",
		"ann":   "merged",
		"slash": "merged",
		"heads": "merged",
		"fresh": "",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("idle with same-named tags = %v, want %v", got, want)
	}
}

// Deleting a linked worktree from Argo drops it from the workspace views
// before the request answers: the page re-reads right after its delete, and a
// root it still lists is one it keeps reading (MR badges), which the
// workspace then refuses as outside it. The hub's own watch is pushed far out
// so only the removal itself can update the view.
func TestRemovedLinkedWorktreeLeavesTheViewsAtOnce(t *testing.T) {
	if isolate(t) {
		return
	}
	watch.GitDebounce = time.Minute
	e := newEnv(t)
	a, _ := e.repos()
	gone := filepath.Join(e.home, "repos", "a", "worktrees", "gone")
	git(t, a, "worktree", "add", "-q", "-b", "gone", gone)
	var v wsView
	e.createProject("仓库", []string{a}, &v)
	e.s.StartLinkedWorktrees()
	eventually(t, "linked worktree listed", func() bool { return rootAt(e.wsRoots(v.ID), gone) != nil })

	var res struct {
		Removed bool `json:"removed"`
	}
	e.api(http.MethodPost, "/api/projects/"+v.ProjectID+"/worktrees/remove", map[string]any{"path": gone}, &res)
	if !res.Removed {
		t.Fatalf("remove: %+v", res)
	}
	if r := rootAt(e.wsRoots(v.ID), gone); r != nil {
		t.Fatalf("the removed worktree is still listed: %+v", r)
	}
}

// W-02 (round 3 gap): a saved directory that no longer exists is marked
// missing in the view, so the panels can put it last.
func TestWorkspaceViewMarksMissingDirectories(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	a, b := e.repos()
	var v wsView
	e.createProject("缺失", []string{a, b}, &v)
	if err := os.RemoveAll(b); err != nil {
		t.Fatal(err)
	}
	w := e.wsRoots(v.ID)
	if rootAt(w, b) == nil || !rootAt(w, b).Missing || rootAt(w, a).Missing {
		t.Fatalf("missing flags: %+v", w.Roots)
	}
}

// layoutFixture recreates a recorded directory layout (names and .git kinds
// only) under root.
func layoutFixture(t *testing.T, name, root string) []struct{ Path, Git string } {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "layout-"+name+".json"))
	if err != nil {
		t.Fatal(err)
	}
	var f struct {
		Entries []struct{ Path, Git string } `json:"entries"`
	}
	if err := json.Unmarshal(b, &f); err != nil {
		t.Fatal(err)
	}
	for _, e := range f.Entries {
		dir := filepath.Join(root, filepath.FromSlash(e.Path))
		os.MkdirAll(dir, 0700)
		switch e.Git {
		case "repo":
			os.MkdirAll(filepath.Join(dir, ".git"), 0700)
		case "worktree":
			write(t, filepath.Join(dir, ".git"), "gitdir: /elsewhere/.git/worktrees/"+filepath.Base(dir)+"\n")
		}
	}
	return f.Entries
}

// FT106-01: at a WorkspaceKit workspace root the main checkouts sit at
// repos/<repo>/main, a third level. The picker offers them as <repo>; linked
// worktrees, non-checkouts and other depths are still not offered.
func TestBrowseOffersWorkspaceKitRepositories(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	browse := func(dir string) []string {
		var view struct {
			Repos []browseRepo `json:"repos"`
		}
		e.api(http.MethodGet, "/api/browse?repos=1&path="+url.QueryEscape(dir), nil, &view)
		var names []string
		for _, r := range view.Repos {
			names = append(names, r.Name)
			if !strings.HasSuffix(r.Path, "/repos/"+r.Name+"/main") && r.Path != filepath.Join(dir, r.Name) {
				t.Fatalf("%s: repo %+v", dir, r)
			}
		}
		return names
	}
	// The minimal shape from the backlog row.
	small := filepath.Join(e.home, "small")
	// other/c/main is the same shape outside a directory named repos: not offered.
	for _, d := range []string{"repos/a/main/.git", "repos/a/worktrees/w", "repos/b", "other/c/main/.git"} {
		os.MkdirAll(filepath.Join(small, d), 0700)
	}
	write(t, filepath.Join(small, "repos/a/worktrees/w/.git"), "gitdir: /x/.git/worktrees/w\n")
	if got := browse(small); !reflect.DeepEqual(got, []string{"a"}) {
		t.Fatalf("small layout: %v", got)
	}
	// Two recorded layouts (structure only; names are placeholders).
	for name, want := range map[string]int{"acme": 23, "sp-iteration": 14} {
		root := filepath.Join(e.home, name)
		entries := layoutFixture(t, name, root)
		got := browse(root)
		mains := map[string]bool{}
		for _, x := range entries {
			if p := strings.Split(x.Path, "/"); len(p) == 3 && p[0] == "repos" && p[2] == "main" && x.Git == "repo" {
				mains[p[1]] = true
			}
		}
		if len(got) != want || len(mains) != want {
			t.Fatalf("%s: %d offered, %d main checkouts in the layout, want %d: %v", name, len(got), len(mains), want, got)
		}
		for _, n := range got {
			if !mains[n] {
				t.Fatalf("%s offers %q, not a repos/<x>/main checkout", name, n)
			}
		}
	}
}
