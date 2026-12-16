package server

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
	"loom/internal/argocli"
	"loom/internal/workspace"
	"loom/internal/worktreesetup"
)

func approveAgentResponse(t *testing.T, e *env, response argocli.Response) agentApprovalView {
	t.Helper()
	if response.Status != http.StatusAccepted {
		t.Fatalf("request did not wait for approval: %d %s", response.Status, response.Body)
	}
	var pending struct{ ID string }
	decodeAgentResponse(t, response, &pending)
	approved := e.do("POST", "/api/agent-approvals/"+pending.ID+"/approve", nil, e.pageCookie(), origin("http://"+e.host))
	if approved.Code != http.StatusOK {
		t.Fatalf("approve: %d %s", approved.Code, approved.Body)
	}
	var view agentApprovalView
	decodeAgentResponse(t, argocli.Response{Status: approved.Code, Body: approved.Body.Bytes()}, &view)
	if view.Status != approvalExecuted {
		t.Fatalf("execution failed: %+v", view)
	}
	return view
}

func TestAgentConsultsAndLinksStayInOwnWorkspace(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	rootA, rootB := sessionRoot(t, e, "consult-a"), sessionRoot(t, e, "consult-b")
	var a, b wsView
	e.createProject("a", []string{rootA}, &a)
	e.createProject("b", []string{rootB}, &b)
	caller := cliCaller{Run: "consult-agent-a", Workspace: a.ID, Agent: true}
	question := map[string]any{"question": "只读会诊", "targets": []map[string]any{
		{"run": "consult-agent-a", "name": "A", "engine": "claude"},
		{"run": "consult-agent-b", "name": "B", "engine": "codex"},
	}}
	response := agentCLI(t, e, caller, "POST", "/api/workspaces/"+b.ID+"/consults", question)
	if response.Status != http.StatusForbidden {
		t.Fatalf("cross-workspace consult = %d %s", response.Status, response.Body)
	}
	response = agentCLI(t, e, caller, "POST", "/api/workspaces/"+a.ID+"/consults", question)
	if response.Status != http.StatusOK {
		t.Fatalf("create consult: %d %s", response.Status, response.Body)
	}
	var created struct {
		Item workspace.Consultation `json:"item"`
	}
	decodeAgentResponse(t, response, &created)
	if created.Item.ID == "" || len(created.Item.Targets) != 2 || len(created.Item.Targets[0].Replies) != 1 {
		t.Fatalf("consult fixture: %+v", created)
	}
	run := created.Item.Targets[0].Run
	reply := created.Item.Targets[0].Replies[0].ID
	base := "/api/workspaces/" + a.ID + "/consults/" + created.Item.ID + "/targets/" + run + "/replies"
	response = agentCLI(t, e, caller, "PATCH", base+"/"+reply, map[string]any{"status": "answered", "answer": "第一条回答"})
	if response.Status != http.StatusOK {
		t.Fatalf("answer backfill: %d %s", response.Status, response.Body)
	}
	response = agentCLI(t, e, caller, "POST", base, map[string]string{"question": "追问"})
	if response.Status != http.StatusOK {
		t.Fatalf("follow-up: %d %s", response.Status, response.Body)
	}
	decodeAgentResponse(t, response, &created)
	replies := created.Item.Targets[0].Replies
	if len(replies) != 2 {
		t.Fatalf("follow-up replies: %+v", replies)
	}
	response = agentCLI(t, e, caller, "PATCH", base+"/"+replies[1].ID, map[string]any{"status": "answered", "answer": "追问回答"})
	if response.Status != http.StatusOK {
		t.Fatalf("follow-up backfill: %d %s", response.Status, response.Body)
	}
	response = agentCLI(t, e, caller, "GET", "/api/workspaces/"+a.ID+"/consults", nil)
	if response.Status != http.StatusOK || !strings.Contains(string(response.Body), "追问回答") {
		t.Fatalf("list consults: %d %s", response.Status, response.Body)
	}

	response = agentCLIRequest(t, e, caller, "POST", "/api/workspaces/"+b.ID+"/links", map[string]string{"kind": "doc", "title": "cross", "url": "https://example.test"}, "*")
	if response.Status != http.StatusForbidden {
		t.Fatalf("cross-workspace link = %d %s", response.Status, response.Body)
	}
	response = agentCLIRequest(t, e, caller, "POST", "/api/workspaces/"+a.ID+"/links", map[string]string{"kind": "doc", "title": "own", "url": "https://example.test"}, "*")
	if response.Status != http.StatusOK {
		t.Fatalf("add link with If-Match: %d %s", response.Status, response.Body)
	}
	var details struct {
		Revision string           `json:"revision"`
		Links    []workspace.Link `json:"links"`
	}
	decodeAgentResponse(t, response, &details)
	if details.Revision == "" || len(details.Links) != 1 {
		t.Fatalf("link receipt: %+v", details)
	}
	response = agentCLIRequest(t, e, caller, "DELETE", "/api/workspaces/"+a.ID+"/links/"+details.Links[0].ID, nil, details.Revision)
	if response.Status != http.StatusOK {
		t.Fatalf("delete link with If-Match: %d %s", response.Status, response.Body)
	}
}

