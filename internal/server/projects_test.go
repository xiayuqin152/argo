package server

import (
	"bytes"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"loom/internal/workspace"
)

func TestProjectsIndependentWorkspacesAndAuthorization(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	a, b := e.repos()
	var created struct {
		Project   workspace.Project `json:"project"`
		Workspace wsView            `json:"workspace"`
	}
	e.api(http.MethodPost, "/api/projects", map[string]any{"name": "用户自定项目名", "path": a}, &created)
	p, w1 := created.Project, created.Workspace
	if p.Name != "用户自定项目名" || p.Path != a || w1.ProjectID != p.ID || len(w1.Roots) != 1 || w1.Roots[0].Git.Branch != "master" {
		t.Fatalf("created %+v", created)
	}
	var w2 wsView
	e.api(http.MethodPost, "/api/workspaces", map[string]any{"projectId": p.ID, "name": "同路径独立实例"}, &w2)
	if w1.ID == w2.ID || !reflect.DeepEqual(w1.Roots, w2.Roots) || w2.ProjectID != p.ID {
		t.Fatalf("independent %+v", w2)
	}
	var terms [2]terminalView
	for i, w := range []wsView{w1, w2} {
		e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": w.ID, "cwd": a, "context": "root:" + a}, &terms[i])
	}
	if terms[0].ID == terms[1].ID {
		t.Fatal("same path reused a terminal ID")
	}
	before, _ := e.s.WS.Get(w1.ID)
	e.api(http.MethodPost, "/api/projects/"+p.ID+"/roots", map[string]any{"path": b}, nil)
	e.api(http.MethodPut, "/api/projects/"+p.ID, map[string]any{"name": "项目独立改名", "path": b}, &p)
	after, _ := e.s.WS.Get(w1.ID)
	if before.ID != after.ID || before.Name != after.Name || before.Updated != after.Updated || len(after.Roots) != 2 || after.Path != b {
		t.Fatal("project edit changed identity or lost shared directories")
	}
	for i, w := range []wsView{w1, w2} {
		var list []terminalView
		e.api(http.MethodGet, "/api/terminals?ws="+w.ID, nil, &list)
		if len(list) != 1 || list[0].ID != terms[i].ID || list[0].CWD != a || list[0].Context != "root:"+a {
			t.Fatalf("terminal changed: %+v", list)
		}
		if res := e.do(http.MethodGet, "/api/stat?ws="+w.ID+"&path="+url.QueryEscape(filepath.Join(b, "lib/util.go")), nil, bearer); res.Code != http.StatusOK {
			t.Fatalf("shared directory was not authorized: %d %s", res.Code, res.Body)
		}
	}
	var w3 wsView
	e.api(http.MethodPost, "/api/workspaces", map[string]any{"projectId": p.ID, "name": "新默认"}, &w3)
	if w3.Path != b || len(w3.Roots) != 2 {
		t.Fatalf("default %+v", w3)
	}
	e.api(http.MethodPut, "/api/workspaces/"+w1.ID, map[string]any{"name": "仅工作区更名"}, &w1)
	var projects []workspace.Project
	e.api(http.MethodGet, "/api/projects", nil, &projects)
	if len(projects) != 1 || projects[0].Name != "项目独立改名" {
		t.Fatal("workspace rename changed project")
	}
	if res := e.do(http.MethodDelete, "/api/projects/"+p.ID, nil, bearer); res.Code != http.StatusConflict {
		t.Fatalf("delete nonempty project %d", res.Code)
	}
	// Running terminals block a plain delete (FT15-01); close them first.
	for _, term := range terms {
		e.api(http.MethodDelete, "/api/terminals/"+term.ID, nil, nil)
	}
	for _, w := range []wsView{w1, w2, w3} {
		e.api(http.MethodDelete, "/api/workspaces/"+w.ID, nil, nil)
	}
	e.api(http.MethodGet, "/api/projects", nil, &projects)
	if len(projects) != 1 {
		t.Fatal("empty project removed")
	}
	e.api(http.MethodPost, "/api/workspaces", map[string]any{"projectId": p.ID, "name": "恢复空项目"}, &w3)
	if w3.ProjectID != p.ID {
		t.Fatal("wrong parent")
	}
}

