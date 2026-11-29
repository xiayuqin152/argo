package server

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"loom/internal/quickcommands"
	"loom/internal/workspace"
)

func quickTestProject(t *testing.T, e *env, path string) string {
	t.Helper()
	var created struct {
		Project   workspace.Project   `json:"project"`
		Workspace workspace.Workspace `json:"workspace"`
	}
	e.api(http.MethodPost, "/api/projects", map[string]any{"name": "命令项目", "path": path}, &created)
	return created.Project.ID
}

func quickBody(projectID string, fields map[string]any) map[string]any {
	out := map[string]any{"scope": "global", "name": "命令", "kind": "shell", "command": "echo hi", "cwd": map[string]any{"kind": "project"}, "target": "current"}
	if projectID != "" {
		out["scope"], out["projectId"] = "project", projectID
	}
	for k, v := range fields {
		out[k] = v
	}
	return out
}

func TestQuickCommandsCRUDScopesAndOrder(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	a, b := e.repos()
	projectID := quickTestProject(t, e, a)

	var g quickcommands.Item
	e.api(http.MethodPost, "/api/quick-commands", quickBody("", map[string]any{"name": "全局命令"}), &g)
	var p quickcommands.Item
	e.api(http.MethodPost, "/api/quick-commands", quickBody(projectID, map[string]any{"name": "项目命令"}), &p)
	if g.ID == "" || p.ID == "" || g.ID == p.ID {
		t.Fatalf("ids: %+v %+v", g, p)
	}
	if g.AppendEnter != true || g.Target != "current" || g.CWD.Kind != "project" {
		t.Fatalf("defaults: %+v", g)
	}

	var list struct {
		Global  []quickcommands.Item `json:"global"`
		Project []quickcommands.Item `json:"project"`
	}
	e.api(http.MethodGet, "/api/quick-commands?projectId="+projectID, nil, &list)
	if len(list.Global) != 1 || len(list.Project) != 1 || list.Global[0].Name != "全局命令" || list.Project[0].Name != "项目命令" {
		t.Fatalf("list: %+v", list)
	}
	e.api(http.MethodGet, "/api/quick-commands", nil, &list)
	if len(list.Global) != 1 || len(list.Project) != 0 {
		t.Fatalf("global-only list: %+v", list)
	}

	// Update keeps the position and can move the item into a project scope.
	var second quickcommands.Item
	e.api(http.MethodPost, "/api/quick-commands", quickBody("", map[string]any{"name": "第二条"}), &second)
	var updated quickcommands.Item
	e.api(http.MethodPut, "/api/quick-commands/"+g.ID, map[string]any{"name": "全局命令改名", "appendEnter": false}, &updated)
	if updated.ID != g.ID || updated.Name != "全局命令改名" || updated.AppendEnter != false {
		t.Fatalf("update: %+v", updated)
	}
	var moved quickcommands.Item
	e.api(http.MethodPut, "/api/quick-commands/"+g.ID, map[string]any{"scope": "project", "projectId": projectID}, &moved)
	if moved.ID != g.ID {
		t.Fatalf("move changed id: %+v", moved)
	}
	e.api(http.MethodGet, "/api/quick-commands?projectId="+projectID, nil, &list)
	if len(list.Global) != 1 || len(list.Project) != 2 || list.Project[0].ID != p.ID || list.Project[1].ID != g.ID {
		t.Fatalf("after move: %+v", list)
	}

	// Reorder must list exactly the current ids.
	e.api(http.MethodPut, "/api/quick-commands/order", map[string]any{"scope": "project", "projectId": projectID, "ids": []string{g.ID, p.ID}}, nil)
	e.api(http.MethodGet, "/api/quick-commands?projectId="+projectID, nil, &list)
	if list.Project[0].ID != g.ID || list.Project[1].ID != p.ID {
		t.Fatalf("reorder: %+v", list.Project)
	}
	if w := e.do(http.MethodPut, "/api/quick-commands/order", map[string]any{"scope": "project", "projectId": projectID, "ids": []string{g.ID}}, bearer); w.Code != http.StatusBadRequest {
		t.Fatalf("short reorder: %d %s", w.Code, w.Body)
	}

	e.api(http.MethodDelete, "/api/quick-commands/"+p.ID, nil, nil)
	if w := e.do(http.MethodDelete, "/api/quick-commands/"+p.ID, nil, bearer); w.Code != http.StatusNotFound {
		t.Fatalf("delete twice: %d %s", w.Code, w.Body)
	}
	_ = b
}

