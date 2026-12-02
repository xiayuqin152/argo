package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"

	"loom/internal/discover"
	"loom/internal/workspace"
)

func TestWorkspaceFocusAPI(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	a, b := e.repos()
	var v wsView
	e.createProject("关注项目", []string{a, b}, &v)
	var other wsView
	e.api(http.MethodPost, "/api/workspaces", map[string]any{"projectId": v.ProjectID, "name": "另一个需求"}, &other)
	if v.Focus == nil || len(v.Focus) != 0 || other.Focus == nil || len(other.Focus) != 0 {
		t.Fatalf("new workspaces must return an explicit empty focus: %+v %+v", v.Focus, other.Focus)
	}
	e.api(http.MethodPut, "/api/workspaces/"+v.ID, map[string]any{"focus": []string{b}}, &v)
	if !reflect.DeepEqual(v.Focus, []string{b}) || len(v.Roots) != 2 {
		t.Fatalf("focus: %+v roots %+v", v.Focus, v.Roots)
	}
	// A rename leaves the selection alone.
	e.api(http.MethodPut, "/api/workspaces/"+v.ID, map[string]any{"name": "关注项目改名"}, &v)
	if v.Name != "关注项目改名" || !reflect.DeepEqual(v.Focus, []string{b}) {
		t.Fatalf("rename: %+v", v)
	}
	// The sibling workspace is independent.
	var list []wsView
	e.api(http.MethodGet, "/api/workspaces", nil, &list)
	for _, got := range list {
		if got.ID == other.ID && len(got.Focus) != 0 {
			t.Fatalf("sibling focus changed: %+v", got.Focus)
		}
	}
	// Only registered Project roots are acceptable.
	if w := e.do(http.MethodPut, "/api/workspaces/"+v.ID, map[string]any{"focus": []string{filepath.Join(e.home, "nope")}}, bearer); w.Code != http.StatusBadRequest {
		t.Fatalf("unregistered focus: %d %s", w.Code, w.Body)
	}
	// An empty selection is explicit and both fields may be omitted only when
	// at least one is present.
	e.api(http.MethodPut, "/api/workspaces/"+v.ID, map[string]any{"focus": []string{}}, &v)
	if v.Focus == nil || len(v.Focus) != 0 {
		t.Fatalf("empty focus: %+v", v.Focus)
	}
	if w := e.do(http.MethodPut, "/api/workspaces/"+v.ID, map[string]any{}, bearer); w.Code != http.StatusBadRequest {
		t.Fatalf("empty request: %d %s", w.Code, w.Body)
	}
}

func TestWorkspacesCRUDWithGitInfo(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	a, b := e.repos()
	plain := filepath.Join(e.home, "notes")
	os.MkdirAll(plain, 0755)
	git(t, b, "checkout", "-qb", "feature")
	var v wsView
	e.createProject("需求 A", []string{a, b, plain}, &v)
	if v.Name != "需求 A" || len(v.Roots) != 3 || v.Tasks == nil || len(v.Tasks) != 0 {
		t.Fatalf("created: %+v", v)
	}
	// Branches come from HEAD; dirtiness is left to /api/git/status.
	if r := v.Roots[0]; r.Name != "main" || r.Kind != "repo" || r.Repo != a || r.Git == nil || r.Git.Branch != "master" || r.Git.Dirty != nil {
		t.Fatalf("root a: %+v %+v", r, r.Git)
	}
	if r := v.Roots[1]; r.Name != "b" || r.Kind != "repo" || r.Git == nil || r.Git.Branch != "feature" {
		t.Fatalf("root b: %+v", r)
	}
	if r := v.Roots[2]; r.Git != nil || r.Name != "notes" || r.Kind != "folder" || r.Repo != "" {
		t.Fatalf("plain root: %+v", r)
	}
	for _, bad := range []struct {
		body  map[string]any
		field string
	}{
		{map[string]any{"name": "x", "roots": []string{a}}, "roots"},
		{map[string]any{"name": "x", "roots": nil}, "roots"},
		{map[string]any{"name": "x", "container": nil}, "container"},
		{map[string]any{"name": "x", "worktree": map[string]any{"branch": "forbidden"}}, "worktree"},
		{map[string]any{"name": "x", "unknown": 1}, "unknown"},
	} {
		want := "不支持的字段 " + bad.field
		if w := e.do(http.MethodPost, "/api/workspaces", bad.body, bearer); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), want) {
			t.Fatalf("POST unknown field %s: %d %s", bad.field, w.Code, w.Body)
		}
		if w := e.do(http.MethodPut, "/api/workspaces/"+v.ID, bad.body, bearer); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), want) {
			t.Fatalf("PUT unknown field %s: %d %s", bad.field, w.Code, w.Body)
		}
	}
	e.api(http.MethodPut, "/api/workspaces/"+v.ID, map[string]any{"name": "only name"}, &v)
	if v.Name != "only name" || len(v.Roots) != 3 {
		t.Fatalf("rename changed directories: %+v", v)
	}

	var list []wsView
	e.api(http.MethodGet, "/api/workspaces", nil, &list)
	if len(list) != 1 || list[0].ID != v.ID {
		t.Fatalf("list: %+v", list)
	}
	path := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom", "workspaces.json")
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("workspaces.json: %v %v", info, err)
	}
	e.api(http.MethodDelete, "/api/workspaces/"+v.ID, nil, nil)
	if w := e.do(http.MethodDelete, "/api/workspaces/"+v.ID, nil, bearer); w.Code != http.StatusNotFound {
		t.Fatalf("delete again: %d", w.Code)
	}
	if _, err := os.Stat(b); err != nil {
		t.Fatal("deleting a workspace removed its folder")
	}
	if w := e.do(http.MethodGet, "/api/git/status?ws=nope", nil, bearer); w.Code != http.StatusNotFound {
		t.Fatalf("unknown ws: %d", w.Code)
	}
}

