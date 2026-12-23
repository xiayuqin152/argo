package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

type wsTaskView struct {
	Name  string `json:"name"`
	Repos []struct {
		Name      string `json:"name"`
		Repo      string `json:"repo"`
		Root      string `json:"root"`
		Path      string `json:"path"`
		Branch    string `json:"branch"`
		Base      string `json:"base"`
		Commit    string `json:"commit"`
		NewBranch bool   `json:"newBranch"`
	} `json:"repos"`
	Workspace wsView `json:"workspace"`
}

func taskOf(v wsView, name string) []string {
	for _, t := range v.Tasks {
		if t.Name == name {
			return t.Roots
		}
	}
	return nil
}

func (e *env) conflict(target string, body any) (msg, suggestion string) {
	e.t.Helper()
	w := e.do(http.MethodPost, target, body, bearer)
	if w.Code != http.StatusConflict {
		e.t.Fatalf("%s %v: %d %s, want 409", target, body, w.Code, w.Body)
	}
	var out struct{ Error, Suggestion string }
	json.Unmarshal(w.Body.Bytes(), &out)
	return out.Error, out.Suggestion
}

// Register the selected checkouts through the Project API. The v3 fixture
// supplies its own repository labels and workspace name, unlike a new project.
func (e *env) taskWorkspace(paths ...string) wsView {
	e.t.Helper()
	var result struct {
		Created []struct {
			Project   struct{ ID, Name, Path string }
			Workspace wsView
		}
	}
	e.api(http.MethodPost, "/api/projects/import", map[string]any{"name": "acme", "paths": paths}, &result)
	if len(result.Created) != 1 {
		e.t.Fatalf("imported projects: %+v", result.Created)
	}
	p, ws := result.Created[0].Project, result.Created[0].Workspace
	if p.Name != "acme" || p.Path != paths[0] || ws.ProjectID != p.ID || ws.Name != "default" || ws.Path != p.Path {
		e.t.Fatalf("initial project and workspace: %+v", result.Created[0])
	}
	return ws
}

