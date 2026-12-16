package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"loom/internal/workspace"
)

func TestAppendProjectRootIdentityAndSharedAuthorization(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	repo, _ := e.repos()
	alias := filepath.Join(e.home, "alias")
	os.Symlink(repo, alias)
	offline := filepath.Join(e.home, "offline")
	p := workspace.Project{ID: "p", Name: "Project", Path: repo, Roots: []workspace.Root{
		{Path: repo, Name: "saved repo", Kind: "repo", Repo: "saved"},
		{Path: repo + "/./", Name: "distinct spelling", Kind: "main", Repo: "same"},
		{Path: alias + "/./", Name: "saved alias", Kind: "repo", Repo: "alias"},
		{Path: offline, Name: "offline member", Kind: "worktree", Repo: "offline", Worktree: "historic"},
	}, HiddenTasks: []string{"historic"}}
	file := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom/workspaces.json")
	data, _ := json.Marshal(map[string]any{"version": 3, "projects": []workspace.Project{p}, "workspaces": []workspace.Workspace{{ID: "a", ProjectID: p.ID, Name: "A"}, {ID: "b", ProjectID: p.ID, Name: "B"}}})
	write(t, file, string(data))
	selected := filepath.Join(filepath.Dir(e.home), "generic parent, tail ")
	os.Mkdir(selected, 0700)
	nested := filepath.Join(selected, "nested git")
	os.Mkdir(nested, 0700)
	git(t, nested, "init", "-q")
	var result struct {
		workspace.Project
		SelectedRoot string `json:"selectedRoot"`
	}
	e.api(http.MethodPost, "/api/projects/p/roots", map[string]any{"path": selected + "/./"}, &result)
	wantRoots := append([]workspace.Root{}, p.Roots...)
	for i := 0; i < 3; i++ {
		// The checkout is live. All aliases see its current Git metadata,
		// while their persisted spellings remain distinct context identities.
		wantRoots[i].Name = wantRoots[i].Path
		wantRoots[i].Kind = "repo"
		wantRoots[i].Repo = repo
	}
	if result.SelectedRoot != selected || result.ID != p.ID || result.Path != p.Path || len(result.Roots) != len(p.Roots)+1 || !reflect.DeepEqual(result.Roots[:len(p.Roots)], wantRoots) || !reflect.DeepEqual(result.HiddenTasks, p.HiddenTasks) {
		t.Fatalf("response: %+v", result)
	}
	if result.Roots[len(p.Roots)].Path == nested {
		t.Fatal("discovered child")
	}
	var list []workspaceView
	e.api(http.MethodGet, "/api/workspaces", nil, &list)
	if !reflect.DeepEqual(list[0].Roots, list[1].Roots) || !list[0].Tasks[0].Retired {
		t.Fatalf("shared views: %+v", list)
	}
	newAlias := filepath.Join(e.home, "new physical alias")
	os.Symlink(repo, newAlias)
	disk, _ := os.ReadFile(file)
	os.Chmod(filepath.Dir(file), 0500)
	defer os.Chmod(filepath.Dir(file), 0700)
	for _, tc := range []struct{ path, want string }{{repo, repo}, {repo + "/./", repo + "/./"}, {newAlias, repo}, {alias, alias + "/./"}, {offline, offline}, {selected + "/./", selected}} {
		var hit struct {
			workspace.Project
			SelectedRoot string `json:"selectedRoot"`
		}
		e.api(http.MethodPost, "/api/projects/p/roots", map[string]any{"path": tc.path}, &hit)
		if hit.SelectedRoot != tc.want || !reflect.DeepEqual(hit.Project, result.Project) {
			t.Fatalf("identity %q: %+v", tc.path, hit)
		}
	}
	if _, _, err := e.s.WS.AddProjectRoots(p.ID, []string{newAlias, nested}); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("adding a new root to a read-only store: %v", err)
	}
	if info, err := os.Stat(filepath.Dir(file)); err != nil || info.Mode().Perm() != 0500 {
		t.Fatalf("read-only permissions changed: %v %v", info, err)
	}
	if current, err := e.s.WS.GetProject(p.ID); err != nil || !reflect.DeepEqual(current, result.Project) {
		t.Fatalf("failed append changed the project: %+v %v", current, err)
	}
	after, _ := os.ReadFile(file)
	if !bytes.Equal(disk, after) || bytes.Contains(after, []byte("selectedRoot")) {
		t.Fatal("idempotent write or transient field persisted")
	}
	for _, url := range []string{"/api/projects", "/api/workspaces"} {
		if bytes.Contains(e.do("GET", url, nil, bearer).Body.Bytes(), []byte("selectedRoot")) {
			t.Fatal("selectedRoot leaked into GET")
		}
	}
}

func TestAppendProjectRootConcurrentRequestsAndFailedSave(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	id := e.workspace(e.home)
	ws, _ := e.s.WS.Get(id)
	const n = 8
	start := make(chan struct{})
	results := make(chan *httptest.ResponseRecorder, 2*n)
	for i := 0; i < n; i++ {
		selected := filepath.Join(e.home, fmt.Sprintf("dir-%d", i))
		os.Mkdir(selected, 0700)
		for j := 0; j < 2; j++ {
			go func() {
				<-start
				results <- e.do("POST", "/api/projects/"+ws.ProjectID+"/roots", map[string]any{"path": selected}, bearer)
			}()
		}
	}
	close(start)
	for i := 0; i < 2*n; i++ {
		r := <-results
		if r.Code != 200 {
			t.Fatalf("append %d %s", r.Code, r.Body)
		}
	}
	p, _ := e.s.WS.GetProject(ws.ProjectID)
	if len(p.Roots) != n+1 {
		t.Fatalf("lost update: %+v", p.Roots)
	}
	file := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom/workspaces.json")
	before, _ := os.ReadFile(file)
	retry := filepath.Join(e.home, "retry")
	os.Mkdir(retry, 0700)
	os.Chmod(filepath.Dir(file), 0500)
	defer os.Chmod(filepath.Dir(file), 0700)
	if os.Getuid() != 0 {
		r := e.do("POST", "/api/projects/"+p.ID+"/roots", map[string]any{"path": retry}, bearer)
		if r.Code != 500 {
			t.Fatalf("write accepted: %d %s", r.Code, r.Body)
		}
	}
	after, _ := os.ReadFile(file)
	if !bytes.Equal(before, after) {
		t.Fatal("rejected save changed bytes")
	}
	os.Chmod(filepath.Dir(file), 0700)
	e.api("POST", "/api/projects/"+p.ID+"/roots", map[string]any{"path": retry}, nil)
	for _, body := range []any{nil, []string{}, "bad", map[string]any{}, map[string]any{"path": 3}, map[string]any{"path": "relative"}, map[string]any{"path": filepath.Join(e.home, "missing")}} {
		if r := e.do("POST", "/api/projects/"+p.ID+"/roots", body, bearer); r.Code != 400 {
			t.Fatalf("bad body: %d %s", r.Code, r.Body)
		}
	}
	if r := e.do("POST", "/api/projects/missing/roots", map[string]any{"path": e.home}, bearer); r.Code != 404 {
		t.Fatal(r.Code)
	}
}