// D68: an old (development) schema is not refused at startup and not
// guessed at: reads show nothing, writes are refused, the bytes stay.
func TestProjectHTTPOldSchemaIsReadOnlyWithoutChangingOriginal(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, version := range []int{1, 2} {
		t.Run(fmt.Sprint(version), func(t *testing.T) {
			e := newEnv(t)
			file := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom", "workspaces.json")
			original := []byte(fmt.Sprintf(`{"version":%d,"projects":[{"id":"old-project","path":"/offline"}],"workspaces":[{"id":"old-workspace","roots":[{"path":"/offline","kind":"container"}]}]}`, version))
			write(t, file, string(original))
			for _, request := range []struct {
				method, path string
				body         any
			}{
				{http.MethodGet, "/api/projects", nil},
				{http.MethodGet, "/api/workspaces", nil},
				{http.MethodPost, "/api/projects", map[string]any{"name": "new", "path": e.home}},
				{http.MethodPost, "/api/workspaces", map[string]any{"projectId": "old-project", "name": "new"}},
			} {
				response := e.do(request.method, request.path, request.body, bearer)
				read := request.method == http.MethodGet
				if read && (response.Code != http.StatusOK || strings.TrimSpace(response.Body.String()) != "[]") {
					t.Fatalf("old schema read: %d %s", response.Code, response.Body)
				}
				if !read && response.Code < 400 {
					t.Fatalf("old schema write: %d %s", response.Code, response.Body)
				}
				current, _ := os.ReadFile(file)
				if !bytes.Equal(original, current) {
					t.Fatal("old schema was rewritten")
				}
			}
		})
	}
}

func TestProjectInvalidAndFailedWritesPreserveData(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	var result struct {
		Project   workspace.Project
		Workspace wsView
	}
	e.api(http.MethodPost, "/api/projects", map[string]any{"name": "保留项目", "path": e.home}, &result)
	var before []workspace.Project
	e.api(http.MethodGet, "/api/projects", nil, &before)
	for _, body := range []map[string]any{{"name": "失败", "path": filepath.Join(e.home, "missing")}, {"name": "", "path": e.home}} {
		if r := e.do(http.MethodPost, "/api/projects", body, bearer); r.Code != http.StatusBadRequest {
			t.Fatalf("bad project %d %s", r.Code, r.Body)
		}
		if r := e.do(http.MethodPut, "/api/projects/"+result.Project.ID, body, bearer); r.Code != http.StatusBadRequest {
			t.Fatalf("bad edit %d %s", r.Code, r.Body)
		}
	}
	if r := e.do(http.MethodPost, "/api/workspaces", map[string]any{"projectId": "missing", "name": "x"}, bearer); r.Code != http.StatusNotFound {
		t.Fatalf("unknown parent %d %s", r.Code, r.Body)
	}
	if os.Getuid() != 0 {
		dir := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom")
		os.Chmod(dir, 0500)
		defer os.Chmod(dir, 0700)
		if r := e.do(http.MethodPost, "/api/projects", map[string]any{"name": "无法保存", "path": e.home}, bearer); r.Code != http.StatusInternalServerError {
			t.Fatalf("failed write %d %s", r.Code, r.Body)
		}
		os.Chmod(dir, 0700)
	}
	var after []workspace.Project
	e.api(http.MethodGet, "/api/projects", nil, &after)
	if !reflect.DeepEqual(before, after) {
		t.Fatal("failed operation changed projects")
	}
	var list []wsView
	e.api(http.MethodGet, "/api/workspaces", nil, &list)
	if len(list) != 1 || list[0].ID != result.Workspace.ID {
		t.Fatalf("failed operation changed workspaces %+v", list)
	}
}
