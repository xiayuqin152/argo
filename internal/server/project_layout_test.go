package server

import (
	"net/http"
	"reflect"
	"testing"

	"loom/internal/workspace"
)

func TestProjectLayoutHTTPGroupsPinsAndValidation(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	var first, second wsView
	e.createProject("平台", []string{e.home}, &first)
	e.createProject("实验", []string{e.home}, &second)
	var beforeProjects []workspace.Project
	var beforeWorkspaces []wsView
	e.api(http.MethodGet, "/api/projects", nil, &beforeProjects)
	e.api(http.MethodGet, "/api/workspaces", nil, &beforeWorkspaces)

	var layout workspace.ProjectLayout
	layoutCall := func(method, path string, body any) {
		t.Helper()
		layout = workspace.ProjectLayout{}
		e.api(method, path, body, &layout)
	}
	layoutCall(http.MethodPost, "/api/project-groups", map[string]any{"name": "进行中", "projectId": first.ProjectID})
	if len(layout.Groups) != 1 || !reflect.DeepEqual(layout.Groups[0].ProjectIDs, []string{first.ProjectID}) {
		t.Fatalf("create: %+v", layout)
	}
	g1 := layout.Groups[0].ID
	layoutCall(http.MethodPost, "/api/project-groups", map[string]any{"name": "稍后"})
	g2 := layout.Groups[1].ID
	layoutCall(http.MethodPut, "/api/projects/"+second.ProjectID+"/group", map[string]any{"groupId": g2})
	layoutCall(http.MethodPut, "/api/project-groups/"+g1, map[string]any{"name": "核心", "collapsed": true})
	if layout.Groups[0].Name != "核心" || !layout.Groups[0].Collapsed {
		t.Fatalf("update: %+v", layout)
	}
	layoutCall(http.MethodPut, "/api/project-groups/order", map[string]any{"ids": []string{g2, g1}})
	if layout.Groups[0].ID != g2 || layout.Groups[1].ID != g1 {
		t.Fatalf("order: %+v", layout)
	}
	layoutCall(http.MethodPut, "/api/projects/"+second.ProjectID+"/pin", map[string]any{"pinned": true})
	layoutCall(http.MethodPut, "/api/projects/"+first.ProjectID+"/pin", map[string]any{"pinned": true, "beforeId": second.ProjectID})
	if !reflect.DeepEqual(layout.PinnedProjects, []string{first.ProjectID, second.ProjectID}) {
		t.Fatalf("project pins: %+v", layout)
	}
	layoutCall(http.MethodPut, "/api/projects/"+second.ProjectID+"/pin", map[string]any{"pinned": false})
	if !reflect.DeepEqual(layout.PinnedProjects, []string{first.ProjectID}) {
		t.Fatalf("project unpin: %+v", layout)
	}
	layoutCall(http.MethodPut, "/api/workspaces/"+second.ID+"/pin", map[string]any{"pinned": true})
	layoutCall(http.MethodPut, "/api/workspaces/"+first.ID+"/pin", map[string]any{"pinned": true})
	layoutCall(http.MethodPut, "/api/workspaces/"+first.ID+"/pin", map[string]any{"pinned": true, "beforeId": second.ID})
	if !reflect.DeepEqual(layout.PinnedWorkspaces, []string{first.ID, second.ID}) {
		t.Fatalf("pins: %+v", layout)
	}
	var read workspace.ProjectLayout
	e.api(http.MethodGet, "/api/project-layout", nil, &read)
	if !reflect.DeepEqual(read, layout) {
		t.Fatalf("readback %+v != %+v", read, layout)
	}
	var afterProjects []workspace.Project
	var afterWorkspaces []wsView
	e.api(http.MethodGet, "/api/projects", nil, &afterProjects)
	e.api(http.MethodGet, "/api/workspaces", nil, &afterWorkspaces)
	if !reflect.DeepEqual(beforeProjects, afterProjects) || !reflect.DeepEqual(beforeWorkspaces, afterWorkspaces) {
		t.Fatal("layout API changed Projects, roots, Workspace identity or Updated")
	}

	for _, tc := range []struct {
		method, path string
		body         any
		status       int
	}{
		{http.MethodPost, "/api/project-groups", map[string]any{"name": "bad", "path": "/outside"}, http.StatusBadRequest},
		{http.MethodPut, "/api/project-groups/order", map[string]any{"ids": []string{g1, g1}}, http.StatusBadRequest},
		{http.MethodPut, "/api/projects/missing/group", map[string]any{"groupId": g1}, http.StatusNotFound},
		{http.MethodPut, "/api/projects/missing/pin", map[string]any{"pinned": true}, http.StatusNotFound},
		{http.MethodPut, "/api/projects/" + first.ProjectID + "/pin", map[string]any{}, http.StatusBadRequest},
		{http.MethodPut, "/api/workspaces/" + first.ID + "/pin", map[string]any{}, http.StatusBadRequest},
		{http.MethodPut, "/api/workspaces/" + first.ID + "/pin", map[string]any{"pinned": true, "roots": []string{"/outside"}}, http.StatusBadRequest},
	} {
		if r := e.do(tc.method, tc.path, tc.body, bearer); r.Code != tc.status {
			t.Fatalf("%s %s: %d %s", tc.method, tc.path, r.Code, r.Body)
		}
	}
	e.api(http.MethodGet, "/api/project-layout", nil, &read)
	if !reflect.DeepEqual(read, layout) {
		t.Fatal("rejected API request changed layout")
	}
	layoutCall(http.MethodDelete, "/api/project-groups/"+g2, nil)
	if len(layout.Groups) != 1 || layout.Groups[0].ID != g1 {
		t.Fatalf("delete: %+v", layout)
	}
	e.api(http.MethodGet, "/api/projects", nil, &afterProjects)
	if !reflect.DeepEqual(beforeProjects, afterProjects) {
		t.Fatal("deleting a display group changed Projects")
	}
}
