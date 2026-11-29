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
	"testing"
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

func TestContainerTaskCreateAppendChangesDeleteAndRetire(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	c := e.container()
	v := e.projectFixture(c, "acme")
	id := v.ID
	a, b := filepath.Join(c, "repos/a"), filepath.Join(c, "repos/b")
	head := git(t, filepath.Join(a, "main"), "rev-parse", "HEAD")

	var tv wsTaskView
	e.api(http.MethodPost, "/api/workspaces/"+id+"/tasks", map[string]any{"name": "t1", "repos": []string{"a"}, "base": "master"}, &tv)
	if tv.Name != "t1" || len(tv.Repos) != 1 {
		t.Fatalf("created: %+v", tv)
	}
	if r := tv.Repos[0]; r.Name != "a" || r.Repo != "a" || r.Path != filepath.Join(a, "worktrees/t1") || r.Branch != "t1" || r.Base != "master" || r.Commit != head || !r.NewBranch {
		t.Fatalf("repo a: %+v", r)
	}
	if roots := taskOf(tv.Workspace, "t1"); len(roots) != 1 || roots[0] != filepath.Join(a, "worktrees/t1") {
		t.Fatalf("task in workspace: %+v", tv.Workspace.Tasks)
	}

	// Append b: base defaults to b's current branch.
	e.api(http.MethodPost, "/api/workspaces/"+id+"/tasks/t1/repos", map[string]any{"repo": "b"}, &tv)
	if r := tv.Repos[0]; r.Name != "b" || r.Repo != "b" || r.Path != filepath.Join(b, "worktrees/t1") || r.Base != "master" || r.Branch != "t1" {
		t.Fatalf("appended: %+v", r)
	}
	if roots := taskOf(tv.Workspace, "t1"); len(roots) != 2 {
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
	write(t, filepath.Join(a, "worktrees/t1/新文件.txt"), "x")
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
	if len(ch.Worktrees) != 2 || ch.Worktrees[0].Repo != filepath.Join(a, "main") || ch.Worktrees[0].Count != 1 || ch.Worktrees[0].Branch != "t1" ||
		ch.Worktrees[0].Files[0].Path != filepath.Join(a, "worktrees/t1/新文件.txt") || ch.Worktrees[0].Files[0].Status != "?" || ch.Worktrees[1].Count != 0 {
		t.Fatalf("changes: %+v", ch)
	}
	if _, err := os.Stat(filepath.Join(git(t, filepath.Join(a, "main"), "rev-parse", "--absolute-git-dir"), "index.lock")); err == nil {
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
	if _, err := os.Stat(filepath.Join(a, "worktrees/t1/新文件.txt")); err != nil {
		t.Fatal("deleting a task removed its worktree")
	}
	if git(t, filepath.Join(a, "main"), "branch", "--list", "t1") == "" {
		t.Fatal("deleting a task removed its branch")
	}
	var reloaded []wsView
	e.api(http.MethodGet, "/api/workspaces", nil, &reloaded)
	if len(reloaded) != 1 || !retiredTask(reloaded[0], "t1") || taskOf(reloaded[0], "feat") == nil {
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
	e := newEnv(t)
	a, b := e.repos()
	git(t, b, "checkout", "-qb", "t2") // t2 is checked out in b: worktree add fails there
	id := e.workspace(a, b)
	w := e.do(http.MethodPost, "/api/workspaces/"+id+"/tasks", map[string]any{"name": "t2", "repos": []string{a, b}}, bearer)
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), b) {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	if _, err := os.Lstat(filepath.Join(filepath.Dir(a), "worktrees", "t2")); err == nil {
		t.Fatal("the worktree of the first repo was left behind")
	}
	if out := git(t, a, "branch", "--list", "t2"); out != "" {
		t.Fatalf("the new branch of the first repo was left behind: %q", out)
	}
	if out := git(t, a, "worktree", "list", "--porcelain"); strings.Contains(out, "t2") {
		t.Fatalf("worktree still registered: %s", out)
	}
	if ws, _ := e.s.WS.Get(id); len(ws.Roots) != 2 {
		t.Fatalf("workspace changed: %+v", ws.Roots)
	}
	// A failed attempt does not retire the name.
	git(t, b, "checkout", "-q", "master")
	var tv wsTaskView
	e.api(http.MethodPost, "/api/workspaces/"+id+"/tasks", map[string]any{"name": "t2", "repos": []string{a, b}}, &tv)
	if len(tv.Repos) != 2 || tv.Repos[1].Path != b+"-worktrees/t2" || tv.Repos[1].NewBranch || tv.Repos[1].Base != "t2" {
		t.Fatalf("retry: %+v", tv.Repos)
	}
	// Hand-picked workspaces keep their roots and gain the worktrees.
	got := []string{}
	for _, r := range tv.Workspace.Roots {
		got = append(got, r.Kind+":"+r.Worktree)
	}
	if strings.Join(got, ",") != "repo:,repo:,worktree:t2,worktree:t2" || len(taskOf(tv.Workspace, "t2")) != 2 {
		t.Fatalf("roots: %v", got)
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
