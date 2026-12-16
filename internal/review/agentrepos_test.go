package review

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
	"loom/internal/workspace"
	"loom/internal/workspace/workspacetest"
)

// rootEnv is a WorkspaceKit-style workspace root that is no git repository:
// repos/pack/main, repos/style/main with a worktree repos/style/worktrees/exp,
// and repos/idle/main the Agent never touches.
type rootEnv struct {
	base, root, pack, style, exp, idle string
	ws                                 workspace.Workspace
	mux                                *http.ServeMux
}

func newRootEnv(t *testing.T) *rootEnv {
	base := isolate(t)
	root := filepath.Join(base, "home/ws")
	// The setup's commits are older than any busy time of the tests.
	old := time.Now().Add(-2 * time.Hour).Format(time.RFC3339)
	t.Setenv("GIT_COMMITTER_DATE", old)
	t.Setenv("GIT_AUTHOR_DATE", old)
	e := &rootEnv{base: base, root: root,
		pack: newRepo(t, filepath.Join(root, "repos/pack/main")), style: newRepo(t, filepath.Join(root, "repos/style/main")),
		idle: newRepo(t, filepath.Join(root, "repos/idle/main"))}
	e.exp = filepath.Join(root, "repos/style/worktrees/exp")
	run(t, e.style, "worktree", "add", "-q", "-b", "exp", e.exp)
	os.Unsetenv("GIT_COMMITTER_DATE")
	os.Unsetenv("GIT_AUTHOR_DATE")
	ws := workspace.OpenAt(filepath.Join(base, "config/loom/workspaces.json"))
	r, err := workspace.MakeRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	e.ws, err = workspacetest.Create(ws, "w", []workspace.Root{r})
	if err != nil {
		t.Fatal(err)
	}
	svc, err := New(ws, "/bin/false")
	if err != nil {
		t.Fatal(err)
	}
	e.mux = http.NewServeMux()
	svc.Register(e.mux)
	return e
}

func (e *rootEnv) do(t *testing.T, method, path string, body, out any) int {
	t.Helper()
	var input string
	if body != nil {
		input = jsonOf(t, body)
	}
	resp := httptest.NewRecorder()
	e.mux.ServeHTTP(resp, httptest.NewRequest(method, path, strings.NewReader(input)))
	if out != nil {
		if err := json.Unmarshal(resp.Body.Bytes(), out); err != nil {
			t.Fatalf("%s %s returned %d: %v", method, path, resp.Code, err)
		}
	}
	return resp.Code
}

// FT174-01: an Agent working at a workspace root that is no repository
// gets its review candidates from what it wrote: each file's repository
// (a worktree counts as its own checkout), with the files it changed there,
// most first. Relative edit paths count from its cwd. A repository whose
// HEAD got a commit while it worked counts too (FT175-01's set).
func TestAgentReposOfAWorkspaceRootAgent(t *testing.T) {
	e := newRootEnv(t)
	now := time.Now()
	store.Create(model.Manifest{Version: 1, ID: "run-a", Created: now.Add(-time.Hour), CWD: e.root})
	turn := now.Add(-10 * time.Minute)
	var changes []model.Change
	for _, rel := range []string{"a.go", "b.go", "c.go"} {
		p := filepath.Join(e.exp, rel)
		write(t, p, "package exp\n")
		changes = append(changes, model.Change{Path: p, At: turn.Add(time.Minute)})
	}
	write(t, filepath.Join(e.pack, "idl/x.thrift"), "struct X {}\n")
	changes = append(changes, model.Change{Path: "repos/pack/main/idl/x.thrift", At: turn.Add(time.Minute)}) // relative to its cwd
	changes = append(changes, model.Change{Path: filepath.Join(e.root, "notes.txt"), At: turn})              // in no repository
	fakeSnapshots(t, map[string]model.Snapshot{"run-a": {Agents: []model.Agent{{
		Status: model.Active, UserTurns: []model.Entry{{Time: turn}}, Changes: changes, Seen: now,
	}}}})
	// style/main got a commit during its turn (it committed from there);
	// the review counts a committed file under 「随提交进入」 (RF-2), so the
	// candidate shows 0 files but is listed.
	write(t, filepath.Join(e.style, "cron.go"), "package style\n")
	run(t, e.style, "add", "cron.go")
	run(t, e.style, "commit", "-qm", "cron")

	var got struct {
		Repos []AgentRepo `json:"repos"`
	}
	if code := e.do(t, "GET", "/api/review/agent-repos?"+q("ws", e.ws.ID, "run", "run-a"), nil, &got); code != 200 {
		t.Fatalf("agent-repos %d", code)
	}
	want := []AgentRepo{{Repo: e.exp, Name: "style/exp", Files: 3}, {Repo: e.pack, Name: "pack/main", Files: 1}, {Repo: e.style, Name: "style/main", Files: 0, Commits: true}}
	if len(got.Repos) != len(want) {
		t.Fatalf("repos %+v, want %+v", got.Repos, want)
	}
	for i := range want {
		if got.Repos[i] != want[i] {
			t.Fatalf("repo %d: %+v, want %+v", i, got.Repos[i], want[i])
		}
	}
	if code := e.do(t, "GET", "/api/review/agent-repos?"+q("ws", e.ws.ID, "run", "../x"), nil, nil); code != http.StatusBadRequest {
		t.Fatalf("bad run: %d", code)
	}
	// The review of one of them takes the relative edit record as an edit
	// record (not a command change found by time).
	c, err := Resolve(context.Background(), e.pack, Spec{Kind: KindAgent, Run: "run-a"})
	if err != nil || len(c.Paths) != 1 || c.Paths[0] != "idl/x.thrift" || len(c.Shell) != 0 {
		t.Fatalf("pack review: %v %+v", err, c.Paths)
	}
}

