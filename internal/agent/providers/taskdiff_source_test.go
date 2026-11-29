package providers

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestDiffTaskReportSources(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	repo := newGitRepo(t)
	base := gitFixture(t, repo, "rev-parse", "HEAD")
	w, err := planTaskWorktree(repo, "registered", "HEAD", filepath.Join(t.TempDir(), "worktrees"))
	if err != nil {
		t.Fatal(err)
	}
	if err := createTaskWorktree(w); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(w.Path, "outer.txt"), []byte("registered change\n"), 0600); err != nil {
		t.Fatal(err)
	}
	gitFixture(t, w.Path, "add", "outer.txt")
	gitFixture(t, w.Path, "commit", "-qm", "outer change")
	head := gitFixture(t, w.Path, "rev-parse", "HEAD")
	nested := filepath.Join(w.Path, "native")
	gitFixture(t, repo, "worktree", "add", "-qb", "native", nested, base)
	if err := os.WriteFile(filepath.Join(nested, "delivery.txt"), []byte("native delivery\n"), 0600); err != nil {
		t.Fatal(err)
	}
	gitFixture(t, nested, "add", "delivery.txt")
	gitFixture(t, nested, "commit", "-qm", "native delivery")
	delivery := gitFixture(t, nested, "rev-parse", "HEAD")
	// A hex-shaped tag must not masquerade as the reported object ID.
	gitFixture(t, repo, "tag", "abcd1234", head)
	for _, tc := range []struct {
		name, status string
		commits      []string
		relations    []string
	}{
		{"normal", "match", []string{head[:12]}, []string{"in_diff"}},
		{"nested", "mismatch", []string{delivery, head}, []string{"outside_branch", "in_diff"}},
		{"unknown", "unknown", []string{strings.Repeat("f", 40)}, []string{"unknown"}},
		{"evidence", "match", []string{base, head}, []string{"in_base", "in_diff"}},
		{"external evidence", "mismatch", []string{delivery}, []string{"outside_branch"}},
		{"mixed unknown and mismatch", "mismatch", []string{"deadbeef", delivery}, []string{"unknown", "outside_branch"}},
		{"no commits (delivery only in summary)", "unknown", nil, []string{}},
		{"refs and prose are unknown", "unknown", []string{"native", "HEAD", delivery + " evidence", "--all", "abcd1234"}, []string{"unknown", "unknown", "unknown", "unknown", "unknown"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			meta := TaskMeta{ID: "source-task", Worktree: w, Workdir: w.Path, Status: TaskDone, Created: time.Now(),
				Report: &TaskReport{Status: "done", Summary: "delivery " + delivery + " in " + nested, Commits: tc.commits}}
			dir := writeTaskFixture(t, meta, "source check")
			before, err := os.ReadFile(filepath.Join(dir, "meta.json"))
			if err != nil {
				t.Fatal(err)
			}
			d, err := DiffTask(meta.ID, "stat")
			if err != nil {
				t.Fatal(err)
			}
			s := d.Source
			if s.Status != tc.status || s.Kind != "registered_worktree" || s.Head != head || s.BaseCommit != base || s.Error != "" {
				t.Fatalf("source: %+v", s)
			}
			relations := []string{}
			for i, c := range s.ReportCommits {
				relations = append(relations, c.Relation)
				if c.Commit != tc.commits[i] || c.Message == "" {
					t.Fatalf("report source lost: %+v", c)
				}
				if c.Relation == "outside_branch" && !strings.Contains(c.Message, "用途未知") {
					t.Fatalf("inferred delivery intent: %+v", c)
				}
			}
			if !reflect.DeepEqual(relations, tc.relations) {
				t.Fatalf("relations %v, want %v", relations, tc.relations)
			}
			if len(d.Commits) != 1 || d.Commits[0].Hash != head || d.Path != w.Path || !strings.Contains(d.Committed, "outer.txt") || strings.Contains(d.Committed, "delivery.txt") {
				t.Fatalf("report redirected the diff: %+v", d)
			}
			after, err := os.ReadFile(filepath.Join(dir, "meta.json"))
			if err != nil || string(after) != string(before) {
				t.Fatalf("diff mutated task metadata: %v", err)
			}
		})
	}
}

func TestDiffTaskAdoptedMergedAncestorSource(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	repo := newGitRepo(t)
	baseBranch := currentBranchRef(repo)
	wt := filepath.Join(t.TempDir(), "adopted")
	gitFixture(t, repo, "worktree", "add", "-qb", "adopted", wt)
	gitFixture(t, wt, "commit", "--allow-empty", "-qm", "delivery")
	head := gitFixture(t, wt, "rev-parse", "HEAD")
	w, err := planAdoptedWorktree(wt, baseBranch)
	if err != nil {
		t.Fatal(err)
	}
	meta := TaskMeta{ID: "adopt-source", Workdir: wt, Worktree: w, Status: TaskDone, Created: time.Now(), Report: &TaskReport{Commits: []string{head}}}
	writeTaskFixture(t, meta, "adopted source")
	d, err := DiffTask(meta.ID, "stat")
	if err != nil || d.Source.Status != "match" || d.Source.ReportCommits[0].Relation != "in_diff" || len(d.Commits) != 1 {
		t.Fatalf("normal adopted: %+v %v", d, err)
	}
	gitFixture(t, repo, "merge", "--no-ff", "-qm", "merge delivery", "adopted")
	d, err = DiffTask(meta.ID, "stat")
	if err != nil || d.Source.Status != "match" || d.Source.ReportCommits[0].Relation != "in_base" || d.BaseCommit != head || len(d.Commits) != 0 {
		t.Fatalf("merged ancestor must not be a mismatch: %+v %v", d, err)
	}
}

