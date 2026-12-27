package digest

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// mergeRepo is a small integration history on branch next. The window is
// 2026-11-02 – 11-05 (Shanghai): a topic branch with October dates merged on
// 11-03 counts, a commit on 11-01 and one on 11-06 do not.
func mergeRepo(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "proj")
	git := func(date string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@invalid",
			"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@invalid",
			"GIT_AUTHOR_DATE="+date, "GIT_COMMITTER_DATE="+date, "GIT_CONFIG_GLOBAL=/dev/null")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	commit := func(date, subject string) { git(date, "commit", "-q", "--allow-empty", "-m", subject) }
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	git("2026-10-01T00:00:00+08:00", "init", "-q", "-b", "master")
	commit("2026-10-01T00:00:00+08:00", "chore: init")
	git("2026-10-01T00:00:00+08:00", "checkout", "-q", "-b", "next")
	commit("2026-11-01T12:00:00+08:00", "feat(web): before the window")
	git("2026-10-20T00:00:00+08:00", "checkout", "-q", "-b", "topic")
	commit("2026-10-20T00:00:00+08:00", "feat(server): written in October")
	commit("2026-10-21T00:00:00+08:00", "fix(web): old bug")
	git("2026-11-03T10:00:00+08:00", "checkout", "-q", "next")
	git("2026-11-03T10:00:00+08:00", "merge", "-q", "--no-ff", "-m", "merge: topic", "topic")
	for i, s := range []string{"fix: b1", "fix(web): b2", "fix(api): b3", "fix: b4", "fix: b5", "fix: b6",
		"docs: readme", "chore(ci)!: drop", "build: pack", "random subject", "feat(web): add *bold* [x]", "perf: 快"} {
		commit("2026-11-03T11:"+twoDigits(i)+":00+08:00", s)
	}
	commit("2026-11-06T09:00:00+08:00", "feat: after the window")
	return dir
}

func twoDigits(n int) string { return string([]byte{byte('0' + n/10), byte('0' + n%10)}) }

func mergeWindow(t *testing.T) Window {
	return Window{From: at(t, "2026-11-02T00:00:00+08:00"), To: at(t, "2026-11-05T00:00:00+08:00"), Loc: loc(t)}
}

func TestMergedListsWhatEnteredTheBranchInTheWindow(t *testing.T) {
	dir := mergeRepo(t)
	m := &Merger{DefaultBranch: func(context.Context, string) (string, error) { return "master", nil }}
	got := m.Collect(context.Background(), []RepoRoot{{Path: dir, Name: "proj"}}, map[string]string{commonOf(t, dir): "next"}, mergeWindow(t))
	if len(got) != 1 || got[0].Error != "" || got[0].Branch != "next" || !got[0].Custom {
		t.Fatalf("sections = %+v", got)
	}
	if got[0].Total != 14 {
		t.Fatalf("total = %d, want 14 (2 merged + 12 direct)", got[0].Total)
	}
	type row struct {
		typ   string
		count int
		lines []string
	}
	var rows []row
	for _, g := range got[0].Groups {
		r := row{typ: g.Type, count: g.Count}
		for _, it := range g.Items {
			r.lines = append(r.lines, it.Line)
		}
		rows = append(rows, r)
	}
	want := []row{
		{"feat", 2, []string{"- server：written in October", `- web：add \*bold\* \[x\]`}},
		{"perf", 1, []string{"- 快"}},
		{"fix", 7, []string{"- api：b3", "- web：b2", "- b6", "- b5", "- b4"}}, // 5 newest, by scope
		{"docs", 1, nil},
		{"chore", 1, nil},
		{"", 2, []string{"- random subject", "- build: pack"}}, // unknown type is 未分类
	}
	if !reflect.DeepEqual(rows, want) {
		t.Fatalf("groups =\n%+v\nwant\n%+v", rows, want)
	}
	md := Report{Merged: got}.Markdown()
	for _, text := range []string{"## 合入", "### proj · next（14 个提交）", "- feat 2 · perf 1 · fix 7 · docs 1 · chore 1 · 未分类 2", "#### fix（7，最近 5 条）"} {
		if !strings.Contains(md, text) {
			t.Fatalf("markdown missing %q:\n%s", text, md)
		}
	}
	if out := (Report{Merged: got}).OutboundMarkdown(); strings.Contains(out, "October") || !strings.Contains(out, "- feat 2 · perf 1") {
		t.Fatalf("outbound must be counts only:\n%s", out)
	}
}