func TestAgentReposDistinguishSameNamedWorktree(t *testing.T) {
	e := newRootEnv(t)
	linked := filepath.Join(filepath.Dir(e.exp), "main")
	run(t, e.style, "worktree", "add", "-q", "--detach", linked)
	m := model.Manifest{Version: 1, ID: "run-names", CWD: e.root, Created: time.Now()}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	// Both names shorten to style/main. Only the linked README has a diff.
	write(t, filepath.Join(linked, "README.md"), "linked\n")
	fakeSnapshots(t, map[string]model.Snapshot{m.ID: {Agents: []model.Agent{{Changes: []model.Change{
		{Path: "repos/style/main/README.md"}, {Path: "repos/style/worktrees/main/README.md"},
	}}}}})
	var got struct{ Repos []AgentRepo }
	path := "/api/review/agent-repos?" + q("ws", e.ws.ID, "run", m.ID)
	if code := e.do(t, "GET", path, nil, &got); code != 200 || len(got.Repos) != 2 ||
		got.Repos[0].Repo != linked || got.Repos[0].Files != 1 || got.Repos[1].Repo != e.style || got.Repos[1].Files != 0 {
		t.Fatalf("worktree attribution: HTTP %d %+v", code, got.Repos)
	}
	if got.Repos[0].Name != linked || got.Repos[1].Name != e.style {
		t.Errorf("ambiguous checkout labels: %+v", got.Repos)
	}
}

func TestTouchedReposSkipsRedirectedCheckout(t *testing.T) {
	e := newRootEnv(t)
	now := time.Now()
	m := model.Manifest{Version: 1, ID: "run-redirect", CWD: e.root, Created: now.Add(-time.Hour)}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	// Git now reports idle as pack's top. Neither the edit nor pack's
	// HEAD reflog belongs to the independent checkout in idle.
	write(t, filepath.Join(e.pack, "src/app.go"), "package pack\n")
	run(t, e.pack, "commit", "-qam", "pack")
	run(t, e.pack, "config", "core.worktree", e.idle)
	fakeSnapshots(t, map[string]model.Snapshot{m.ID: {Agents: []model.Agent{{
		Started: now.Add(-time.Minute), Status: model.Active,
		Changes: []model.Change{{Path: "repos/pack/main/src/app.go"}},
	}}}})
	got, err := TouchedRepos(t.Context(), e.ws, m.ID)
	if err != nil || len(got) != 0 {
		t.Fatalf("misattributed checkout: repos=%+v err=%v", got, err)
	}
}

