package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"loom/internal/workspace"
	"loom/internal/worktreesetup"
)

type sparseTaskView struct {
	Name  string `json:"name"`
	Repos []struct {
		Path   string   `json:"path"`
		Branch string   `json:"branch"`
		Sparse []string `json:"sparse"`
	} `json:"repos"`
}

// TestTaskCreateSparse: the page's task request creates partial checkouts
// from a directory list or a saved preset, reports the set, and refuses a bad
// choice before anything exists.
func TestTaskCreateSparse(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	c := e.container()
	v := e.projectFixture(c, "acme")
	a := filepath.Join(c, "repos/a/main")
	for _, f := range [][2]string{{"pkg/x.go", "package pkg\n"}, {"docs/r.md", "# r\n"}} {
		write(t, filepath.Join(a, f[0]), f[1])
	}
	git(t, a, "add", "-A")
	git(t, a, "commit", "-qm", "dirs")

	create := func(name string, sparse any) *httptest.ResponseRecorder {
		body := map[string]any{"name": name, "repos": []string{"a"}}
		if sparse != nil {
			body["sparse"] = sparse
		}
		return e.do(http.MethodPost, "/api/workspaces/"+v.ID+"/tasks", body, bearer)
	}

	resp := create("s1", map[string]any{"dirs": []string{"pkg"}})
	if resp.Code != http.StatusOK {
		t.Fatalf("create: %d %s", resp.Code, resp.Body)
	}
	var tv sparseTaskView
	if err := json.Unmarshal(resp.Body.Bytes(), &tv); err != nil {
		t.Fatal(err)
	}
	if len(tv.Repos) != 1 || strings.Join(tv.Repos[0].Sparse, ",") != "pkg" {
		t.Fatalf("created: %+v", tv)
	}
	wt := tv.Repos[0].Path
	if _, err := os.Stat(filepath.Join(wt, "pkg", "x.go")); err != nil {
		t.Fatalf("pkg missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(wt, "docs", "r.md")); !os.IsNotExist(err) {
		t.Fatalf("docs should not be checked out: %v", err)
	}

	// A saved preset, by name.
	if _, err := worktreesetup.SaveConfig(a, worktreesetup.Config{
		SparsePresets: []worktreesetup.SparsePreset{{Name: "go", Paths: []string{"pkg"}}},
	}); err != nil {
		t.Fatal(err)
	}
	resp = create("s2", map[string]any{"preset": "go"})
	if resp.Code != http.StatusOK {
		t.Fatalf("preset create: %d %s", resp.Code, resp.Body)
	}
	if err := json.Unmarshal(resp.Body.Bytes(), &tv); err != nil {
		t.Fatal(err)
	}
	if strings.Join(tv.Repos[0].Sparse, ",") != "pkg" {
		t.Fatalf("preset sparse: %+v", tv.Repos[0])
	}

	// Refusals: no partial worktree is created for any of them.
	for _, sparse := range []any{
		map[string]any{"preset": "nope"},
		map[string]any{"preset": "go", "dirs": []string{"pkg"}},
		map[string]any{"dirs": []string{"/abs"}},
		map[string]any{"dirs": []string{"pkg/../docs"}},
		map[string]any{},
	} {
		resp := create("bad", sparse)
		if resp.Code != http.StatusBadRequest {
			t.Fatalf("%v: %d %s", sparse, resp.Code, resp.Body)
		}
		if _, err := os.Stat(workspace.WorktreeDest(a, "bad")); !os.IsNotExist(err) {
			t.Fatalf("%v: a worktree was created", sparse)
		}
	}
}

// TestSparseWorktreeStatusCompletionAndDownload: every reading entry names
// the partial state instead of pretending the missing files are gone.
func TestSparseWorktreeStatusCompletionAndDownload(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	c := e.container()
	v := e.projectFixture(c, "acme")
	a := filepath.Join(c, "repos/a/main")
	write(t, filepath.Join(a, "pkg", "x.go"), "package pkg\n")
	write(t, filepath.Join(a, "docs", "r.md"), "# r\n")
	git(t, a, "add", "-A")
	git(t, a, "commit", "-qm", "dirs")
	var tv sparseTaskView
	e.api(http.MethodPost, "/api/workspaces/"+v.ID+"/tasks", map[string]any{"name": "s1", "repos": []string{"a"}, "sparse": map[string]any{"dirs": []string{"pkg"}}}, &tv)
	wt := tv.Repos[0].Path

	// git status: the checkout is clean and names its directory set.
	var list []repoStatus
	e.api(http.MethodGet, "/api/git/status?ws="+v.ID+"&"+url.Values{"roots": {wt}}.Encode(), nil, &list)
	if len(list) != 1 || strings.Join(list[0].Sparse, ",") != "pkg" {
		t.Fatalf("status: %+v", list)
	}
	if len(list[0].Files) != 0 {
		t.Fatalf("files outside the set read as changes: %+v", list[0].Files)
	}

	// @ completion does not offer a file that is not on disk.
	var got []completion
	e.api(http.MethodGet, "/api/complete?ws="+v.ID+"&cwd="+url.QueryEscape(wt)+"&q=x.go&limit=50", nil, &got)
	if len(got) != 1 || got[0].Path != "pkg/x.go" {
		t.Fatalf("completion: %+v", got)
	}
	got = nil
	e.api(http.MethodGet, "/api/complete?ws="+v.ID+"&cwd="+url.QueryEscape(wt)+"&q=r.md&limit=50", nil, &got)
	if len(got) != 0 {
		t.Fatalf("completion offered an unchecked-out file: %+v", got)
	}

	// Opening it says it is not checked out, not that it is gone.
	w := e.do(http.MethodGet, "/api/download?ws="+v.ID+"&path="+url.QueryEscape(filepath.Join(wt, "docs", "r.md")), nil, bearer)
	if w.Code != http.StatusNotFound {
		t.Fatalf("download: %d %s", w.Code, w.Body)
	}
	var body struct{ Error string }
	json.Unmarshal(w.Body.Bytes(), &body)
	if !strings.Contains(body.Error, "文件未检出") || !strings.Contains(body.Error, "pkg") {
		t.Fatalf("download error: %q", body.Error)
	}
	// A file inside the set is served.
	w = e.do(http.MethodGet, "/api/download?ws="+v.ID+"&path="+url.QueryEscape(filepath.Join(wt, "pkg", "x.go")), nil, bearer)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "package pkg") {
		t.Fatalf("download inside the set: %d %s", w.Code, w.Body)
	}
}

