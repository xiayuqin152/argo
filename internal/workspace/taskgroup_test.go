package workspace

import (
	"reflect"
	"testing"

	"loom/internal/discover"
)

// FT105-01: worktrees of one requirement whose directory names carry the
// repository (`style-delta-trace-admix-20261104`, `…-pack-…`) but share a
// branch form one task; default branches and detached HEADs never link
// worktrees; a manual assignment beats both rules. Shapes follow the user's
// workspace (anonymised).
func TestTasksGroupByDirectoryOrBranch(t *testing.T) {
	wt := func(repo, dir, branch string) Root {
		return Root{Path: "/w/repos/" + repo + "/worktrees/" + dir, Repo: repo, Kind: discover.KindWorktree, Worktree: dir, Branch: branch}
	}
	roots := []Root{
		{Path: "/w/repos/admix/main", Repo: "admix", Kind: discover.KindMain},
		wt("admix", "style-delta-trace-admix-20261104", "trace/style-delta-20261104"),
		wt("ether", "style-delta-trace-ether-20261104", "trace/style-delta-20261104"),
		wt("pack", "style-delta-trace-pack-20261104", "trace/style-delta-20261104"),
		// Same repository, two checkouts, each its own branch: only a manual
		// assignment joins them.
		wt("inspire", "style-delta-trace-inspire1-20261104", "trace/style-delta-inspire1"),
		wt("inspire", "style-delta-trace-inspire2-20261104", "trace/style-delta-inspire2"),
		// A plain multi-repo task: same directory name.
		wt("api", "feat-x", "feat/x"),
		wt("web", "feat-x", "feat/x"),
		// Default branches and detached HEADs (Branch "") never link.
		wt("api", "scratch-a", ""),
		wt("web", "scratch-b", ""),
		// Non-ASCII branch, glob characters in directory names.
		wt("api", "需求[1]-api", "需求/样式*"),
		wt("web", "需求[1]-web", "需求/样式*"),
		// A worktree the user moved out of its branch group.
		wt("engine", "style-delta-trace-engine-20261104", "trace/style-delta-20261104"),
	}
	taskOf := map[string]string{
		"/w/repos/inspire/worktrees/style-delta-trace-inspire2-20261104": "style-delta-20261104",
		"/w/repos/engine/worktrees/style-delta-trace-engine-20261104":    "style-delta-trace-engine-20261104",
	}
	got := map[string][]string{}
	for _, task := range (Workspace{Roots: roots, TaskOf: taskOf}).Tasks() {
		got[task.Name] = task.Roots
	}
	want := map[string][]string{
		"style-delta-20261104": {
			"/w/repos/admix/worktrees/style-delta-trace-admix-20261104",
			"/w/repos/ether/worktrees/style-delta-trace-ether-20261104",
			"/w/repos/pack/worktrees/style-delta-trace-pack-20261104",
			"/w/repos/inspire/worktrees/style-delta-trace-inspire2-20261104",
		},
		"style-delta-trace-inspire1-20261104": {"/w/repos/inspire/worktrees/style-delta-trace-inspire1-20261104"},
		"feat-x":                              {"/w/repos/api/worktrees/feat-x", "/w/repos/web/worktrees/feat-x"},
		"scratch-a":                           {"/w/repos/api/worktrees/scratch-a"},
		"scratch-b":                           {"/w/repos/web/worktrees/scratch-b"},
		"样式*":                                 {"/w/repos/api/worktrees/需求[1]-api", "/w/repos/web/worktrees/需求[1]-web"},
		"style-delta-trace-engine-20261104":   {"/w/repos/engine/worktrees/style-delta-trace-engine-20261104"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("tasks:\n got %v\nwant %v", got, want)
	}
	// TaskRoots follows the same grouping (task API, retire, changes).
	if n := len((Workspace{Roots: roots, TaskOf: taskOf}).TaskRoots("style-delta-20261104")); n != 4 {
		t.Fatalf("TaskRoots = %d", n)
	}
	// 追加仓库 creates the new worktree on the group's full branch (taskBranch),
	// in a directory named after that branch: it joins by the branch.
	more := append(roots, wt("sdk", "trace-style-delta-20261104", "trace/style-delta-20261104"))
	if n := len((Workspace{Roots: more, TaskOf: taskOf}).TaskRoots("style-delta-20261104")); n != 5 {
		t.Fatalf("added repo not in the task: %d", n)
	}
}

// BG309-01: worktrees join only by the same directory name or the same full
// branch. The shortened branch name is a display name: when two groups (or a
// directory-named task, or a retired task) want it, each branch group uses
// its full branch instead. A retired task does not take in new worktrees by
// branch.
func TestTaskNamesNeverMergeOnAShortenedName(t *testing.T) {
	wt := func(dir, branch string) Root {
		return Root{Path: "/w/" + dir, Kind: discover.KindWorktree, Worktree: dir, Branch: branch}
	}
	cases := []struct {
		name    string
		roots   []Root
		retired []string
		want    map[string][]string
	}{
		{"two owners of login and a directory named login", []Root{
			wt("fa", "fix/login"), wt("fb", "fix/login"), wt("ya", "alice/login"), wt("yb", "alice/login"), wt("login", ""),
		}, nil, map[string][]string{
			"fix-login": {"/w/fa", "/w/fb"}, "alice-login": {"/w/ya", "/w/yb"}, "login": {"/w/login"},
		}},
		{"a unique shortened name is kept", []Root{wt("sd-a", "trace/sd"), wt("sd-b", "trace/sd")}, nil,
			map[string][]string{"sd": {"/w/sd-a", "/w/sd-b"}}},
		{"retired x keeps its worktree, new feat/x worktrees are their own task", []Root{
			wt("x", "feat/x"), wt("x-web", "feat/x"), wt("x-api", "feat/x"),
		}, []string{"x"}, map[string][]string{"x": {"/w/x"}, "feat-x": {"/w/x-web", "/w/x-api"}}},
		{"a single new worktree on the retired branch keeps its directory name", []Root{
			wt("x", "feat/x"), wt("x-web", "feat/x"),
		}, []string{"x"}, map[string][]string{"x": {"/w/x"}, "x-web": {"/w/x-web"}}},
		{"a retired name with no worktree left is still not reused", []Root{
			wt("x-web", "feat/x"), wt("x-api", "feat/x"),
		}, []string{"x"}, map[string][]string{"feat-x": {"/w/x-web", "/w/x-api"}}},
		{"slashes and glob characters", []Root{
			wt("1", "a/b/c*"), wt("2", "a/b/c*"), wt("3", "q/b/c*"), wt("4", "q/b/c*"),
		}, nil, map[string][]string{"a-b-c*": {"/w/1", "/w/2"}, "q-b-c*": {"/w/3", "/w/4"}}},
		{"the full name is taken too", []Root{
			wt("m1", "a/b"), wt("m2", "a/b"), wt("b", ""), wt("a-b", ""),
		}, nil, map[string][]string{"a-b-2": {"/w/m1", "/w/m2"}, "b": {"/w/b"}, "a-b": {"/w/a-b"}}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := map[string][]string{}
			for _, task := range (Workspace{Roots: c.roots, HiddenTasks: c.retired}).Tasks() {
				got[task.Name] = task.Roots
			}
			if !reflect.DeepEqual(got, c.want) {
				t.Fatalf("tasks:\n got %v\nwant %v", got, c.want)
			}
		})
	}
}
