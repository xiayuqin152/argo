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
	"time"

	"loom/internal/agent/providers"
	"loom/internal/workspace"
)

func TestProjectRootRemovalAPI(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	a, b := e.repos()
	var v wsView
	e.createProject("目录项目", []string{a, b}, &v)
	var sibling wsView
	e.api(http.MethodPost, "/api/workspaces", map[string]any{"projectId": v.ProjectID, "name": "同项目另一个工作区"}, &sibling)
	e.api(http.MethodPut, "/api/workspaces/"+v.ID, map[string]any{"focus": []string{a, b}}, &v)
	var other wsView
	e.createProject("同路径的另一个项目", []string{a}, &other)
	alias := filepath.Join(e.home, "checkout-alias")
	if err := os.Symlink(a, alias); err != nil {
		t.Fatal(err)
	}
	planURL := "/api/projects/" + v.ProjectID + "/roots/remove-plan?path=" + url.QueryEscape(alias)
	removeURL := "/api/projects/" + v.ProjectID + "/roots/remove"
	readPlan := func() projectRootRemovalView {
		t.Helper()
		var plan projectRootRemovalView
		e.api(http.MethodGet, planURL, nil, &plan)
		return plan
	}
	post := func(plan string) *httptest.ResponseRecorder {
		t.Helper()
		return e.do(http.MethodPost, removeURL, map[string]any{"path": alias, "plan": plan}, bearer)
	}

	var term terminalView
	e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": v.ID, "cwd": filepath.Join(a, "src"), "context": "root:" + a, "command": []string{"/bin/sleep", "60"}}, &term)
	busyPlan := readPlan()
	if busyPlan.Path != a || busyPlan.Context != "root:"+a || busyPlan.NextDefaultPath != b || busyPlan.Token == "" || len(busyPlan.Terminals) != 1 || busyPlan.Terminals[0].ID != term.ID || len(busyPlan.Writers) == 0 {
		t.Fatalf("active plan: %+v", busyPlan)
	}
	if len(busyPlan.Workspaces) != 1 || busyPlan.Workspaces[0].ID != v.ID || len(busyPlan.Workspaces[0].Focus) != 1 || busyPlan.Workspaces[0].Focus[0] != b {
		t.Fatalf("focus plan: %+v", busyPlan.Workspaces)
	}
	refusal := post(busyPlan.Token)
	var refused struct {
		Code  string                 `json:"code"`
		Plan  projectRootRemovalView `json:"plan"`
		Error string                 `json:"error"`
	}
	if refusal.Code != http.StatusConflict || json.Unmarshal(refusal.Body.Bytes(), &refused) != nil || refused.Code != "root_writers" || len(refused.Plan.Terminals) != 1 || !strings.Contains(refused.Error, "活跃写入者") {
		t.Fatalf("active writer refusal: %d %s", refusal.Code, refusal.Body)
	}
	if !e.alive(term.ID) {
		t.Fatal("refusal ended the active terminal")
	}
	var before workspace.Project
	projects, err := e.s.WS.Projects()
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range projects {
		if p.ID == v.ProjectID {
			before = p
		}
	}
	if before.Path != a || len(before.Roots) != 2 {
		t.Fatalf("refusal changed Project: %+v", before)
	}
	if missing := post(""); missing.Code != http.StatusBadRequest {
		t.Fatalf("missing plan: %d %s", missing.Code, missing.Body)
	}

	e.api(http.MethodDelete, "/api/terminals/"+term.ID, nil, nil)
	if changed := post(busyPlan.Token); changed.Code != http.StatusConflict || !strings.Contains(changed.Body.String(), `"code":"plan_changed"`) {
		t.Fatalf("terminal change did not stale the plan: %d %s", changed.Code, changed.Body)
	}
	// A detached writer task is independent of ptyd and blocks through the same
	// provider evidence used by worktree removal.
	protocolTaskFixture(t, providers.TaskMeta{ID: "root-writer", Name: "目录写入任务", Workdir: a, Status: providers.TaskRunning, Created: time.Now().UTC()}, "")
	taskPlan := readPlan()
	if len(taskPlan.Writers) != 1 || taskPlan.Writers[0] != "目录写入任务" {
		t.Fatalf("running task missing from plan: %+v", taskPlan)
	}
	if refusal := post(taskPlan.Token); refusal.Code != http.StatusConflict || !strings.Contains(refusal.Body.String(), `"code":"root_writers"`) {
		t.Fatalf("running task was not refused: %d %s", refusal.Code, refusal.Body)
	}
	finished := time.Now().UTC()
	protocolTaskFixture(t, providers.TaskMeta{ID: "root-writer", Name: "目录写入任务", Workdir: a, Status: providers.TaskDone, Created: finished.Add(-time.Minute), Finished: &finished}, "")
	if changed := post(taskPlan.Token); changed.Code != http.StatusConflict || !strings.Contains(changed.Body.String(), `"code":"plan_changed"`) {
		t.Fatalf("task completion did not stale the plan: %d %s", changed.Code, changed.Body)
	}
	// A registration edit after confirmation also refuses with a fresh plan.
	idlePlan := readPlan()
	if len(idlePlan.Writers) != 0 || len(idlePlan.Terminals) != 0 {
		t.Fatalf("terminal close left a writer: %+v", idlePlan)
	}
	c := filepath.Join(e.home, "later-root")
	if err := os.Mkdir(c, 0700); err != nil {
		t.Fatal(err)
	}
	e.api(http.MethodPost, "/api/projects/"+v.ProjectID+"/roots", map[string]any{"path": c}, nil)
	if changed := post(idlePlan.Token); changed.Code != http.StatusConflict || !strings.Contains(changed.Body.String(), `"code":"plan_changed"`) {
		t.Fatalf("roots change did not stale the plan: %d %s", changed.Code, changed.Body)
	}

	gitBefore := git(t, a, "worktree", "list", "--porcelain")
	markerBefore, err := os.ReadFile(filepath.Join(a, "README.md"))
	if err != nil {
		t.Fatal(err)
	}
	currentPlan := readPlan()
	response := post(currentPlan.Token)
	if response.Code != http.StatusOK {
		t.Fatalf("remove: %d %s", response.Code, response.Body)
	}
	var removed workspace.Project
	if err := json.Unmarshal(response.Body.Bytes(), &removed); err != nil || removed.Path != b || len(removed.Roots) != 2 || removed.Roots[0].Path != b || removed.Roots[1].Path != c {
		t.Fatalf("removed Project: %+v, %v", removed, err)
	}
	var workspaces []wsView
	e.api(http.MethodGet, "/api/workspaces", nil, &workspaces)
	for _, got := range workspaces {
		switch got.ID {
		case v.ID:
			if got.Path != b || len(got.Focus) != 1 || got.Focus[0] != b {
				t.Fatalf("focus/default after removal: %+v", got)
			}
		case sibling.ID:
			if got.Path != b || len(got.Focus) != 0 {
				t.Fatalf("sibling changed incorrectly: %+v", got)
			}
		case other.ID:
			if got.Path != a || len(got.Roots) != 1 || got.Roots[0].Path != a {
				t.Fatalf("same-path Project changed: %+v", got)
			}
		}
	}
	if gitAfter := git(t, a, "worktree", "list", "--porcelain"); gitAfter != gitBefore {
		t.Fatalf("Git changed:\n%s\n%s", gitBefore, gitAfter)
	}
	if markerAfter, err := os.ReadFile(filepath.Join(a, "README.md")); err != nil || string(markerAfter) != string(markerBefore) {
		t.Fatalf("physical file changed: %q, %v", markerAfter, err)
	}
}
