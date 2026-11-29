package providers

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
	"loom/internal/install"
)

// managedExe installs a dummy binary into a private version store and returns
// the versioned path and the link that outlives it. Every path below is called
// by a process that outlives this serve: it must name the link, not the version
// directory an upgrade prunes.
func managedExe(t *testing.T) (exe, link string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, ".local", "share"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	l, err := install.DefaultLayout()
	if err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(t.TempDir(), "argo")
	if err := os.WriteFile(src, []byte("#!/bin/sh\nexit 0\n"), 0755); err != nil {
		t.Fatal(err)
	}
	dir, err := l.Install(src, "0.1.0-test")
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Join(dir, "argo"), l.Link
}

// A managed launch bakes the install link into every command an Agent process
// reaches back into: observer hooks, browser MCP server, status line and lead
// prompt. Its version directory is pruned by the next upgrade.
func TestLaunchArgsCallBackThroughTheInstallLink(t *testing.T) {
	if isolate(t) {
		return
	}
	exe, link := managedExe(t)
	quoted := "'" + link + "'"
	claude := model.Manifest{
		ID: "link-run", CWD: "/work", RootSessionID: "11111111-2222-3333-4444-555555555555",
		LaunchID: store.UUID(), Leader: true,
		Profile: model.Profile{Name: "CC", Engine: "claude", Command: "claude"},
	}
	if err := store.Create(claude); err != nil {
		t.Fatal(err)
	}
	args, err := LaunchArgs(claude, exe)
	if err != nil {
		t.Fatal(err)
	}
	dir, err := store.Dir(claude.ID)
	if err != nil {
		t.Fatal(err)
	}
	var hooks struct {
		Hooks map[string]any `json:"hooks"`
	}
	b, err := os.ReadFile(filepath.Join(dir, "observer", "hooks", "hooks.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &hooks); err != nil {
		t.Fatal(err)
	}
	stop := hooks.Hooks["Stop"].([]any)[0].(map[string]any)["hooks"].([]any)[0].(map[string]any)
	if want := quoted + " hook"; stop["command"] != want {
		t.Fatalf("observer hook command %q, want %q", stop["command"], want)
	}
	var settings struct {
		StatusLine struct {
			Command string `json:"command"`
		} `json:"statusLine"`
	}
	b, err = os.ReadFile(filepath.Join(dir, "statusline-settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &settings); err != nil {
		t.Fatal(err)
	}
	if want := quoted + " statusline"; settings.StatusLine.Command != want {
		t.Fatalf("status line command %q, want %q", settings.StatusLine.Command, want)
	}
	i := slices.Index(args, "--mcp-config")
	if i < 0 {
		t.Fatalf("no --mcp-config in %q", args)
	}
	var cfg struct {
		MCPServers map[string]struct {
			Command string `json:"command"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal([]byte(args[i+1]), &cfg); err != nil {
		t.Fatal(err)
	}
	if got := cfg.MCPServers["argo_browser"].Command; got != link {
		t.Fatalf("browser MCP command %q, want %q", got, link)
	}
	j := slices.Index(args, "--append-system-prompt")
	if j < 0 || !strings.Contains(args[j+1], link) {
		t.Fatalf("lead prompt does not name the link: %v", args)
	}

	codex := model.Manifest{
		ID: "link-codex", CWD: "/work", RootSessionID: "codex-root", LaunchID: store.UUID(), Leader: true,
		Profile: model.Profile{Name: "Codex", Engine: "codex", Command: "codex"},
	}
	if err := store.Create(codex); err != nil {
		t.Fatal(err)
	}
	args, err = LaunchArgs(codex, exe)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(args, func(a string) bool {
		return strings.HasPrefix(a, "mcp_servers.argo_browser=") && strings.Contains(a, link)
	}) {
		t.Fatalf("Codex browser tool command does not name the link: %v", args)
	}
	if !slices.ContainsFunc(args, func(a string) bool {
		return strings.HasPrefix(a, "developer_instructions=") && strings.Contains(a, link)
	}) {
		t.Fatalf("Codex lead prompt does not name the link: %v", args)
	}
}

// An unmanaged executable (development build, `make install INSTALL_DIR=…`)
// keeps its own path: there is no link that names it later.
func TestLaunchArgsKeepAnUnmanagedExecutable(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	exe := filepath.Join(t.TempDir(), "argo")
	m := model.Manifest{
		ID: "dev-run", CWD: "/work", RootSessionID: "11111111-2222-3333-4444-555555555555",
		Profile: model.Profile{Name: "CC", Engine: "claude", Command: "claude"},
	}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	args, err := LaunchArgs(m, exe)
	if err != nil {
		t.Fatal(err)
	}
	i := slices.Index(args, "--mcp-config")
	if i < 0 {
		t.Fatalf("no --mcp-config in %q", args)
	}
	var cfg struct {
		MCPServers map[string]struct {
			Command string `json:"command"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal([]byte(args[i+1]), &cfg); err != nil {
		t.Fatal(err)
	}
	if got := cfg.MCPServers["argo_browser"].Command; got != exe {
		t.Fatalf("browser MCP command %q, want the unmanaged %q", got, exe)
	}
}