// container makes ~/ws/{AGENTS.md, repos/a/main, repos/a/worktrees/feat,
// repos/b/main, repos/b/worktrees/feat, repos/flat/svc} with real git
// checkouts and worktrees.
func (e *env) container() string {
	t := e.t
	c := filepath.Join(e.home, "ws")
	write(t, filepath.Join(c, "AGENTS.md"), "# agents\n")
	for _, repo := range []string{"a", "b"} {
		main := filepath.Join(c, "repos", repo, "main")
		write(t, filepath.Join(main, "lib.go"), "package "+repo+"\n\nfunc "+strings.ToUpper(repo)+"Helper() {}\n")
		git(t, main, "init", "-q")
		git(t, main, "add", "-A")
		git(t, main, "commit", "-qm", "init")
		git(t, main, "worktree", "add", "-q", "-b", "feat", filepath.Join(c, "repos", repo, "worktrees", "feat"))
	}
	svc := filepath.Join(c, "repos", "flat", "svc")
	write(t, filepath.Join(svc, "main.py"), "def serve():\n    pass\n")
	git(t, svc, "init", "-q")
	git(t, svc, "add", "-A")
	git(t, svc, "commit", "-qm", "init")
	return c
}

// Only the Workspace create/update bodies are strict; other endpoints keep
// ignoring fields they do not know (older clients may send extras).
func TestStrictWorkspaceBodiesDoNotTightenOtherEndpoints(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	var created struct{ Project struct{ ID string } }
	if w := e.do(http.MethodPost, "/api/projects", map[string]any{"name": "p", "path": e.home, "extra": 1}, bearer); w.Code != http.StatusOK {
		t.Fatalf("project with an extra field: %d %s", w.Code, w.Body)
	} else if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if w := e.do(http.MethodPost, "/api/workspaces", map[string]any{"projectId": created.Project.ID, "name": "w"}, bearer); w.Code != http.StatusOK {
		t.Fatalf("plain workspace: %d %s", w.Code, w.Body)
	}
	if w := e.do(http.MethodPost, "/api/workspaces", map[string]any{"projectId": "missing", "name": "w", "roots": 1}, bearer); w.Code != http.StatusBadRequest {
		t.Fatalf("unknown field is checked before the project: %d %s", w.Code, w.Body)
	}
}

func TestBrowseListsFoldersHiddenLast(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	for _, d := range []string{"Zeta", "alpha", ".hidden", "beta"} {
		os.MkdirAll(filepath.Join(e.home, d), 0755)
	}
	write(t, filepath.Join(e.home, "file.txt"), "x")
	var v struct {
		Path    string        `json:"path"`
		Parent  string        `json:"parent"`
		Entries []browseEntry `json:"entries"`
	}
	e.api(http.MethodGet, "/api/browse", nil, &v)
	var names []string
	for _, x := range v.Entries {
		names = append(names, x.Name)
	}
	if strings.Join(names, ",") != "alpha,beta,Zeta,.hidden" || v.Path != e.home || v.Parent != filepath.Dir(e.home) {
		t.Fatalf("browse home: %+v", v)
	}
	e.api(http.MethodGet, "/api/browse?path="+url.QueryEscape(filepath.Join(e.home, "alpha")), nil, &v)
	if v.Parent != e.home || len(v.Entries) != 0 {
		t.Fatalf("browse alpha: %+v", v)
	}
}

// B-12: files=1 also lists regular files (and links to them) with their
// size, for the browser's 「从开发机选择…」; folders still come first and a
// dangling link or a FIFO is not offered. Without files=1 nothing changes.
func TestBrowseFilesListsRegularFilesWithSize(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	dir := filepath.Join(e.home, "up")
	os.MkdirAll(filepath.Join(dir, "sub"), 0755)
	write(t, filepath.Join(dir, "a*b?[c].csv"), "12345")
	if err := os.Symlink(filepath.Join(dir, "a*b?[c].csv"), filepath.Join(dir, "link.csv")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "gone"), filepath.Join(dir, "dangling")); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(dir, "pipe"), 0600); err != nil {
		t.Fatal(err)
	}
	var v struct {
		Entries []browseEntry `json:"entries"`
	}
	e.api(http.MethodGet, "/api/browse?files=1&path="+url.QueryEscape(dir), nil, &v)
	got := []string{}
	for _, x := range v.Entries {
		got = append(got, fmt.Sprintf("%s:%v:%d", x.Name, x.Dir, x.Size))
	}
	if strings.Join(got, ",") != "sub:true:0,a*b?[c].csv:false:5,link.csv:false:5" {
		t.Fatalf("files=1: %v", got)
	}
	e.api(http.MethodGet, "/api/browse?path="+url.QueryEscape(dir), nil, &v)
	if len(v.Entries) != 1 || v.Entries[0].Name != "sub" {
		t.Fatalf("without files=1: %+v", v.Entries)
	}
}

func TestStat(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	a, _ := e.repos()
	id := e.workspace(a)
	var st struct {
		Path  string `json:"path"`
		Dir   bool   `json:"dir"`
		Size  int64  `json:"size"`
		Mtime int64  `json:"mtime"`
	}
	e.api(http.MethodGet, "/api/stat?ws="+id+"&path="+url.QueryEscape(a+"/src/../README.md"), nil, &st)
	if st.Dir || st.Size != 4 || st.Path != a+"/README.md" || st.Mtime == 0 {
		t.Fatalf("stat file: %+v", st)
	}
	e.api(http.MethodGet, "/api/stat?ws="+id+"&path="+url.QueryEscape(a+"/src"), nil, &st)
	if !st.Dir || st.Size != 0 {
		t.Fatalf("stat dir: %+v", st)
	}
	if w := e.do(http.MethodGet, "/api/stat?ws="+id+"&path="+url.QueryEscape(a+"/nope.txt"), nil, bearer); w.Code != http.StatusNotFound {
		t.Fatalf("stat missing: %d", w.Code)
	}
}

