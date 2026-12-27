package server

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"loom/internal/control"
	"loom/internal/ptyd"
	"loom/internal/statefile"
	"loom/internal/worktrees"
)

// protectionExtra is a feature whose only job is to answer WorktreeProtection
// (the real ones are the VS Code bridge, review notes and ext links).
type protectionExtra struct {
	reasons map[string]worktrees.Protection
}

func (protectionExtra) Register(*http.ServeMux) {}

func (p protectionExtra) WorktreeProtection(_ context.Context, paths []string) map[string]worktrees.Protection {
	out := make(map[string]worktrees.Protection, len(paths))
	for _, path := range paths {
		out[path] = p.reasons[path]
	}
	return out
}

// TestWorktreeAPIRemoveConfirmsNonGitKeepReasons pins the page's force flow:
// force is only accepted with the fingerprint of the entry whose keepReasons
// the dialog listed, which is the API's explicit acceptance of losing them
// (M4). An unreadable snapshot is refused either way.
func TestWorktreeAPIRemoveConfirmsNonGitKeepReasons(t *testing.T) {
	if isolate(t) {
		return
	}
	fake := protectionExtra{reasons: map[string]worktrees.Protection{}}
	e := newEnv(t, fake)
	a, _ := e.repos()
	var ws wsView
	e.createProject("wt-keep", []string{a}, &ws)
	wt := filepath.Join(e.home, "wts", "keep")
	git(t, a, "worktree", "add", "-q", "-b", "keep", wt)
	fake.reasons[wt] = worktrees.Protection{Reasons: []worktrees.KeepReason{{Kind: "review", Label: "1 条未发送的审阅评论", Stamp: "c1"}}}

	var list worktrees.ListResult
	e.api(http.MethodGet, "/api/worktrees?project="+ws.ProjectID, nil, &list)
	var entry worktrees.Entry
	for _, x := range list.Worktrees {
		if x.Path == wt {
			entry = x
		}
	}
	if entry.Safe || len(entry.KeepReasons) != 1 {
		t.Fatalf("entry: %+v", entry)
	}
	if w := e.do(http.MethodPost, "/api/projects/"+ws.ProjectID+"/worktrees/remove", map[string]any{"path": wt}, bearer); w.Code != http.StatusConflict {
		t.Fatalf("unconfirmed non-Git removal: %d %s", w.Code, w.Body)
	}
	if _, err := os.Stat(wt); err != nil {
		t.Fatalf("worktree removed without confirmation: %v", err)
	}
	if w := e.do(http.MethodPost, "/api/projects/"+ws.ProjectID+"/worktrees/remove", map[string]any{"path": wt, "force": true, "fingerprint": entry.Fingerprint}, bearer); w.Code != http.StatusOK {
		t.Fatalf("confirmed non-Git removal: %d %s", w.Code, w.Body)
	}
	if _, err := os.Stat(wt); !os.IsNotExist(err) {
		t.Fatalf("worktree still exists: %v", err)
	}

	// An unreadable snapshot never deletes, even with force and a matching
	// fingerprint.
	unknown := filepath.Join(e.home, "wts", "unknown")
	git(t, a, "worktree", "add", "-q", "-b", "unknown", unknown)
	fake.reasons[unknown] = worktrees.Protection{Error: "编辑器没有连接"}
	var again worktrees.ListResult
	e.api(http.MethodGet, "/api/worktrees?project="+ws.ProjectID, nil, &again)
	for _, x := range again.Worktrees {
		if x.Path == unknown {
			entry = x
		}
	}
	w := e.do(http.MethodPost, "/api/projects/"+ws.ProjectID+"/worktrees/remove", map[string]any{"path": unknown, "force": true, "fingerprint": entry.Fingerprint}, bearer)
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "无法读取非 Git 保留状态") {
		t.Fatalf("unreadable snapshot removal: %d %s", w.Code, w.Body)
	}
	if _, err := os.Stat(unknown); err != nil {
		t.Fatalf("worktree removed with unreadable protection: %v", err)
	}
}

// TestWorktreeProtectionControlReadsTheKeepState pins the read-only method the
// CLI removal commands call (M4): the answer is exactly what the manager's
// ProtectWorktrees returns, keyed by the requested path.
func TestWorktreeProtectionControlReadsTheKeepState(t *testing.T) {
	if isolate(t) {
		return
	}
	path := filepath.Join(t.TempDir(), "wt")
	fake := protectionExtra{reasons: map[string]worktrees.Protection{
		path: {Reasons: []worktrees.KeepReason{{Kind: "editor", Label: "1 个未保存的编辑器修改", Items: []worktrees.KeepItem{{Label: "main.go"}}}}},
	}}
	e := newEnv(t, fake)

	sock, err := control.SocketPath()
	if err != nil {
		t.Fatal(err)
	}
	srv := control.NewServer()
	e.s.RegisterWorktreeControl(srv)
	if err := srv.Listen(sock); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close() })

	var res struct {
		Worktrees map[string]worktrees.Protection `json:"worktrees"`
	}
	if err := control.Call(context.Background(), "worktree.protection", map[string]any{"paths": []string{path}}, &res); err != nil {
		t.Fatal(err)
	}
	got, ok := res.Worktrees[path]
	if !ok || len(got.Reasons) != 1 || got.Reasons[0].Label != "1 个未保存的编辑器修改" || got.Reasons[0].Items[0].Label != "main.go" {
		t.Fatalf("control answer: %+v", res.Worktrees)
	}

	// A relative path would be resolved against serve's cwd, so it is refused
	// rather than answering about some other directory.
	err = control.Call(context.Background(), "worktree.protection", map[string]any{"paths": []string{"relative/wt"}}, &res)
	var ce *control.Error
	if err == nil || !errors.As(err, &ce) || ce.Code != control.CodeUsage {
		t.Fatalf("relative path: %v", err)
	}
}

