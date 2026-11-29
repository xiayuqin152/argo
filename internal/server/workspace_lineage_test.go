package server

import (
	"errors"
	"net/http"
	"testing"
)

func TestWorkspaceParentAPIValidation(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	a, b := e.repos()
	var root wsView
	e.createProject("根项目", []string{a}, &root)
	var child, grandchild wsView
	e.api(http.MethodPost, "/api/workspaces", map[string]any{"projectId": root.ProjectID, "name": "子"}, &child)
	e.api(http.MethodPost, "/api/workspaces", map[string]any{"projectId": root.ProjectID, "name": "孙"}, &grandchild)
	var other wsView
	e.createProject("其他项目", []string{b}, &other)
	for _, tc := range []struct{ id, parentID string }{{child.ID, root.ID}, {grandchild.ID, child.ID}, {other.ID, root.ID}} {
		var got wsView
		e.api(http.MethodPut, "/api/workspaces/"+tc.id+"/parent", map[string]any{"parentId": tc.parentID}, &got)
		if got.ParentID != tc.parentID {
			t.Fatalf("parent response: %+v", got)
		}
	}
	var list []wsView
	e.api(http.MethodGet, "/api/workspaces", nil, &list)
	found := false
	for _, got := range list {
		if got.ID == other.ID {
			found = got.ParentID == root.ID
		}
	}
	if !found {
		t.Fatalf("cross-project parent missing from list: %+v", list)
	}
	for _, tc := range []struct {
		id       string
		body     map[string]any
		wantCode int
	}{
		{child.ID, map[string]any{}, http.StatusBadRequest},
		{child.ID, map[string]any{"parentId": root.ID, "unknown": true}, http.StatusBadRequest},
		{child.ID, map[string]any{"parentId": child.ID}, http.StatusBadRequest},
		{child.ID, map[string]any{"parentId": "missing"}, http.StatusBadRequest},
		{root.ID, map[string]any{"parentId": grandchild.ID}, http.StatusBadRequest},
		{child.ID, map[string]any{"parentId": grandchild.ID}, http.StatusBadRequest},
		{"missing", map[string]any{"parentId": root.ID}, http.StatusNotFound},
	} {
		if w := e.do(http.MethodPut, "/api/workspaces/"+tc.id+"/parent", tc.body, bearer); w.Code != tc.wantCode {
			t.Errorf("PUT %s %+v: %d %s, want %d", tc.id, tc.body, w.Code, w.Body, tc.wantCode)
		}
	}
	var cleared wsView
	e.api(http.MethodPut, "/api/workspaces/"+child.ID+"/parent", map[string]any{"parentId": ""}, &cleared)
	if cleared.ParentID != "" {
		t.Fatalf("clear parent: %+v", cleared)
	}
}

func TestDeleteParentPlanDetachesChildrenAndRestoreDoesNotInventLinks(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	a, _ := e.repos()
	var root wsView
	e.createProject("根项目", []string{a}, &root)
	var child, grandchild wsView
	e.api(http.MethodPost, "/api/workspaces", map[string]any{"projectId": root.ProjectID, "name": "子"}, &child)
	e.api(http.MethodPost, "/api/workspaces", map[string]any{"projectId": root.ProjectID, "name": "孙"}, &grandchild)
	e.api(http.MethodPut, "/api/workspaces/"+child.ID+"/parent", map[string]any{"parentId": root.ID}, nil)
	e.api(http.MethodPut, "/api/workspaces/"+grandchild.ID+"/parent", map[string]any{"parentId": child.ID}, nil)
	plan := e.deletePlan(root.ID)
	if len(plan.Children) != 1 || plan.Children[0].ID != child.ID || plan.Children[0].Name != "子" {
		t.Fatalf("delete plan children: %+v", plan.Children)
	}
	var late wsView
	e.api(http.MethodPost, "/api/workspaces", map[string]any{"projectId": root.ProjectID, "name": "确认后新增"}, &late)
	e.api(http.MethodPut, "/api/workspaces/"+late.ID+"/parent", map[string]any{"parentId": root.ID}, nil)
	if code, kind := e.refusal(http.MethodDelete, "/api/workspaces/"+root.ID+"?plan="+plan.Token); code != http.StatusConflict || kind != "plan_changed" {
		t.Fatalf("changed children must invalidate plan: %d %s", code, kind)
	}
	plan = e.deletePlan(root.ID)
	if len(plan.Children) != 2 {
		t.Fatalf("fresh plan: %+v", plan.Children)
	}
	var deleted struct{ Backup string }
	e.api(http.MethodDelete, "/api/workspaces/"+root.ID+"?plan="+plan.Token, nil, &deleted)
	for _, id := range []string{child.ID, late.ID} {
		ws, err := e.s.WS.Get(id)
		if err != nil || ws.ParentID != "" {
			t.Fatalf("detached child %s: %+v, %v", id, ws, err)
		}
	}
	if ws, err := e.s.WS.Get(grandchild.ID); err != nil || ws.ParentID != child.ID {
		t.Fatalf("grandchild changed: %+v, %v", ws, err)
	}
	var restored struct{ Workspace wsView }
	e.api(http.MethodPost, "/api/workspaces/deleted/"+deleted.Backup+"/restore", nil, &restored)
	if restored.Workspace.ID != root.ID {
		t.Fatalf("restore parent: %+v", restored)
	}
	for _, id := range []string{child.ID, late.ID} {
		if ws, err := e.s.WS.Get(id); err != nil || ws.ParentID != "" {
			t.Fatalf("user restore reattached child %s: %+v, %v", id, ws, err)
		}
	}
}

