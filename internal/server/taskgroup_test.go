package server

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"loom/internal/workspace"
	"loom/internal/worktrees"
)

// FT105-01 through the API: worktrees in two repositories with different
// directory names but one branch are one task (branch from the linked
// worktree cache); 「移出任务」 and 「归入任务」 change only task-groups.json.
func TestTaskGroupsByBranchAndManualAssignment(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	a, b := e.repos()
	wa := filepath.Join(e.home, "repos", "a", "worktrees", "sd-trace-a")
	wb := filepath.Join(e.home, "wts", "sd-trace-b")
	git(t, a, "worktree", "add", "-q", "-b", "trace/sd", wa)
	git(t, b, "worktree", "add", "-q", "-b", "trace/sd", wb)
	da := filepath.Join(e.home, "wts", "scratch-a")
	db := filepath.Join(e.home, "wts", "scratch-b")
	git(t, a, "worktree", "add", "-q", "--detach", da)
	git(t, b, "worktree", "add", "-q", "--detach", db)
	var v wsView
	// wb is also a saved directory: its branch must come from the cache too.
	e.createProject("p", []string{a, b, wb}, &v)
	file := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom", "workspaces.json")
	e.s.StartLinkedWorktrees()
	tasks := func() map[string][]string {
		out := map[string][]string{}
		for _, task := range e.wsRoots(v.ID).Tasks {
			r := append([]string{}, task.Roots...)
			sort.Strings(r)
			out[task.Name] = r
		}
		return out
	}
	sorted := func(p ...string) []string { sort.Strings(p); return p }
	eventually(t, "branch group", func() bool { return reflect.DeepEqual(tasks()["sd"], sorted(wa, wb)) })
	if got := tasks(); len(got["scratch-a"]) != 1 || len(got["scratch-b"]) != 1 {
		t.Fatalf("detached worktrees linked: %v", got)
	}
	saved, _ := os.ReadFile(file)
	put := func(path, task string) *httptest.ResponseRecorder {
		return e.do(http.MethodPut, "/api/workspaces/"+v.ID+"/task-of", map[string]any{"path": path, "task": task}, bearer)
	}
	if w := put(wb, "sd-trace-b"); w.Code != http.StatusOK { // 移出任务
		t.Fatalf("move out: %d %s", w.Code, w.Body)
	}
	if got := tasks(); !reflect.DeepEqual(got["sd-trace-b"], []string{wb}) || !reflect.DeepEqual(got["sd-trace-a"], []string{wa}) {
		t.Fatalf("after move out: %v", got)
	}
	if w := put(da, "sd-trace-a"); w.Code != http.StatusOK { // 归入任务
		t.Fatalf("assign: %d %s", w.Code, w.Body)
	}
	if got := tasks(); !reflect.DeepEqual(got["sd-trace-a"], sorted(wa, da)) {
		t.Fatalf("after assign: %v", got)
	}
	if w := put(da, ""); w.Code != http.StatusOK || len(tasks()["scratch-a"]) != 1 { // back to automatic
		t.Fatalf("withdraw: %d %v", w.Code, tasks())
	}
	if after, _ := os.ReadFile(file); !bytes.Equal(saved, after) {
		t.Fatal("workspaces.json changed: the grouping belongs in task-groups.json")
	}
	// The worktree is removed after the menu was opened: refused, nothing saved.
	if w := e.do(http.MethodPost, "/api/projects/"+v.ProjectID+"/worktrees/remove", map[string]any{"path": db}, bearer); w.Code != http.StatusOK {
		t.Fatalf("remove: %d %s", w.Code, w.Body)
	}
	if w := put(db, "sd-trace-a"); w.Code != http.StatusForbidden {
		t.Fatalf("gone worktree: %d %s", w.Code, w.Body)
	}
	if w := put(wa, "x/y"); w.Code != http.StatusBadRequest {
		t.Fatalf("bad name: %d %s", w.Code, w.Body)
	}
	// An unreadable task-groups.json only loses the manual grouping: views
	// still group automatically, writes are refused, and work again once the
	// file is readable.
	groups := filepath.Join(filepath.Dir(file), "task-groups.json")
	before, err := os.ReadFile(groups)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(groups, 0); err != nil {
		t.Fatal(err)
	}
	if got := tasks(); !reflect.DeepEqual(got["sd"], sorted(wa, wb)) {
		t.Fatalf("views with an unreadable file: %v", got)
	}
	if w := put(wa, "sd-trace-b"); w.Code < 400 || !strings.Contains(w.Body.String(), "读取任务手动归组失败") {
		t.Fatalf("write over unreadable file: %d %s", w.Code, w.Body)
	}
	if err := os.Chmod(groups, 0600); err != nil {
		t.Fatal(err)
	}
	if after, _ := os.ReadFile(groups); !bytes.Equal(before, after) {
		t.Fatalf("unreadable file replaced:\n%s\n%s", before, after)
	}
	if w := put(wa, "sd-trace-b"); w.Code != http.StatusOK || !reflect.DeepEqual(tasks()["sd-trace-b"], sorted(wa, wb)) {
		t.Fatalf("retry: %d %v", w.Code, tasks())
	}
}