func TestGitStatusWithRootsScope(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	a, b := e.repos()
	plain := filepath.Join(e.home, "notes")
	os.MkdirAll(plain, 0755)
	write(t, filepath.Join(a, "README.md"), "# changed\n")
	write(t, filepath.Join(a, "new.txt"), "n")
	git(t, a, "add", "new.txt")
	write(t, filepath.Join(a, "untracked.txt"), "u")
	os.Remove(filepath.Join(b, "lib", "util.go"))
	git(t, b, "checkout", "-qb", "feature")
	id := e.workspace(a, b, plain)
	var list []repoStatus
	e.api(http.MethodGet, "/api/git/status?ws="+id, nil, &list)
	if len(list) != 2 || list[0].Root != a || list[0].Branch != "master" || list[1].Branch != "feature" {
		t.Fatalf("status: %+v", list)
	}
	got := map[string]string{}
	for _, f := range list[0].Files {
		s := f.Status
		if f.Staged {
			s += "+"
		}
		got[filepath.Base(f.Path)] = s
	}
	if got["README.md"] != "M" || got["new.txt"] != "A+" || got["untracked.txt"] != "?" || len(got) != 3 {
		t.Fatalf("files: %v", got)
	}
	if len(list[1].Files) != 1 || list[1].Files[0].Status != "D" || list[1].Files[0].Path != filepath.Join(b, "lib", "util.go") {
		t.Fatalf("deleted: %+v", list[1].Files)
	}
	e.api(http.MethodGet, "/api/git/status?ws="+id+"&roots="+url.QueryEscape(b+"/"), nil, &list)
	if len(list) != 1 || list[0].Root != b {
		t.Fatalf("scoped: %+v", list)
	}
	for _, roots := range []string{filepath.Join(a, "src"), a + ",", e.home, a + "," + filepath.Join(e.home, "other"), "relative"} {
		if w := e.do(http.MethodGet, "/api/git/status?ws="+id+"&roots="+url.QueryEscape(roots), nil, bearer); w.Code != http.StatusForbidden {
			t.Errorf("roots %q: %d %s, want 403", roots, w.Code, w.Body)
		}
	}
}

func TestEditorEndpointsAreGone(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	a, _ := e.repos()
	id := e.workspace(a)
	q := "?ws=" + id + "&path=" + url.QueryEscape(a+"/README.md")
	for _, c := range []struct{ method, path string }{
		{http.MethodGet, "/api/tree" + q}, {http.MethodGet, "/api/file" + q}, {http.MethodPut, "/api/file" + q},
		{http.MethodPost, "/api/file/create"}, {http.MethodPost, "/api/file/rename"}, {http.MethodPost, "/api/file/delete"},
		{http.MethodGet, "/api/find?ws=" + id + "&q=a"}, {http.MethodGet, "/api/search?ws=" + id}, {http.MethodGet, "/api/git/show" + q},
	} {
		if w := e.do(c.method, c.path, map[string]any{"ws": id, "path": a + "/x", "content": "x"}, bearer); w.Code != http.StatusNotFound {
			t.Errorf("%s %s: %d, want 404", c.method, c.path, w.Code)
		}
	}
	if _, err := os.Stat(a + "/x"); !os.IsNotExist(err) {
		t.Fatal("a removed endpoint wrote a file")
	}
}

func TestManualMembershipPreservesLegacyAndOfflineRoots(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	c := e.container()
	v := e.projectFixture(c, "legacy")
	id := v.ID
	original, _ := e.s.WS.Get(id)
	unselected := filepath.Join(c, "repos/never-selected/main")
	write(t, filepath.Join(unselected, "x"), "x")
	git(t, unselected, "init", "-q")
	var loaded []wsView
	e.api(http.MethodGet, "/api/workspaces", nil, &loaded)
	if len(loaded) != 1 || len(loaded[0].Roots) != len(original.Roots) {
		t.Fatal("load changed saved membership")
	}
	offline := original.Roots[1].Path
	os.Rename(offline, offline+"-offline")
	paths := original.Paths()
	missing := filepath.Join(e.home, "missing")
	bad := e.do(http.MethodPost, "/api/projects/"+v.ProjectID+"/roots", map[string]any{"path": missing}, bearer)
	if bad.Code != http.StatusBadRequest {
		t.Fatalf("invalid new root %d %s", bad.Code, bad.Body)
	}
	unchanged, _ := e.s.WS.Get(id)
	if !unchanged.Updated.Equal(original.Updated) || unchanged.Name != original.Name {
		t.Fatal("failed addition changed workspace")
	}
	extra := filepath.Join(e.home, "manual")
	os.MkdirAll(extra, 0755)
	e.api(http.MethodPost, "/api/projects/"+v.ProjectID+"/roots", map[string]any{"path": extra}, nil)
	var refreshed []wsView
	e.api(http.MethodGet, "/api/workspaces", nil, &refreshed)
	v = refreshed[0]
	if v.ID != id || len(v.Roots) != len(paths)+1 {
		t.Fatalf("manual conversion %+v", v)
	}
	for i, p := range paths {
		if v.Roots[i].Path != p {
			t.Fatalf("retained context %d: %s", i, v.Roots[i].Path)
		}
	}
	e.api(http.MethodGet, "/api/workspaces", nil, &loaded)
	if len(loaded[0].Roots) != len(v.Roots) {
		t.Fatal("manual membership not persisted")
	}
}

