package review

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
)

// gitAt runs git with the committer (and so the reflog) clock at at.
func gitAt(t *testing.T, dir string, at time.Time, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	stamp := strconv.FormatInt(at.Unix(), 10) + " +0000"
	cmd.Env = append(os.Environ(), "GIT_COMMITTER_DATE="+stamp, "GIT_AUTHOR_DATE="+stamp)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func fakeBusy(spans map[string]model.Snapshot, calls *[]string) BusyFunc {
	return func(m model.Manifest, wait time.Duration) (Busy, bool) {
		*calls = append(*calls, m.ID)
		s, ok := spans[m.ID]
		if !ok {
			return Busy{}, false
		}
		return BusyOf(m, s, time.Now()), true
	}
}

// FT87-01: a run's commits are the reflog entries of commit kinds inside its
// busy spans, newest first; an amend names the commit it replaced; a commit
// made while another run worked in the same checkout names that run; a run
// working elsewhere does not matter — nor does one whose directory merely
// contains the checkout (the workspace root) or lies in a work tree nested
// inside it (BG135-01).
func TestRunCommitsFromReflog(t *testing.T) {
	base := isolate(t)
	repo := newRepo(t, filepath.Join(base, "home/repos/r/main"))
	gitDir := filepath.Join(repo, ".git")
	now := time.Now().Truncate(time.Second)
	t1 := now.Add(-20 * time.Minute) // run-a turn 1: t1 … t1+2m
	t2 := now.Add(-5 * time.Minute)  // run-a turn 2: t2 … t2+3m (newRepo's own commit is later)
	mine := model.Manifest{Version: 1, ID: "run-a", Created: now.Add(-time.Hour), CWD: repo}
	nested := filepath.Join(repo, ".claude/worktrees/w")
	run(t, repo, "worktree", "add", "-q", "-b", "w", nested)
	alias := filepath.Join(base, "alias")
	if err := os.Symlink(repo, alias); err != nil {
		t.Fatal(err)
	}
	for _, m := range []model.Manifest{mine,
		{Version: 1, ID: "run-b", Created: now.Add(-time.Hour), CWD: filepath.Join(repo, "src")},
		{Version: 1, ID: "run-c", Created: now.Add(-time.Hour), CWD: "/elsewhere/repo"},
		// Not ready (no snapshot): busy for their whole life, still not this checkout's.
		{Version: 1, ID: "run-d", Created: now.Add(-time.Hour), CWD: filepath.Dir(repo)},
		{Version: 1, ID: "run-e", Created: now.Add(-time.Hour), CWD: nested},
		// The same checkout through a symlink counts.
		{Version: 1, ID: "run-f", Created: now.Add(-2 * time.Hour), CWD: filepath.Join(alias, "src")}} {
		if err := store.Create(m); err != nil {
			t.Fatal(err)
		}
	}
	snaps := map[string]model.Snapshot{
		"run-a": {Agents: []model.Agent{{Status: model.Done,
			UserTurns: []model.Entry{{Time: t1}, {Time: t2}},
			Entries:   []model.Entry{{Time: t1}, {Time: t1.Add(2 * time.Minute)}, {Time: t2}, {Time: t2.Add(3 * time.Minute)}}, Seen: t2.Add(3 * time.Minute)}}},
		// run-b works in a subdirectory of the same checkout during turn 2 only.
		"run-b": {Agents: []model.Agent{{Status: model.Done, UserTurns: []model.Entry{{Time: t2.Add(time.Minute)}},
			Entries: []model.Entry{{Time: t2.Add(2 * time.Minute)}}, Seen: t2.Add(2 * time.Minute)}}},
		"run-c": {Agents: []model.Agent{{Status: model.Active, UserTurns: []model.Entry{{Time: t1}}}}},
	}
	snaps["run-f"] = snaps["run-b"]

	write(t, filepath.Join(repo, "a.txt"), "1\n")
	gitAt(t, repo, t1.Add(10*time.Second), "add", "a.txt")
	gitAt(t, repo, t1.Add(10*time.Second), "commit", "-q", "-m", "修复：第一版 [*?]")
	first := gitAt(t, repo, t1, "rev-parse", "HEAD")
	gitAt(t, repo, t1.Add(20*time.Second), "commit", "-q", "--amend", "-m", "修复：改过的")
	amended := gitAt(t, repo, t1, "rev-parse", "HEAD")
	gitAt(t, repo, t1.Add(30*time.Second), "checkout", "-q", "-b", "side") // not a commit
	gitAt(t, repo, t1.Add(40*time.Second), "checkout", "-q", "main")
	write(t, filepath.Join(repo, "m.txt"), "m\n")
	gitAt(t, repo, t1.Add(50*time.Second), "checkout", "-q", "-b", "topic")
	gitAt(t, repo, t1.Add(50*time.Second), "add", "m.txt")
	gitAt(t, repo, t1.Add(50*time.Second), "commit", "-q", "-m", "topic work") // on topic: a commit too
	topic := gitAt(t, repo, t1, "rev-parse", "HEAD")
	gitAt(t, repo, t1.Add(55*time.Second), "checkout", "-q", "main")
	gitAt(t, repo, t1.Add(60*time.Second), "merge", "-q", "--no-ff", "-m", "merge topic", "topic")
	merged := gitAt(t, repo, t1, "rev-parse", "HEAD")
	write(t, filepath.Join(repo, "idle.txt"), "x\n")
	gitAt(t, repo, t1.Add(8*time.Minute), "add", "idle.txt")
	gitAt(t, repo, t1.Add(8*time.Minute), "commit", "-q", "-m", "between turns") // idle: not run-a's
	// In turn 2, a fast-forward onto that idle commit moves HEAD but makes none.
	gitAt(t, repo, t2.Add(20*time.Second), "checkout", "-q", "-b", "ff", "HEAD~1")
	gitAt(t, repo, t2.Add(30*time.Second), "merge", "-q", "--ff-only", "main")
	gitAt(t, repo, t2.Add(40*time.Second), "checkout", "-q", "main")
	write(t, filepath.Join(repo, "b.txt"), "2\n")
	gitAt(t, repo, t2.Add(90*time.Second), "add", "b.txt")
	gitAt(t, repo, t2.Add(90*time.Second), "commit", "-q", "-m", "shared time")
	shared := gitAt(t, repo, t2, "rev-parse", "HEAD")

	var calls []string
	got, _, err := RunCommits(context.Background(), mine, BusyOf(mine, snaps["run-a"], now), repo, gitDir, fakeBusy(snaps, &calls))
	if err != nil {
		t.Fatal(err)
	}
	type row struct{ sha, action, subject, replaced, others string }
	var rows []row
	for _, c := range got {
		rows = append(rows, row{c.SHA, c.Action, c.Subject, c.Replaced, strings.Join(c.Others, ",")})
	}
	want := []row{
		{shared, "commit", "shared time", "", "run-b,run-f"},
		{merged, "merge", "merge topic", "", ""},
		{topic, "commit", "topic work", "", ""},
		{amended, "amend", "修复：改过的", first, ""},
		{first, "commit", "修复：第一版 [*?]", "", ""},
	}
	if len(rows) != len(want) {
		t.Fatalf("commits = %+v, want %+v", rows, want)
	}
	for i := range want {
		if rows[i] != want[i] {
			t.Fatalf("commit %d = %+v, want %+v", i, rows[i], want[i])
		}
	}
	if !got[3].At.Equal(t1.Add(20 * time.Second)) {
		t.Fatalf("amend at %v, want the reflog time %v", got[3].At, t1.Add(20*time.Second))
	}
	if strings.Join(calls, ",") != "run-b,run-f" {
		t.Fatalf("busy asked for %v, want only the same checkout's run-b and run-f", calls)
	}

	// A run whose snapshot is not ready counts as busy for its whole life.
	delete(snaps, "run-b")
	got, _, err = RunCommits(context.Background(), mine, BusyOf(mine, snaps["run-a"], now), repo, gitDir, fakeBusy(snaps, &calls))
	if err != nil || len(got) != 5 || strings.Join(got[4].Others, ",") != "run-b" {
		t.Fatalf("unready run-b: %v %+v", err, got)
	}
}

// The reflog read fails when git cannot run, and a later read after git is
// back sees new commits: nothing of the failure or the old reflog is kept.
func TestRunCommitsRetriesAfterGitFails(t *testing.T) {
	base := isolate(t)
	repo := newRepo(t, filepath.Join(base, "home/repos/r/main"))
	gitDir := filepath.Join(repo, ".git")
	now := time.Now().Truncate(time.Second)
	m := model.Manifest{Version: 1, ID: "run-a", Created: now.Add(-time.Hour), CWD: repo}
	store.Create(m)
	// The turn starts after newRepo's own commit.
	busy := BusyOf(m, model.Snapshot{Agents: []model.Agent{{Status: model.Active, UserTurns: []model.Entry{{Time: now.Add(10 * time.Second)}}}}}, now.Add(time.Minute))
	none := func(model.Manifest, time.Duration) (Busy, bool) { return Busy{}, true }

	path := os.Getenv("PATH")
	t.Setenv("PATH", t.TempDir()) // no git
	if _, _, err := RunCommits(context.Background(), m, busy, repo, gitDir, none); err == nil {
		t.Fatal("no error without git")
	}
	t.Setenv("PATH", path)
	if got, _, err := RunCommits(context.Background(), m, busy, repo, gitDir, none); err != nil || len(got) != 0 {
		t.Fatalf("before any commit in the span: %v %+v", err, got)
	}
	write(t, filepath.Join(repo, "c.txt"), "3\n")
	gitAt(t, repo, now.Add(30*time.Second), "add", "c.txt")
	gitAt(t, repo, now.Add(30*time.Second), "commit", "-q", "-m", "after")
	got, _, err := RunCommits(context.Background(), m, busy, repo, gitDir, none)
	if err != nil || len(got) != 1 || got[0].Subject != "after" {
		t.Fatalf("new commit not seen (stale reflog cache): %v %+v", err, got)
	}
}

// BG135-02: only the newest maxReflog entries are read; when the first entry
// past them still lies in the run's busy time, the answer says earlier
// commits are missing instead of dropping them silently.
func TestRunCommitsSaysWhenEarlierEntriesWereNotRead(t *testing.T) {
	base := isolate(t)
	repo := newRepo(t, filepath.Join(base, "home/repos/r/main"))
	old := maxReflog
	maxReflog = 3
	t.Cleanup(func() { maxReflog = old })
	now := time.Now().Truncate(time.Second)
	at := func(m int) time.Time { return now.Add(time.Duration(m) * time.Minute) } // after newRepo's commit
	for i := 1; i <= 5; i++ {
		gitAt(t, repo, at(i), "commit", "-q", "--allow-empty", "-m", "c"+strconv.Itoa(i))
	}
	m := model.Manifest{Version: 1, ID: "run-a", Created: now.Add(-time.Hour), CWD: repo}
	store.Create(m)
	none := func(model.Manifest, time.Duration) (Busy, bool) { return Busy{}, true }
	for _, tc := range []struct {
		from    int // busy from at(from) to at(9)
		earlier bool
	}{
		{0, true},  // c2 (the first unread entry) is in the busy time
		{2, true},  // c2 is at the span's start (slack included)
		{3, false}, // c2 is before the run worked
	} {
		busy := BusyOf(m, model.Snapshot{Agents: []model.Agent{{Status: model.Done, UserTurns: []model.Entry{{Time: at(tc.from)}},
			Entries: []model.Entry{{Time: at(9)}}, Seen: at(9)}}}, at(10))
		got, earlier, err := RunCommits(context.Background(), m, busy, repo, filepath.Join(repo, ".git"), none)
		var subjects []string
		for _, c := range got {
			subjects = append(subjects, c.Subject)
		}
		if err != nil || strings.Join(subjects, ",") != "c5,c4,c3" || earlier != tc.earlier {
			t.Errorf("busy from %d: %v %v earlier=%v, want c5,c4,c3 earlier=%v", tc.from, err, subjects, earlier, tc.earlier)
		}
	}
}

func TestReflogCacheLRUEviction(t *testing.T) {
	prevCap := maxReflogCache
	maxReflogCache = 3
	resetCache := func() {
		reflogs.Lock()
		clear(reflogs.by)
		reflogs.order.Init()
		reflogs.Unlock()
	}
	resetCache()
	t.Cleanup(func() {
		maxReflogCache = prevCap
		resetCache()
	})

	base := isolate(t)
	repos := make([]string, 4)
	logFiles := make([]string, 4)
	for i := range repos {
		r := newRepo(t, filepath.Join(base, "r"+strconv.Itoa(i)))
		repos[i] = r
		logFiles[i] = filepath.Join(r, ".git", "logs", "HEAD")
	}

	// Populate 3 repos (fills cap=3).
	for i := 0; i < 3; i++ {
		if _, err := readReflog(context.Background(), repos[i], filepath.Join(repos[i], ".git")); err != nil {
			t.Fatalf("readReflog r%d: %v", i, err)
		}
	}
	// Re-read r0 (cache hit promotes r0 to MRU, leaving r1 as LRU).
	if _, err := readReflog(context.Background(), repos[0], filepath.Join(repos[0], ".git")); err != nil {
		t.Fatalf("hit r0: %v", err)
	}
	// Reading r3 must evict ONLY r1, keeping hot r0, r2, r3 cached (no wholesale clear).
	if _, err := readReflog(context.Background(), repos[3], filepath.Join(repos[3], ".git")); err != nil {
		t.Fatalf("readReflog r3: %v", err)
	}

	reflogs.Lock()
	_, has0 := reflogs.by[logFiles[0]]
	_, has1 := reflogs.by[logFiles[1]]
	_, has2 := reflogs.by[logFiles[2]]
	_, has3 := reflogs.by[logFiles[3]]
	gotLen := len(reflogs.by)
	gotOrder := reflogs.order.Len()
	reflogs.Unlock()
	if !has0 || has1 || !has2 || !has3 || gotLen != 3 || gotOrder != 3 {
		t.Fatalf("reflog LRU mismatch: r0=%v r1=%v r2=%v r3=%v len=%d order=%d", has0, has1, has2, has3, gotLen, gotOrder)
	}
}
