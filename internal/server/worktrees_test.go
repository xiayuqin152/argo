package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"loom/internal/worktrees"
)

func TestWorktreeAPIOccupants(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	repo, _ := e.repos()
	var ws wsView
	e.createProject("occupancy", []string{repo}, &ws)
	var projects []struct {
		ID string `json:"id"`
	}
	e.api(http.MethodGet, "/api/projects", nil, &projects)
	project := projects[0].ID
	for _, kind := range []string{"unknown", "partial-agent"} {
		t.Run(kind, func(t *testing.T) {
			wt := filepath.Join(e.home, "wts", kind)
			git(t, repo, "worktree", "add", "-q", "-b", kind, wt)
			e.s.worktreeOccupants = func(context.Context, []string, []int) (map[string][]worktrees.Occupant, error) {
				known := map[string][]worktrees.Occupant{}
				if kind == "partial-agent" {
					known[wt] = []worktrees.Occupant{{PID: 4242, Command: "claude", Agent: true}}
				}
				return known, errors.New("部分进程读不到")
			}
			var list worktrees.ListResult
			e.api(http.MethodGet, "/api/worktrees?project="+project, nil, &list)
			var entry worktrees.Entry
			for _, found := range list.Worktrees {
				if found.Path == wt {
					entry = found
				}
			}
			if entry.Path != wt || !entry.OccupantsUnknown || entry.Safe || list.SafeCount != 0 {
				t.Fatalf("未知占用必须排除批量可删：%+v", list)
			}
			if w := e.do(http.MethodPost, "/api/projects/"+project+"/worktrees/remove", map[string]any{"path": wt}, bearer); w.Code != http.StatusConflict {
				t.Fatalf("未确认不能删除：%d %s", w.Code, w.Body)
			}
			body := map[string]any{"path": wt, "force": true, "fingerprint": entry.Fingerprint}
			if kind == "unknown" {
				body["ignoreOccupants"] = true
			}
			w := e.do(http.MethodPost, "/api/projects/"+project+"/worktrees/remove", body, bearer)
			if kind == "unknown" {
				if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "未能判断") {
					t.Fatalf("未知占用确认后可删且说明范围：%d %s", w.Code, w.Body)
				}
			} else if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "4242") {
				t.Fatalf("部分读取失败仍须拒绝已知 Agent 并点名：%d %s", w.Code, w.Body)
			}
		})
	}
}