func TestManualParentFolderAgentAndTask(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	fakeAgent(t, e)
	parent := filepath.Join(e.home, "projects")
	var repoPaths []string
	for i := 0; i < 30; i++ {
		p := filepath.Join(parent, fmt.Sprintf("repo-%02d", i))
		write(t, filepath.Join(p, "file.txt"), "fixture")
		git(t, p, "init", "-q")
		git(t, p, "add", ".")
		git(t, p, "commit", "-qm", "init")
		repoPaths = append(repoPaths, p)
	}
	var v wsView
	e.createProject("manual", []string{parent}, &v)
	if len(v.Roots) != 1 || v.Roots[0].Kind != "folder" || v.Roots[0].Path != parent {
		t.Fatalf("parent expanded %+v", v)
	}
	var term terminalView
	e.api(http.MethodPost, "/api/agents", map[string]any{"ws": v.ID, "cwd": parent, "context": "root:" + parent, "profile": "Fake CC"}, &term)
	e.api(http.MethodPut, "/api/terminals/"+term.ID, map[string]any{"title": "keep title"}, nil)
	e.api(http.MethodPost, "/api/projects/"+v.ProjectID+"/roots", map[string]any{"path": repoPaths[6]}, nil)
	var retained terminalView
	e.api(http.MethodGet, "/api/terminals/"+term.ID, nil, &retained)
	if retained.ID != term.ID || retained.Title != "keep title" || retained.CWD != parent || retained.Context != "root:"+parent {
		t.Fatalf("terminal changed %+v", retained)
	}
	var task wsTaskView
	e.api(http.MethodPost, "/api/workspaces/"+v.ID+"/tasks", map[string]any{"name": "t20", "repos": []string{repoPaths[6]}}, &task)
	if len(task.Workspace.Roots) != 3 || len(taskOf(task.Workspace, "t20")) != 1 {
		t.Fatalf("task imported unrelated repo %+v", task)
	}
	e.api(http.MethodDelete, "/api/terminals/"+term.ID, nil, nil)
}

func TestManualGitMetadata(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	init := func(p string) {
		write(t, filepath.Join(p, "file.txt"), "x")
		git(t, p, "init", "-q")
		git(t, p, "add", ".")
		git(t, p, "commit", "-qm", "init")
	}
	main := filepath.Join(e.home, "main")
	independent := filepath.Join(e.home, "worktrees/independent")
	init(main)
	init(independent)
	var v wsView
	e.createProject("independent", []string{main, independent}, &v)
	for _, r := range v.Roots {
		if r.Kind != "repo" || r.Worktree != "" {
			t.Fatalf("pathname classified as worktree %+v", r)
		}
	}
	linked := filepath.Join(e.home, "arbitrary/linked")
	git(t, main, "worktree", "add", "-qb", "topic", linked)
	e.api(http.MethodPost, "/api/projects/"+v.ProjectID+"/roots", map[string]any{"path": linked}, nil)
	var refreshed []wsView
	e.api(http.MethodGet, "/api/workspaces", nil, &refreshed)
	v = refreshed[0]
	if v.Roots[2].Kind != "worktree" || v.Roots[2].Repo != v.Roots[0].Repo || v.Roots[2].Git.Branch != "topic" {
		t.Fatalf("real linked grouping %+v", v.Roots)
	}
	git(t, independent, "-c", "protocol.file.allow=always", "submodule", "add", "-q", main, "module")
	module := filepath.Join(independent, "module")
	var sub wsView
	e.createProject("module", []string{module}, &sub)
	if sub.Roots[0].Kind != "repo" {
		t.Fatalf("submodule became linked worktree %+v", sub)
	}
}

func TestIndependentSameNameRepositories(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	var paths []string
	for _, name := range []string{"one", "two"} {
		p := filepath.Join(e.home, name, "svc")
		write(t, filepath.Join(p, "file.txt"), name)
		git(t, p, "init", "-q")
		git(t, p, "add", ".")
		git(t, p, "commit", "-qm", "init")
		paths = append(paths, p)
	}
	var v wsView
	e.createProject("twins", paths, &v)
	if len(v.Roots) != 2 || v.Roots[0].Repo == v.Roots[1].Repo || v.Roots[0].Name == v.Roots[1].Name {
		t.Fatalf("independent identities %+v", v.Roots)
	}
	var task wsTaskView
	e.api(http.MethodPost, "/api/workspaces/"+v.ID+"/tasks", map[string]any{"name": "shared-task", "repos": []string{paths[0]}}, &task)
	e.api(http.MethodPost, "/api/workspaces/"+v.ID+"/tasks/shared-task/repos", map[string]any{"repo": paths[1]}, &task)
	if len(taskOf(task.Workspace, "shared-task")) != 2 {
		t.Fatalf("independent repo append %+v", task)
	}
	if response := e.do(http.MethodPost, "/api/workspaces/"+v.ID+"/tasks/shared-task/repos", map[string]any{"repo": paths[0]}, bearer); response.Code != http.StatusConflict {
		t.Fatalf("same Git identity duplicate %d %s", response.Code, response.Body)
	}
}

func detailsAPI(t *testing.T, e *env, method, target string, body, out any, revision string) {
	t.Helper()
	w := e.do(method, target, body, bearer, func(r *http.Request) { r.Header.Set("If-Match", revision) })
	if w.Code != http.StatusOK {
		t.Fatalf("%s %s: %d %s", method, target, w.Code, w.Body)
	}
	if out != nil {
		if err := json.Unmarshal(w.Body.Bytes(), out); err != nil {
			t.Fatalf("%s %s: %v %s", method, target, err, w.Body)
		}
	}
}

