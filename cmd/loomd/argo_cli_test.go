package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"github.com/coder/websocket"
	"io"
	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/argocli"
	"loom/internal/control"
	"loom/internal/events"
	"loom/internal/ptyd"
	"loom/internal/server"
	"loom/internal/uibus"
	"loom/internal/workspace"
	"loom/internal/workspace/workspacetest"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestArgoDoctorVersion(t *testing.T) {
	const sha = "0123456789abcdef0123456789abcdef01234567"
	for _, tc := range []struct {
		version string
		daemon  updateVersion
		want    string
	}{
		{"v1.2.3", updateVersion{"1.2.3", 42, sha[:12]}, "ok"},
		{"1.2.3-rc.1+test", updateVersion{"v1.2.3-rc.1+test", 42, sha}, "ok"},
		{"dev", updateVersion{"dev", 42, sha}, "ok"},
		{"dev", updateVersion{"vdev", 42, sha}, "warn"},
		{"v1.2.3", updateVersion{"v1.2.3", 42, sha[:6]}, "warn"},
		{"v1.2.3", updateVersion{"1.2.3", 42, "abcdef012345"}, "warn"},
		{"v1.2.3", updateVersion{"1.2.3", 43, sha}, "warn"},
		{"v1.2.3", updateVersion{"1.2.4", 42, sha}, "warn"},
		{"v1.2.3", updateVersion{"1.2.3-rc.1", 42, sha}, "warn"},
	} {
		cli := updateVersion{tc.version, 42, sha}
		if got := doctorVersion(cli, tc.daemon); got.Status != tc.want {
			t.Errorf("%s: %s, want %s", got.Detail, got.Status, tc.want)
		}
	}
}

func TestArgoCLITaskLimitsRoundTrip(t *testing.T) {
	root := cliHome(t)
	t.Setenv("PATH", root)
	t.Setenv("LOOM_CLI_PATH", root)
	t.Setenv("SHELL", "/bin/false")
	for _, key := range []string{"LOOM_RUN_ID", "LOOM_TERMINAL_ID", "LOOM_TASK_ID"} {
		t.Setenv(key, "")
	}
	t.Cleanup(providers.WaitDetectedCLIs)
	path, err := providers.ConfigPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	const original = `{"tasks":{"limit":8,"limits":{"codex":3},"upstream":true,"upstreamErrors":27,"upstreamSessions":24,"upstreamHold":"19m"}}`
	if err := os.WriteFile(path, []byte(original), 0600); err != nil {
		t.Fatal(err)
	}
	s, err := server.New("limits-test", workspace.OpenAt(filepath.Join(root, "workspaces.json")), nil, nil, "/bin/false")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	c := control.NewServer()
	s.RegisterCLIControl(c)
	t.Cleanup(func() { c.Close() })
	socket, err := control.SocketPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Listen(socket); err != nil {
		t.Fatal(err)
	}
	readConfig := func() string {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	check := func(want providers.LimitsEdit, args ...string) string {
		t.Helper()
		var out strings.Builder
		if err := argoCLI(args, nil, &out, io.Discard); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		var got providers.LimitsEdit
		if err := json.Unmarshal([]byte(out.String()), &got); err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("%v output: %+v (%v), want %+v", args, got, err, want)
		}
		return out.String()
	}
	limits, err := providers.LoadTaskLimits()
	if err != nil {
		t.Fatal(err)
	}
	want := providers.EditOf(limits)
	shown := check(want, "settings", "get", "limits")
	check(want, "settings", "set", "limits", "--data", shown)
	if got := readConfig(); got != original {
		t.Fatalf("roundtrip changed config: %s", got)
	}
	want.Limit = 9
	check(want, "settings", "set", "limits", "--data", `{"limit":9}`)
	stale := want
	want.Upstream, want.UpstreamErrors, want.UpstreamSessions, want.UpstreamHold = false, 12, 6, "21m0s"
	check(want, "settings", "set", "limits", "--data", `{"upstream":false,"upstreamErrors":12,"upstreamSessions":6,"upstreamHold":"21m"}`)
	check(want, "settings", "get", "limits")

	next := stale
	next.Limit = 10
	raw, err := json.Marshal(map[string]providers.LimitsEdit{"base": stale, "next": next})
	if err != nil {
		t.Fatal(err)
	}
	before := readConfig()
	var out strings.Builder
	if err := argoCLI([]string{"api", "PUT", "/api/tasks/limits", "--data", string(raw)}, nil, &out, io.Discard); err == nil || !strings.Contains(err.Error(), "HTTP 409") || out.Len() != 0 {
		t.Fatalf("stale limits: %v %s", err, out.String())
	}
	if got := readConfig(); got != before {
		t.Fatalf("stale edit changed config: %s", got)
	}

	want.Limits = map[string]int{"claude": 4}
	check(want, "settings", "set", "limits", "--data", `{"limits":{"claude":4}}`)
	check(want, "settings", "get", "limits")
}

func TestArgoCLITaskLimitsHelp(t *testing.T) {
	for _, args := range [][]string{{"settings", "--help"}, {"settings", "set", "limits", "--help"}} {
		var out strings.Builder
		if err := argoCLI(args, nil, &out, &out); commandExitCode(err) != 0 {
			t.Fatalf("%v: %v", args, err)
		}
		for _, key := range []string{"upstream", "upstreamErrors", "upstreamSessions", "upstreamHold"} {
			if !strings.Contains(out.String(), `"`+key+`"`) {
				t.Errorf("%v missing %s", args, key)
			}
		}
	}
}