// Roots of one repository (the checkout, a linked worktree, a symlink to the
// checkout) make one section, a removed worktree adds nothing; the default branch applies without a choice;
// a moved tip is read again rather than served from the cache.
func TestMergedOneSectionPerRepositoryAndTipInvalidates(t *testing.T) {
	dir := mergeRepo(t)
	wt := filepath.Join(filepath.Dir(dir), "wt")
	if out, err := exec.Command("git", "-C", dir, "worktree", "add", "-q", wt, "master").CombinedOutput(); err != nil {
		t.Fatalf("worktree: %v %s", err, out)
	}
	link := filepath.Join(filepath.Dir(dir), "link")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	var asked []string
	m := &Merger{DefaultBranch: func(_ context.Context, d string) (string, error) { asked = append(asked, d); return "next", nil }}
	roots := []RepoRoot{{Path: filepath.Join(filepath.Dir(dir), "gone"), Name: "proj · gone"}, {Path: dir, Name: "proj"}, {Path: wt, Name: "proj"}, {Path: link, Name: "proj"}}
	w := Window{From: at(t, "2026-11-02T00:00:00+08:00"), To: at(t, "2026-11-08T00:00:00+08:00"), Loc: loc(t)}
	first := m.Collect(context.Background(), roots, nil, w)
	if len(first) != 1 || first[0].Custom || first[0].Total != 15 || !reflect.DeepEqual(asked, []string{dir}) {
		t.Fatalf("sections = %+v, default asked for %v", first, asked)
	}
	cmd := exec.Command("git", "-C", dir, "commit", "-q", "--allow-empty", "-m", "feat: later")
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@invalid", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@invalid",
		"GIT_AUTHOR_DATE=2026-11-07T09:00:00+08:00", "GIT_COMMITTER_DATE=2026-11-07T09:00:00+08:00")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("commit: %v %s", err, out)
	}
	if again := m.Collect(context.Background(), roots, nil, w); again[0].Total != 16 {
		t.Fatalf("after a new commit total = %d, want 16", again[0].Total)
	}
}

func TestMergedReportsAMissingBranch(t *testing.T) {
	dir := mergeRepo(t)
	m := &Merger{}
	got := m.Collect(context.Background(), []RepoRoot{{Path: dir, Name: "proj"}}, map[string]string{commonOf(t, dir): "gone"}, mergeWindow(t))
	if len(got) != 1 || !strings.Contains(got[0].Error, "gone") {
		t.Fatalf("sections = %+v", got)
	}
	if md := (Report{Merged: got}).Markdown(); !strings.Contains(md, "- 读取失败：") {
		t.Fatalf("markdown:\n%s", md)
	}
}

func TestWindowMultiDay(t *testing.T) {
	cases := []struct {
		from, to string
		want     bool
	}{
		{"2026-11-02T00:00:00+08:00", "2026-11-02T20:00:00+08:00", false}, // today
		{"2026-11-01T00:00:00+08:00", "2026-11-02T00:00:00+08:00", false}, // yesterday
		{"2026-11-01T00:00:00+08:00", "2026-11-02T00:00:01+08:00", true},
		{"2026-10-27T00:00:00+08:00", "2026-11-02T09:00:00+08:00", true}, // 最近 7 天
	}
	for _, tc := range cases {
		w := Window{From: at(t, tc.from), To: at(t, tc.to), Loc: loc(t)}
		if got := w.MultiDay(); got != tc.want {
			t.Fatalf("%s – %s: %v, want %v", tc.from, tc.to, got, tc.want)
		}
	}
}