// WN: 「工作区详情」——一份 Markdown 备注和一组带标题的需求/MR/文档链接，
// 存进工作区记录本身（列表只带摘要），校验、上限、删除与恢复都走真实 API。
func TestWorkspaceDetailsAPI(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	repo, _ := e.repos()
	var ws wsView
	e.createProject("详情项目", []string{repo}, &ws)
	notesURL := "/api/workspaces/" + ws.ID + "/notes"
	linksURL := "/api/workspaces/" + ws.ID + "/links"

	type detailsBody struct {
		OK       bool             `json:"ok"`
		Text     string           `json:"text"`
		Links    []workspace.Link `json:"links"`
		Revision string           `json:"revision"`
		Details  struct {
			Notes bool `json:"notes"`
			Links int  `json:"links"`
		} `json:"details"`
	}

	var note struct {
		Text     string `json:"text"`
		Revision string `json:"revision"`
	}
	e.api(http.MethodGet, notesURL, nil, &note)
	if note.Text != "" || note.Revision == "" {
		t.Fatalf("a new workspace has a note or no revision: %+v", note)
	}
	var saved detailsBody
	detailsAPI(t, e, http.MethodPut, notesURL, map[string]any{"text": "  # 结论\r\n- 等 **SCM**  \r\n"}, &saved, note.Revision)
	if saved.Text != "# 结论\n- 等 **SCM**" || !saved.Details.Notes || saved.Details.Links != 0 {
		t.Fatalf("saved note: %+v", saved)
	}
	e.api(http.MethodGet, notesURL, nil, &note)
	if note.Text != "# 结论\n- 等 **SCM**" {
		t.Fatalf("read note: %q", note.Text)
	}

	// The list carries the marker only, never the note text.
	var list []wsView
	e.api(http.MethodGet, "/api/workspaces", nil, &list)
	raw, _ := json.Marshal(list)
	if len(list) != 1 || !list[0].Details.Notes || strings.Contains(string(raw), "等 **SCM**") {
		t.Fatalf("workspace list details: %s", raw)
	}
	// The note itself lives in workspaces.json with the workspace record.
	stored, err := os.ReadFile(filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom", "workspaces.json"))
	if err != nil || !strings.Contains(string(stored), "等 **SCM**") {
		t.Fatalf("workspaces.json note: %v %s", err, stored)
	}

	for _, bad := range []struct {
		body  map[string]any
		match string
	}{
		{map[string]any{}, "需要备注文字"},
		{map[string]any{"text": strings.Repeat("字", 20001)}, "备注最多"},
		{map[string]any{"text": "a\x07b"}, "控制字符"},
		{map[string]any{"text": "x", "unknown": 1}, "不支持的字段"},
	} {
		if w := e.do(http.MethodPut, notesURL, bad.body, bearer); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), bad.match) {
			t.Fatalf("PUT note %v: %d %s", bad.body, w.Code, w.Body)
		}
	}

	detailsAPI(t, e, http.MethodPost, linksURL, map[string]any{"kind": "mr", "title": " 账单 MR ", "url": "https://code.example.com/demo/svc-api/merge_requests/11"}, &saved, saved.Revision)
	if len(saved.Links) != 1 || saved.Links[0].ID == "" || saved.Links[0].Title != "账单 MR" || !saved.Details.Notes || saved.Details.Links != 1 {
		t.Fatalf("added link: %+v", saved)
	}
	linkID := saved.Links[0].ID
	var links struct {
		Links    []workspace.Link `json:"links"`
		Revision string           `json:"revision"`
	}
	e.api(http.MethodGet, linksURL, nil, &links)
	if len(links.Links) != 1 || links.Links[0].URL != "https://code.example.com/demo/svc-api/merge_requests/11" || links.Revision != saved.Revision {
		t.Fatalf("links list: %+v", links)
	}
	for _, bad := range []struct {
		body  map[string]any
		match string
	}{
		{map[string]any{"kind": "issue", "title": "t", "url": "https://example.com"}, "链接类型"},
		{map[string]any{"kind": "doc", "title": " ", "url": "https://example.com"}, "链接标题"},
		{map[string]any{"kind": "doc", "title": "t", "url": "ftp://example.com/x"}, "http(s)"},
		{map[string]any{"kind": "doc", "title": "t", "url": "https://example.com", "id": "mine"}, "不支持的字段"},
	} {
		if w := e.do(http.MethodPost, linksURL, bad.body, bearer); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), bad.match) {
			t.Fatalf("POST link %v: %d %s", bad.body, w.Code, w.Body)
		}
	}

	detailsAPI(t, e, http.MethodDelete, linksURL+"/"+linkID, nil, &saved, links.Revision)
	if len(saved.Links) != 0 || saved.Details.Links != 0 || !saved.Details.Notes {
		t.Fatalf("removed link: %+v", saved)
	}
	if w := e.do(http.MethodDelete, linksURL+"/"+linkID, nil, bearer, func(r *http.Request) { r.Header.Set("If-Match", saved.Revision) }); w.Code != http.StatusNotFound || !strings.Contains(w.Body.String(), "链接不存在") {
		t.Fatalf("remove again: %d %s", w.Code, w.Body)
	}
	// Unknown workspaces are the ordinary 404, not a details-specific path.
	for _, target := range []string{"/api/workspaces/missing/notes", "/api/workspaces/missing/links"} {
		if w := e.do(http.MethodGet, target, nil, bearer); w.Code != http.StatusNotFound {
			t.Fatalf("GET %s: %d", target, w.Code)
		}
	}

	// Deleting the workspace takes the note and links; restoring its backup
	// brings them back with the record.
	detailsAPI(t, e, http.MethodPost, linksURL, map[string]any{"kind": "doc", "title": "技术方案", "url": "https://examplecorp.docs.example.com/docx/tech"}, &saved, saved.Revision)
	e.api(http.MethodDelete, "/api/workspaces/"+ws.ID, nil, nil)
	if w := e.do(http.MethodGet, notesURL, nil, bearer); w.Code != http.StatusNotFound {
		t.Fatalf("notes after delete: %d", w.Code)
	}
	var deleted []struct{ Name string }
	e.api(http.MethodGet, "/api/workspaces/deleted", nil, &deleted)
	if len(deleted) != 1 {
		t.Fatalf("deleted backups: %+v", deleted)
	}
	e.api(http.MethodPost, "/api/workspaces/deleted/"+url.PathEscape(deleted[0].Name)+"/restore", nil, nil)
	e.api(http.MethodGet, notesURL, nil, &note)
	e.api(http.MethodGet, linksURL, nil, &links)
	if note.Text != "# 结论\n- 等 **SCM**" || len(links.Links) != 1 || links.Links[0].Title != "技术方案" {
		t.Fatalf("restored details: %q %+v", note.Text, links)
	}
}