func TestContainerTaskCreateAppendChangesDeleteAndRetire(t *testing.T) {
	if isolate(t) {
		return
	}
	e := taskMetadataEnv(t)
	// The project keeps the selected spelling. Git identifies the repository
	// and reports changed files using physical checkout paths.
	physical, err := filepath.EvalSymlinks(e.container())
	if err != nil {
		t.Fatal(err)
	}
	c := filepath.Join(e.home, "project alias")
	if err := os.Symlink(physical, c); err != nil {
		t.Fatal(err)
	}
	a, b := filepath.Join(c, "repos/a"), filepath.Join(c, "repos/b")
	mainA, mainB := filepath.Join(a, "main"), filepath.Join(b, "main")
	repoA, repoB := filepath.Join(physical, "repos/a/main"), filepath.Join(physical, "repos/b/main")
	wtA, wtB := filepath.Join(a, "worktrees/t1"), filepath.Join(b, "worktrees/t1")
	id := e.taskWorkspace(c,
		mainA, filepath.Join(a, "worktrees/feat"),
		mainB, filepath.Join(b, "worktrees/feat"),
		filepath.Join(c, "repos/flat/svc"),
	).ID
	head := git(t, mainA, "rev-parse", "HEAD")

	var tv wsTaskView
	e.api(http.MethodPost, "/api/workspaces/"+id+"/tasks", map[string]any{"name": "t1", "repos": []string{"a"}, "base": "master"}, &tv)
	if tv.Name != "t1" || len(tv.Repos) != 1 {
		t.Fatalf("created: %+v", tv)
	}
	if r := tv.Repos[0]; r.Name != "a" || r.Root != mainA || r.Repo != repoA ||
		r.Path != wtA || r.Branch != "t1" || r.Base != "master" || r.Commit != head || !r.NewBranch {
		t.Fatalf("repo a: %+v", r)
	}
	if roots := taskOf(tv.Workspace, "t1"); len(roots) != 1 || roots[0] != wtA {
		t.Fatalf("task in workspace: %+v", tv.Workspace.Tasks)
	}

	// Append b: base defaults to b's current branch.
	e.api(http.MethodPost, "/api/workspaces/"+id+"/tasks/t1/repos", map[string]any{"repo": "b"}, &tv)
	if r := tv.Repos[0]; r.Name != "b" || r.Root != mainB || r.Repo != repoB ||
		r.Path != wtB || r.Base != "master" || r.Branch != "t1" {
		t.Fatalf("appended: %+v", r)
	}
	if roots := taskOf(tv.Workspace, "t1"); !reflect.DeepEqual(roots, []string{wtA, wtB}) {
		t.Fatalf("task after append: %+v", tv.Workspace.Tasks)
	}
	for _, tc := range []struct {
		body any
		code int
	}{
		{map[string]any{"repo": "b"}, http.StatusConflict},                          // already in the task
		{map[string]any{"repo": "nope"}, http.StatusBadRequest},                     // unknown
		{map[string]any{"repo": "/tmp"}, http.StatusForbidden},                      // a path outside the workspace
		{map[string]any{"repo": filepath.Join(a, "main/..")}, http.StatusForbidden}, // cleaned to repos/a, not a root
	} {
		if w := e.do(http.MethodPost, "/api/workspaces/"+id+"/tasks/t1/repos", tc.body, bearer); w.Code != tc.code {
			t.Errorf("append %v: %d %s, want %d", tc.body, w.Code, w.Body, tc.code)
		}
	}
	if w := e.do(http.MethodPost, "/api/workspaces/"+id+"/tasks/zz/repos", map[string]any{"repo": "a"}, bearer); w.Code != http.StatusNotFound {
		t.Errorf("append to a missing task: %d", w.Code)
	}

	// The same name again: in use, a suffix is suggested.
	if msg, sug := e.conflict("/api/workspaces/"+id+"/tasks", map[string]any{"name": "t1", "repos": []string{"a"}}); sug != "t1-2" || !strings.Contains(msg, "已存在") {
		t.Fatalf("duplicate: %q %q", msg, sug)
	}
	for _, bad := range []string{"", "-x", "a..b", "x y", "x\x07"} {
		if w := e.do(http.MethodPost, "/api/workspaces/"+id+"/tasks", map[string]any{"name": bad, "repos": []string{"a"}}, bearer); w.Code != http.StatusBadRequest {
			t.Errorf("name %q: %d %s", bad, w.Code, w.Body)
		}
	}
	if w := e.do(http.MethodPost, "/api/workspaces/"+id+"/tasks", map[string]any{"name": "t9", "repos": []string{"a"}, "base": "--upload-pack=x"}, bearer); w.Code != http.StatusBadRequest {
		t.Errorf("option-like base: %d", w.Code)
	}
	if w := e.do(http.MethodPost, "/api/workspaces/"+id+"/tasks", map[string]any{"name": "t9", "repos": []string{"a"}, "base": "no-such"}, bearer); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "no-such") {
		t.Errorf("missing base: %d %s", w.Code, w.Body)
	}

	// Delete summary: uncommitted work per worktree, read-only.
	changed := filepath.Join(wtA, "新文件.txt")
	write(t, changed, "x")
	var ch struct {
		Name      string `json:"name"`
		Worktrees []struct {
			Root      string `json:"root"`
			Repo      string `json:"repo"`
			Branch    string `json:"branch"`
			Count     int    `json:"count"`
			Truncated bool   `json:"truncated"`
			Files     []struct{ Path, Status string }
		} `json:"worktrees"`
	}
	e.api(http.MethodGet, "/api/workspaces/"+id+"/tasks/t1/changes", nil, &ch)
	if len(ch.Worktrees) != 2 || ch.Worktrees[0].Root != wtA || ch.Worktrees[0].Repo != repoA ||
		ch.Worktrees[0].Count != 1 || ch.Worktrees[0].Branch != "t1" || len(ch.Worktrees[0].Files) != 1 ||
		ch.Worktrees[0].Files[0].Path != filepath.Join(physical, "repos/a/worktrees/t1/新文件.txt") || ch.Worktrees[0].Files[0].Status != "?" ||
		ch.Worktrees[1].Root != wtB || ch.Worktrees[1].Repo != repoB || ch.Worktrees[1].Count != 0 {
		t.Fatalf("changes: %+v", ch)
	}
	if _, err := os.Stat(filepath.Join(git(t, mainA, "rev-parse", "--absolute-git-dir"), "index.lock")); err == nil {
		t.Fatal("status left an index lock")
	}

	// Retirement hides only the Project group; its roots, worktrees and branches stay.
	var del struct {
		OK        bool   `json:"ok"`
		Workspace wsView `json:"workspace"`
	}
	e.api(http.MethodDelete, "/api/workspaces/"+id+"/tasks/t1", nil, &del)
	if !del.OK || !retiredTask(del.Workspace, "t1") {
		t.Fatalf("deleted: %+v", del)
	}
	if _, err := os.Stat(changed); err != nil {
		t.Fatal("deleting a task removed its worktree")
	}
	if git(t, mainA, "branch", "--list", "t1") == "" {
		t.Fatal("deleting a task removed its branch")
	}
	var reloaded []wsView
	e.api(http.MethodGet, "/api/workspaces", nil, &reloaded)
	if len(reloaded) != 1 || reloaded[0].Path != c || !retiredTask(reloaded[0], "t1") || taskOf(reloaded[0], "feat") == nil {
		t.Fatalf("saved manual task membership %+v", reloaded)
	}
	if !retiredTask(del.Workspace, "t1") || taskOf(del.Workspace, "feat") == nil {
		t.Fatalf("manual task membership %+v", del.Workspace)
	}
	if w := e.do(http.MethodDelete, "/api/workspaces/"+id+"/tasks/t1", nil, bearer); w.Code != http.StatusNotFound {
		t.Fatalf("delete again: %d", w.Code)
	}

	// The name is retired, also in another workspace.
	if msg, sug := e.conflict("/api/workspaces/"+id+"/tasks", map[string]any{"name": "t1", "repos": []string{"b"}}); sug != "t1-2" || !strings.Contains(msg, "用过") {
		t.Fatalf("retired: %q %q", msg, sug)
	}
	b2, err := os.ReadFile(filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom", "retired-tasks.json"))
	if err != nil || !strings.Contains(string(b2), `"t1"`) {
		t.Fatalf("retired-tasks.json: %s %v", b2, err)
	}
	if info, _ := os.Stat(filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom", "retired-tasks.json")); info.Mode().Perm() != 0600 {
		t.Fatalf("retired-tasks.json mode %v", info.Mode())
	}

	// A branch name with "/" lives in a "-" directory; appending keeps the branch.
	e.api(http.MethodPost, "/api/workspaces/"+id+"/tasks", map[string]any{"name": "fix/x", "repos": []string{"b"}}, &tv)
	if tv.Name != "fix-x" || tv.Repos[0].Path != filepath.Join(b, "worktrees/fix-x") || tv.Repos[0].Branch != "fix/x" {
		t.Fatalf("slash name: %+v", tv)
	}
	e.api(http.MethodPost, "/api/workspaces/"+id+"/tasks/fix-x/repos", map[string]any{"repo": "a"}, &tv)
	if tv.Repos[0].Branch != "fix/x" || git(t, filepath.Join(a, "worktrees/fix-x"), "symbolic-ref", "--short", "HEAD") != "fix/x" {
		t.Fatalf("append to slash task: %+v", tv)
	}
}

