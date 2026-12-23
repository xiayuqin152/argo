package server

import (
	"bytes"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"loom/internal/workspace"
)

func TestBrowseDistinguishesGitFilesByRegistration(t *testing.T) {
	base := t.TempDir()
	// A separate git directory can have "worktrees" in its path. A linked
	// checkout can instead point to its registration through an alias.
	repo, linked := filepath.Join(base, "repo"), filepath.Join(base, "linked")
	common := filepath.Join(base, "worktrees", "team", "metadata")
	admin := filepath.Join(common, "worktrees", "linked")
	write(t, filepath.Join(repo, ".git"), "gitdir: "+common+"\n")
	write(t, filepath.Join(common, "HEAD"), "ref: refs/heads/main\n")
	write(t, filepath.Join(linked, ".git"), "gitdir: ../admin\n")
	write(t, filepath.Join(admin, "HEAD"), "ref: refs/heads/topic\n")
	write(t, filepath.Join(admin, "commondir"), "../..\n")
	write(t, filepath.Join(admin, "gitdir"), filepath.Join(linked, ".git")+"\n")
	if err := os.Symlink(admin, filepath.Join(base, "admin")); err != nil {
		t.Fatal(err)
	}
	for dir, want := range map[string]string{repo: "repo", linked: "worktree"} {
		if got := checkoutKind(dir); got != want {
			t.Errorf("checkoutKind(%s) = %q, want %q", filepath.Base(dir), got, want)
		}
	}
}

func TestBrowseGenericDirectoriesDoesNotGrantWorkspaceAccess(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	id := e.workspace(e.home)
	outside := filepath.Join(filepath.Dir(e.home), "outside ordinary parent")
	for _, dir := range []string{"with spaces", "nested checkout", ".hidden"} {
		if err := os.MkdirAll(filepath.Join(outside, dir), 0700); err != nil {
			t.Fatal(err)
		}
	}
	git(t, filepath.Join(outside, "nested checkout"), "init", "-q")
	secret := filepath.Join(outside, "file.txt")
	write(t, secret, "must not be read by browse")
	alias := filepath.Join(e.home, "outside alias")
	if err := os.Symlink(outside, alias); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "with spaces"), filepath.Join(outside, "directory alias")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, filepath.Join(outside, "file alias")); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom/workspaces.json")
	before, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var view struct {
		Path, Parent string
		Entries      []browseEntry
	}
	for _, selected := range []string{outside, alias} {
		e.api(http.MethodGet, "/api/browse?path="+url.QueryEscape(selected+"/./"), nil, &view)
		if view.Path != selected || view.Parent != filepath.Dir(selected) {
			t.Fatalf("browse path/parent: %+v", view)
		}
		var names []string
		for _, entry := range view.Entries {
			names = append(names, entry.Name)
			if entry.Path != filepath.Join(selected, entry.Name) || !entry.Dir {
				t.Fatalf("entry %+v", entry)
			}
		}
		if !reflect.DeepEqual(names, []string{"directory alias", "nested checkout", "with spaces", ".hidden"}) {
			t.Fatalf("single-level directories only: %v", names)
		}
	}
	e.api(http.MethodGet, "/api/browse?path=/", nil, &view)
	if view.Path != "/" || view.Parent != "" {
		t.Fatalf("root parent: %+v", view)
	}
	for _, target := range []string{
		"/api/stat?ws=" + id + "&path=" + url.QueryEscape(secret),
		"/api/index/status?ws=" + id + "&roots=" + url.QueryEscape(outside),
		"/api/download?ws=" + id + "&path=" + url.QueryEscape(secret),
	} {
		if r := e.do(http.MethodGet, target, nil, bearer); r.Code != http.StatusForbidden {
			t.Fatalf("browse granted authorization: %d %s", r.Code, r.Body)
		}
	}
	if r := e.do(http.MethodGet, "/api/browse?path="+url.QueryEscape(outside), nil); r.Code != 401 {
		t.Fatalf("auth: %d", r.Code)
	}
	for _, tc := range []struct {
		path   string
		status int
	}{{"relative", 403}, {filepath.Join(outside, "missing"), 404}, {secret, 400}} {
		if r := e.do(http.MethodGet, "/api/browse?path="+url.QueryEscape(tc.path), nil, bearer); r.Code != tc.status {
			t.Fatalf("browse %q: %d %s", tc.path, r.Code, r.Body)
		}
	}
	if os.Getuid() != 0 {
		denied := filepath.Join(outside, "denied")
		if err := os.Mkdir(denied, 0000); err != nil {
			t.Fatal(err)
		}
		defer os.Chmod(denied, 0700)
		if r := e.do(http.MethodGet, "/api/browse?path="+url.QueryEscape(denied), nil, bearer); r.Code != 403 || !strings.Contains(r.Body.String(), "permission denied") {
			t.Fatalf("OS permissions: %d %s", r.Code, r.Body)
		}
	}
	after, err := os.ReadFile(file)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("browse changed store: %v", err)
	}
	var created struct {
		Project   workspace.Project
		Workspace workspaceView
	}
	e.api(http.MethodPost, "/api/projects", map[string]any{"name": "Generic project", "path": outside}, &created)
	if created.Project.Path != outside || len(created.Workspace.Roots) != 1 || created.Workspace.Roots[0].Path != outside {
		t.Fatalf("parent discovered children: %+v", created)
	}
	e.api(http.MethodPost, "/api/projects/"+created.Project.ID+"/roots", map[string]any{"path": alias}, nil)
	e.api(http.MethodPut, "/api/projects/"+created.Project.ID, map[string]any{"path": outside}, &created.Project)
	if created.Project.Path != outside {
		t.Fatalf("project alias spelling: %+v", created.Project)
	}
	old, err := e.s.WS.Get(created.Workspace.ID)
	if err != nil || old.Roots[0].Path != outside {
		t.Fatalf("project default moved workspace: %+v %v", old, err)
	}
}