func TestAgentReviewEmptyAndUntracked(t *testing.T) {
	e := newRootEnv(t)
	m := model.Manifest{Version: 1, ID: "run-empty", CWD: e.root, Created: time.Now()}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	snaps := map[string]model.Snapshot{m.ID: {}}
	fakeSnapshots(t, snaps)
	repos := "/api/review/agent-repos?" + q("ws", e.ws.ID, "run", m.ID)
	var got struct{ Repos []AgentRepo }
	if code := e.do(t, "GET", repos, nil, &got); code != 200 || got.Repos == nil || len(got.Repos) != 0 {
		t.Fatalf("no activity: %d %+v", code, got)
	}
	files := func(repo, kind string) string {
		return "/api/review/files?" + q("ws", e.ws.ID, "repo", repo, "kind", kind, "run", m.ID)
	}
	if code := e.do(t, "GET", files(e.root, KindAgent), nil, nil); code != http.StatusBadRequest {
		t.Fatalf("workspace container: %d", code)
	}
	fresh := filepath.Join(e.root, "repos/new/main")
	run(t, e.root, "init", "-q", "-b", "main", "--object-format=sha256", fresh)
	var empty filesResponse
	if code := e.do(t, "GET", files(fresh, KindWorktree), nil, &empty); code != 200 || empty.Files == nil || len(empty.Files) != 0 {
		t.Errorf("unborn: %d %#v", code, empty.Files)
	}
	write(t, filepath.Join(fresh, "new.txt"), "one\ntwo")
	var idle filesResponse
	if code := e.do(t, "GET", files(fresh, KindAgent), nil, &idle); code != 200 || idle.Files == nil || len(idle.Files) != 0 {
		t.Errorf("no Agent changes: %d %#v", code, idle.Files)
	}
	// One untracked file and a recorded edit that has since been reverted.
	write(t, filepath.Join(e.pack, "unrelated.txt"), "unrelated\n")
	snaps[m.ID] = model.Snapshot{Agents: []model.Agent{{Changes: []model.Change{
		{Path: "repos/new/main/new.txt"}, {Path: "repos/pack/main/README.md"},
	}}}}
	for _, kind := range []string{KindWorktree, KindAgent} {
		var out filesResponse
		if code := e.do(t, "GET", files(fresh, kind), nil, &out); code != 200 || len(out.Files) != 1 ||
			out.Files[0].Path != "new.txt" || out.Files[0].Status != "?" || out.Totals.Added != 2 {
			t.Errorf("untracked %s: %d %+v totals %+v", kind, code, out.Files, out.Totals)
		}
	}
	if code := e.do(t, "GET", repos, nil, &got); code != 200 || len(got.Repos) != 2 ||
		got.Repos[0].Repo != fresh || got.Repos[0].Files != 1 || got.Repos[1].Repo != e.pack || got.Repos[1].Files != 0 {
		t.Errorf("untracked and reverted: %d %+v", code, got)
	}
	patch := "/api/review/patch?" + q("ws", e.ws.ID, "repo", fresh, "kind", KindAgent, "run", m.ID, "path", "new.txt")
	for _, status := range []string{"?", "A"} {
		if status == "A" {
			run(t, fresh, "add", "new.txt")
		}
		var out patchResponse
		if code := e.do(t, "GET", patch+"&status="+status, nil, &out); code != 200 || !strings.Contains(out.Patch, "+one\n+two\n") {
			t.Errorf("unborn %s: HTTP %d %+v", status, code, out)
		}
	}
	run(t, e.pack, "mv", "README.md", "moved")
	snaps[m.ID] = model.Snapshot{Agents: []model.Agent{{Changes: []model.Change{
		{Path: "repos/pack/main/README.md"}, {Path: "repos/pack/main/moved"},
	}}}}
	if code := e.do(t, "GET", repos, nil, &got); code != 200 || len(got.Repos) != 1 || got.Repos[0].Files != 1 {
		t.Fatalf("rename should count once: HTTP %d %+v", code, got)
	}
	if got := e.preview(t, "moved", "R", "kind", KindAgent, "run", m.ID); !strings.Contains(got.Patch, "rename from README.md") {
		t.Errorf("Agent rename: %q", got.Patch)
	}
	extra := q("ws", e.ws.ID, "repo", e.pack, "kind", KindAgent, "run", m.ID, "path", "unrelated.txt")
	if code := e.do(t, "GET", "/api/review/patch?"+extra, nil, nil); code != http.StatusBadRequest {
		t.Errorf("unrelated Agent file: HTTP %d", code)
	}
}

func TestAgentReviewReadErrors(t *testing.T) {
	for _, file := range []string{"refs/heads/main", "config"} {
		t.Run(file, func(t *testing.T) {
			e := newRootEnv(t)
			m := model.Manifest{Version: 1, ID: "run-broken", CWD: e.root, Created: time.Now()}
			if err := store.Create(m); err != nil {
				t.Fatal(err)
			}
			fakeSnapshots(t, map[string]model.Snapshot{m.ID: {Agents: []model.Agent{{
				Changes: []model.Change{{Path: "repos/pack/main/README.md"}},
			}}}})
			write(t, filepath.Join(e.pack, ".git", file), "broken[\n")
			for _, path := range []string{
				"/api/review/agent-repos?" + q("ws", e.ws.ID, "run", m.ID),
				"/api/review/files?" + q("ws", e.ws.ID, "repo", e.pack, "kind", KindAgent, "run", m.ID),
			} {
				var out struct{ Error string }
				if code := e.do(t, "GET", path, nil, &out); code != http.StatusInternalServerError || out.Error == "" {
					t.Errorf("broken %s: %s returned %d %q, want a Git error", file, path, code, out.Error)
				}
			}
		})
	}
}

func TestAgentCompareKeepsNestedCheckoutsSeparate(t *testing.T) {
	e := newRootEnv(t)
	// Both repositories track src/app.go. The linked checkout shares
	// objects with the parent, but has a separate working tree.
	nested := newRepo(t, filepath.Join(e.pack, "src"))
	linked := filepath.Join(e.pack, "linked")
	run(t, e.pack, "worktree", "add", "-q", "-b", "linked", linked)
	m := model.Manifest{Version: 1, ID: "run-a", Created: time.Now().Add(-time.Hour), CWD: e.pack}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	RecordAgentStart(t.Context(), m.ID, e.pack)
	write(t, filepath.Join(linked, "earlier"), "present before the run\n")
	RecordAgentStart(t.Context(), m.ID, linked)
	want := map[string]string{e.pack: "README.md", nested: "app.go", linked: "README.md"}
	for repo, name := range want {
		write(t, filepath.Join(repo, name), "edited\n")
	}
	snaps := map[string]model.Snapshot{m.ID: {Agents: []model.Agent{{
		Started: m.Created, Status: model.Active,
		Changes: []model.Change{{Path: "README.md"}, {Path: "src/app.go"}, {Path: filepath.Join(linked, "README.md")}},
	}}}}
	fakeSnapshots(t, snaps)
	var got struct{ Repos []AgentRepo }
	if code := e.do(t, "GET", "/api/review/agent-repos?"+q("ws", e.ws.ID, "run", m.ID), nil, &got); code != 200 || len(got.Repos) != len(want) {
		t.Fatalf("agent-repos %d: %+v", code, got.Repos)
	}
	for _, repo := range got.Repos {
		c, err := Resolve(t.Context(), repo.Repo, Spec{Kind: KindAgent, Run: m.ID})
		if err != nil || repo.Files != 1 || len(c.Paths) != 1 || c.Paths[0] != want[repo.Repo] || len(c.Shell) != 0 ||
			(repo.Repo == linked || repo.Repo == e.pack) && c.Inferred != InferredSnapshot {
			t.Errorf("checkout %s: base=%s files=%d paths=%v shell=%v err=%v", repo.Name, c.Inferred, repo.Files, c.Paths, c.Shell, err)
		}
	}
	// A run elsewhere editing only the child must not hide the parent's
	// command change, or make the child's change a parent candidate.
	other := model.Manifest{Version: 1, ID: "run-b", Created: m.Created, CWD: e.idle}
	if err := store.Create(other); err != nil {
		t.Fatal(err)
	}
	snaps[m.ID].Agents[0].Changes = nil
	snaps[other.ID] = model.Snapshot{Agents: []model.Agent{{Started: m.Created, Status: model.Active,
		Changes: []model.Change{{Path: filepath.Join(nested, "app.go")}}}}}
	c, err := Resolve(t.Context(), e.pack, Spec{Kind: KindAgent, Run: m.ID})
	if err != nil || strings.Join(c.Shell, ",") != "README.md" || c.Unlisted != 0 {
		t.Errorf("parent shell=%v unlisted=%d err=%v", c.Shell, c.Unlisted, err)
	}
}

