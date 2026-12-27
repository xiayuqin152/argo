package server

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// WF-05: a repository added to an existing task joins the adding Workspace's
// focus like the task's first repositories did, so the sidebar (which lists
// only focused directories) shows it.
func TestAddedTaskRepoIsFocusedInTheAddingWorkspace(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	c := e.container()
	id := e.projectFixture(c, "acme").ID
	a, b := filepath.Join(c, "repos/a/worktrees/t1"), filepath.Join(c, "repos/b/worktrees/t1")
	var tv wsTaskView
	e.api(http.MethodPost, "/api/workspaces/"+id+"/tasks", map[string]any{"name": "t1", "repos": []string{"a"}}, &tv)
	if !slices.Contains(tv.Workspace.Focus, a) {
		t.Fatalf("created task focus: %v", tv.Workspace.Focus)
	}
	e.api(http.MethodPost, "/api/workspaces/"+id+"/tasks/t1/repos", map[string]any{"repo": "b"}, &tv)
	if !slices.Contains(tv.Workspace.Focus, b) || !slices.Contains(tv.Workspace.Focus, a) {
		t.Fatalf("added repo is not focused: %v", tv.Workspace.Focus)
	}
	var list []wsView
	e.api(http.MethodGet, "/api/workspaces", nil, &list)
	if !slices.Contains(list[0].Focus, b) {
		t.Fatalf("saved focus: %v", list[0].Focus)
	}
}

type taskBaseView struct {
	Root     string `json:"root"`
	Base     string `json:"base"`
	Commit   string `json:"commit"`
	Fetched  bool   `json:"fetched"`
	Existing bool   `json:"existing"`
	NoRemote bool   `json:"noRemote"`
	Local    string `json:"local"`
	// WF-FF: the optional safe fast-forward of the local default branch.
	FastForward *struct {
		Updated bool   `json:"updated"`
		Branch  string `json:"branch"`
		From    string `json:"from"`
		To      string `json:"to"`
		Reason  string `json:"reason"`
		Text    string `json:"text"`
	} `json:"fastForward"`
}