func TestArgoCLISettingsAndResources(t *testing.T) {
	e := newE2E(t)
	alias := filepath.Join(filepath.Dir(e.bin), "argo-cli")
	if err := os.Symlink(e.bin, alias); err != nil {
		t.Fatal(err)
	}
	var cli *argoCLIE2E
	call := func(args ...string) (string, error) {
		t.Helper()
		if cli != nil {
			return cli.approvedCall(args...)
		}
		c := exec.Command(alias, args...)
		c.Env = e.env
		b, err := c.CombinedOutput()
		return string(b), err
	}
	get := func(out any, args ...string) {
		t.Helper()
		b, err := call(args...)
		if err != nil {
			t.Fatalf("%v: %v %s", args, err, b)
		}
		if out != nil {
			if err := json.Unmarshal([]byte(b), out); err != nil {
				t.Fatalf("%v: %v %s", args, err, b)
			}
		}
	}
	fail := func(want string, args ...string) {
		t.Helper()
		b, err := call(args...)
		if err == nil || !strings.Contains(b+fmt.Sprint(err), want) {
			t.Fatalf("wanted %q from %v: %v %s", want, args, err, b)
		}
	}
	// The help and guide work before a daemon exists: both ship in the binary.
	if b, err := call("skills", "get", "argo-cli"); err != nil || !strings.Contains(b, "# Argo CLI") {
		t.Fatalf("guide: %v %s", err, b)
	}
	e.startDaemon()
	cli = newArgoCLIE2E(e, "", "")
	if raw, err := e.loomd("cli", "agent", "create", "--profile", "CLI caller fixture"); err == nil || !strings.Contains(raw, "--workspace ID") {
		t.Fatalf("unbound caller created an Agent: %v %s", err, raw)
	}
	get(nil, "status")
	root := filepath.Join(e.base, "project")
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "notes.md"), []byte("# 中文\nsearch-needle body\n"), 0600); err != nil {
		t.Fatal(err)
	}
	var project struct {
		Project struct {
			ID string `json:"id"`
		} `json:"project"`
		Workspace struct {
			ID string `json:"id"`
		} `json:"workspace"`
	}
	get(&project, "project", "create", "--name", "CLI project", "--path", root)
	if project.Project.ID == "" || project.Workspace.ID == "" {
		t.Fatalf("project: %+v", project)
	}
	cli.bind(project.Workspace.ID, root)
	// remove-root is a read/confirm pair. The preview changes nothing and the
	// confirmed write unregisters only the selected directory.
	extra := filepath.Join(e.base, "project-extra")
	if err := os.Mkdir(extra, 0700); err != nil {
		t.Fatal(err)
	}
	extraMarker := filepath.Join(extra, "keep.txt")
	if err := os.WriteFile(extraMarker, []byte("keep\n"), 0600); err != nil {
		t.Fatal(err)
	}
	get(nil, "project", "add-root", project.Project.ID, "--path", extra)
	var removalPlan struct {
		Path            string   `json:"path"`
		NextDefaultPath string   `json:"nextDefaultPath"`
		Writers         []string `json:"writers"`
		Token           string   `json:"token"`
	}
	get(&removalPlan, "project", "remove-root", project.Project.ID, "--path", extra)
	if removalPlan.Token == "" || removalPlan.Path != extra || removalPlan.NextDefaultPath != root || len(removalPlan.Writers) != 0 {
		t.Fatalf("remove-root plan: %+v", removalPlan)
	}
	var projectState struct {
		Path  string `json:"path"`
		Roots []struct {
			Path string `json:"path"`
		} `json:"roots"`
	}
	get(&projectState, "project", "show", project.Project.ID)
	if len(projectState.Roots) != 2 {
		t.Fatalf("preview changed roots: %+v", projectState)
	}
	get(nil, "project", "remove-root", project.Project.ID, "--path", extra, "--plan", removalPlan.Token)
	get(&projectState, "project", "show", project.Project.ID)
	if len(projectState.Roots) != 1 || projectState.Path != root || projectState.Roots[0].Path != root {
		t.Fatalf("remove-root result: %+v", projectState)
	}
	if data, err := os.ReadFile(extraMarker); err != nil || string(data) != "keep\n" {
		t.Fatalf("remove-root touched the directory: %q, %v", data, err)
	}
	get(nil, "project", "show", project.Project.ID)
	get(nil, "workspace", "show", project.Workspace.ID)
	get(nil, "workspace", "set", project.Workspace.ID, "--name", "Renamed via CLI")
	// WN: 工作区备注与链接。备注支持多行 Markdown，--file 原样保存。
	var detailsOut struct {
		OK       bool   `json:"ok"`
		Text     string `json:"text"`
		Revision string `json:"revision"`
		Links    []struct {
			ID    string `json:"id"`
			Kind  string `json:"kind"`
			Title string `json:"title"`
			URL   string `json:"url"`
		} `json:"links"`
		Details struct {
			Notes bool `json:"notes"`
			Links int  `json:"links"`
		} `json:"details"`
	}
	get(&detailsOut, "workspace", "notes", "set", project.Workspace.ID, "--text", "# 结论\n- 等 **SCM**")
	if detailsOut.Text != "# 结论\n- 等 **SCM**" || !detailsOut.Details.Notes {
		t.Fatalf("CLI note set: %+v", detailsOut)
	}
	noteFile := filepath.Join(e.base, "workspace-note.md")
	if err := os.WriteFile(noteFile, []byte("## 背景\n\n`$HOME` 与 $PATH\n"), 0600); err != nil {
		t.Fatal(err)
	}
	get(&detailsOut, "workspace", "notes", "set", project.Workspace.ID, "--file", noteFile, "--force")
	if detailsOut.Text != "## 背景\n\n`$HOME` 与 $PATH" {
		t.Fatalf("CLI note file: %+v", detailsOut)
	}
	get(&detailsOut, "workspace", "notes", "get", project.Workspace.ID)
	if detailsOut.Text != "## 背景\n\n`$HOME` 与 $PATH" || detailsOut.Revision == "" {
		t.Fatalf("CLI note get: %+v", detailsOut)
	}
	get(&detailsOut, "workspace", "links", "add", project.Workspace.ID, "--kind", "mr", "--title", "账单 MR", "--url", "https://code.example.com/demo/svc-api/merge_requests/11")
	if len(detailsOut.Links) != 1 || detailsOut.Links[0].ID == "" || detailsOut.Links[0].Kind != "mr" || detailsOut.Links[0].Title != "账单 MR" || detailsOut.Details.Links != 1 {
		t.Fatalf("CLI link add: %+v", detailsOut)
	}
	linkID := detailsOut.Links[0].ID
	get(&detailsOut, "workspace", "links", "list", project.Workspace.ID)
	if len(detailsOut.Links) != 1 || detailsOut.Links[0].URL != "https://code.example.com/demo/svc-api/merge_requests/11" {
		t.Fatalf("CLI link list: %+v", detailsOut)
	}
	get(&detailsOut, "workspace", "links", "remove", project.Workspace.ID, linkID, "--force")
	if len(detailsOut.Links) != 0 || detailsOut.Details.Links != 0 || !detailsOut.Details.Notes {
		t.Fatalf("CLI link remove: %+v", detailsOut)
	}
	fail("链接类型", "workspace", "links", "add", project.Workspace.ID, "--kind", "issue", "--title", "x", "--url", "https://example.com")
	fail("需要 --text 或 --file", "workspace", "notes", "set", project.Workspace.ID)
	fail("工作区不存在", "workspace", "notes", "get", "missing-workspace")
	var search struct {
		Items []struct {
			Line int `json:"line"`
		} `json:"items"`
	}
	get(&search, "files", "search", "--workspace", project.Workspace.ID, "--path", root, "--mode", "content", "--q", "search-needle")
	if len(search.Items) != 1 || search.Items[0].Line != 2 {
		t.Fatalf("search: %+v", search)
	}
	// Raw LD files keep quotes, newlines, dollar signs and backticks literally.
	lead := filepath.Join(e.base, "lead.md")
	content := "LD rules\nKeep `literal` and $HOME\n"
	if err := os.WriteFile(lead, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	var before, after struct{ Text, Revision string }
	get(&before, "ld", "get")
	get(&after, "ld", "set", "--file", lead)
	if after.Text != strings.TrimSpace(content) || before.Revision == after.Revision {
		t.Fatalf("LD did not save: %+v", after)
	}
	get(&after, "settings", "get", "ld")
	if after.Text != strings.TrimSpace(content) {
		t.Fatal("LD was not persistent")
	}
	fail("409", "ld", "set", "--text", "stale edit", "--revision", before.Revision)
	get(nil, "ld", "reset")
	// Worker profiles and role configuration use the same validation as the UI.
	worker := filepath.Join(e.base, "bin", "fixtureworker")
	if err := os.WriteFile(worker, []byte("#!/bin/sh\necho fixture-1.0\n"), 0700); err != nil {
		t.Fatal(err)
	}
	get(nil, "worker", "add", "--command", worker, "--name", "Fixture worker", "--engine", "codex", "--args", `["--model","fixture"]`)
	get(nil, "worker", "hide", "--command", worker)
	var profiles []struct {
		Name   string
		Hidden bool
	}
	get(&profiles, "worker", "list")
	found := false
	for _, p := range profiles {
		if p.Name == "Fixture worker" && p.Hidden {
			found = true
		}
	}
	if !found {
		t.Fatal("worker hide not saved")
	}
	get(nil, "worker", "show", "--command", worker)
	get(nil, "settings", "set", "roles", "--data", `{"roles":[{"name":"coder","cli":"Fixture worker","desc":"test","autonomy":"readonly"}]}`)
	var roles struct {
		Custom bool
		Roles  []struct{ CLI string }
	}
	get(&roles, "settings", "get", "roles")
	if !roles.Custom || len(roles.Roles) != 1 || roles.Roles[0].CLI != "Fixture worker" {
		t.Fatalf("roles: %+v", roles)
	}
	get(nil, "settings", "reset", "roles")
	var originalLimits, pendingLimits, limits providers.LimitsEdit
	get(&originalLimits, "settings", "get", "limits")
	// limits uses a base/next save followed by readback for synchronous
	// callers. An Agent must receive the pending receipt before that readback.
	pending, err := cli.call("settings", "set", "limits", "--data", `{"limit":7,"limits":{"codex":3},"maxLoad":0}`)
	var receipt struct {
		ID      string
		Pending bool
	}
	if err != nil || json.Unmarshal([]byte(pending), &receipt) != nil || !receipt.Pending || receipt.ID == "" {
		t.Fatalf("limits write lost its approval receipt: %v %s", err, pending)
	}
	get(&pendingLimits, "settings", "get", "limits")
	if !reflect.DeepEqual(pendingLimits, originalLimits) {
		t.Fatalf("pending limits write changed settings: before %+v, after %+v", originalLimits, pendingLimits)
	}
	if view := cli.decide(pending, "approve"); view.Status != "executed" || view.HTTPStatus != http.StatusOK {
		t.Fatalf("limits approval: %+v", view)
	}
	get(&limits, "settings", "get", "limits")
	if limits.Limit != 7 || limits.Limits["codex"] != 3 || limits.MaxLoad != 0 || limits.MaxCPU != originalLimits.MaxCPU || limits.MaxMem != originalLimits.MaxMem {
		t.Fatalf("limits: %+v", limits)
	}
	get(nil, "settings", "set", "limits", "--data", `{"limit":9}`)
	get(&limits, "settings", "get", "limits")
	if limits.Limit != 9 || limits.Limits["codex"] != 3 || limits.MaxLoad != 0 || limits.MaxCPU != originalLimits.MaxCPU || limits.MaxMem != originalLimits.MaxMem {
		t.Fatalf("limits lost omitted fields: %+v", limits)
	}
	get(nil, "settings", "set", "continue", "--data", `{"plan":false,"planLimit":4,"errors":false}`)
	var continuation struct {
		Plan      bool
		PlanLimit int
	}
	get(&continuation, "settings", "get", "continue")
	if continuation.Plan || continuation.PlanLimit != 4 {
		t.Fatalf("continue: %+v", continuation)
	}
	get(nil, "settings", "set", "browser", "--data", `{"agentTools":false}`)
	var browser struct{ AgentTools bool }
	get(&browser, "settings", "get", "browser")
	if browser.AgentTools {
		t.Fatal("browser setting did not persist")
	}
	get(nil, "settings", "set", "browser", "--data", `{"agentTools":true}`)
	// Bad paths never reach streaming or credential handlers.
	fail("JSON", "api", "GET", "/api/download")
	fail("路径", "api", "GET", "https://example.com/api/health")
	fail("路径", "api", "GET", "/api/../api/health")
	fail("未知 limits 字段", "settings", "set", "limits", "--data", `{"typo":1}`)
	// The local terminal is created and closed only in this test's private daemon.
	var term struct{ ID string }
	get(&term, "terminal", "create", "--workspace", project.Workspace.ID, "--cwd", root, "--command", `["/bin/cat"]`)
	if term.ID == "" {
		t.Fatal("missing terminal id")
	}
	get(nil, "terminal", "send", term.ID, "--text", "literal text", "--guard=false")
	get(nil, "terminal", "rename", term.ID, "--title", "CLI renamed")
	get(nil, "terminal", "close", term.ID)
	get(nil, "automation", "list")
	get(nil, "settings", "get", "network")
	// A real managed launch gets the built-in command on PATH. The fake CLI
	// asks for context and one reference through that command, not HTTP/token.
	script := e.fakeCLI("#!/bin/sh\nif [ -z \"$LOOM_RUN_ID\" ]; then echo fixture-1.0; exit 0; fi\nprintf '%s\\n' \"$@\" > \"$HOME/discovery-args\"\ncommand -v argo-cli > \"$HOME/discovery-path\"\n\"$ARGO_CLI_COMMAND\" context > \"$HOME/discovery-context\"\n\"$ARGO_CLI_COMMAND\" skills get argo-cli references/settings.md > \"$HOME/discovery-guide\"\necho ready\nexec sleep 60\n")
	if err := os.WriteFile(worker, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	var agent struct {
		ID    string
		Agent struct{ Run string }
	}
	get(&agent, "agent", "create", "--workspace", project.Workspace.ID, "--cwd", root, "--profile", "Fixture worker")
	home := filepath.Join(e.base, "home")
	for deadline := time.Now().Add(10 * time.Second); ; {
		if raw, err := os.ReadFile(filepath.Join(home, "discovery-guide")); err == nil && strings.Contains(string(raw), "# Argo settings") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("managed CLI did not discover its built-in command and guide")
		}
		time.Sleep(20 * time.Millisecond)
	}
	var identity struct{ Workspace, Run string }
	raw, err := os.ReadFile(filepath.Join(home, "discovery-context"))
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(raw, &identity); err != nil {
		t.Fatal(err)
	}
	if identity.Workspace != project.Workspace.ID || identity.Run != agent.Agent.Run {
		t.Fatalf("managed context: %+v", identity)
	}
	raw, err = os.ReadFile(filepath.Join(home, "discovery-args"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "# Argo CLI") || strings.Contains(string(raw), "settings set limits") {
		t.Fatal("full CLI guide was injected into the default prompt")
	}

	hint := "打开网页用 argo_browser 或 argo-cli open-url"
	if !strings.Contains(string(raw), hint) {
		t.Fatalf("Codex launch lacks browser hint: %s", raw)
	}
	t.Logf("Codex managed hint: %s", hint)
	get(nil, "terminal", "close", agent.ID)
	get(nil, "worker", "set", "--command", worker, "--engine", "claude")
	if err := os.Remove(filepath.Join(home, "discovery-args")); err != nil {
		t.Fatal(err)
	}
	get(&agent, "agent", "create", "--workspace", project.Workspace.ID, "--cwd", root, "--profile", "Fixture worker")
	for deadline := time.Now().Add(10 * time.Second); ; {
		raw, err = os.ReadFile(filepath.Join(home, "discovery-args"))
		if err == nil && strings.Contains(string(raw), hint) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("Claude launch lacks browser hint: %s %v", raw, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !strings.Contains(string(raw), "--append-system-prompt") || strings.Contains(string(raw), "# Argo CLI") {
		t.Fatalf("Claude launch injection: %s", raw)
	}
	t.Logf("Claude managed hint: %s", hint)
	get(nil, "terminal", "close", agent.ID)
	// Native session commands preserve workspace scope and support focused
	// versus full handoff without starting an agent or changing its transcript.
	sid := store.UUID()
	native := filepath.Join(home, ".claude", "projects", providers.ClaudeProjectPath(root), sid+".jsonl")
	if err := os.MkdirAll(filepath.Dir(native), 0700); err != nil {
		t.Fatal(err)
	}
	records := ""
	for _, rec := range []any{
		map[string]any{"type": "user", "sessionId": sid, "cwd": root, "timestamp": "2026-11-10T01:00:00Z", "message": map[string]any{"role": "user", "content": "CLI history search example"}},
		map[string]any{"type": "assistant", "sessionId": sid, "cwd": root, "timestamp": "2026-11-10T01:00:01Z", "message": map[string]any{"role": "assistant", "content": []any{map[string]string{"type": "text", "text": "last answer"}}}},
	} {
		line, _ := json.Marshal(rec)
		records += string(line) + "\n"
	}
	if err := os.WriteFile(native, []byte(records), 0600); err != nil {
		t.Fatal(err)
	}
	var vault struct {
		Sessions []struct{ ID string }
		Scan     struct{ Scanning bool }
	}
	for deadline := time.Now().Add(5 * time.Second); ; {
		get(&vault, "session", "list", "--workspace", project.Workspace.ID, "--refresh")
		found := false
		for _, row := range vault.Sessions {
			if row.ID == sid {
				found = true
			}
		}
		if found {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("history scan did not publish new transcript")
		}
		time.Sleep(20 * time.Millisecond)
	}
	var history struct{ ID string }
	get(&history, "session", "show", sid, "--workspace", project.Workspace.ID, "--engine", "claude")
	if history.ID != sid {
		t.Fatalf("session page: %+v", history)
	}
	var handoff struct{ Text string }
	get(&handoff, "session", "handoff", sid, "--workspace", project.Workspace.ID, "--engine", "claude", "--context", "full")
	if !strings.Contains(handoff.Text, native) || !strings.Contains(handoff.Text, "先读取完整的原会话记录") {
		t.Fatalf("full handoff did not preserve original transcript: %s", handoff.Text)
	}
	if raw, err := os.ReadFile(native); err != nil || string(raw) != records {
		t.Fatal("session inspection changed native history")
	}
	// Installation automatically makes the public command available.
	get(nil, "api", "GET", "/api/health")
	// feat/activity-timeline: the read-only timeline answers through both the
	// convenience command (an explicit empty window → a plain "no activity"
	// line) and the generic API. The default window contains our approvals.
	if out, err := call("timeline", "--from", "2000-01-01T00:00:00Z", "--to", "2000-01-02T00:00:00Z"); err != nil || !strings.Contains(out, "没有匹配的活动") {
		t.Fatalf("timeline text output: %v %s", err, out)
	}
	var activity struct {
		Items   []struct{ Type string } `json:"items"`
		Sources map[string]any          `json:"sources"`
	}
	get(&activity, "api", "GET", "/api/activity")
	if activity.Items == nil || activity.Sources == nil || len(activity.Sources) == 0 {
		t.Fatalf("activity api shape: %+v", activity)
	}
	foundApproval := false
	for _, item := range activity.Items {
		foundApproval = foundApproval || item.Type == "approval"
	}
	if !foundApproval {
		t.Fatal("default activity window omitted the fixture's approval audit")
	}
	if b, err := e.loomd("install"); err != nil {
		t.Fatalf("install: %v %s", err, b)
	}
	installed := filepath.Join(e.base, "home", ".local", "bin", "argo-cli")
	if target, err := os.Readlink(installed); err != nil || target != "argo" {
		t.Fatalf("installed CLI: %q %v", target, err)
	}
	if b, err := e.loomd("uninstall", "--dry-run"); err != nil || !strings.Contains(b, "argo-cli") {
		t.Fatalf("uninstall omitted owned CLI: %v %s", err, b)
	}
}

func TestArgoCLIWorkerEdits(t *testing.T) {
	e := newE2E(t)
	worker := filepath.Join(e.base, "bin", "fixtureworker")
	if err := os.WriteFile(worker, []byte("#!/bin/sh\necho fixture-1.0\n"), 0700); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(e.base, "config", "loom", "config.json")
	raw, err := os.ReadFile(config)
	if err != nil {
		t.Fatal(err)
	}
	var cfg map[string]any
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatal(err)
	}
	cfg["profiles"] = []any{map[string]any{"command": worker, "name": "Before", "engine": "claude", "args": []string{"--old"}, "hidden": true, "native_home": "/private/native", "alias": true, "fallback_models": []string{"backup"}}}
	raw, _ = json.Marshal(cfg)
	if err := os.WriteFile(config, raw, 0600); err != nil {
		t.Fatal(err)
	}
	e.startDaemon()
	cli := newArgoCLIE2E(e, "", "")
	call := func(args ...string) (string, error) {
		t.Helper()
		b, err := cli.approvedCall(args...)
		t.Logf("argo-cli %s => %s (%v)", strings.Join(args, " "), b, err)
		return string(b), err
	}
	t.Run("name without engine", func(t *testing.T) {
		if b, err := call("worker", "set", "--command", worker, "--name", "Renamed"); err != nil {
			t.Fatalf("partial name edit: %v %s", err, b)
		}
	})
	t.Run("keep omitted fields", func(t *testing.T) {
		if b, err := call("worker", "set", "--command", worker, "--name", "Final", "--engine", "claude"); err != nil {
			t.Fatalf("edit: %v %s", err, b)
		}
		raw, err := os.ReadFile(config)
		if err != nil {
			t.Fatal(err)
		}
		var got struct {
			Profiles []struct {
				Command        string
				Hidden, Alias  bool
				NativeHome     string `json:"native_home"`
				Args           []string
				FallbackModels []string `json:"fallback_models"`
			}
		}
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatal(err)
		}
		if len(got.Profiles) != 2 || got.Profiles[0].Command != worker {
			t.Fatalf("profiles: %s", raw)
		}
		p := got.Profiles[0]
		if !p.Hidden || !p.Alias || p.NativeHome != "/private/native" || strings.Join(p.Args, " ") != "--old" || strings.Join(p.FallbackModels, " ") != "backup" {
			t.Fatalf("edit lost omitted fields: %s", raw)
		}
	})
	t.Run("clear args", func(t *testing.T) {
		if b, err := call("worker", "set", "--command", worker, "--args", "[]"); err != nil {
			t.Fatalf("clear args: %v %s", err, b)
		}
		raw, _ := os.ReadFile(config)
		var got struct {
			Profiles []struct {
				Command string
				Args    []string
			}
		}
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatal(err)
		}
		if len(got.Profiles) != 2 || got.Profiles[0].Command != worker || len(got.Profiles[0].Args) != 0 {
			t.Fatalf("args not cleared: %s", raw)
		}
	})
	t.Run("invalid input is 400", func(t *testing.T) {
		for _, args := range [][]string{
			{"worker", "add", "--command", "newworker", "--name", "Incomplete"},
			{"worker", "add", "--command", "newworker", "--name", "Bad engine", "--engine", "invalid"},
			{"worker", "set", "--command", "missing-worker", "--name", "Unknown"},
			{"worker", "set", "--command", worker},
		} {
			if b, err := call(args...); err == nil || !strings.Contains(b+fmt.Sprint(err), "400") {
				t.Errorf("want 400: %v %s", err, b)
			}
		}
	})
}

