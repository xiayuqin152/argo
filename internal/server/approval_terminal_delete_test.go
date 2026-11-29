package server

import (
	"encoding/json"
	"net/http"
	"testing"

	"loom/internal/ptyd"
)

// A DELETE /api/terminals/{id} held behind an Agent approval must still
// succeed when the terminal is removed before the user decides: DELETE is
// idempotent and the requested end state already holds. Before the fix the
// replay hit ptyd's "terminal not found" (HTTP 404) and the approval was
// audited as 执行失败 right after 已批准.
func TestApprovedTerminalDeleteIsIdempotent(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	root := sessionRoot(t, e, "approval-delete")
	ws := e.workspace(root)
	target := readTerm(t, e, ws, "exec sleep 60")
	caller := cliCaller{Run: "approval-delete-lead", Workspace: ws, Agent: true}

	// The Agent's destructive call is held for approval, nothing is deleted.
	pending := agentCLI(t, e, caller, http.MethodDelete, "/api/terminals/"+target, nil)
	if pending.Status != http.StatusAccepted {
		t.Fatalf("terminal delete was not held for approval: %d %s", pending.Status, pending.Body)
	}
	var receipt struct{ ID string }
	decodeAgentResponse(t, pending, &receipt)
	if terms, err := e.s.PTY.List(); err != nil || len(terms) != 1 {
		t.Fatalf("approval must not delete before decision: %+v %v", terms, err)
	}

	// The terminal goes away through the ordinary user path while the approval
	// is still pending (tab close, workspace delete, ptyd restart cleanup).
	w := e.do(http.MethodDelete, "/api/terminals/"+target, nil, e.pageCookie(), origin("http://"+e.host))
	if w.Code != http.StatusOK {
		t.Fatalf("first delete: %d %s", w.Code, w.Body)
	}
	if _, err := e.s.PTY.Get(target); !ptyd.NotFound(err) {
		t.Fatalf("terminal should be gone from ptyd, got err=%v", err)
	}

	// Approving the stored request now succeeds instead of recording failure.
	approved := e.do(http.MethodPost, "/api/agent-approvals/"+receipt.ID+"/approve", nil, e.pageCookie(), origin("http://"+e.host))
	if approved.Code != http.StatusOK {
		t.Fatalf("approve: %d %s", approved.Code, approved.Body)
	}
	var view agentApprovalView
	if err := json.Unmarshal(approved.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	if view.Status != approvalExecuted || view.HTTPStatus != http.StatusOK {
		t.Fatalf("idempotent replay must execute: status=%s http=%d error=%q", view.Status, view.HTTPStatus, view.Error)
	}

	// The bare HTTP route is idempotent too: a second DELETE of the same
	// already-missing id answers 200 rather than 404.
	again := e.do(http.MethodDelete, "/api/terminals/"+target, nil, e.pageCookie(), origin("http://"+e.host))
	if again.Code != http.StatusOK {
		t.Fatalf("repeat delete of missing terminal: %d %s", again.Code, again.Body)
	}
}

// The normal approval chain still executes a live terminal delete end to end,
// including the browser-hub cleanup callback, and records the 200 result.
func TestApprovedTerminalDeleteLiveTerminal(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	root := sessionRoot(t, e, "approval-delete-live")
	ws := e.workspace(root)
	target := readTerm(t, e, ws, "exec sleep 60")
	caller := cliCaller{Run: "approval-delete-live-lead", Workspace: ws, Agent: true}

	closedWS, closedID := "", ""
	e.s.OnTerminalClosed = func(gotWS, gotTerminal string) {
		closedWS, closedID = gotWS, gotTerminal
	}
	t.Cleanup(func() { e.s.OnTerminalClosed = nil })

	pending := agentCLI(t, e, caller, http.MethodDelete, "/api/terminals/"+target, nil)
	view := approveAgentResponse(t, e, pending)
	if view.Status != approvalExecuted || view.HTTPStatus != http.StatusOK {
		t.Fatalf("live delete must execute: %+v", view)
	}
	if closedWS != ws || closedID != target {
		t.Fatalf("browser cleanup callback not fired: ws=%q id=%q", closedWS, closedID)
	}
	if _, err := e.s.PTY.Get(target); !ptyd.NotFound(err) {
		t.Fatalf("terminal still present after approved delete: %v", err)
	}
}