// WF-03: the default base of a new task is origin's default branch, fetched
// first; per-repo bases reach worktree creation; a remote that cannot be read
// says so with git's own message and the local branch to fall back to.
func TestTaskBaseFetchesOriginAndCreateTakesPerRepoBases(t *testing.T) {
	if isolate(t) {
		return
	}
	e := taskMetadataEnv(t)
	c := e.container()
	a, b := filepath.Join(c, "repos/a/main"), filepath.Join(c, "repos/b/main")
	svc := filepath.Join(c, "repos/flat/svc")
	id := e.taskWorkspace(a, b, svc).ID
	origin := filepath.Join(e.home, "origin-a.git")
	git(t, e.home, "clone", "-q", "--bare", a, origin)
	git(t, a, "remote", "add", "origin", origin)
	git(t, a, "fetch", "-q", "origin")
	git(t, a, "remote", "set-head", "origin", "master")
	other := filepath.Join(e.home, "other-a")
	git(t, e.home, "clone", "-q", origin, other)
	write(t, filepath.Join(other, "later.go"), "package a\n")
	git(t, other, "add", "-A")
	git(t, other, "commit", "-qm", "later")
	git(t, other, "push", "-q", "origin", "master")
	newer := git(t, other, "rev-parse", "HEAD")
	old := git(t, a, "rev-parse", "HEAD")

	var rb taskBaseView
	e.api(http.MethodPost, "/api/workspaces/"+id+"/task-base", map[string]any{"repo": "a", "branch": "t2"}, &rb)
	if rb.Base != "origin/master" || rb.Commit != newer || !rb.Fetched || rb.Local != "master" || rb.Root != a {
		t.Fatalf("a: %+v want origin/master at %s", rb, newer)
	}
	e.api(http.MethodPost, "/api/workspaces/"+id+"/task-base", map[string]any{"repo": "b", "branch": "t2"}, &rb)
	if !rb.NoRemote || rb.Fetched || rb.Base != "master" {
		t.Fatalf("b without origin: %+v", rb)
	}
	gone := filepath.Join(e.home, "gone.git")
	git(t, svc, "remote", "add", "origin", gone)
	w := e.do(http.MethodPost, "/api/workspaces/"+id+"/task-base", map[string]any{"repo": svc, "branch": "t2"}, bearer)
	var bad struct{ Error, Local string }
	json.Unmarshal(w.Body.Bytes(), &bad)
	if w.Code != http.StatusBadGateway || bad.Local != "master" || !strings.Contains(bad.Error, gone) || !strings.Contains(bad.Error, "失败") {
		t.Fatalf("unreachable origin: %d %s", w.Code, w.Body)
	}

	var tv wsTaskView
	e.api(http.MethodPost, "/api/workspaces/"+id+"/tasks", map[string]any{"name": "t2", "repos": []string{a, b}, "bases": map[string]string{a: "origin/master"}}, &tv)
	if len(tv.Repos) != 2 || tv.Repos[0].Base != "origin/master" || tv.Repos[0].Commit != newer || tv.Repos[1].Base != "master" || tv.Repos[1].Commit != git(t, b, "rev-parse", "HEAD") {
		t.Fatalf("per-repo bases: %+v", tv.Repos)
	}
	if git(t, a, "rev-parse", "HEAD") != old {
		t.Fatal("the local branch of a moved")
	}
	if w := e.do(http.MethodPost, "/api/workspaces/"+id+"/tasks", map[string]any{"name": "t3", "repos": []string{"a"}, "bases": map[string]string{"b": "master"}}, bearer); w.Code != http.StatusBadRequest {
		t.Fatalf("a base for a repo not in repos: %d %s", w.Code, w.Body)
	}

	// Adding a repo to the task: the task's branch decides; an existing one needs no fetch.
	git(t, svc, "branch", "t2")
	e.api(http.MethodPost, "/api/workspaces/"+id+"/task-base", map[string]any{"repo": "svc", "task": "t2"}, &rb)
	if rb.Root != svc || !rb.Existing || rb.Base != "t2" || rb.Fetched {
		t.Fatalf("existing task branch: %+v", rb)
	}
	if w := e.do(http.MethodPost, "/api/workspaces/"+id+"/task-base", map[string]any{"repo": "a", "task": "nope"}, bearer); w.Code != http.StatusNotFound {
		t.Fatalf("missing task: %d", w.Code)
	}
}