func TestAgentBudgetOnlyOwnRun(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	ws := e.workspace(sessionRoot(t, e, "budget-caller"))
	for _, run := range []string{"budget-self", "budget-other"} {
		m := model.Manifest{Version: 1, ID: run, Created: time.Now().UTC(), CWD: e.home, WorkspaceID: ws, Profile: model.Profile{Name: "Fake", Engine: "claude", Command: "fake"}}
		if err := store.Create(m); err != nil {
			t.Fatal(err)
		}
	}
	caller := cliCaller{Run: "budget-self", Workspace: ws, Agent: true}
	response := agentCLI(t, e, caller, "PUT", "/api/agents/budget-self/budget", map[string]int{"minutes": 5})
	if response.Status != http.StatusOK {
		t.Fatalf("own budget = %d %s", response.Status, response.Body)
	}
	self, err := store.Manifest("budget-self")
	if err != nil || self.Budget == nil || self.Budget.Minutes != 5 {
		t.Fatalf("own budget was not saved: %+v, %v", self.Budget, err)
	}
	response = agentCLI(t, e, caller, "PUT", "/api/agents/budget-other/budget", map[string]int{"minutes": 99})
	if response.Status != http.StatusForbidden {
		t.Fatalf("same-workspace cross-Run budget = %d %s", response.Status, response.Body)
	}
	other, err := store.Manifest("budget-other")
	if err != nil || other.Budget != nil {
		t.Fatalf("other Run budget changed: %+v, %v", other.Budget, err)
	}
}

func TestAgentGlobalR2WritesNeedApproval(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	repo, _ := e.repos()
	var ws wsView
	e.createProject("global-r2", []string{repo}, &ws)
	caller := cliCaller{Run: "global-r2-agent", Workspace: ws.ID, Agent: true}

	response := agentCLI(t, e, caller, "PUT", "/api/git/settings", map[string]bool{"fastForwardLocalMain": true})
	approveAgentResponse(t, e, response)
	if on, err := workspace.LocalMainFastForwardEnabled(); err != nil || !on {
		t.Fatalf("approved Git setting was not written: %v, %v", on, err)
	}

	body := map[string]any{"repo": repo, "copy": []string{"node_modules"}, "copyModes": map[string]string{"node_modules": string(worktreesetup.CopyModeShared)}, "sharedConfirmed": []string{"node_modules"}}
	response = agentCLI(t, e, caller, "PUT", "/api/worktree-setup", body)
	var pending struct{ ID string }
	decodeAgentResponse(t, response, &pending)
	item, err := e.s.approvals.get(pending.ID)
	if err != nil || !strings.Contains(item.Summary, "node_modules") {
		t.Fatalf("shared-path approval is not explicit: %+v, %v", item, err)
	}
	before, _, err := worktreesetup.LoadConfig(repo)
	if err != nil || len(before.SharedConfirmed) != 0 {
		t.Fatalf("shared confirmation written before approval: %+v, %v", before, err)
	}
	approveAgentResponse(t, e, response)
	saved, _, err := worktreesetup.LoadConfig(repo)
	if err != nil || !slices.Equal(saved.SharedConfirmed, []string{"node_modules"}) || saved.CopyModes["node_modules"] != worktreesetup.CopyModeShared {
		t.Fatalf("approved shared config: %+v, %v", saved, err)
	}

	scanRoot := filepath.Join(e.home, "scan-root")
	if err := os.Mkdir(scanRoot, 0700); err != nil {
		t.Fatal(err)
	}
	response = agentCLI(t, e, caller, "POST", "/api/projects/"+ws.ProjectID+"/worktrees/scan-roots", map[string]string{"path": scanRoot})
	project, err := e.s.WS.GetProject(ws.ProjectID)
	if err != nil || len(project.ScanRoots) != 0 {
		t.Fatalf("scan root written before approval: %+v, %v", project.ScanRoots, err)
	}
	approveAgentResponse(t, e, response)
	project, err = e.s.WS.GetProject(ws.ProjectID)
	if err != nil || !slices.Equal(project.ScanRoots, []string{scanRoot}) {
		t.Fatalf("approved scan root: %+v, %v", project.ScanRoots, err)
	}
}

func TestApprovalReplayPreservesIfMatch(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	e.s.Handler() // build the real mux once, then install a header-capturing twin
	var got string
	mux := http.NewServeMux()
	mux.HandleFunc("PUT /api/git/settings", func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("If-Match")
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})
	e.s.apiMux = mux
	caller := cliCaller{Run: "if-match-agent", Workspace: "ws", Agent: true}
	route, _ := argocli.LookupRoute("PUT /api/git/settings")
	request := argocli.Request{Method: "PUT", Path: "/api/git/settings", Body: json.RawMessage(`{}`), IfMatch: "details-revision-1"}
	item, err := e.s.approvals.create(t.Context(), request, route, caller)
	if err != nil {
		t.Fatal(err)
	}
	stored, err := e.s.approvals.get(item.ID)
	if err != nil || stored.IfMatch != request.IfMatch {
		t.Fatalf("If-Match was not persisted: %+v, %v", stored, err)
	}
	response, err := e.s.executeApproval(context.Background(), stored)
	if err != nil || response.Status != http.StatusOK || got != request.IfMatch {
		t.Fatalf("replayed If-Match = %q, response=%+v, err=%v", got, response, err)
	}
}
