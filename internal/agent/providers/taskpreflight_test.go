package providers

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// FT30-02: merge preflight of a board. Fixture: base → next changes h and
// "中 [x]*.txt"; a and b change f differently; c changes h like next does not.
func TestMergePreflight(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	repo := newGitRepo(t)
	odd := "中 [x]*.txt" // wildcard and multibyte characters in a conflicted path
	commit := func(branch string, files map[string]string) {
		t.Helper()
		gitFixture(t, repo, "checkout", "-q", branch)
		for name, body := range files {
			if err := os.WriteFile(filepath.Join(repo, name), []byte(body), 0600); err != nil {
				t.Fatal(err)
			}
		}
		gitFixture(t, repo, "add", "-A")
		gitFixture(t, repo, "commit", "-qm", branch)
	}
	base := currentBranchRef(repo)
	commit(base, map[string]string{"f": "f\n", "h": "h\n", odd: "o\n"})
	for _, b := range []string{"next", "a", "b", "c"} {
		gitFixture(t, repo, "branch", b, base)
	}
	commit("next", map[string]string{"h": "next\n", odd: "next\n"})
	commit("a", map[string]string{"f": "a\n"})
	commit("b", map[string]string{"f": "b\n"})
	commit("c", map[string]string{"h": "c\n", odd: "c\n"})
	gitFixture(t, repo, "checkout", "-q", base)
	at := time.Now().Add(-time.Hour)
	for i, b := range []string{"a", "b", "c", "gone"} {
		writeTaskFixture(t, TaskMeta{ID: "t-" + b, Name: b, CLI: "claude", Engine: "claude", Autonomy: AutonomyFull, Workdir: dir, Status: TaskDone, Created: at.Add(time.Duration(i) * time.Minute),
			Worktree: &TaskWorktree{Repo: repo, Branch: b, Base: "next", Path: filepath.Join(dir, b)}}, "x")
	}
	writeTaskFixture(t, TaskMeta{ID: "t-running", Name: "running", CLI: "claude", Engine: "claude", Autonomy: AutonomyFull, Workdir: dir, Status: TaskRunning, Created: at,
		Worktree: &TaskWorktree{Repo: repo, Branch: "a", Base: "next", Path: filepath.Join(dir, "r")}}, "x")
	objects := func() int {
		n := 0
		filepath.Walk(filepath.Join(repo, ".git", "objects"), func(_ string, info os.FileInfo, _ error) error {
			if info != nil && !info.IsDir() {
				n++
			}
			return nil
		})
		return n
	}
	before := objects()
	rows, err := TaskBoard(BoardFilter{IDs: []string{"t-a", "t-b", "t-c", "t-gone", "t-running"}}, false)
	if err != nil {
		t.Fatal(err)
	}
	p := MergePreflight(rows, "")
	byFamily := map[string]PreflightRow{}
	for _, r := range p.Rows {
		byFamily[r.Family] = r
	}
	if !p.Supported || len(p.Rows) != 4 {
		t.Fatalf("rows (the running family is left out): %+v", p)
	}
	if r := byFamily["t-a"]; r.Error != "" || len(r.Conflicts) != 0 || r.Into != "next" {
		t.Fatalf("a into next: %+v", r)
	}
	if r := byFamily["t-c"]; !slices.Equal(r.Conflicts, []string{"h", odd}) {
		t.Fatalf("c into next: %+v", r)
	}
	if r := byFamily["t-gone"]; r.Error == "" {
		t.Fatalf("a missing branch is reported: %+v", r)
	}
	if len(p.Pairs) != 1 || p.Pairs[0].A != "t-a" || p.Pairs[0].B != "t-b" || !slices.Equal(p.Pairs[0].Files, []string{"f"}) {
		t.Fatalf("pairs: %+v", p.Pairs)
	}
	if after := objects(); after != before {
		t.Fatalf("preflight wrote %d objects into the repository", after-before)
	}
	// A new commit on b that agrees with a: the cached answer for the old
	// commits does not stick.
	commit("b", map[string]string{"f": "a\n"})
	gitFixture(t, repo, "checkout", "-q", base)
	if p = MergePreflight(rows, ""); len(p.Pairs) != 0 {
		t.Fatalf("after b moved: %+v", p.Pairs)
	}
	// An explicit target replaces each family's base.
	if p = MergePreflight(rows, base); len(byName(p, "t-c").Conflicts) != 0 || byName(p, "t-c").Into != base {
		t.Fatalf("into %s: %+v", base, byName(p, "t-c"))
	}
	if p = MergePreflight(rows, "no-such-ref"); byName(p, "t-a").Error == "" {
		t.Fatalf("a missing target is reported: %+v", byName(p, "t-a"))
	}
}

func byName(p Preflight, family string) PreflightRow {
	for _, r := range p.Rows {
		if r.Family == family {
			return r
		}
	}
	return PreflightRow{}
}

// A git older than 2.38 is reported, and nothing is merged instead.
func TestMergePreflightOnOldGit(t *testing.T) {
	if isolate(t) {
		return
	}
	real, err := exec.LookPath("git")
	if err != nil {
		t.Skip("no git")
	}
	dir := taskTestEnvironment(t)
	log := filepath.Join(dir, "git.log")
	taskTestScript(t, filepath.Join(dir, "git"), `echo "$*" >> `+log+`
for a; do [ "$a" = version ] && { echo "git version 2.30.1"; exit 0; }; done
exec `+real+` "$@"`)
	p := MergePreflight([]BoardRow{{Family: "t", State: TaskDone, Worktree: &BoardDiff{Repo: dir, Branch: "b", Base: "main"}}}, "")
	calls, _ := os.ReadFile(log)
	if p.Supported || p.Git != "git version 2.30.1" || len(p.Rows) != 0 || strings.Contains(string(calls), "merge-tree") || strings.Contains(string(calls), "rev-parse") {
		t.Fatalf("old git: %+v; git calls:\n%s", p, calls)
	}
}