// WF-FF: the creation fetch can safely fast-forward the matching local
// default branch. Off by default; while it is on, an unsafe checkout is a
// skip with its reason in the same task-base answer, and a clean one moves.
func TestTaskBaseFastForwardsTheLocalDefaultBranchSafely(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	c := e.container()
	id := e.projectFixture(c, "acme").ID
	a := filepath.Join(c, "repos/a/main")
	origin := filepath.Join(e.home, "origin-a.git")
	git(t, e.home, "clone", "-q", "--bare", a, origin)
	git(t, a, "remote", "add", "origin", origin)
	git(t, a, "fetch", "-q", "origin")
	git(t, a, "remote", "set-head", "origin", "master")
	other := filepath.Join(e.home, "other-a")
	git(t, e.home, "clone", "-q", origin, other)
	write(t, filepath.Join(other, "later.go"), "package a\n")
	git(t, other, "add", "-A")
	git(t, other, "commit", "-qm", "later")
	git(t, other, "push", "-q", "origin", "master")
	newer := git(t, other, "rev-parse", "HEAD")
	old := git(t, a, "rev-parse", "HEAD")

	var gs struct {
		FastForwardLocalMain bool `json:"fastForwardLocalMain"`
		Defaults             struct {
			FastForwardLocalMain bool `json:"fastForwardLocalMain"`
		} `json:"defaults"`
	}
	e.api(http.MethodGet, "/api/git/settings", nil, &gs)
	if gs.FastForwardLocalMain || gs.Defaults.FastForwardLocalMain {
		t.Fatalf("the switch is on before the user set it: %+v", gs)
	}
	var rb taskBaseView
	e.api(http.MethodPost, "/api/workspaces/"+id+"/task-base", map[string]any{"repo": "a", "branch": "t-ff"}, &rb)
	if rb.FastForward != nil {
		t.Fatalf("fast-forward with the switch off: %+v", rb.FastForward)
	}
	if got := git(t, a, "rev-parse", "master"); got != old {
		t.Fatalf("the local branch moved with the switch off: %s", got)
	}

	e.api(http.MethodPut, "/api/git/settings", map[string]any{"fastForwardLocalMain": true}, &gs)
	if !gs.FastForwardLocalMain {
		t.Fatalf("the switch was not saved: %+v", gs)
	}

	// An unclean main checkout is a skip, with the reason, never a move.
	write(t, filepath.Join(a, "scratch.txt"), "x")
	rb = taskBaseView{}
	e.api(http.MethodPost, "/api/workspaces/"+id+"/task-base", map[string]any{"repo": "a", "branch": "t-ff"}, &rb)
	if ff := rb.FastForward; ff == nil || ff.Updated || !strings.Contains(ff.Text, "主检出有 1 个未提交改动，未快进") {
		t.Fatalf("dirty main checkout: %+v", ff)
	}
	if got := git(t, a, "rev-parse", "master"); got != old {
		t.Fatalf("the local branch moved while the main checkout was dirty: %s", got)
	}
	if err := os.Remove(filepath.Join(a, "scratch.txt")); err != nil {
		t.Fatal(err)
	}

	// Clean: the branch and its working tree move to the fetched commit.
	rb = taskBaseView{}
	e.api(http.MethodPost, "/api/workspaces/"+id+"/task-base", map[string]any{"repo": "a", "branch": "t-ff"}, &rb)
	ff := rb.FastForward
	if ff == nil || !ff.Updated || ff.Branch != "master" || ff.To != newer || !strings.Contains(ff.Text, "已快进到 origin/master") {
		t.Fatalf("clean main checkout: %+v", ff)
	}
	if got := git(t, a, "rev-parse", "master"); got != newer {
		t.Fatalf("local master: %s, want %s", got, newer)
	}
	if got := git(t, a, "rev-parse", "HEAD"); got != newer {
		t.Fatalf("the main checkout was not moved with its branch: %s", got)
	}

	// Switched off again: the answer says nothing about a fast-forward.
	e.api(http.MethodPut, "/api/git/settings", map[string]any{"fastForwardLocalMain": false}, &gs)
	rb = taskBaseView{}
	e.api(http.MethodPost, "/api/workspaces/"+id+"/task-base", map[string]any{"repo": "a", "branch": "t-ff"}, &rb)
	if rb.FastForward != nil {
		t.Fatalf("fast-forward after switching off: %+v", rb.FastForward)
	}
}

// WF-13: 「先 fetch」 before a comparison updates only the remote-tracking
// refs it names (and origin's default branch for the default base); local
// refs need nothing; a directory outside the workspace is refused.
func TestReviewFetchUpdatesTheNamedRemoteRefs(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	c := e.container()
	id := e.projectFixture(c, "acme").ID
	a := filepath.Join(c, "repos/a/main")
	origin := filepath.Join(e.home, "origin-a.git")
	git(t, e.home, "clone", "-q", "--bare", a, origin)
	git(t, a, "remote", "add", "origin", origin)
	git(t, a, "fetch", "-q", "origin")
	git(t, a, "remote", "set-head", "origin", "master")
	other := filepath.Join(e.home, "other-a")
	git(t, e.home, "clone", "-q", origin, other)
	write(t, filepath.Join(other, "later.go"), "package a\n")
	git(t, other, "add", "-A")
	git(t, other, "commit", "-qm", "later")
	git(t, other, "push", "-q", "origin", "master")
	git(t, other, "push", "-q", "origin", "master:side")
	newer := git(t, other, "rev-parse", "HEAD")
	git(t, a, "branch", "wip/local") // a local branch whose name has a slash is not a remote ref

	var res struct{ Fetched []string }
	e.api(http.MethodPost, "/api/workspaces/"+id+"/review-fetch", map[string]any{"repo": a, "refs": []string{"wip/local", "origin/side"}}, &res)
	if !slices.Equal(res.Fetched, []string{"origin/side"}) || git(t, a, "rev-parse", "refs/remotes/origin/side") != newer {
		t.Fatalf("named remote ref: %+v", res)
	}
	if git(t, a, "rev-parse", "refs/remotes/origin/master") == newer {
		t.Fatal("origin/master was fetched although only origin/side was named")
	}
	e.api(http.MethodPost, "/api/workspaces/"+id+"/review-fetch", map[string]any{"repo": a, "refs": []string{""}}, &res)
	if !slices.Equal(res.Fetched, []string{"origin/master"}) || git(t, a, "rev-parse", "refs/remotes/origin/master") != newer {
		t.Fatalf("default base: %+v", res)
	}
	if git(t, a, "rev-parse", "HEAD") == newer {
		t.Fatal("the local branch moved")
	}
	if w := e.do(http.MethodPost, "/api/workspaces/"+id+"/review-fetch", map[string]any{"repo": e.home, "refs": []string{""}}, bearer); w.Code != http.StatusForbidden {
		t.Fatalf("outside the workspace: %d %s", w.Code, w.Body)
	}
	svc := filepath.Join(c, "repos/flat/svc")
	git(t, svc, "remote", "add", "origin", filepath.Join(e.home, "gone.git"))
	w := e.do(http.MethodPost, "/api/workspaces/"+id+"/review-fetch", map[string]any{"repo": svc, "refs": []string{"origin/master"}}, bearer)
	if w.Code != http.StatusBadGateway || !strings.Contains(w.Body.String(), "gone.git") {
		t.Fatalf("unreachable origin: %d %s", w.Code, w.Body)
	}
}

