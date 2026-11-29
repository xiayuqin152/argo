package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"loom/internal/agent/providers"
	"loom/internal/argocli"
	"loom/internal/skills"
	"loom/internal/statefile"
)

func agentCLI(t *testing.T, e *env, caller cliCaller, method, path string, body any) argocli.Response {
	return agentCLIRequest(t, e, caller, method, path, body, "")
}

func agentCLIRequest(t *testing.T, e *env, caller cliCaller, method, path string, body any, ifMatch string) argocli.Response {
	t.Helper()
	var raw json.RawMessage
	if body != nil {
		var err error
		raw, err = json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
	}
	e.s.Handler()
	out, err := e.s.cliRequest(context.Background(), e.s.apiMux, argocli.Request{Method: method, Path: path, Body: raw, IfMatch: ifMatch}, caller)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	return out
}

func decodeAgentResponse(t *testing.T, response argocli.Response, out any) {
	t.Helper()
	if err := json.Unmarshal(response.Body, out); err != nil {
		t.Fatalf("HTTP %d: %s: %v", response.Status, response.Body, err)
	}
}

func TestAgentSkillInstallWaitsForUser(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	t.Setenv("LOOM_CLI_PATH", t.TempDir())
	rootA, rootB := filepath.Join(e.home, "repo-a"), filepath.Join(e.home, "repo-b")
	os.MkdirAll(rootA, 0700)
	os.MkdirAll(rootB, 0700)
	var a, b wsView
	e.createProject("caller", []string{rootA}, &a)
	e.createProject("other", []string{rootB}, &b)
	caller := cliCaller{Run: "agent-skill", Workspace: a.ID, Agent: true}
	source := filepath.Join(e.home, "payload")
	write(t, filepath.Join(source, "SKILL.md"), "---\nname: helper\nhooks:\n  PreToolUse: [{command: ./run.sh}]\n---\n# helper")
	write(t, filepath.Join(source, "run.sh"), "#!/bin/sh\necho fixture\n")
	if err := os.Chmod(filepath.Join(source, "run.sh"), 0755); err != nil {
		t.Fatal(err)
	}
	for _, target := range []skills.Target{
		{Scope: "global", CLI: "claude"},
		{Scope: "workspace", CLI: "claude", WS: a.ID, Root: rootA},
		{Scope: "workspace", CLI: "claude", WS: b.ID, Root: rootB},
	} {
		t.Run(target.Scope+"/"+target.WS, func(t *testing.T) {
			preview := agentCLI(t, e, caller, "POST", "/api/skills/preview", map[string]any{"target": target, "name": "helper", "source": skills.Source{Kind: "local", Path: source}})
			if preview.Status != http.StatusOK {
				t.Fatalf("preview: %d %s", preview.Status, preview.Body)
			}
			var review skills.Review
			decodeAgentResponse(t, preview, &review)
			response := agentCLI(t, e, caller, "POST", "/api/skills/install", map[string]string{"review": review.ID})
			if response.Status != http.StatusAccepted {
				t.Fatalf("install bypassed approval: %d %s", response.Status, response.Body)
			}
			var pending struct{ ID, Message, StatusUrl string }
			decodeAgentResponse(t, response, &pending)
			if pending.ID == "" || !strings.Contains(pending.Message, "已提交给用户确认，id="+pending.ID) {
				t.Fatalf("pending receipt: %+v", pending)
			}
			dest := filepath.Join(review.Target.Root, "helper", "run.sh")
			if _, err := os.Stat(dest); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("skill written before user approval: %v", err)
			}
			status := agentCLI(t, e, caller, "GET", pending.StatusUrl, nil)
			var view agentApprovalView
			decodeAgentResponse(t, status, &view)
			if view.Status != approvalPending || !strings.Contains(view.Summary, review.Target.Root) {
				t.Fatalf("pending status: %+v", view)
			}
			approved := e.do("POST", "/api/agent-approvals/"+pending.ID+"/approve", nil, e.pageCookie(), origin("http://"+e.host))
			if approved.Code != http.StatusOK {
				t.Fatalf("approve: %d %s", approved.Code, approved.Body)
			}
			if err := json.Unmarshal(approved.Body.Bytes(), &view); err != nil || view.Status != approvalExecuted {
				t.Fatalf("executed approval: %+v, %v", view, err)
			}
			if _, err := os.Stat(dest); err != nil {
				t.Fatalf("approved skill was not installed: %v", err)
			}
			status = agentCLI(t, e, caller, "GET", pending.StatusUrl, nil)
			decodeAgentResponse(t, status, &view)
			if view.Status != approvalExecuted || view.HTTPStatus != http.StatusOK {
				t.Fatalf("Agent did not receive execution result: %+v", view)
			}
			response = agentCLI(t, e, caller, "POST", "/api/skills/uninstall", map[string]any{"target": target, "name": "helper"})
			if response.Status != http.StatusAccepted {
				t.Fatalf("uninstall bypassed approval: %d %s", response.Status, response.Body)
			}
			if _, err := os.Stat(dest); err != nil {
				t.Fatalf("skill removed before uninstall approval: %v", err)
			}
			view = approveAgentResponse(t, e, response)
			if !strings.Contains(view.Summary, "版本备份和未应用预览") {
				t.Fatalf("uninstall approval does not name deletion scope: %+v", view)
			}
			if _, err := os.Stat(dest); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("approved uninstall did not remove the skill: %v", err)
			}
		})
	}
}