func TestAgentReplacementAndRenameViaLinkedCWD(t *testing.T) {
	e := newRootEnv(t)
	e.pack = e.exp
	alias := filepath.Join(e.base, "alias")
	if err := os.Symlink(filepath.Join(e.pack, "src"), alias); err != nil {
		t.Fatal(err)
	}
	m := model.Manifest{Version: 1, ID: "run-link", Created: time.Now(), CWD: alias}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	run(t, e.pack, "rm", "-q", "--cached", "README.md")
	write(t, filepath.Join(e.pack, "README.md"), "replacement\n")
	run(t, e.pack, "mv", "src/app.go", "moved.go")
	fakeSnapshots(t, map[string]model.Snapshot{m.ID: {Agents: []model.Agent{{Changes: []model.Change{
		{Path: "../README.md"}, {Path: "../src/app.go"}, {Path: "../moved.go"},
	}}}}})
	var got struct{ Repos []AgentRepo }
	if code := e.do(t, "GET", "/api/review/agent-repos?"+q("ws", e.ws.ID, "run", m.ID), nil, &got); code != 200 ||
		len(got.Repos) != 1 || got.Repos[0].Repo != e.pack || got.Repos[0].Files != 3 {
		t.Fatalf("agent-repos %d: %+v", code, got.Repos)
	}
	query := q("ws", e.ws.ID, "repo", e.pack, "kind", KindAgent, "run", m.ID)
	var list filesResponse
	if code := e.do(t, "GET", "/api/review/files?"+query, nil, &list); code != 200 ||
		strings.Join(statusList(list.Files), ",") != "? README.md,D README.md,R moved.go" || len(list.Compare.Shell) != 0 {
		t.Fatalf("files %d: %+v", code, list)
	}
	if code := e.do(t, "GET", "/api/review/patch?"+query+"&path=README.md", nil, nil); code != 400 {
		t.Errorf("ambiguous path: HTTP %d", code)
	}
	want := map[string]string{"D": "-hello\n", "?": "+replacement\n", "R": "rename from src/app.go\n"}
	for _, f := range list.Files {
		got := e.preview(t, f.Path, f.Status, "kind", KindAgent, "run", m.ID)
		if !strings.Contains(got.Patch, want[f.Status]) {
			t.Errorf("%s %s: %q", f.Status, f.Path, got.Patch)
		}
	}
}