// Every generated help flag is checked against the actual parser, including
// whether it consumes a value. This catches misleading boolean examples too.
func TestArgoCLIHelpFlags(t *testing.T) {
	groups := map[string]bool{}
	for _, spec := range argoCommands {
		groups[argoCommandName(spec.group)] = true
	}
	option := regexp.MustCompile(`--([a-z][a-z0-9-]*)( [A-Za-z][A-Za-z0-9:|_-]*)?`)
	for group := range groups {
		var help strings.Builder
		if err := argoGroupHelp(group, &help); err != nil {
			t.Fatal(err)
		}
		for _, line := range strings.Split(help.String(), "\n") {
			if !strings.HasPrefix(line, "argo-cli ") {
				continue
			}
			words := strings.Fields(line)
			if len(words) < 3 {
				t.Fatalf("bad help line %q", line)
			}
			for _, m := range option.FindAllStringSubmatch(line, -1) {
				name, takesValue := m[1], m[2] != ""
				t.Run(group+"/"+words[2]+"/"+name, func(t *testing.T) {
					var resource *argoCommand
					for _, spec := range argoCommands {
						if argoCommandName(spec.group) == group && spec.action == words[2] {
							s := spec
							resource = &s
							break
						}
					}
					value := "sample"
					if name == "lines" {
						value = "1"
					}
					if resource != nil {
						f, _, _, _, _ := argoResourceFlags(*resource)
						def := f.Lookup(name)
						if def == nil {
							t.Fatalf("help advertises unsupported flag --%s: %s", name, line)
						}
						kind := resourceFlagType(def)
						if takesValue == (kind == "boolean") {
							t.Fatalf("help value arity does not match parser: %s", line)
						}
						if kind == "number" {
							value = "1"
						}
					}
					args := []string{group, words[2]}
					if strings.Contains(line, "<id>") {
						args = append(args, "fixture-id")
					}
					args = append(args, "--"+name)
					if takesValue {
						args = append(args, value)
					}
					args = append(args, "--help")
					if err := argoCLI(args, strings.NewReader(""), io.Discard, io.Discard); !errors.Is(err, flag.ErrHelp) {
						t.Fatalf("parser rejected help flag: %v (%v)", args, err)
					}
				})
			}
		}
	}
	for _, spec := range argoCustomSchema {
		for _, field := range strings.Fields(spec.flags) {
			name, kind, _ := strings.Cut(field, ":")
			value := "sample"
			if kind == "n" {
				value = "1"
			}
			args := append(strings.Fields(spec.command), "--"+name)
			if kind != "b" {
				args = append(args, value)
			}
			args = append(args, "--help")
			// Settings and LD have a key/action before their flags.
			if strings.HasPrefix(spec.command, "settings ") {
				key := "ld"
				if name == "repo" {
					key = "worktree"
				}
				args = append(strings.Fields(spec.command), append([]string{key}, args[len(strings.Fields(spec.command)):]...)...)
			}
			err := argoCLI(args, nil, io.Discard, io.Discard)
			if !errors.Is(err, flag.ErrHelp) {
				t.Errorf("schema flag rejected by parser: %v: %v", args, err)
			}
		}
	}

	for _, group := range []string{"worker", "profile", "profiles", "repo", "workspaces", "sessions"} {
		var out strings.Builder
		if err := argoCLI([]string{group, "--help"}, nil, &out, io.Discard); err != nil || !strings.Contains(out.String(), "argo-cli "+group+" ") {
			t.Fatalf("alias help %s: %v %s", group, err, out.String())
		}
	}
	var help strings.Builder
	if err := argoCLI([]string{"settings", "--help"}, nil, &help, io.Discard); err != nil || !strings.Contains(help.String(), "get worktree --repo ABS_PATH") {
		t.Fatalf("worktree help: %v %s", err, help.String())
	}
	for _, args := range [][]string{{"not-a-group", "list"}, {"host", "not-an-action"}} {
		err := argoCLI(args, nil, io.Discard, io.Discard)
		if err == nil {
			t.Fatalf("accepted %v", args)
		}
		hint := "argo-cli --help"
		if args[0] == "host" {
			hint = "argo-cli host --help"
		}
		if !strings.Contains(err.Error(), hint) {
			t.Fatalf("bad help hint: %v", err)
		}
	}
}

