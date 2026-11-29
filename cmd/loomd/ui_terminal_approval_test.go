package main

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"loom/internal/control"
	"loom/internal/uibus"
)

// Only the private control socket is used here. Server integration tests
// separately verify that its pending receipt precedes all UI events and PTYs.
func TestUITerminalApprovalReceipt(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("XDG_STATE_HOME", filepath.Join(t.TempDir(), "state"))
	for _, key := range []string{"LOOM_RUN_ID", "LOOM_TERMINAL_ID", "LOOM_TASK_ID"} {
		t.Setenv(key, "")
	}
	c := control.NewServer()
	c.Handle("ui.terminal.new", func(_ context.Context, req control.Request) (any, error) {
		var p uibus.TerminalParams
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return nil, err
		}
		if p.Title == "fail" {
			return nil, control.Disconnected("private fixture")
		}
		if p.Title != "requested" || !p.Focus || !filepath.IsAbs(p.Cwd) {
			t.Errorf("UI new arguments changed: %+v", p)
		}
		return map[string]any{
			"pending": true, "id": "private-approval", "status": "pending",
			"statusUrl":     "/api/agent-approvals/private-approval",
			"message":       "已提交给用户确认，id=private-approval",
			"feedbackError": "private fixture: originating session unavailable",
		}, nil
	})
	socket, err := control.SocketPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Listen(socket); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	args := []string{"terminal", "new", "--title", "requested", "--focus"}
	code, out, stderr := runUI(append(args, "--json")...)
	var pending struct {
		Pending                        bool
		ID, Status, StatusURL, Message string
		FeedbackError                  string
	}
	if code != 0 || json.Unmarshal([]byte(out), &pending) != nil || !pending.Pending || pending.ID != "private-approval" || pending.Status != "pending" || pending.StatusURL != "/api/agent-approvals/private-approval" || pending.Message == "" || pending.FeedbackError == "" {
		t.Fatalf("CLI dropped approval receipt fields: %d %s %s", code, out, stderr)
	}
	code, out, stderr = runUI(args...)
	if code != 0 || strings.TrimSpace(out) != pending.Message || strings.Contains(out, "已在 Argo 中执行") {
		t.Fatalf("CLI claimed execution before approval: %d %s %s", code, out, stderr)
	}
	if code, _, stderr := runUI("terminal", "new", "--title", "fail"); code != control.CodeDisconnected || !strings.Contains(stderr, "private fixture") {
		t.Fatalf("CLI lost control error: %d %s", code, stderr)
	}
}