func TestWorkspaceDetailsRevisionAPI(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	repo, _ := e.repos()
	var ws wsView
	e.createProject("并发备注", []string{repo}, &ws)
	notesURL := "/api/workspaces/" + ws.ID + "/notes"
	linksURL := "/api/workspaces/" + ws.ID + "/links"
	type snapshot struct {
		Text     string           `json:"text"`
		Links    []workspace.Link `json:"links"`
		Revision string           `json:"revision"`
	}
	var initial snapshot
	e.api(http.MethodGet, notesURL, nil, &initial)
	detailsAPI(t, e, http.MethodPut, notesURL, map[string]any{"text": "# 起点\n- 用户的第一版"}, nil, initial.Revision)
	var userView, agentView snapshot
	e.api(http.MethodGet, notesURL, nil, &userView)
	e.api(http.MethodGet, notesURL, nil, &agentView)
	detailsAPI(t, e, http.MethodPut, notesURL, map[string]any{"text": agentView.Text + "\n- Agent：MR 已合并"}, nil, agentView.Revision)

	match := func(revision string) reqOpt {
		return func(r *http.Request) { r.Header.Set("If-Match", revision) }
	}
	conflictResponse := e.do(http.MethodPut, notesURL, map[string]any{"text": userView.Text + "\n- 用户：补充排期"}, bearer, match(userView.Revision))
	if conflictResponse.Code != http.StatusConflict {
		t.Fatalf("stale user save: %d %s", conflictResponse.Code, conflictResponse.Body)
	}
	var conflict struct {
		Code    string   `json:"code"`
		Current snapshot `json:"current"`
	}
	if err := json.Unmarshal(conflictResponse.Body.Bytes(), &conflict); err != nil || conflict.Code != "details_changed" || !strings.Contains(conflict.Current.Text, "Agent：MR 已合并") {
		t.Fatalf("conflict body: %v %+v", err, conflict)
	}
	var final snapshot
	e.api(http.MethodGet, notesURL, nil, &final)
	if final.Text != conflict.Current.Text || final.Revision != conflict.Current.Revision {
		t.Fatalf("409 did not carry the current snapshot: %+v %+v", final, conflict.Current)
	}
	if w := e.do(http.MethodPut, notesURL, map[string]any{"text": "无基线"}, bearer); w.Code != http.StatusPreconditionRequired {
		t.Fatalf("write without If-Match: %d %s", w.Code, w.Body)
	}
	detailsAPI(t, e, http.MethodPut, notesURL, map[string]any{"text": "用户明确覆盖"}, nil, workspace.DetailsForce)

	var links snapshot
	e.api(http.MethodGet, linksURL, nil, &links)
	detailsAPI(t, e, http.MethodPost, linksURL, map[string]any{"kind": "doc", "title": "技术方案", "url": "https://example.com/design"}, &final, links.Revision)
	staleLinks := final.Revision
	linkID := final.Links[0].ID
	if w := e.do(http.MethodPost, linksURL, map[string]any{"kind": "doc", "title": "迟到链接", "url": "https://example.com/late"}, bearer, match(links.Revision)); w.Code != http.StatusConflict {
		t.Fatalf("stale link add: %d %s", w.Code, w.Body)
	}
	detailsAPI(t, e, http.MethodPut, notesURL, map[string]any{"text": "链接之后备注又变了"}, &final, staleLinks)
	if w := e.do(http.MethodDelete, linksURL+"/"+linkID, nil, bearer, match(staleLinks)); w.Code != http.StatusConflict {
		t.Fatalf("stale link removal: %d %s", w.Code, w.Body)
	}
	detailsAPI(t, e, http.MethodDelete, linksURL+"/"+linkID, nil, &final, final.Revision)
	if len(final.Links) != 0 {
		t.Fatalf("forced removal left links: %+v", final.Links)
	}
}

