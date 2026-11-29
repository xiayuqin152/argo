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