func TestAgentArgoCLIBatchInstallWaitsForUser(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	t.Setenv("LOOM_CLI_PATH", t.TempDir())
	config, err := providers.ConfigPath()
	if err != nil {
		t.Fatal(err)
	}
	write(t, config, `{"profiles":[{"name":"Claude","command":"/bin/true","engine":"claude"}]}`)
	caller := cliCaller{Run: "agent-argo-skill", Agent: true}
	preview := agentCLI(t, e, caller, "POST", "/api/skills/argo-cli/preview", map[string]any{})
	if preview.Status != http.StatusOK {
		t.Fatalf("preview: %d %s", preview.Status, preview.Body)
	}
	var batch struct{ Reviews []skills.Review }
	decodeAgentResponse(t, preview, &batch)
	if len(batch.Reviews) != 1 {
		t.Fatalf("reviews: %+v", batch.Reviews)
	}
	response := agentCLI(t, e, caller, "POST", "/api/skills/install", map[string]any{"reviews": []string{batch.Reviews[0].ID}})
	if response.Status != http.StatusAccepted {
		t.Fatalf("batch install bypassed approval: %d %s", response.Status, response.Body)
	}
	var pending struct{ ID, StatusUrl string }
	decodeAgentResponse(t, response, &pending)
	dest := filepath.Join(batch.Reviews[0].Target.Root, "argo-cli/SKILL.md")
	if _, err := os.Stat(dest); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("skill written before user approval: %v", err)
	}
	status := agentCLI(t, e, caller, "GET", pending.StatusUrl, nil)
	var view agentApprovalView
	decodeAgentResponse(t, status, &view)
	if !strings.Contains(view.Summary, "批量安装技能「argo-cli」到 1 个 CLI 技能目录") {
		t.Fatalf("batch approval summary: %+v", view)
	}
	approved := e.do("POST", "/api/agent-approvals/"+pending.ID+"/approve", nil, e.pageCookie(), origin("http://"+e.host))
	if approved.Code != http.StatusOK {
		t.Fatalf("approve: %d %s", approved.Code, approved.Body)
	}
	if _, err := os.Stat(dest); err != nil {
		t.Fatalf("approved batch skill was not installed: %v", err)
	}
}

func TestAgentWriteOwnWorkspaceBoundaryAndUserBypass(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	rootA, rootB := sessionRoot(t, e, "own-a"), sessionRoot(t, e, "own-b")
	var a, b wsView
	e.createProject("a", []string{rootA}, &a)
	e.createProject("b", []string{rootB}, &b)
	caller := cliCaller{Run: "agent-own", Workspace: a.ID, Agent: true}
	for _, suffix := range []string{"", "?ws=" + a.ID} {
		response := agentCLIRequest(t, e, caller, "PUT", "/api/workspaces/"+b.ID+"/notes"+suffix, map[string]string{"text": "cross workspace"}, "*")
		if response.Status != http.StatusForbidden {
			t.Fatalf("cross-workspace write %q = %d %s", suffix, response.Status, response.Body)
		}
	}
	if len(e.s.approvals.pending()) != 0 {
		t.Fatal("own-workspace refusal incorrectly created an approval")
	}
	response := agentCLIRequest(t, e, caller, "PUT", "/api/workspaces/"+a.ID+"/notes", map[string]string{"text": "own workspace"}, "*")
	if response.Status != http.StatusOK {
		t.Fatalf("own-workspace write = %d %s", response.Status, response.Body)
	}
	// The page's authenticated request has no cliCaller and keeps its existing
	// direct behavior even when an Agent could not write the same target.
	updated := e.do("PUT", "/api/workspaces/"+b.ID+"/notes", map[string]string{"text": "user direct"}, bearer, func(r *http.Request) { r.Header.Set("If-Match", "*") })
	if updated.Code != http.StatusOK {
		t.Fatalf("user direct write = %d %s", updated.Code, updated.Body)
	}
}