// TestWorktreeAPIListsRemovesAndRefuses covers the v1.44 routes: listing a
// Project's worktrees, refusing the main checkout and arbitrary directories,
// the 409 force confirmation, forced removal and prune.
func TestWorktreeAPIListsRemovesAndRefuses(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	a, _ := e.repos()
	var ws wsView
	e.createProject("wt", []string{a}, &ws)
	var projects []struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	e.api(http.MethodGet, "/api/projects", nil, &projects)
	if len(projects) != 1 {
		t.Fatalf("projects: %+v", projects)
	}
	pid := projects[0].ID

	clean := filepath.Join(e.home, "wts", "clean")
	git(t, a, "worktree", "add", "-q", "-b", "clean", clean)
	var list worktrees.ListResult
	e.api(http.MethodGet, "/api/worktrees?project="+pid, nil, &list)
	if len(list.Worktrees) != 2 || list.SafeCount != 1 {
		t.Fatalf("list: %+v", list)
	}
	var found bool
	for _, wt := range list.Worktrees {
		if wt.Path == clean {
			found = true
			if !wt.Safe || !wt.Merged || wt.Main {
				t.Fatalf("clean entry: %+v", wt)
			}
		}
		if wt.Path == a && !wt.Main {
			t.Fatalf("main entry not marked: %+v", wt)
		}
	}
	if !found {
		t.Fatalf("clean worktree missing: %+v", list.Worktrees)
	}

	// The main checkout and an unrelated directory are refused.
	if w := e.do(http.MethodPost, "/api/projects/"+pid+"/worktrees/remove", map[string]any{"path": a}, bearer); w.Code != http.StatusConflict {
		t.Fatalf("main checkout: %d %s", w.Code, w.Body)
	}
	elsewhere := filepath.Join(e.home, "elsewhere")
	if err := os.MkdirAll(elsewhere, 0700); err != nil {
		t.Fatal(err)
	}
	if w := e.do(http.MethodPost, "/api/projects/"+pid+"/worktrees/remove", map[string]any{"path": elsewhere}, bearer); w.Code != http.StatusForbidden {
		t.Fatalf("arbitrary dir: %d %s", w.Code, w.Body)
	}

	// A dirty worktree needs the explicit force confirmation (409 + entry).
	if err := os.WriteFile(filepath.Join(clean, "new.txt"), []byte("x\n"), 0600); err != nil {
		t.Fatal(err)
	}
	w := e.do(http.MethodPost, "/api/projects/"+pid+"/worktrees/remove", map[string]any{"path": clean}, bearer)
	if w.Code != http.StatusConflict {
		t.Fatalf("unforced dirty removal: %d %s", w.Code, w.Body)
	}
	var body struct {
		Error string          `json:"error"`
		Entry worktrees.Entry `json:"entry"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("force body: %v %s", err, w.Body)
	}
	if body.Entry.Untracked != 1 || len(body.Entry.Changed) != 1 {
		t.Fatalf("force body: %+v", body)
	}
	// BG2-01: a forced delete names the state it was confirmed against; no
	// fingerprint is refused, a stale one answers the fresh entry (changed).
	if w := e.do(http.MethodPost, "/api/projects/"+pid+"/worktrees/remove", map[string]any{"path": clean, "force": true}, bearer); w.Code != http.StatusBadRequest {
		t.Fatalf("force without fingerprint: %d %s", w.Code, w.Body)
	}
	confirmed := body.Entry.Fingerprint
	if err := os.WriteFile(filepath.Join(clean, "later.txt"), []byte("y\n"), 0600); err != nil {
		t.Fatal(err)
	}
	w = e.do(http.MethodPost, "/api/projects/"+pid+"/worktrees/remove", map[string]any{"path": clean, "force": true, "fingerprint": confirmed}, bearer)
	var changed struct {
		Changed bool            `json:"changed"`
		Entry   worktrees.Entry `json:"entry"`
	}
	json.Unmarshal(w.Body.Bytes(), &changed)
	if w.Code != http.StatusConflict || !changed.Changed || changed.Entry.Untracked != 2 {
		t.Fatalf("force with a stale fingerprint: %d %s", w.Code, w.Body)
	}
	if _, err := os.Stat(filepath.Join(clean, "later.txt")); err != nil {
		t.Fatal("the change made after confirmation was deleted")
	}
	w = e.do(http.MethodPost, "/api/projects/"+pid+"/worktrees/remove", map[string]any{"path": clean, "force": true, "fingerprint": changed.Entry.Fingerprint}, bearer)
	if w.Code != http.StatusOK {
		t.Fatalf("forced removal: %d %s", w.Code, w.Body)
	}
	if _, err := os.Stat(clean); !os.IsNotExist(err) {
		t.Fatal("forced removal left the directory")
	}

	// Prune clears only the confirmed stale records (BG80-01): an unconfirmed
	// one stays registered, and a detached HEAD whose commit no ref contains
	// is kept unless the request asks to save it first.
	stale := map[string]string{}
	for _, n := range []string{"confirmed", "unconfirmed", "detached"} {
		stale[n] = filepath.Join(e.home, "wts", n)
		git(t, a, "worktree", "add", "-q", "-b", n, stale[n])
	}
	git(t, stale["detached"], "checkout", "-q", "--detach")
	git(t, stale["detached"], "commit", "-q", "--allow-empty", "-m", "only here")
	lost := git(t, stale["detached"], "rev-parse", "HEAD")
	git(t, a, "branch", "-q", "-D", "detached")
	for _, p := range stale {
		if err := os.RemoveAll(p); err != nil {
			t.Fatal(err)
		}
	}
	registered := func(p string) bool {
		return strings.Contains(git(t, a, "worktree", "list", "--porcelain"), "worktree "+p+"\n")
	}
	if w := e.do(http.MethodPost, "/api/projects/"+pid+"/worktrees/prune", map[string]any{}, bearer); w.Code != http.StatusBadRequest {
		t.Fatalf("prune without paths: %d %s", w.Code, w.Body)
	}
	var pr map[string]any
	e.api(http.MethodPost, "/api/projects/"+pid+"/worktrees/prune", map[string]any{"paths": []string{stale["confirmed"], stale["detached"]}}, &pr)
	if registered(stale["confirmed"]) || !registered(stale["unconfirmed"]) || !registered(stale["detached"]) {
		t.Fatalf("prune touched the wrong records: %v\n%s", pr, git(t, a, "worktree", "list", "--porcelain"))
	}
	e.api(http.MethodPost, "/api/projects/"+pid+"/worktrees/prune", map[string]any{"paths": []string{stale["detached"]}, "rescue": []string{stale["detached"]}}, &pr)
	if registered(stale["detached"]) || git(t, a, "for-each-ref", "--contains", lost, "--format=%(refname)", "refs/argo/rescue") == "" {
		t.Fatalf("rescue prune: %v", pr)
	}
	if out := git(t, a, "worktree", "list", "--porcelain"); len(out) == 0 {
		t.Fatal("worktree list empty")
	}
}

func TestWorktreeAPIExpectedHeadConflict(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	a, _ := e.repos()
	var ws wsView
	e.createProject("wt-head", []string{a}, &ws)
	wt := filepath.Join(e.home, "wts", "head")
	git(t, a, "worktree", "add", "-q", "-b", "head", wt)
	var list worktrees.ListResult
	e.api(http.MethodGet, "/api/worktrees?project="+ws.ProjectID, nil, &list)
	var entry worktrees.Entry
	for _, x := range list.Worktrees {
		if x.Path == wt {
			entry = x
		}
	}
	if entry.Head == "" {
		t.Fatalf("entry: %+v", entry)
	}
	w := e.do(http.MethodPost, "/api/projects/"+ws.ProjectID+"/worktrees/remove", map[string]any{
		"path": wt, "force": true, "fingerprint": entry.Fingerprint, "expectedHead": strings.Repeat("0", len(entry.Head)),
	}, bearer)
	var changed struct {
		Changed     bool   `json:"changed"`
		HeadChanged bool   `json:"headChanged"`
		Expected    string `json:"expectedHead"`
		Actual      string `json:"actualHead"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &changed); err != nil {
		t.Fatal(err)
	}
	if w.Code != http.StatusConflict || !changed.Changed || !changed.HeadChanged || changed.Actual != entry.Head {
		t.Fatalf("single expectedHead: %d %s", w.Code, w.Body)
	}
	w = e.do(http.MethodPost, "/api/projects/"+ws.ProjectID+"/worktrees/remove-safe", map[string]any{
		"paths": []string{wt}, "expectedHeads": map[string]string{wt: strings.Repeat("0", len(entry.Head))},
	}, bearer)
	var batch worktrees.BatchResult
	if err := json.Unmarshal(w.Body.Bytes(), &batch); err != nil {
		t.Fatal(err)
	}
	if w.Code != http.StatusOK || len(batch.Removed) != 0 || len(batch.Failed) != 1 || batch.Failed[0].Code != "worktree_changed" {
		t.Fatalf("batch expectedHead: %d %s", w.Code, w.Body)
	}
	if _, err := os.Stat(wt); err != nil {
		t.Fatal("expectedHead conflict deleted the worktree")
	}
}