// TestWorktreeProtectionScopeEdgeCases covers symlinked roots, bare repos,
// unmanaged Agent terminals, forged .git files, dangling symlinks, and the
// read-only workspace state invariant.
func TestWorktreeProtectionScopeEdgeCases(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	a, b := e.repos()

	// Create a symlink alias for repo a, a linked worktree of a, and a bare repo with a linked worktree.
	aliasA := filepath.Join(e.home, "alias-a")
	if err := os.Symlink(a, aliasA); err != nil {
		t.Fatal(err)
	}
	wtA := filepath.Join(e.home, "wts", "a-wt")
	git(t, a, "worktree", "add", "-q", "-b", "a-wt", wtA)
	aliasWTA := filepath.Join(e.home, "alias-wt-a")
	if err := os.Symlink(wtA, aliasWTA); err != nil {
		t.Fatal(err)
	}
	bareRepo := filepath.Join(e.home, "bare.git")
	git(t, e.home, "clone", "-q", "--bare", a, bareRepo)
	wtBare := filepath.Join(e.home, "wts", "bare-wt")
	git(t, bareRepo, "worktree", "add", "-q", "-b", "bare-wt", wtBare)

	var wsA wsView
	e.createProject("wt-scope-a", []string{aliasA, bareRepo}, &wsA)
	wsB := e.workspace(b)
	_ = wsB

	// Unmanaged Agent in a plain terminal of wsA: req.Agent=true with req.Terminal set.
	unmanagedTerm, err := e.s.PTY.Create(ptyd.CreateSpec{WS: wsA.ID, CWD: aliasA, Command: []string{"/bin/cat"}, Cols: 80, Rows: 24})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.s.PTY.Kill(unmanagedTerm.ID) })

	warningsBefore := statefile.Warnings()
	scope, err := e.s.resolveWorktreeProtectionScope(control.Request{Agent: true, Terminal: unmanagedTerm.ID})
	if err != nil {
		t.Fatalf("resolveWorktreeProtectionScope(unmanaged Agent terminal): %v", err)
	}
	if len(statefile.Warnings()) != len(warningsBefore) {
		t.Fatalf("resolveWorktreeProtectionScope emitted statefile warnings: %v", statefile.Warnings())
	}

	// Allowed: canonical repo, symlinked alias, linked worktree (direct and aliased),
	// non-existent path inside root, and linked worktree of a bare repo.
	for _, allowed := range []string{
		a,
		aliasA,
		filepath.Join(a, "missing-subdir"),
		wtA,
		aliasWTA,
		bareRepo,
		wtBare,
	} {
		if !scope.allows(allowed) {
			t.Errorf("expected allowed path %s to pass scope", allowed)
		}
	}

	// Rejected: sibling workspace repo, symlink escape, dangling symlink, forged .git.
	escapeLink := filepath.Join(a, "link-to-b")
	if err := os.Symlink(b, escapeLink); err != nil {
		t.Fatal(err)
	}
	danglingLink := filepath.Join(a, "dangling-b")
	if err := os.Symlink(filepath.Join(b, "nonexistent"), danglingLink); err != nil {
		t.Fatal(err)
	}
	forged := filepath.Join(e.home, "forged-wt")
	if err := os.MkdirAll(forged, 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(forged, ".git"), "gitdir: "+filepath.Join(a, ".git", "worktrees", "a-wt")+"\n")

	for _, denied := range []string{
		b,
		escapeLink,
		filepath.Join(escapeLink, "missing"),
		danglingLink,
		filepath.Join(danglingLink, "sub"),
		forged,
		filepath.Join(e.home, "unrelated"),
	} {
		if scope.allows(denied) {
			t.Errorf("expected out-of-scope path %s to be rejected", denied)
		}
	}

	// Workspace whose only saved root is a linked worktree still allows its main
	// checkout (with real .git dir) and sibling linked worktrees, while rejecting b.
	wtA2 := filepath.Join(e.home, "wts", "a-wt2")
	git(t, a, "worktree", "add", "-q", "-b", "a-wt2", wtA2)
	var wsLinkedOnly wsView
	e.createProject("wt-linked-only", []string{wtA}, &wsLinkedOnly)
	linkedScope, err := e.s.workspaceWorktreeProtectionScope(wsLinkedOnly.ID)
	if err != nil {
		t.Fatalf("workspaceWorktreeProtectionScope(linked-only): %v", err)
	}
	for _, allowed := range []string{wtA, wtA2, a} {
		if !linkedScope.allows(allowed) {
			t.Errorf("linked-only workspace expected %s allowed", allowed)
		}
	}
	if linkedScope.allows(b) || linkedScope.allows(forged) {
		t.Errorf("linked-only workspace allowed out-of-scope/forged path")
	}
}