func TestProjectTaskSharedRetirementAndFailedPersistence(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	a, b := e.repos()
	var first wsView
	e.createProject("Shared task project", []string{a, b}, &first)
	var second wsView
	e.api(http.MethodPost, "/api/workspaces", map[string]any{"projectId": first.ProjectID, "name": "B"}, &second)
	var task wsTaskView
	e.api(http.MethodPost, "/api/workspaces/"+first.ID+"/tasks", map[string]any{"name": "shared", "repos": []string{a}}, &task)
	e.api(http.MethodPost, "/api/workspaces/"+second.ID+"/tasks/shared/repos", map[string]any{"repo": b}, &task)
	before, err := e.s.WS.Get(first.ID)
	if err != nil || len(before.TaskRoots("shared")) != 2 {
		t.Fatalf("shared task roots: %+v %v", before, err)
	}
	peer, _ := e.s.WS.Get(second.ID)
	if !reflect.DeepEqual(before.Roots, peer.Roots) {
		t.Fatal("task append was not shared by Project")
	}
	file := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom", "workspaces.json")
	original, _ := os.ReadFile(file)
	if os.Getuid() != 0 {
		os.Chmod(filepath.Dir(file), 0500)
		defer os.Chmod(filepath.Dir(file), 0700)
		response := e.do(http.MethodDelete, "/api/workspaces/"+first.ID+"/tasks/shared", nil, bearer)
		os.Chmod(filepath.Dir(file), 0700)
		if response.Code != http.StatusInternalServerError {
			t.Fatalf("retirement write denial: %d %s", response.Code, response.Body)
		}
		after, _ := os.ReadFile(file)
		unchanged, _ := e.s.WS.Get(first.ID)
		if !bytes.Equal(original, after) || unchanged.TaskRetired("shared") {
			t.Fatal("failed retirement changed Project state")
		}
	}
	// The separate used-name registry can fail after a successful Project save.
	// Report the partial result; do not revoke roots or pretend the task is active.
	registry := filepath.Join(filepath.Dir(file), "retired-tasks.json")
	if err := os.Rename(registry, registry+".saved"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(registry, 0700); err != nil {
		t.Fatal(err)
	}
	response := e.do(http.MethodDelete, "/api/workspaces/"+first.ID+"/tasks/shared", nil, bearer)
	if response.Code != http.StatusInternalServerError || !strings.Contains(response.Body.String(), "任务已退役") {
		t.Fatalf("registry failure must describe the completed retirement: %d %s", response.Code, response.Body)
	}
	for _, id := range []string{first.ID, second.ID} {
		view, _ := e.s.WS.Get(id)
		if !view.TaskRetired("shared") || !reflect.DeepEqual(view.Roots, before.Roots) || !reflect.DeepEqual(view.TaskRoots("shared"), before.TaskRoots("shared")) {
			t.Fatalf("retirement revoked a shared root/context: %+v", view)
		}
		for _, root := range view.TaskRoots("shared") {
			if _, err := view.Resolve(root.Path); err != nil {
				t.Fatalf("historical root lost authorization: %v", err)
			}
		}
		for _, operation := range []struct {
			method, path string
			body         any
		}{
			{http.MethodGet, "/changes", nil},
			{http.MethodPost, "/repos", map[string]any{"repo": a}},
			{http.MethodDelete, "", nil},
		} {
			res := e.do(operation.method, "/api/workspaces/"+id+"/tasks/shared"+operation.path, operation.body, bearer)
			if res.Code != http.StatusNotFound {
				t.Fatalf("retired activity %s %s: %d %s", operation.method, operation.path, res.Code, res.Body)
			}
		}
	}
	if err := os.Remove(registry); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(registry+".saved", registry); err != nil {
		t.Fatal(err)
	}
	if _, suggestion := e.conflict("/api/workspaces/"+second.ID+"/tasks", map[string]any{"name": "shared", "repos": []string{a}}); suggestion != "shared-2" {
		t.Fatalf("retired name reused: %q", suggestion)
	}
}

func TestTaskCreateRollsBackWhenOneRepoFails(t *testing.T) {
	if isolate(t) {
		return
	}
	e := taskMetadataEnv(t)
	a, b := e.repos()
	git(t, b, "checkout", "-qb", "t2") // t2 is checked out in b: worktree add fails there
	before := e.taskWorkspace(a, b)
	id := before.ID
	if len(before.Roots) != 2 || before.Roots[0].Kind != "repo" || before.Roots[1].Kind != "repo" {
		t.Fatalf("initial checkouts: %+v", before.Roots)
	}
	worktrees := git(t, a, "worktree", "list", "--porcelain")
	wtA := filepath.Join(filepath.Dir(a), "worktrees", "t2")
	wtB := b + "-worktrees/t2"
	w := e.do(http.MethodPost, "/api/workspaces/"+id+"/tasks", map[string]any{"name": "t2", "repos": []string{a, b}}, bearer)
	if failure := errorBody(t, w); w.Code != http.StatusConflict || failure.Code != "git_branch_in_use" || !strings.Contains(failure.Error, b) {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	if _, err := os.Lstat(wtA); !os.IsNotExist(err) {
		t.Fatalf("want first worktree removed, lstat: %v", err)
	}
	if out := git(t, a, "branch", "--list", "t2"); out != "" {
		t.Fatalf("the new branch of the first repo was left behind: %q", out)
	}
	if out := git(t, a, "worktree", "list", "--porcelain"); out != worktrees {
		t.Fatalf("worktrees changed on rollback: %s -> %s", worktrees, out)
	}
	var list []wsView
	e.api(http.MethodGet, "/api/workspaces", nil, &list)
	if len(list) != 1 || !reflect.DeepEqual(list[0], before) {
		t.Fatalf("workspace changed on rollback: %+v", list)
	}
	// A failed attempt does not retire the name.
	git(t, b, "checkout", "-q", "master")
	var tv wsTaskView
	e.api(http.MethodPost, "/api/workspaces/"+id+"/tasks", map[string]any{"name": "t2", "repos": []string{a, b}}, &tv)
	if len(tv.Repos) != 2 || tv.Repos[0].Path != wtA || !tv.Repos[0].NewBranch ||
		tv.Repos[1].Path != wtB || tv.Repos[1].NewBranch || tv.Repos[1].Base != "t2" {
		t.Fatalf("retry: %+v", tv.Repos)
	}
	// The first worktree turns each checkout into a main checkout. The
	// registered paths and repository identities must survive the change.
	roots := tv.Workspace.Roots
	if len(roots) != 4 || !reflect.DeepEqual(taskOf(tv.Workspace, "t2"), []string{wtA, wtB}) {
		t.Fatalf("retry workspace: %+v", tv.Workspace)
	}
	for i, original := range before.Roots {
		main, wt := roots[i], roots[i+len(before.Roots)]
		if main.Path != original.Path || main.Repo != original.Repo || main.Kind != "main" || main.Worktree != "" ||
			wt.Path != tv.Repos[i].Path || wt.Repo != main.Repo || wt.Kind != "worktree" || wt.Worktree != "t2" {
			t.Fatalf("checkout %+v became %+v with worktree %+v", original, main, wt)
		}
	}
}

func TestSavedLegacyMembershipDoesNotImportNewRepositories(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	c := e.container()
	v := e.projectFixture(c, "旧项目")
	before, _ := e.s.WS.Get(v.ID)
	m := filepath.Join(c, "repos/c/main")
	write(t, filepath.Join(m, "x.txt"), "x")
	git(t, m, "init", "-q")
	var list []wsView
	e.api(http.MethodGet, "/api/workspaces", nil, &list)
	after, _ := e.s.WS.Get(v.ID)
	if !reflect.DeepEqual(before, after) || len(list[0].Roots) != len(before.Roots) {
		t.Fatal("read imported new child repository")
	}
}

func TestGitStatusTruncatesAndKeepsUnquotedPaths(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	a, b := e.repos()
	write(t, filepath.Join(a, "中文 目录", "文件.txt"), "x")
	for i := 0; i < 1005; i++ {
		write(t, filepath.Join(b, "many", fmt.Sprintf("f%04d.txt", i)), "x")
	}
	id := e.workspace(a, b)
	var list []struct {
		Root      string `json:"root"`
		Truncated bool   `json:"truncated"`
		Files     []struct{ Path, Status string }
	}
	e.api(http.MethodGet, "/api/git/status?ws="+id+"&"+url.Values{"roots": {a, b}}.Encode(), nil, &list)
	if len(list) != 2 || list[0].Truncated || len(list[0].Files) != 1 || list[0].Files[0].Path != filepath.Join(a, "中文 目录", "文件.txt") {
		t.Fatalf("a: %+v", list)
	}
	if !list[1].Truncated || len(list[1].Files) != 1000 {
		t.Fatalf("b: truncated=%v files=%d", list[1].Truncated, len(list[1].Files))
	}
}

func retiredTask(v wsView, name string) bool {
	for _, task := range v.Tasks {
		if task.Name == name {
			return task.Retired
		}
	}
	return false
}

func TestTaskKeyedLocksRefCountAndOrdering(t *testing.T) {
	var kl keyedLocks

	// Single lock + idempotent double unlock + ref-count cleanup.
	unlock := kl.lock("p:1", "p:1") // duplicates compact cleanly
	if !kl.has("p:1") {
		t.Fatal("expected p:1 to be tracked while locked")
	}
	waiterAcquired := make(chan struct{})
	waiterRelease := make(chan struct{})
	go func() {
		u := kl.lock("p:1")
		close(waiterAcquired)
		<-waiterRelease
		u()
	}()
	// Give waiter time to increment refs and block on e.mu.
	deadline := time.Now().Add(2 * time.Second)
	for {
		kl.mu.Lock()
		refs := 0
		if e := kl.locks["p:1"]; e != nil {
			refs = e.refs
		}
		kl.mu.Unlock()
		if refs == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("waiter did not queue on p:1")
		}
		time.Sleep(time.Millisecond)
	}
	unlock()
	unlock() // sync.Once: second call must not double-decrement refs or panic
	<-waiterAcquired
	if !kl.has("p:1") {
		t.Fatal("entry evicted while waiter still holds lock")
	}
	close(waiterRelease)
	deadline = time.Now().Add(2 * time.Second)
	for kl.has("p:1") {
		if time.Now().After(deadline) {
			t.Fatal("entry leaked after refs reached 0")
		}
		time.Sleep(time.Millisecond)
	}

	// Sorted acquisition prevents deadlock across reversed multi-key orders.
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			if n%2 == 0 {
				u := kl.lock("r:b", "r:a")
				u()
			} else {
				u := kl.lock("r:a", "r:b")
				u()
			}
		}(i)
	}
	wg.Wait()
	if kl.has("r:a") || kl.has("r:b") {
		t.Fatal("multi-key lock entries leaked after release")
	}
}