func TestWorkspaceListEmptyJSONAndSharedProjectDedup(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)

	// Empty workspace list must serialize as JSON [] (not null).
	w := e.do(http.MethodGet, "/api/workspaces", nil, bearer)
	if w.Code != http.StatusOK {
		t.Fatalf("GET /api/workspaces empty: %d %s", w.Code, w.Body)
	}
	if strings.TrimSpace(w.Body.String()) != "[]" {
		t.Fatalf("empty workspace list JSON = %q, want []", strings.TrimSpace(w.Body.String()))
	}

	// Build diverse roots: normal git repo, linked worktree, detached HEAD repo,
	// plain non-git folder, symlink to a separate git repo, and a root removed later.
	repoA, repoDetached := e.repos()
	git(t, repoDetached, "checkout", "-q", "--detach", "HEAD")
	detachedSHA := git(t, repoDetached, "rev-parse", "--short=8", "HEAD")

	wt := filepath.Join(e.home, "wt-topic")
	git(t, repoA, "worktree", "add", "-qb", "topic", wt)

	plain := filepath.Join(e.home, "plain")
	if err := os.MkdirAll(plain, 0755); err != nil {
		t.Fatal(err)
	}
	symTarget := filepath.Join(e.home, "sym-target")
	write(t, filepath.Join(symTarget, "f.txt"), "ok\n")
	git(t, symTarget, "init", "-q")
	git(t, symTarget, "add", ".")
	git(t, symTarget, "commit", "-qm", "init")
	git(t, symTarget, "checkout", "-qb", "symbranch")
	linkRepo := filepath.Join(e.home, "link-sym")
	if err := os.Symlink(symTarget, linkRepo); err != nil {
		t.Fatal(err)
	}
	vanish := filepath.Join(e.home, "vanish")
	if err := os.MkdirAll(vanish, 0755); err != nil {
		t.Fatal(err)
	}

	var first wsView
	e.createProject("共享项目", []string{repoA, wt, repoDetached, plain, linkRepo, vanish}, &first)
	var second, third wsView
	e.api(http.MethodPost, "/api/workspaces", map[string]any{"projectId": first.ProjectID, "name": "需求二"}, &second)
	e.api(http.MethodPost, "/api/workspaces", map[string]any{"projectId": first.ProjectID, "name": "需求三"}, &third)

	// Remove vanish after registration so Missing is true on list.
	if err := os.RemoveAll(vanish); err != nil {
		t.Fatal(err)
	}

	var list []workspaceView
	e.api(http.MethodGet, "/api/workspaces", nil, &list)
	if len(list) != 3 {
		t.Fatalf("list len = %d, want 3", len(list))
	}

	// Each workspace view in the deduplicated list must match single-workspace view().
	rawList, err := e.s.WS.List()
	if err != nil {
		t.Fatal(err)
	}
	for i, ws := range rawList {
		want := view(ws)
		wantJSON, _ := json.Marshal(want)
		gotJSON, _ := json.Marshal(list[i])
		if string(gotJSON) != string(wantJSON) {
			t.Fatalf("workspace %d mismatch:\ngot:  %s\nwant: %s", i, gotJSON, wantJSON)
		}
		byPath := map[string]rootView{}
		for _, r := range list[i].Roots {
			byPath[r.Path] = r
		}
		if r := byPath[repoA]; r.Missing || r.Git == nil || r.Git.Branch != "master" {
			t.Fatalf("repoA: %+v %+v", r, r.Git)
		}
		if r := byPath[wt]; r.Missing || r.Git == nil || r.Git.Branch != "topic" {
			t.Fatalf("wt: %+v %+v", r, r.Git)
		}
		if r := byPath[repoDetached]; r.Missing || r.Git == nil || r.Git.Branch != detachedSHA {
			t.Fatalf("detached: %+v %+v (want %s)", r, r.Git, detachedSHA)
		}
		if r := byPath[plain]; r.Missing || r.Git != nil {
			t.Fatalf("plain: %+v %+v", r, r.Git)
		}
		// createProject may resolve symlink paths to symTarget or keep linkRepo.
		symRoot, ok := byPath[linkRepo]
		if !ok {
			symRoot = byPath[symTarget]
		}
		if symRoot.Path == "" || symRoot.Missing || symRoot.Git == nil || symRoot.Git.Branch != "symbranch" {
			t.Fatalf("symlink root: %+v %+v", symRoot, symRoot.Git)
		}
		if r := byPath[vanish]; !r.Missing || r.Git != nil {
			t.Fatalf("vanish: %+v %+v", r, r.Git)
		}
	}
}

func TestWorkspaceMissingPathsEdgeCasesAndNoAliasing(t *testing.T) {
	dir := t.TempDir()
	repo := filepath.Join(dir, "repo")
	write(t, filepath.Join(repo, "README.md"), "hi\n")
	git(t, repo, "init", "-q")
	git(t, repo, "add", ".")
	git(t, repo, "commit", "-qm", "init")

	plain := filepath.Join(dir, "plain")
	if err := os.MkdirAll(plain, 0755); err != nil {
		t.Fatal(err)
	}
	dangling := filepath.Join(dir, "dangling")
	if err := os.Symlink(filepath.Join(dir, "does-not-exist"), dangling); err != nil {
		t.Fatal(err)
	}
	symRepo := filepath.Join(dir, "sym-repo")
	if err := os.Symlink(repo, symRepo); err != nil {
		t.Fatal(err)
	}
	gone := filepath.Join(dir, "gone")
	// A path containing ".." where filepath.Join(p, ".git") cleans to repo/.git
	// even though os.Stat(p) fails with ENOENT because "ghost" does not exist.
	dotDotPath := filepath.Join(dir, "ghost") + string(os.PathSeparator) + ".." + string(os.PathSeparator) + "repo"

	// When all paths exist and are valid git roots in heads, missingPaths returns nil.
	headsOnlyValid := discover.GitInfo([]string{repo, symRepo})
	if m := missingPaths([]string{repo, symRepo}, headsOnlyValid); m != nil {
		t.Fatalf("valid git root/symlink returned non-nil missing map: %v", m)
	}

	// Empty path "" and ".." paths must still call os.Stat even if present in heads.
	headsWithEdge := map[string]discover.GitHead{
		repo:       {Branch: "master"},
		"":         {Branch: "cwd"},
		dotDotPath: {Branch: "master"},
	}
	missing := missingPaths([]string{repo, "", dotDotPath, plain, dangling, gone}, headsWithEdge)
	if missing[repo] {
		t.Fatal("existing repo marked missing")
	}
	if missing[plain] {
		t.Fatal("existing plain dir marked missing")
	}
	for _, wantMissing := range []string{"", dotDotPath, dangling, gone} {
		if !missing[wantMissing] {
			t.Fatalf("path %q was not marked missing: %v", wantMissing, missing)
		}
	}

	// viewWith must allocate fresh Git, Roots, and Focus per workspace with zero aliasing.
	sharedFocus := []string{repo}
	w1 := workspace.Workspace{
		ID:    "w1",
		Focus: sharedFocus,
		Roots: []workspace.Root{{Path: repo, Name: "repo"}},
	}
	w2 := workspace.Workspace{
		ID:    "w2",
		Focus: sharedFocus,
		Roots: []workspace.Root{{Path: repo, Name: "repo"}},
	}
	v1 := viewWith(w1, headsOnlyValid, nil)
	v2 := viewWith(w2, headsOnlyValid, nil)
	v1.Focus[0] = "mutated-focus"
	v1.Roots[0].Name = "mutated-name"
	v1.Roots[0].Git.Branch = "mutated-branch"
	if v2.Focus[0] != repo {
		t.Fatalf("Focus aliased across workspaces: %v", v2.Focus)
	}
	if v2.Roots[0].Name != "repo" {
		t.Fatalf("Roots aliased across workspaces: %+v", v2.Roots)
	}
	if v2.Roots[0].Git.Branch != "master" {
		t.Fatalf("Git pointer aliased across workspaces: %+v", v2.Roots[0].Git)
	}
	// Empty roots fast-path in view() returns non-nil Focus slice.
	emptyView := view(workspace.Workspace{ID: "empty"})
	if emptyView.Focus == nil || len(emptyView.Focus) != 0 || len(emptyView.Roots) != 0 {
		t.Fatalf("empty workspace view: %+v", emptyView)
	}
}