func TestRestoreDeletedChildParentResolution(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, parentAlive := range []bool{true, false} {
		t.Run(map[bool]string{true: "parent_alive", false: "parent_missing"}[parentAlive], func(t *testing.T) {
			e := newEnv(t)
			a, _ := e.repos()
			var root wsView
			e.createProject("根项目", []string{a}, &root)
			var child wsView
			e.api(http.MethodPost, "/api/workspaces", map[string]any{"projectId": root.ProjectID, "name": "子"}, &child)
			e.api(http.MethodPut, "/api/workspaces/"+child.ID+"/parent", map[string]any{"parentId": root.ID}, nil)
			plan := e.deletePlan(child.ID)
			var deleted struct{ Backup string }
			e.api(http.MethodDelete, "/api/workspaces/"+child.ID+"?plan="+plan.Token, nil, &deleted)
			if !parentAlive {
				parentPlan := e.deletePlan(root.ID)
				e.api(http.MethodDelete, "/api/workspaces/"+root.ID+"?plan="+parentPlan.Token, nil, nil)
			}
			var restored struct{ Workspace wsView }
			e.api(http.MethodPost, "/api/workspaces/deleted/"+deleted.Backup+"/restore", nil, &restored)
			want := root.ID
			if !parentAlive {
				want = ""
			}
			if restored.Workspace.ParentID != want {
				t.Fatalf("restored parent %q, want %q: %+v", restored.Workspace.ParentID, want, restored.Workspace)
			}
		})
	}
}

func TestDeleteParentBackupFailureRestoresChildLinks(t *testing.T) {
	if isolate(t) {
		return
	}
	e, rootID, _, term := wsDeleteEnv(t)
	e.api(http.MethodDelete, "/api/terminals/"+term.ID, nil, nil)
	root, err := e.s.WS.Get(rootID)
	if err != nil {
		t.Fatal(err)
	}
	var child wsView
	e.api(http.MethodPost, "/api/workspaces", map[string]any{"projectId": root.ProjectID, "name": "子"}, &child)
	e.api(http.MethodPut, "/api/workspaces/"+child.ID+"/parent", map[string]any{"parentId": rootID}, nil)
	fake := &fakeOwner{t: t, ws: rootID, fail: map[string]error{"backup": errors.New("disk full")}}
	e.s.WorkspaceData = append(e.s.WorkspaceData, fake)
	if w := e.do(http.MethodDelete, "/api/workspaces/"+rootID, nil, bearer); w.Code == http.StatusOK {
		t.Fatalf("backup unexpectedly succeeded: %s", w.Body)
	}
	if got, err := e.s.WS.Get(child.ID); err != nil || got.ParentID != rootID {
		t.Fatalf("failed deletion did not roll back lineage: %+v, %v", got, err)
	}
	delete(fake.fail, "backup")
	e.api(http.MethodDelete, "/api/workspaces/"+rootID, nil, nil)
	if got, err := e.s.WS.Get(child.ID); err != nil || got.ParentID != "" {
		t.Fatalf("successful deletion did not detach: %+v, %v", got, err)
	}
}
