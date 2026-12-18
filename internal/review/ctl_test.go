package review

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
	"loom/internal/control"
	"loom/internal/workspace"
	"loom/internal/workspace/workspacetest"
)

func newControlOpenService(t *testing.T) (*Service, workspace.Workspace, string) {
	t.Helper()
	base := isolate(t)
	repo := newRepo(t, filepath.Join(base, "home/r"))
	s := &Service{WS: workspace.OpenAt(filepath.Join(base, "workspaces.json"))}
	_, ws, err := s.WS.CreateProject("project", repo)
	if err != nil {
		t.Fatal(err)
	}
	return s, ws, repo
}

func TestControlOpenRelativeRepo(t *testing.T) {
	s, ws, repo := newControlOpenService(t)
	for _, bad := range []OpenParams{{Repo: "r"}, {CWD: repo, Repo: ".."}} {
		if _, err := s.ctlOpen(t.Context(), control.Request{}, bad); control.ExitCode(err) != control.CodeUsage {
			t.Fatalf("invalid repo %+v: %v", bad, err)
		}
	}
	p := OpenParams{CWD: filepath.Dir(repo), Repo: "r", Title: "review"}
	other, stop := s.hub.subscribe("other")
	defer stop()
	if _, err := s.ctlOpen(t.Context(), control.Request{}, p); control.ExitCode(err) != control.CodeDisconnected {
		t.Fatalf("no listener in the target workspace: %v", err)
	}

	events, cancel := s.hub.subscribe(ws.ID)
	res, err := s.ctlOpen(t.Context(), control.Request{}, p)
	if err != nil {
		t.Fatal(err)
	}
	if res.WS != ws.ID || res.Repo != repo || len(events) != 1 || len(other) != 0 {
		t.Fatalf("open result %+v, events in target=%d, other=%d", res, len(events), len(other))
	}
	ev := <-events
	if ev.Type != "open" || ev.WS != ws.ID || ev.Repo != repo || ev.Title != p.Title || ev.Spec == nil || ev.Spec.Kind != KindWorktree {
		t.Fatalf("open event %+v", ev)
	}
	cancel()
	if _, err := s.ctlOpen(t.Context(), control.Request{}, p); control.ExitCode(err) != control.CodeDisconnected || len(events) != 0 {
		t.Fatalf("after unsubscribe: err=%v, events=%d", err, len(events))
	}
}

func TestControlOpenCallbackWithSSEListener(t *testing.T) {
	s, ws, repo := newControlOpenService(t)
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"success", nil},
		{"failed", errors.New("open failed")},
		{"disconnected", control.Disconnected("审阅视图")},
		{"timeout after dispatch", context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			events, cancel := s.hub.subscribe(ws.ID)
			defer cancel()
			calls := 0
			s.Open = func(_ context.Context, _ control.Request, ev Event) error {
				calls++
				if ev.Type != "open" || ev.WS != ws.ID || ev.Repo != repo {
					t.Errorf("open event %+v", ev)
				}
				return tc.err
			}
			res, err := s.ctlOpen(t.Context(), control.Request{}, OpenParams{CWD: repo})
			if control.ExitCode(tc.err) == control.CodeDisconnected {
				if err != nil || res.WS != ws.ID || res.Repo != repo || len(events) != 1 {
					t.Fatalf("independent listener: %+v, err=%v, events=%d", res, err, len(events))
				}
				ev := <-events
				if ev.Type != "open" || ev.WS != ws.ID || ev.Repo != repo || calls != 1 {
					t.Fatalf("fallback: %+v, calls=%d", ev, calls)
				}
				return
			}
			if !errors.Is(err, tc.err) {
				t.Errorf("open error = %v, want %v", err, tc.err)
			}
			if tc.err == nil && (res.WS != ws.ID || res.Repo != repo) {
				t.Errorf("open result %+v", res)
			}
			if tc.err != nil && res != (OpenResult{}) {
				t.Errorf("result on error: %+v", res)
			}
			if calls != 1 || len(events) != 0 {
				t.Fatalf("callback calls=%d, SSE events=%d, want 1 and 0", calls, len(events))
			}
		})
	}
}