func TestWorkspaceGitHeadCacheRejectsStaleStoreOnConcurrentCheckoutAndInvalidate(t *testing.T) {
	dir := t.TempDir()
	repo := filepath.Join(dir, "repo")
	write(t, filepath.Join(repo, "README.md"), "hi\n")
	git(t, repo, "init", "-q", "-b", "main")
	git(t, repo, "add", ".")
	git(t, repo, "commit", "-qm", "init")

	wt := filepath.Join(dir, "wt")
	git(t, repo, "worktree", "add", "-q", "-b", "wt-old", wt)

	cache := newGitHeadCache()
	origGitInfo := workspaceGitInfo
	t.Cleanup(func() { workspaceGitInfo = origGitInfo })

	// Case 1: concurrent git checkout + OnGit invalidate(repo) happens after
	// workspaceGitInfo reads "main" and before lookup acquires c.mu to store.
	var calls int
	workspaceGitInfo = func(paths []string) map[string]discover.GitHead {
		calls++
		heads := origGitInfo(paths)
		if calls == 1 {
			git(t, repo, "checkout", "-qb", "feature")
			cache.invalidate(repo)
		}
		return heads
	}
	h1, _ := cache.lookup([]string{repo})
	if h1[repo].Branch != "main" {
		t.Fatalf("first in-flight lookup = %q, want main", h1[repo].Branch)
	}
	cache.mu.Lock()
	_, poisoned := cache.entries[repo]
	cache.mu.Unlock()
	if poisoned {
		t.Fatal("stale branch main was pinned into headCache after concurrent checkout + invalidate")
	}
	h2, _ := cache.lookup([]string{repo})
	if h2[repo].Branch != "feature" {
		t.Fatalf("second lookup = %q, want feature", h2[repo].Branch)
	}
	// Third lookup must hit the now-clean cache without calling workspaceGitInfo.
	callsBefore := calls
	h3, _ := cache.lookup([]string{repo})
	if h3[repo].Branch != "feature" || calls != callsBefore {
		t.Fatalf("third lookup = %q calls=%d (before %d), want cached feature", h3[repo].Branch, calls, callsBefore)
	}

	// Case 2: concurrent git checkout WITHOUT invalidate (caught by pre != post stamp check).
	cache.invalidate(repo)
	switched := false
	workspaceGitInfo = func(paths []string) map[string]discover.GitHead {
		heads := origGitInfo(paths)
		if !switched {
			switched = true
			git(t, repo, "checkout", "-qb", "feature2")
		}
		return heads
	}
	_, _ = cache.lookup([]string{repo})
	cache.mu.Lock()
	_, poisonedNoInv := cache.entries[repo]
	cache.mu.Unlock()
	if poisonedNoInv {
		t.Fatal("stale branch was pinned into headCache when HEAD changed between pre and post stat")
	}
	h4, _ := cache.lookup([]string{repo})
	if h4[repo].Branch != "feature2" {
		t.Fatalf("lookup after unnotified checkout = %q, want feature2", h4[repo].Branch)
	}

	// Case 3: concurrent invalidate without HEAD stat change (caught by gen check).
	cache.invalidate(repo)
	invOnce := false
	workspaceGitInfo = func(paths []string) map[string]discover.GitHead {
		if !invOnce {
			invOnce = true
			cache.invalidate(repo)
			return map[string]discover.GitHead{repo: {Branch: "synthetic-stale"}}
		}
		return origGitInfo(paths)
	}
	_, _ = cache.lookup([]string{repo})
	cache.mu.Lock()
	_, poisonedGen := cache.entries[repo]
	cache.mu.Unlock()
	if poisonedGen {
		t.Fatal("stale branch was pinned into headCache despite generation bump")
	}
	h5, _ := cache.lookup([]string{repo})
	if h5[repo].Branch != "feature2" {
		t.Fatalf("lookup after gen-guarded miss = %q, want feature2", h5[repo].Branch)
	}

	// Case 4: linked worktree concurrent checkout + invalidate is also guarded.
	wtSwitched := false
	workspaceGitInfo = func(paths []string) map[string]discover.GitHead {
		heads := origGitInfo(paths)
		if !wtSwitched {
			wtSwitched = true
			git(t, wt, "checkout", "-qb", "wt-new")
			cache.invalidate(wt)
		}
		return heads
	}
	_, _ = cache.lookup([]string{wt})
	cache.mu.Lock()
	_, poisonedWT := cache.entries[wt]
	cache.mu.Unlock()
	if poisonedWT {
		t.Fatal("linked worktree stale branch was pinned into headCache")
	}
	hWT, _ := cache.lookup([]string{wt})
	if hWT[wt].Branch != "wt-new" {
		t.Fatalf("linked worktree lookup = %q, want wt-new", hWT[wt].Branch)
	}
}
