package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"loom/internal/argocli"
	"loom/internal/control"
)

// TestArgoCLIRecipe drives `argo-cli recipe list|run` against a private
// daemon: a recipe's {branch}/{workspace} variables render from the real
// workspace before POST /api/agents starts the Agent, while {file},
// {selection} and an unavailable {mr} fail with the missing names instead of
// launching with a blank fill. Nothing is injected into a running session.
func TestArgoCLIRecipe(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and runs the binary")
	}
	e := newE2E(t)
	home := filepath.Join(e.base, "home")
	root := filepath.Join(home, "recipe-repo")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "-c", "user.email=t@example.com", "-c", "user.name=t",
		"init", "-q", "-b", "feature/recipe", root).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, out)
	}
	// The fake Agent prints Codex's prompt glyph so loomd's readiness check
	// fires and the opening prompt is delivered, then logs every pasted line.
	agentLog := filepath.Join(home, "recipe-agent.log")
	script := "#!/bin/sh\n" +
		"sleep 0.3\n" +
		"printf '› '\n" +
		"while IFS= read -r line; do\n  printf '%s\\n' \"$line\" >> " + shellQuote(agentLog) + "\ndone\n"
	fake := filepath.Join(e.base, "bin", "recipe-agent")
	if err := os.WriteFile(fake, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(e.base, "config", "loom", "config.json")
	if err := os.MkdirAll(filepath.Dir(cfg), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg, []byte(`{"gateway":{"listen":"127.0.0.1:0"},"ext":false,"profiles":[{"name":"Recipe Agent","engine":"codex","command":`+strconv.Quote(fake)+`}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	e.startDaemon()
	out, err := e.loomd("token")
	if err != nil {
		t.Fatal(err)
	}
	e.token = strings.TrimSpace(out)

	var ws struct {
		Project   struct{ ID string } `json:"project"`
		Workspace struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"workspace"`
	}
	if c := e.api(http.MethodPost, "/api/projects", map[string]any{"name": "配方项目", "path": root}, &ws); c != http.StatusOK {
		t.Fatalf("project: %d", c)
	}
	cli := newArgoCLIE2E(e, ws.Workspace.ID, root)
	call := cli.approvedCall
	createRecipe := func(name, prompt string) string {
		t.Helper()
		var item struct {
			ID string `json:"id"`
		}
		body := map[string]any{"scope": "global", "name": name, "kind": "agent", "cli": "Recipe Agent",
			"prompt": prompt, "cwd": map[string]any{"kind": "project"}, "target": "new"}
		if c := e.api(http.MethodPost, "/api/quick-commands", body, &item); c != http.StatusOK || item.ID == "" {
			t.Fatalf("create recipe %s: %d", name, c)
		}
		return item.ID
	}
	fullID := createRecipe("修分支", "在工作区 {workspace} 修 {branch} 上的问题")
	createRecipe("要文件", "打开 {file} 看看 {selection}")
	createRecipe("要 MR", "评审 {mr}")

	// list --json exposes only agent items with their parsed variables.
	raw, err := call("recipe", "list", "--workspace", ws.Workspace.ID, "--json")
	if err != nil {
		t.Fatalf("list json: %v %s", err, raw)
	}
	var rows []struct {
		ID   string   `json:"id"`
		Name string   `json:"name"`
		CLI  string   `json:"cli"`
		Vars []string `json:"vars"`
	}
	if err := json.Unmarshal([]byte(raw), &rows); err != nil || len(rows) != 3 {
		t.Fatalf("list rows: %d %v %s", len(rows), err, raw)
	}
	first := rows[0]
	if first.ID != fullID || first.CLI != "Recipe Agent" || len(first.Vars) != 2 {
		t.Fatalf("full recipe row: %+v", first)
	}
	if text, err := call("recipe", "list", "--workspace", ws.Workspace.ID); err != nil || !strings.Contains(text, "修分支") || !strings.Contains(text, "变量: workspace, branch") {
		t.Fatalf("list text: %v %s", err, text)
	}

	// run by id: the rendered prompt reaches the new Agent through the
	// existing first-message path; no {var} token survives. The human-readable
	// reply names the created terminal so the test can close it.
	mark := "RC" + time.Now().Format("150405")
	e.api(http.MethodPut, "/api/quick-commands/"+fullID, map[string]any{
		"prompt": "在工作区 {workspace} 修 {branch} 上的问题 " + mark,
	}, nil)
	runOut, err := call("recipe", "run", fullID, "--workspace", ws.Workspace.ID)
	if err != nil || !strings.Contains(runOut, "已启动") {
		t.Fatalf("run by id: %v %s", err, runOut)
	}
	waitFor(t, agentLog, func(s string) bool {
		return strings.Contains(s, "feature/recipe") && strings.Contains(s, ws.Workspace.Name) && strings.Contains(s, mark) && !strings.Contains(s, "{branch}") && !strings.Contains(s, "{workspace}")
	}, "rendered prompt reached the Agent")
	var idList []struct {
		ID string `json:"id"`
	}
	if c := e.api(http.MethodGet, "/api/terminals?ws="+ws.Workspace.ID, nil, &idList); c != http.StatusOK || len(idList) != 2 {
		t.Fatalf("terminals after run: %d %+v", c, idList)
	}
	created := ""
	for _, item := range idList {
		if item.ID != cli.terminal {
			created = item.ID
		}
	}
	if created == "" {
		t.Fatal("recipe did not create a terminal")
	}
	if _, err := call("terminal", "close", created); err != nil {
		t.Fatalf("close: %v", err)
	}

	// run by unique name takes the same launch path; --json returns the
	// terminal view like every other JSON command.
	nameOut, err := call("recipe", "run", "修分支", "--workspace", ws.Workspace.ID, "--json")
	if err != nil {
		t.Fatalf("run by name: %v %s", err, nameOut)
	}
	var byName struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal([]byte(nameOut), &byName); err != nil || byName.ID == "" {
		t.Fatalf("name run reply: %s %v", nameOut, err)
	}
	waitFor(t, agentLog, func(s string) bool { return strings.Contains(s, "feature/recipe") }, "name run rendered the branch")
	if _, err := call("terminal", "close", byName.ID); err != nil {
		t.Fatalf("close: %v", err)
	}

	// Variables the shell cannot know fail loudly and start no Agent.
	for name, want := range map[string]string{
		"要文件":  "{file}",
		"要 MR": "{mr}",
	} {
		out, err := call("recipe", "run", name, "--workspace", ws.Workspace.ID)
		if err == nil || !strings.Contains(out, "配方变量缺失") || !strings.Contains(out, want) {
			t.Fatalf("missing %s should fail naming it: %v %s", want, err, out)
		}
	}
	if out, err := call("recipe", "run", "不存在的配方", "--workspace", ws.Workspace.ID); err == nil || !strings.Contains(out, "没有名为") {
		t.Fatalf("unknown recipe: %v %s", err, out)
	}
	if code := e.api(http.MethodGet, "/api/terminals?ws="+ws.Workspace.ID, nil, &idList); code != http.StatusOK || len(idList) != 1 || idList[0].ID != cli.terminal {
		t.Fatalf("invalid recipes started an Agent: %d %+v", code, idList)
	}

	// The custom parser is part of the machine-readable schema and help.
	schema, err := call("agent-context", "--group", "recipe")
	if err != nil || !strings.Contains(schema, "recipe list") || !strings.Contains(schema, "recipe run") {
		t.Fatalf("schema: %v %s", err, schema)
	}
	if help, err := call("recipe", "--help"); err != nil || !strings.Contains(help, "argo-cli recipe run") {
		t.Fatalf("help: %v %s", err, help)
	}
}

func TestArgoCLIRecipeListResolvesBoundWorkspace(t *testing.T) {
	setup := func(t *testing.T, onContext func() (any, error), onRequest func(argocli.Request) (argocli.Response, error)) {
		t.Helper()
		dir, err := os.MkdirTemp("", "rcp")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.RemoveAll(dir) })
		t.Setenv("XDG_STATE_HOME", dir)
		for _, key := range []string{"LOOM_RUN_ID", "LOOM_TERMINAL_ID", "LOOM_TASK_ID"} {
			t.Setenv(key, "")
		}
		srv := control.NewServer()
		srv.Handle("cli.context", func(context.Context, control.Request) (any, error) {
			return onContext()
		})
		srv.Handle("cli.request", func(_ context.Context, req control.Request) (any, error) {
			var p argocli.Request
			if err := json.Unmarshal(req.Params, &p); err != nil {
				return nil, err
			}
			return onRequest(p)
		})
		sock, err := control.SocketPath()
		if err != nil {
			t.Fatal(err)
		}
		if err := srv.Listen(sock); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { srv.Close() })
	}

	t.Run("bound session without --workspace includes project recipes before global", func(t *testing.T) {
		ctxCalls := 0
		var reqPaths []string
		setup(t,
			func() (any, error) {
				ctxCalls++
				return map[string]any{"workspace": "ws-1"}, nil
			},
			func(p argocli.Request) (argocli.Response, error) {
				reqPaths = append(reqPaths, p.Path)
				switch p.Path {
				case "/api/workspaces":
					return argocli.Response{
						Status: http.StatusOK,
						Body:   json.RawMessage(`[{"id":"ws-1","projectId":"proj/a+b","name":"Work","path":"/tmp/work"}]`),
					}, nil
				case "/api/quick-commands?projectId=proj%2Fa%2Bb":
					return argocli.Response{
						Status: http.StatusOK,
						Body: json.RawMessage(`{
							"global":[
								{"id":"g1","name":"Global Recipe","kind":"agent","cli":"Codex","prompt":"check {workspace}"},
								{"id":"g-shell","name":"Shell Only","kind":"shell","command":"ls"}
							],
							"project":[
								{"id":"p1","name":"Project Recipe","kind":"agent","cli":"Claude","prompt":"fix {branch}"}
							]
						}`),
					}, nil
				default:
					return argocli.Response{Status: http.StatusNotFound, Body: json.RawMessage(`{"error":"unexpected path"}`)}, nil
				}
			},
		)

		var out, errb strings.Builder
		if err := argoCLI([]string{"recipe", "list", "--json"}, nil, &out, &errb); err != nil {
			t.Fatalf("recipe list --json: %v (stderr: %s)", err, errb.String())
		}
		if ctxCalls != 1 {
			t.Fatalf("cli.context calls = %d, want 1", ctxCalls)
		}
		wantPaths := []string{"/api/workspaces", "/api/quick-commands?projectId=proj%2Fa%2Bb"}
		if strings.Join(reqPaths, "|") != strings.Join(wantPaths, "|") {
			t.Fatalf("request paths = %v, want %v", reqPaths, wantPaths)
		}
		var rows []struct {
			ID    string `json:"id"`
			Scope string `json:"scope"`
		}
		if err := json.Unmarshal([]byte(out.String()), &rows); err != nil {
			t.Fatalf("decode json %q: %v", out.String(), err)
		}
		if len(rows) != 2 || rows[0].ID != "p1" || rows[0].Scope != "project" || rows[1].ID != "g1" || rows[1].Scope != "global" {
			t.Fatalf("rows = %+v, want [p1/project, g1/global]", rows)
		}
	})

	t.Run("outside session falls back to global-only list without error", func(t *testing.T) {
		ctxCalls := 0
		var reqPaths []string
		setup(t,
			func() (any, error) {
				ctxCalls++
				return map[string]any{"run": "", "terminal": "", "task": ""}, nil
			},
			func(p argocli.Request) (argocli.Response, error) {
				reqPaths = append(reqPaths, p.Path)
				if p.Path != "/api/quick-commands" {
					return argocli.Response{Status: http.StatusNotFound, Body: json.RawMessage(`{"error":"unexpected path"}`)}, nil
				}
				return argocli.Response{
					Status: http.StatusOK,
					Body:   json.RawMessage(`{"global":[{"id":"g1","name":"Global","kind":"agent","cli":"Codex","prompt":"hi"}],"project":[]}`),
				}, nil
			},
		)

		var out strings.Builder
		if err := argoCLI([]string{"recipe", "list", "--json"}, nil, &out, io.Discard); err != nil {
			t.Fatalf("recipe list outside session: %v", err)
		}
		if ctxCalls != 1 {
			t.Fatalf("cli.context calls = %d, want 1", ctxCalls)
		}
		if len(reqPaths) != 1 || reqPaths[0] != "/api/quick-commands" {
			t.Fatalf("request paths = %v, want [/api/quick-commands]", reqPaths)
		}
		var rows []struct {
			ID    string `json:"id"`
			Scope string `json:"scope"`
		}
		if err := json.Unmarshal([]byte(out.String()), &rows); err != nil || len(rows) != 1 || rows[0].ID != "g1" || rows[0].Scope != "global" {
			t.Fatalf("rows = %+v (err %v), want [g1/global]", rows, err)
		}
	})

	t.Run("explicit --workspace with empty projectId skips cli.context and omits projectId query", func(t *testing.T) {
		ctxCalls := 0
		var reqPaths []string
		setup(t,
			func() (any, error) {
				ctxCalls++
				return map[string]any{"workspace": "ws-other"}, nil
			},
			func(p argocli.Request) (argocli.Response, error) {
				reqPaths = append(reqPaths, p.Path)
				switch p.Path {
				case "/api/workspaces":
					return argocli.Response{
						Status: http.StatusOK,
						Body:   json.RawMessage(`[{"id":"ws-solo","projectId":"","name":"Solo","path":"/tmp/solo"}]`),
					}, nil
				case "/api/quick-commands":
					return argocli.Response{
						Status: http.StatusOK,
						Body:   json.RawMessage(`{"global":[{"id":"g1","name":"Global","kind":"agent","cli":"Codex","prompt":"hi"}],"project":[]}`),
					}, nil
				default:
					return argocli.Response{Status: http.StatusNotFound, Body: json.RawMessage(`{"error":"unexpected path"}`)}, nil
				}
			},
		)

		var out strings.Builder
		if err := argoCLI([]string{"recipe", "list", "--workspace", "ws-solo", "--json"}, nil, &out, io.Discard); err != nil {
			t.Fatalf("recipe list --workspace ws-solo: %v", err)
		}
		if ctxCalls != 0 {
			t.Fatalf("cli.context calls = %d, want 0 when --workspace is explicit", ctxCalls)
		}
		if strings.Join(reqPaths, "|") != "/api/workspaces|/api/quick-commands" {
			t.Fatalf("request paths = %v, want [/api/workspaces /api/quick-commands]", reqPaths)
		}
	})

	t.Run("cli.context error is propagated", func(t *testing.T) {
		reqCalls := 0
		setup(t,
			func() (any, error) {
				return nil, errors.New("context unavailable")
			},
			func(argocli.Request) (argocli.Response, error) {
				reqCalls++
				return argocli.Response{Status: http.StatusOK, Body: json.RawMessage(`{}`)}, nil
			},
		)

		var out strings.Builder
		err := argoCLI([]string{"recipe", "list", "--json"}, nil, &out, io.Discard)
		if err == nil || !strings.Contains(err.Error(), "context unavailable") {
			t.Fatalf("err = %v, want context unavailable", err)
		}
		if reqCalls != 0 {
			t.Fatalf("cli.request calls = %d, want 0 after cli.context failure", reqCalls)
		}
	})
}

func waitFor(t *testing.T, file string, ok func(string) bool, label string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		b, err := os.ReadFile(file)
		if err == nil && ok(string(b)) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timeout: %s (log: %q, err: %v)", label, string(b), err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}