func TestQuickCommandDirectoryAndErrorCodes(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	root, outside := e.repos()
	nested := filepath.Join(root, "src")
	if err := os.MkdirAll(nested, 0755); err != nil {
		t.Fatal(err)
	}
	projectID := quickTestProject(t, e, root)

	var ok quickcommands.Item
	e.api(http.MethodPost, "/api/quick-commands", quickBody(projectID, map[string]any{"cwd": map[string]any{"kind": "path", "path": nested}}), &ok)
	if ok.CWD.Path != nested {
		t.Fatalf("nested cwd: %+v", ok.CWD)
	}
	for _, path := range []string{outside, filepath.Join(root, "missing"), "relative/path"} {
		w := e.do(http.MethodPost, "/api/quick-commands", quickBody(projectID, map[string]any{"cwd": map[string]any{"kind": "path", "path": path}}), bearer)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("cwd %q: %d %s", path, w.Code, w.Body)
		}
	}
	// A symlink inside the Project still may not resolve outside its roots.
	link := filepath.Join(root, "escape")
	if err := os.Symlink(outside, link); err == nil {
		w := e.do(http.MethodPost, "/api/quick-commands", quickBody(projectID, map[string]any{"cwd": map[string]any{"kind": "path", "path": link}}), bearer)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("symlink escape: %d %s", w.Code, w.Body)
		}
	}

	// Global commands have no project boundary to enforce; a concrete
	// directory must still exist and be absolute.
	var global quickcommands.Item
	e.api(http.MethodPost, "/api/quick-commands", quickBody("", map[string]any{"cwd": map[string]any{"kind": "path", "path": outside}}), &global)
	if w := e.do(http.MethodPost, "/api/quick-commands", quickBody("", map[string]any{"cwd": map[string]any{"kind": "path", "path": "nope"}}), bearer); w.Code != http.StatusBadRequest {
		t.Fatalf("global relative: %d %s", w.Code, w.Body)
	}

	for _, tc := range []struct {
		name string
		body any
	}{
		{"missing name", quickBody(projectID, map[string]any{"name": ""})},
		{"bad kind", quickBody(projectID, map[string]any{"kind": "magic"})},
		{"bad target", quickBody(projectID, map[string]any{"target": "elsewhere"})},
		{"no command", quickBody(projectID, map[string]any{"command": "  "})},
		{"bad cwd kind", quickBody(projectID, map[string]any{"cwd": map[string]any{"kind": "nowhere"}})},
	} {
		w := e.do(http.MethodPost, "/api/quick-commands", tc.body, bearer)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("%s: %d %s", tc.name, w.Code, w.Body)
		}
	}
	if w := e.do(http.MethodPost, "/api/quick-commands", quickBody("missing-project", nil), bearer); w.Code != http.StatusNotFound {
		t.Fatalf("unknown project: %d %s", w.Code, w.Body)
	}
	if w := e.do(http.MethodGet, "/api/quick-commands?projectId=missing-project", nil, bearer); w.Code != http.StatusNotFound {
		t.Fatalf("unknown project get: %d %s", w.Code, w.Body)
	}
	if w := e.do(http.MethodPut, "/api/quick-commands/nope", map[string]any{"name": "x"}, bearer); w.Code != http.StatusNotFound {
		t.Fatalf("unknown update: %d %s", w.Code, w.Body)
	}
	if w := e.do(http.MethodPost, "/api/quick-commands", "not an object", bearer); w.Code != http.StatusBadRequest {
		t.Fatalf("bad JSON: %d %s", w.Code, w.Body)
	}
}

func TestQuickCommandAgentValidation(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	root, _ := e.repos()
	projectID := quickTestProject(t, e, root)
	cfg := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom", "config.json")
	if err := os.MkdirAll(filepath.Dir(cfg), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg, []byte(`{"profiles":[{"name":"Fixture CLI","engine":"other","command":"/bin/sh"}]}`), 0600); err != nil {
		t.Fatal(err)
	}

	agentBody := func(fields map[string]any) map[string]any {
		body := quickBody(projectID, map[string]any{"kind": "agent", "cli": "Fixture CLI", "prompt": "start here", "cwd": map[string]any{"kind": "project"}})
		delete(body, "target")
		for k, v := range fields {
			body[k] = v
		}
		return body
	}
	var created quickcommands.Item
	e.api(http.MethodPost, "/api/quick-commands", agentBody(nil), &created)
	if created.Target != "new" || created.CLI != "Fixture CLI" || created.Prompt != "start here" || created.Command != "" || created.AppendEnter {
		t.Fatalf("agent item: %+v", created)
	}
	if w := e.do(http.MethodPost, "/api/quick-commands", agentBody(map[string]any{"cli": "No Such CLI"}), bearer); w.Code != http.StatusBadRequest {
		t.Fatalf("unknown CLI: %d %s", w.Code, w.Body)
	}
	if w := e.do(http.MethodPost, "/api/quick-commands", agentBody(map[string]any{"target": "current"}), bearer); w.Code != http.StatusBadRequest {
		t.Fatalf("agent current target: %d %s", w.Code, w.Body)
	}
	// A recipe's {var} names are validated at save time: a typo is 400, a
	// whitelisted template is stored as-is and rendered only at launch.
	if w := e.do(http.MethodPost, "/api/quick-commands", agentBody(map[string]any{"prompt": "看 {unknown}"}), bearer); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "未知配方变量") {
		t.Fatalf("unknown recipe var: %d %s", w.Code, w.Body)
	}
	var recipe quickcommands.Item
	e.api(http.MethodPost, "/api/quick-commands", agentBody(map[string]any{"prompt": "修 {branch} 上的问题，参考 {file}"}), &recipe)
	if recipe.Prompt != "修 {branch} 上的问题，参考 {file}" {
		t.Fatalf("recipe stored: %+v", recipe)
	}
	// Switching an existing shell item to an Agent keeps the id and drops the
	// shell-only fields.
	var moved quickcommands.Item
	e.api(http.MethodPut, "/api/quick-commands/"+created.ID, map[string]any{"kind": "shell", "command": "echo back"}, &moved)
	if moved.Kind != "shell" || moved.Command != "echo back" || moved.CLI != "" || moved.Prompt != "" || moved.Target != "current" {
		t.Fatalf("kind switch: %+v", moved)
	}
}