// TestWorktreeSetupPresetsAPI: the settings endpoint stores presets and the
// CLI/status readers see them; an invalid set is a 400.
func TestWorktreeSetupPresetsAPI(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	c := e.container()
	_ = e.projectFixture(c, "acme")
	a := filepath.Join(c, "repos/a/main")
	write(t, filepath.Join(a, "pkg", "x.go"), "package pkg\n")
	git(t, a, "add", "-A")
	git(t, a, "commit", "-qm", "dirs")

	w := e.do(http.MethodPut, "/api/worktree-setup", map[string]any{
		"repo": a, "sparsePresets": []map[string]any{{"name": "go", "paths": []string{"pkg"}}},
	}, bearer)
	if w.Code != http.StatusOK {
		t.Fatalf("save: %d %s", w.Code, w.Body)
	}
	var view struct{ Config worktreesetup.Config }
	e.api(http.MethodGet, "/api/worktree-setup?repo="+url.QueryEscape(a), nil, &view)
	if len(view.Config.SparsePresets) != 1 || view.Config.SparsePresets[0].Name != "go" {
		t.Fatalf("read back: %+v", view.Config)
	}
	w = e.do(http.MethodPut, "/api/worktree-setup", map[string]any{
		"repo": a, "sparsePresets": []map[string]any{{"name": "p", "paths": []string{"/etc"}}},
	}, bearer)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("invalid preset: %d %s", w.Code, w.Body)
	}
}
