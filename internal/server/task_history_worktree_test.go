package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/gitx"
	"loom/internal/workspace"
)

func TestWorkspaceTaskHistoryWorktreeOwnership(t *testing.T) {
	if isolate(t) {
		return
	}
	base := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "config"))
	repo, other := filepath.Join(base, "repo"), filepath.Join(base, "other")
	area := filepath.Join(base, "worktrees")
	checkout := filepath.Join(area, "feature")
	mkdir := func(t *testing.T, path string) {
		t.Helper()
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	for _, root := range []string{repo, other} {
		write(t, filepath.Join(root, ".git", "HEAD"), "ref: refs/heads/main\n")
		mkdir(t, filepath.Join(root, ".git", "refs"))
		mkdir(t, filepath.Join(root, ".git", "objects"))
	}
	mkdir(t, area)
	linkCheckout := func(t *testing.T, repo, path string) string {
		t.Helper()
		admin := filepath.Join(repo, ".git", "worktrees", filepath.Base(path))
		write(t, filepath.Join(admin, "HEAD"), "ref: refs/heads/feature\n")
		write(t, filepath.Join(admin, "commondir"), "../..\n")
		write(t, filepath.Join(admin, "gitdir"), filepath.Join(path, ".git")+"\n")
		write(t, filepath.Join(path, ".git"), "gitdir: "+admin+"\n")
		return admin
	}
	s := &Server{WS: workspace.OpenAt(filepath.Join(base, "workspaces.json"))}
	_, source, err := s.WS.CreateProject("source", repo)
	if err != nil {
		t.Fatal(err)
	}
	_, location, err := s.WS.CreateProject("location", area)
	if err != nil {
		t.Fatal(err)
	}
	location, err = s.WS.SetParent(location.ID, source.ID)
	if err != nil {
		t.Fatal(err)
	}

	at := time.Now().UTC().Add(-time.Hour)
	for i, id := range []string{"first", "next"} {
		created := at.Add(time.Duration(i) * time.Minute)
		prev := ""
		if i > 0 {
			prev = "first"
		}
		parent, depth := "delegator", 2
		meta := providers.TaskMeta{
			ID: id, TaskID: "first", Run: "lead", Prev: prev, ParentTaskID: &parent, Level: &depth,
			Workdir: checkout, Worktree: &providers.TaskWorktree{Repo: repo, Path: checkout, Branch: "feature"},
			Created: created, Finished: &created, Status: providers.TaskDone,
			ProtocolVersion: providers.TaskProtocolVersion,
			Coordination:    &providers.TaskCoordination{NativeComplete: true},
			Report:          &providers.TaskReport{Status: "done", Summary: id + " synthetic-evidence"},
		}
		protocolTaskFixture(t, meta, "")
	}
	removeCheckout := func(t *testing.T) {
		t.Helper()
		if err := os.RemoveAll(checkout); err != nil {
			t.Fatal(err)
		}
	}
	check := func(t *testing.T, ws workspace.Workspace, want bool) {
		t.Helper()
		for _, query := range []string{"&family=first", "&q=synthetic-evidence"} {
			var page taskHistoryPage
			r := httptest.NewRequest(http.MethodGet, "/api/tasks?ws="+ws.ID+"&history=1"+query, nil)
			w := httptest.NewRecorder()
			s.listTasks(w, r)
			if err := json.Unmarshal(w.Body.Bytes(), &page); w.Code != http.StatusOK || err != nil {
				t.Fatalf("history status=%d decode=%v body=%s", w.Code, err, w.Body)
			}
			if !want {
				if page.Total != 0 || len(page.Rows) != 0 {
					t.Errorf("history %s: want no rows, got %+v", query, page.Rows)
				}
			} else if page.Total != 2 || len(page.Rows) != 2 || page.Rows[0].ID != "next" ||
				page.Rows[0].Round != 2 || page.Rows[0].Rounds != 2 || page.Rows[1].ID != "first" || page.Rows[1].Round != 1 {
				t.Errorf("history %s: want both family rounds, got %+v", query, page)
			}
		}
		var recent struct{ Tasks []taskRow }
		w := conditionalTasksRead(t, s, ws.ID, "")
		if err := json.Unmarshal(w.Body.Bytes(), &recent); w.Code != http.StatusOK || err != nil {
			t.Fatalf("recent status=%d decode=%v body=%s", w.Code, err, w.Body)
		}
		var ids []string
		for _, row := range recent.Tasks {
			ids = append(ids, row.ID)
			if row.ParentTaskID == nil || *row.ParentTaskID != "delegator" || row.Depth == nil || *row.Depth != 2 {
				t.Errorf("recent row lost its recorded parent or depth: %+v", row)
			}
		}
		if !want && len(ids) != 0 || want && !slices.Equal(ids, []string{"next", "first"}) {
			t.Errorf("recent: want both rounds=%v, got %v", want, ids)
		}
		meta, err := providers.ReadTaskReadOnly("first")
		if err != nil {
			t.Fatal(err)
		}
		if got, err := taskInWorkspaceContext(context.Background(), ws, meta); err != nil || got != want {
			t.Errorf("report search membership: got %v (%v), want %v", got, err, want)
		}
	}
	link := func(t *testing.T, repo, target string) {
		t.Helper()
		linkCheckout(t, repo, target)
		if err := os.Symlink(target, checkout); err != nil {
			t.Fatal(err)
		}
	}

	for _, state := range []struct {
		name string
		set  func(*testing.T)
		want bool
	}{
		{"existing", func(t *testing.T) { linkCheckout(t, repo, checkout) }, true},
		{"deleted", func(t *testing.T) {
			linkCheckout(t, repo, checkout)
			removeCheckout(t)
		}, false},
		{"plain-directory-replacement", func(t *testing.T) { mkdir(t, checkout) }, false},
		{"other-repository-replacement", func(t *testing.T) { linkCheckout(t, other, checkout) }, false},
		{"other-branch-replacement", func(t *testing.T) {
			admin := linkCheckout(t, repo, checkout)
			write(t, filepath.Join(admin, "HEAD"), "ref: refs/heads/other\n")
		}, false},
		{"linked-checkout-alias", func(t *testing.T) { link(t, repo, filepath.Join(area, "linked")) }, true},
		{"retargeted-symlink", func(t *testing.T) { link(t, other, filepath.Join(area, "replacement")) }, false},
		{"alias-outside-workspace", func(t *testing.T) { link(t, repo, filepath.Join(base, "outside")) }, false},
		{"copied-gitfile", func(t *testing.T) {
			admin := linkCheckout(t, repo, filepath.Join(base, "moved"))
			write(t, filepath.Join(checkout, ".git"), "gitdir: "+admin+"\n")
		}, false},
		{"same-branch-new-checkout", func(t *testing.T) {
			linkCheckout(t, repo, checkout)
			identity, err := gitx.WorktreeID(checkout)
			if err != nil {
				t.Fatal(err)
			}
			for _, id := range []string{"first", "next"} {
				meta, err := providers.ReadTaskReadOnly(id)
				if err != nil {
					t.Fatal(err)
				}
				meta.Worktree.CheckoutID = identity
				protocolTaskFixture(t, meta, "")
			}
			if err := os.Rename(checkout, checkout+".old"); err != nil {
				t.Fatal(err)
			}
			linkCheckout(t, repo, checkout)
		}, false},
		{"recorded-removal-with-recreated-checkout", func(t *testing.T) {
			linkCheckout(t, repo, checkout)
			for _, id := range []string{"first", "next"} {
				meta, err := providers.ReadTaskReadOnly(id)
				if err != nil {
					t.Fatal(err)
				}
				meta.Worktree.RemovedAt = &at
				protocolTaskFixture(t, meta, "")
			}
		}, false},
	} {
		t.Run(state.name, func(t *testing.T) {
			removeCheckout(t)
			state.set(t)
			check(t, source, true)
			check(t, location, state.want)
		})
	}
	t.Run("source-after-checkout-removal", func(t *testing.T) {
		removeCheckout(t)
		if err := store.Create(model.Manifest{ID: "lead", WorkspaceID: location.ID, CWD: checkout}); err != nil {
			t.Fatal(err)
		}
		check(t, source, true)
		check(t, location, false)
		// A source can retain history without acquiring the checkout's team.
		checkTaskLists(t, s, source.ID+"&teamRun=lead")
	})
}
