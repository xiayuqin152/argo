package providers

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/control"
)

// UT-09: review notes are copied when recorded and go once with the next
// send; a copy changed in between is refused instead of sent.
func TestTaskReviewNotesGoWithTheNextSendOnce(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	rec := filepath.Join(dir, "rec")
	fakeCLI(t, filepath.Join(dir, "claude"), rec, jsonLines(t, claudeStream(reportBlock, false)...), "", "", 0)
	runner := testRunner(t, dir)
	first := tasker{t}.await(StartTaskSpec(TaskSpec{CLI: "claude", Workdir: dir, Autonomy: AutonomyReadonly, Prompt: "做事"}, runner))

	var ce *control.Error
	for _, c := range []ReviewChange{{State: "approved"}, {State: ReviewAccepted, Head: "HEAD"}} {
		if _, err := SetTaskReview(first.ID, c); !errors.As(err, &ce) || ce.Code != control.CodeUsage {
			t.Fatalf("%+v: %v", c, err)
		}
	}
	notes := filepath.Join(dir, "notes.md")
	os.WriteFile(notes, []byte("第 2 节的测试漏了边界\n"), 0600)
	r, err := SetTaskReview(first.ID, ReviewChange{State: ReviewChanges, Notes: notes})
	if err != nil || r.State != ReviewChanges || r.Notes == nil || len(r.Notes.SHA256) != 64 {
		t.Fatalf("review: %+v %v", r, err)
	}
	os.WriteFile(notes, []byte("后来改的\n"), 0600) // the copy is what gets sent

	second := tasker{t}.await(SendTask(first.ID, "按审查意见改", runner))
	if in := recorded(t, rec, "stdin", 1); !strings.Contains(in, "第 2 节的测试漏了边界") || strings.Contains(in, "后来改的") || !strings.Contains(in, "按审查意见改") {
		t.Fatalf("second round input:\n%s", in)
	}
	if r, _ := ReadTaskReview(first.ID); r.Notes.Attached != second.ID || r.State != ReviewChanges {
		t.Fatalf("after send: %+v", r.Notes)
	}
	tasker{t}.await(SendTask(second.ID, "再跑一遍", runner))
	if in := recorded(t, rec, "stdin", 2); strings.Contains(in, "第 2 节") {
		t.Fatalf("notes sent twice:\n%s", in)
	}

	// New notes whose copy is changed before the send are refused.
	SetTaskReview(first.ID, ReviewChange{State: ReviewChanges, Notes: notes})
	copyPath, _ := TaskFile(first.ID, "review-notes.md")
	os.WriteFile(copyPath, []byte("被改过\n"), 0600)
	latest, _ := ResolveTaskRef(TaskRef{Family: first.ID})
	if _, err := SendTask(latest.ID, "x", runner); err == nil || !strings.Contains(err.Error(), "sha256") {
		t.Fatalf("tampered notes: %v", err)
	}
}