// An adopted worktree's base ref can be deleted after it was registered.
// DiffTask must then fall back to the recorded BaseCommit, exactly like
// TaskWorktree.baseOf, keep producing the diff, and mark the report source
// relation unknown instead of failing the whole command.
func TestDiffTaskAdoptedDeletedBaseRefFallsBackToBaseCommit(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	repo := newGitRepo(t)
	// A dedicated base ref (not the main checkout's branch) so it can be
	// deleted while the main worktree keeps working.
	baseRef := "adopt-base"
	gitFixture(t, repo, "branch", baseRef)
	wt := filepath.Join(t.TempDir(), "adopted")
	gitFixture(t, repo, "worktree", "add", "-qb", "adopted", wt)
	gitFixture(t, wt, "commit", "--allow-empty", "-qm", "delivery")
	head := gitFixture(t, wt, "rev-parse", "HEAD")
	w, err := planAdoptedWorktree(wt, baseRef)
	if err != nil {
		t.Fatal(err)
	}
	if w.BaseCommit == "" {
		t.Fatal("adopted worktree has no recorded BaseCommit")
	}
	meta := TaskMeta{ID: "adopt-deleted-base", Workdir: wt, Worktree: w, Status: TaskDone, Created: time.Now(),
		Report: &TaskReport{Commits: []string{head}}}
	writeTaskFixture(t, meta, "adopted deleted base")
	gitFixture(t, repo, "branch", "-D", "--", baseRef)

	d, err := DiffTask(meta.ID, "stat")
	if err != nil {
		t.Fatalf("DiffTask must survive a deleted adopted base ref: %v", err)
	}
	if d.Source.Error != "" || d.Source.Status != "unknown" || d.BaseCommit != w.BaseCommit || d.Source.Head != head {
		t.Fatalf("fallback source: %+v", d)
	}
	if len(d.Source.ReportCommits) != 1 || d.Source.ReportCommits[0].Relation != "unknown" {
		t.Fatalf("report source must be unknown after fallback: %+v", d.Source.ReportCommits)
	}
	if len(d.Commits) != 1 || d.Commits[0].Hash != head {
		t.Fatalf("diff must still be computed from the recorded base: %+v", d.Commits)
	}
}

func TestTaskDiffSourceUnavailableIsUnknown(t *testing.T) {
	repo := newGitRepo(t)
	head := gitFixture(t, repo, "rev-parse", "HEAD")
	w := &TaskWorktree{Repo: repo, Branch: "absent", BaseCommit: head}
	report := &TaskReport{Commits: []string{head}}
	s := InspectTaskDiffSource(context.Background(), w, report)
	if s.Status != "unknown" || s.Error == "" || s.ReportCommits[0].Relation != "unknown" {
		t.Fatalf("unavailable branch: %+v", s)
	}
	w.Branch = currentBranchRef(repo)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	s = InspectTaskDiffSource(ctx, w, report)
	if s.Status != "unknown" || s.Error == "" {
		t.Fatalf("cancelled query: %+v", s)
	}
}

func TestTaskDiffSourceShallowHistoryIsUnknown(t *testing.T) {
	repo := newGitRepo(t)
	ancestor := gitFixture(t, repo, "rev-parse", "HEAD")
	gitFixture(t, repo, "commit", "--allow-empty", "-qm", "later")
	head := gitFixture(t, repo, "rev-parse", "HEAD")
	shallow := filepath.Join(t.TempDir(), "shallow")
	gitFixture(t, repo, "clone", "-q", "--depth=1", "file://"+repo, shallow)
	// The ancestor object exists locally, but the branch history stops at its
	// shallow head. Git's negative ancestry answer is not proof of a mismatch.
	gitFixture(t, shallow, "fetch", "-q", "--depth=1", "file://"+repo, ancestor)
	s := InspectTaskDiffSource(context.Background(), &TaskWorktree{Repo: shallow, Branch: currentBranchRef(shallow), BaseCommit: head}, &TaskReport{Commits: []string{ancestor}})
	if s.Status != "unknown" || s.ReportCommits[0].Hash != ancestor || s.ReportCommits[0].Relation != "unknown" || !strings.Contains(s.ReportCommits[0].Message, "浅克隆") {
		t.Fatalf("shallow ancestry guessed: %+v", s)
	}
}