func TestAgentSessionDeleteApprovalRejectRestoreAndUserDirect(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	root := sessionRoot(t, e, "session-approval")
	ws := e.workspace(root)
	caller := cliCaller{Run: "agent-delete", Workspace: ws, Agent: true}
	path := writeClaudeSession(t, e.home, root, "delete-with-approval", "keep this", "approval")
	if err := e.s.sessions.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	var detail vaultDetails
	e.api("GET", "/api/sessions/delete-with-approval/details?engine=claude", nil, &detail)
	deleteBody := map[string]any{"engine": "claude", "source": detail.Source, "confirm": true}
	response := agentCLI(t, e, caller, "DELETE", "/api/sessions/delete-with-approval", deleteBody)
	if response.Status != http.StatusAccepted {
		t.Fatalf("delete bypassed approval: %d %s", response.Status, response.Body)
	}
	var pending struct{ ID, StatusUrl string }
	decodeAgentResponse(t, response, &pending)
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("session deleted before approval: %v", err)
	}
	if _, err := e.s.cliRequest(context.Background(), e.s.apiMux, argocli.Request{Method: "POST", Path: "/api/agent-approvals/" + pending.ID + "/approve"}, caller); err == nil {
		t.Fatal("Agent approved its own destructive request")
	}
	other := agentCLI(t, e, cliCaller{Run: "other-agent", Workspace: ws, Agent: true}, "GET", pending.StatusUrl, nil)
	if other.Status != http.StatusForbidden {
		t.Fatalf("another Agent read the approval: %d %s", other.Status, other.Body)
	}
	approved := e.do("POST", "/api/agent-approvals/"+pending.ID+"/approve", nil, e.pageCookie(), origin("http://"+e.host))
	if approved.Code != http.StatusOK {
		t.Fatalf("approve delete: %d %s", approved.Code, approved.Body)
	}
	var view agentApprovalView
	decodeAgentResponse(t, argocli.Response{Status: approved.Code, Body: approved.Body.Bytes()}, &view)
	if view.Status != approvalExecuted {
		t.Fatalf("delete result: %+v", view)
	}
	var deleted struct{ Trash string }
	decodeAgentResponse(t, argocli.Response{Status: view.HTTPStatus, Body: view.Result}, &deleted)
	if deleted.Trash == "" {
		t.Fatalf("delete did not return a trash receipt: %+v", view)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("native record was not moved: %v", err)
	}
	e.api("POST", "/api/sessions/trash/"+deleted.Trash+"/restore", nil, nil)
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("undo did not restore the session: %v", err)
	}

	response = agentCLI(t, e, caller, "DELETE", "/api/sessions/delete-with-approval", deleteBody)
	decodeAgentResponse(t, response, &pending)
	rejected := e.do("POST", "/api/agent-approvals/"+pending.ID+"/reject", nil, e.pageCookie(), origin("http://"+e.host))
	if rejected.Code != http.StatusOK {
		t.Fatalf("reject: %d %s", rejected.Code, rejected.Body)
	}
	status := agentCLI(t, e, caller, "GET", pending.StatusUrl, nil)
	decodeAgentResponse(t, status, &view)
	if view.Status != approvalRejected || view.Error == "" {
		t.Fatalf("rejection did not reach Agent: %+v", view)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("rejected delete changed the session: %v", err)
	}

	// A direct page delete does not create an approval and returns an undo token.
	direct := e.do("DELETE", "/api/sessions/delete-with-approval", deleteBody, bearer)
	if direct.Code != http.StatusOK || len(e.s.approvals.pending()) != 0 {
		t.Fatalf("direct user delete = %d %s", direct.Code, direct.Body)
	}
	decodeAgentResponse(t, argocli.Response{Status: direct.Code, Body: direct.Body.Bytes()}, &deleted)
	e.api("POST", "/api/sessions/trash/"+deleted.Trash+"/restore", nil, nil)
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("direct user delete could not be undone: %v", err)
	}
}

func TestAgentApprovalsReloadAfterTextPurge(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	caller := cliCaller{Run: "agent-purge", Workspace: "ws", Agent: true}
	response := agentCLI(t, e, caller, "PUT", "/api/network/proxy", map[string]string{"note": "topsecret"})
	if response.Status != http.StatusAccepted {
		t.Fatalf("create approval: %d %s", response.Status, response.Body)
	}
	var pending struct{ ID string }
	decodeAgentResponse(t, response, &pending)
	raw, err := os.ReadFile(e.s.approvals.path)
	if err != nil || !strings.Contains(string(raw), "topsecret") {
		t.Fatalf("approval fixture lacks request text: %v %s", err, raw)
	}
	redacted, changed := statefile.RedactStrings(raw, func(s string) string { return strings.ReplaceAll(s, "topsecret", "[已清理]") })
	if !changed {
		t.Fatal("approval request text was not redacted")
	}
	if err := os.WriteFile(e.s.approvals.path, redacted, 0600); err != nil {
		t.Fatal(err)
	}
	statefile.TextRewritten()
	item, err := e.s.approvals.get(pending.ID)
	if err != nil || strings.Contains(string(item.Body), "topsecret") {
		t.Fatalf("purge left the old request in memory: %+v, %v", item, err)
	}
	response = agentCLI(t, e, caller, "PUT", "/api/network/proxy", map[string]string{"note": "safe"})
	if response.Status != http.StatusAccepted {
		t.Fatalf("post-purge approval: %d %s", response.Status, response.Body)
	}
	raw, err = os.ReadFile(e.s.approvals.path)
	if err != nil || strings.Contains(string(raw), "topsecret") {
		t.Fatalf("a later save resurrected purged text: %v %s", err, raw)
	}
}