// FT139-01 through the API: a task's worktree is cleared with its commit
// saved; the listing shows the saved commit, restoring the retired task names
// it for the missing worktree, and checkout rebuilds the worktree there.
func TestRescuedCommitAPI(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	a, _ := e.repos()
	var ws wsView
	e.createProject("p", []string{a}, &ws)
	pid := ws.ProjectID
	e.api(http.MethodPost, "/api/workspaces/"+ws.ID+"/tasks", map[string]any{"name": "t1", "repos": []string{a}, "base": "master"}, nil)
	wt := filepath.Join(filepath.Dir(a), "worktrees", "t1")
	git(t, wt, "checkout", "-q", "--detach")
	git(t, wt, "commit", "-q", "--allow-empty", "-m", "only here")
	lost := git(t, wt, "rev-parse", "HEAD")
	git(t, a, "branch", "-q", "-D", "t1")
	e.api(http.MethodDelete, "/api/workspaces/"+ws.ID+"/tasks/t1", nil, nil)
	if err := os.RemoveAll(wt); err != nil {
		t.Fatal(err)
	}
	e.api(http.MethodPost, "/api/projects/"+pid+"/worktrees/prune", map[string]any{"paths": []string{wt}, "rescue": []string{wt}}, nil)
	var list worktrees.ListResult
	e.api(http.MethodGet, "/api/worktrees?project="+pid, nil, &list)
	if len(list.Rescued) != 1 || list.Rescued[0].Commit != lost || list.Rescued[0].Worktree != "t1" {
		t.Fatalf("rescued: %+v", list.Rescued)
	}
	saved := list.Rescued[0]
	var restored struct {
		Missing []string                       `json:"missing"`
		Rescued map[string][]worktrees.Rescued `json:"rescued"`
	}
	e.api(http.MethodPost, "/api/workspaces/"+ws.ID+"/tasks/t1/restore", nil, &restored)
	if len(restored.Missing) != 1 || len(restored.Rescued[restored.Missing[0]]) != 1 || restored.Rescued[restored.Missing[0]][0].Ref != saved.Ref {
		t.Fatalf("restore: %+v", restored)
	}
	body := map[string]any{"repo": saved.Repo, "ref": saved.Ref, "commit": "0000000000000000000000000000000000000000", "branch": "t1", "path": wt}
	if w := e.do(http.MethodPost, "/api/projects/"+pid+"/worktrees/rescued/checkout", body, bearer); w.Code != http.StatusConflict {
		t.Fatalf("checkout of another commit: %d %s", w.Code, w.Body)
	}
	body["commit"] = lost
	if w := e.do(http.MethodPost, "/api/projects/"+pid+"/worktrees/rescued/checkout", body, bearer); w.Code != http.StatusOK || git(t, wt, "rev-parse", "HEAD") != lost {
		t.Fatalf("checkout: %d %s", w.Code, w.Body)
	}
	if w := e.do(http.MethodPost, "/api/projects/"+pid+"/worktrees/rescued/delete", map[string]any{"repo": saved.Repo, "ref": saved.Ref, "commit": lost}, bearer); w.Code != http.StatusOK {
		t.Fatalf("delete: %d %s", w.Code, w.Body)
	}
	e.api(http.MethodGet, "/api/worktrees?project="+pid, nil, &list)
	if len(list.Rescued) != 0 {
		t.Fatalf("after delete: %+v", list.Rescued)
	}
}
