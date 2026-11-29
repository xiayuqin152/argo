package server

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"loom/internal/argocli"
)

func TestWorkspaceStatusAPI(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	repo, _ := e.repos()
	var ws wsView
	e.createProject("人工状态", []string{repo}, &ws)
	if ws.Status != "" {
		t.Fatalf("new workspace status = %q", ws.Status)
	}
	statusURL := "/api/workspaces/" + ws.ID + "/status"
	for _, status := range []string{"todo", "in-progress", "in-review", "completed", ""} {
		e.api(http.MethodPut, statusURL, map[string]any{"status": status}, &ws)
		if ws.Status != status {
			t.Fatalf("PUT status %q: %+v", status, ws)
		}
		var list []wsView
		e.api(http.MethodGet, "/api/workspaces", nil, &list)
		if len(list) != 1 || list[0].Status != status {
			t.Fatalf("list after %q: %+v", status, list)
		}
	}
	for _, tc := range []struct {
		body map[string]any
		want string
	}{
		{map[string]any{}, "需要人工状态"},
		{map[string]any{"status": "done"}, "人工状态"},
		{map[string]any{"status": "working"}, "人工状态"},
		{map[string]any{"status": "todo", "unknown": true}, "不支持的字段"},
	} {
		if w := e.do(http.MethodPut, statusURL, tc.body, bearer); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), tc.want) {
			t.Fatalf("PUT %v: %d %s", tc.body, w.Code, w.Body)
		}
	}
	if w := e.do(http.MethodPut, "/api/workspaces/missing/status", map[string]any{"status": "todo"}, bearer); w.Code != http.StatusNotFound {
		t.Fatalf("unknown workspace: %d %s", w.Code, w.Body)
	}
	e.api(http.MethodPut, statusURL, map[string]any{"status": "in-review"}, &ws)
	name := "状态与改名独立"
	e.api(http.MethodPut, "/api/workspaces/"+ws.ID, map[string]any{"name": name}, &ws)
	if ws.Status != "in-review" {
		t.Fatalf("rename changed manual status: %+v", ws)
	}
	stored, err := os.ReadFile(filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom", "workspaces.json"))
	if err != nil {
		t.Fatal(err)
	}
	var disk struct {
		Version    int `json:"version"`
		Workspaces []struct {
			ID     string `json:"id"`
			Status string `json:"status"`
		} `json:"workspaces"`
	}
	if err := json.Unmarshal(stored, &disk); err != nil || disk.Version != 5 || len(disk.Workspaces) != 1 || disk.Workspaces[0].Status != "in-review" {
		t.Fatalf("workspaces.json: %s (%v)", stored, err)
	}

	// The human write is not admitted to argo-cli's daemon-token JSON transport.
	// Its read side is the ordinary workspace list/show used by status get.
	if _, err := e.s.cliRequest(t.Context(), e.s.apiMux, argocli.Request{Method: http.MethodPut, Path: statusURL, Body: []byte(`{"status":"completed"}`)}, cliCaller{Run: "status-agent", Workspace: ws.ID, Agent: true}); err == nil {
		t.Fatal("Agent-capable CLI transport admitted a manual-status write")
	}
	out, err := e.s.cliRequest(t.Context(), e.s.apiMux, argocli.Request{Method: http.MethodGet, Path: "/api/workspaces"}, cliCaller{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out.Body), `"status":"in-review"`) {
		t.Fatalf("CLI workspace list lost manual status: %s", out.Body)
	}
}