func TestTaskReviewDefaultHeadUsesBranch(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	repo := newGitRepo(t)
	const branch = "review-topic"
	gitFixture(t, repo, "branch", "-m", branch)
	tagHead := gitFixture(t, repo, "rev-parse", "HEAD")
	gitFixture(t, repo, "tag", branch)
	gitFixture(t, repo, "commit", "--allow-empty", "-qm", "branch tip")
	branchHead := gitFixture(t, repo, "rev-parse", "HEAD")
	const id, into = "review-default", "old-integration"
	worktree := &TaskWorktree{Repo: repo, Branch: branch, Base: "master", Path: repo}
	writeTaskFixture(t, TaskMeta{ID: id, TaskID: id, CLI: "claude", Workdir: repo, WriteRoot: repo, Worktree: worktree, Status: TaskDone, Created: time.Now()}, "x")
	for _, tc := range []struct {
		name   string
		before TaskReview
		change ReviewChange
		head   string
		merge  string
		into   string
	}{
		{name: "default-records-branch", change: ReviewChange{State: ReviewAccepted}, head: branchHead},
		{name: "same-head-dirty-record-is-preserved", before: TaskReview{Head: branchHead, Merge: tagHead, Into: into}, change: ReviewChange{State: ReviewAccepted}, head: branchHead, merge: tagHead, into: into},
		{name: "changed-default-head-clears-association", before: TaskReview{Head: tagHead, Merge: tagHead, Into: into}, change: ReviewChange{State: ReviewAccepted}, head: branchHead},
		{name: "default-with-explicit-merge", before: TaskReview{Head: tagHead, Merge: branchHead, Into: into}, change: ReviewChange{State: ReviewAccepted, Merge: "refs/tags/" + branch}, head: branchHead, merge: tagHead, into: into},
		{name: "explicit-short-head-keeps-git-precedence", before: TaskReview{Head: branchHead, Merge: tagHead, Into: into}, change: ReviewChange{State: ReviewAccepted, Head: branch}, head: tagHead},
		{name: "explicit-tag-head", change: ReviewChange{State: ReviewAccepted, Head: "refs/tags/" + branch}, head: tagHead},
		{name: "explicit-branch-head", change: ReviewChange{State: ReviewAccepted, Head: "refs/heads/" + branch}, head: branchHead},
		{name: "pending-without-head-keeps-record", before: TaskReview{Head: tagHead, Merge: tagHead, Into: into}, change: ReviewChange{State: ReviewPending}, head: tagHead, merge: tagHead, into: into},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := writeTaskReview(id, tc.before); err != nil {
				t.Fatal(err)
			}
			r, err := SetTaskReview(id, tc.change)
			if err != nil || r.State != tc.change.State || r.Head != tc.head || r.Merge != tc.merge || r.Into != tc.into {
				t.Fatalf("review = %+v, err = %v; want state=%s head=%s merge=%s into=%s", r, err, tc.change.State, tc.head, tc.merge, tc.into)
			}
			stored, err := ReadTaskReview(id)
			if err != nil || stored == nil || stored.State != r.State || stored.Head != r.Head || stored.Merge != r.Merge || stored.Into != r.Into {
				t.Fatalf("stored review = %+v, err = %v; want %+v", stored, err, r)
			}
		})
	}
}