func TestArgoCLIDiscoveryAndTerminalUI(t *testing.T) {
	e := newE2E(t)
	alias := filepath.Join(filepath.Dir(e.bin), "argo-cli")
	if err := os.Symlink(e.bin, alias); err != nil {
		t.Fatal(err)
	}
	var cli *argoCLIE2E
	call := func(args ...string) (string, error) {
		t.Helper()
		if cli != nil {
			return cli.approvedCall(args...)
		}
		c := exec.Command(alias, args...)
		c.Env = e.env
		b, err := c.CombinedOutput()
		t.Logf("argo-cli %s => %s (%v)", strings.Join(args, " "), b, err)
		return string(b), err
	}
	get := func(out any, args ...string) {
		t.Helper()
		b, err := call(args...)
		if err != nil {
			t.Fatalf("%v: %v %s", args, err, b)
		}
		if out != nil {
			if err := json.Unmarshal([]byte(b), out); err != nil {
				t.Fatalf("%v: %v %s", args, err, b)
			}
		}
	}
	// Discovery remains available with no daemon and accepts only its flags.
	var topics []struct{ Name, Reference string }
	get(&topics, "skills", "guides")
	if len(topics) < 5 {
		t.Fatalf("topics: %+v", topics)
	}
	for _, topic := range topics {
		args := []string{"skills", "get", topic.Name}
		if topic.Reference != "" {
			args = append(args, topic.Reference)
		}
		get(nil, args...)
	}
	var schema struct {
		Schema   int
		Commands []struct{ Command string }
		Help     map[string]string
	}
	get(&schema, "agent-context", "--group", "terminal")
	if schema.Schema != 1 || len(schema.Commands) == 0 || !strings.Contains(schema.Help["terminal"], "terminal split") {
		t.Fatalf("schema: %+v", schema)
	}
	for _, args := range [][]string{{"skills", "list", "extra"}, {"skills", "list", "--unknown"}, {"agent-context", "extra"}, {"agent-context", "--group", "missing"}, {"doctor", "extra"}, {"host", "list", "--unknown"}, {"terminal", "split"}, {"terminal", "split", "x", "--direction", "diagonal"}, {"terminal", "focus", "x", "--title", "bad"}, {"terminal", "set-title", "x"}, {"terminal", "set-title", "x", "--title", "x", "extra"}} {
		b, err := call(args...)
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 2 {
			t.Errorf("usage %v: %v %s", args, err, b)
		}
	}
	for _, args := range [][]string{{"skills", "--help"}, {"agent-context", "--help"}, {"doctor", "--help"}, {"host", "--help"}, {"terminal", "split", "--help"}, {"terminal", "focus", "--help"}, {"terminal", "set-title", "--help"}} {
		get(nil, args...)
	}
	e.startDaemon()
	cli = newArgoCLIE2E(e, "", "")
	token, err := e.loomd("token")
	if err != nil {
		t.Fatal(err)
	}
	e.token = strings.TrimSpace(token)
	get(nil, "agent-context", "--group", "worker")
	get(nil, "skills", "list")
	var hosts []argoHost
	get(&hosts, "host", "list")
	if len(hosts) != 1 || hosts[0].Kind != "daemon" || !hosts[0].Connected {
		t.Fatalf("hosts: %+v", hosts)
	}

	hostURL := fmt.Sprintf("http://127.0.0.1:%d", e.port())
	hostCtx, hostCancel := context.WithTimeout(context.Background(), 5*time.Second)
	mac, _, err := websocket.Dial(hostCtx, strings.Replace(hostURL, "http:", "ws:", 1)+"/api/mac/host", &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + e.token}, "Origin": {hostURL}}})
	if err != nil {
		hostCancel()
		t.Fatal(err)
	}
	defer mac.CloseNow()
	if _, _, err := mac.Read(hostCtx); err != nil {
		hostCancel()
		t.Fatal(err)
	}
	hostCancel()
	get(&hosts, "host", "list")
	if len(hosts) != 2 || hosts[1].Kind != "mac" || !hosts[1].Connected {
		t.Fatalf("connected Mac absent: %+v", hosts)
	}
	var doctor struct {
		Build  int
		Checks []doctorCheck
	}
	get(&doctor, "doctor")
	checks := map[string]bool{}
	for _, c := range doctor.Checks {
		checks[c.ID] = true
	}
	for _, id := range []string{"daemon", "ptyd", "mac", "cli-link", "version"} {
		if !checks[id] {
			t.Errorf("missing doctor check %s", id)
		}
	}
	root := filepath.Join(e.base, "project")
	if err := os.MkdirAll(filepath.Join(root, "src"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "src", "needle.txt"), []byte("needle body\n"), 0600); err != nil {
		t.Fatal(err)
	}
	var project struct{ Workspace struct{ ID string } }
	get(&project, "project", "create", "--name", "terminal UI", "--path", root)
	ws := project.Workspace.ID
	if ws == "" {
		t.Fatal("project creation returned no workspace")
	}
	cli.bind(ws, root)
	for _, path := range []string{"", "src"} {
		args := []string{"files", "tree", "--workspace", ws}
		if path != "" {
			args = append(args, "--path", path)
		}
		get(nil, args...)
		args = []string{"files", "search", "--workspace", ws, "--mode", "content", "--q", "needle"}
		if path != "" {
			args = append(args, "--path", path)
		}
		get(nil, args...)
	}
	for _, path := range []string{"..", "/etc"} {
		if b, err := call("files", "tree", "--workspace", ws, "--path", path); err == nil || !strings.Contains(b, "403") {
			t.Fatalf("outside: %v %s", err, b)
		}
	}
	// Worktree setup is an ordinary folder setting as well as a repo setting.
	get(nil, "settings", "get", "worktree", "--repo", root)
	var term struct{ ID string }
	get(&term, "terminal", "create", "--workspace", ws, "--cwd", root, "--command", `["/bin/cat"]`)
	if b, err := call("terminal", "focus", term.ID); err == nil || !strings.Contains(b, "未连接") {
		t.Fatalf("no page: %v %s", err, b)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	host := fmt.Sprintf("127.0.0.1:%d", e.port())
	conn, _, err := websocket.Dial(ctx, "ws://"+host+"/api/events", &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + e.token}, "Origin": {"http://" + host}}})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	sub, _ := json.Marshal(map[string]any{"type": "subscribe", "src": "ui", "ws": ws, "sub": 1})
	if err := conn.Write(ctx, websocket.MessageText, sub); err != nil {
		t.Fatal(err)
	}
	_, _, err = conn.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	events := make(chan uibus.Event, 8)
	pageDone := make(chan error, 1)
	go func() {
		for {
			_, raw, err := conn.Read(ctx)
			if err != nil {
				pageDone <- err
				return
			}
			var frame struct{ Data uibus.Event }
			if err := json.Unmarshal(raw, &frame); err != nil {
				pageDone <- err
				return
			}
			ev := frame.Data
			if ev.Type != "ui" {
				continue
			}
			events <- ev
			// A protocol page executes the existing HTTP title operation then acks;
			// browser-free JS tests separately exercise actual split/focus dispatch.
			if ev.Op == "terminal.set-title" {
				if code := e.api("PUT", "/api/terminals/"+ev.TargetTerminal, map[string]any{"title": ev.Title}, nil); code != 200 {
					pageDone <- fmt.Errorf("rename: %d", code)
					return
				}
			}
			if code := e.api("POST", "/api/ui/ack", map[string]any{"id": ev.ID, "ok": true, "result": map[string]string{"terminal": ev.TargetTerminal}}, nil); code != 200 {
				pageDone <- fmt.Errorf("ack: %d", code)
				return
			}
		}
	}()
	for _, args := range [][]string{{"split", term.ID, "--direction", "right"}, {"split", term.ID, "--direction", "down"}, {"focus", term.ID}, {"set-title", term.ID, "--title", "Pane title"}, {"set-title", term.ID, "--title", ""}} {
		get(nil, append([]string{"terminal"}, args...)...)
		select {
		case ev := <-events:
			if ev.TargetTerminal != term.ID || ev.WS != ws || ev.Op != "terminal."+args[0] {
				t.Fatalf("event: %+v", ev)
			}
			t.Logf("page event %+v", ev)
		case err := <-pageDone:
			t.Fatal(err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	get(nil, "terminal", "close", term.ID)
}

func TestArgoCLIHostLocalDirectory(t *testing.T) {
	e := newE2E(t)
	startLocal(t, e)
	b, err := e.loomd("cli", "host", "list")
	t.Logf("local host list: %s (%v)", b, err)
	if err != nil {
		t.Fatalf("local host list: %v %s", err, b)
	}
	var hosts []argoHost
	if err := json.Unmarshal([]byte(b), &hosts); err != nil {
		t.Fatal(err)
	}
	if len(hosts) != 1 || hosts[0].ID != "self" || hosts[0].Kind != "local" || !hosts[0].Connected {
		t.Fatalf("local directory: %+v", hosts)
	}
}

// The setting controls automatic MCP registration. Explicit CLI calls retain
// the normal workspace and Mac authorization checks when registration is off.
func TestArgoCLIOpenURLWithBrowserRegistrationOff(t *testing.T) {
	e := newE2E(t)
	e.startDaemon()
	token, err := e.loomd("token")
	if err != nil {
		t.Fatal(err)
	}
	e.token = strings.TrimSpace(token)
	root := filepath.Join(e.base, "browser-project")
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	var ws struct{ ID string }
	if status := e.project("browser off", []string{root}, &ws); status != http.StatusOK {
		t.Fatalf("workspace: %d", status)
	}
	if out, err := e.loomd("cli", "settings", "set", "browser", "--data", `{"agentTools":false}`); err != nil {
		t.Fatalf("setting: %v %s", err, out)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	origin := fmt.Sprintf("http://127.0.0.1:%d", e.port())
	conn, _, err := websocket.Dial(ctx, strings.Replace(origin, "http:", "ws:", 1)+"/api/browser/host", &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + e.token}, "Origin": {origin}}})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	_, raw, err := conn.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var hello map[string]any
	if err := json.Unmarshal(raw, &hello); err != nil || hello["type"] != "hello" {
		t.Fatalf("hello: %s %v", raw, err)
	}
	host := &fakeBrowserHost{t: t, conn: conn, epoch: hello["epoch"].(string)}
	host.send(map[string]any{"type": "ready", "protocol": 1, "revision": hello["revision"]})
	for deadline := time.Now().Add(5 * time.Second); ; {
		var status struct{ Host struct{ Ready bool } }
		if e.api("GET", "/api/browser/tabs?ws="+ws.ID, nil, &status) == http.StatusOK && status.Host.Ready {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("private browser host not ready")
		}
		time.Sleep(20 * time.Millisecond)
	}
	done := make(chan struct {
		out string
		err error
	}, 1)
	go func() {
		out, err := e.loomd("cli", "open-url", "--workspace", ws.ID, "--url", "https://example.com/registration-off", "--json")
		done <- struct {
			out string
			err error
		}{out, err}
	}()
	request := host.next("grantRequest")
	if request["workspace"] != ws.ID {
		t.Fatalf("grant: %+v", request)
	}
	host.send(map[string]any{"type": "grant", "token": "g_cli_registration_off", "workspace": ws.ID})
	command := host.next("command")
	if command["op"] != "open" {
		t.Fatalf("command: %+v", command)
	}
	host.send(map[string]any{"type": "reply", "id": command["id"], "ok": true, "result": map[string]any{"tabState": map[string]any{"url": "https://example.com/registration-off", "title": "Registration off", "seq": 1}}})
	select {
	case result := <-done:
		t.Logf("browser AgentTools=false, explicit open-url: %s (%v)", result.out, result.err)
		if result.err != nil || !strings.Contains(result.out, "registration-off") {
			t.Fatalf("explicit open-url: %v %s", result.err, result.out)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

func TestArgoCLISessionVault(t *testing.T) {
	e := newE2E(t)
	alias := filepath.Join(filepath.Dir(e.bin), "argo-cli")
	if err := os.Symlink(e.bin, alias); err != nil {
		t.Fatal(err)
	}
	var cli *argoCLIE2E
	call := func(args ...string) ([]byte, error) {
		if cli != nil {
			raw, err := cli.approvedCall(args...)
			return []byte(raw), err
		}
		c := exec.Command(alias, args...)
		c.Env = e.env
		return c.CombinedOutput()
	}
	get := func(out any, args ...string) {
		t.Helper()
		b, err := call(args...)
		if err != nil {
			t.Fatalf("%v: %v %s", args, err, b)
		}
		if out != nil {
			if err := json.Unmarshal(b, out); err != nil {
				t.Fatalf("%s: %v", b, err)
			}
		}
	}
	home := filepath.Join(e.base, "home")
	root := filepath.Join(home, "repo")
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		id := fmt.Sprintf("cli-vault-%d", i)
		p := filepath.Join(home, ".claude", "projects", providers.ClaudeProjectPath(root), id+".jsonl")
		if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
			t.Fatal(err)
		}
		content := fmt.Sprintf(`{"type":"user","sessionId":%q,"cwd":%q,"message":{"role":"user","content":"CLI vault prompt"}}`+"\n", id, root)
		if err := os.WriteFile(p, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	fake := filepath.Join(e.base, "bin", "vaultclaude")
	if err := os.WriteFile(fake, []byte("#!/bin/sh\nif [ \"$1\" = \"--version\" ]; then echo Claude;exit 0;fi\ntrap 'exit 0' TERM INT HUP\nwhile :;do sleep 1;done\n"), 0700); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(e.base, "config", "loom", "config.json")
	if err := os.WriteFile(config, []byte(`{"gateway":{"listen":"127.0.0.1:0"},"profiles":[{"name":"VaultFake","engine":"claude","command":`+strconv.Quote(fake)+`}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	e.startDaemon()
	cli = newArgoCLIE2E(e, "", "")
	var project struct {
		Project   struct{ ID string }
		Workspace struct{ ID string }
	}
	get(&project, "project", "create", "--name", "CLI vault", "--path", root)
	if project.Project.ID == "" || project.Workspace.ID == "" {
		t.Fatalf("project: %+v", project)
	}
	cli.bind(project.Workspace.ID, root)
	var result struct {
		Sessions          []struct{ ID, FirstPrompt, RecentPrompt, WS string }
		Total, NextOffset int
		Scan              struct{ Scanning bool }
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		get(&result, "session", "list", "--engine", "claude", "--project", project.Project.ID, "--q", "vault", "--limit", "2", "--hide-empty")
		if !result.Scan.Scanning && result.Total == 3 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("scan never published", result)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if len(result.Sessions) != 2 || result.NextOffset != 2 {
		t.Fatal("page flags", result)
	}
	get(&result, "session", "list", "--engine", "claude", "--workspace", project.Workspace.ID, "--offset", "2", "--limit", "2")
	if len(result.Sessions) != 1 || result.Total != 3 {
		t.Fatal("offset", result)
	}
	var bodyResult struct{ Total, NextOffset int }
	get(&bodyResult, "session", "search", "--q", "CLI vault", "--engine", "claude", "--limit", "1", "--offset", "1")
	if bodyResult.Total != 3 || bodyResult.NextOffset != 2 {
		t.Fatal("body search pagination", bodyResult)
	}
	currentRoot := filepath.Join(home, "current")
	if err := os.MkdirAll(currentRoot, 0700); err != nil {
		t.Fatal(err)
	}
	var current struct{ Workspace struct{ ID string } }
	get(&current, "project", "create", "--name", "Current workspace", "--path", currentRoot)
	if current.Workspace.ID == "" {
		t.Fatal("current project returned no workspace")
	}
	var resumed struct {
		ID, WS, CWD string
		Command     []string
	}
	if b, err := call("session", "resume", "cli-vault-1", "--engine", "claude", "--workspace", current.Workspace.ID, "--profile", "VaultFake", "--new-tab"); err == nil || !strings.Contains(string(b), "不属于调用方工作区") {
		t.Fatalf("foreign-workspace resume: %v %s", err, b)
	}
	cli.bind(current.Workspace.ID, currentRoot)
	get(&resumed, "session", "resume", "cli-vault-1", "--engine", "claude", "--workspace", current.Workspace.ID, "--profile", "VaultFake", "--new-tab")
	if resumed.WS != current.Workspace.ID || resumed.CWD != currentRoot || !strings.Contains(strings.Join(resumed.Command, " "), "--resume cli-vault-1") {
		t.Fatalf("CLI new-tab resume %+v", resumed)
	}
	get(nil, "terminal", "close", resumed.ID)
	var detail struct {
		ID, Source, FirstPrompt, RecentPrompt, LogPath string
		LatestTurns                                    []any
	}
	get(&detail, "session", "show", "cli-vault-0", "--engine", "claude")
	if detail.ID != "cli-vault-0" || detail.FirstPrompt != "CLI vault prompt" || detail.RecentPrompt != detail.FirstPrompt || detail.LogPath == "" || len(detail.LatestTurns) != 1 {
		t.Fatalf("show details %+v", detail)
	}
	if b, err := call("session", "remove", "cli-vault-0", "--engine", "claude"); err == nil || !strings.Contains(string(b), "confirm") {
		t.Fatalf("confirmation required: %v %s", err, b)
	}
	get(nil, "session", "remove", "cli-vault-0", "--engine", "claude", "--source", detail.Source, "--confirm")
	// The native transcript alone is removed, without touching siblings.
	if _, err := os.Stat(detail.LogPath); !os.IsNotExist(err) {
		t.Fatalf("remove: %v", err)
	}
	get(&result, "session", "list", "--engine", "claude", "--workspace", project.Workspace.ID, "--limit", "2")
	if result.Total != 2 {
		t.Fatal("delete did not update shared index", result)
	}
}

// feat/mew-borrow A3: the token-usage summary through the real daemon and the
// built-in argo-cli. The page's tz parameter would persist a zone as the
// user's, so the CLI refuses it and the daemon's zone stays untouched.
func TestArgoCLIUsageSummary(t *testing.T) {
	e := newE2E(t)
	alias := filepath.Join(filepath.Dir(e.bin), "argo-cli")
	if err := os.Symlink(e.bin, alias); err != nil {
		t.Fatal(err)
	}
	call := func(args ...string) (string, error) {
		t.Helper()
		c := exec.Command(alias, args...)
		c.Env = e.env
		b, err := c.CombinedOutput()
		return string(b), err
	}
	e.startDaemon()
	token, err := e.loomd("token")
	if err != nil {
		t.Fatal(err)
	}
	e.token = strings.TrimSpace(token)
	help, err := call("api", "--help")
	if err != nil || !strings.Contains(help, "GET /api/usage/summary") {
		t.Fatalf("api --help lacks the usage route: %v %s", err, help)
	}
	var summary struct {
		Days   int `json:"days"`
		Daily  []struct{ Date string }
		Totals struct{ Total int64 }
		Zone   string `json:"timezone"`
	}
	raw, err := call("api", "GET", "/api/usage/summary?days=2", "--json")
	if err != nil {
		t.Fatalf("usage summary: %v %s", err, raw)
	}
	if err := json.Unmarshal([]byte(raw), &summary); err != nil || summary.Days != 2 || len(summary.Daily) != 2 || summary.Zone == "" {
		t.Fatalf("usage summary shape: %v %s", err, raw)
	}
	var before, after struct{ Observed, Timezone string }
	if c := e.api(http.MethodGet, "/api/timezone", nil, &before); c != http.StatusOK {
		t.Fatalf("timezone: %d", c)
	}
	out, err := call("api", "GET", "/api/usage/summary?days=1&tz=Asia/Tokyo")
	if err == nil || !strings.Contains(out, "tz") {
		t.Fatalf("tz must be refused: %v %s", err, out)
	}
	if c := e.api(http.MethodGet, "/api/timezone", nil, &after); c != http.StatusOK || after != before || after.Observed == "Asia/Tokyo" {
		t.Fatalf("the refused tz changed the zone: before %+v after %+v", before, after)
	}
	guide, err := call("skills", "get", "argo-cli", "references/usage.md")
	if err != nil || !strings.Contains(guide, "/api/usage/summary") {
		t.Fatalf("usage reference: %v %s", err, guide)
	}
}

func TestArgoCLIAgentForkRouting(t *testing.T) {
	setup := func(t *testing.T) (chan map[string]any, chan argocli.Request) {
		t.Helper()
		cliHome(t)
		for _, key := range []string{"LOOM_TERMINAL_ID", "LOOM_TASK_ID"} {
			t.Setenv(key, "")
		}
		t.Setenv("LOOM_RUN_ID", "run-self")
		srv := control.NewServer()
		t.Cleanup(func() { srv.Close() })
		forkCalls := make(chan map[string]any, 4)
		cliCalls := make(chan argocli.Request, 4)
		srv.Handle("agent.fork", func(_ context.Context, req control.Request) (any, error) {
			var params map[string]any
			if err := json.Unmarshal(req.Params, &params); err != nil {
				return nil, err
			}
			forkCalls <- params
			return map[string]any{
				"run":      "run-forked",
				"terminal": "term-forked",
				"profile":  "codex",
				"mode":     "fork",
				"cwd":      "/tmp",
			}, nil
		})
		srv.Handle("cli.request", func(_ context.Context, req control.Request) (any, error) {
			var p argocli.Request
			if err := json.Unmarshal(req.Params, &p); err != nil {
				return nil, err
			}
			cliCalls <- p
			return argocli.Response{Status: 200, Body: json.RawMessage(`{"ok":true}`)}, nil
		})
		socket, err := control.SocketPath()
		if err != nil {
			t.Fatal(err)
		}
		if err := srv.Listen(socket); err != nil {
			t.Fatal(err)
		}
		return forkCalls, cliCalls
	}

	t.Run("interleaved flags and target ID route to cli.request", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			args     []string
			wantBody map[string]any
		}{
			{
				name:     "cli before id",
				args:     []string{"agent", "fork", "--cli", "codex", "run-other"},
				wantBody: map[string]any{"cli": "codex"},
			},
			{
				name:     "prompt before id",
				args:     []string{"agent", "fork", "--prompt", "check", "run-other"},
				wantBody: map[string]any{"prompt": "check"},
			},
			{
				name:     "mode before id",
				args:     []string{"agent", "fork", "--mode", "handoff", "run-other"},
				wantBody: map[string]any{"mode": "handoff"},
			},
			{
				name:     "double dash before id",
				args:     []string{"agent", "fork", "--", "run-other"},
				wantBody: nil,
			},
			{
				name:     "readonly bool flag before id",
				args:     []string{"agent", "fork", "--readonly", "run-other"},
				wantBody: map[string]any{"readonly": true},
			},
			{
				name:     "id before cli",
				args:     []string{"agent", "fork", "run-other", "--cli", "codex"},
				wantBody: map[string]any{"cli": "codex"},
			},
			{
				name:     "cli then double dash then id",
				args:     []string{"agent", "fork", "--cli", "codex", "--", "run-other"},
				wantBody: map[string]any{"cli": "codex"},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				forkCalls, cliCalls := setup(t)
				var out strings.Builder
				if err := argoCLI(tc.args, strings.NewReader(""), &out, io.Discard); err != nil {
					t.Fatalf("argoCLI(%v): %v", tc.args, err)
				}
				if len(forkCalls) != 0 {
					t.Fatalf("unexpected agent.fork call for %v: %+v", tc.args, <-forkCalls)
				}
				if len(cliCalls) != 1 {
					t.Fatalf("cli.request count = %d, want 1", len(cliCalls))
				}
				got := <-cliCalls
				if got.Method != "POST" || got.Path != "/api/agents/run-other/fork" {
					t.Fatalf("cli.request = %s %s, want POST /api/agents/run-other/fork", got.Method, got.Path)
				}
				if tc.wantBody == nil {
					if len(got.Body) != 0 {
						t.Fatalf("cli.request body = %s, want empty", got.Body)
					}
					return
				}
				var body map[string]any
				if err := json.Unmarshal(got.Body, &body); err != nil {
					t.Fatalf("unmarshal body %q: %v", got.Body, err)
				}
				if !reflect.DeepEqual(body, tc.wantBody) {
					t.Fatalf("cli.request body = %#v, want %#v", body, tc.wantBody)
				}
			})
		}
	})

	t.Run("self fork routes to agent.fork", func(t *testing.T) {
		for _, tc := range []struct {
			name       string
			args       []string
			wantParams map[string]any
			wantJSON   bool
		}{
			{
				name: "bare",
				args: []string{"agent", "fork"},
				wantParams: map[string]any{
					"prompt":    "",
					"cli":       "",
					"readonly":  false,
					"placement": "",
				},
			},
			{
				name: "all self-fork flags",
				args: []string{"agent", "fork", "--cli", "codex", "--prompt", "hi", "--readonly", "--placement", "down", "--json"},
				wantParams: map[string]any{
					"prompt":    "hi",
					"cli":       "codex",
					"readonly":  true,
					"placement": "down",
				},
				wantJSON: true,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				forkCalls, cliCalls := setup(t)
				var out strings.Builder
				if err := argoCLI(tc.args, strings.NewReader(""), &out, io.Discard); err != nil {
					t.Fatalf("argoCLI(%v): %v", tc.args, err)
				}
				if len(cliCalls) != 0 {
					t.Fatalf("unexpected cli.request call for %v: %+v", tc.args, <-cliCalls)
				}
				if len(forkCalls) != 1 {
					t.Fatalf("agent.fork count = %d, want 1", len(forkCalls))
				}
				got := <-forkCalls
				if !reflect.DeepEqual(got, tc.wantParams) {
					t.Fatalf("agent.fork params = %#v, want %#v", got, tc.wantParams)
				}
				if tc.wantJSON {
					var res map[string]any
					if err := json.Unmarshal([]byte(out.String()), &res); err != nil || res["run"] != "run-forked" {
						t.Fatalf("json output = %q (%v), want run-forked", out.String(), err)
					}
				}
			})
		}
	})

	t.Run("help routes to argoResource", func(t *testing.T) {
		for _, args := range [][]string{
			{"agent", "fork", "--help"},
			{"agent", "fork", "-h"},
			{"agent", "fork", "--cli", "codex", "--help"},
		} {
			forkCalls, cliCalls := setup(t)
			var out strings.Builder
			err := argoCLI(args, strings.NewReader(""), &out, io.Discard)
			if !errors.Is(err, flag.ErrHelp) {
				t.Fatalf("argoCLI(%v) err = %v, want flag.ErrHelp", args, err)
			}
			if !strings.Contains(out.String(), "argo-cli agent fork <id>") {
				t.Fatalf("argoCLI(%v) help = %q, want argo-cli agent fork <id>", args, out.String())
			}
			if len(forkCalls) != 0 || len(cliCalls) != 0 {
				t.Fatalf("argoCLI(%v) unexpectedly dispatched fork=%d cli=%d", args, len(forkCalls), len(cliCalls))
			}
		}
	})

	t.Run("resource-only flags without id return missing-id usage error", func(t *testing.T) {
		for _, args := range [][]string{
			{"agent", "fork", "--mode", "handoff"},
			{"agent", "fork", "--hand-off"},
			{"agent", "fork", "--handoff", `{"summary":"ctx"}`},
			{"agent", "fork", "--data", `{"mode":"handoff"}`},
			{"agent", "fork", "--cli", "codex", "--mode", "handoff"},
		} {
			forkCalls, cliCalls := setup(t)
			var out strings.Builder
			err := argoCLI(args, strings.NewReader(""), &out, io.Discard)
			if err == nil {
				t.Fatalf("argoCLI(%v) succeeded, want missing-id usage error", args)
			}
			if code := control.ExitCode(err); code != 2 {
				t.Fatalf("argoCLI(%v) exit code = %d, want 2 (err=%v)", args, code, err)
			}
			if !strings.Contains(err.Error(), "需要 1 个 ID") {
				t.Fatalf("argoCLI(%v) err = %q, want missing-ID message", args, err.Error())
			}
			if len(forkCalls) != 0 || len(cliCalls) != 0 {
				t.Fatalf("argoCLI(%v) unexpectedly dispatched fork=%d cli=%d", args, len(forkCalls), len(cliCalls))
			}
		}
	})

	t.Run("unknown flag without id returns usage error", func(t *testing.T) {
		forkCalls, cliCalls := setup(t)
		var out strings.Builder
		err := argoCLI([]string{"agent", "fork", "--unknown-flag"}, strings.NewReader(""), &out, io.Discard)
		if err == nil || control.ExitCode(err) != 2 {
			t.Fatalf("unknown flag err = %v (exit %d), want exit 2", err, control.ExitCode(err))
		}
		if len(forkCalls) != 0 || len(cliCalls) != 0 {
			t.Fatalf("unknown flag unexpectedly dispatched fork=%d cli=%d", len(forkCalls), len(cliCalls))
		}
	})
}

func TestWorkspaceDetailsHelpLikeValues(t *testing.T) {
	setup := func(t *testing.T) chan argocli.Request {
		t.Helper()
		cliHome(t)
		for _, key := range []string{"LOOM_RUN_ID", "LOOM_TERMINAL_ID", "LOOM_TASK_ID"} {
			t.Setenv(key, "")
		}
		srv := control.NewServer()
		t.Cleanup(func() { srv.Close() })
		calls := make(chan argocli.Request, 8)
		srv.Handle("cli.request", func(_ context.Context, req control.Request) (any, error) {
			var p argocli.Request
			if err := json.Unmarshal(req.Params, &p); err != nil {
				return nil, err
			}
			calls <- p
			if p.Method == "GET" && strings.HasSuffix(p.Path, "/links") {
				return argocli.Response{Status: 200, Body: json.RawMessage(`{"revision":"rev-1","links":[]}`)}, nil
			}
			if p.Method == "GET" && p.Path == "/api/workspaces" {
				return argocli.Response{Status: 200, Body: json.RawMessage(`[{"id":"--help","status":"active"}]`)}, nil
			}
			return argocli.Response{Status: 200, Body: json.RawMessage(`{"ok":true}`)}, nil
		})
		socket, err := control.SocketPath()
		if err != nil {
			t.Fatal(err)
		}
		if err := srv.Listen(socket); err != nil {
			t.Fatal(err)
		}
		return calls
	}

	drain := func(ch chan argocli.Request) []argocli.Request {
		var out []argocli.Request
		for {
			select {
			case req := <-ch:
				out = append(out, req)
			default:
				return out
			}
		}
	}

	t.Run("notes set --text --help reaches daemon", func(t *testing.T) {
		calls := setup(t)
		var out, errOut strings.Builder
		if err := argoCLI([]string{"workspace", "notes", "set", "ws-1", "--text", "--help"}, strings.NewReader(""), &out, &errOut); err != nil {
			t.Fatalf("argoCLI returned error: %v (stderr=%q)", err, errOut.String())
		}
		reqs := drain(calls)
		if len(reqs) != 2 || reqs[0].Method != "GET" || reqs[0].Path != "/api/workspaces/ws-1/links" {
			t.Fatalf("unexpected requests: %+v", reqs)
		}
		if reqs[1].Method != "PUT" || reqs[1].Path != "/api/workspaces/ws-1/notes" || reqs[1].IfMatch != "rev-1" {
			t.Fatalf("unexpected write request: %+v", reqs[1])
		}
		var body map[string]any
		if err := json.Unmarshal(reqs[1].Body, &body); err != nil || body["text"] != "--help" {
			t.Fatalf("write body = %s (%v), want text=--help", reqs[1].Body, err)
		}
	})

	t.Run("notes set --text -h reaches daemon", func(t *testing.T) {
		calls := setup(t)
		var out strings.Builder
		if err := argoCLI([]string{"workspace", "notes", "set", "ws-1", "--text", "-h", "--force"}, strings.NewReader(""), &out, io.Discard); err != nil {
			t.Fatalf("argoCLI returned error: %v", err)
		}
		reqs := drain(calls)
		if len(reqs) != 1 || reqs[0].Method != "PUT" || reqs[0].Path != "/api/workspaces/ws-1/notes" || reqs[0].IfMatch != "*" {
			t.Fatalf("unexpected requests: %+v", reqs)
		}
		var body map[string]any
		if err := json.Unmarshal(reqs[0].Body, &body); err != nil || body["text"] != "-h" {
			t.Fatalf("write body = %s (%v), want text=-h", reqs[0].Body, err)
		}
	})

	t.Run("notes set --file -h reaches daemon", func(t *testing.T) {
		calls := setup(t)
		work := t.TempDir()
		t.Chdir(work)
		if err := os.WriteFile(filepath.Join(work, "-h"), []byte("note from -h file"), 0600); err != nil {
			t.Fatal(err)
		}
		var out strings.Builder
		if err := argoCLI([]string{"workspace", "notes", "set", "ws-1", "--file", "-h", "--force"}, strings.NewReader(""), &out, io.Discard); err != nil {
			t.Fatalf("argoCLI returned error: %v", err)
		}
		reqs := drain(calls)
		if len(reqs) != 1 || reqs[0].Method != "PUT" || reqs[0].Path != "/api/workspaces/ws-1/notes" {
			t.Fatalf("unexpected requests: %+v", reqs)
		}
		var body map[string]any
		if err := json.Unmarshal(reqs[0].Body, &body); err != nil || body["text"] != "note from -h file" {
			t.Fatalf("write body = %s (%v), want file content", reqs[0].Body, err)
		}
	})

	t.Run("links add --title -h reaches daemon", func(t *testing.T) {
		calls := setup(t)
		var out strings.Builder
		if err := argoCLI([]string{"workspace", "links", "add", "ws-1", "--kind", "doc", "--title", "-h", "--url", "https://example.com/doc", "--force"}, strings.NewReader(""), &out, io.Discard); err != nil {
			t.Fatalf("argoCLI returned error: %v", err)
		}
		reqs := drain(calls)
		if len(reqs) != 1 || reqs[0].Method != "POST" || reqs[0].Path != "/api/workspaces/ws-1/links" || reqs[0].IfMatch != "*" {
			t.Fatalf("unexpected requests: %+v", reqs)
		}
		var body map[string]any
		if err := json.Unmarshal(reqs[0].Body, &body); err != nil || body["title"] != "-h" || body["kind"] != "doc" || body["url"] != "https://example.com/doc" {
			t.Fatalf("write body = %s (%v)", reqs[0].Body, err)
		}
	})

	t.Run("links remove -- --help reaches daemon", func(t *testing.T) {
		calls := setup(t)
		var out strings.Builder
		if err := argoCLI([]string{"workspace", "links", "remove", "ws-1", "--", "--help"}, strings.NewReader(""), &out, io.Discard); err != nil {
			t.Fatalf("argoCLI returned error: %v", err)
		}
		reqs := drain(calls)
		if len(reqs) != 2 || reqs[0].Method != "GET" || reqs[1].Method != "DELETE" || reqs[1].Path != "/api/workspaces/ws-1/links/--help" {
			t.Fatalf("unexpected requests: %+v", reqs)
		}
	})

	t.Run("status get -- --help reaches daemon", func(t *testing.T) {
		calls := setup(t)
		var out strings.Builder
		if err := argoCLI([]string{"workspace", "status", "get", "--", "--help"}, strings.NewReader(""), &out, io.Discard); err != nil {
			t.Fatalf("argoCLI returned error: %v", err)
		}
		reqs := drain(calls)
		if len(reqs) != 1 || reqs[0].Method != "GET" || reqs[0].Path != "/api/workspaces" {
			t.Fatalf("unexpected requests: %+v", reqs)
		}
		if !strings.Contains(out.String(), `"--help"`) {
			t.Fatalf("unexpected output: %q", out.String())
		}
	})

	t.Run("genuine help flags print help and return flag.ErrHelp", func(t *testing.T) {
		for _, args := range [][]string{
			{"workspace", "notes", "set", "--help"},
			{"workspace", "notes", "set", "ws-1", "--text", "ok", "--help"},
			{"workspace", "notes", "set", "ws-1", "--text", "-h", "--help"},
			{"workspace", "links", "add", "ws-1", "--title", "-h", "-h"},
			{"workspace", "links", "remove", "ws-1", "--help"},
			{"workspace", "status", "get", "--help"},
		} {
			calls := setup(t)
			var out strings.Builder
			err := argoCLI(args, strings.NewReader(""), &out, io.Discard)
			if !errors.Is(err, flag.ErrHelp) {
				t.Fatalf("argoCLI(%v) err = %v, want flag.ErrHelp", args, err)
			}
			if out.String() != argoWorkspaceDetailsHelp {
				t.Fatalf("argoCLI(%v) help = %q, want argoWorkspaceDetailsHelp", args, out.String())
			}
			if reqs := drain(calls); len(reqs) != 0 {
				t.Fatalf("argoCLI(%v) unexpectedly sent %d requests", args, len(reqs))
			}
		}
	})

	t.Run("invalid flag on known subcommand with --help is rejected", func(t *testing.T) {
		for _, args := range [][]string{
			{"workspace", "notes", "get", "--title", "x", "--help"},
			{"workspace", "status", "get", "--force", "--help"},
		} {
			calls := setup(t)
			var out strings.Builder
			err := argoCLI(args, strings.NewReader(""), &out, io.Discard)
			if err == nil || errors.Is(err, flag.ErrHelp) || control.ExitCode(err) != 2 {
				t.Fatalf("argoCLI(%v) err = %v (exit %d), want exit 2 usage error", args, err, control.ExitCode(err))
			}
			if reqs := drain(calls); len(reqs) != 0 {
				t.Fatalf("argoCLI(%v) unexpectedly sent %d requests", args, len(reqs))
			}
		}
	})

	t.Run("unknown subcommand with help-like value returns subcommand suggestion", func(t *testing.T) {
		for _, args := range [][]string{
			{"workspace", "notes", "bogus", "--text", "--help"},
			{"workspace", "links", "bogus", "--title", "-h"},
			{"workspace", "notes", "bogus", "--", "--help"},
			{"workspace", "status", "set", "ws-1", "--status", "completed", "--help"},
		} {
			calls := setup(t)
			var out strings.Builder
			err := argoCLI(args, strings.NewReader(""), &out, io.Discard)
			if err == nil || errors.Is(err, flag.ErrHelp) || control.ExitCode(err) != 2 || !strings.Contains(err.Error(), "未知命令") {
				t.Fatalf("argoCLI(%v) err = %v (exit %d), want suggestSubcommandError", args, err, control.ExitCode(err))
			}
			if reqs := drain(calls); len(reqs) != 0 {
				t.Fatalf("argoCLI(%v) unexpectedly sent %d requests", args, len(reqs))
			}
		}
	})
}

func TestArgoCLITerminalSplitPreservesCallerWorkspace(t *testing.T) {
	setup := func(t *testing.T, contextWS string) chan argocli.Request {
		t.Helper()
		cliHome(t)
		for _, key := range []string{"LOOM_RUN_ID", "LOOM_TERMINAL_ID", "LOOM_TASK_ID"} {
			t.Setenv(key, "")
		}
		srv := control.NewServer()
		t.Cleanup(func() { srv.Close() })
		calls := make(chan argocli.Request, 8)
		srv.Handle("cli.context", func(_ context.Context, _ control.Request) (any, error) {
			out := map[string]any{"run": "", "terminal": "", "task": ""}
			if contextWS != "" {
				out["workspace"] = contextWS
			}
			return out, nil
		})
		srv.Handle("cli.request", func(_ context.Context, req control.Request) (any, error) {
			var p argocli.Request
			if err := json.Unmarshal(req.Params, &p); err != nil {
				return nil, err
			}
			calls <- p
			if p.Method == "GET" && strings.HasPrefix(p.Path, "/api/terminals/") {
				ws := "ws-first"
				if strings.Contains(p.Path, "ws=ws-second") {
					ws = "ws-second"
				}
				return argocli.Response{Status: 200, Body: json.RawMessage(`{"id":"hc-1","ws":"` + ws + `"}`)}, nil
			}
			if p.Method == "POST" && p.Path == "/api/terminals" {
				var body struct{ WS string }
				if err := json.Unmarshal(p.Body, &body); err != nil {
					return nil, err
				}
				if contextWS != "" && body.WS != contextWS {
					return argocli.Response{Status: http.StatusForbidden, Body: json.RawMessage(`{"error":"cross workspace"}`)}, nil
				}
				return argocli.Response{Status: http.StatusAccepted, Body: json.RawMessage(`{"pending":true,"id":"appr-1"}`)}, nil
			}
			return argocli.Response{Status: 200, Body: json.RawMessage(`{"ok":true}`)}, nil
		})
		socket, err := control.SocketPath()
		if err != nil {
			t.Fatal(err)
		}
		if err := srv.Listen(socket); err != nil {
			t.Fatal(err)
		}
		return calls
	}

	t.Run("bound caller passes workspace hint to GET and POST", func(t *testing.T) {
		calls := setup(t, "ws-second")
		var out strings.Builder
		if err := argoCLI([]string{"terminal", "split", "hc-1", "--direction", "down"}, strings.NewReader(""), &out, io.Discard); err != nil {
			t.Fatalf("argoCLI(terminal split): %v", err)
		}
		getReq := <-calls
		postReq := <-calls
		if getReq.Method != "GET" || getReq.Path != "/api/terminals/hc-1?ws=ws-second" {
			t.Fatalf("GET request = %+v, want GET /api/terminals/hc-1?ws=ws-second", getReq)
		}
		if postReq.Method != "POST" || postReq.Path != "/api/terminals" {
			t.Fatalf("POST request = %+v, want POST /api/terminals", postReq)
		}
		var body map[string]string
		if err := json.Unmarshal(postReq.Body, &body); err != nil {
			t.Fatal(err)
		}
		if body["ws"] != "ws-second" || body["sourceTerminal"] != "hc-1" || body["splitDirection"] != "down" {
			t.Fatalf("POST body = %+v, want ws=ws-second sourceTerminal=hc-1 splitDirection=down", body)
		}
	})

	t.Run("unbound caller falls back to unhinted GET", func(t *testing.T) {
		calls := setup(t, "")
		var out strings.Builder
		if err := argoCLI([]string{"terminal", "split", "hc-1", "--direction", "right"}, strings.NewReader(""), &out, io.Discard); err != nil {
			t.Fatalf("argoCLI(terminal split unbound): %v", err)
		}
		getReq := <-calls
		postReq := <-calls
		if getReq.Method != "GET" || getReq.Path != "/api/terminals/hc-1" {
			t.Fatalf("GET request = %+v, want GET /api/terminals/hc-1", getReq)
		}
		var body map[string]string
		if err := json.Unmarshal(postReq.Body, &body); err != nil {
			t.Fatal(err)
		}
		if body["ws"] != "ws-first" || body["sourceTerminal"] != "hc-1" || body["splitDirection"] != "right" {
			t.Fatalf("POST body = %+v, want ws=ws-first sourceTerminal=hc-1 splitDirection=right", body)
		}
	})

	t.Run("end-to-end against real server and uibus on shared project external terminal", func(t *testing.T) {
		root := cliHome(t)
		t.Setenv("SHELL", "/bin/false")
		t.Cleanup(providers.WaitDetectedCLIs)

		dirShared := filepath.Join(root, "shared")
		dirOther := filepath.Join(root, "other")
		for _, d := range []string{dirShared, dirOther} {
			if err := os.MkdirAll(d, 0o700); err != nil {
				t.Fatal(err)
			}
		}

		wsStore := workspace.OpenAt(filepath.Join(root, "workspaces.json"))
		ws1, err := workspacetest.Create(wsStore, "ws1", []workspace.Root{{Path: dirShared, Name: "repo", Kind: workspace.KindFolder}})
		if err != nil {
			t.Fatal(err)
		}
		ws2, err := wsStore.Create("ws2", ws1.ProjectID)
		if err != nil {
			t.Fatal(err)
		}
		wsOther, err := workspacetest.Create(wsStore, "ws-other", []workspace.Root{{Path: dirOther, Name: "other", Kind: workspace.KindFolder}})
		if err != nil {
			t.Fatal(err)
		}

		if err := store.Create(model.Manifest{
			Version: 1, ID: "run-ws2", Created: time.Now(), WorkspaceID: ws2.ID, CWD: dirShared,
			Profile: model.Profile{Name: "CC", Engine: "claude"},
		}); err != nil {
			t.Fatal(err)
		}

		terms := map[string]ptyd.Info{
			"hc-shared": {ID: "hc-shared", External: true, WS: "", CWD: dirShared, CwdNow: dirShared, Alive: true, Title: "shared"},
			"hc-other":  {ID: "hc-other", External: true, WS: "", CWD: dirOther, CwdNow: dirOther, Alive: true, Title: "other"},
			"t-ws2":     {ID: "t-ws2", External: false, WS: ws2.ID, CWD: dirShared, CwdNow: dirShared, Alive: true, Title: "plain-ws2"},
		}
		sockDir, err := os.MkdirTemp("/tmp", "cli-split-pty-")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.RemoveAll(sockDir) })
		ptySock := filepath.Join(sockDir, "pty.sock")
		ln, err := net.Listen("unix", ptySock)
		if err != nil {
			t.Fatal(err)
		}
		var ptyWG sync.WaitGroup
		t.Cleanup(func() {
			ln.Close()
			ptyWG.Wait()
		})
		ptyWG.Add(1)
		go func() {
			defer ptyWG.Done()
			for {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				ptyWG.Add(1)
				go func(c net.Conn) {
					defer ptyWG.Done()
					defer c.Close()
					c.SetDeadline(time.Now().Add(5 * time.Second))
					if _, _, err := ptyd.ReadFrame(c); err != nil {
						return
					}
					if ptyd.WriteJSON(c, &ptyd.Response{OK: true, Version: ptyd.Version, PID: os.Getpid()}) != nil {
						return
					}
					for {
						_, data, err := ptyd.ReadFrame(c)
						if err != nil {
							return
						}
						var req ptyd.Request
						if json.Unmarshal(data, &req) != nil {
							return
						}
						switch req.Op {
						case "get":
							info, ok := terms[req.ID]
							if !ok {
								if ptyd.WriteJSON(c, ptyd.Response{Error: "terminal not found"}) != nil {
									return
								}
								continue
							}
							if ptyd.WriteJSON(c, ptyd.Response{OK: true, Terminal: &info}) != nil {
								return
							}
						default:
							if ptyd.WriteJSON(c, ptyd.Response{OK: true}) != nil {
								return
							}
						}
					}
				}(conn)
			}
		}()

		s, err := server.New("split-test", wsStore, &ptyd.Client{Socket: ptySock}, nil, "/bin/false")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Close() })

		bus := uibus.New(wsStore)
		bus.Timeout = 2 * time.Second
		bus.TerminalWS = s.TerminalWorkspace
		bus.TerminalWSFor = s.TerminalWorkspaceFor
		s.TerminalSplit = bus.SplitTerminal

		busMux := http.NewServeMux()
		bus.Register(busMux)
		postAck := func(ack uibus.Ack) {
			b, _ := json.Marshal(ack)
			req := httptest.NewRequest(http.MethodPost, "/api/ui/ack", bytes.NewReader(b))
			req.Header.Set("Content-Type", "application/json")
			busMux.ServeHTTP(httptest.NewRecorder(), req)
		}

		ws1Ev := make(chan uibus.Event, 8)
		ws2Ev := make(chan uibus.Event, 8)
		sinkOf := func(ch chan uibus.Event) events.Sink {
			return cliTestEventSink{ch: ch}
		}
		sub1, err := bus.Open(events.Request{WS: ws1.ID}, sinkOf(ws1Ev))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(sub1.Close)
		sub2, err := bus.Open(events.Request{WS: ws2.ID}, sinkOf(ws2Ev))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(sub2.Close)

		done := make(chan struct{})
		t.Cleanup(func() { close(done) })
		dispatched := make(chan uibus.Event, 8)
		for _, ch := range []chan uibus.Event{ws1Ev, ws2Ev} {
			go func(eventsCh chan uibus.Event) {
				for {
					select {
					case <-done:
						return
					case ev := <-eventsCh:
						dispatched <- ev
						postAck(uibus.Ack{ID: ev.ID, OK: true})
					}
				}
			}(ch)
		}

		ctrl := control.NewServer()
		s.RegisterCLIControl(ctrl)
		t.Cleanup(func() { ctrl.Close() })
		socket, err := control.SocketPath()
		if err != nil {
			t.Fatal(err)
		}
		if err := ctrl.Listen(socket); err != nil {
			t.Fatal(err)
		}

		// Managed Agent in non-first workspace ws2 splitting hc-shared gets 202 approval (not 403).
		t.Setenv("LOOM_RUN_ID", "run-ws2")
		t.Setenv("LOOM_TERMINAL_ID", "")
		t.Setenv("LOOM_TASK_ID", "")
		var out strings.Builder
		if err := argoCLI([]string{"terminal", "split", "hc-shared", "--direction", "right"}, strings.NewReader(""), &out, io.Discard); err != nil {
			t.Fatalf("ws2 Agent argo-cli terminal split hc-shared failed: %v (out=%s)", err, out.String())
		}
		var receipt struct {
			Pending bool   `json:"pending"`
			ID      string `json:"id"`
		}
		if err := json.Unmarshal([]byte(out.String()), &receipt); err != nil || !receipt.Pending || receipt.ID == "" {
			t.Fatalf("ws2 Agent split output = %q (%v), want pending approval receipt", out.String(), err)
		}

		// Cross-project external terminal hc-other is still rejected with 403 for ws2 Agent.
		out.Reset()
		if err := argoCLI([]string{"terminal", "split", "hc-other", "--direction", "right"}, strings.NewReader(""), &out, io.Discard); err == nil || !strings.Contains(err.Error(), "403") || !strings.Contains(err.Error(), wsOther.ID) {
			t.Fatalf("ws2 Agent splitting hc-other: err=%v out=%q, want 403 mentioning %s", err, out.String(), wsOther.ID)
		}

		// Plain user in ws2 terminal splitting hc-shared dispatches directly to ws2 (never ws1).
		t.Setenv("LOOM_RUN_ID", "")
		t.Setenv("LOOM_TERMINAL_ID", "t-ws2")
		out.Reset()
		if err := argoCLI([]string{"terminal", "split", "hc-shared", "--direction", "down"}, strings.NewReader(""), &out, io.Discard); err != nil {
			t.Fatalf("ws2 plain user argo-cli terminal split hc-shared failed: %v", err)
		}
		select {
		case ev := <-dispatched:
			if ev.Op != "terminal.split" || ev.WS != ws2.ID || ev.TargetTerminal != "hc-shared" || ev.Direction != "down" {
				t.Fatalf("dispatched split event = %+v, want WS=%s TargetTerminal=hc-shared Direction=down", ev, ws2.ID)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for dispatched terminal.split event")
		}
	})
}

type cliTestEventSink struct {
	ch chan uibus.Event
}

func (f cliTestEventSink) Send(data []byte) bool {
	var ev uibus.Event
	if json.Unmarshal(data, &ev) == nil && ev.Type == "ui" {
		f.ch <- ev
	}
	return true
}

func (cliTestEventSink) End(string, string) {}