// Branches that never link worktrees across repositories (FT105-01).
func TestGroupBranchSkipsDefaultBranches(t *testing.T) {
	for _, c := range []struct{ branch, base, want string }{
		{"trace/sd", "origin/main", "trace/sd"},
		{"", "origin/main", ""}, // detached
		{"main", "master", ""},
		{"master", "main", ""},
		{"develop", "origin/develop", ""},
		{"release", "release", ""},
		{"需求/样式", "", "需求/样式"},
	} {
		if got := groupBranch(worktrees.Linked{Branch: c.branch}, c.base); got != c.want {
			t.Errorf("groupBranch(%q, %q) = %q, want %q", c.branch, c.base, got, c.want)
		}
	}
}

// BG309-01 through the API: a retired task does not take in a worktree made
// later on its branch; the new worktree is its own task.
func TestRetiredTaskTakesNoNewWorktreeByBranch(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	a, b := e.repos()
	x := filepath.Join(e.home, "wts", "x")
	git(t, a, "worktree", "add", "-q", "-b", "feat/x", x)
	var v wsView
	e.createProject("p", []string{a, b}, &v)
	e.s.StartLinkedWorktrees()
	eventually(t, "task x", func() bool {
		for _, task := range e.wsRoots(v.ID).Tasks {
			if task.Name == "x" {
				return true
			}
		}
		return false
	})
	e.api(http.MethodDelete, "/api/workspaces/"+v.ID+"/tasks/x", nil, nil)
	newer := filepath.Join(e.home, "wts", "x-b")
	git(t, b, "worktree", "add", "-q", "-b", "feat/x", newer)
	eventually(t, "new worktree listed", func() bool { return rootAt(e.wsRoots(v.ID), newer) != nil })
	var list []struct {
		ID    string `json:"id"`
		Tasks []struct {
			Name    string   `json:"name"`
			Roots   []string `json:"roots"`
			Retired bool     `json:"retired"`
		} `json:"tasks"`
	}
	e.api(http.MethodGet, "/api/workspaces", nil, &list)
	got := map[string]string{}
	for _, w := range list {
		if w.ID != v.ID {
			continue
		}
		for _, task := range w.Tasks {
			for _, r := range task.Roots {
				got[r] = task.Name + map[bool]string{true: " (retired)", false: ""}[task.Retired]
			}
		}
	}
	if got[x] != "x (retired)" || got[newer] != "x-b" {
		t.Fatalf("tasks by root: %v", got)
	}
}

// 追加仓库 continues the branch the task's worktrees share, whatever name the
// task got (BG309-01: a renamed branch group, here "a-b-2").
func TestTaskBranchContinuesTheSharedBranch(t *testing.T) {
	existing := []workspace.Root{{Path: "/nowhere/1", Branch: "a/b"}, {Path: "/nowhere/2", Branch: "a/b"}}
	if got := taskBranch(existing, "a-b-2"); got != "a/b" {
		t.Fatalf("taskBranch = %q", got)
	}
	if got := taskBranch([]workspace.Root{{Path: "/nowhere/1", Branch: "a/b"}, {Path: "/nowhere/2", Branch: "c/d"}}, "t"); got != "t" {
		t.Fatalf("mixed branches: %q", got)
	}
}
