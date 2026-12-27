package review

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
	"loom/internal/gitx"
	"loom/internal/workspace"
)

// At a workspace root, Git discovery scales with touched checkouts, not
// edit directories. Only uncached reflogs need additional subprocesses.
func TestTouchedReposGitWorkScalesWithReflogs(t *testing.T) {
	e := newRootEnv(t)
	nested := newRepo(t, filepath.Join(e.pack, "nested"))
	write(t, filepath.Join(e.pack, "gen/new.go"), "package gen\n")
	run(t, e.exp, "commit", "--allow-empty", "-qm", "work")
	now := time.Now()
	m := model.Manifest{Version: 1, ID: "run-cost", CWD: e.root, Created: now.Add(-time.Hour)}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	fakeSnapshots(t, map[string]model.Snapshot{m.ID: {Agents: []model.Agent{{
		Status: model.Active, UserTurns: []model.Entry{{Time: now.Add(-time.Minute)}}, Seen: now,
		Changes: []model.Change{
			{Path: filepath.Join(e.exp, "src/app.go")}, {Path: filepath.Join(e.exp, "deleted/sub/a.go")},
			{Path: "repos/pack/main/src/app.go"}, {Path: "repos/pack/main/gen/new.go"},
			{Path: filepath.Join(nested, "src/app.go")}, {Path: filepath.Join(nested, "README.md")},
		},
	}}}})
	trace := filepath.Join(e.base, "git-trace.jsonl")
	t.Setenv("GIT_TRACE2_EVENT", trace)
	var previous []AgentRepo
	counts := make([]int, 2)
	for pass := range counts {
		if err := os.WriteFile(trace, nil, 0600); err != nil {
			t.Fatal(err)
		}
		got, err := TouchedRepos(context.Background(), e.ws, m.ID)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 3 || got[0].Repo != e.pack || got[1].Repo != nested || got[2].Repo != e.exp || !got[2].Commits ||
			got[0].Common == "" || got[1].Common == "" || got[2].Common == "" {
			t.Fatalf("touched repos: %+v", got)
		}
		if pass > 0 {
			for i := range got {
				if got[i] != previous[i] {
					t.Fatal("unchanged checkout changed its repository result")
				}
			}
		}
		previous = got
		f, err := os.Open(trace)
		if err != nil {
			t.Fatal(err)
		}
		dec := json.NewDecoder(f)
		for dec.More() {
			var event struct{ Event string }
			if err := dec.Decode(&event); err != nil {
				f.Close()
				t.Fatal(err)
			}
			if event.Event == "start" {
				counts[pass]++
			}
		}
		f.Close()
	}
	// Only exp's log has a recent commit. Each touched checkout needs
	// one repoIn, even when reached by multiple directories and a commit.
	if counts[0] > 4 || counts[1] != 3 {
		t.Fatalf("git subprocesses cold=%d warm=%d; want at most 4 cold reads and 3 checkout checks when warm", counts[0], counts[1])
	}
}

func TestAgentFilesSkipsOtherSnapshotsForCommittedChanges(t *testing.T) {
	e := newRootEnv(t)
	now := time.Now()
	for _, id := range []string{"run-main", "run-other"} {
		if err := store.Create(model.Manifest{Version: 1, ID: id, CWD: e.root, Created: now.Add(-time.Hour)}); err != nil {
			t.Fatal(err)
		}
	}
	readOther := false
	SetSnapshots(func(m model.Manifest, _ time.Duration) (model.Snapshot, bool) {
		if m.ID != "run-main" {
			readOther = true
		}
		return model.Snapshot{Agents: []model.Agent{{Status: model.Active, Started: now.Add(-time.Minute)}}}, true
	})
	t.Cleanup(func() { SetSnapshots(nil) })
	write(t, filepath.Join(e.exp, "README.md"), "committed\n")
	run(t, e.exp, "commit", "-qam", "work")

	var resp filesResponse
	path := "/api/review/files?" + q("ws", e.ws.ID, "repo", e.exp, "kind", KindAgent, "run", "run-main")
	if code := e.do(t, "GET", path, nil, &resp); code != 200 || readOther || len(resp.Files) != 0 || resp.Compare.ViaCommits != 1 {
		t.Fatalf("committed files status=%d readOther=%v response=%+v", code, readOther, resp)
	}
	// A new command change during both runs must still be withheld.
	write(t, filepath.Join(e.exp, "shared.txt"), "shared\n")
	resp = filesResponse{}
	if code := e.do(t, "GET", path, nil, &resp); code != 200 || !readOther || len(resp.Files) != 0 ||
		resp.Compare.Unlisted != 1 || resp.Compare.ViaCommits != 1 {
		t.Fatalf("mixed files status=%d readOther=%v response=%+v", code, readOther, resp)
	}
}

func TestWorkspaceCheckoutsKeepsResolvedWorkspaceBoundary(t *testing.T) {
	e := newRootEnv(t)
	outside := newRepo(t, filepath.Join(e.base, "outside"))
	for name, target := range map[string]string{"alias": e.pack, "escape": outside} {
		p := filepath.Join(e.root, "repos", name, "main")
		if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, p); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(e.root, "repos/broken/main/.git"), 0700); err != nil {
		t.Fatal(err)
	}
	ws := e.ws
	ws.Roots = append(slices.Clone(ws.Roots), workspace.Root{Path: e.exp})
	got := wsCheckouts(ws)
	want := []string{e.pack, e.style, e.exp, e.idle}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("checkouts = %v, want resolved, unique workspace checkouts %v", got, want)
	}
}