// FT174-01 ②: Claude's PreToolUse hook for a file edit snapshots that
// file's repository before the first edit of the run there (one record per
// repository, the start one kept); the Agent review then starts from it
// and leaves the user's earlier change out. Other tools and a second edit
// take no snapshot.
func TestEditHookSnapshotsTheRepositoryFirst(t *testing.T) {
	e := newRootEnv(t)
	now := time.Now()
	store.Create(model.Manifest{Version: 1, ID: "run-a", Created: now.Add(-time.Hour), CWD: e.root})
	fakeSnapshots(t, map[string]model.Snapshot{"run-a": {Agents: []model.Agent{{Status: model.Active, Seen: now}}}})
	RecordAgentStart(context.Background(), "run-a", e.style) // a launch record of another repository stays
	write(t, filepath.Join(e.pack, "README.md"), "the user's own edit\n")
	hook := func(tool, path string) {
		t.Helper()
		b, _ := json.Marshal(map[string]any{"hook_event_name": "PreToolUse", "tool_name": tool, "tool_input": map[string]any{"file_path": path}})
		RecordEditBase(context.Background(), "run-a", b)
	}
	hook("Read", filepath.Join(e.idle, "src/app.go"))
	hook("Write", filepath.Join(e.pack, "gen/new/x.go")) // a file in a directory that does not exist yet
	write(t, filepath.Join(e.pack, "gen/new/x.go"), "package x\n")
	write(t, filepath.Join(e.pack, "src/app.go"), "package app // agent\n")
	hook("Edit", filepath.Join(e.pack, "src/app.go"))
	var bases agentBases
	if err := store.Read("run-a", agentBaseFile, &bases); err != nil {
		t.Fatal(err)
	}
	all := bases.list()
	if len(all) != 2 || all[0].Repo != e.style || all[1].Repo != e.pack || all[1].Why != BaseEdit {
		t.Fatalf("records %+v", all)
	}
	fakeSnapshots(t, map[string]model.Snapshot{"run-a": {Agents: []model.Agent{{Status: model.Active, Seen: now,
		Changes: []model.Change{{Path: filepath.Join(e.pack, "gen/new/x.go")}, {Path: filepath.Join(e.pack, "src/app.go")}}}}}})
	c, err := Resolve(context.Background(), e.pack, Spec{Kind: KindAgent, Run: "run-a"})
	if err != nil || c.Inferred != InferredEdit {
		t.Fatalf("resolve %v %+v", err, c)
	}
	files, _, err := Files(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	if got := statusList(files); len(got) != 2 || got[0] != "? gen/new/x.go" && got[0] != "A gen/new/x.go" || got[1] != "M src/app.go" {
		t.Fatalf("files %v: the user's README edit is before the snapshot", got)
	}
	if _, err := os.Stat(filepath.Join(e.idle, ".git")); err != nil {
		t.Fatal(err)
	}
}

// FT174-02: what an Agent at a workspace root left at the root itself: the
// files of its cwd's first level created in its busy time and in no other
// Agent's (birth time; the modification time where the filesystem has
// none), with their sizes. Deleting takes one listed file at a time and is
// refused for anything else.
func TestLooseFilesOfAWorkspaceRootAgent(t *testing.T) {
	e := newRootEnv(t)
	now := time.Now()
	turn := now.Add(-10 * time.Minute)
	store.Create(model.Manifest{Version: 1, ID: "run-a", Created: now.Add(-time.Hour), CWD: e.root})
	store.Create(model.Manifest{Version: 1, ID: "run-b", Created: now.Add(-time.Hour), CWD: e.pack})
	fakeSnapshots(t, map[string]model.Snapshot{
		"run-a": {Agents: []model.Agent{{Status: model.Active, UserTurns: []model.Entry{{Time: turn}}, Seen: now}}},
		// run-b, in a repository below the root, worked from -8 to -7 min.
		"run-b": {Agents: []model.Agent{{Status: model.Done, UserTurns: []model.Entry{{Time: now.Add(-8 * time.Minute)}}, Seen: now.Add(-7 * time.Minute)}}},
	})
	births := map[string]time.Time{}
	file := func(name, body string, born time.Time) {
		write(t, filepath.Join(e.root, name), body)
		births[filepath.Join(e.root, name)] = born
	}
	file("main.gcno", "0123456789", now.Add(-5*time.Minute))           // its build
	file("Base.LogID", "", now.Add(-4*time.Minute))                    // a mistyped redirect
	file("AGENTS.md", "# ws\n", now.Add(-2*time.Hour))                 // older than the run, edited since
	file("other.txt", "b's\n", now.Add(-7*time.Minute-30*time.Second)) // in run-b's turn
	write(t, filepath.Join(e.root, "sub/deep.txt"), "x")               // not the first level
	births[filepath.Join(e.root, "sub")] = now.Add(-3 * time.Minute)
	os.Symlink(filepath.Join(e.root, "main.gcno"), filepath.Join(e.root, "link"))
	births[filepath.Join(e.root, "link")] = now.Add(-3 * time.Minute)
	defer func(f func(string) (time.Time, bool)) { birthOf = f }(birthOf)
	birthOf = func(p string) (time.Time, bool) { at, ok := births[p]; return at, ok }

	var got LooseFiles
	if code := e.do(t, "GET", "/api/review/agent-loose?"+q("ws", e.ws.ID, "run", "run-a"), nil, &got); code != 200 {
		t.Fatalf("agent-loose %d", code)
	}
	names := []string{}
	for _, f := range got.Files {
		names = append(names, fmt.Sprintf("%s:%d", f.Name, f.Size))
	}
	if got.Dir != e.root || strings.Join(names, ",") != "Base.LogID:0,main.gcno:10" {
		t.Fatalf("loose files %q in %s", names, got.Dir)
	}
	del := func(name string) int {
		t.Helper()
		return e.do(t, "POST", "/api/review/agent-loose/delete", map[string]any{"ws": e.ws.ID, "run": "run-a", "name": name}, nil)
	}
	if code := del("main.gcno"); code != 200 {
		t.Fatalf("delete listed: %d", code)
	}
	if _, err := os.Stat(filepath.Join(e.root, "main.gcno")); !os.IsNotExist(err) {
		t.Fatal("the listed file is still there")
	}
	for _, name := range []string{"other.txt", "AGENTS.md", "link", "sub"} {
		if code := del(name); code != http.StatusConflict {
			t.Fatalf("delete %s (not listed): %d", name, code)
		}
	}
	for _, name := range []string{"../x", "sub/deep.txt", ""} {
		if code := del(name); code != http.StatusBadRequest {
			t.Fatalf("delete %q: %d", name, code)
		}
	}
	if _, err := os.Stat(filepath.Join(e.root, "other.txt")); err != nil {
		t.Fatal("a refused delete removed the file")
	}
	// An Agent whose cwd is a repository: nothing (its files are the review's).
	store.Create(model.Manifest{Version: 1, ID: "run-c", Created: now.Add(-time.Hour), CWD: e.pack})
	fakeSnapshots(t, map[string]model.Snapshot{"run-c": {Agents: []model.Agent{{Status: model.Active, UserTurns: []model.Entry{{Time: turn}}, Seen: now}}}})
	if code := e.do(t, "GET", "/api/review/agent-loose?"+q("ws", e.ws.ID, "run", "run-c"), nil, &got); code != 200 || len(got.Files) != 0 {
		t.Fatalf("repository cwd: %d %+v", code, got)
	}
}

func TestCanceledLooseDeleteKeepsFileForRetry(t *testing.T) {
	base := isolate(t)
	dir := filepath.Join(base, "plain")
	path := filepath.Join(dir, "scratch.tmp")
	write(t, path, "scratch\n")
	s := &Service{WS: workspace.OpenAt(filepath.Join(base, "config", "workspaces.json"))}
	_, ws, err := s.WS.CreateProject("project", dir)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	const id = "run-loose"
	if err := store.Create(model.Manifest{Version: 1, ID: id, Created: now.Add(-time.Hour), CWD: dir}); err != nil {
		t.Fatal(err)
	}
	fakeSnapshots(t, map[string]model.Snapshot{id: {Agents: []model.Agent{{
		Status: model.Active, UserTurns: []model.Entry{{Time: now.Add(-10 * time.Minute)}}, Seen: now,
	}}}})
	t.Setenv("PATH", t.TempDir())
	orig := birthOf
	t.Cleanup(func() { birthOf = orig })
	body := jsonOf(t, map[string]string{"ws": ws.ID, "run": id, "name": "scratch.tmp"})
	remove := func(ctx context.Context) int {
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/review/agent-loose/delete", strings.NewReader(body))
		resp := httptest.NewRecorder()
		s.httpLooseDelete(resp, req)
		return resp.Code
	}
	for _, when := range []string{"before lookup", "during listing"} {
		ctx, cancel := context.WithCancel(t.Context())
		if when == "before lookup" {
			cancel()
		}
		birthOf = func(string) (time.Time, bool) {
			cancel()
			return now.Add(-time.Minute), true
		}
		code := remove(ctx)
		cancel()
		if _, err := os.Stat(path); err != nil || code == http.StatusOK {
			t.Fatalf("cancel %s: status = %d, file = %v", when, code, err)
		}
	}
	code := remove(t.Context())
	if _, err := os.Stat(path); !os.IsNotExist(err) || code != http.StatusOK {
		t.Fatalf("retry: status = %d, file = %v", code, err)
	}
}

func TestLooseFilesWithoutGit(t *testing.T) {
	e := newRootEnv(t)
	plain := filepath.Join(e.root, "plain")
	write(t, filepath.Join(plain, "scratch.tmp"), "scratch\n")
	// A stray empty .git above the ordinary folder is not a checkout.
	if err := os.Mkdir(filepath.Join(e.root, ".git"), 0700); err != nil {
		t.Fatal(err)
	}

	t.Setenv("PATH", t.TempDir())
	now := time.Now()
	savedBirthOf := birthOf
	t.Cleanup(func() { birthOf = savedBirthOf })
	birthOf = func(string) (time.Time, bool) { return now.Add(-time.Minute), true }
	for _, tc := range []struct {
		name, dir, file string
		protected       bool
	}{
		{"repo", e.pack, "README.md", true},
		{"linked-subdir", filepath.Join(e.exp, "src"), "app.go", true},
		{"unreadable", filepath.Join(e.idle, "src"), "app.go", true},
		{"plain", plain, "scratch.tmp", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "unreadable" {
				dotGit := filepath.Join(e.idle, ".git")
				if err := os.Chmod(dotGit, 0); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { os.Chmod(dotGit, 0700) })
			}
			id := "run-" + tc.name
			if err := store.Create(model.Manifest{Version: 1, ID: id, Created: now.Add(-time.Hour), CWD: tc.dir}); err != nil {
				t.Fatal(err)
			}
			fakeSnapshots(t, map[string]model.Snapshot{id: {Agents: []model.Agent{{
				Status: model.Active, UserTurns: []model.Entry{{Time: now.Add(-10 * time.Minute)}}, Seen: now,
			}}}})

			var got LooseFiles
			if code := e.do(t, "GET", "/api/review/agent-loose?"+q("ws", e.ws.ID, "run", id), nil, &got); code != http.StatusOK {
				t.Fatalf("list status = %d, want 200", code)
			}
			body := map[string]string{"ws": e.ws.ID, "run": id, "name": tc.file}
			deleted := e.do(t, "POST", "/api/review/agent-loose/delete", body, nil)
			_, statErr := os.Stat(filepath.Join(tc.dir, tc.file))
			if tc.protected {
				if got.Dir != "" || got.Files == nil || len(got.Files) != 0 {
					t.Errorf("repository files listed: %+v", got)
				}
				if deleted != http.StatusConflict || statErr != nil {
					t.Errorf("repository deletion: status = %d, stat = %v, want 409 and file retained", deleted, statErr)
				}
				return
			}
			if got.Dir != tc.dir || len(got.Files) != 1 || got.Files[0].Name != tc.file {
				t.Errorf("plain directory list = %+v, want %s in %s", got, tc.file, tc.dir)
			}
			if deleted != http.StatusOK || !os.IsNotExist(statErr) {
				t.Errorf("plain directory deletion: status = %d, stat = %v, want 200 and file removed", deleted, statErr)
			}
		})
	}
}