func commonOf(t *testing.T, dir string) string {
	t.Helper()
	m := &Merger{}
	c, err := m.commonDir(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestMergedSameNamedTagDoesNotShadowBranch(t *testing.T) {
	dir := mergeRepo(t)
	gitRun := func(date string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@invalid",
			"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@invalid",
			"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
		)
		if date != "" {
			cmd.Env = append(cmd.Env, "GIT_AUTHOR_DATE="+date, "GIT_COMMITTER_DATE="+date)
		}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}

	// Create a same-named tag pointing at the initial pre-window master commit.
	oldSHA := gitRun("", "rev-parse", "refs/heads/master")
	gitRun("", "tag", "next", oldSHA)
	// Also create a remote-tracking ref origin/next and a same-named tag pointing to oldSHA.
	nextSHA := gitRun("", "rev-parse", "refs/heads/next")
	gitRun("", "update-ref", "refs/remotes/origin/next", nextSHA)
	gitRun("", "tag", "origin/next", oldSHA)
	// Tag-only commit ref and non-commit blob tag.
	gitRun("", "tag", "v1.0", nextSHA)
	blobSHA := gitRun("", "hash-object", "-w", "--stdin")
	gitRun("", "tag", "blob-only", blobSHA)

	common := commonOf(t, dir)
	w := mergeWindow(t)

	// 1) Local branch "next" wins over refs/tags/next; display Branch stays "next".
	m := &Merger{DefaultBranch: func(context.Context, string) (string, error) { return "next", nil }}
	got := m.Collect(context.Background(), []RepoRoot{{Path: dir, Name: "proj"}}, nil, w)
	if len(got) != 1 || got[0].Error != "" || got[0].Branch != "next" || got[0].Total != 14 {
		t.Fatalf("default branch shadowed by tag: %+v", got)
	}

	// 2) User-chosen remote-tracking branch "origin/next" wins over refs/tags/origin/next.
	gotRemote := m.Collect(context.Background(), []RepoRoot{{Path: dir, Name: "proj"}}, map[string]string{common: "origin/next"}, w)
	if len(gotRemote) != 1 || gotRemote[0].Error != "" || gotRemote[0].Branch != "origin/next" || gotRemote[0].Total != 14 {
		t.Fatalf("remote branch shadowed by tag: %+v", gotRemote)
	}

	// 3) Explicit "refs/tags/next" intentionally resolves to the tag (0 commits in window).
	gotTag := m.Collect(context.Background(), []RepoRoot{{Path: dir, Name: "proj"}}, map[string]string{common: "refs/tags/next"}, w)
	if len(gotTag) != 1 || gotTag[0].Error != "" || gotTag[0].Branch != "refs/tags/next" || gotTag[0].Total != 0 {
		t.Fatalf("explicit refs/tags/next: %+v", gotTag)
	}

	// 4) Tag-only commit ref "v1.0", full 40-char commit OID, HEAD, and rev expression still work.
	for _, ref := range []string{"v1.0", nextSHA, "HEAD", "HEAD~1"} {
		res := m.Collect(context.Background(), []RepoRoot{{Path: dir, Name: "proj"}}, map[string]string{common: ref}, w)
		if len(res) != 1 || res[0].Error != "" || res[0].Branch != ref || res[0].Total != 14 {
			t.Fatalf("passthrough ref %q: %+v", ref, res)
		}
	}

	// 5) Non-commit blob tag returns an explicit error instead of silently caching 0 commits.
	gotBlob := m.Collect(context.Background(), []RepoRoot{{Path: dir, Name: "proj"}}, map[string]string{common: "blob-only"}, w)
	if len(gotBlob) != 1 || gotBlob[0].Error == "" || !strings.Contains(gotBlob[0].Error, "blob-only") {
		t.Fatalf("blob-only tag should report error, got: %+v", gotBlob)
	}

	// 6) Cache invalidates when local branch tip moves while the same-named tag stays old.
	wide := Window{From: at(t, "2026-11-02T00:00:00+08:00"), To: at(t, "2026-11-08T00:00:00+08:00"), Loc: loc(t)}
	before := m.Collect(context.Background(), []RepoRoot{{Path: dir, Name: "proj"}}, map[string]string{common: "next"}, wide)
	if len(before) != 1 || before[0].Total != 15 {
		t.Fatalf("before new commit: %+v", before)
	}
	gitRun("2026-11-07T09:00:00+08:00", "commit", "-q", "--allow-empty", "-m", "feat: after tag")
	after := m.Collect(context.Background(), []RepoRoot{{Path: dir, Name: "proj"}}, map[string]string{common: "next"}, wide)
	if len(after) != 1 || after[0].Total != 16 {
		t.Fatalf("after new commit total = %+v, want 16", after)
	}
}