// A .git entry may redirect Git's actual worktree through core.worktree.
// Metadata discovery must not turn an outside checkout into an allowed one.
func TestTouchedReposKeepsGitWorktreeBoundary(t *testing.T) {
	e := newRootEnv(t)
	outside := newRepo(t, filepath.Join(e.base, "outside"))
	run(t, outside, "config", "core.worktree", outside)
	write(t, filepath.Join(e.root, "repos/redirect/main/.git"), "gitdir: "+filepath.Join(outside, ".git")+"\n")
	now := time.Now()
	m := model.Manifest{Version: 1, ID: "run-boundary", CWD: e.root, Created: now.Add(-time.Hour)}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	fakeSnapshots(t, map[string]model.Snapshot{m.ID: {Agents: []model.Agent{{
		Status: model.Active, UserTurns: []model.Entry{{Time: now.Add(-time.Minute)}}, Seen: now,
	}}}})
	got, err := TouchedRepos(context.Background(), e.ws, m.ID)
	if err != nil || len(got) != 0 {
		t.Fatalf("outside Git worktree was admitted: repos=%d err=%v", len(got), err)
	}
}

func TestCommittedInSkipsUnchangedWorktreeCreation(t *testing.T) {
	e := newRootEnv(t)
	now := time.Now()
	spans := []span{{now.Add(-time.Minute), now.Add(time.Minute)}}
	trace := filepath.Join(e.base, "creation-trace.jsonl")
	t.Setenv("GIT_TRACE2_EVENT", trace)
	if committedIn(context.Background(), e.exp, spans) {
		t.Fatal("creating a worktree is not a commit")
	}
	if raw, err := os.ReadFile(trace); err == nil && len(raw) > 0 {
		t.Fatal("worktree creation without commit actions spawned git")
	} else if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	// A commit appended after the negative answer is observed immediately.
	write(t, filepath.Join(e.exp, "added.txt"), "new\n")
	run(t, e.exp, "add", "added.txt")
	run(t, e.exp, "commit", "-qm", "new work")
	if !committedIn(context.Background(), e.exp, spans) {
		t.Fatal("new commit was hidden by the prior negative answer")
	}
}

func TestCommittedInOlderRunAndNewCommit(t *testing.T) {
	e := newRootEnv(t)
	now := time.Now().Truncate(time.Second)
	earlier := now.Add(-time.Hour)
	gitAt(t, e.pack, earlier, "commit", "--allow-empty", "-qm", "earlier run")
	gitAt(t, e.pack, earlier.Add(-time.Minute), "commit", "--allow-empty", "-qm", "clock moved back")
	current := []span{{now, now}}
	if committedIn(t.Context(), e.pack, current) || committedIn(t.Context(), e.idle, current) {
		t.Fatal("old commits counted in the current run")
	}
	if !committedIn(t.Context(), e.pack, []span{{earlier, earlier}}) {
		t.Fatal("an older run lost its commit at the span boundary")
	}
	gitAt(t, e.idle, now, "commit", "--allow-empty", "-qm", "new commit")
	if !committedIn(t.Context(), e.idle, current) {
		t.Fatal("appending a commit did not invalidate the old log result")
	}
}

func TestReflogPrefilterKeepsGitFallbacks(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "logs", "HEAD")
	header := strings.Repeat("0", 40) + " " + strings.Repeat("1", 40) + " t <t@example.com> 1 +0000"
	for _, message := range []string{
		"commit: new", "commit (initial): new", "commit (amend): new", "commit (merge): new",
		"merge topic: Merge made by the 'ort' strategy.", "pull: Merge made by the 'ort' strategy.",
		"cherry-pick: new", "revert: new", "reset: ambiguous\tseparator",
	} {
		write(t, path, header+"\t"+message+"\n")
		if _, needGit := scanReflog(dir, time.Time{}); !needGit {
			t.Errorf("Git must decide %q", message)
		}
	}
	for _, raw := range []string{
		strings.Replace(header, "> 1 ", "> bad ", 1) + "\tcommit: invalid timestamp\n",
		strings.Repeat(header+"\treset: moving to HEAD\n", maxReflog+1),
		header + "\treset: " + strings.Repeat("x", 128<<10) + "\n",
	} {
		write(t, path, raw)
		if _, needGit := scanReflog(dir, time.Now()); !needGit {
			t.Fatal("bounded scan must leave uncertain or long records to Git")
		}
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if _, needGit := scanReflog(dir, time.Time{}); needGit {
		t.Fatal("absent reflog has no commits")
	}
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	if _, needGit := scanReflog(dir, time.Time{}); !needGit {
		t.Fatal("unreadable log must retain Git's existing failure path")
	}
}

func TestReadReflogSkipsInactiveLogsAndKeepsEarlier(t *testing.T) {
	e := newRootEnv(t)
	gitDir, _, ok := gitx.Dirs(e.exp)
	if !ok {
		t.Fatal("fixture has no git directory")
	}
	trace := filepath.Join(e.base, "inactive-trace.jsonl")
	t.Setenv("GIT_TRACE2_EVENT", trace)
	read, err := readReflog(context.Background(), e.exp, gitDir)
	if err != nil || len(read.entries) != 0 || read.more {
		t.Fatal("small creation-only log changed its commit result")
	}
	if raw, err := os.ReadFile(trace); err == nil && len(raw) > 0 {
		t.Fatal("direct commit aggregation spawned git for an inactive log")
	} else if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	// More than maxReflog records still go through Git, even when every
	// action is a worktree creation/reset: Earlier depends on that tail.
	path := filepath.Join(gitDir, "logs", "HEAD")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	line := strings.SplitN(string(raw), "\n", 2)[0] + "\n"
	write(t, path, strings.Repeat(line, maxReflog+1))
	read, err = readReflog(context.Background(), e.exp, gitDir)
	if err != nil || len(read.entries) != 0 || !read.more || read.next.IsZero() {
		t.Fatal("inactive log's Earlier tail was lost")
	}
}