func TestControlListAndCommentRelativeRepo(t *testing.T) {
	base := isolate(t)
	wsRoot := filepath.Join(base, "home/ws")
	repo := newRepo(t, filepath.Join(wsRoot, "repos/app/main"))

	notes, err := OpenNotes()
	if err != nil {
		t.Fatal(err)
	}
	s := &Service{WS: workspace.OpenAt(filepath.Join(base, "workspaces.json")), Notes: notes}
	rootFolder, err := workspace.MakeRoot(wsRoot)
	if err != nil {
		t.Fatal(err)
	}
	ws, err := workspacetest.Create(s.WS, "ws", []workspace.Root{rootFolder})
	if err != nil {
		t.Fatal(err)
	}
	startControl(t, s)

	store.Create(model.Manifest{Version: 1, ID: "run-rel", Created: time.Now(), CWD: wsRoot, WorkspaceID: ws.ID})
	t.Setenv("LOOM_RUN_ID", "run-rel")
	ctx := context.Background()

	// Missing or relative CWD must be rejected when --repo is relative.
	for _, bad := range []ListParams{
		{Repo: "repos/app/main"},
		{CWD: "rel/ws", Repo: "repos/app/main"},
		{CWD: wsRoot, Repo: ".."},
	} {
		if err := control.Call(ctx, MethodList, bad, nil); control.ExitCode(err) != control.CodeUsage {
			t.Fatalf("MethodList(%+v) = %v (code %d), want CodeUsage", bad, err, control.ExitCode(err))
		}
	}
	for _, bad := range []CommentParams{
		{Repo: "repos/app/main", Path: "README.md", StartLine: 1, Body: "x"},
		{CWD: "rel/ws", Repo: "repos/app/main", Path: "README.md", StartLine: 1, Body: "x"},
		{CWD: wsRoot, Repo: "..", Path: "README.md", StartLine: 1, Body: "x"},
		{CWD: wsRoot, Repo: "repos/app/main", Path: "../outside", StartLine: 1, Body: "x"},
	} {
		if err := control.Call(ctx, MethodComment, bad, nil); control.ExitCode(err) != control.CodeUsage {
			t.Fatalf("MethodComment(%+v) = %v (code %d), want CodeUsage", bad, err, control.ExitCode(err))
		}
	}

	// Comment with relative --repo and repo-relative --path from non-repo workspace root.
	var c1 Note
	if err := control.Call(ctx, MethodComment, CommentParams{
		CWD: wsRoot, Repo: "repos/app/main", Path: "README.md", StartLine: 1, Body: "repo-relative note",
	}, &c1); err != nil {
		t.Fatalf("MethodComment relative --repo (repo-relative path): %v", err)
	}
	if c1.Repo != repo || c1.Path != "README.md" || c1.Anchor.Selected != "hello" {
		t.Fatalf("c1 = %+v", c1)
	}

	// Comment with relative --repo and CWD-relative --path from non-repo workspace root.
	var c2 Note
	if err := control.Call(ctx, MethodComment, CommentParams{
		CWD: wsRoot, Repo: "repos/app/main", Path: "repos/app/main/src/app.go", StartLine: 3, Body: "cwd-relative note",
	}, &c2); err != nil {
		t.Fatalf("MethodComment relative --repo (cwd-relative path): %v", err)
	}
	if c2.Repo != repo || c2.Path != "src/app.go" || c2.Anchor.Selected != "func A() {}" {
		t.Fatalf("c2 = %+v", c2)
	}

	// List with relative --repo from workspace root and "." from inside the repo.
	for _, p := range []ListParams{
		{CWD: wsRoot, Repo: "repos/app/main"},
		{CWD: repo, Repo: "."},
	} {
		var list []Note
		if err := control.Call(ctx, MethodList, p, &list); err != nil {
			t.Fatalf("MethodList(%+v) failed: %v", p, err)
		}
		if len(list) != 2 {
			t.Fatalf("MethodList(%+v) returned %d notes, want 2: %+v", p, len(list), list)
		}
	}
}