func TestTaskLocksConcurrencyAndIsolation(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	a1, a2 := e.repos()
	ws1ID := e.workspace(a1)
	ws2ID := e.workspace(a2)
	ws1, err := e.s.WS.Get(ws1ID)
	if err != nil {
		t.Fatal(err)
	}
	ws2, err := e.s.WS.Get(ws2ID)
	if err != nil {
		t.Fatal(err)
	}
	if ws1.ProjectID == ws2.ProjectID {
		t.Fatalf("expected distinct projects for ws1 and ws2")
	}

	// 1. Holding project 1's lock does NOT block unrelated project 2's createTask.
	unlockP1 := e.s.taskLocks.lock("p:" + ws1.ProjectID)
	p2Done := make(chan int, 1)
	go func() {
		w := e.do(http.MethodPost, "/api/workspaces/"+ws2ID+"/tasks", map[string]any{"name": "p2-task", "repos": []string{a2}}, bearer)
		p2Done <- w.Code
	}()
	select {
	case code := <-p2Done:
		if code != http.StatusOK {
			unlockP1()
			t.Fatalf("unrelated project createTask failed: %d", code)
		}
	case <-time.After(5 * time.Second):
		unlockP1()
		t.Fatal("unrelated project createTask blocked on project 1's lock")
	}

	// 2. Sibling workspace sharing ProjectID DOES serialize on "p:"+ws1.ProjectID.
	sibling, err := e.s.WS.Create("sibling-ws", ws1.ProjectID)
	if err != nil {
		unlockP1()
		t.Fatal(err)
	}
	sibDone := make(chan int, 1)
	go func() {
		w := e.do(http.MethodPost, "/api/workspaces/"+sibling.ID+"/tasks", map[string]any{"name": "sib-task", "repos": []string{a1}}, bearer)
		sibDone <- w.Code
	}()
	select {
	case code := <-sibDone:
		unlockP1()
		t.Fatalf("sibling workspace bypassed project lock (code %d)", code)
	case <-time.After(80 * time.Millisecond):
	}
	unlockP1()
	if code := <-sibDone; code != http.StatusOK {
		t.Fatalf("sibling createTask after unlock: %d", code)
	}

	// 3. Concurrent same-name createTask across two distinct projects yields one 200 and one 409.
	codes := make(chan int, 2)
	start := make(chan struct{})
	for _, tc := range []struct{ wsID, repo string }{
		{ws1ID, a1},
		{ws2ID, a2},
	} {
		go func(wsID, repo string) {
			<-start
			w := e.do(http.MethodPost, "/api/workspaces/"+wsID+"/tasks", map[string]any{"name": "same-name", "repos": []string{repo}}, bearer)
			codes <- w.Code
		}(tc.wsID, tc.repo)
	}
	close(start)
	c1, c2 := <-codes, <-codes
	if !((c1 == http.StatusOK && c2 == http.StatusConflict) || (c1 == http.StatusConflict && c2 == http.StatusOK)) {
		t.Fatalf("concurrent same-name createTask: got %d and %d, want one 200 and one 409", c1, c2)
	}

	// 4. Shared-repo cross-project createTask serializes on repoLockKey ("r:...").
	ws3ID := e.workspace(a1)
	ws3, err := e.s.WS.Get(ws3ID)
	if err != nil {
		t.Fatal(err)
	}
	if ws3.ProjectID == ws1.ProjectID {
		t.Fatalf("expected distinct project for ws3")
	}
	rKey := repoLockKey(a1)
	if !strings.HasPrefix(rKey, "r:") {
		t.Fatalf("repoLockKey = %q", rKey)
	}
	unlockRepo := e.s.taskLocks.lock(rKey)
	repoBlocked := make(chan int, 1)
	go func() {
		w := e.do(http.MethodPost, "/api/workspaces/"+ws3ID+"/tasks", map[string]any{"name": "shared-repo-a", "repos": []string{a1}}, bearer)
		repoBlocked <- w.Code
	}()
	select {
	case code := <-repoBlocked:
		unlockRepo()
		t.Fatalf("createTask bypassed repo lock (code %d)", code)
	case <-time.After(80 * time.Millisecond):
	}
	unlockRepo()
	if code := <-repoBlocked; code != http.StatusOK {
		t.Fatalf("shared-repo createTask after repo unlock: %d", code)
	}

	// Concurrent createTask on two distinct projects sharing a1 with distinct names both succeed.
	both := make(chan int, 2)
	goBoth := make(chan struct{})
	for _, tc := range []struct{ wsID, name string }{
		{ws1ID, "shared-repo-p1"},
		{ws3ID, "shared-repo-p3"},
	} {
		go func(wsID, name string) {
			<-goBoth
			w := e.do(http.MethodPost, "/api/workspaces/"+wsID+"/tasks", map[string]any{"name": name, "repos": []string{a1}}, bearer)
			both <- w.Code
		}(tc.wsID, tc.name)
	}
	close(goBoth)
	if r1, r2 := <-both, <-both; r1 != http.StatusOK || r2 != http.StatusOK {
		t.Fatalf("concurrent shared-repo distinct-name createTask: %d, %d", r1, r2)
	}

	// Verify all task locks were ref-count cleaned up.
	for _, key := range []string{"p:" + ws1.ProjectID, "p:" + ws2.ProjectID, "p:" + ws3.ProjectID, rKey, "n:same-name", "n:shared-repo-p1", "n:shared-repo-p3"} {
		if e.s.taskLocks.has(key) {
			t.Fatalf("lock key %q leaked after requests completed", key)
		}
	}
}