func TestQuickCommandMessageValidation(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	msg := func(fields map[string]any) map[string]any {
		body := quickBody("", map[string]any{"kind": "message", "text": "先跑相关单测\n贴出结果再下结论", "command": "rm -rf x", "cli": "Claude Code"})
		delete(body, "target")
		for k, v := range fields {
			body[k] = v
		}
		return body
	}
	var created quickcommands.Item
	e.api(http.MethodPost, "/api/quick-commands", msg(nil), &created)
	if created.Kind != "message" || created.Text != "先跑相关单测\n贴出结果再下结论" || created.Target != "current" || created.Command != "" || created.CLI != "" || created.AppendEnter {
		t.Fatalf("message item: %+v", created)
	}
	for name, fields := range map[string]map[string]any{
		"empty":   {"text": "  \n"},
		"new":     {"target": "new"},
		"control": {"text": "a\x1b[201~b"},
		"long":    {"text": strings.Repeat("x", 64<<10+1)},
	} {
		if w := e.do(http.MethodPost, "/api/quick-commands", msg(fields), bearer); w.Code != http.StatusBadRequest {
			t.Fatalf("%s: %d %s", name, w.Code, w.Body)
		}
	}
	// Switching kinds drops the message text.
	var moved quickcommands.Item
	e.api(http.MethodPut, "/api/quick-commands/"+created.ID, map[string]any{"kind": "shell", "command": "echo back"}, &moved)
	if moved.Kind != "shell" || moved.Text != "" || moved.Command != "echo back" {
		t.Fatalf("kind switch: %+v", moved)
	}
}

func TestQuickCommandRestore(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	var a, b, c quickcommands.Item
	e.api(http.MethodPost, "/api/quick-commands", quickBody("", map[string]any{"name": "a"}), &a)
	e.api(http.MethodPost, "/api/quick-commands", quickBody("", map[string]any{"name": "b", "command": "go test ./... *?["}), &b)
	e.api(http.MethodPost, "/api/quick-commands", quickBody("", map[string]any{"name": "c"}), &c)
	e.api(http.MethodDelete, "/api/quick-commands/"+b.ID, nil, nil)
	restore := func(fields map[string]any) map[string]any {
		body := quickBody("", map[string]any{"id": b.ID, "index": 1, "name": "b", "command": b.Command})
		for k, v := range fields {
			body[k] = v
		}
		return body
	}
	var back quickcommands.Item
	e.api(http.MethodPost, "/api/quick-commands/restore", restore(nil), &back)
	var list struct{ Global []quickcommands.Item }
	e.api(http.MethodGet, "/api/quick-commands", nil, &list)
	if back.ID != b.ID || len(list.Global) != 3 || list.Global[1].ID != b.ID || list.Global[1].Command != b.Command {
		t.Fatalf("restored: %+v %+v", back, list.Global)
	}
	for name, want := range map[string]struct {
		fields map[string]any
		code   int
	}{
		"twice":   {nil, http.StatusConflict},
		"bad id":  {map[string]any{"id": "../x"}, http.StatusBadRequest},
		"invalid": {map[string]any{"id": "0123456789abcdef", "command": ""}, http.StatusBadRequest},
	} {
		if w := e.do(http.MethodPost, "/api/quick-commands/restore", restore(want.fields), bearer); w.Code != want.code {
			t.Fatalf("%s: %d %s", name, w.Code, w.Body)
		}
	}
}