func TestControlCommentMRFromNonRepoRootAndRelativeRepo(t *testing.T) {
	base := isolate(t)

	// Workspace B is created first so unbound discovery must match by CWD, not list[0].
	wsBRoot := filepath.Join(base, "home/ws-b")
	repoB := newRepo(t, filepath.Join(wsBRoot, "repos/other/main"))
	run(t, repoB, "remote", "add", "origin", "git@git.example.com:other/repo.git")

	// Workspace A has both a non-git folder root and a git repo root matching MR g/r!9.
	wsARoot := filepath.Join(base, "home/ws-a")
	repoA := newRepo(t, filepath.Join(wsARoot, "repos/app/main"))
	run(t, repoA, "remote", "add", "origin", "git@git.example.com:g/r.git")
	headA := run(t, repoA, "rev-parse", "HEAD")
	run(t, repoA, "update-ref", "refs/remotes/origin/main", headA)

	outsideDir := filepath.Join(base, "home/outside")
	if err := os.MkdirAll(outsideDir, 0755); err != nil {
		t.Fatal(err)
	}

	notes, err := OpenNotes()
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeMR{on: true, head: headA}
	s := &Service{WS: workspace.OpenAt(filepath.Join(base, "workspaces.json")), Notes: notes, MR: f}

	rootBFolder, err := workspace.MakeRoot(wsBRoot)
	if err != nil {
		t.Fatal(err)
	}
	rootBRepo, err := workspace.MakeRoot(repoB)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := workspacetest.Create(s.WS, "wsB", []workspace.Root{rootBFolder, rootBRepo}); err != nil {
		t.Fatal(err)
	}

	rootAFolder, err := workspace.MakeRoot(wsARoot)
	if err != nil {
		t.Fatal(err)
	}
	rootARepo, err := workspace.MakeRoot(repoA)
	if err != nil {
		t.Fatal(err)
	}
	wsA, err := workspacetest.Create(s.WS, "wsA", []workspace.Root{rootAFolder, rootARepo})
	if err != nil {
		t.Fatal(err)
	}

	startControl(t, s)
	ctx := context.Background()

	// 1. Bound Agent in non-git root wsARoot: --mr without --repo discovers repoA across wsA roots.
	store.Create(model.Manifest{Version: 1, ID: "run-bound-mr", Created: time.Now(), CWD: wsARoot, WorkspaceID: wsA.ID})
	t.Setenv("LOOM_RUN_ID", "run-bound-mr")

	var cAuto Note
	if err := control.Call(ctx, MethodComment, CommentParams{
		CWD: wsARoot, MR: "g/r!9", Path: "src/app.go", StartLine: 3, Body: "auto-discovered mr note",
	}, &cAuto); err != nil {
		t.Fatalf("bound MethodComment --mr without --repo from non-git root: %v", err)
	}
	if cAuto.Repo != repoA || cAuto.Path != "src/app.go" || cAuto.MR == nil || cAuto.MR.URL != "mr:g/r!9" || cAuto.MR.Head != headA {
		t.Fatalf("cAuto = %+v", cAuto)
	}

	// 2. Bound Agent in wsARoot with relative --repo and --mr.
	var cRel Note
	if err := control.Call(ctx, MethodComment, CommentParams{
		CWD: wsARoot, Repo: "repos/app/main", MR: "g/r!9", Path: "README.md", StartLine: 1, Body: "relative repo mr note",
	}, &cRel); err != nil {
		t.Fatalf("bound MethodComment --mr with relative --repo: %v", err)
	}
	if cRel.Repo != repoA || cRel.Path != "README.md" || cRel.MR == nil || cRel.MR.URL != "mr:g/r!9" {
		t.Fatalf("cRel = %+v", cRel)
	}

	// 3. Bound Agent passing a foreign workspace's repo via --repo must be refused.
	if err := control.Call(ctx, MethodComment, CommentParams{
		CWD: wsARoot, Repo: repoB, MR: "g/r!9", Path: "README.md", StartLine: 1, Body: "foreign",
	}, nil); control.ExitCode(err) != control.CodeUsage {
		t.Fatalf("bound foreign --repo = %v (code %d), want CodeUsage", err, control.ExitCode(err))
	}

	// 4. Unbound Agent (WorkspaceID == "") in non-git root wsARoot: discovers wsA via ws.Resolve(CWD) and repoA via wsRepos.
	store.Create(model.Manifest{Version: 1, ID: "run-unbound-mr", Created: time.Now(), CWD: wsARoot})
	t.Setenv("LOOM_RUN_ID", "run-unbound-mr")

	var cUnbound Note
	if err := control.Call(ctx, MethodComment, CommentParams{
		CWD: wsARoot, MR: "g/r!9", Path: "src/app.go", StartLine: 3, Body: "unbound auto-discovered mr note",
	}, &cUnbound); err != nil {
		t.Fatalf("unbound MethodComment --mr without --repo from non-git root: %v", err)
	}
	if cUnbound.Repo != repoA || cUnbound.Path != "src/app.go" || cUnbound.MR == nil || cUnbound.MR.URL != "mr:g/r!9" {
		t.Fatalf("cUnbound = %+v", cUnbound)
	}

	// Unbound Agent with relative --repo and --mr succeeds.
	var cUnboundRel Note
	if err := control.Call(ctx, MethodComment, CommentParams{
		CWD: wsARoot, Repo: "repos/app/main", MR: "g/r!9", Path: "README.md", StartLine: 1, Body: "unbound relative repo mr note",
	}, &cUnboundRel); err != nil {
		t.Fatalf("unbound MethodComment --mr with relative --repo: %v", err)
	}
	if cUnboundRel.Repo != repoA || cUnboundRel.Path != "README.md" {
		t.Fatalf("cUnboundRel = %+v", cUnboundRel)
	}

	// Unbound Agent with CWD outside all workspaces and empty --repo is rejected.
	if err := control.Call(ctx, MethodComment, CommentParams{
		CWD: outsideDir, MR: "g/r!9", Path: "README.md", StartLine: 1, Body: "outside",
	}, nil); control.ExitCode(err) != control.CodeUsage {
		t.Fatalf("unbound outside CWD = %v (code %d), want CodeUsage", err, control.ExitCode(err))
	}

	// 5. Missing manifest must fail closed rather than falling through to workspace scan.
	t.Setenv("LOOM_RUN_ID", "run-does-not-exist")
	if err := control.Call(ctx, MethodComment, CommentParams{
		CWD: wsARoot, MR: "g/r!9", Path: "README.md", StartLine: 1, Body: "missing manifest",
	}, nil); control.ExitCode(err) != control.CodeFailed {
		t.Fatalf("missing manifest = %v (code %d), want CodeFailed", err, control.ExitCode(err))
	}
}