// Merge of FT10-03 with FT174-01: the same-file hints take when a run began
// working from its start snapshot; a snapshot taken before an edit is later
// than that and not counted, so loomd falls back to the launch time.
func TestAgentStartedAtSkipsEditSnapshots(t *testing.T) {
	e := newRootEnv(t)
	now := time.Now()
	store.Create(model.Manifest{Version: 1, ID: "run-a", Created: now.Add(-time.Hour), CWD: e.root})
	b, _ := json.Marshal(map[string]any{"hook_event_name": "PreToolUse", "tool_name": "Write", "tool_input": map[string]any{"file_path": filepath.Join(e.pack, "x.go")}})
	RecordEditBase(context.Background(), "run-a", b)
	if at, ok := AgentStartedAt("run-a"); ok {
		t.Fatalf("an edit snapshot counted as the start: %v", at)
	}
	RecordAgentStart(context.Background(), "run-a", e.style)
	if at, ok := AgentStartedAt("run-a"); !ok || at.Before(now.Add(-time.Minute)) {
		t.Fatalf("start snapshot: %v %v", at, ok)
	}
}

func TestAgentPathsAndReposThroughSymlinkedPaths(t *testing.T) {
	e := newRootEnv(t)
	now := time.Now()
	turn := now.Add(-10 * time.Minute)

	// Symlink aliases pointing to the workspace root and pack repo (e.g. /tmp -> /private/tmp).
	linkRoot := filepath.Join(e.base, "link-ws")
	if err := os.Symlink(e.root, linkRoot); err != nil {
		t.Fatal(err)
	}
	linkPack := filepath.Join(linkRoot, "repos/pack/main")

	// Create an escaping directory symlink and a leaf file symlink inside pack.
	outside := filepath.Join(e.base, "outside-secret")
	write(t, filepath.Join(outside, "secret.txt"), "secret\n")
	if err := os.Symlink(outside, filepath.Join(e.pack, "escape_dir")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(e.pack, "leaf_link.go")); err != nil {
		t.Fatal(err)
	}

	write(t, filepath.Join(e.pack, "abs_via_link.go"), "package pack\n")
	write(t, filepath.Join(e.pack, "rel_via_link.go"), "package pack\n")

	// Unit test agentPaths directly for symlinked absolute, relative, deleted subdir, leaf symlink, and escaping dir symlink.
	snap := model.Snapshot{Agents: []model.Agent{{
		Status:    model.Active,
		UserTurns: []model.Entry{{Time: turn}},
		Seen:      now,
		Changes: []model.Change{
			{Path: filepath.Join(linkPack, "abs_via_link.go"), At: turn.Add(10 * time.Second)},
			{Path: "repos/pack/main/rel_via_link.go", At: turn.Add(20 * time.Second)},
			{Path: filepath.Join(linkPack, "deleted_dir/gone.go"), At: turn.Add(30 * time.Second)},
			{Path: filepath.Join(linkPack, "leaf_link.go"), At: turn.Add(40 * time.Second)},
			{Path: filepath.Join(linkPack, "escape_dir/secret.txt"), At: turn.Add(50 * time.Second)},
		},
	}}}
	gotPaths, _ := agentPaths(e.pack, linkRoot, snap)
	wantPaths := "abs_via_link.go,deleted_dir/gone.go,leaf_link.go,rel_via_link.go"
	if strings.Join(gotPaths, ",") != wantPaths {
		t.Fatalf("agentPaths = %v, want [%s]", gotPaths, wantPaths)
	}

	// Remove the test symlinks before the end-to-end check so commandChanges does
	// not attribute those untracked files to run-sym's busy span.
	_ = os.Remove(filepath.Join(e.pack, "escape_dir"))
	_ = os.Remove(filepath.Join(e.pack, "leaf_link.go"))

	// End-to-end: httpAgentRepos and Resolve(KindAgent) must not drop symlinked edit-tool files.
	store.Create(model.Manifest{Version: 1, ID: "run-sym", Created: now.Add(-time.Hour), CWD: linkRoot})
	fakeSnapshots(t, map[string]model.Snapshot{"run-sym": {Agents: []model.Agent{{
		Status:    model.Active,
		UserTurns: []model.Entry{{Time: turn}},
		Seen:      now,
		Changes: []model.Change{
			{Path: filepath.Join(linkPack, "abs_via_link.go"), At: turn.Add(10 * time.Second)},
			{Path: "repos/pack/main/rel_via_link.go", At: turn.Add(20 * time.Second)},
		},
	}}}})

	var got struct {
		Repos []AgentRepo `json:"repos"`
	}
	if code := e.do(t, "GET", "/api/review/agent-repos?"+q("ws", e.ws.ID, "run", "run-sym"), nil, &got); code != 200 {
		t.Fatalf("agent-repos %d", code)
	}
	if len(got.Repos) != 1 || got.Repos[0].Repo != e.pack || got.Repos[0].Files != 2 {
		t.Fatalf("agent-repos through symlink = %+v, want 1 repo with 2 files", got.Repos)
	}
	c, err := Resolve(context.Background(), e.pack, Spec{Kind: KindAgent, Run: "run-sym"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(c.Paths, ",") != "abs_via_link.go,rel_via_link.go" || len(c.Shell) != 0 {
		t.Fatalf("Resolve(KindAgent) paths=%v shell=%v", c.Paths, c.Shell)
	}
}

func TestLooseFilesProtectsSymlinkedOtherAgentAndUnreadableRun(t *testing.T) {
	e := newRootEnv(t)
	now := time.Now()
	turn := now.Add(-10 * time.Minute)

	linkRoot := filepath.Join(e.base, "link-ws-loose")
	if err := os.Symlink(e.root, linkRoot); err != nil {
		t.Fatal(err)
	}
	linkPack := filepath.Join(linkRoot, "repos/pack/main")

	store.Create(model.Manifest{Version: 1, ID: "run-a", Created: now.Add(-time.Hour), CWD: e.root})
	// run-b works in the same workspace via a symlinked CWD.
	store.Create(model.Manifest{Version: 1, ID: "run-b", Created: now.Add(-time.Hour), CWD: linkPack})
	// run-c works elsewhere, but edited a file in e.root via the symlinked path.
	store.Create(model.Manifest{Version: 1, ID: "run-c", Created: now.Add(-time.Hour), CWD: "/tmp/unrelated-dir"})

	fakeSnapshots(t, map[string]model.Snapshot{
		"run-a": {Agents: []model.Agent{{Status: model.Active, UserTurns: []model.Entry{{Time: turn}}, Seen: now}}},
		"run-b": {Agents: []model.Agent{{
			Status:    model.Done,
			UserTurns: []model.Entry{{Time: now.Add(-8 * time.Minute)}},
			Seen:      now.Add(-7 * time.Minute),
			Changes:   []model.Change{{Path: filepath.Join(linkRoot, "b_edited.txt"), At: now.Add(-5 * time.Minute)}},
		}}},
		"run-c": {Agents: []model.Agent{{
			Status:  model.Done,
			Seen:    now.Add(-9 * time.Minute),
			Changes: []model.Change{{Path: filepath.Join(linkRoot, "c_edited.txt"), At: now.Add(-6 * time.Minute)}},
		}}},
	})

	births := map[string]time.Time{}
	file := func(name, body string, born time.Time) {
		write(t, filepath.Join(e.root, name), body)
		births[filepath.Join(e.root, name)] = born
	}
	file("mine.tmp", "a\n", now.Add(-4*time.Minute))
	file("b_busy.txt", "b\n", now.Add(-7*time.Minute-30*time.Second))
	file("b_edited.txt", "b-edit\n", now.Add(-4*time.Minute))
	file("c_edited.txt", "c-edit\n", now.Add(-4*time.Minute))
	defer func(f func(string) (time.Time, bool)) { birthOf = f }(birthOf)
	birthOf = func(p string) (time.Time, bool) { at, ok := births[p]; return at, ok }

	var got LooseFiles
	if code := e.do(t, "GET", "/api/review/agent-loose?"+q("ws", e.ws.ID, "run", "run-a"), nil, &got); code != 200 {
		t.Fatalf("agent-loose %d", code)
	}
	if len(got.Files) != 1 || got.Files[0].Name != "mine.tmp" {
		t.Fatalf("loose files = %+v, want only [mine.tmp]", got.Files)
	}
	for _, protected := range []string{"b_busy.txt", "b_edited.txt", "c_edited.txt"} {
		if code := e.do(t, "POST", "/api/review/agent-loose/delete", map[string]any{"ws": e.ws.ID, "run": "run-a", "name": protected}, nil); code != http.StatusConflict {
			t.Fatalf("delete protected %s = %d, want 409", protected, code)
		}
		if _, err := os.Stat(filepath.Join(e.root, protected)); err != nil {
			t.Fatalf("protected file %s was deleted", protected)
		}
	}

	// An unreadable manifest whose wrapper was running during mine.tmp's birth
	// must also block listing and deletion.
	store.Create(model.Manifest{Version: 1, ID: "run-broken"})
	dir, _ := store.Dir("run-broken")
	write(t, filepath.Join(dir, "manifest.json"), `{"version":1,"id":"broken`)
	write(t, filepath.Join(dir, "runtime.json"), jsonOf(t, model.Runtime{PID: 1, Started: now.Add(-15 * time.Minute)}))

	got = LooseFiles{}
	if code := e.do(t, "GET", "/api/review/agent-loose?"+q("ws", e.ws.ID, "run", "run-a"), nil, &got); code != 200 {
		t.Fatalf("agent-loose with broken run: %d", code)
	}
	if len(got.Files) != 0 {
		t.Fatalf("expected 0 loose files while unreadable wrapper is running, got %+v", got.Files)
	}
	if code := e.do(t, "POST", "/api/review/agent-loose/delete", map[string]any{"ws": e.ws.ID, "run": "run-a", "name": "mine.tmp"}, nil); code != http.StatusConflict {
		t.Fatalf("delete during unreadable run = %d, want 409", code)
	}
}
