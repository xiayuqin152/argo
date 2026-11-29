package server

import (
	"context"
	"net/http"
	"testing"

	"loom/internal/argocli"
)

func TestAgentCloneDefaultsDeniedAndStatusWriteExcluded(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	ws := e.workspace(sessionRoot(t, e, "clone-gate"))
	caller := cliCaller{Run: "clone-agent", Workspace: ws, Agent: true}
	e.s.Handler()
	clone := argocli.Request{Method: "POST", Path: "/api/repositories/clone"}
	if _, err := e.s.cliRequest(context.Background(), e.s.apiMux, clone, caller); err == nil {
		t.Fatal("Agent entered repository clone instead of the default refusal")
	}
	if len(e.s.approvals.pending()) != 0 {
		t.Fatal("default-denied clone incorrectly created an approval")
	}
	// An external user terminal keeps the existing route: validation, not the
	// Agent default refusal, responds to the missing clone URL.
	user := e.do("POST", "/api/repositories/clone", nil, bearer)
	if user.Code != http.StatusBadRequest {
		t.Fatalf("external user clone was blocked by the Agent rule: %d %s", user.Code, user.Body)
	}
	response := agentCLI(t, e, caller, "POST", "/api/projects/import", map[string]any{"name": "pending-import", "paths": []string{}})
	if response.Status != http.StatusAccepted {
		t.Fatalf("project import did not use write-global approval: %d %s", response.Status, response.Body)
	}
	response = agentCLI(t, e, caller, "GET", "/api/repositories/scan", nil)
	if response.Status != http.StatusBadRequest {
		t.Fatalf("repository scan was not admitted as a read: %d %s", response.Status, response.Body)
	}
	if _, err := e.s.cliRequest(context.Background(), e.s.apiMux, argocli.Request{Method: "PUT", Path: "/api/workspaces/" + ws + "/status", Body: []byte(`{"status":"completed"}`)}, caller); err == nil {
		t.Fatal("Agent transport admitted a manual workspace-status write")
	}
	response = agentCLI(t, e, caller, "GET", "/api/workspaces", nil)
	if response.Status != http.StatusOK {
		t.Fatalf("workspace status read was not admitted: %d %s", response.Status, response.Body)
	}
	if _, err := e.s.cliRequest(context.Background(), e.s.apiMux, argocli.Request{Method: "POST", Path: "/api/tasks/task-1/stop", Body: []byte(`{}`)}, caller); err == nil {
		t.Fatal("Agent transport admitted a resource-kill task stop")
	}
}