// FT39-01: a task keeps what it was made for; the page reads it from the
// workspace view and can change or clear it.
func TestTaskRequirementIsStoredWithTheTask(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	c := e.container()
	id := e.projectFixture(c, "acme").ID
	req := map[string]string{"text": "endcard 跳过时长\n按 PRD 第 3 节", "url": "https://examplecorp.docs.example.com/docx/abc?from=x"}
	var tv wsTaskView
	e.api(http.MethodPost, "/api/workspaces/"+id+"/tasks", map[string]any{"name": "t-req", "repos": []string{"a"}, "requirement": req}, &tv)
	got := func(ws wsView) *struct{ Text, URL string } {
		for _, task := range ws.Tasks {
			if task.Name == "t-req" {
				return task.Requirement
			}
		}
		t.Fatalf("no task t-req: %+v", ws.Tasks)
		return nil
	}
	if r := got(tv.Workspace); r == nil || r.Text != req["text"] || r.URL != req["url"] {
		t.Fatalf("created: %+v", r)
	}
	for _, bad := range []map[string]string{{"url": "javascript:alert(1)"}, {"url": "ftp://files.example/prd"}, {"url": "https://"}, {"text": "a\x07b"}} {
		if w := e.do(http.MethodPost, "/api/workspaces/"+id+"/tasks", map[string]any{"name": "t-bad", "repos": []string{"b"}, "requirement": bad}, bearer); w.Code != http.StatusBadRequest {
			t.Fatalf("%v: %d %s", bad, w.Code, w.Body)
		}
	}
	var res struct{ Workspace wsView }
	e.api(http.MethodPut, "/api/workspaces/"+id+"/tasks/t-req/requirement", map[string]string{"url": "https://tracker.example/story/1"}, &res)
	if r := got(res.Workspace); r == nil || r.Text != "" || r.URL != "https://tracker.example/story/1" {
		t.Fatalf("replaced: %+v", r)
	}
	var cleared struct{ Workspace wsView } // fresh: decoding into res would keep the old pointer
	e.api(http.MethodPut, "/api/workspaces/"+id+"/tasks/t-req/requirement", map[string]string{}, &cleared)
	if r := got(cleared.Workspace); r != nil {
		t.Fatalf("cleared: %+v", r)
	}
	if w := e.do(http.MethodPut, "/api/workspaces/"+id+"/tasks/nope/requirement", map[string]string{"text": "x"}, bearer); w.Code != http.StatusNotFound {
		t.Fatalf("unknown task: %d", w.Code)
	}
}

