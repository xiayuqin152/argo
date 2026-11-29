package main

import (
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestArgoCLIWorkspaceStatusIsReadOnly(t *testing.T) {
	e := newE2E(t)
	e.startDaemon()
	token, err := e.loomd("token")
	if err != nil {
		t.Fatalf("token: %v %s", err, token)
	}
	e.token = strings.TrimSpace(token)
	alias := filepath.Join(filepath.Dir(e.bin), "argo-cli")
	if err := os.Symlink(e.bin, alias); err != nil {
		t.Fatal(err)
	}
	call := func(args ...string) (string, error) {
		t.Helper()
		cmd := exec.Command(alias, args...)
		cmd.Env = e.env
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	var created struct {
		Workspace struct {
			ID string `json:"id"`
		} `json:"workspace"`
	}
	root := filepath.Join(e.base, "status-project")
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	if code := e.api(http.MethodPost, "/api/projects", map[string]any{"name": "status", "path": root}, &created); code != http.StatusOK {
		t.Fatalf("create project: %d", code)
	}
	id := created.Workspace.ID
	if code := e.api(http.MethodPut, "/api/workspaces/"+id+"/status", map[string]any{"status": "in-review"}, nil); code != http.StatusOK {
		t.Fatalf("set status through the user API: %d", code)
	}
	for _, args := range [][]string{{"workspace", "status", "get", id}, {"workspace", "show", id}} {
		out, err := call(args...)
		if err != nil {
			t.Fatalf("%v: %v %s", args, err, out)
		}
		var view struct {
			ID     string `json:"id"`
			Status string `json:"status"`
		}
		if err := json.Unmarshal([]byte(out), &view); err != nil || view.ID != id || view.Status != "in-review" {
			t.Fatalf("%v: %+v, %v, raw %s", args, view, err, out)
		}
	}
	out, err := call("api", "PUT", "/api/workspaces/"+id+"/status", "--data", `{"status":"completed"}`)
	if err == nil || !strings.Contains(out, "不在 argo-cli 的 JSON 接口列表中") {
		t.Fatalf("CLI manual-status write: %v %s", err, out)
	}
	out, err = call("workspace", "status", "set", id, "--status", "completed")
	if err == nil || !strings.Contains(out, "未知命令 workspace status \"set\"") || !strings.Contains(out, "你是不是想用") {
		t.Fatalf("CLI status setter exists: %v %s", err, out)
	}
	var list []struct {
		ID     string `json:"id"`
		Status string `json:"status"`
	}
	if code := e.api(http.MethodGet, "/api/workspaces", nil, &list); code != http.StatusOK || len(list) != 1 || list[0].Status != "in-review" {
		t.Fatalf("failed CLI writes changed status: %d %+v", code, list)
	}
	var schema struct {
		Commands []struct {
			Command string `json:"command"`
		} `json:"commands"`
	}
	out, err = call("agent-context", "--group", "workspace")
	if err != nil {
		t.Fatalf("agent-context: %v %s", err, out)
	}
	if err := json.Unmarshal([]byte(out), &schema); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, cmd := range schema.Commands {
		found = found || cmd.Command == "workspace status get"
	}
	if !found {
		t.Fatalf("workspace status get missing from schema: %s", out)
	}
	if strings.Contains(out, "workspace status set") {
		t.Fatalf("read-only status advertised a setter: %s", out)
	}
}