func TestTaskReviewNewHeadDoesNotInheritMerge(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	repo := newGitRepo(t)
	commit := func(body string) string {
		t.Helper()
		if err := os.WriteFile(filepath.Join(repo, "review.txt"), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		gitFixture(t, repo, "add", "review.txt")
		gitFixture(t, repo, "commit", "-qm", body)
		return gitFixture(t, repo, "rev-parse", "HEAD")
	}
	first, second := commit("first"), commit("second")
	id := "review-transition"
	worktree := &TaskWorktree{Repo: repo, Branch: "master", Base: "master", Path: repo}
	writeTaskFixture(t, TaskMeta{ID: id, TaskID: id, CLI: "claude", Workdir: repo, WriteRoot: repo, Worktree: worktree, Status: TaskDone, Created: time.Now()}, "x")
	if err := writeTaskReview(id, TaskReview{State: ReviewMerged, Head: first, Merge: first, Into: "old-integration"}); err != nil {
		t.Fatal(err)
	}
	r, err := SetTaskReview(id, ReviewChange{State: ReviewAccepted, Head: first})
	if err != nil || r.Merge != first || r.Into != "old-integration" {
		t.Fatalf("same head must retain the old merge and target: %+v %v", r, err)
	}
	r, err = SetTaskReview(id, ReviewChange{State: ReviewAccepted, Head: second})
	if err != nil || r.Head != second || r.Merge != "" || r.Into != "" {
		t.Fatalf("a new head inherited the old merge: %+v %v", r, err)
	}
	r, err = SetTaskReview(id, ReviewChange{State: ReviewMerged, Head: first, Merge: first})
	if err != nil || r.Head != first || r.Merge != first {
		t.Fatalf("an explicit merge must win even with a new head: %+v %v", r, err)
	}
	r, err = SetTaskReview(id, ReviewChange{State: ReviewPending, Head: second})
	if err != nil || r.Head != second || r.Merge != "" || r.Into != "" {
		t.Fatalf("merged to pending retained a merge from another head: %+v %v", r, err)
	}
	r, err = SetTaskReview(id, ReviewChange{State: ReviewMerged, Merge: second})
	if err != nil || r.Head != second || r.Merge != second {
		t.Fatalf("an explicit merge on the current head was not retained: %+v %v", r, err)
	}
	r, err = SetTaskReview(id, ReviewChange{State: ReviewAccepted, Head: first})
	if err != nil || r.Head != first || r.Merge != "" || r.Into != "" {
		t.Fatalf("merged to accepted retained a merge from another head: %+v %v", r, err)
	}
}

// UT-10: a family branch merges --no-ff into an integration checkout; every
// refusal leaves the checkout as it was, a conflict is aborted.
func TestMergeTaskIntoAnIntegrationCheckout(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	for _, k := range []string{"GIT_AUTHOR_NAME", "GIT_COMMITTER_NAME"} {
		t.Setenv(k, "fixture")
	}
	for _, k := range []string{"GIT_AUTHOR_EMAIL", "GIT_COMMITTER_EMAIL"} {
		t.Setenv(k, "fixture@invalid")
	}
	repo := newGitRepo(t)
	if real, err := filepath.EvalSymlinks(repo); err == nil {
		repo = real
	}
	commit := func(path, name, body string) {
		t.Helper()
		os.WriteFile(filepath.Join(path, name), []byte(body), 0600)
		gitFixture(t, path, "add", "-A")
		gitFixture(t, path, "commit", "-qm", name)
	}
	integ := filepath.Join(filepath.Dir(repo), "integ")
	gitFixture(t, repo, "worktree", "add", "-q", "-b", "next", integ)
	plan, err := planTaskWorktree(repo, "feat/x", "next", filepath.Join(dir, "wt"))
	if err != nil {
		t.Fatal(err)
	}
	if err := createTaskWorktree(plan); err != nil {
		t.Fatal(err)
	}
	commit(plan.Path, "x.txt", "task\n")
	at := time.Now().Add(-time.Hour)
	writeTaskFixture(t, TaskMeta{ID: "m1", CLI: "claude", Engine: "claude", Autonomy: AutonomyFull, Workdir: plan.Path, WriteRoot: plan.Path, Worktree: plan, Status: TaskDone, Created: at}, "x")
	state := func() string {
		return gitFixture(t, integ, "rev-parse", "HEAD") + gitFixture(t, integ, "status", "--porcelain", "--untracked-files=all")
	}
	refuse := func(why string, wants ...string) {
		t.Helper()
		before := state()
		_, err := MergeTask("m1", integ)
		var re *RaceError
		if !errors.As(err, &re) {
			t.Fatalf("%s: %v", why, err)
		}
		for _, w := range wants {
			if !strings.Contains(err.Error(), w) {
				t.Fatalf("%s: %v lacks %q", why, err, w)
			}
		}
		if state() != before {
			t.Fatalf("%s changed the integration checkout", why)
		}
	}
	os.WriteFile(filepath.Join(integ, "wip.txt"), []byte("mine"), 0600)
	refuse("a dirty target", "未提交改动")
	os.Remove(filepath.Join(integ, "wip.txt"))
	writeTaskFixture(t, TaskMeta{ID: "writer", CLI: "claude", Engine: "claude", Autonomy: AutonomyFull, Workdir: integ, WriteRoot: integ, Status: TaskRunning, PID: os.Getpid(), Created: at}, "x")
	refuse("a writer in the target", "writer")
	writeTaskFixture(t, TaskMeta{ID: "writer", CLI: "claude", Engine: "claude", Autonomy: AutonomyFull, Workdir: integ, WriteRoot: integ, Status: TaskDone, Created: at}, "x")
	os.WriteFile(filepath.Join(plan.Path, "y.txt"), []byte("uncommitted"), 0600)
	refuse("uncommitted task work", plan.Path)
	os.Remove(filepath.Join(plan.Path, "y.txt"))
	if _, err := MergeTask("m1", t.TempDir()); err == nil {
		t.Fatal("a directory outside the repository was accepted")
	}
	commit(integ, "x.txt", "next\n")
	refuse("a conflict", "冲突", "x.txt", "merge --abort", "merge --no-ff refs/heads/feat/x") // BG74-02: the manual command names the branch, not a same-named tag

	gitFixture(t, integ, "reset", "-q", "--hard", "HEAD~1")
	res, err := MergeTask("m1", integ)
	if err != nil || res.Target != "next" || res.Commit != gitFixture(t, integ, "rev-parse", "HEAD") {
		t.Fatalf("merge: %+v %v", res, err)
	}
	if parents := strings.Fields(gitFixture(t, integ, "log", "-1", "--format=%P")); len(parents) != 2 {
		t.Fatalf("not --no-ff: %v", parents)
	}
	if r, _ := ReadTaskReview("m1"); r == nil || r.State != ReviewMerged || r.Merge != res.Commit || r.Into != integ || r.Head != gitFixture(t, repo, "rev-parse", "feat/x") {
		t.Fatalf("review: %+v", r)
	}
	refuse("nothing left to merge", "没有可合并的内容")
}

// BG62-03: a tag named like the task branch must not be what gets merged
// (git resolves refs/tags/<name> before refs/heads/<name>).
func TestMergeTaskIgnoresATagNamedLikeTheBranch(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	for _, k := range []string{"GIT_AUTHOR_NAME", "GIT_COMMITTER_NAME"} {
		t.Setenv(k, "fixture")
	}
	for _, k := range []string{"GIT_AUTHOR_EMAIL", "GIT_COMMITTER_EMAIL"} {
		t.Setenv(k, "fixture@invalid")
	}
	repo := newGitRepo(t)
	integ := filepath.Join(filepath.Dir(repo), "integ-tag")
	gitFixture(t, repo, "worktree", "add", "-q", "-b", "next", integ)
	plan, err := planTaskWorktree(repo, "feat/t", "next", filepath.Join(dir, "wt"))
	if err != nil {
		t.Fatal(err)
	}
	if err := createTaskWorktree(plan); err != nil {
		t.Fatal(err)
	}
	gitFixture(t, repo, "tag", "feat/t", "next") // same name, at the base
	os.WriteFile(filepath.Join(plan.Path, "t.txt"), []byte("task\n"), 0600)
	gitFixture(t, plan.Path, "add", "-A")
	gitFixture(t, plan.Path, "commit", "-qm", "work")
	writeTaskFixture(t, TaskMeta{ID: "tg", CLI: "claude", Engine: "claude", Autonomy: AutonomyFull, Workdir: plan.Path, WriteRoot: plan.Path, Worktree: plan, Status: TaskDone, Created: time.Now()}, "x")
	// task diff and the board count the branch's commit, not the tag's.
	if d, err := DiffTask("tg", "stat"); err != nil || len(d.Commits) != 1 {
		t.Fatalf("diff beside a same-named tag: %+v %v", d.Commits, err)
	}
	if rows, err := TaskBoard(BoardFilter{IDs: []string{"tg"}}, false); err != nil || rows[0].Worktree.Commits != 1 || rows[0].Worktree.Committed.Files != 1 {
		t.Fatalf("board beside a same-named tag: %+v %v", rows, err)
	}
	res, err := MergeTask("tg", integ)
	if err != nil {
		t.Fatalf("merge beside a same-named tag: %v", err)
	}
	if _, err := os.Stat(filepath.Join(integ, "t.txt")); err != nil {
		t.Fatalf("the branch's work is not in the target (%+v): %v", res, err)
	}
	if r, _ := ReadTaskReview("tg"); r.Head != gitFixture(t, repo, "rev-parse", "refs/heads/feat/t") {
		t.Fatalf("recorded head %s", r.Head)
	}
}