// BG251-01: the page claims a task after a reload only by the nonce its
// create request carried. A create refused for the name keeps the first
// request's nonce; a bad nonce is refused before anything is created.
func TestTaskCreateNonceStaysWithTheRequestThatMadeIt(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	c := e.container()
	id := e.projectFixture(c, "acme").ID
	nonceOf := func(ws wsView) string {
		for _, task := range ws.Tasks {
			if task.Name == "t-once" {
				return task.Nonce
			}
		}
		t.Fatalf("no task t-once: %+v", ws.Tasks)
		return ""
	}
	var tv wsTaskView
	e.api(http.MethodPost, "/api/workspaces/"+id+"/tasks", map[string]any{"name": "t-once", "repos": []string{"a"}, "nonce": "req-1"}, &tv)
	if got := nonceOf(tv.Workspace); got != "req-1" {
		t.Fatalf("created nonce %q", got)
	}
	if w := e.do(http.MethodPost, "/api/workspaces/"+id+"/tasks", map[string]any{"name": "t-once", "repos": []string{"b"}, "nonce": "req-2"}, bearer); w.Code != http.StatusConflict {
		t.Fatalf("same name: %d %s", w.Code, w.Body)
	}
	var list []wsView
	e.api(http.MethodGet, "/api/workspaces", nil, &list)
	if got := nonceOf(list[0]); got != "req-1" {
		t.Fatalf("after the refused create nonce %q, want req-1", got)
	}
	for _, bad := range []string{"has space", strings.Repeat("x", 65), "a/b"} {
		if w := e.do(http.MethodPost, "/api/workspaces/"+id+"/tasks", map[string]any{"name": "t-bad", "repos": []string{"b"}, "nonce": bad}, bearer); w.Code != http.StatusBadRequest {
			t.Fatalf("nonce %q: %d %s", bad, w.Code, w.Body)
		}
	}
}

// FT46-04: a retired task can come back; its name stays used, a worktree
// that is gone is named.
func TestRetiredTaskCanBeRestored(t *testing.T) {
	if isolate(t) {
		return
	}
	e := taskMetadataEnv(t)
	c := e.container()
	svc := filepath.Join(c, "repos/flat/svc")
	id := e.taskWorkspace(filepath.Join(c, "repos/a/main"), filepath.Join(c, "repos/b/main"), svc).ID
	var tv wsTaskView
	e.api(http.MethodPost, "/api/workspaces/"+id+"/tasks", map[string]any{"name": "t-back", "repos": []string{"a", "b"}, "requirement": map[string]string{"text": "接着改"}}, &tv)
	retired := func(ws wsView) (bool, bool) {
		for _, task := range ws.Tasks {
			if task.Name == "t-back" {
				return task.Retired, task.Requirement != nil
			}
		}
		t.Fatal("task t-back missing")
		return false, false
	}
	e.api(http.MethodDelete, "/api/workspaces/"+id+"/tasks/t-back", nil, nil)
	if w := e.do(http.MethodPost, "/api/workspaces/"+id+"/tasks/t-back/restore", nil, bearer); w.Code != http.StatusOK {
		t.Fatalf("restore: %d %s", w.Code, w.Body)
	} else {
		var res struct {
			Missing   []string
			Workspace wsView
		}
		json.Unmarshal(w.Body.Bytes(), &res)
		if r, req := retired(res.Workspace); r || !req || len(res.Missing) != 0 {
			t.Fatalf("restored: retired=%v requirement=%v missing=%v", r, req, res.Missing)
		}
	}
	if w := e.do(http.MethodPost, "/api/workspaces/"+id+"/tasks/t-back/restore", nil, bearer); w.Code != http.StatusNotFound {
		t.Fatalf("restoring an active task: %d", w.Code)
	}
	e.api(http.MethodDelete, "/api/workspaces/"+id+"/tasks/t-back", nil, nil)
	gone := filepath.Join(c, "repos/b/worktrees/t-back")
	if err := os.RemoveAll(gone); err != nil {
		t.Fatal(err)
	}
	var res struct{ Missing []string }
	e.api(http.MethodPost, "/api/workspaces/"+id+"/tasks/t-back/restore", nil, &res)
	if !slices.Equal(res.Missing, []string{gone}) {
		t.Fatalf("missing: %v", res.Missing)
	}
	// Still the same task: its name stays taken for a new one.
	msg, suggestion := e.conflict("/api/workspaces/"+id+"/tasks", map[string]any{"name": "t-back", "repos": []string{svc}})
	if !strings.Contains(msg, "已存在") || suggestion != "t-back-2" {
		t.Fatalf("name reuse after restore: %q %q", msg, suggestion)
	}
}