func TestTaskKeyedLocksTryLockRefCountCleanup(t *testing.T) {
	t.Parallel()
	var kl keyedLocks

	// Empty key succeeds without polluting the map.
	uEmpty, ok := kl.tryLock("")
	if !ok {
		t.Fatal("tryLock(\"\") = false")
	}
	uEmpty()
	if kl.has("") {
		t.Fatal("empty key inserted into keyedLocks")
	}

	// Uncontended tryLock acquires, blocks contending lock/tryLock, and cleans up on unlock (idempotent via sync.Once).
	unlock1, ok := kl.tryLock("k1")
	if !ok || !kl.has("k1") {
		t.Fatalf("initial tryLock = %v, has=%v", ok, kl.has("k1"))
	}
	if _, ok2 := kl.tryLock("k1"); ok2 {
		t.Fatal("second tryLock succeeded while held")
	}
	// Failed tryLock must not leak refs.
	kl.mu.Lock()
	refs := kl.locks["k1"].refs
	kl.mu.Unlock()
	if refs != 1 {
		t.Fatalf("failed tryLock bumped refs to %d, want 1", refs)
	}
	// Contending blocking lock waits until unlock1 releases.
	locked2 := make(chan func(), 1)
	go func() {
		locked2 <- kl.lock("k1")
	}()
	select {
	case <-locked2:
		t.Fatal("blocking lock acquired while tryLock held")
	case <-time.After(25 * time.Millisecond):
	}
	unlock1()
	unlock1() // double unlock must be a no-op
	unlock2 := <-locked2
	if _, ok3 := kl.tryLock("k1"); ok3 {
		t.Fatal("tryLock succeeded while blocking lock held")
	}
	unlock2()
	if kl.has("k1") {
		t.Fatal("k1 leaked after all holders released")
	}

	// Concurrent stress test mixing lock and tryLock under -race.
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range 100 {
				key := fmt.Sprintf("stress-%d", i%3)
				if (id+i)%2 == 0 {
					if u, acquired := kl.tryLock(key); acquired {
						u()
					}
				} else {
					u := kl.lock(key)
					u()
				}
			}
		}(g)
	}
	wg.Wait()
	for i := range 3 {
		key := fmt.Sprintf("stress-%d", i)
		if kl.has(key) {
			t.Fatalf("%s leaked after concurrent lock/tryLock stress", key)
		}
	}
}
